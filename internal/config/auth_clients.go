package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// RFC FL: loomcycle's own apps sign people in through loomcycle's gates, as
// clients of an OAuth 2.0 authorization server loomcycle runs.
//
//	auth:
//	  clients:
//	    loomboard:
//	      kind: public                                   # no secret: PKCE S256
//	      redirect_uris:
//	        - https://board.example.com/auth/callback    # exact match
//	        - http://127.0.0.1/callback                  # loopback: any port
//	        - loomboard://auth/callback                  # private-use scheme
//	      allowed_origins: [https://board.example.com]   # CORS on token/revoke
//	      access_token_ttl: 1h
//	      refresh: { idle: 7d, absolute: 30d }
//	      restrictions: {}                               # narrows every token
//	      allowed_gates: [entra, people]                 # absent: every gate
//	      guest_tenants: true                            # may enter a tenant its person is a guest of
//	    forge:
//	      kind: confidential                             # a server-side app with a secret
//	      secret_env: LOOMCYCLE_FORGE_CLIENT_SECRET       # read at load, kept only hashed
//	      previous_secret_env: LOOMCYCLE_FORGE_OLD_SECRET # optional: rotation overlap
//	      oidc: true                                      # OpenID Connect: an id_token, no API bearer
//	      oidc_groups: true                               # the groups claim (absent: none)
//	      oidc_email_gates: [entra]                       # gates whose verified address fills email
//	      oidc_fallback_email: true                       # else the git.author fallback, email_verified false
//	      oidc_id_token_alg: ML-DSA-65                    # default ES256; its own issuer, <public url>/v1/_oauth/ml-dsa-65
//
// A client is also authored at runtime as a ClientDef, with the same fields;
// ResolveAppClient validates both, so a runtime client can never be looser
// than one an operator could write here.

// The client kinds. A public client holds no secret, so PKCE is what binds a
// code to the app that asked for it. A confidential client (RFC ID part C) is
// a server-side app that authenticates to the token endpoint with a secret;
// PKCE is still accepted from it.
const (
	AppClientKindPublic       = "public"
	AppClientKindConfidential = "confidential"
)

// MinAppClientSecretLen is the shortest secret a config confidential client
// may name. A server-generated ClientDef secret is 256 bits.
const MinAppClientSecretLen = 32

// App client lifetimes (RFC FL D4) and their bounds.
const (
	DefaultAppAccessTTL       = time.Hour
	DefaultAppRefreshIdle     = 7 * 24 * time.Hour
	DefaultAppRefreshAbsolute = 30 * 24 * time.Hour
	minAppAccessTTL           = time.Minute
	maxAppAccessTTL           = 24 * time.Hour
	maxAppRefreshAbsolute     = 365 * 24 * time.Hour
	maxAppRedirectURIs        = 32
	maxAppAllowedOrigins      = 32
	maxAppAllowedGates        = 32
	maxAppRedirectURILen      = 2048
	maxAppLabelLen            = 64
)

// appClientIDRE is a client id: it travels in every authorize URL and names
// the access token (u-app-<id>), so it is a short slug.
var appClientIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

// appSchemeRE is a URI scheme (RFC 3986 §3.1), lowercased.
var appSchemeRE = regexp.MustCompile(`^[a-z][a-z0-9+.-]{1,63}$`)

// browserSchemes are schemes a browser or the OS gives a meaning of its own.
// A private-use redirect scheme names an app (RFC 8252 §7.1); one of these
// would hand the code to something that is not the app at all.
var browserSchemes = map[string]bool{
	"javascript": true, "data": true, "file": true, "blob": true, "about": true, "vbscript": true,
	"filesystem": true, "view-source": true, "ftp": true, "ws": true, "wss": true, "mailto": true,
	"tel": true, "sms": true, "intent": true, "content": true, "chrome": true, "edge": true,
}

