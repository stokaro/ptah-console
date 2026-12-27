package kube

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sync"

	"k8s.io/client-go/rest"
)

// Bearer is what authenticates one person's requests: it sets the person's
// current token on each.
type Bearer interface {
	Transport(next http.RoundTripper) http.RoundTripper
}

// OIDCTargets picks the factory for the target bound to a verified session.
type OIDCTargets map[string]*OIDCFactory

func (targets OIDCTargets) For(principal Principal) (*Client, error) {
	target, ok := targets[principal.Context]
	if !ok {
		return nil, errors.New("kube: the sign-in's API server is no longer configured")
	}
	return target.For(principal)
}

// OIDCFactory acts for the people signed in with an OpenID Connect provider,
// each with their own ID token and nothing else. It holds no client that
// acts as the console's ServiceAccount, so no user call can fall back to one.
type OIDCFactory struct {
	base       *rest.Config
	connection string
	generation uint64
	shared     func(Principal) Bearer

	mu      sync.Mutex
	clients map[string]*Client
}

// SetSharedBearer installs the credential resolver before requests start.
func (f *OIDCFactory) SetSharedBearer(resolve func(Principal) Bearer) { f.shared = resolve }

// NewOIDCFactory keeps the API server's address and how to verify it from
// cluster, the console's own configuration, and nothing that authenticates:
// not its token or token file, a client certificate, an exec or auth
// plugin, or an impersonation. A configuration that does not verify the
// API server is refused, since a person's token would go to whoever
// answers.
func NewOIDCFactory(cluster *rest.Config, generation uint64) (*OIDCFactory, error) {
	return NewTargetOIDCFactory(cluster, HostedConnection, generation)
}

// NewTargetOIDCFactory binds credentials to one configured HTTPS
// destination. A custom dialer, when set by the console, carries only TLS
// traffic to that destination.
func NewTargetOIDCFactory(cluster *rest.Config, connection string, generation uint64) (*OIDCFactory, error) {
	if cluster == nil {
		return nil, errors.New("kube: the console's own configuration is required")
	}
	if cluster.Insecure {
		return nil, errors.New("kube: the API server's certificate is not verified; a person's token is sent only to a server the console verified")
	}
	address, err := url.Parse(cluster.Host)
	if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil ||
		address.RawQuery != "" || address.ForceQuery || address.Fragment != "" {
		return nil, errors.New("kube: OIDC requires a verified HTTPS API server URL")
	}
	if connection == "" {
		return nil, errors.New("kube: an OIDC client needs a connection")
	}
	base := &rest.Config{
		Host:    cluster.Host,
		APIPath: cluster.APIPath,
		TLSClientConfig: rest.TLSClientConfig{
			ServerName: cluster.ServerName,
			CAFile:     cluster.CAFile,
			CAData:     slices.Clone(cluster.CAData),
			NextProtos: slices.Clone(cluster.NextProtos),
		},
		UserAgent: cluster.UserAgent,
		QPS:       cluster.QPS,
		Burst:     cluster.Burst,
		Timeout:   cluster.Timeout,
		Dial:      cluster.Dial,
		// Native credentials and connector streams are sent to the
		// configured API server, independent of HTTP proxy environment.
		Proxy: func(*http.Request) (*url.URL, error) { return nil, nil },
	}
	return &OIDCFactory{base: base, connection: connection, generation: generation, clients: make(map[string]*Client)}, nil
}

// Add builds the client of one sign-in, which authenticates every request
// with bearer alone.
func (f *OIDCFactory) Add(signIn string, bearer Bearer) error {
	if signIn == "" || bearer == nil {
		return errors.New("kube: a sign-in needs an ID and a bearer")
	}
	client, err := f.clientFor(bearer)
	if err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, taken := f.clients[signIn]; taken {
		return fmt.Errorf("kube: sign-in %q already has a client", signIn)
	}
	f.clients[signIn] = client
	return nil
}

func (f *OIDCFactory) clientFor(bearer Bearer) (*Client, error) {
	config := rest.CopyConfig(f.base)
	address, err := url.Parse(config.Host)
	if err != nil {
		return nil, err
	}
	config.Wrap(func(next http.RoundTripper) http.RoundTripper {
		return oidcDestination{host: address.Host, next: bearer.Transport(next)}
	})
	return NewClient(config)
}

// oidcDestination refuses redirects before the bearer can attach a token.
type oidcDestination struct {
	host string
	next http.RoundTripper
}

func (d oidcDestination) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.URL.Scheme != "https" || request.URL.Host != d.host {
		return nil, errors.New("kube: OIDC request is outside the configured API server")
	}
	return d.next.RoundTrip(request)
}

// Remove forgets the client of a sign-in that ended.
func (f *OIDCFactory) Remove(signIn string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.clients, signIn)
}

// For returns the client of the principal's sign-in, and refuses a principal
// of another mode, connection or generation, or a sign-in that ended.
func (f *OIDCFactory) For(principal Principal) (*Client, error) {
	if err := principal.Validate(); err != nil {
		return nil, err
	}
	switch {
	case principal.Mode != ModeOIDC:
		return nil, fmt.Errorf("kube: an OIDC console cannot act for a %s principal", principal.Mode)
	case principal.Context != f.connection:
		return nil, fmt.Errorf("kube: an OIDC console acts through %q, not %q", f.connection, principal.Context)
	case principal.Generation != f.generation:
		return nil, fmt.Errorf("kube: the configuration is generation %d, not %d", f.generation, principal.Generation)
	}
	f.mu.Lock()
	client, ok := f.clients[principal.AccountID]
	f.mu.Unlock()
	if ok {
		return client, nil
	}
	if f.shared != nil {
		return f.clientFor(f.shared(principal))
	}
	return nil, fmt.Errorf("kube: sign-in %q has ended", principal.AccountID)
}
