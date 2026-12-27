// Package accounts reads who may sign in to a hosted console: the accounts,
// the Kubernetes username each one acts as, and the bcrypt hash each one signs
// in with.
//
// The configuration is a YAML file the installer writes, usually from a
// ConfigMap, and the hashes are an htpasswd file, usually from a Secret. A
// file with anything wrong in it is refused whole, and every problem in it is
// reported at once, so an installer fixes it in one pass.
package accounts

import (
	"bytes"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
	"unicode"

	"sigs.k8s.io/yaml"
)

// The configuration file's version and kind.
const (
	APIVersion = "console.ptah.run/v1alpha1"
	Kind       = "HostedConfiguration"
)

// UsernamePrefix starts every Kubernetes username an account acts as.
const UsernamePrefix = "ptah-console:"

const (
	maxFileBytes        = 1 << 20
	maxLoginBytes       = 254
	maxDisplayNameBytes = 128
	maxTrustedProxies   = 64
	// maxNamespaces is the most namespaces a console reads, api.MaxNamespaces,
	// which this package does not import.
	maxNamespaces = 64
)

// Config is the hosted console's configuration file.
type Config struct {
	APIVersion string `json:"apiVersion"`
	Kind       string `json:"kind"`
	// InstallationID tells this console's Kubernetes usernames apart from
	// another installation's in the same cluster.
	InstallationID string `json:"installationID"`
	// PublicURL is the HTTPS address people open the console at.
	PublicURL string `json:"publicURL"`
	// Namespaces is the ceiling: the console shows nothing outside them,
	// whatever an account's RBAC allows.
	Namespaces []string  `json:"namespaces"`
	Accounts   []Account `json:"accounts"`
	// TrustedProxies are the networks of the proxies in front of the console,
	// such as the ingress controller's Pods. Only a request whose connection
	// comes from one of them has its X-Forwarded-For read, to count sign-in
	// attempts per client rather than per proxy. Empty, the header is never
	// read.
	TrustedProxies []string `json:"trustedProxies,omitempty"`
	// Registry is where the console's registry of connections is, when one is
	// installed. Absent, the console reaches only the cluster it runs in.
	Registry *Registry `json:"registry,omitempty"`
	// OIDC replaces password sign-in. In delegated mode it authenticates
	// the people who use the listed Console accounts.
	OIDC *OIDC `json:"oidc,omitempty"`
	// NativeTargets are API servers configured for per-target sign-in.
	NativeTargets []NativeTarget `json:"nativeTargets,omitempty"`
	// Policy optionally restricts which Console accounts may use a
	// connection and operation. Kubernetes RBAC still applies.
	Policy *Policy `json:"policy,omitempty"`
	// SCIM permits a provisioner to manage approved bindings for one issuer.
	SCIM *SCIM `json:"scim,omitempty"`
}

// Policy defaults to denying operations that match no rule.
type Policy struct {
	Rules []AccessRule `json:"rules"`
}

// AccessRule allows exact RPC methods on one connection for listed accounts.
type AccessRule struct {
	Accounts   []string `json:"accounts"`
	Connection string   `json:"connection"`
	Methods    []string `json:"methods"`
}

// SCIM names an issuer and the provisioner's bearer credential verifier.
type SCIM struct {
	Issuer           string `json:"issuer"`
	CredentialSHA256 string `json:"credentialSHA256"`
}

// NativeTarget names an immutable API destination and the OIDC client whose
// ID tokens it accepts.
type NativeTarget struct {
	ID          string       `json:"id"`
	DisplayName string       `json:"displayName"`
	APIServer   string       `json:"apiServer"`
	ServerName  string       `json:"serverName"`
	CABundle    string       `json:"caBundle"`
	Provider    OIDCProvider `json:"provider"`
	Connector   *Connector   `json:"connector,omitempty"`
}

// Connector approves the outbound transport for one target.
type Connector struct {
	CredentialSHA256 string    `json:"credentialSHA256"`
	ExpiresAt        time.Time `json:"expiresAt"`
}