// AuthClientConfig is one entry of `auth.clients`, and the body of a
// ClientDef.
type AuthClientConfig struct {
	Kind           string            `yaml:"kind" json:"kind"`
	Label          string            `yaml:"label,omitempty" json:"label,omitempty"`
	RedirectURIs   []string          `yaml:"redirect_uris" json:"redirect_uris"`
	AllowedOrigins []string          `yaml:"allowed_origins,omitempty" json:"allowed_origins,omitempty"`
	AccessTokenTTL string            `yaml:"access_token_ttl,omitempty" json:"access_token_ttl,omitempty"`
	Refresh        AuthClientRefresh `yaml:"refresh,omitempty" json:"refresh,omitempty"`
	// Restrictions narrow every token the client's sign-ins mint (the RFC EF
	// record a token carries). A map so yaml and JSON spell it the same way
	// the token mint surfaces do; it is checked with auth.ParseRestrictions.
	Restrictions map[string]any `yaml:"restrictions,omitempty" json:"restrictions,omitempty"`
	// Branding is a config client's look on the sign-in pages
	// (auth_client_branding.go); a ClientDef may not set it.
	Branding *AuthClientBranding `yaml:"branding,omitempty" json:"branding,omitempty"`
	// AllowedGates names the gates a person may sign in to this app through,
	// and the gates an authorize gate hint may start. Absent (nil) is every
	// gate; an empty list is refused, since it would sign nobody in and
	// omitempty would read it back as absent.
	AllowedGates []string `yaml:"allowed_gates,omitempty" json:"allowed_gates,omitempty"`
	// SecretEnv names the environment variable holding a config confidential
	// client's secret, and PreviousSecretEnv the one it replaces while the
	// app moves over (both accepted until the operator drops the old one).
	// Config only: a ClientDef's secret is generated by the server.
	SecretEnv         string `yaml:"secret_env,omitempty" json:"secret_env,omitempty"`
	PreviousSecretEnv string `yaml:"previous_secret_env,omitempty" json:"previous_secret_env,omitempty"`
	// OIDC makes the client an OpenID Connect relying party (RFC ID part C):
	// its sign-ins get an id_token and an access token good only for
	// userinfo, never a loomcycle API bearer. Per client, never a global
	// switch; not "oidc" at the top level, which names the sign-in gate.
	OIDC bool `yaml:"oidc,omitempty" json:"oidc,omitempty"`
	// OIDCGroups puts the person's groups in the groups claim (Q7).
	OIDCGroups bool `yaml:"oidc_groups,omitempty" json:"oidc_groups,omitempty"`
	// OIDCEmailGates names the gates whose verified address may fill the
	// email claim; absent (nil) trusts every gate.
	OIDCEmailGates []string `yaml:"oidc_email_gates,omitempty" json:"oidc_email_gates,omitempty"`
	// OIDCFallbackEmail fills the email claim, when no trusted gate has a
	// verified address, with the address commits name the person by under
	// git.author (RFC IF Q6), marked email_verified false, so the account a
	// forge creates holds the address its commits are made under.
	OIDCFallbackEmail bool `yaml:"oidc_fallback_email,omitempty" json:"oidc_fallback_email,omitempty"`
	// OIDCIDTokenAlg is the algorithm of the client's id_token: ES256 (the
	// default) or ML-DSA-65 (RFC JD), which a quantum computer could not
	// forge. An ML-DSA-65 client has an issuer of its own, since a key set
	// with such a key in it is refused whole by many clients.
	OIDCIDTokenAlg string `yaml:"oidc_id_token_alg,omitempty" json:"oidc_id_token_alg,omitempty"`
	// GuestTenants lets the app sign a person in to a tenant that admitted
	// them as a guest (`tenant=` on authorize, RFC IP). The app must show
	// which tenant it is in, so it opts in. Config only: a ClientDef belongs
	// to a tenant and does not decide for others.
	GuestTenants bool `yaml:"guest_tenants,omitempty" json:"guest_tenants,omitempty"`
}

// AuthClientRefresh is a client's refresh-token lifetimes: Go durations or
// whole days ("7d").
type AuthClientRefresh struct {
	Idle     string `yaml:"idle,omitempty" json:"idle,omitempty"`
	Absolute string `yaml:"absolute,omitempty" json:"absolute,omitempty"`
}

// The values of oidc_id_token_alg.
const (
	OIDCAlgES256   = "ES256"
	OIDCAlgMLDSA65 = "ML-DSA-65"
)

