// Package hosted runs the console beside the operator, for people who sign in
// with a Console account and act as the account's Kubernetes username, or
// sign in with an OpenID Connect provider and act with their own ID token.
//
// It serves HTTPS or nothing: its own TLS from certificate files it reads
// again when they change, or plain HTTP behind a proxy the installer declares
// terminates TLS. Without one of the two it does not start.
package hosted

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect/v2"
	"k8s.io/client-go/rest"

	"github.com/stokaro/ptah-console/internal/agentlink"
	"github.com/stokaro/ptah-console/internal/api"
	"github.com/stokaro/ptah-console/internal/audit"
	"github.com/stokaro/ptah-console/internal/auth/accounts"
	"github.com/stokaro/ptah-console/internal/auth/clientaddr"
	"github.com/stokaro/ptah-console/internal/auth/oidc"
	"github.com/stokaro/ptah-console/internal/auth/ratelimit"
	"github.com/stokaro/ptah-console/internal/auth/session"
	"github.com/stokaro/ptah-console/internal/auth/signin"
	"github.com/stokaro/ptah-console/internal/buildinfo"
	"github.com/stokaro/ptah-console/internal/enrollment"
	consolev1 "github.com/stokaro/ptah-console/internal/gen/ptah/console/v1"
	"github.com/stokaro/ptah-console/internal/gen/ptah/console/v1/consolev1connect"
	"github.com/stokaro/ptah-console/internal/kube"
	"github.com/stokaro/ptah-console/internal/postgres"
	"github.com/stokaro/ptah-console/internal/registry"
	"github.com/stokaro/ptah-console/internal/route"
	"github.com/stokaro/ptah-console/internal/scim"
	"github.com/stokaro/ptah-console/internal/server"
)

// generation is the configuration's. A new configuration is a new process,
// whose sessions all start over.
const generation = 1

// Options configure a hosted console.
type Options struct {
	ConfigPath    string
	PasswordsPath string
	// OIDCClientSecretFile holds the console's client secret at the
	// provider, for a configuration with oidc. Empty, the console is a public
	// client, which PKCE protects.
	OIDCClientSecretFile string
	// Listen is the address to serve on, such as ":8443".
	Listen string
	// TLSCertFile and TLSKeyFile serve HTTPS with a certificate read again
	// whenever either file changes.
	TLSCertFile string
	TLSKeyFile  string
	// TLSTerminatedUpstream declares that a proxy in front of the console
	// terminates HTTPS, so the console serves plain HTTP to it.
	TLSTerminatedUpstream bool
	ReadOnly              bool
	// Kube is the console's own configuration. Nil reads the one Kubernetes
	// gives a Pod.
	Kube   *rest.Config
	Assets fs.FS
	Logger *slog.Logger
	Audit  *audit.Logger
	// AuditDatabaseFile contains the audit writer's verified PostgreSQL URL.
	AuditDatabaseFile string
	// SessionDatabaseFile and SessionGeneration enable shared hosted
	// account sessions.
	SessionDatabaseFile string
	SessionKeyFile      string
	SessionGeneration   int64
	sessionStore        session.Repository
	stateDB             *sql.DB
	stateSeal           *postgres.Seal
	directory           *scim.Directory
	peers               *agentlink.Peers
	// Peer settings secure the relay between replicas that serve agents.
	PeerAddress    string
	PeerPort       int
	PeerServerName string
	PeerCertFile   string
	PeerKeyFile    string
	PeerCAFile     string
	Stdout         io.Writer
	// Listening, when set, is told the address the console listens on.
	Listening func(net.Addr)
	// AgentListen, when set, serves the agents of the registry's connections
	// on an address of their own, with a certificate of its own from the
	// console's CA: AgentTLSCertFile and AgentTLSKeyFile, read again when
	// either changes.
	AgentListen      string
	AgentTLSCertFile string
	AgentTLSKeyFile  string
	// AgentListening, when set, is told the address agents dial.
	AgentListening func(net.Addr)
	// AgentPing is how long the agent listener waits to hear from a channel
	// before it pings, and then for the answer; zero is wire.Ping.
	AgentPing time.Duration
	// Now is the clock sign-in limits are kept by; nil is time.Now.
	Now func() time.Time
	// PerLogin and PerAddress override the sign-in limits; zero keeps
	// signin's defaults.
	PerLogin, PerAddress signin.Limits
}

