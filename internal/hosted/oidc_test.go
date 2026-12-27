package hosted_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	qt "github.com/frankban/quicktest"
	"k8s.io/client-go/rest"

	"github.com/stokaro/ptah-console/internal/auth/oidc/oidctest"
	"github.com/stokaro/ptah-console/internal/auth/session"
	"github.com/stokaro/ptah-console/internal/hosted"
)

// oidcConfiguration signs people in with issuer instead of accounts.
func oidcConfiguration(issuer *oidctest.Provider) string {
	return `apiVersion: console.ptah.run/v1alpha1
kind: HostedConfiguration
installationID: test
publicURL: https://console.example.test
namespaces: [storefront]
oidc:
  issuerURL: ` + issuer.URL() + `
  clientID: ptah-console
  displayName: Example SSO
  issuerCA: |
` + indent(issuer.CA(), "    ")
}

func indent(text, prefix string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	return prefix + strings.Join(lines, "\n"+prefix) + "\n"
}

// startOIDC runs a hosted console that signs people in with issuer. Its own
// Kubernetes identity points nowhere, so the API server never answers.
func startOIDC(t *testing.T, issuer *oidctest.Provider) *console {
	t.Helper()
	return startOIDCConfig(t, oidcConfiguration(issuer))
}

func startOIDCConfig(t *testing.T, config string) *console {
	t.Helper()
	return startConfiguredOIDC(t, config, hosted.Options{})
}

