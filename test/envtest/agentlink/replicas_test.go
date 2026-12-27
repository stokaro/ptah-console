package agentlink_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/stokaro/ptah-console/internal/agentlink"
	"github.com/stokaro/ptah-console/internal/auth/session"
	"github.com/stokaro/ptah-console/internal/connector"
	agentv1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/agent/v1"
	"github.com/stokaro/ptah-console/internal/postgres"
)

func TestAgentRequestsCrossReplicasAndRevokedOwnersAreFenced(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	db, installation := relayDatabase(t)
	first := newWorld(t, "23e56c90-a384-40b8-beb3-c33a60faa832")
	replica := *first
	replica.hub = agentlink.NewHub(plane.Admin, first.key.Namespace, first.clock.now, nil)

	relayTLS, clientTLS := peerCertificates(t)
	firstRelay := httptest.NewUnstartedServer(nil)
	t.Cleanup(firstRelay.Close)
	port := firstRelay.Listener.Addr().(*net.TCPAddr).Port
	firstPeers, err := agentlink.NewPeers(db, installation, 1, "127.0.0.1", port, clientTLS)
	c.Assert(err, qt.IsNil)
	secondPeers, err := agentlink.NewPeers(db, installation, 1, "127.0.0.2", port, clientTLS)
	c.Assert(err, qt.IsNil)
	first.hub.SetPeers(firstPeers)
	replica.hub.SetPeers(secondPeers)
	firstRelay.Config.Handler = firstPeers.Handler(first.hub)
	firstRelay.TLS = relayTLS
	firstRelay.StartTLS()

	file := &credentialFile{}
	file.set(first.issue())
	run := first.open(file, 1)
	eventually(t, "the second replica received the agent's identity", replica.answersWhoAmI)
	routed := replica.whoAmI()
	c.Assert(routed, qt.HasLen, 1)
	c.Assert(routed[0].GetWhoAmI().GetUsername(), qt.Equals, "ptah-console:prod:alex")

	// Refuse a peer whose certificate or ownership epoch is missing.
	url := firstRelay.URL + "/agent-relay/v1/" + first.uid
	noCertificate := clientTLS.Clone()
	noCertificate.Certificates = nil
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(nil))
	c.Assert(err, qt.IsNil)
	untrusted := &http.Transport{TLSClientConfig: noCertificate}
	t.Cleanup(untrusted.CloseIdleConnections)
	_, err = (&http.Client{Transport: untrusted}).Do(request)
	c.Assert(err, qt.IsNotNil)
	trusted := &http.Transport{TLSClientConfig: clientTLS}
	t.Cleanup(trusted.CloseIdleConnections)
	request, err = http.NewRequestWithContext(t.Context(), http.MethodPost, url, bytes.NewReader(nil))
	c.Assert(err, qt.IsNil)
	request.Header.Set("Ptah-Channel-Owner", "an-obsolete-epoch")
	refused, err := (&http.Client{Transport: trusted}).Do(request)
	c.Assert(err, qt.IsNil)
	_ = refused.Body.Close()
	c.Assert(refused.StatusCode, qt.Equals, http.StatusServiceUnavailable)

	generation, err := agentlink.Raise(t.Context(), plane.Admin, first.key)
	c.Assert(err, qt.IsNil)
	c.Assert(generation, qt.Equals, int64(2))
	stale, err := replica.hub.Send(t.Context(), first.uid, &agentv1.Request{
		Envelope: &agentv1.Envelope{AccountId: "alex", Deadline: durationpb.New(10 * time.Second), SentAt: timestamppb.Now()},
		Action:   &agentv1.Request_WhoAmI{WhoAmI: &agentv1.WhoAmIRequest{}},
	})
	drain(stale)
	c.Assert(err, qt.ErrorIs, agentlink.ErrNotConnected)
	select {
	case <-run.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the old replica did not close the fenced channel")
	}
	c.Assert(replica.hub.Connected(first.uid), qt.IsFalse)
	run = first.open(file, 2)
	eventually(t, "the agent reconnected without replaying a request", replica.answersWhoAmI)
	replica.hub.End(first.uid)
	select {
	case <-run.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the old replica did not close the ended channel")
	}
	c.Assert(replica.hub.Connected(first.uid), qt.IsFalse)
	run.cancel()
}