// OIDC is the provider a hosted console signs people in with.
type OIDC struct {
	// Delegated uses an approved Console account after verifying the ID
	// token. By default the hosting API server receives the ID token.
	Delegated bool `json:"delegated,omitempty"`
	// AccountBindings are the administrator-approved provider identities.
	AccountBindings []OIDCAccountBinding `json:"accountBindings,omitempty"`
	// Providers extends delegated sign-in with additional approved issuers.
	Providers []OIDCProvider `json:"providers,omitempty"`
	// IssuerURL is the provider's issuer, exactly as its ID tokens name it.
	IssuerURL string `json:"issuerURL"`
	// ClientID is the console's client at the provider, and the audience its
	// ID tokens carry.
	ClientID string `json:"clientID"`
	// DisplayName names the provider on the sign-in page.
	DisplayName string `json:"displayName,omitempty"`
	// IssuerCA is the CA, in PEM, the console trusts for the issuer. Absent,
	// the system's roots are trusted.
	IssuerCA string `json:"issuerCA,omitempty"`
	// ExtraScopes are asked for beside openid, such as the scope a provider
	// puts groups under, or offline_access for a refresh token.
	ExtraScopes []string `json:"extraScopes,omitempty"`
}

// OIDCProvider is an additional provider in delegated mode.
type OIDCProvider struct {
	ID               string   `json:"id"`
	IssuerURL        string   `json:"issuerURL"`
	ClientID         string   `json:"clientID"`
	DisplayName      string   `json:"displayName,omitempty"`
	IssuerCA         string   `json:"issuerCA,omitempty"`
	ExtraScopes      []string `json:"extraScopes,omitempty"`
	ClientSecretFile string   `json:"clientSecretFile,omitempty"`
}

// ClientConfig returns the OpenID Connect client parameters of a provider.
func (p OIDCProvider) ClientConfig() *OIDC {
	return &OIDC{IssuerURL: p.IssuerURL, ClientID: p.ClientID, DisplayName: p.DisplayName, IssuerCA: p.IssuerCA, ExtraScopes: p.ExtraScopes}
}

// OIDCAccountBinding associates an exact provider identity with one
// preexisting account ID, which supplies the Kubernetes username.
type OIDCAccountBinding struct {
	Issuer    string `json:"issuer"`
	Subject   string `json:"subject"`
	AccountID string `json:"accountID"`
	// ExternalID is set on bindings managed by the issuer's SCIM client.
	ExternalID string `json:"externalID,omitempty"`
}

// BoundAccountID looks up a verified issuer and subject. A missing binding
// grants no identity.
func (o *OIDC) BoundAccountID(issuer, subject string) (string, bool) {
	binding, found := o.Binding(issuer, subject)
	return binding.AccountID, found
}

// Binding returns the administrator's mapping for an exact issuer and subject.
func (o *OIDC) Binding(issuer, subject string) (OIDCAccountBinding, bool) {
	for _, binding := range o.AccountBindings {
		if binding.Issuer == issuer && binding.Subject == subject {
			return binding, true
		}
	}
	return OIDCAccountBinding{}, false
}

// Registry names the registry and the entry of the cluster the console runs
// in, which the console holds to this configuration when it starts.
type Registry struct {
	// Namespace is where the registry's entries are: the console's own.
	Namespace string `json:"namespace"`
	// ThisCluster is the name of the entry of the cluster the console runs in.
	ThisCluster string `json:"thisCluster"`
	// ConnectionUID is that entry's connection UID.
	ConnectionUID string `json:"connectionUID"`
	// Agents is where the agents of external clusters dial the console, as
	// an enrollment file tells them. A console without it enrolls nothing.
	Agents *RegistryAgents `json:"agents,omitempty"`
}

// RegistryAgents is the console's agent listener as agents see it.
type RegistryAgents struct {
	// Address is the https root agents dial.
	Address string `json:"address"`
	// ServerName is the name the listener's certificate carries.
	ServerName string `json:"serverName"`
	// CABundle is the console's own CA, in PEM, the only one agents trust
	// for it.
	CABundle string `json:"caBundle"`
}

// Proxies is TrustedProxies, parsed. A configuration ParseConfig accepted
// parses whole.
func (c *Config) Proxies() []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(c.TrustedProxies))
	for _, text := range c.TrustedProxies {
		if prefix, err := netip.ParsePrefix(text); err == nil {
			prefixes = append(prefixes, prefix)
		}
	}
	return prefixes
}