func startConfiguredOIDC(t *testing.T, config string, options hosted.Options) *console {
	t.Helper()
	c := qt.New(t)
	dir := t.TempDir()
	configPath := filepath.Join(dir, "configuration.yaml")
	c.Assert(os.WriteFile(configPath, []byte(config), 0o600), qt.IsNil)
	served := &console{roots: x509.NewCertPool(), certFile: filepath.Join(dir, "tls.crt"), keyFile: filepath.Join(dir, "tls.key")}
	served.roots.AddCert(certificate(t, served.certFile, served.keyFile, 1))
	listening := make(chan net.Addr, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	options.ConfigPath, options.Listen = configPath, "127.0.0.1:0"
	options.TLSCertFile, options.TLSKeyFile = served.certFile, served.keyFile
	options.Assets = assets
	options.Listening = func(addr net.Addr) { listening <- addr }
	if options.Kube == nil {
		options.Kube = &rest.Config{Host: "https://127.0.0.1:1"}
	}
	go func() {
		done <- hosted.Run(ctx, options)
	}()
	t.Cleanup(func() {
		cancel()
		c.Assert(<-done, qt.IsNil)
	})
	select {
	case addr := <-listening:
		served.address = addr.String()
	case err := <-done:
		c.Fatalf("the console did not start: %v", err)
	}
	return served
}

func TestDelegatedOIDCRequiresTheBoundSubject(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	issuer := newIssuer(t)
	config := oidcConfiguration(issuer) + `  delegated: true
  accountBindings:
    - issuer: ` + issuer.URL() + `
      subject: subject-alex
      accountID: alex
accounts:
  - id: alex
    login: alex@example.test
`
	served := startOIDCConfig(t, config)
	info := served.call(t, "InfoService/GetInfo", "{}")
	c.Assert(info.body["signIn"], qt.Equals, "SIGN_IN_OIDC_DELEGATED")
	password := served.call(t, "SessionService/Login", login("alex@example.test", "password"))
	c.Assert(password.code, qt.Equals, "unimplemented")

	for _, row := range []struct {
		subject string
		want    string
		signed  bool
	}{
		{subject: "subject-Alex", want: "/login?error=unmapped"},
		{subject: "subject-alex", want: "/", signed: true},
	} {
		t.Run(row.subject, func(t *testing.T) {
			c := qt.New(t)
			started := served.visit(t, "/auth/oidc/login")
			back, err := issuer.Approve(started.Header.Get("Location"), oidctest.Person{
				Subject: row.subject, Email: "alex@example.test", Name: "Alex",
			})
			c.Assert(err, qt.IsNil)
			finished := served.visit(t, pathOf(t, back), started.Cookies()...)
			c.Assert(finished.StatusCode, qt.Equals, http.StatusSeeOther)
			c.Assert(finished.Header.Get("Location"), qt.Equals, row.want)
			got := cookieNamed(finished.Cookies(), session.HostedCookieName)
			c.Assert(got != nil, qt.Equals, row.signed)
		})
	}
}

func TestDelegatedProvidersKeepTheirAttemptsAndBindingsSeparate(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	primary, partner := newIssuer(t), newIssuer(t)
	config := oidcConfiguration(primary) + `  delegated: true
  accountBindings:
    - issuer: ` + partner.URL() + `
      subject: alex
      accountID: alex
  providers:
    - id: partner
      issuerURL: ` + partner.URL() + `
      clientID: ptah-console
      displayName: Partner SSO
      issuerCA: |
` + indent(partner.CA(), "        ") + `accounts:
  - id: alex
    login: alex@example.test
`
	served := startOIDCConfig(t, config)
	info := served.call(t, "InfoService/GetInfo", "{}")
	c.Assert(info.body["signInProviders"], qt.DeepEquals, []any{
		map[string]any{"name": "Example SSO", "loginPath": "/auth/oidc/login"},
		map[string]any{"name": "Partner SSO", "loginPath": "/auth/oidc/login/partner"},
	})
	began := served.visit(t, "/auth/oidc/login/partner")
	c.Assert(mustQueryValue(t, began.Header.Get("Location"), "redirect_uri"),
		qt.Equals, "https://console.example.test/auth/oidc/callback/partner")
	back, err := partner.Approve(began.Header.Get("Location"), oidctest.Person{Subject: "alex"})
	c.Assert(err, qt.IsNil)
	correct := pathOf(t, back)
	wrong := strings.Replace(correct, "/callback/partner?", "/callback?", 1)
	refused := served.visit(t, wrong, began.Cookies()...)
	c.Assert(refused.Header.Get("Location"), qt.Equals, "/login?error=state")
	accepted := served.visit(t, correct, began.Cookies()...)
	c.Assert(accepted.Header.Get("Location"), qt.Equals, "/")

	began = served.visit(t, "/auth/oidc/login")
	back, err = primary.Approve(began.Header.Get("Location"), oidctest.Person{Subject: "alex"})
	c.Assert(err, qt.IsNil)
	refused = served.visit(t, pathOf(t, back), began.Cookies()...)
	c.Assert(refused.Header.Get("Location"), qt.Equals, "/login?error=unmapped")
}

func TestNativeSignInUsesOnlyItsTargetAPIAndAudience(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	primary := newIssuer(t)
	target, err := oidctest.New("ptah-production")
	c.Assert(err, qt.IsNil)
	t.Cleanup(target.Server.Close)
	kube, caBundle, reviews := nativeAPI(t)
	config := oidcConfiguration(primary) + `nativeTargets:
  - id: production
    displayName: Production
    apiServer: ` + kube.URL + `
    serverName: example.com
    caBundle: |
` + indent(string(caBundle), "      ") + `    provider:
      issuerURL: ` + target.URL() + `
      clientID: ptah-production
      issuerCA: |
` + indent(target.CA(), "        ")
	served := startOIDCConfig(t, config)
	finish := func() *http.Response {
		t.Helper()
		began := served.visit(t, "/auth/oidc/login/target/production")
		c.Assert(mustQueryValue(t, began.Header.Get("Location"), "client_id"), qt.Equals, "ptah-production")
		back, err := target.Approve(began.Header.Get("Location"), oidctest.Person{Subject: "alex"})
		c.Assert(err, qt.IsNil)
		return served.visit(t, pathOf(t, back), began.Cookies()...)
	}

	target.Audience = "ptah-console"
	c.Assert(finish().Header.Get("Location"), qt.Equals, "/login?error=token")
	c.Assert(reviews.Load(), qt.Equals, int32(0))
	target.Audience = "ptah-production"
	signedIn := finish()
	c.Assert(signedIn.Header.Get("Location"), qt.Equals, "/")
	c.Assert(reviews.Load(), qt.Equals, int32(1))
	current := served.call(t, "SessionService/GetSession", "{}", signedIn.Cookies()...)
	c.Assert(current.status, qt.Equals, http.StatusOK)
	c.Assert(current.body["context"], qt.Equals, "native:production")
	c.Assert(current.body["kubernetesUsername"], qt.Equals, "oidc:prod-alex")
}

func TestSharedNativeSignInAndRevocationAcrossReplicas(t *testing.T) {
	t.Parallel()
	path := sharedDatabase(t)
	c := qt.New(t)
	issuer := newIssuer(t)
	kube, caBundle, _ := nativeAPI(t)
	key := filepath.Join(t.TempDir(), "key")
	c.Assert(os.WriteFile(key, []byte(strings.Repeat("ab", 32)), 0o600), qt.IsNil)
	options := hosted.Options{
		SessionDatabaseFile: path, SessionKeyFile: key, SessionGeneration: 1,
		Kube: &rest.Config{Host: kube.URL, TLSClientConfig: rest.TLSClientConfig{CAData: caBundle}},
	}
	installation := "native-" + strconv.FormatInt(time.Now().UnixNano(), 10)
	config := strings.Replace(oidcConfiguration(issuer), "installationID: test", "installationID: "+installation, 1)
	first, second := startConfiguredOIDC(t, config, options), startConfiguredOIDC(t, config, options)
	began := first.visit(t, "/auth/oidc/login")
	back, err := issuer.Approve(began.Header.Get("Location"), oidctest.Person{Subject: "alex", Name: "Alex Morgan"})
	c.Assert(err, qt.IsNil)
	callback := pathOf(t, back)
	signedIn := second.visit(t, callback, began.Cookies()...)
	c.Assert(signedIn.Header.Get("Location"), qt.Equals, "/")
	c.Assert(first.visit(t, callback, began.Cookies()...).Header.Get("Location"), qt.Equals, "/login?error=state")
	identity := first.call(t, "SessionService/GetSession", "{}", signedIn.Cookies()...)
	c.Assert(identity.status, qt.Equals, http.StatusOK)
	c.Assert(identity.body["kubernetesUsername"], qt.Equals, "oidc:prod-alex")
	c.Assert(identity.body["displayName"], qt.Equals, "Alex Morgan")
	again := first.visit(t, "/auth/oidc/login", signedIn.Cookies()...)
	newCallback, err := issuer.Approve(again.Header.Get("Location"), oidctest.Person{Subject: "alex"})
	c.Assert(err, qt.IsNil)
	renewed := second.visit(t, pathOf(t, newCallback), again.Cookies()...)
	c.Assert(renewed.Header.Get("Location"), qt.Equals, "/")
	c.Assert(first.call(t, "SessionService/GetSession", "{}", signedIn.Cookies()...).status, qt.Equals, http.StatusUnauthorized)
	c.Assert(second.call(t, "SessionService/Logout", "{}", renewed.Cookies()...).status, qt.Equals, http.StatusOK)
	c.Assert(first.call(t, "SessionService/GetSession", "{}", renewed.Cookies()...).status, qt.Equals, http.StatusUnauthorized)
}

func sharedDatabase(t *testing.T) string {
	t.Helper()
	path := os.Getenv("PTAH_TEST_SESSION_DATABASE_FILE")
	if path == "" {
		t.Skip("set PTAH_TEST_SESSION_DATABASE_FILE for the PostgreSQL integration test")
	}
	return path
}

func nativeAPI(t *testing.T) (*httptest.Server, []byte, *atomic.Int32) {
	t.Helper()
	reviews := new(atomic.Int32)
	kube := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || r.Header.Get("Impersonate-User") != "" {
			http.Error(w, "unexpected identity", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api":
			_, _ = w.Write([]byte(`{"kind":"APIVersions","versions":["v1"]}`))
		case "/apis":
			_, _ = w.Write([]byte(`{"kind":"APIGroupList","apiVersion":"v1","groups":[{"name":"authentication.k8s.io","versions":[{"groupVersion":"authentication.k8s.io/v1","version":"v1"}],"preferredVersion":{"groupVersion":"authentication.k8s.io/v1","version":"v1"}}]}`))
		case "/apis/authentication.k8s.io/v1":
			_, _ = w.Write([]byte(`{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"authentication.k8s.io/v1","resources":[{"name":"selfsubjectreviews","namespaced":false,"kind":"SelfSubjectReview","verbs":["create"]}]}`))
		case "/apis/authentication.k8s.io/v1/selfsubjectreviews":
			reviews.Add(1)
			_, _ = w.Write([]byte(`{"apiVersion":"authentication.k8s.io/v1","kind":"SelfSubjectReview","status":{"userInfo":{"username":"oidc:prod-alex"}}}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(kube.Close)
	caBundle := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: kube.Certificate().Raw})
	return kube, caBundle, reviews
}

func newIssuer(t *testing.T) *oidctest.Provider {
	t.Helper()
	issuer, err := oidctest.New("ptah-console")
	qt.New(t).Assert(err, qt.IsNil)
	t.Cleanup(issuer.Server.Close)
	return issuer
}

// visit is one navigation the browser makes, without following the
// redirect it answers with.
func (s *console) visit(t *testing.T, path string, cookies ...*http.Cookie) *http.Response {
	t.Helper()
	c := qt.New(t)
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: s.roots, ServerName: publicHost, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://"+s.address+path, nil)
	c.Assert(err, qt.IsNil)
	request.Host = publicHost
	for _, cookie := range cookies {
		request.AddCookie(cookie)
	}
	response, err := client.Do(request)
	c.Assert(err, qt.IsNil)
	_ = response.Body.Close()
	return response
}

// pathOf is the path and query a callback URL names on the console.
func pathOf(t *testing.T, raw string) string {
	t.Helper()
	address, err := url.Parse(raw)
	qt.New(t).Assert(err, qt.IsNil)
	return address.RequestURI()
}

func cookieNamed(cookies []*http.Cookie, name string) *http.Cookie {
	for _, cookie := range cookies {
		if cookie.Name == name {
			return cookie
		}
	}
	return nil
}

// Starting a sign-in sends the browser to the provider and binds the
// attempt to this browser with a cookie of its own: __Host-, Secure,
// HttpOnly, and Lax so it comes back from the provider's site.
func TestAnOIDCSignInStartsAtTheProvider(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	issuer := newIssuer(t)
	console := startOIDC(t, issuer)

	started := console.visit(t, "/auth/oidc/login")

	c.Assert(started.StatusCode, qt.Equals, http.StatusFound)
	c.Assert(strings.HasPrefix(started.Header.Get("Location"), issuer.URL()+"/authorize?"), qt.IsTrue)
	bound := cookieNamed(started.Cookies(), "__Host-ptah_console_oidc")
	c.Assert(bound, qt.IsNotNil)
	c.Assert(bound.Value, qt.Equals, mustQueryValue(t, started.Header.Get("Location"), "state"))
	c.Assert(bound.Secure, qt.IsTrue)
	c.Assert(bound.HttpOnly, qt.IsTrue)
	c.Assert(bound.SameSite, qt.Equals, http.SameSiteLaxMode)
	c.Assert(bound.Path, qt.Equals, "/")
	c.Assert(bound.MaxAge, qt.Equals, 600)
	c.Assert(started.Header.Get("Cache-Control"), qt.Equals, "no-store")
}

func mustQueryValue(t *testing.T, raw, key string) string {
	t.Helper()
	address, err := url.Parse(raw)
	qt.New(t).Assert(err, qt.IsNil)
	return address.Query().Get(key)
}

// A callback signs nobody in unless it is this browser's own attempt and
// the provider approved it; each refusal goes back to the sign-in page with
// a reason, and sets no session cookie.
func TestAnOIDCCallbackRefusesWhatIsNotThisBrowsersSignIn(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		// callback is what the browser comes back with, from the start's
		// answer.
		callback func(t *testing.T, issuer *oidctest.Provider, started *http.Response) (string, []*http.Cookie)
		reason   string
	}{
		{name: "another browser's callback, without the cookie",
			callback: func(t *testing.T, issuer *oidctest.Provider, started *http.Response) (string, []*http.Cookie) {
				back, err := issuer.Approve(started.Header.Get("Location"), oidctest.Person{Subject: "alex"})
				qt.New(t).Assert(err, qt.IsNil)
				return pathOf(t, back), nil
			}, reason: "state"},
		{name: "a cookie for another attempt",
			callback: func(t *testing.T, issuer *oidctest.Provider, started *http.Response) (string, []*http.Cookie) {
				back, err := issuer.Approve(started.Header.Get("Location"), oidctest.Person{Subject: "alex"})
				qt.New(t).Assert(err, qt.IsNil)
				return pathOf(t, back), []*http.Cookie{{
					Name: "__Host-ptah_console_oidc", Value: "another-attempt",
					Path: "/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode,
				}}
			}, reason: "state"},
		{name: "a provider that refused",
			callback: func(_ *testing.T, _ *oidctest.Provider, started *http.Response) (string, []*http.Cookie) {
				state := started.Cookies()[0].Value
				return "/auth/oidc/callback?error=access_denied&state=" + url.QueryEscape(state), started.Cookies()
			}, reason: "provider"},
		{name: "a code the provider never gave",
			callback: func(_ *testing.T, _ *oidctest.Provider, started *http.Response) (string, []*http.Cookie) {
				state := started.Cookies()[0].Value
				return "/auth/oidc/callback?code=forged&state=" + url.QueryEscape(state), started.Cookies()
			}, reason: "token"},
		{name: "an API server that does not answer",
			callback: func(t *testing.T, issuer *oidctest.Provider, started *http.Response) (string, []*http.Cookie) {
				back, err := issuer.Approve(started.Header.Get("Location"), oidctest.Person{Subject: "alex"})
				qt.New(t).Assert(err, qt.IsNil)
				return pathOf(t, back), started.Cookies()
			}, reason: "unavailable"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			c := qt.New(t)
			issuer := newIssuer(t)
			console := startOIDC(t, issuer)
			started := console.visit(t, "/auth/oidc/login")
			path, cookies := test.callback(t, issuer, started)

			back := console.visit(t, path, cookies...)

			c.Assert(back.StatusCode, qt.Equals, http.StatusSeeOther)
			c.Assert(back.Header.Get("Location"), qt.Equals, "/login?error="+test.reason)
			c.Assert(cookieNamed(back.Cookies(), "__Host-ptah_console"), qt.IsNil)
			cleared := cookieNamed(back.Cookies(), "__Host-ptah_console_oidc")
			c.Assert(cleared, qt.IsNotNil)
			c.Assert(cleared.MaxAge, qt.Equals, -1)
		})
	}
}

// The console says how people sign in, and refuses a password.
func TestAnOIDCConsoleSaysHowToSignIn(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	console := startOIDC(t, newIssuer(t))

	info := console.call(t, "InfoService/GetInfo", "{}")
	password := console.call(t, "SessionService/Login", login("alex@example.com", "alex-secret"))

	c.Assert(info.status, qt.Equals, http.StatusOK)
	c.Assert(info.body["signIn"], qt.Equals, "SIGN_IN_OIDC")
	c.Assert(info.body["signInProvider"], qt.Equals, "Example SSO")
	c.Assert(password.code, qt.Equals, "unimplemented")
	c.Assert(password.message, qt.Equals, "this console signs in with Example SSO, not a password")
	c.Assert(password.cookies, qt.HasLen, 0)
}

// A configuration with oidc is refused at start beside a passwords file, a
// client secret file that is empty, or a provider whose discovery cannot be
// read; one with accounts is refused beside a client secret file.
func TestAnOIDCConsoleRefusesToStartWhenMisconfigured(t *testing.T) {
	t.Parallel()
	c := qt.New(t)
	issuer := newIssuer(t)
	dir := t.TempDir()
	oidcPath := filepath.Join(dir, "oidc.yaml")
	c.Assert(os.WriteFile(oidcPath, []byte(oidcConfiguration(issuer)), 0o600), qt.IsNil)
	unreachable := filepath.Join(dir, "unreachable.yaml")
	c.Assert(os.WriteFile(unreachable, []byte(strings.Replace(oidcConfiguration(issuer), issuer.URL(), "https://127.0.0.1:1", 1)), 0o600), qt.IsNil)
	empty := filepath.Join(dir, "secret")
	c.Assert(os.WriteFile(empty, []byte("\n"), 0o600), qt.IsNil)
	accountsPath, passwordsPath := files(t)
	base := func(options hosted.Options) hosted.Options {
		options.Listen = "127.0.0.1:0"
		options.TLSTerminatedUpstream = true
		options.Kube = &rest.Config{Host: "https://127.0.0.1:1"}
		options.Assets = assets
		return options
	}

	c.Assert(hosted.Run(t.Context(), base(hosted.Options{ConfigPath: oidcPath, PasswordsPath: passwordsPath})),
		qt.ErrorMatches, `.*signs people in with oidc, which reads no passwords file; leave out --passwords`)
	c.Assert(hosted.Run(t.Context(), base(hosted.Options{ConfigPath: oidcPath, OIDCClientSecretFile: empty})),
		qt.ErrorMatches, `--oidc-client-secret-file is empty; leave the flag out for a public client`)
	c.Assert(hosted.Run(t.Context(), base(hosted.Options{ConfigPath: unreachable})),
		qt.ErrorMatches, `oidc: read the discovery document of https://127.0.0.1:1: .*`)
	c.Assert(hosted.Run(t.Context(), base(hosted.Options{ConfigPath: accountsPath, PasswordsPath: passwordsPath, OIDCClientSecretFile: empty})),
		qt.ErrorMatches, `--oidc-client-secret-file is for a configuration with oidc; this one lists accounts`)
	c.Assert(hosted.Run(t.Context(), base(hosted.Options{ConfigPath: accountsPath})),
		qt.ErrorMatches, `.*lists accounts, whose passwords are a file of their own; give --passwords`)
}
