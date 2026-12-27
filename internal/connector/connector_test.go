package connector_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	qt "github.com/frankban/quicktest"

	"github.com/stokaro/ptah-console/internal/connector"
)

func TestConnectorCarriesVerifiedTLSOnlyToItsFixedAPI(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	type observation struct {
		authorization string
		tls           bool
	}
	var observed atomic.Pointer[observation]
	var received atomic.Int32
	api := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		received.Add(1)
		observed.Store(&observation{authorization: r.Header.Get("Authorization"), tls: r.TLS != nil})
		_, _ = io.WriteString(w, "private API")
	}))
	t.Cleanup(api.Close)
	secret, verifier, err := connector.IssueCredential()
	c.Assert(err, qt.IsNil)
	hub, err := connector.NewHub(t.Context(), "example.com:443", verifier, time.Now().Add(time.Hour))
	c.Assert(err, qt.IsNil)
	t.Cleanup(hub.Close)
	mux := http.NewServeMux()
	for pattern, handler := range hub.Pages("production") {
		mux.Handle(pattern, handler)
	}
	console := httptest.NewTLSServer(mux)
	t.Cleanup(console.Close)
	dir := t.TempDir()
	caFile, credentialFile := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "credential")
	c.Assert(os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{
		Type: "CERTIFICATE", Bytes: console.Certificate().Raw,
	}), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(credentialFile, []byte(secret), 0o600), qt.IsNil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- connector.Run(ctx, connector.Options{
			ConsoleURL: console.URL, ConsoleCA: caFile, TargetID: "production",
			APIAddress: strings.TrimPrefix(api.URL, "https://"), Credential: credentialFile,
		})
	}()
	t.Cleanup(func() {
		cancel()
		c.Assert(<-done, qt.IsNil)
	})
	roots := x509.NewCertPool()
	roots.AddCert(api.Certificate())
	transport := apiTransport(hub, roots, "")
	defer transport.CloseIdleConnections()
	browser := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/", nil)
	c.Assert(err, qt.IsNil)
	request.Header.Set("Authorization", "Bearer native-user-token")
	response, err := browser.Do(request)
	c.Assert(err, qt.IsNil)
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	c.Assert(err, qt.IsNil)
	c.Assert(response.StatusCode, qt.Equals, http.StatusOK)
	c.Assert(string(body), qt.Equals, "private API")
	c.Assert(received.Load(), qt.Equals, int32(1))
	seen := observed.Load()
	c.Assert(seen, qt.IsNotNil)
	c.Assert(seen.authorization, qt.Equals, "Bearer native-user-token")
	c.Assert(seen.tls, qt.IsTrue)
	untrusted := apiTransport(hub, x509.NewCertPool(), "")
	defer untrusted.CloseIdleConnections()
	_, err = (&http.Client{Transport: untrusted, Timeout: 5 * time.Second}).Do(request)
	c.Assert(err, qt.ErrorMatches, ".*certificate signed by unknown authority.*")
	wrongName := apiTransport(hub, roots, "unexpected.invalid")
	defer wrongName.CloseIdleConnections()
	_, err = (&http.Client{Transport: wrongName, Timeout: 5 * time.Second}).Do(request)
	c.Assert(err, qt.ErrorMatches, ".*certificate is valid for .*not unexpected.invalid.*")
	c.Assert(received.Load(), qt.Equals, int32(1))
	_, err = hub.DialContext(t.Context(), "tcp", "example.net:443")
	c.Assert(err, qt.ErrorMatches, "connector: refused a different destination")
	hub.Close()
	transport.CloseIdleConnections()
	_, err = browser.Do(request)
	c.Assert(err, qt.ErrorMatches, ".*context canceled")
}

func apiTransport(hub *connector.Hub, roots *x509.CertPool, name string) *http.Transport {
	return &http.Transport{
		DialContext:     hub.DialContext,
		TLSClientConfig: &tls.Config{RootCAs: roots, ServerName: name, MinVersion: tls.VersionTLS12},
	}
}