// Account is one person who may sign in.
type Account struct {
	// ID is part of the account's Kubernetes username, so RBAC bindings name
	// it. It never changes; a person who needs a new one gets a new account.
	ID string `json:"id"`
	// Login is what the person types to sign in. It may change.
	Login       string `json:"login"`
	DisplayName string `json:"displayName,omitempty"`
}

// Username is the Kubernetes username the account acts as. It is built here
// from the configuration and nothing else.
func (c *Config) Username(account Account) string {
	return UsernamePrefix + c.InstallationID + ":" + account.ID
}

// InvalidError lists every problem found in one file.
type InvalidError struct {
	Problems []string
}

func (e *InvalidError) Error() string {
	return "refused:\n  - " + strings.Join(e.Problems, "\n  - ")
}

// ParseConfig reads and checks a configuration file.
func ParseConfig(data []byte) (*Config, error) {
	var config Config
	if err := yaml.UnmarshalStrict(data, &config); err != nil {
		return nil, &InvalidError{Problems: []string{"not a configuration: " + err.Error()}}
	}
	if problems := config.problems(); len(problems) > 0 {
		return nil, &InvalidError{Problems: problems}
	}
	return &config, nil
}

// Load reads and checks a configuration file and the passwords for it. A
// configuration with oidc has no passwords, and naming a passwords file for
// one is refused rather than ignored.
func Load(configPath, passwordsPath string) (*Config, *Passwords, error) {
	data, err := readBounded(configPath)
	if err != nil {
		return nil, nil, err
	}
	config, err := ParseConfig(data)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", configPath, err)
	}
	if config.OIDC != nil {
		if passwordsPath != "" {
			return nil, nil, fmt.Errorf("%s: signs people in with oidc, which reads no passwords file; leave out --passwords", configPath)
		}
		return config, nil, nil
	}
	if passwordsPath == "" {
		return nil, nil, fmt.Errorf("%s: lists accounts, whose passwords are a file of their own; give --passwords", configPath)
	}
	data, err = readBounded(passwordsPath)
	if err != nil {
		return nil, nil, err
	}
	passwords, err := ParsePasswords(data, config)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", passwordsPath, err)
	}
	return config, passwords, nil
}

func readBounded(path string) ([]byte, error) {
	file, err := os.Open(path) // #nosec G304 -- the installer names the file, by flag.
	if err != nil {
		return nil, err
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, maxFileBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if len(data) > maxFileBytes {
		return nil, fmt.Errorf("%s: larger than %d bytes", path, maxFileBytes)
	}
	return data, nil
}

// label is what an installation ID, an account ID and a namespace look like:
// a DNS label, which also keeps ':' out of a Kubernetes username's parts.
var label = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)

const labelRule = "must be 1 to 63 lowercase letters, digits and hyphens, starting and ending with a letter or digit"

func (c *Config) problems() []string {
	var problems []string
	add := func(field, format string, args ...any) {
		problems = append(problems, field+": "+fmt.Sprintf(format, args...))
	}
	if c.APIVersion != APIVersion {
		add("apiVersion", "must be %s", APIVersion)
	}
	if c.Kind != Kind {
		add("kind", "must be %s", Kind)
	}
	if !label.MatchString(c.InstallationID) {
		add("installationID", labelRule)
	}
	if problem := publicURLProblem(c.PublicURL); problem != "" {
		add("publicURL", "%s", problem)
	}
	problems = append(problems, namespaceProblems(c.Namespaces)...)
	switch {
	case c.OIDC != nil && !c.OIDC.Delegated && len(c.Accounts) > 0:
		add("accounts", "a configuration with oidc signs people in through the provider and lists no account")
	case c.OIDC != nil && c.OIDC.Delegated && len(c.Accounts) == 0:
		add("accounts", "delegated oidc needs existing Console accounts")
	case c.OIDC == nil && len(c.Accounts) == 0:
		add("accounts", "lists no account, and there is no oidc to sign people in with")
	}
	if c.OIDC != nil && !c.OIDC.Delegated && c.Registry != nil {
		add("registry", "external clusters are reached through agents that act as Console accounts, so a configuration with oidc has no registry")
	}
	problems = append(problems, proxyProblems(c.TrustedProxies)...)
	if c.Registry != nil {
		problems = append(problems, c.Registry.problems()...)
	}
	if c.OIDC != nil {
		problems = append(problems, c.OIDC.problems()...)
		problems = append(problems, c.OIDC.providerProblems()...)
		problems = append(problems, c.OIDC.bindingProblems(c.Accounts)...)
	}
	problems = append(problems, c.nativeTargetProblems()...)
	problems = append(problems, c.policyProblems()...)
	problems = append(problems, c.scimProblems()...)
	return append(problems, accountProblems(c.Accounts)...)
}

