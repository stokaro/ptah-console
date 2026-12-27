package hosted

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"time"

	"connectrpc.com/connect/v2"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"

	"github.com/stokaro/ptah-console/internal/api"
	"github.com/stokaro/ptah-console/internal/audit"
	"github.com/stokaro/ptah-console/internal/auth/accounts"
	"github.com/stokaro/ptah-console/internal/auth/clientaddr"
	"github.com/stokaro/ptah-console/internal/auth/oidc"
	"github.com/stokaro/ptah-console/internal/auth/ratelimit"
	"github.com/stokaro/ptah-console/internal/auth/session"
	"github.com/stokaro/ptah-console/internal/connector"
	consolev1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/v1"
	"github.com/stokaro/ptah-console/internal/gen/ptah/console/v1/consolev1connect"
	"github.com/stokaro/ptah-console/internal/kube"
	"github.com/stokaro/ptah-console/internal/route"
	"github.com/stokaro/ptah-console/internal/scim"
	"github.com/stokaro/ptah-console/internal/server"
)

// bindingCookie carries a sign-in's state from the start to the callback,
// so a callback another browser started finishes nothing here. It is Lax,
// not Strict: the provider sends the browser back from another site, and a
// Strict cookie would not come with it.
const bindingCookie = "__Host-ptah_console_oidc"

// Sign-in starts allowed per client address: a person rarely starts more
// than a few a minute, and each start holds a slot of oidc.MaxAttempts.
const (
	startsEvery = 6 * time.Second
	startsBurst = 10
	startsKeys  = 4096
)

// Why a sign-in did not end in a session, as the sign-in page reads it from
// the address. The codes say nothing the person could not see already.
const (
	refusedThrottled   = "throttled"
	refusedBusy        = "busy"
	refusedProvider    = "provider"
	refusedState       = "state"
	refusedToken       = "token"
	refusedAccount     = "unmapped"
	refusedAPIServer   = "refused"
	refusedUnavailable = "unavailable"
	refusedFull        = "full"
)

// errSignedOut ends a credential whose session ended first.
var errSignedOut = errors.New("hosted: the session ended")

// providerError is what an OAuth error code looks like; anything else is
// not repeated in the log.
var providerError = regexp.MustCompile(`^[a-z_]{1,64}$`)

// oidcSignIn serves the two pages a sign-in with an OpenID Connect provider
// goes through: the start, which sends the browser to the provider, and the
// callback it comes back to.
type oidcSignIn struct {
	signer     *oidc.Signer
	factory    *kube.OIDCFactory
	shared     *oidc.Credentials
	delegated  *accounts.Config
	directory  *scim.Directory
	connection string
	store      session.Repository
	cookies    session.Cookies
	generation uint64
	starts     *ratelimit.Limiter
	addresses  clientaddr.Resolver
	audit      *audit.Logger
	logger     *slog.Logger
	now        func() time.Time
}

func (s *oidcSignIn) pages() map[string]http.Handler {
	pages := make(map[string]http.Handler)
	s.addPages(pages, "")
	return pages
}

func (s *oidcSignIn) addPages(pages map[string]http.Handler, suffix string) {
	pages["GET "+oidc.LoginPath+suffix] = http.HandlerFunc(s.begin)
	pages["GET "+oidc.CallbackPath+suffix] = http.HandlerFunc(s.finish)
}