// AppClient is a validated client.
type AppClient struct {
	ID             string
	Label          string
	RedirectURIs   []string
	AllowedOrigins []string
	AccessTTL      time.Duration
	RefreshIdle    time.Duration
	RefreshAbs     time.Duration
	// RestrictionsJSON is the client's restrictions record, "" for none.
	RestrictionsJSON string
	// TenantID confines the client to one tenant's users (RFC FL D10); ""
	// serves every tenant. A config client always serves every tenant.
	TenantID string
	// DefID is the ClientDef version this client was read from, "" for a
	// config client.
	DefID string
	// Branding is set only on a config client.
	Branding AppBranding
	// AllowedGates is the gates the client's sign-ins may come through; nil
	// is every gate.
	AllowedGates []string
	// Confidential is a client that authenticates with a secret at the token
	// and revoke endpoints.
	Confidential bool
	// SecretSHA256 is a config confidential client's accepted secrets, as
	// hex SHA-256 (the current one first). A ClientDef's secrets are in the
	// store, never here; the secret itself is never kept.
	SecretSHA256 []string
	// OIDC, OIDCGroups, OIDCEmailGates and OIDCFallbackEmail are
	// AuthClientConfig's; a nil OIDCEmailGates trusts every gate.
	OIDC              bool
	OIDCGroups        bool
	OIDCEmailGates    []string
	OIDCFallbackEmail bool
	// OIDCMLDSA is an oidc_id_token_alg of ML-DSA-65.
	OIDCMLDSA bool
	// GuestTenants is AuthClientConfig's; set only on a config client.
	GuestTenants bool
}

// FromConfig reports whether the client is declared in config (and so may
// not be changed or retired through the API).
func (c AppClient) FromConfig() bool { return c.DefID == "" }

// ServesTenant reports whether the client may sign in a user of tenant.
func (c AppClient) ServesTenant(tenant string) bool {
	return c.TenantID == "" || c.TenantID == tenant
}

// GateAllowed reports whether a sign-in through gate may become a code for
// this client.
func (c AppClient) GateAllowed(gate string) bool {
	if c.AllowedGates == nil {
		return true
	}
	for _, g := range c.AllowedGates {
		if g == gate {
			return true
		}
	}
	return false
}

// MatchRedirectURI reports whether uri is one of the client's redirect URIs:
// an exact string match, except that a loopback http URI matches on any port
// with everything else exact (RFC 8252 §7.3, where a desktop app listens on a
// port the OS gives it).
func (c AppClient) MatchRedirectURI(uri string) bool {
	_, ok := c.RegisteredRedirectURI(uri)
	return ok
}

// RegisteredRedirectURI is the redirect target for uri, built from the
// client's own registration rather than the caller's string: the registered
// URI itself, or for a loopback URI the registered one with the caller's port
// re-written from its parsed number. A uri that does not rebuild to exactly
// itself (an odd port spelling, say) does not match, so the target always
// equals what the app sent and is never the app's input.
func (c AppClient) RegisteredRedirectURI(uri string) (string, bool) {
	for _, r := range c.RedirectURIs {
		if r == uri {
			return r, true
		}
	}
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "http" || !isLoopbackHost(u.Hostname()) {
		return "", false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", false
	}
	for _, r := range c.RedirectURIs {
		ru, err := url.Parse(r)
		if err != nil || ru.Scheme != "http" {
			continue
		}
		if ru.Hostname() == u.Hostname() && ru.EscapedPath() == u.EscapedPath() && ru.RawQuery == u.RawQuery &&
			ru.User == nil && u.User == nil && u.Fragment == "" && !strings.Contains(uri, "#") {
			target := *ru
			target.Host = net.JoinHostPort(ru.Hostname(), strconv.Itoa(port))
			if out := target.String(); out == uri {
				return out, true
			}
			return "", false
		}
	}
	return "", false
}

// OriginAllowed reports whether a browser origin may call the token and
// revoke endpoints for this client (CORS).
func (c AppClient) OriginAllowed(origin string) bool {
	for _, o := range c.AllowedOrigins {
		if o == origin {
			return true
		}
	}
	return false
}