func TestConnectorRelayCarriesNativeTLSAndClosesWhenFenced(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	db, installation := relayDatabase(t)
	relayTLS, peerTLS := peerCertificates(t)
	nativeServer, nativeClient := peerCertificates(t)
	nativeServer.ClientAuth = tls.NoClientCert
	nativeClient.Certificates = nil
	api := httptest.NewUnstartedServer(http.HandlerFunc(nativeEndpoint))
	api.TLS = nativeServer
	api.StartTLS()
	t.Cleanup(api.Close)
	relayServer := httptest.NewUnstartedServer(nil)
	t.Cleanup(relayServer.Close)
	port := relayServer.Listener.Addr().(*net.TCPAddr).Port
	first, err := agentlink.NewPeers(db, installation, 1, "127.0.0.1", port, peerTLS)
	c.Assert(err, qt.IsNil)
	second, err := agentlink.NewPeers(db, installation, 1, "127.0.0.2", port, peerTLS)
	c.Assert(err, qt.IsNil)

	const target = "private-api"
	startConnector(t, first, target, api.Listener.Addr().String())
	relayServer.Config.Handler = first.Handler(nil)
	relayServer.TLS = relayTLS
	relayServer.StartTLS()

	unexpectedLocal := func(context.Context, string) (net.Conn, error) { return nil, agentlink.ErrNotConnected }
	opening, done := context.WithCancel(t.Context())
	var stream net.Conn
	eventually(t, "the native connector opened from the peer", func() bool {
		var err error
		stream, err = second.Dial(opening, target, unexpectedLocal)
		return err == nil
	})
	done()
	native := tls.Client(stream, nativeClient)
	t.Cleanup(func() { _ = native.Close() })
	c.Assert(native.SetDeadline(time.Now().Add(10*time.Second)), qt.IsNil)
	c.Assert(native.HandshakeContext(t.Context()), qt.IsNil)
	_, err = io.WriteString(native, "GET / HTTP/1.1\r\nHost: console-peer\r\nAuthorization: Bearer native-test\r\n\r\n")
	c.Assert(err, qt.IsNil)
	reader := bufio.NewReader(native)
	response, err := http.ReadResponse(reader, nil)
	c.Assert(err, qt.IsNil)
	data, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	c.Assert(err, qt.IsNil)
	c.Assert(response.StatusCode, qt.Equals, http.StatusOK)
	c.Assert(string(data), qt.Equals, "native TLS stayed intact across replicas")

	// Moving the lease to another replica ends the existing byte stream.
	replacement, stopReplacement := context.WithCancel(t.Context())
	t.Cleanup(stopReplacement)
	_, releaseReplacement, err := second.Claim(replacement, target, stopReplacement)
	c.Assert(err, qt.IsNil)
	t.Cleanup(releaseReplacement)
	c.Assert(native.SetReadDeadline(time.Now().Add(5*time.Second)), qt.IsNil)
	_, err = reader.ReadByte()
	c.Assert(err, qt.ErrorIs, io.EOF)
}

func relayDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()
	path := os.Getenv("PTAH_TEST_SESSION_DATABASE_FILE")
	if path == "" {
		t.Skip("set PTAH_TEST_SESSION_DATABASE_FILE for the PostgreSQL relay integration test")
	}
	c := qt.New(t)
	db, err := postgres.Open(t.Context(), path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = db.Close() })
	installation := "relay-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	_, err = session.NewPostgresStore(t.Context(), db, installation, 1, "same-revision", session.Options{})
	c.Assert(err, qt.IsNil)
	return db, installation
}

func drain(pending *agentlink.Pending) {
	if pending != nil {
		for range pending.Results {
		}
	}
}

func nativeEndpoint(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "Bearer native-test" {
		http.Error(w, "missing the native credential", http.StatusUnauthorized)
		return
	}
	_, _ = io.WriteString(w, "native TLS stayed intact across replicas")
}

func startConnector(t *testing.T, peers *agentlink.Peers, target, apiAddress string) {
	t.Helper()
	c := qt.New(t)
	secret, verifier, err := connector.IssueCredential()
	c.Assert(err, qt.IsNil)
	published, err := connector.NewHub(t.Context(), apiAddress, verifier, time.Now().Add(time.Hour))
	c.Assert(err, qt.IsNil)
	t.Cleanup(published.Close)
	published.UseReplica(target, peers)
	peers.RegisterConnector(target, published.DialOwned)
	mux := http.NewServeMux()
	for pattern, handler := range published.Pages(target) {
		mux.Handle(pattern, handler)
	}
	public := httptest.NewTLSServer(mux)
	t.Cleanup(public.Close)
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.pem")
	credentialPath := filepath.Join(dir, "credential")
	c.Assert(os.WriteFile(caPath, pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: public.Certificate().Raw,
	}), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(credentialPath, []byte(secret), 0o600), qt.IsNil)
	machine, stopMachine := context.WithCancel(t.Context())
	stopped := make(chan error, 1)
	go func() {
		stopped <- connector.Run(machine, connector.Options{
			ConsoleURL: public.URL, ConsoleCA: caPath, TargetID: target,
			APIAddress: apiAddress, Credential: credentialPath,
		})
	}()
	t.Cleanup(func() {
		stopMachine()
		c.Assert(<-stopped, qt.IsNil)
	})
}

func peerCertificates(t *testing.T) (server, client *tls.Config) {
	t.Helper()
	c := qt.New(t)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	c.Assert(err, qt.IsNil)
	now := time.Now()
	ca := &x509.Certificate{
		SerialNumber: big.NewInt(1), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, ca, ca, public, private)
	c.Assert(err, qt.IsNil)
	root, err := x509.ParseCertificate(der)
	c.Assert(err, qt.IsNil)
	roots := x509.NewCertPool()
	roots.AddCert(root)
	leafPublic, leafPrivate, err := ed25519.GenerateKey(rand.Reader)
	c.Assert(err, qt.IsNil)
	leaf := &x509.Certificate{
		SerialNumber: big.NewInt(2), NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
		DNSNames: []string{"console-peer"}, KeyUsage: x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leaf, root, leafPublic, private)
	c.Assert(err, qt.IsNil)
	cert := tls.Certificate{Certificate: [][]byte{leafDER}, PrivateKey: leafPrivate}
	return &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert},
			ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: roots},
		&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{cert}, ServerName: "console-peer", RootCAs: roots}
}