// transportProblem says why the options do not serve HTTPS.
func (o Options) transportProblem() error {
	files := o.TLSCertFile != "" || o.TLSKeyFile != ""
	switch {
	case files && o.TLSTerminatedUpstream:
		return errors.New("give a certificate or --tls-terminated-upstream, not both")
	case files && (o.TLSCertFile == "" || o.TLSKeyFile == ""):
		return errors.New("--tls-cert-file and --tls-key-file go together")
	case !files && !o.TLSTerminatedUpstream:
		return errors.New("a hosted console serves HTTPS only: give --tls-cert-file and --tls-key-file, " +
			"or --tls-terminated-upstream when a proxy in front of it terminates TLS")
	}
	return nil
}

// Run serves the console until ctx ends.
func Run(ctx context.Context, options Options) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	if err := options.transportProblem(); err != nil {
		return err
	}
	options.defaults()
	config, passwords, err := accounts.Load(options.ConfigPath, options.PasswordsPath)
	if err != nil {
		return err
	}
	if err := options.configurationProblem(config); err != nil {
		return err
	}
	closeAudit, err := options.openAudit(ctx, config.InstallationID)
	if err != nil {
		return err
	}
	defer func() { cancel(); closeAudit() }()
	closeState, err := options.openSharedState(ctx, config, passwords)
	if err != nil {
		return err
	}
	defer func() { cancel(); closeState() }()
	if config.SCIM != nil {
		options.directory, err = scim.New(ctx, options.stateDB, config, options.SessionGeneration, options.Audit, options.Logger)
		if err != nil {
			return err
		}
	}
	kubeConfig := options.Kube
	if kubeConfig == nil {
		if kubeConfig, err = rest.InClusterConfig(); err != nil {
			return fmt.Errorf("read the console's own Kubernetes identity: %w", err)
		}
	}
	if err := checkThisCluster(ctx, kubeConfig, config); err != nil {
		return err
	}
	agentListener, err := options.listenForAgents(kubeConfig, config)
	if err != nil {
		return err
	}
	if agentListener != nil {
		defer func() { _ = agentListener.listener.Close() }()
	}
	peer, err := options.listenForPeers(agentListener, config)
	if err != nil {
		return err
	}
	if peer != nil {
		defer func() { _ = peer.listener.Close() }()
		options.peers = peer.peers
	}
	browser, err := options.browserFor(ctx, config, passwords, kubeConfig, agentListener)
	if err != nil {
		return err
	}
	return options.serveBrowser(ctx, config, kubeConfig, browser, agentListener, peer)
}

func (o Options) serveBrowser(ctx context.Context, config *accounts.Config, kubeConfig *rest.Config,
	browser *browserSide, agentListener *agents, peer *peerListener,
) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	listener, err := net.Listen("tcp", o.Listen)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", o.Listen, err)
	}
	if o.Listening != nil {
		o.Listening(listener.Addr())
	}
	go browser.store.Run(ctx, time.Minute)
	served := server.Serve(ctx, server.NewHTTPServer(browser.handler, browser.tls, o.Logger), []net.Listener{listener})
	peersServed := make(<-chan error)
	if peer != nil {
		peersServed = server.Serve(ctx, peer.server, []net.Listener{peer.listener})
	}
	agentsServed := make(<-chan error)
	if agentListener != nil {
		if agentsServed, err = agentListener.serve(ctx, kubeConfig, config.Registry.Namespace, o.Now, o.Logger); err != nil {
			return err
		}
		if o.AgentListening != nil {
			o.AgentListening(agentListener.listener.Addr())
		}
		fmt.Fprintf(o.Stdout, "Agents of external clusters dial %s\n", agentListener.listener.Addr())
	}
	transport := "HTTPS"
	if browser.tls == nil {
		transport = "HTTP behind a proxy that terminates TLS"
	}
	fmt.Fprintf(o.Stdout, "Ptah Console for installation %s serves %s on %s, over %s\n",
		config.InstallationID, browser.origin, listener.Addr(), transport)
	select {
	case err := <-served:
		return err
	case err := <-agentsServed:
		cancel()
		<-served
		return err
	case err := <-peersServed:
		cancel()
		<-served
		return err
	}
}

func (o *Options) openAudit(ctx context.Context, installation string) (func(), error) {
	if o.AuditDatabaseFile == "" {
		return func() {}, nil
	}
	db, err := postgres.Open(ctx, o.AuditDatabaseFile)
	if err != nil {
		return nil, fmt.Errorf("open audit history: %w", err)
	}
	history, err := audit.NewHistory(ctx, db, installation, o.Logger)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	o.Audit = o.Audit.WithHistory(history)
	go history.Run(ctx)
	return func() { _ = db.Close() }, nil
}

