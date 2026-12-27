package connector

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/hashicorp/yamux"
)

const (
	channelProtocol = "ptah-console-connector-v1"
	maxStreams      = 16
	ticketLifetime  = 15 * time.Second
	frameLimit      = 1 << 20
	streamReady     = 1
)

type channelID [16]byte

// An invitation belongs to one channel and one Yamux stream. The stream ID
// cannot be reused on that channel. A reconnected channel has a fresh ID.
func streamInvitation(id channelID, streamID uint32, expiresAt time.Time) [28]byte {
	var frame [28]byte
	copy(frame[:16], id[:])
	binary.BigEndian.PutUint32(frame[16:20], streamID)
	binary.BigEndian.PutUint64(frame[20:28], uint64(expiresAt.UnixMilli())) // #nosec G115 -- invitations are issued at the current UTC time.
	return frame
}

func readInvitation(stream *yamux.Stream, id channelID) (time.Time, error) {
	_ = stream.SetReadDeadline(time.Now().Add(ticketLifetime))
	var frame [28]byte
	if _, err := io.ReadFull(stream, frame[:]); err != nil {
		return time.Time{}, err
	}
	if channelID(frame[:16]) != id || binary.BigEndian.Uint32(frame[16:20]) != stream.StreamID() {
		return time.Time{}, errors.New("connector: invitation belongs to a different stream")
	}
	now := time.Now()
	expires := time.UnixMilli(int64(binary.BigEndian.Uint64(frame[20:28]))) // #nosec G115 -- the signed deadline is checked against the current time.
	if !now.Before(expires) || expires.After(now.Add(2*ticketLifetime)) {
		return time.Time{}, errors.New("connector: invalid invitation expiry")
	}
	return expires, nil
}

func writeChannelID(conn net.Conn, id channelID) error {
	_ = conn.SetWriteDeadline(time.Now().Add(ticketLifetime))
	defer func() { _ = conn.SetWriteDeadline(time.Time{}) }()
	_, err := conn.Write(id[:])
	return err
}

func readChannelID(conn net.Conn) (channelID, error) {
	_ = conn.SetReadDeadline(time.Now().Add(ticketLifetime))
	defer func() { _ = conn.SetReadDeadline(time.Time{}) }()
	var id channelID
	_, err := io.ReadFull(conn, id[:])
	return id, err
}

func muxConfig() *yamux.Config {
	config := yamux.DefaultConfig()
	config.AcceptBacklog = maxStreams
	config.StreamOpenTimeout = ticketLifetime
	config.StreamCloseTimeout = ticketLifetime
	config.LogOutput = io.Discard
	return config
}

// carrier gives the multiplexer a byte stream with bounded WebSocket frames
// and closes it without waiting for a peer to complete a closing handshake.
type carrier struct {
	net.Conn
	socket *websocket.Conn
	once   sync.Once
}

func newCarrier(ctx context.Context, socket *websocket.Conn) *carrier {
	conn := websocket.NetConn(ctx, socket, websocket.MessageBinary)
	socket.SetReadLimit(frameLimit)
	return &carrier{Conn: conn, socket: socket}
}

func (c *carrier) Close() error {
	c.once.Do(func() {
		_ = c.socket.CloseNow()
		_ = c.Conn.Close()
	})
	return nil
}