func (s *oidcSignIn) begin(w http.ResponseWriter, r *http.Request) {
	from := s.addresses.Resolve(r.RemoteAddr, r.Header.Values(clientaddr.Header))
	if !s.starts.Allow(clientaddr.Key(from), s.now()) {
		s.refuse(w, r, refusedThrottled, kube.Principal{}, "too many sign-in starts", from.String())
		return
	}
	var previous [sha256.Size]byte
	if token, ok := s.cookies.Token(r.Header.Values("Cookie")); ok {
		previous = session.Digest(token)
	}
	authorization, state, err := s.signer.BeginForSession(r.Context(), previous)
	if err != nil {
		s.refuse(w, r, refusedBusy, kube.Principal{}, "too many sign-ins in progress", from.String())
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name: bindingCookie, Value: state, Path: "/",
		MaxAge:   int(oidc.AttemptLifetime / time.Second),
		HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	http.Redirect(w, r, authorization, http.StatusFound) // #nosec G710 -- the destination comes from the configured provider's verified HTTPS metadata.
}

func (s *oidcSignIn) finish(w http.ResponseWriter, r *http.Request) {
	from := s.addresses.Resolve(r.RemoteAddr, r.Header.Values(clientaddr.Header)).String()
	http.SetCookie(w, &http.Cookie{
		Name: bindingCookie, Path: "/", MaxAge: -1, HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode,
	})
	query := r.URL.Query()
	if code := query.Get("error"); code != "" {
		reason := "the provider refused"
		if providerError.MatchString(code) {
			reason += ": " + code
		}
		s.refuse(w, r, refusedProvider, kube.Principal{}, reason, from)
		return
	}
	state := query.Get("state")
	bound, err := r.Cookie(bindingCookie)
	if err != nil || state == "" || subtle.ConstantTimeCompare([]byte(bound.Value), []byte(state)) != 1 {
		s.refuse(w, r, refusedState, kube.Principal{}, "the callback is not this browser's sign-in", from)
		return
	}
	credential, identity, err := s.signer.Finish(r.Context(), state, query.Get("code"))
	switch {
	case errors.Is(err, oidc.ErrUnknownAttempt):
		s.refuse(w, r, refusedState, kube.Principal{}, "the sign-in is unknown or expired", from)
		return
	case err != nil:
		s.refuse(w, r, refusedToken, kube.Principal{}, "the provider's answer did not check out", from)
		return
	}
	if s.delegated != nil {
		credential.End(errSignedOut)
		s.startDelegated(w, r, identity, credential.PreviousSession(), from)
		return
	}
	s.start(w, r, credential, identity, from)
}

// startDelegated exchanges a verified provider identity for a Console session.
// The provider's tokens and claims grant no authority on any cluster.
func (s *oidcSignIn) startDelegated(w http.ResponseWriter, r *http.Request, identity oidc.Identity,
	previous [sha256.Size]byte, from string,
) {
	binding, ok := s.delegated.OIDC.Binding(identity.Issuer, identity.Subject)
	if !ok {
		s.refuse(w, r, refusedAccount, kube.Principal{}, "no approved Console account binding", from)
		return
	}
	accountID := binding.AccountID
	principal := kube.Principal{Mode: kube.ModeHosted, AccountID: accountID, Context: kube.HostedConnection, Generation: s.generation}
	if binding.ExternalID != "" {
		id, revision, err := s.directory.Active(r.Context(), binding)
		if err != nil {
			s.refuse(w, r, refusedAccount, kube.Principal{}, "no active approved directory entry", from)
			return
		}
		principal.FederationID, principal.FederationRevision = id, revision
	}
	token, _, err := s.replaceSession(r, principal, previous)
	if err != nil {
		s.refuse(w, r, refusedFull, principal, "no session could be started", from)
		return
	}
	http.SetCookie(w, s.cookies.Issue(token))
	s.audit.Record(r.Context(), audit.Event{
		Action: "sign-in", Outcome: audit.Admitted, AccountID: accountID,
		Identity: s.delegated.Username(accounts.Account{ID: accountID}),
		Context:  principal.Context, Reason: "oidc-delegated", Address: from,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *oidcSignIn) replaceSession(r *http.Request, principal kube.Principal, previous [sha256.Size]byte) (string, *session.Session, error) {
	if previous != [sha256.Size]byte{} {
		if err := s.store.EndDigest(previous); err != nil {
			return "", nil, err
		}
	}
	if old, ok := s.cookies.Token(r.Header.Values("Cookie")); ok {
		if key := session.Digest(old); key != previous {
			if err := s.store.EndDigest(key); err != nil {
				return "", nil, err
			}
		}
	}
	return s.store.Create(principal)
}

// start asks the API server whom the token stands for and, if it accepts
// the token, opens the session. The session and the credential end
// together.
func (s *oidcSignIn) start(w http.ResponseWriter, r *http.Request, credential *oidc.Credential, identity oidc.Identity, from string) {
	signIn, err := newSignIn()
	if err != nil {
		credential.End(err)
		s.refuse(w, r, refusedBusy, kube.Principal{}, "no sign-in ID could be drawn", from)
		return
	}
	principal := kube.Principal{
		Mode: kube.ModeOIDC, AccountID: signIn, Context: s.connection, Generation: s.generation, NativeDisplayName: identity.Name,
	}
	if err := s.factory.Add(signIn, credential); err != nil {
		credential.End(err)
		s.refuse(w, r, refusedBusy, principal, "no client could be built", from)
		return
	}
	abandon := func() {
		s.factory.Remove(signIn)
		credential.End(errSignedOut)
	}
	client, err := s.factory.For(principal)
	if err != nil {
		abandon()
		s.refuse(w, r, refusedBusy, principal, "no client could be built", from)
		return
	}
	who, err := kube.WhoAmI(r.Context(), client)
	switch {
	case apierrors.IsUnauthorized(err) || errors.Is(err, oidc.ErrRefused):
		abandon()
		s.refuse(w, r, refusedAPIServer, principal, "the API server refused the token", from)
		return
	case err != nil:
		abandon()
		s.logger.WarnContext(r.Context(), "the API server did not say whom an OIDC token stands for", "error", err)
		s.refuse(w, r, refusedUnavailable, principal, "the API server did not answer", from)
		return
	}
	token, created, err := s.replaceSession(r, principal, credential.PreviousSession())
	if err != nil {
		abandon()
		s.refuse(w, r, refusedFull, principal, "too many sessions are open", from)
		return
	}
	if s.shared != nil {
		err := s.shared.Save(r.Context(), principal, token, credential)
		abandon()
		if err != nil {
			_ = s.store.End(token)
			s.refuse(w, r, refusedUnavailable, principal, "the native credential could not be stored", from)
			return
		}
	} else {
		context.AfterFunc(created.Context(), abandon)
		credential.OnEnd(func(error) {
			if err := s.store.End(token); err != nil {
				s.logger.Warn("could not end the expired OIDC session")
			}
		})
	}
	http.SetCookie(w, s.cookies.Issue(token))
	s.audit.Record(r.Context(), audit.Event{
		Action: "sign-in", Outcome: audit.Admitted, AccountID: signIn, Identity: who.Username,
		Context: principal.Context, Reason: "oidc", Address: from,
	})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

func (s *oidcSignIn) refuse(w http.ResponseWriter, r *http.Request, code string, principal kube.Principal, reason, from string) {
	s.audit.Record(r.Context(), audit.Event{
		Action: "sign-in", Outcome: audit.Refused, AccountID: principal.AccountID,
		Context: principal.Context, Reason: reason, Address: from,
	})
	http.Redirect(w, r, "/login?error="+code, http.StatusSeeOther)
}

// newSignIn is an ID for one sign-in: random, and no secret, since the
// session's own token is what authenticates.
func newSignIn() (string, error) {
	buffer := make([]byte, 12)
	if _, err := rand.Read(buffer); err != nil {
		return "", err
	}
	return "oidc-" + hex.EncodeToString(buffer), nil
}

// maxClientSecretBytes bounds the client secret file.
const maxClientSecretBytes = 4096

// oidcBrowser is the browser's side of a console whose people sign in with
// an OpenID Connect provider: the same services as with accounts, the two
// sign-in pages, and clients that carry each person's own token.
func (o Options) oidcBrowser(ctx context.Context, config *accounts.Config, kubeConfig *rest.Config) (*browserSide, error) {
	origin, err := originOf(config.PublicURL)
	if err != nil {
		return nil, err
	}
	provider, err := o.primaryNativeProvider(ctx, config, origin)
	if err != nil {
		return nil, err
	}
	factory, err := kube.NewOIDCFactory(kubeConfig, o.generation())
	if err != nil {
		return nil, err
	}
	tlsConfig, err := o.tlsConfig()
	if err != nil {
		return nil, err
	}
	store := o.sessionStore
	if store == nil {
		store = session.NewStore(session.Options{})
	}
	cookies := session.Cookies{Secure: true}
	signIn := &oidcSignIn{
		signer: o.signer(provider, config.InstallationID), factory: factory, store: store, cookies: cookies,
		generation: o.generation(), connection: kube.HostedConnection, starts: ratelimit.New(startsEvery, startsBurst, startsKeys),
		addresses: clientaddr.New(config.Proxies()), audit: o.Audit, logger: o.Logger, now: o.Now,
	}
	o.shareNativeCredentials(signIn, config.InstallationID)
	targets := kube.OIDCTargets{kube.HostedConnection: factory}
	pages := signIn.pages()
	choices, err := o.nativePages(ctx, config, origin, signIn, targets, pages)
	if err != nil {
		return nil, err
	}
	sessions := api.NewOIDCSession(store, cookies, provider.Name(), func(p kube.Principal) string {
		return p.NativeDisplayName
	}, targets, api.SessionFacts{
		Mode: consolev1.Mode_MODE_HOSTED, SignIn: consolev1.SignIn_SIGN_IN_OIDC, ReadOnly: o.ReadOnly,
	}, o.Audit)
	scope := api.Scope{Candidates: config.Namespaces, Ceiling: config.Namespaces}
	interceptors := []connect.ServerInterceptor{
		session.Interceptor(store, cookies,
			consolev1connect.InfoServiceGetInfoProcedure,
			consolev1connect.SessionServiceLoginProcedure),
		requireNativeTarget,
	}
	if o.ReadOnly {
		interceptors = append(interceptors, api.ReadOnly(
			consolev1connect.SessionServiceLoginProcedure,
			consolev1connect.SessionServiceLogoutProcedure))
	}
	handler, err := server.New(server.Options{
		Mode:         consolev1.Mode_MODE_HOSTED,
		Info:         api.InfoFacts{SignIn: consolev1.SignIn_SIGN_IN_OIDC, SignInProvider: provider.Name(), SignInProviders: choices},
		ReadOnly:     o.ReadOnly,
		Assets:       o.Assets,
		Origins:      []string{origin},
		Logger:       o.Logger,
		Interceptors: interceptors,
		Services: []func(*connect.Server){func(rpc *connect.Server) {
			api.Register(rpc, sessions, targets, scope, o.Audit)
		}},
		Pages: pages,
	})
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(o.Stdout, "People sign in with %s; the API server has to trust issuer %s for client %s\n",
		provider.Name(), provider.Issuer(), provider.ClientID())
	return &browserSide{handler: handler, store: store, tls: tlsConfig, origin: origin}, nil
}

// requireNativeTarget refuses requests that name a cluster other than the
// one which authenticated this session.
func requireNativeTarget(next connect.ServerFunc) connect.ServerFunc {
	return func(ctx context.Context, spec connect.Spec, stream connect.ServerStream) error {
		current, ok := session.FromContext(ctx)
		info, _ := connect.CallInfoForServerContext(ctx)
		if ok && route.Routed(spec.Procedure) {
			requested := info.RequestHeader().Get(route.Header)
			if requested != "" && requested != current.Principal().Context {
				return connect.NewError(connect.CodePermissionDenied, "this session belongs to another cluster")
			}
		}
		return next(ctx, spec, stream)
	}
}

func (o Options) nativePages(ctx context.Context, config *accounts.Config, origin string, base *oidcSignIn,
	targets kube.OIDCTargets, pages map[string]http.Handler,
) ([]*consolev1.SignInProvider, error) {
	if len(config.NativeTargets) == 0 {
		return nil, nil
	}
	choices := []*consolev1.SignInProvider{{
		Name: base.signer.Provider().Name(), LoginPath: oidc.LoginPath, Target: "This cluster",
	}}
	for _, target := range config.NativeTargets {
		connection := "native:" + target.ID
		cluster := &rest.Config{
			Host:            target.APIServer,
			TLSClientConfig: rest.TLSClientConfig{ServerName: target.ServerName, CAData: []byte(target.CABundle)},
		}
		if target.Connector != nil {
			endpoint, err := url.Parse(target.APIServer)
			if err != nil {
				return nil, fmt.Errorf("native target %s: %w", target.ID, err)
			}
			port := endpoint.Port()
			if port == "" {
				port = "443"
			}
			hub, err := connector.NewHub(ctx, net.JoinHostPort(endpoint.Hostname(), port),
				target.Connector.CredentialSHA256, target.Connector.ExpiresAt)
			if err != nil {
				return nil, fmt.Errorf("native target %s: %w", target.ID, err)
			}
			if o.peers != nil {
				hub.UseReplica(target.ID, o.peers)
				o.peers.RegisterConnector(target.ID, hub.DialOwned)
			}
			cluster.Dial = hub.DialContext
			maps.Copy(pages, hub.Pages(target.ID))
		}
		factory, err := kube.NewTargetOIDCFactory(cluster, connection, o.generation())
		if err != nil {
			return nil, fmt.Errorf("native target %s: %w", target.ID, err)
		}
		secret, err := readClientSecret(target.Provider.ClientSecretFile)
		if err != nil {
			return nil, fmt.Errorf("native target %s: %w", target.ID, err)
		}
		suffix := "/target/" + target.ID
		provider, err := oidc.NewTargetProvider(ctx, target.Provider.ClientConfig(), origin+oidc.CallbackPath+suffix, secret, o.Now)
		if err != nil {
			return nil, fmt.Errorf("native target %s: %w", target.ID, err)
		}
		signIn := *base
		signIn.signer = o.signer(provider, config.InstallationID)
		signIn.factory = factory
		signIn.connection = connection
		o.shareNativeCredentials(&signIn, config.InstallationID)
		signIn.addPages(pages, suffix)
		targets[connection] = factory
		choices = append(choices, &consolev1.SignInProvider{
			Name: provider.Name(), LoginPath: oidc.LoginPath + suffix, Target: target.DisplayName,
		})
	}
	return choices, nil
}

func (o Options) primaryNativeProvider(ctx context.Context, config *accounts.Config, origin string) (*oidc.Provider, error) {
	if len(config.NativeTargets) == 0 {
		return o.oidcProvider(ctx, config.OIDC, origin)
	}
	secret, err := o.clientSecret()
	if err != nil {
		return nil, err
	}
	return oidc.NewTargetProvider(ctx, config.OIDC, origin+oidc.CallbackPath, secret, o.Now)
}

func (o Options) shareNativeCredentials(signIn *oidcSignIn, installation string) {
	if o.stateDB != nil {
		signIn.shared = oidc.NewCredentials(o.stateDB, o.stateSeal, installation, o.SessionGeneration, signIn.signer.Provider(), o.Now)
		signIn.factory.SetSharedBearer(signIn.shared.For)
	}
}

func (o Options) oidcProvider(ctx context.Context, config *accounts.OIDC, origin string) (*oidc.Provider, error) {
	secret, err := o.clientSecret()
	if err != nil {
		return nil, err
	}
	return oidc.NewProvider(ctx, config, origin, secret, o.Now)
}

// clientSecret reads the client secret file, when one is named.
func (o Options) clientSecret() (string, error) {
	return readClientSecret(o.OIDCClientSecretFile)
}

func readClientSecret(path string) (string, error) {
	if path == "" {
		return "", nil
	}
	file, err := os.Open(path) // #nosec G304 -- the installer names the file in the configuration or by flag.
	if err != nil {
		return "", fmt.Errorf("read --oidc-client-secret-file: %w", err)
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxClientSecretBytes+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("read --oidc-client-secret-file: %w", err)
	case len(data) > maxClientSecretBytes:
		return "", fmt.Errorf("--oidc-client-secret-file is larger than %d bytes", maxClientSecretBytes)
	}
	secret := string(bytes.TrimRight(data, "\r\n"))
	if secret == "" {
		return "", errors.New("--oidc-client-secret-file is empty; leave the flag out for a public client")
	}
	return secret, nil
}