func namespaceProblems(namespaces []string) []string {
	var problems []string
	if len(namespaces) == 0 {
		problems = append(problems, "namespaces: names no namespace; the console shows only the namespaces listed here")
	}
	if len(namespaces) > maxNamespaces {
		problems = append(problems, fmt.Sprintf("namespaces: lists more than %d namespaces, the most the console reads", maxNamespaces))
	}
	seen := make(map[string]int)
	for i, namespace := range namespaces {
		field := fmt.Sprintf("namespaces[%d]", i)
		if !label.MatchString(namespace) {
			problems = append(problems, field+": "+labelRule)
		}
		if first, duplicate := seen[namespace]; duplicate {
			problems = append(problems, fmt.Sprintf("%s: repeats namespaces[%d]", field, first))
			continue
		}
		seen[namespace] = i
	}
	return problems
}

func (c *Config) scimProblems() []string {
	if c.OIDC == nil || !c.OIDC.Delegated {
		if c.SCIM != nil {
			return []string{"scim: requires delegated oidc"}
		}
		return nil
	}
	var problems []string
	if c.SCIM != nil {
		decoded, err := hex.DecodeString(c.SCIM.CredentialSHA256)
		if err != nil || len(decoded) != 32 {
			problems = append(problems, "scim.credentialSHA256: must be a SHA-256 verifier in hex")
		}
		configured := c.SCIM.Issuer == c.OIDC.IssuerURL
		for _, provider := range c.OIDC.Providers {
			configured = configured || c.SCIM.Issuer == provider.IssuerURL
		}
		if !configured {
			problems = append(problems, "scim.issuer: needs a configured OIDC issuer")
		}
	}
	ids := make(map[string]bool)
	for i, binding := range c.OIDC.AccountBindings {
		if binding.ExternalID == "" {
			continue
		}
		field := fmt.Sprintf("oidc.accountBindings[%d].externalID", i)
		if c.SCIM == nil || binding.Issuer != c.SCIM.Issuer {
			problems = append(problems, field+": needs the SCIM-managed issuer")
		}
		if len(binding.ExternalID) > 255 || strings.IndexFunc(binding.ExternalID, unicode.IsControl) >= 0 {
			problems = append(problems, field+": must be printable and no longer than 255 bytes")
		}
		if ids[binding.ExternalID] {
			problems = append(problems, field+": repeats a SCIM external ID")
		}
		ids[binding.ExternalID] = true
	}
	return problems
}

func (c *Config) policyProblems() []string {
	if c.Policy == nil {
		return nil
	}
	if c.OIDC != nil && !c.OIDC.Delegated {
		return []string{"policy: requires Console accounts"}
	}
	if len(c.Policy.Rules) > 1024 {
		return []string{"policy.rules: lists more than 1024 rules"}
	}
	var problems []string
	ids := make(map[string]bool, len(c.Accounts))
	for _, account := range c.Accounts {
		ids[account.ID] = true
	}
	for i, rule := range c.Policy.Rules {
		field := fmt.Sprintf("policy.rules[%d]", i)
		if rule.Connection != "in-cluster" && !uuid.MatchString(rule.Connection) {
			problems = append(problems, field+".connection: needs in-cluster or an exact connection UID")
		}
		if len(rule.Accounts) == 0 || len(rule.Methods) == 0 {
			problems = append(problems, field+": needs at least one account and method")
		}
		for _, id := range rule.Accounts {
			if !ids[id] {
				problems = append(problems, field+".accounts: contains an unknown account ID")
			}
		}
	}
	return problems
}

