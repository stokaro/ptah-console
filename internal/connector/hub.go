// Package connector carries TLS bytes between the console and one fixed
// Kubernetes API server. It never authenticates to Kubernetes.
package connector

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

// ErrChannelUnavailable means that the target has no usable connector.
var ErrChannelUnavailable = errors.New("connector: channel unavailable")

// Replica claims a connector channel and opens streams on its owning replica.
// Dial must call local only with the current epoch when this replica owns it.
type Replica interface {
	Claim(ctx context.Context, connection string, fence context.CancelFunc) (epoch string, release func(), err error)
	Dial(ctx context.Context, connection string, local func(context.Context, string) (net.Conn, error)) (net.Conn, error)
}

// ChannelPath is the machine endpoint for a configured target.
func ChannelPath(id string) string { return "/connector/v1/" + id + "/channel" }

type channel struct {
	ctx     context.Context
	cancel  context.CancelFunc
	epoch   string
	id      channelID
	session *yamux.Session
	opening sync.Mutex
}

// Hub attaches one connector to one API server name and credential
// generation. Replacing the hub or ending its context fences every stream.
type Hub struct {
	ctx      context.Context
	cancel   context.CancelFunc
	address  string
	verifier [sha256.Size]byte

	replica    Replica
	connection string

	opening sync.Mutex
	mu      sync.Mutex
	current *channel
	changed chan struct{}
}

// NewHub accepts a connector until the configured credential expiry.
func NewHub(ctx context.Context, address, verifier string, expiresAt time.Time) (*Hub, error) {
	host, port, addressErr := net.SplitHostPort(address)
	decoded, err := hex.DecodeString(verifier)
	if addressErr != nil || host == "" || !validPort(port) || err != nil || len(decoded) != sha256.Size || expiresAt.IsZero() {
		return nil, errors.New("connector: needs a fixed address, a credential verifier and an expiry")
	}
	ctx, cancel := context.WithDeadline(ctx, expiresAt)
	return &Hub{ctx: ctx, cancel: cancel, address: address,
		verifier: [sha256.Size]byte(decoded), changed: make(chan struct{})}, nil
}

// UseReplica enables routing to the channel owner. Call it before serving.
func (h *Hub) UseReplica(connection string, replica Replica) {
	h.connection, h.replica = connection, replica
}

// Close revokes the hub's channel and every stream it carries.
func (h *Hub) Close() { h.cancel() }

// Pages registers the target's machine endpoint.
func (h *Hub) Pages(id string) map[string]http.Handler {
	return map[string]http.Handler{"GET " + ChannelPath(id): http.HandlerFunc(h.serve)}
}

func (h *Hub) authenticated(r *http.Request) bool {
	authorization := r.Header.Values("Authorization")
	if h.ctx.Err() != nil || len(authorization) != 1 || len(r.Header.Values("Origin")) != 0 {
		return false
	}
	raw, ok := strings.CutPrefix(authorization[0], "Bearer ")
	if !ok || !validSecret(raw) {
		return false
	}
	sum := sha256.Sum256([]byte(raw))
	return subtle.ConstantTimeCompare(sum[:], h.verifier[:]) == 1
}

func validSecret(value string) bool {
	if len(value) != base64.RawURLEncoding.EncodedLen(32) {
		return false
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(value)
	return err == nil && len(raw) == 32
}

func (h *Hub) serve(w http.ResponseWriter, r *http.Request) {
	if !h.authenticated(r) {
		http.Error(w, "connector credential refused", http.StatusUnauthorized)
		return
	}
	wire, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{channelProtocol}})
	if err != nil {
		return
	}
	defer func() { _ = wire.CloseNow() }()
	if wire.Subprotocol() != channelProtocol {
		return
	}
	ctx, cancel := context.WithCancel(h.ctx)
	defer cancel()
	conn := newCarrier(ctx, wire)
	defer func() { _ = conn.Close() }()
	current, release, err := h.openChannel(ctx, cancel, conn)
	if err != nil {
		return
	}
	defer release()
	defer func() { _ = current.session.Close() }()
	defer h.remove(current)

	// Only the console opens streams. The connector can answer the
	// invitations the console sends on those streams.
	if unexpected, err := current.session.AcceptStreamWithContext(ctx); err == nil {
		_ = unexpected.Close()
	}
}