// ResolveAppClient validates one client's fields. where prefixes errors.
func ResolveAppClient(where, id string, cc AuthClientConfig) (AppClient, error) {
	if !appClientIDRE.MatchString(id) {
		return AppClient{}, fmt.Errorf("%s: invalid client id %q (lowercase letters, digits, - and _, at most 48)", where, id)
	}
	confidential := false
	switch strings.ToLower(strings.TrimSpace(cc.Kind)) {
	case AppClientKindPublic:
	case AppClientKindConfidential:
		confidential = true
	case "":
		return AppClient{}, fmt.Errorf("%s: kind is required (public or confidential)", where)
	default:
		return AppClient{}, fmt.Errorf("%s: unknown kind %q (want public or confidential)", where, cc.Kind)
	}
	// The config path resolves branding, the secret env vars and
	// guest_tenants itself (resolveAuthClients) and passes none here, so this
	// refuses them on every runtime client.
	if cc.Branding != nil {
		return AppClient{}, fmt.Errorf("%s.branding: %w", where, errBrandingOnRuntimeClient)
	}
	if cc.SecretEnv != "" || cc.PreviousSecretEnv != "" {
		return AppClient{}, fmt.Errorf("%s: secret_env is config only; a registered client's secret is generated by the server "+
			"(shown once at create and at rotate_secret)", where)
	}
	if cc.GuestTenants {
		return AppClient{}, fmt.Errorf("%s.guest_tenants: config only (auth.clients); a registered client signs people in to their own tenant", where)
	}
	c := AppClient{ID: id, Label: strings.TrimSpace(cc.Label), Confidential: confidential}
	if c.Label == "" {
		c.Label = id
	}
	if len(c.Label) > maxAppLabelLen || strings.ContainsFunc(c.Label, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return AppClient{}, fmt.Errorf("%s.label: at most %d characters and no control characters", where, maxAppLabelLen)
	}
	if len(cc.RedirectURIs) == 0 {
		return AppClient{}, fmt.Errorf("%s.redirect_uris: at least one redirect URI is required", where)
	}
	if len(cc.RedirectURIs) > maxAppRedirectURIs {
		return AppClient{}, fmt.Errorf("%s.redirect_uris: at most %d", where, maxAppRedirectURIs)
	}
	seen := map[string]bool{}
	for _, r := range cc.RedirectURIs {
		if err := ValidateAppRedirectURI(r); err != nil {
			return AppClient{}, fmt.Errorf("%s.redirect_uris: %w", where, err)
		}
		if !seen[r] {
			seen[r] = true
			c.RedirectURIs = append(c.RedirectURIs, r)
		}
	}
	if len(cc.AllowedOrigins) > maxAppAllowedOrigins {
		return AppClient{}, fmt.Errorf("%s.allowed_origins: at most %d", where, maxAppAllowedOrigins)
	}
	for _, o := range cc.AllowedOrigins {
		if err := validateAppOrigin(o); err != nil {
			return AppClient{}, fmt.Errorf("%s.allowed_origins: %w", where, err)
		}
		c.AllowedOrigins = append(c.AllowedOrigins, o)
	}
	var err error
	if c.AccessTTL, err = appDuration(where+".access_token_ttl", cc.AccessTokenTTL, DefaultAppAccessTTL); err != nil {
		return AppClient{}, err
	}
	if c.AccessTTL < minAppAccessTTL || c.AccessTTL > maxAppAccessTTL {
		return AppClient{}, fmt.Errorf("%s.access_token_ttl: must be between %s and %s", where, minAppAccessTTL, maxAppAccessTTL)
	}
	if c.RefreshIdle, err = appDuration(where+".refresh.idle", cc.Refresh.Idle, DefaultAppRefreshIdle); err != nil {
		return AppClient{}, err
	}
	if c.RefreshAbs, err = appDuration(where+".refresh.absolute", cc.Refresh.Absolute, DefaultAppRefreshAbsolute); err != nil {
		return AppClient{}, err
	}
	if c.RefreshAbs > maxAppRefreshAbsolute {
		return AppClient{}, fmt.Errorf("%s.refresh.absolute: at most %s", where, maxAppRefreshAbsolute)
	}
	if c.RefreshIdle > c.RefreshAbs {
		return AppClient{}, fmt.Errorf("%s.refresh: idle (%s) is longer than absolute (%s)", where, c.RefreshIdle, c.RefreshAbs)
	}
	if c.AccessTTL > c.RefreshIdle {
		return AppClient{}, fmt.Errorf("%s: access_token_ttl (%s) is longer than refresh.idle (%s)", where, c.AccessTTL, c.RefreshIdle)
	}
	if len(cc.Restrictions) > 0 {
		b, err := json.Marshal(cc.Restrictions)
		if err != nil {
			return AppClient{}, fmt.Errorf("%s.restrictions: %w", where, err)
		}
		r, err := auth.ParseRestrictions(string(b))
		if err != nil {
			return AppClient{}, fmt.Errorf("%s.restrictions: %w", where, err)
		}
		if err := r.Validate(r.Agents != nil); err != nil {
			return AppClient{}, fmt.Errorf("%s.restrictions: %w", where, err)
		}
		// An app sign-in mints a user's token, never a metrics:read one, so
		// a scrape's tenant confinement here would decide nothing.
		if err := r.CheckScopes(nil); err != nil {
			return AppClient{}, fmt.Errorf("%s.restrictions: %w", where, err)
		}
		c.RestrictionsJSON = string(b)
	}
	if err := resolveAppClientOIDC(where, cc, &c); err != nil {
		return AppClient{}, err
	}
	if cc.AllowedGates != nil {
		if len(cc.AllowedGates) == 0 {
			return AppClient{}, fmt.Errorf("%s.allowed_gates: an empty list signs nobody in; omit it to allow every gate", where)
		}
		if len(cc.AllowedGates) > maxAppAllowedGates {
			return AppClient{}, fmt.Errorf("%s.allowed_gates: at most %d", where, maxAppAllowedGates)
		}
		c.AllowedGates = make([]string, 0, len(cc.AllowedGates))
		seen := map[string]bool{}
		for _, g := range cc.AllowedGates {
			if !authGateNameRE.MatchString(g) {
				return AppClient{}, fmt.Errorf("%s.allowed_gates: invalid gate name %q (lowercase letters, digits, - and _, at most 32)", where, g)
			}
			if !seen[g] {
				seen[g] = true
				c.AllowedGates = append(c.AllowedGates, g)
			}
		}
	}
	return c, nil
}

