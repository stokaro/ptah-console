package connector

// White-box testing required: the public dialer sends only valid invitations.
// The tests submit expired and replayed invitations to the receiver.

import (
	"io"
	"net"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"github.com/hashicorp/yamux"
)

func TestAnInvitationCannotBeReusedAcrossChannelsOrStreams(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	linkID := channelID{1}
	first := testLink(t)
	opens, accepts := testStreams(t, first)
	current := streamInvitation(linkID, opens.StreamID(), time.Now().Add(ticketLifetime))
	writeInvitation(t, opens, current)
	_, err := readInvitation(accepts, linkID)
	c.Assert(err, qt.IsNil)

	opens, accepts = testStreams(t, first)
	writeInvitation(t, opens, current)
	_, err = readInvitation(accepts, linkID)
	c.Assert(err, qt.ErrorMatches, "connector: invitation belongs to a different stream")

	opens, accepts = testStreams(t, testLink(t))
	c.Assert(opens.StreamID(), qt.Equals, uint32(1))
	writeInvitation(t, opens, current)
	_, err = readInvitation(accepts, channelID{2})
	c.Assert(err, qt.ErrorMatches, "connector: invitation belongs to a different stream")
}

func TestAnExpiredInvitationCannotOpenAStream(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	id := channelID{1}
	opens, accepts := testStreams(t, testLink(t))
	writeInvitation(t, opens, streamInvitation(id, opens.StreamID(), time.Now().Add(-time.Second)))
	_, err := readInvitation(accepts, id)
	c.Assert(err, qt.ErrorMatches, "connector: invalid invitation expiry")
}

func TestTheStreamLimitIncludesStreamsWaitingForTheirPeerToClose(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	link := testLink(t)
	active := &channel{session: link.client}
	streams := make([]*yamux.Stream, 0, maxStreams)
	for range maxStreams {
		stream, err := active.openStream(t.Context())
		c.Assert(err, qt.IsNil)
		streams = append(streams, stream)
		_, err = link.server.AcceptStreamWithContext(t.Context())
		c.Assert(err, qt.IsNil)
	}
	c.Assert(streams[0].Close(), qt.IsNil)
	_, err := active.openStream(t.Context())
	c.Assert(err, qt.ErrorMatches, "connector: all streams are in use")
}

type testMux struct {
	client *yamux.Session
	server *yamux.Session
}

func testLink(t *testing.T) testMux {
	t.Helper()
	c := qt.New(t)
	a, b := net.Pipe()
	t.Cleanup(func() {
		_ = a.Close()
		_ = b.Close()
	})
	client, err := yamux.Client(a, muxConfig())
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = client.Close() })
	server, err := yamux.Server(b, muxConfig())
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = server.Close() })
	return testMux{client: client, server: server}
}

func testStreams(t *testing.T, link testMux) (*yamux.Stream, *yamux.Stream) {
	t.Helper()
	c := qt.New(t)
	opens, err := link.client.OpenStream()
	c.Assert(err, qt.IsNil)
	accepts, err := link.server.AcceptStreamWithContext(t.Context())
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() {
		_ = opens.Close()
		_ = accepts.Close()
	})
	return opens, accepts
}

func writeInvitation(t *testing.T, stream io.Writer, invitation [28]byte) {
	t.Helper()
	_, err := stream.Write(invitation[:])
	qt.New(t).Assert(err, qt.IsNil)
}