func (c *Config) nativeTargetProblems() []string {
	if len(c.NativeTargets) == 0 {
		return nil
	}
	if c.OIDC == nil || c.OIDC.Delegated {
		return []string{"nativeTargets: requires native oidc sign-in"}
	}
	if len(c.NativeTargets) > 16 {
		return []string{"nativeTargets: lists more than 16 targets"}
	}
	ids := make(map[string]bool)
	audiences := map[string]bool{c.OIDC.ClientID: true}
	var problems []string
	for i, target := range c.NativeTargets {
		field := fmt.Sprintf("nativeTargets[%d]", i)
		if !label.MatchString(target.ID) || ids[target.ID] {
			problems = append(problems, field+".id: needs a unique DNS label")
		}
		ids[target.ID] = true
		if target.DisplayName == "" || displayNameProblem(target.DisplayName) != "" {
			problems = append(problems, field+".displayName: needs a printable target name")
		}
		if problem := publicURLProblem(target.APIServer); problem != "" {
			problems = append(problems, field+".apiServer: "+problem)
		}
		if len(target.ServerName) > 253 || !subdomain.MatchString(target.ServerName) {
			problems = append(problems, field+".serverName: needs the API server's DNS name")
		}
		if !holdsCertificate(target.CABundle) {
			problems = append(problems, field+".caBundle: holds no PEM certificate")
		}
		if audiences[target.Provider.ClientID] {
			problems = append(problems, field+".provider.clientID: must be distinct from other targets' audiences")
		}
		audiences[target.Provider.ClientID] = true
		for _, problem := range target.Provider.ClientConfig().problems() {
			problems = append(problems, field+".provider"+strings.TrimPrefix(problem, "oidc"))
		}
		problems = append(problems, target.Connector.problems(field+".connector")...)
	}
	return problems
}

func (c *Connector) problems(field string) []string {
	if c == nil {
		return nil
	}
	var problems []string
	decoded, err := hex.DecodeString(c.CredentialSHA256)
	if err != nil || len(decoded) != 32 {
		problems = append(problems, field+".credentialSHA256: must be a SHA-256 verifier in hex")
	}
	if c.ExpiresAt.IsZero() {
		problems = append(problems, field+".expiresAt: needs a credential expiry")
	}
	return problems
}

func (o *OIDC) providerProblems() []string {
	if !o.Delegated && len(o.Providers) > 0 {
		return []string{"oidc.providers: requires delegated oidc"}
	}
	if len(o.Providers) > 15 {
		return []string{"oidc.providers: lists more than 15 additional providers"}
	}
	ids := map[string]bool{"default": true}
	issuers := map[string]bool{o.IssuerURL: true}
	var problems []string
	for i, provider := range o.Providers {
		field := fmt.Sprintf("oidc.providers[%d]", i)
		if !label.MatchString(provider.ID) || ids[provider.ID] {
			problems = append(problems, field+".id: needs a unique DNS label other than default")
		}
		if issuers[provider.IssuerURL] {
			problems = append(problems, field+".issuerURL: repeats a configured issuer")
		}
		ids[provider.ID] = true
		issuers[provider.IssuerURL] = true
		for _, problem := range provider.ClientConfig().problems() {
			problems = append(problems, field+strings.TrimPrefix(problem, "oidc"))
		}
	}
	return problems
}

func (o *OIDC) bindingProblems(accounts []Account) []string {
	if !o.Delegated && len(o.AccountBindings) > 0 {
		return []string{"oidc.accountBindings: requires delegated oidc"}
	}
	ids := make(map[string]bool, len(accounts))
	for _, account := range accounts {
		ids[account.ID] = true
	}
	issuers := map[string]bool{o.IssuerURL: true}
	for _, provider := range o.Providers {
		issuers[provider.IssuerURL] = true
	}
	var problems []string
	seen := make(map[[2]string]bool, len(o.AccountBindings))
	for i, binding := range o.AccountBindings {
		field := fmt.Sprintf("oidc.accountBindings[%d]", i)
		if !issuers[binding.Issuer] {
			problems = append(problems, field+".issuer: must match a configured provider's issuer exactly")
		}
		if binding.Subject == "" || len(binding.Subject) > 255 ||
			strings.IndexFunc(binding.Subject, func(r rune) bool { return r < ' ' || r > '~' }) >= 0 {
			problems = append(problems, field+".subject: must be 1 to 255 printable ASCII characters")
		}
		key := [2]string{binding.Issuer, binding.Subject}
		if seen[key] {
			problems = append(problems, field+": repeats an issuer and subject")
		}
		seen[key] = true
		if !ids[binding.AccountID] {
			problems = append(problems, field+".accountID: must name an existing Console account")
		}
	}
	return problems
}

