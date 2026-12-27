package hosted_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"

	"github.com/stokaro/ptah-console/internal/auth/oidc/oidctest"
	"github.com/stokaro/ptah-console/internal/connector"
	"github.com/stokaro/ptah-console/internal/hosted"
	"github.com/stokaro/ptah-console/internal/postgres"
)

func TestNativeConnectorHAReattachesWithoutLosingTheSession(t *testing.T) {
	t.Parallel()
	path := sharedDatabase(t)
	c := qt.New(t)
	db, err := postgres.Open(t.Context(), path)
	c.Assert(err, qt.IsNil)
	t.Cleanup(func() { _ = db.Close() })
	primary := newIssuer(t)
	target, err := oidctest.New("ptah-private")
	c.Assert(err, qt.IsNil)
	t.Cleanup(target.Server.Close)
	kube, ca, _ := nativeAPI(t)
	secret, verifier, err := connector.IssueCredential()
	c.Assert(err, qt.IsNil)
	installation := "connector-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	config := strings.Replace(oidcConfiguration(primary), "installationID: test", "installationID: "+installation, 1) + `nativeTargets:
  - id: private
    displayName: Private
    apiServer: https://unreachable.example.test:6443
    serverName: example.com
    caBundle: |
` + indent(string(ca), "      ") + `    provider:
      issuerURL: ` + target.URL() + `
      clientID: ptah-private
      issuerCA: |
` + indent(target.CA(), "        ") + `    connector:
      credentialSHA256: "` + verifier + `"
      expiresAt: "` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"
`
	dir := t.TempDir()
	stateKey, credentialFile := filepath.Join(dir, "state-key"), filepath.Join(dir, "connector-secret")
	c.Assert(os.WriteFile(stateKey, []byte(strings.Repeat("cd", 32)), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(credentialFile, []byte(secret), 0o600), qt.IsNil)
	options := sharedPeerOptions(t, path, stateKey)
	options.PeerAddress = "127.0.0.1"
	first := startConfiguredOIDC(t, config, options)
	options.PeerAddress = "127.0.0.2"
	second := startConfiguredOIDC(t, config, options)
	stopFirst := startPrivateConnector(t, first, kube.URL, credentialFile)
	waitConnectorOwner(t, db, installation, "127.0.0.1")
	started := first.visit(t, "/auth/oidc/login/target/private")
	back, err := target.Approve(started.Header.Get("Location"), oidctest.Person{Subject: "alex"})
	c.Assert(err, qt.IsNil)
	signedIn := second.visit(t, pathOf(t, back), started.Cookies()...)
	c.Assert(signedIn.Header.Get("Location"), qt.Equals, "/")
	c.Assert(second.call(t, "SessionService/GetSession", "{}", signedIn.Cookies()...).body["kubernetesUsername"],
		qt.Equals, "oidc:prod-alex")

	stopFirst()
	startPrivateConnector(t, second, kube.URL, credentialFile)
	waitConnectorOwner(t, db, installation, "127.0.0.2")
	identity := first.call(t, "SessionService/GetSession", "{}", signedIn.Cookies()...)
	c.Assert(identity.status, qt.Equals, http.StatusOK)
	c.Assert(identity.body["kubernetesUsername"], qt.Equals, "oidc:prod-alex")
	c.Assert(identity.body["context"], qt.Equals, "native:private")
}

func waitConnectorOwner(t *testing.T, db *sql.DB, installation, address string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var owner string
		err := db.QueryRowContext(t.Context(), `
			SELECT address FROM ptah_state.channel_owners WHERE installation = $1 AND connection = 'connector:private'
		`, installation).Scan(&owner)
		if err == nil && owner == address {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("connector owner did not become %s, last owner %q: %v", address, owner, err)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func sharedPeerOptions(t *testing.T, path, key string) hosted.Options {
	t.Helper()
	c := qt.New(t)
	temporary, err := net.Listen("tcp", "127.0.0.1:0")
	c.Assert(err, qt.IsNil)
	port := temporary.Addr().(*net.TCPAddr).Port
	c.Assert(temporary.Close(), qt.IsNil)
	public, private, err := ed25519.GenerateKey(rand.Reader)
	c.Assert(err, qt.IsNil)
	cert := &x509.Certificate{
		SerialNumber: big.NewInt(1), DNSNames: []string{"console-peer"}, NotBefore: time.Now().Add(-time.Hour),
		NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true,
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	certDER, err := x509.CreateCertificate(rand.Reader, cert, cert, public, private)
	c.Assert(err, qt.IsNil)
	keyDER, err := x509.MarshalPKCS8PrivateKey(private)
	c.Assert(err, qt.IsNil)
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "peer.crt"), filepath.Join(dir, "peer.key")
	c.Assert(os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER}), 0o600), qt.IsNil)
	c.Assert(os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600), qt.IsNil)
	return hosted.Options{
		SessionDatabaseFile: path, SessionKeyFile: key, SessionGeneration: 1, PeerPort: port, PeerServerName: "console-peer",
		PeerCertFile: certFile, PeerKeyFile: keyFile, PeerCAFile: certFile,
	}
}

func startPrivateConnector(t *testing.T, replica *console, backend, credentialFile string) context.CancelFunc {
	t.Helper()
	c := qt.New(t)
	proxyURL := &url.URL{Scheme: "https", Host: replica.address}
	proxy := httptest.NewTLSServer(&httputil.ReverseProxy{
		Rewrite: func(request *httputil.ProxyRequest) {
			request.SetURL(proxyURL)
			request.Out.Host = publicHost
		},
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: replica.roots, ServerName: publicHost, MinVersion: tls.VersionTLS12},
		},
	})
	t.Cleanup(proxy.Close)
	caFile := filepath.Join(t.TempDir(), "ingress.ca")
	c.Assert(os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: proxy.Certificate().Raw}), 0o600), qt.IsNil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- connector.Run(ctx, connector.Options{
			ConsoleURL: proxy.URL, ConsoleCA: caFile, TargetID: "private",
			APIAddress: strings.TrimPrefix(backend, "https://"), Credential: credentialFile,
		})
	}()
	t.Cleanup(func() {
		cancel()
		c.Assert(<-done, qt.IsNil)
	})
	return cancel
}