func TestMachineChannelRequiresOneCredentialAndRefusesBrowserRequests(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	secret, verifier, err := connector.IssueCredential()
	c.Assert(err, qt.IsNil)
	wrong, _, err := connector.IssueCredential()
	c.Assert(err, qt.IsNil)
	hub, err := connector.NewHub(t.Context(), "example.com:443", verifier, time.Now().Add(time.Hour))
	c.Assert(err, qt.IsNil)
	t.Cleanup(hub.Close)
	console := serveHub(t, "production", hub)
	for _, row := range []struct {
		name string
		id   string
		hdr  http.Header
		want int
	}{
		{name: "missing credential", id: "production", want: http.StatusUnauthorized},
		{name: "different credential", id: "production", hdr: machineHeader(wrong), want: http.StatusUnauthorized},
		{name: "different target", id: "other", hdr: machineHeader(secret), want: http.StatusNotFound},
		{
			name: "browser origin", id: "production", want: http.StatusUnauthorized,
			hdr: http.Header{"Authorization": {"Bearer " + secret}, "Origin": {"https://console.example.com"}},
		},
		{
			name: "ambiguous credentials", id: "production", want: http.StatusUnauthorized,
			hdr: http.Header{"Authorization": {"Bearer " + secret, "Bearer " + wrong}},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, status := dialMachine(t, console, row.id, row.hdr)
			qt.New(t).Assert(status, qt.Equals, row.want)
		})
	}

	link, status := dialMachine(t, console, "production", machineHeader(secret))
	c.Assert(status, qt.Equals, http.StatusSwitchingProtocols)
	c.Assert(link, qt.IsNotNil)
	c.Assert(link.Subprotocol(), qt.Equals, "ptah-console-connector-v1")
}

func TestRevokedAndExpiredCredentialsCannotReconnect(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	oldSecret, oldVerifier, err := connector.IssueCredential()
	c.Assert(err, qt.IsNil)
	newSecret, newVerifier, err := connector.IssueCredential()
	c.Assert(err, qt.IsNil)
	now := time.Now()
	oldHub, err := connector.NewHub(t.Context(), "example.com:443", oldVerifier, now.Add(time.Hour))
	c.Assert(err, qt.IsNil)
	t.Cleanup(oldHub.Close)
	expiredHub, err := connector.NewHub(t.Context(), "example.com:443", oldVerifier, now.Add(-time.Hour))
	c.Assert(err, qt.IsNil)
	t.Cleanup(expiredHub.Close)
	freshHub, err := connector.NewHub(t.Context(), "example.com:443", newVerifier, now.Add(time.Hour))
	c.Assert(err, qt.IsNil)
	t.Cleanup(freshHub.Close)
	old := serveHub(t, "production", oldHub)
	expired := serveHub(t, "production", expiredHub)
	fresh := serveHub(t, "production", freshHub)

	link, status := dialMachine(t, old, "production", machineHeader(oldSecret))
	c.Assert(status, qt.Equals, http.StatusSwitchingProtocols)
	c.Assert(link, qt.IsNotNil)
	read, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	message, _, err := link.Read(read)
	c.Assert(err, qt.IsNil)
	c.Assert(message, qt.Equals, websocket.MessageBinary)
	oldHub.Close()
	_, _, err = link.Read(read)
	c.Assert(err, qt.IsNotNil)
	c.Assert(read.Err(), qt.IsNil)

	for _, row := range []struct {
		name   string
		server *httptest.Server
	}{
		{name: "revoked", server: old},
		{name: "expired", server: expired},
		{name: "replaced", server: fresh},
	} {
		t.Run(row.name, func(t *testing.T) {
			_, status := dialMachine(t, row.server, "production", machineHeader(oldSecret))
			qt.New(t).Assert(status, qt.Equals, http.StatusUnauthorized)
		})
	}
	_, status = dialMachine(t, fresh, "production", machineHeader(newSecret))
	c.Assert(status, qt.Equals, http.StatusSwitchingProtocols)
}

func serveHub(t *testing.T, id string, hub *connector.Hub) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for pattern, handler := range hub.Pages(id) {
		mux.Handle(pattern, handler)
	}
	console := httptest.NewTLSServer(mux)
	t.Cleanup(console.Close)
	return console
}

func machineHeader(secret string) http.Header {
	return http.Header{"Authorization": {"Bearer " + secret}}
}

func dialMachine(t *testing.T, console *httptest.Server, id string, header http.Header) (*websocket.Conn, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	wire, response, err := websocket.Dial(ctx, console.URL+connector.ChannelPath(id), &websocket.DialOptions{
		HTTPClient: console.Client(), HTTPHeader: header, Subprotocols: []string{"ptah-console-connector-v1"},
	})
	if err != nil {
		qt.New(t).Assert(response, qt.IsNotNil)
		return nil, response.StatusCode
	}
	t.Cleanup(func() { _ = wire.CloseNow() })
	return wire, response.StatusCode
}