// resolveAppClientOIDC checks a client's OpenID Connect settings into c.
// The groups and email settings decide something only on an OIDC client, so
// either without oidc: true is refused rather than ignored.
func resolveAppClientOIDC(where string, cc AuthClientConfig, c *AppClient) error {
	if !cc.OIDC {
		switch {
		case cc.OIDCGroups:
			return fmt.Errorf("%s.oidc_groups: needs oidc: true", where)
		case cc.OIDCEmailGates != nil:
			return fmt.Errorf("%s.oidc_email_gates: needs oidc: true", where)
		case cc.OIDCFallbackEmail:
			return fmt.Errorf("%s.oidc_fallback_email: needs oidc: true", where)
		case cc.OIDCIDTokenAlg != "":
			return fmt.Errorf("%s.oidc_id_token_alg: needs oidc: true", where)
		}
		return nil
	}
	c.OIDC, c.OIDCGroups, c.OIDCFallbackEmail = true, cc.OIDCGroups, cc.OIDCFallbackEmail
	switch cc.OIDCIDTokenAlg {
	case "", OIDCAlgES256:
	case OIDCAlgMLDSA65:
		c.OIDCMLDSA = true
	default:
		return fmt.Errorf("%s.oidc_id_token_alg: %q is not ES256 or ML-DSA-65", where, cc.OIDCIDTokenAlg)
	}
	if cc.OIDCEmailGates == nil {
		return nil
	}
	if len(cc.OIDCEmailGates) == 0 {
		return fmt.Errorf("%s.oidc_email_gates: an empty list would never fill email; omit it to trust every gate", where)
	}
	if len(cc.OIDCEmailGates) > maxAppAllowedGates {
		return fmt.Errorf("%s.oidc_email_gates: at most %d", where, maxAppAllowedGates)
	}
	c.OIDCEmailGates = make([]string, 0, len(cc.OIDCEmailGates))
	for _, g := range cc.OIDCEmailGates {
		if !authGateNameRE.MatchString(g) {
			return fmt.Errorf("%s.oidc_email_gates: invalid gate name %q (lowercase letters, digits, - and _, at most 32)", where, g)
		}
		if !slices.Contains(c.OIDCEmailGates, g) {
			c.OIDCEmailGates = append(c.OIDCEmailGates, g)
		}
	}
	return nil
}