func (o *Options) openSharedState(ctx context.Context, config *accounts.Config, passwords *accounts.Passwords) (func(), error) {
	if o.SessionDatabaseFile == "" {
		return func() {}, nil
	}
	revision, err := configRevision(config, passwords)
	if err != nil {
		return nil, err
	}
	seal, err := postgres.LoadSeal(o.SessionKeyFile)
	if err != nil {
		return nil, fmt.Errorf("open shared sessions: %w", err)
	}
	db, err := postgres.Open(ctx, o.SessionDatabaseFile)
	if err != nil {
		return nil, fmt.Errorf("open shared sessions: %w", err)
	}
	store, err := session.NewPostgresStore(ctx, db, config.InstallationID,
		o.SessionGeneration, revision+":"+seal.KeyID(), session.Options{})
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open shared sessions: %w", err)
	}
	o.stateDB, o.stateSeal, o.sessionStore = db, seal, store
	return func() { _ = db.Close() }, nil
}

// defaults fills what the caller left out.
func (o *Options) defaults() {
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	if o.Audit == nil {
		o.Audit = audit.Discard()
	}
	if o.Stdout == nil {
		o.Stdout = io.Discard
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// configurationProblem says why the options do not fit the configuration.
func (o Options) configurationProblem(config *accounts.Config) error {
	if config.OIDC == nil && o.OIDCClientSecretFile != "" {
		return errors.New("--oidc-client-secret-file is for a configuration with oidc; this one lists accounts")
	}
	if config.SCIM != nil && o.SessionDatabaseFile == "" {
		return errors.New("scim needs the shared PostgreSQL session store")
	}
	if o.SessionDatabaseFile != "" {
		if o.SessionGeneration < 1 || o.SessionKeyFile == "" {
			return errors.New("shared sessions need a positive --session-generation and --session-key-file")
		}
	}
	return o.agentsProblem(config)
}

// configRevision requires every replica serving one generation to use the
// same configuration and password hashes.
func configRevision(config *accounts.Config, passwords *accounts.Passwords) (string, error) {
	raw, err := json.Marshal(config)
	if err != nil {
		return "", err
	}
	sum := sha256.New()
	_, _ = sum.Write(raw)
	if passwords != nil {
		for _, account := range config.Accounts {
			hash, _ := passwords.Hash(account.ID)
			_, _ = io.WriteString(sum, strconv.Itoa(len(hash))+":")
			_, _ = sum.Write(hash)
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

// browserFor is the browser's side for how the configuration signs people
// in: with an OpenID Connect provider, or with Console accounts.
func (o Options) browserFor(ctx context.Context, config *accounts.Config, passwords *accounts.Passwords, kubeConfig *rest.Config, agents *agents) (*browserSide, error) {
	if config.OIDC != nil && !config.OIDC.Delegated {
		return o.oidcBrowser(ctx, config, kubeConfig)
	}
	return o.browser(ctx, config, passwords, kubeConfig, agents)
}

// browserSide is what serves people: the web app and the console's services
// behind a session, on the browser's listener.
type browserSide struct {
	handler http.Handler
	store   session.Repository
	tls     *tls.Config
	origin  string
}

func (o Options) browser(ctx context.Context, config *accounts.Config, passwords *accounts.Passwords, kubeConfig *rest.Config, agents *agents) (*browserSide, error) {
	usernames := make(map[string]string, len(config.Accounts))
	displayNames := make(map[string]string, len(config.Accounts))
	for _, account := range config.Accounts {
		usernames[account.ID] = config.Username(account)
		displayNames[account.ID] = account.DisplayName
	}
	factory, err := kube.NewHostedFactory(kubeConfig, usernames, o.generation())
	if err != nil {
		return nil, err
	}
	tlsConfig, err := o.tlsConfig()
	if err != nil {
		return nil, err
	}
	origin, err := originOf(config.PublicURL)
	if err != nil {
		return nil, err
	}
	store := o.sessionStore
	if store == nil {
		store = session.NewStore(session.Options{})
	}
	cookies := session.Cookies{Secure: true}
	signIn, err := o.accountSignIn(ctx, config, passwords, store, cookies, factory, displayNames, origin)
	if err != nil {
		return nil, err
	}
	scope := api.Scope{Candidates: config.Namespaces, Ceiling: config.Namespaces}
	interceptors := []connect.ServerInterceptor{
		session.Interceptor(store, cookies,
			consolev1connect.InfoServiceGetInfoProcedure,
			consolev1connect.SessionServiceLoginProcedure),
	}
	policy, err := compilePolicy(config, o.Audit)
	if err != nil {
		return nil, err
	}
	if policy != nil {
		interceptors = append(interceptors, policy.intercept)
	}
	if o.ReadOnly {
		interceptors = append(interceptors, api.ReadOnly(
			consolev1connect.SessionServiceLoginProcedure,
			consolev1connect.SessionServiceLogoutProcedure))
	}
	var connections *api.ConnectionService
	if agents != nil {
		// After the session and read-only checks: a routed request is a
		// signed-in person's, and a read-only console sends no change to any
		// cluster.
		housekeeping, err := kube.NewClient(kubeConfig)
		if err != nil {
			return nil, err
		}
		router := route.New(agents.hub, housekeeping, factory, config.Registry.Namespace, config.Registry.ConnectionUID, o.Audit)
		interceptors = append(interceptors, router.Interceptor())
		connections = api.NewConnectionService(factory, housekeeping, enrollmentSelf(config), o.Now, o.Audit)
		connections.Validity = agentlink.DefaultValidity
		connections.Activated = agents.hub.EndPending
		connections.Ended = agents.hub.End
		connections.Connected = agents.hub.Connected
		if o.stateDB != nil {
			connections.PendingConnected = agents.hub.PendingConnected
		}
		connections.ThisCluster = config.Registry.ConnectionUID
	}
	handler, err := server.New(server.Options{
		Mode:         consolev1.Mode_MODE_HOSTED,
		Info:         signIn.info,
		ReadOnly:     o.ReadOnly,
		Assets:       o.Assets,
		Origins:      []string{origin},
		Logger:       o.Logger,
		Interceptors: interceptors,
		Pages:        signIn.pages,
		Services: []func(*connect.Server){func(rpc *connect.Server) {
			api.Register(rpc, signIn.sessions, factory, scope, o.Audit)
			if connections != nil {
				consolev1connect.RegisterConnectionServiceHandler(rpc, connections)
			}
		}},
	})
	if err != nil {
		return nil, err
	}
	return &browserSide{handler: handler, store: store, tls: tlsConfig, origin: origin}, nil
}

type browserSignIn struct {
	sessions *api.Session
	info     api.InfoFacts
	pages    map[string]http.Handler
}

// accountSignIn chooses how a person proves they can use an existing Console
// account. Kubernetes clients and routing are the same for either method.
func (o Options) accountSignIn(ctx context.Context, config *accounts.Config, passwords *accounts.Passwords, store session.Repository,
	cookies session.Cookies, factory *kube.HostedFactory, displayNames map[string]string, origin string,
) (browserSignIn, error) {
	facts := api.SessionFacts{Mode: consolev1.Mode_MODE_HOSTED, SignIn: consolev1.SignIn_SIGN_IN_ACCOUNTS, ReadOnly: o.ReadOnly}
	addresses := clientaddr.New(config.Proxies())
	if config.OIDC != nil {
		provider, err := o.oidcProvider(ctx, config.OIDC, origin)
		if err != nil {
			return browserSignIn{}, err
		}
		facts.SignIn = consolev1.SignIn_SIGN_IN_OIDC_DELEGATED
		pages, choices, err := o.delegatedPages(ctx, config, provider, store, cookies, origin, addresses)
		if err != nil {
			return browserSignIn{}, err
		}
		if o.directory != nil {
			maps.Copy(pages, o.directory.Pages())
		}
		sessions := api.NewOIDCSession(store, cookies, provider.Name(), func(p kube.Principal) string {
			return displayNames[p.AccountID]
		}, factory, facts, o.Audit)
		return browserSignIn{
			sessions: sessions, info: api.InfoFacts{SignIn: facts.SignIn, SignInProvider: provider.Name(), SignInProviders: choices}, pages: pages,
		}, nil
	}
	verifier, err := signin.New(signin.Options{
		Config: config, Passwords: passwords, Now: o.Now, PerLogin: o.PerLogin, PerAddress: o.PerAddress,
	})
	if err != nil {
		return browserSignIn{}, err
	}
	sessions := api.NewHostedSession(store, cookies, api.HostedAccounts{
		Verifier: verifier, Generation: o.generation(), DisplayNames: displayNames, Addresses: addresses,
	}, factory, facts, o.Audit)
	return browserSignIn{sessions: sessions, info: api.InfoFacts{SignIn: facts.SignIn}}, nil
}

func (o Options) delegatedPages(ctx context.Context, config *accounts.Config, primary *oidc.Provider, store session.Repository,
	cookies session.Cookies, origin string, addresses clientaddr.Resolver,
) (map[string]http.Handler, []*consolev1.SignInProvider, error) {
	pages := make(map[string]http.Handler)
	starts := ratelimit.New(startsEvery, startsBurst, startsKeys)
	addProvider := func(provider *oidc.Provider, suffix string) *consolev1.SignInProvider {
		signIn := &oidcSignIn{
			signer: o.signer(provider, config.InstallationID), store: store, cookies: cookies, generation: o.generation(),
			delegated: config, directory: o.directory, starts: starts, addresses: addresses, audit: o.Audit, logger: o.Logger, now: o.Now,
		}
		signIn.addPages(pages, suffix)
		return &consolev1.SignInProvider{Name: provider.Name(), LoginPath: oidc.LoginPath + suffix}
	}
	base := addProvider(primary, "")
	if len(config.OIDC.Providers) == 0 {
		return pages, nil, nil
	}
	choices := []*consolev1.SignInProvider{base}
	for _, entry := range config.OIDC.Providers {
		secret, err := readClientSecret(entry.ClientSecretFile)
		if err != nil {
			return nil, nil, fmt.Errorf("OIDC provider %s: %w", entry.ID, err)
		}
		suffix := "/" + entry.ID
		provider, err := oidc.NewProviderAt(ctx, entry.ClientConfig(), origin+oidc.CallbackPath+suffix, secret, o.Now)
		if err != nil {
			return nil, nil, fmt.Errorf("OIDC provider %s: %w", entry.ID, err)
		}
		choices = append(choices, addProvider(provider, suffix))
	}
	return pages, choices, nil
}

func (o Options) signer(provider *oidc.Provider, installation string) *oidc.Signer {
	if o.stateDB != nil {
		return oidc.NewSharedSigner(provider, o.Now, o.stateDB, o.stateSeal, installation, o.SessionGeneration)
	}
	return oidc.NewSigner(provider, o.Now)
}

func (o Options) generation() uint64 {
	if o.SessionGeneration > 0 && o.stateDB != nil {
		return uint64(o.SessionGeneration)
	}
	return generation
}

// tlsConfig is nil behind a proxy that terminates TLS.
func (o Options) tlsConfig() (*tls.Config, error) {
	if o.TLSTerminatedUpstream {
		return nil, nil
	}
	certificate := &certificateFiles{certFile: o.TLSCertFile, keyFile: o.TLSKeyFile, logger: o.Logger}
	if _, err := certificate.get(nil); err != nil {
		return nil, fmt.Errorf("load the TLS certificate: %w", err)
	}
	return &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: certificate.get}, nil
}

// originOf is the scheme and host of the public URL, which is what the
// server compares a request's Host and Origin with.
func originOf(publicURL string) (string, error) {
	address, err := url.Parse(publicURL)
	if err != nil {
		return "", fmt.Errorf("publicURL: %w", err)
	}
	return address.Scheme + "://" + address.Host, nil
}

// checkThisCluster refuses to start when the registry is on and this
// cluster's entry disagrees with the configuration the console was given.
func checkThisCluster(ctx context.Context, kubeConfig *rest.Config, config *accounts.Config) error {
	if config.Registry == nil {
		return nil
	}
	housekeeping, err := kube.NewClient(kubeConfig)
	if err != nil {
		return err
	}
	return registry.CheckThisCluster(ctx, housekeeping, registry.ThisCluster{
		Namespace: config.Registry.Namespace, Name: config.Registry.ThisCluster,
		ConnectionUID: config.Registry.ConnectionUID, InstallationID: config.InstallationID,
		Namespaces: config.Namespaces,
	})
}

// enrollmentSelf is what an enrollment file says about this console.
func enrollmentSelf(config *accounts.Config) enrollment.Self {
	ids := make([]string, 0, len(config.Accounts))
	for _, account := range config.Accounts {
		ids = append(ids, account.ID)
	}
	return enrollment.Self{
		Namespace: config.Registry.Namespace, InstallationID: config.InstallationID, Accounts: ids,
		Agents: enrollment.Console{
			Address: config.Registry.Agents.Address, ServerName: config.Registry.Agents.ServerName,
			CABundle: config.Registry.Agents.CABundle,
		},
		Chart: enrollment.Chart{Reference: AgentChart, Version: strings.TrimPrefix(buildinfo.Read().Version, "v")},
	}
}

// AgentChart is where the agent chart is released.
const AgentChart = "oci://ghcr.io/stokaro/charts/ptah-console-agent"