const (
	maxClientIDBytes = 255
	maxExtraScopes   = 16
)

func (o *OIDC) problems() []string {
	var problems []string
	add := func(field, format string, args ...any) {
		problems = append(problems, "oidc."+field+": "+fmt.Sprintf(format, args...))
	}
	if problem := issuerProblem(o.IssuerURL); problem != "" {
		add("issuerURL", "%s", problem)
	}
	switch {
	case o.ClientID == "":
		add("clientID", "is required")
	case len(o.ClientID) > maxClientIDBytes:
		add("clientID", "is longer than %d bytes", maxClientIDBytes)
	case strings.IndexFunc(o.ClientID, func(r rune) bool { return r < '!' || r > '~' }) >= 0:
		add("clientID", "must be ASCII letters, digits and punctuation, without spaces")
	}
	if problem := displayNameProblem(o.DisplayName); problem != "" {
		add("displayName", "%s", problem)
	}
	if o.IssuerCA != "" && !holdsCertificate(o.IssuerCA) {
		add("issuerCA", "holds no PEM certificate")
	}
	if len(o.ExtraScopes) > maxExtraScopes {
		add("extraScopes", "lists more than %d scopes", maxExtraScopes)
	}
	seen := make(map[string]int)
	for i, scope := range o.ExtraScopes {
		field := fmt.Sprintf("extraScopes[%d]", i)
		switch {
		case !scopeToken.MatchString(scope):
			add(field, "is not a scope: printable ASCII without spaces, quotes or backslashes")
		case scope == "openid":
			add(field, "is openid, which the console always asks for")
		default:
			if first, repeated := seen[scope]; repeated {
				add(field, "repeats extraScopes[%d]", first)
				continue
			}
			seen[scope] = i
		}
	}
	return problems
}

// scopeToken is one scope as OAuth 2.0 defines it (RFC 6749, section 3.3).
var scopeToken = regexp.MustCompile(`^[\x21\x23-\x5B\x5D-\x7E]{1,128}$`)

// issuerProblem refuses an issuer the console could not hold its tokens to:
// one that is not https, carries credentials, a query or a fragment. A path,
// and a final slash, are kept as written: the ID tokens have to name the
// issuer exactly so.
func issuerProblem(text string) string {
	if text == "" {
		return "is required"
	}
	address, err := url.Parse(text)
	switch {
	case err != nil:
		return "is not a URL"
	case address.Scheme != "https":
		return "must be an https URL; the API server fetches the issuer's keys over https only"
	case address.Hostname() == "":
		return "names no host"
	case address.User != nil:
		return "must not carry a user name or password"
	case address.RawQuery != "" || address.ForceQuery || address.Fragment != "":
		return "must not carry a query or a fragment"
	}
	return ""
}