func appDuration(where, v string, def time.Duration) (time.Duration, error) {
	if strings.TrimSpace(v) == "" {
		return def, nil
	}
	d, err := parseLifecycleAge(where, v, false)
	if err != nil {
		return 0, err
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: must be positive", where)
	}
	return d, nil
}

// ValidateAppRedirectURI checks one redirect URI against RFC FL §3: https with
// a host; http only to a loopback IP literal (127.0.0.1 or [::1]), whose port
// is not part of the match; or a private-use scheme that names an app (RFC
// 8252 §7.1). Never a fragment, never a wildcard, never userinfo.
func ValidateAppRedirectURI(v string) error {
	if v == "" || len(v) > maxAppRedirectURILen {
		return fmt.Errorf("a redirect URI must be 1 to %d characters", maxAppRedirectURILen)
	}
	for _, r := range v {
		if r <= 0x20 || r == 0x7f || r == '\\' {
			return fmt.Errorf("%q: no spaces, control characters or backslashes", v)
		}
	}
	if strings.Contains(v, "*") {
		return fmt.Errorf("%q: a redirect URI is matched exactly; wildcards are not allowed", v)
	}
	if strings.Contains(v, "#") {
		return fmt.Errorf("%q: a redirect URI may not have a fragment", v)
	}
	u, err := url.Parse(v)
	if err != nil {
		return fmt.Errorf("%q: %w", v, err)
	}
	if u.User != nil {
		return fmt.Errorf("%q: a redirect URI may not carry userinfo", v)
	}
	// url.Parse lowercases the scheme; the exact-match comparison at the
	// authorize step does not, so a mixed-case scheme could never match.
	scheme := u.Scheme
	if !strings.HasPrefix(v, scheme+":") || !appSchemeRE.MatchString(scheme) {
		return fmt.Errorf("%q: needs a lowercase scheme", v)
	}
	switch scheme {
	case "https":
		if u.Hostname() == "" || u.Opaque != "" {
			return fmt.Errorf("%q: an https redirect URI needs a host", v)
		}
		return nil
	case "http":
		if !isLoopbackHost(u.Hostname()) {
			return fmt.Errorf("%q: http is allowed only to a loopback address (http://127.0.0.1/… or http://[::1]/…); use https", v)
		}
		return nil
	}
	if browserSchemes[scheme] {
		return fmt.Errorf("%q: scheme %s is not an app's; use https, a loopback http URI or a private-use scheme", v, scheme)
	}
	// A private-use scheme: either a reversed domain name the app's owner
	// controls (com.example.app:/callback), or a single-label scheme the app
	// registered with the OS (loomboard://auth/callback). Either way the URI
	// must say where in the app the code lands.
	if u.Opaque == "" && u.Path == "" && u.Host == "" {
		return fmt.Errorf("%q: a private-use redirect URI needs a path", v)
	}
	return nil
}

// validateAppOrigin checks a CORS origin: scheme://host[:port] with nothing
// after it, https or a loopback http origin, or an extension's origin.
func validateAppOrigin(o string) error {
	if o == "" || o == "null" || strings.Contains(o, "*") {
		return fmt.Errorf("%q: an origin is matched exactly; not empty, null or a wildcard", o)
	}
	u, err := url.Parse(o)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		strings.HasSuffix(o, "/") {
		return fmt.Errorf("%q: an origin is scheme://host[:port], nothing after it", o)
	}
	switch u.Scheme {
	case "https", "chrome-extension", "moz-extension", "tauri":
		return nil
	case "http":
		if isLoopbackHost(u.Hostname()) || u.Hostname() == "localhost" || strings.HasSuffix(u.Hostname(), ".localhost") {
			return nil
		}
		return fmt.Errorf("%q: an http origin must be loopback; use https", o)
	}
	return fmt.Errorf("%q: origin scheme %s is not allowed (https, a loopback http origin or an extension's)", o, u.Scheme)
}

