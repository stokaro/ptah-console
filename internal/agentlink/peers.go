package agentlink

import (
	"bytes"
	"context"
	"crypto/tls"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/netip"
	"strconv"
	"time"

	"github.com/stokaro/ptah-operator/pkg/planread"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/agent/v1"
)

const (
	peerPath       = "/agent-relay/v1/"
	leaseDuration  = 8 * time.Second
	renewInterval  = 2 * time.Second
	ownerTimeout   = 2 * time.Second
	ownerHeader    = "Ptah-Channel-Owner"
	requestHeader  = "Ptah-Agent-Request"
	peerFrameLimit = int(planread.MaxPlanBytes) + 1<<20
)

type owner struct {
	address string
	epoch   string
}

// Peers locates the current owner of each cluster's channel. It relays
// in-flight requests over mutual TLS. PostgreSQL holds only ownership,
// never a request, a result, or a queue for replay after a failure.
type Peers struct {
	db           *sql.DB
	installation string
	generation   int64
	address      string
	port         string
	client       *http.Client
	connectors   map[string]func(context.Context, string) (net.Conn, error)
}

// NewPeers configures the advertised Pod IP, port and peer client TLS.
func NewPeers(db *sql.DB, installation string, generation int64, address string, port int, tlsConfig *tls.Config) (*Peers, error) {
	ip, err := netip.ParseAddr(address)
	if err != nil || ip.IsUnspecified() || ip.Zone() != "" || port < 1 || port > 65535 {
		return nil, errors.New("agent relay: needs an advertised Pod IP and TCP port")
	}
	if tlsConfig == nil || tlsConfig.InsecureSkipVerify || tlsConfig.RootCAs == nil || tlsConfig.ServerName == "" ||
		len(tlsConfig.Certificates) == 0 {
		return nil, errors.New("agent relay: needs mutually authenticated TLS")
	}
	return &Peers{
		db: db, installation: installation, generation: generation, address: ip.String(), port: strconv.Itoa(port),
		connectors: make(map[string]func(context.Context, string) (net.Conn, error)),
		client: &http.Client{
			Transport:     &http.Transport{TLSClientConfig: tlsConfig.Clone(), ResponseHeaderTimeout: 10 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

func (p *Peers) claim(ctx context.Context, connection string, generation uint64) (owner, error) {
	if generation > math.MaxInt64 {
		return owner{}, ErrNotConnected
	}
	epoch, err := newRequestID()
	if err != nil {
		return owner{}, err
	}
	write, cancel := context.WithTimeout(ctx, ownerTimeout)
	defer cancel()
	err = p.db.QueryRowContext(write, `
		INSERT INTO ptah_state.channel_owners (installation, generation, connection, channel_generation, address, epoch, expires_at)
		SELECT active.id, $2, $3, $4, $5, $6, now()+make_interval(secs=>$7)
		FROM ptah_state.installations AS active WHERE active.id = $1 AND active.generation = $2
		ON CONFLICT (installation, connection) DO UPDATE SET
		    generation = EXCLUDED.generation, channel_generation = EXCLUDED.channel_generation,
		    address = EXCLUDED.address, epoch = EXCLUDED.epoch, expires_at = EXCLUDED.expires_at
		WHERE ptah_state.channel_owners.generation <= EXCLUDED.generation
		  AND ptah_state.channel_owners.channel_generation <= EXCLUDED.channel_generation
		RETURNING epoch
	`, p.installation, p.generation, connection, int64(generation), p.address, epoch, leaseDuration.Seconds()).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotConnected
	}
	return owner{address: p.address, epoch: epoch}, err
}

func (p *Peers) lookup(ctx context.Context, connection string) (owner, error) {
	read, cancel := context.WithTimeout(ctx, ownerTimeout)
	defer cancel()
	var current owner
	err := p.db.QueryRowContext(read, `
		SELECT channel.address, channel.epoch
		FROM ptah_state.channel_owners AS channel JOIN ptah_state.installations AS active
		  ON channel.installation = active.id AND channel.generation = active.generation
		WHERE active.id = $1 AND active.generation = $2 AND channel.connection = $3 AND channel.expires_at > now()
	`, p.installation, p.generation, connection).Scan(&current.address, &current.epoch)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotConnected
	}
	return current, err
}

// hold keeps a replacement owner from being installed while a frame is
// dispatched. It holds no database lock while waiting for the result.
func (p *Peers) hold(ctx context.Context, connection, epoch string) (context.Context, func(), error) {
	bounded, cancel := context.WithTimeout(ctx, ownerTimeout)
	tx, err := p.db.BeginTx(bounded, nil)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	release := func() { _ = tx.Rollback(); cancel() }
	var current string
	err = tx.QueryRowContext(bounded, `
		SELECT channel.epoch FROM ptah_state.channel_owners AS channel
		JOIN ptah_state.installations AS active
		  ON channel.installation = active.id AND channel.generation = active.generation
		WHERE active.id = $1 AND active.generation = $2 AND channel.connection = $3
		  AND channel.epoch = $4 AND channel.address = $5 AND channel.expires_at > now()
		FOR SHARE OF channel, active
	`, p.installation, p.generation, connection, epoch, p.address).Scan(&current)
	if err != nil {
		release()
		if errors.Is(err, sql.ErrNoRows) {
			err = ErrNotConnected
		}
		return nil, nil, err
	}
	return bounded, release, nil
}

func (p *Peers) maintain(ctx context.Context, connection string, held owner, end context.CancelFunc) {
	ticker := time.NewTicker(renewInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			write, cancel := context.WithTimeout(ctx, ownerTimeout)
			var epoch string
			err := p.db.QueryRowContext(write, `
				UPDATE ptah_state.channel_owners AS channel SET expires_at = now()+make_interval(secs=>$5)
				FROM ptah_state.installations AS active
				WHERE channel.installation = $1 AND channel.generation = $2 AND channel.connection = $3
				    AND channel.epoch = $4 AND channel.expires_at > now()
				    AND active.id = channel.installation AND active.generation = channel.generation
				RETURNING channel.epoch
			`, p.installation, p.generation, connection, held.epoch, leaseDuration.Seconds()).Scan(&epoch)
			cancel()
			if err != nil {
				end()
				return
			}
		}
	}
}

func (p *Peers) release(connection string, held owner) {
	ctx, cancel := context.WithTimeout(context.Background(), ownerTimeout)
	defer cancel()
	_, _ = p.db.ExecContext(ctx, `
		DELETE FROM ptah_state.channel_owners
		WHERE installation = $1 AND generation = $2 AND connection = $3 AND epoch = $4
	`, p.installation, p.generation, connection, held.epoch)
}

func (p *Peers) end(connection string) {
	ctx, cancel := context.WithTimeout(context.Background(), ownerTimeout)
	defer cancel()
	_, _ = p.db.ExecContext(ctx, `
		DELETE FROM ptah_state.channel_owners WHERE installation = $1 AND generation = $2 AND connection = $3
	`, p.installation, p.generation, connection)
}

// Handler serves peers on a listener that requires TLS client certificates.
func (p *Peers) Handler(hub *Hub) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+connectorPeerPath+"{connector}", p.relayConnector)
	if hub != nil {
		mux.Handle("POST "+peerPath+"{connection}", p.relayAgent(hub))
	}
	return mux
}