func (h *Hub) openChannel(ctx context.Context, cancel context.CancelFunc, conn net.Conn) (*channel, func(), error) {
	if !h.opening.TryLock() {
		return nil, nil, errors.New("connector: another channel is opening")
	}
	defer h.opening.Unlock()
	link := &channel{ctx: ctx, cancel: cancel}
	if _, err := rand.Read(link.id[:]); err != nil {
		return nil, nil, err
	}
	if err := writeChannelID(conn, link.id); err != nil {
		return nil, nil, err
	}
	release := func() {}
	if h.replica != nil {
		epoch, end, err := h.replica.Claim(ctx, h.connection, cancel)
		if err != nil {
			return nil, nil, err
		}
		link.epoch, release = epoch, end
	}
	session, err := yamux.Client(conn, muxConfig())
	if err != nil {
		release()
		return nil, nil, err
	}
	link.session = session
	h.mu.Lock()
	if h.current != nil {
		h.current.cancel()
	}
	h.current = link
	h.signal()
	h.mu.Unlock()
	return link, release, nil
}

func (h *Hub) remove(link *channel) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.current == link {
		h.current = nil
		h.signal()
	}
}

func (h *Hub) signal() {
	close(h.changed)
	h.changed = make(chan struct{})
}

// DialContext returns a transport stream to the one address configured for
// this hub. Kubernetes TLS still runs on top of it in the console.
func (h *Hub) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "tcp" || address != h.address {
		return nil, errors.New("connector: refused a different destination")
	}
	if err := h.ctx.Err(); err != nil {
		return nil, err
	}
	if h.replica != nil {
		return h.replica.Dial(ctx, h.connection, h.DialOwned)
	}
	return h.DialOwned(ctx, "")
}

// DialOwned opens a stream only on this replica's copy of the specified
// lease. Peer callers use the epoch they verified against shared ownership.
func (h *Hub) DialOwned(ctx context.Context, epoch string) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, ticketLifetime)
	defer cancel()
	for {
		if err := h.ctx.Err(); err != nil {
			return nil, err
		}
		h.mu.Lock()
		current, changed := h.current, h.changed
		h.mu.Unlock()
		if current != nil && current.ctx.Err() == nil && !current.session.IsClosed() && current.epoch == epoch {
			return current.dial(ctx)
		}
		if h.replica != nil {
			return nil, ErrChannelUnavailable
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-h.ctx.Done():
			return nil, h.ctx.Err()
		}
	}
}

func (c *channel) dial(ctx context.Context) (net.Conn, error) {
	stream, err := c.openStream(ctx)
	if err != nil {
		return nil, err
	}
	conn := &streamConn{Conn: stream}
	deadline, _ := ctx.Deadline()
	stop := context.AfterFunc(ctx, func() { _ = stream.SetDeadline(time.Now()) })
	if err := invite(stream, c.id, deadline); err != nil {
		stop()
		_ = conn.Close()
		return nil, err
	}
	stopped := stop()
	if c.ctx.Err() != nil || !stopped || ctx.Err() != nil {
		_ = conn.Close()
		return nil, ErrChannelUnavailable
	}
	_ = stream.SetDeadline(time.Time{})
	return conn, nil
}

func (c *channel) openStream(ctx context.Context) (*yamux.Stream, error) {
	c.opening.Lock()
	defer c.opening.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// Count streams waiting for the peer to close as well as open streams.
	if c.session.NumStreams() >= maxStreams {
		return nil, errors.New("connector: all streams are in use")
	}
	stream, err := c.session.OpenStream()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrChannelUnavailable, err)
	}
	return stream, nil
}

func invite(stream *yamux.Stream, id channelID, deadline time.Time) error {
	_ = stream.SetDeadline(deadline)
	invitation := streamInvitation(id, stream.StreamID(), deadline)
	if _, err := stream.Write(invitation[:]); err != nil {
		return err
	}
	var response [1]byte
	if _, err := io.ReadFull(stream, response[:]); err != nil {
		return err
	}
	if response[0] != streamReady {
		return ErrChannelUnavailable
	}
	return nil
}

type streamConn struct {
	net.Conn
	once sync.Once
}

func (c *streamConn) Close() error {
	c.once.Do(func() {
		_ = c.Conn.SetDeadline(time.Now())
		_ = c.Conn.Close()
	})
	return nil
}