// isLoopbackHost reports whether host is a loopback IP literal. A name
// ("localhost") is not: RFC 8252 §8.3 warns it may resolve elsewhere.
func isLoopbackHost(host string) bool {
	ip := net.ParseIP(host)
	return ip != nil && (ip.Equal(net.IPv4(127, 0, 0, 1)) || ip.Equal(net.IPv6loopback))
}

// resolveAuthClients validates c.Auth.Clients into p.Clients, sorted by id.
func resolveAuthClients(c *Config, p *AuthPolicy) error {
	ids := make([]string, 0, len(c.Auth.Clients))
	for id := range c.Auth.Clients {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		where := "auth.clients." + id
		cc := c.Auth.Clients[id]
		branding := cc.Branding
		secretEnv, prevEnv := strings.TrimSpace(cc.SecretEnv), strings.TrimSpace(cc.PreviousSecretEnv)
		guestTenants := cc.GuestTenants
		cc.Branding, cc.SecretEnv, cc.PreviousSecretEnv, cc.GuestTenants = nil, "", "", false
		cl, err := ResolveAppClient(where, id, cc)
		if err != nil {
			return err
		}
		if cl.SecretSHA256, err = resolveAppClientSecrets(where, cl.Confidential, secretEnv, prevEnv); err != nil {
			return err
		}
		if cl.Branding, err = resolveAppClientBranding(where+".branding", c.configDir, branding); err != nil {
			return err
		}
		cl.GuestTenants = guestTenants
		p.Clients = append(p.Clients, cl)
		// Not an error: gates are config, and a name may be a gate taken out
		// for now. Checked here, on the merged layers, so a gate another
		// layer declares is found. A config resolved twice says it once.
		for _, g := range cl.AllowedGates {
			if !slices.ContainsFunc(p.Gates, func(ag AuthGate) bool { return ag.Name == g }) {
				w := fmt.Sprintf("auth.clients.%s.allowed_gates: %q names no gate in auth.gates, so no sign-in through it can reach this app", id, g)
				if !slices.Contains(c.Warnings, w) {
					c.Warnings = append(c.Warnings, w)
				}
			}
		}
	}
	return nil
}

// resolveAppClientSecrets reads a config confidential client's secret env
// vars and keeps only their hashes. A public client may name none.
func resolveAppClientSecrets(where string, confidential bool, secretEnv, prevEnv string) ([]string, error) {
	if !confidential {
		if secretEnv != "" || prevEnv != "" {
			return nil, fmt.Errorf("%s.secret_env: a public client has no secret; set kind: confidential", where)
		}
		return nil, nil
	}
	if secretEnv == "" {
		return nil, fmt.Errorf("%s.secret_env: required (a confidential client authenticates with a secret)", where)
	}
	var out []string
	for _, f := range []struct{ key, env string }{{"secret_env", secretEnv}, {"previous_secret_env", prevEnv}} {
		if f.env == "" {
			continue
		}
		if !ExpandEnvAllowed(f.env) {
			return nil, fmt.Errorf("%s.%s: %q must be LOOMCYCLE_*-prefixed (or an allowlisted name)", where, f.key, f.env)
		}
		if expandDenyNames[f.env] {
			return nil, fmt.Errorf("%s.%s: %q is one of loomcycle's own infrastructure secrets", where, f.key, f.env)
		}
		v := os.Getenv(f.env)
		if v == "" {
			return nil, fmt.Errorf("%s.%s: %s is empty or unset", where, f.key, f.env)
		}
		if len(v) < MinAppClientSecretLen {
			return nil, fmt.Errorf("%s.%s: the secret in %s must be at least %d characters", where, f.key, f.env, MinAppClientSecretLen)
		}
		// Never interpolated into a definition, like a principal's bearer.
		principalBearerEnvs.add(f.env)
		sum := sha256.Sum256([]byte(v))
		out = append(out, hex.EncodeToString(sum[:]))
	}
	return out, nil
}

// Client returns the config client with that id.
func (p AuthPolicy) Client(id string) (AppClient, bool) {
	for _, c := range p.Clients {
		if c.ID == id {
			return c, true
		}
	}
	return AppClient{}, false
}