func (p *Peers) relayAgent(hub *Hub) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 {
			http.Error(w, "peer certificate required", http.StatusUnauthorized)
			return
		}
		connection := r.PathValue("connection")
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, int64(peerFrameLimit)))
		request := &agentv1.Request{}
		if err != nil || proto.Unmarshal(body, request) != nil {
			http.Error(w, "invalid agent request", http.StatusBadRequest)
			return
		}
		active, err := p.lookup(r.Context(), connection)
		if err != nil || active.address != p.address || active.epoch != r.Header.Get(ownerHeader) {
			http.Error(w, "channel ownership changed", http.StatusServiceUnavailable)
			return
		}
		pending, err := hub.sendLocal(r.Context(), connection, active.epoch, request)
		if err != nil {
			status := http.StatusServiceUnavailable
			if errors.Is(err, ErrLost) {
				status = http.StatusBadGateway
			}
			http.Error(w, "the owner could not send the request", status)
			return
		}
		controller := http.NewResponseController(w)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set(requestHeader, pending.ID)
		w.WriteHeader(http.StatusOK)
		if err := controller.Flush(); err != nil {
			return
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case result, ok := <-pending.Results:
				if !ok || writeResult(w, result) != nil || controller.Flush() != nil {
					return
				}
			}
		}
	})
}

func writeResult(w io.Writer, result *agentv1.Result) error {
	frame, err := proto.Marshal(result)
	if err != nil {
		return err
	}
	if len(frame) > peerFrameLimit {
		return errors.New("agent relay: result exceeds frame limit")
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(frame))) // #nosec G115 -- frame size was checked.
	if _, err := w.Write(header[:]); err != nil {
		return err
	}
	_, err = w.Write(frame)
	return err
}

func (p *Peers) forward(ctx context.Context, active owner, connection string, input *agentv1.Request) (*Pending, error) {
	ip, err := netip.ParseAddr(active.address)
	if err != nil || ip.IsUnspecified() || ip.Zone() != "" {
		return nil, ErrNotConnected
	}
	data, err := proto.Marshal(input)
	if err != nil {
		return nil, err
	}
	address := "https://" + net.JoinHostPort(ip.String(), p.port) + peerPath + connection
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, address, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	request.Header.Set(ownerHeader, active.epoch)
	response, err := p.client.Do(request) // #nosec G704 -- peers are restricted to literal addresses and authenticated by mutual TLS.
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrLost, err)
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		switch response.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusServiceUnavailable:
			return nil, ErrNotConnected
		default:
			return nil, ErrLost
		}
	}
	out := make(chan *agentv1.Result)
	go readResults(ctx, response.Body, out)
	return &Pending{ID: response.Header.Get(requestHeader), Results: out}, nil
}

func readResults(ctx context.Context, reader io.ReadCloser, out chan<- *agentv1.Result) {
	defer close(out)
	defer func() { _ = reader.Close() }()
	for {
		var header [4]byte
		if _, err := io.ReadFull(reader, header[:]); err != nil {
			return
		}
		size := binary.BigEndian.Uint32(header[:])
		if uint64(size) > uint64(peerFrameLimit) {
			return
		}
		frame := make([]byte, size)
		if _, err := io.ReadFull(reader, frame); err != nil {
			return
		}
		result := &agentv1.Result{}
		if err := proto.Unmarshal(frame, result); err != nil {
			return
		}
		select {
		case out <- result:
		case <-ctx.Done():
			return
		}
	}
}