var (
	subdomain = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$`)
	uuid      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

func (r *Registry) problems() []string {
	var problems []string
	if !label.MatchString(r.Namespace) {
		problems = append(problems, "registry.namespace: "+labelRule)
	}
	if len(r.ThisCluster) > 253 || !subdomain.MatchString(r.ThisCluster) {
		problems = append(problems, "registry.thisCluster: is not the name of an object")
	}
	if !uuid.MatchString(r.ConnectionUID) {
		problems = append(problems, "registry.connectionUID: is not a lowercase UUID")
	}
	if r.Agents != nil {
		problems = append(problems, r.Agents.problems()...)
	}
	return problems
}

func (a *RegistryAgents) problems() []string {
	var problems []string
	if problem := publicURLProblem(a.Address); problem != "" {
		problems = append(problems, "registry.agents.address: "+problem)
	}
	if len(a.ServerName) > 253 || !subdomain.MatchString(a.ServerName) {
		problems = append(problems, "registry.agents.serverName: is not a DNS name")
	}
	if !holdsCertificate(a.CABundle) {
		problems = append(problems, "registry.agents.caBundle: holds no PEM certificate")
	}
	return problems
}

// holdsCertificate reports whether bundle is PEM with a certificate in it.
func holdsCertificate(bundle string) bool {
	return x509.NewCertPool().AppendCertsFromPEM([]byte(bundle))
}

// proxyProblems refuses a network that cannot be read one way only, and one
// that would let anyone name any client.
func proxyProblems(proxies []string) []string {
	var problems []string
	add := func(field, format string, args ...any) {
		problems = append(problems, field+": "+fmt.Sprintf(format, args...))
	}
	if len(proxies) > maxTrustedProxies {
		add("trustedProxies", "lists more than %d networks", maxTrustedProxies)
	}
	seen := make(map[netip.Prefix]int)
	for i, text := range proxies {
		field := fmt.Sprintf("trustedProxies[%d]", i)
		prefix, err := netip.ParsePrefix(text)
		switch {
		case err != nil:
			add(field, "is not a network in CIDR notation, such as 10.244.0.0/16 or 192.0.2.10/32")
		case prefix.Bits() == 0:
			add(field, "is every address, which would let any client say it is any other")
		case prefix.Addr().Is4In6():
			add(field, "is an IPv4 network written as IPv6; write it as IPv4")
		case prefix != prefix.Masked():
			add(field, "is not a network address; write %s", prefix.Masked())
		default:
			if first, repeated := seen[prefix]; repeated {
				add(field, "repeats trustedProxies[%d]", first)
				continue
			}
			seen[prefix] = i
		}
	}
	return problems
}

func accountProblems(accounts []Account) []string {
	var problems []string
	add := func(field, format string, args ...any) {
		problems = append(problems, field+": "+fmt.Sprintf(format, args...))
	}
	ids, logins := make(map[string]int), make(map[string]int)
	for i, account := range accounts {
		field := fmt.Sprintf("accounts[%d]", i)
		if !label.MatchString(account.ID) {
			add(field+".id", labelRule)
		} else if first, seen := ids[account.ID]; seen {
			add(field+".id", "repeats accounts[%d].id", first)
		} else {
			ids[account.ID] = i
		}
		if problem := loginProblem(account.Login); problem != "" {
			add(field+".login", "%s", problem)
		} else if first, seen := logins[strings.ToLower(account.Login)]; seen {
			add(field+".login", "repeats accounts[%d].login, ignoring case", first)
		} else {
			logins[strings.ToLower(account.Login)] = i
		}
		if problem := displayNameProblem(account.DisplayName); problem != "" {
			add(field+".displayName", "%s", problem)
		}
	}
	return problems
}

func publicURLProblem(text string) string {
	if text == "" {
		return "is required"
	}
	address, err := url.Parse(text)
	switch {
	case err != nil:
		return "is not a URL"
	case address.Scheme != "https":
		return "must be an https URL; a hosted console serves HTTPS only"
	case address.Hostname() == "":
		return "names no host"
	case address.User != nil:
		return "must not carry a user name or password"
	case address.RawQuery != "" || address.ForceQuery || address.Fragment != "":
		return "must not carry a query or a fragment"
	case address.Path != "" && address.Path != "/":
		return "must be the root of its host; the console is served at /"
	}
	return ""
}

func loginProblem(login string) string {
	switch {
	case login == "":
		return "is required"
	case len(login) > maxLoginBytes:
		return fmt.Sprintf("is longer than %d bytes", maxLoginBytes)
	case strings.IndexFunc(login, func(r rune) bool { return r < '!' || r > '~' }) >= 0:
		return "must be ASCII letters, digits and punctuation, without spaces"
	case strings.HasPrefix(strings.ToLower(login), "system:"):
		return "must not start with system:, which Kubernetes keeps for itself"
	}
	return ""
}

func displayNameProblem(name string) string {
	switch {
	case len(name) > maxDisplayNameBytes:
		return fmt.Sprintf("is longer than %d bytes", maxDisplayNameBytes)
	case strings.IndexFunc(name, unicode.IsControl) >= 0:
		return "must not hold control characters"
	}
	return ""
}

// errNoAccounts reports a configuration the passwords cannot be checked
// against.
var errNoAccounts = errors.New("accounts: a configuration is required")

// lines splits a file into its lines, without the line ends.
func lines(data []byte) [][]byte {
	data = bytes.TrimSuffix(data, []byte("\n"))
	split := bytes.Split(data, []byte("\n"))
	for i, line := range split {
		split[i] = bytes.TrimSuffix(line, []byte("\r"))
	}
	return split
}
