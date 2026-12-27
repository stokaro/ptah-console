package agentlink

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"

	"github.com/coder/websocket"
)

const (
	connectorPeerPath = "/connector-relay/v1/"
	connectorPrefix   = "connector:"
)

// RegisterConnector sets the local dialer for a configured native target.
// Register all targets before serving relay requests.
func (p *Peers) RegisterConnector(id string, dial func(context.Context, string) (net.Conn, error)) {
	p.connectors[id] = dial
}

// Claim publishes the owner of the authenticated connector channel. Its
// lease is separate from application agent leases. Fencing a replica closes
// the corresponding machine channel and its native streams.
func (p *Peers) Claim(ctx context.Context, id string, fence context.CancelFunc) (string, func(), error) {
	key := connectorPrefix + id
	held, err := p.claim(ctx, key, 0)
	if err != nil {
		return "", nil, err
	}
	renewing, cancel := context.WithCancel(ctx)
	go p.maintain(renewing, key, held, fence)
	return held.epoch, func() {
		cancel()
		p.release(key, held)
	}, nil
}

// Dial locates the owner and opens a byte stream. The native caller keeps its
// API-server certificate checks and TLS handshake above this transport.
func (p *Peers) Dial(ctx context.Context, id string, local func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	key := connectorPrefix + id
	active, err := p.lookup(ctx, key)
	if err != nil {
		return nil, err
	}
	if active.address == p.address {
		return p.openOwnedConnector(ctx, key, active.epoch, local)
	}
	ip, err := netip.ParseAddr(active.address)
	if err != nil || ip.IsUnspecified() || ip.Zone() != "" {
		return nil, ErrNotConnected
	}
	address := "wss://" + net.JoinHostPort(ip.String(), p.port) + connectorPeerPath + url.PathEscape(id)
	opening, cancel := context.WithTimeout(ctx, ownerTimeout)
	defer cancel()
	ws, response, err := websocket.Dial(opening, address, &websocket.DialOptions{
		HTTPClient: p.client, HTTPHeader: http.Header{ownerHeader: []string{active.epoch}},
	})
	if err != nil {
		if response != nil && response.StatusCode == http.StatusServiceUnavailable {
			return nil, ErrNotConnected
		}
		return nil, fmt.Errorf("open connector relay: %w", err)
	}
	// DialContext governs setup only. The returned stream stays alive until
	// the peer closes it or the caller closes its native transport.
	conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	ws.SetReadLimit(int64(peerFrameLimit))
	return conn, nil
}

// openOwnedConnector prevents a replacement owner from being installed
// while the configured connector opens the stream.
func (p *Peers) openOwnedConnector(ctx context.Context, key, epoch string, dial func(context.Context, string) (net.Conn, error)) (net.Conn, error) {
	held, release, err := p.hold(ctx, key, epoch)
	if err != nil {
		return nil, err
	}
	defer release()
	conn, err := dial(held, epoch)
	if err != nil {
		return nil, err
	}
	if err := held.Err(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return conn, nil
}

func (p *Peers) relayConnector(w http.ResponseWriter, r *http.Request) {
	if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
		http.Error(w, "peer certificate required", http.StatusUnauthorized)
		return
	}
	id := r.PathValue("connector")
	dial, configured := p.connectors[id]
	if !configured {
		http.NotFound(w, r)
		return
	}
	if r.Header.Get("Upgrade") != "websocket" {
		http.Error(w, "WebSocket required", http.StatusBadRequest)
		return
	}
	epoch := r.Header.Get(ownerHeader)
	if epoch == "" {
		http.Error(w, "channel ownership changed", http.StatusServiceUnavailable)
		return
	}
	raw, err := p.openOwnedConnector(r.Context(), connectorPrefix+id, epoch, dial)
	if err != nil {
		if errors.Is(err, ErrNotConnected) {
			http.Error(w, "channel ownership changed", http.StatusServiceUnavailable)
			return
		}
		http.Error(w, "the owner could not open the connector stream", http.StatusBadGateway)
		return
	}
	defer func() { _ = raw.Close() }()

	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = ws.CloseNow() }()
	peer := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	defer func() { _ = peer.Close() }()
	ws.SetReadLimit(int64(peerFrameLimit))
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		_, _ = io.Copy(raw, peer)
		_ = raw.Close()
	}()
	_, _ = io.Copy(peer, raw)
	_ = ws.CloseNow()
	<-finished
}
