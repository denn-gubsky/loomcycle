package config

import (
	"errors"
	"fmt"
	"net/netip"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
)

// RFC FA: how people sign in to the Web UI.
//
//	auth:
//	  mode: strict                 # token (default) | strict; the stricter of this and LOOMCYCLE_AUTH_MODE holds
//	  session: { idle: 8h, absolute: 168h, reauth_window: 15m }
//	  gates:
//	    paste: { kind: token, label: "Access token" }
//
// Open mode is not a value of auth.mode: it is what a server with no credential
// configured runs as, and naming it here would only invite a config that says
// "open" while a secret is set.

// Auth modes.
const (
	AuthModeToken  = "token"
	AuthModeStrict = "strict"
)

// Session lifetime defaults (RFC FA decision 9).
const (
	DefaultSessionIdle         = 8 * time.Hour
	DefaultSessionAbsolute     = 7 * 24 * time.Hour
	DefaultSessionReauthWindow = 15 * time.Minute
)

// AuthGateKindToken is the gate that accepts a loomcycle bearer (BaseAuthGate).
const AuthGateKindToken = "token"

// AuthGateKindPassword is the password gate (NaiveAuthGate, RFC FA §6).
const AuthGateKindPassword = "password"

// Password gate defaults and caps (RFC FA §6.1).
const (
	DefaultInviteTTL       = 7 * 24 * time.Hour
	MaxInviteTTL           = 30 * 24 * time.Hour
	DefaultResetTTL        = time.Hour
	MaxResetTTL            = 24 * time.Hour
	DefaultMaxFailures     = 10
	DefaultLockoutMinutes  = 15
	maxPasswordMaxFailures = 1000
	maxLockoutMinutes      = 24 * 60
)

// tokenGateLabel is the token gate's label when none is configured.
const tokenGateLabel = "Access token"

var authGateNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

var authHeaderNameRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

// AuthConfig is the yaml `auth:` block.
type AuthConfig struct {
	Mode    string                    `yaml:"mode,omitempty"`
	Session AuthSessionConfig         `yaml:"session,omitempty"`
	Gates   map[string]AuthGateConfig `yaml:"gates,omitempty"`
	// Clients are the apps that sign people in through loomcycle's gates
	// (RFC FL): OAuth 2.0 clients of the authorization server at /v1/_oauth.
	Clients map[string]AuthClientConfig `yaml:"clients,omitempty"`
	// LoginOrigins are the first-party origins the Web UI's login page may
	// accept a bearer handoff from over postMessage (a landing page that mints
	// tokens, e.g. "https://landing.example"). Empty: the receiver stays
	// disabled, so no page can hand the login page a token. Not offered in
	// strict mode.
	LoginOrigins []string `yaml:"login_origins,omitempty"`
	// Lifecycle is the deployment's defaults for users a gate creates.
	Lifecycle AuthLifecycleConfig `yaml:"lifecycle,omitempty"`
	// Guests says which tenants' users may be admitted to other tenants as
	// guests (RFC IP). Off by default.
	Guests AuthGuestsConfig `yaml:"guests,omitempty"`
	// TrustedProxies are the CIDRs of the reverse proxies in front of the
	// server (a cloudflared container's network, loopback for tailscale
	// serve). Only a request from one of them may say who the client is,
	// through ClientIPHeader or else X-Forwarded-For; any other peer is the
	// client itself. The password gate throttles by that client address.
	TrustedProxies []string `yaml:"trusted_proxies,omitempty"`
	// ClientIPHeader is the header a trusted proxy puts the client address
	// in (Cloudflare: CF-Connecting-IP). Empty: the right-most
	// X-Forwarded-For entry that is not a trusted proxy.
	ClientIPHeader string `yaml:"client_ip_header,omitempty"`
	// GRPCTrustedProxies are the CIDRs of the L7 gRPC proxies in front of the
	// gRPC listener. Only a call from one of them may name its client, in the
	// x-forwarded-for metadata; any other peer is the client itself. Kept
	// apart from TrustedProxies on purpose: an HTTP proxy that overwrites
	// X-Forwarded-For passes gRPC metadata through untouched, so a client
	// behind it could name any address. List a proxy here only if it
	// overwrites x-forwarded-for on every gRPC call. Empty (the default): the
	// peer is always the client.
	GRPCTrustedProxies []string `yaml:"grpc_trusted_proxies,omitempty"`
	// TenantPolicies: tenant → the gates its people must come through
	// (auth_tenant_policy.go).
	TenantPolicies map[string]AuthTenantPolicyConfig `yaml:"tenant_policies,omitempty"`
	// Strict holds what strict mode refuses beyond its defaults
	// (auth_strict.go).
	Strict AuthStrictConfig `yaml:"strict,omitempty"`
	// Guard is what the server does about guessed credentials beyond the
	// limit on one address (auth_guard.go).
	Guard AuthGuardConfig `yaml:"guard,omitempty"`
	// OAuth is the authorization server's own settings; Clients are its apps.
	OAuth AuthOAuthServerConfig `yaml:"oauth,omitempty"`
}

// AuthOAuthServerConfig is `auth.oauth`.
type AuthOAuthServerConfig struct {
	// ClientRequestsPer10m is how many token and revocation requests one
	// confidential client that proved its secret may make in 10 minutes, from
	// all its addresses together. 0 or unset: DefaultOAuthClientRequestsPer10m.
	// Requests that prove nothing keep a fixed limit per client and address.
	ClientRequestsPer10m int `yaml:"client_requests_per_10m,omitempty"`
}

// DefaultOAuthClientRequestsPer10m is ten a second: an app's server renews the
// tokens of all its users through one address.
const DefaultOAuthClientRequestsPer10m = 6000

// RequestsPer10m is the limit with its default.
func (o AuthOAuthServerConfig) RequestsPer10m() int {
	if o.ClientRequestsPer10m > 0 {
		return o.ClientRequestsPer10m
	}
	return DefaultOAuthClientRequestsPer10m
}

// AuthSessionConfig holds Go durations ("8h", "15m").
type AuthSessionConfig struct {
	Idle     string `yaml:"idle,omitempty"`
	Absolute string `yaml:"absolute,omitempty"`
	// ReauthWindow is how recent a login must be for a sensitive action. It is
	// validated now and enforced once step-up re-authentication exists.
	ReauthWindow string `yaml:"reauth_window,omitempty"`
}

// AuthGateConfig is one entry of `auth.gates`. Every key after Label is the
// password gate's (kind: password) and is refused on any other kind.
type AuthGateConfig struct {
	Kind  string `yaml:"kind"`
	Label string `yaml:"label,omitempty"`
	// Hidden (oidc, oauth and external gates) takes the gate's button off the
	// sign-in page. It closes nothing: the gate still signs people in from its
	// own login address and from an app that names it.
	Hidden bool `yaml:"hidden,omitempty"`

	// Trusted lifts the provisioning floor for the gate's tenant operators
	// and admins: an invite may grant access_mode tenant and groups.
	Trusted bool `yaml:"trusted,omitempty"`
	// RequireMFA: nil defaults to true in strict mode, false in token mode
	// (RFC FA D3).
	RequireMFA *bool `yaml:"require_mfa,omitempty"`
	// ManagerMayRecoverOwners lets an auth:manage credential (a website)
	// reset the password of a user above the floor — a tenant's owner — and
	// attach a first password to one. It makes that credential able to take
	// over any owner's account; set it only where the website owns the
	// accounts (loomcycle.cloud). Default false.
	ManagerMayRecoverOwners bool                  `yaml:"manager_may_recover_owners,omitempty"`
	Invites                 AuthGateInvitesConfig `yaml:"invites,omitempty"`
	// ManagerGroups are the groups the gate's auth:manage credential may add
	// a floor user to and remove one from (RFC HT D4). Each must be inert —
	// no binding names it, no nesting, no external_id (D5) — so being in one
	// matters only through an except_groups entry naming it. Empty (the
	// default) is today's behaviour.
	ManagerGroups []string             `yaml:"manager_groups,omitempty"`
	Resets        AuthGateResetsConfig `yaml:"resets,omitempty"`
	// AllowedReturnTo are the absolute URLs (https, or http on loopback) a
	// redemption may send the browser to besides this server's own paths.
	AllowedReturnTo []string               `yaml:"allowed_return_to,omitempty"`
	Password        AuthGatePasswordConfig `yaml:"password,omitempty"`
	NewUser         AuthGateNewUserConfig  `yaml:"new_user,omitempty"`
	// IdentityMap maps a verified external identity to a (tenant, subject)
	// for the gate kinds that verify one (auth_identity.go).
	IdentityMap *AuthIdentityMapConfig `yaml:"identity_map,omitempty"`

	// The OIDC gate's keys (kind: oidc, auth_oidc.go). preset, client_id and
	// issuer are shared with the edge gates (kind: header, aws-alb preset).
	Preset          string   `yaml:"preset,omitempty"`
	ClientID        string   `yaml:"client_id,omitempty"`
	ClientSecretEnv string   `yaml:"client_secret_env,omitempty"`
	ClientSecret    string   `yaml:"client_secret,omitempty"`
	Issuer          string   `yaml:"issuer,omitempty"`
	DiscoveryURL    string   `yaml:"discovery_url,omitempty"`
	AllowedDomains  []string `yaml:"allowed_domains,omitempty"`
	AllowedTIDs     []string `yaml:"allowed_tids,omitempty"`
	Scopes          []string `yaml:"scopes,omitempty"`
	EndSession      bool     `yaml:"end_session,omitempty"`
	TokenAuth       string   `yaml:"token_auth,omitempty"`
	// The OAuth gate's own keys (kind: oauth, auth_oauth.go).
	AuthGateOAuthConfig `yaml:",inline"`

	// External holds the kind: external keys (auth_external.go).
	External AuthExternalGateConfig `yaml:",inline"`

	// The device gate's keys (kind: device, auth_device.go).
	AuthGateDeviceConfig `yaml:",inline"`
	// The edge gates' own keys (kind: header and kind: awsiam, auth_edge.go).
	TrustedProxyCIDRs []string `yaml:"trusted_proxy_cidrs,omitempty"`
	TeamDomain        string   `yaml:"team_domain,omitempty"`
	Audience          string   `yaml:"audience,omitempty"`
	ALBARN            string   `yaml:"alb_arn,omitempty"`
	SecretEnv         string   `yaml:"secret_env,omitempty"`
	Secret            string   `yaml:"secret,omitempty"`
	ServerID          string   `yaml:"server_id,omitempty"`
	AllowedARNs       []string `yaml:"allowed_arns,omitempty"`
	STSRegions        []string `yaml:"sts_regions,omitempty"`
}

// AuthGateInvitesConfig holds Go durations.
type AuthGateInvitesConfig struct {
	DefaultTTL string `yaml:"default_ttl,omitempty"`
	MaxTTL     string `yaml:"max_ttl,omitempty"`
}

// AuthGateResetsConfig holds a Go duration.
type AuthGateResetsConfig struct {
	TTL string `yaml:"ttl,omitempty"`
}

// AuthGatePasswordConfig is the password policy's operator knobs.
type AuthGatePasswordConfig struct {
	// DenylistFile is an extra breached-password list (one per line, #
	// comments) refused beside the built-in top-10k.
	DenylistFile   string `yaml:"denylist_file,omitempty"`
	MaxFailures    int    `yaml:"max_failures,omitempty"`
	LockoutMinutes int    `yaml:"lockout_minutes,omitempty"`
}

// AuthGateNewUserConfig is the gate's provisioning floor (RFC FA §3.7a).
type AuthGateNewUserConfig struct {
	AccessMode string `yaml:"access_mode,omitempty"`
	// Groups, when given (even empty), replaces the default [everyone,
	// new-users].
	Groups *[]string `yaml:"groups,omitempty"`
	// Status is what a user created by a website's (auth:manage) invite
	// starts as: active (default) or pending, which signs in to the
	// awaiting-approval page and nothing else until an operator approves it.
	// A tenant operator's or an admin's own invite is that approval, and a
	// tenant's bootstrap owner must be able to approve others, so both stay
	// active.
	Status string `yaml:"status,omitempty"`
}

// AuthGate is a validated gate: what the login page lists.
type AuthGate struct {
	Name  string
	Kind  string
	Label string
	// Hidden: see AuthGateConfig.Hidden.
	Hidden bool
	// Password is set for kind: password.
	Password *AuthPasswordGate
	// Identity is set for the kinds that map an external identity.
	Identity *AuthIdentityMap
	// OIDC is set for kind: oidc.
	OIDC *AuthOIDCGate
	// OAuth is set for kind: oauth.
	OAuth *AuthOAuthGate
	// External is set for kind: external.
	External *AuthExternalGate
	// Device is set for kind: device.
	Device *AuthDeviceGate
	// Header is set for kind: header, AWSIAM for kind: awsiam.
	Header *AuthHeaderGate
	AWSIAM *AuthAWSIAMGate
	// SCIM is set for kind: scim.
	SCIM *AuthSCIMGate
}

// AuthPasswordGate is a validated password gate.
type AuthPasswordGate struct {
	Trusted                 bool
	RequireMFA              bool
	ManagerMayRecoverOwners bool
	InviteDefaultTTL        time.Duration
	InviteMaxTTL            time.Duration
	ResetTTL                time.Duration
	AllowedReturnTo         []string
	DenylistFile            string
	MaxFailures             int
	Lockout                 time.Duration
	// NewUserAccessMode is "" for the deployment default; NewUserGroups nil
	// likewise.
	NewUserAccessMode string
	NewUserGroups     []string
	// NewUserStatus is the status a website's invite creates a user with:
	// "active" or "pending" (never "").
	NewUserStatus string
	// ManagerGroups are the validated manager_groups (RFC HT D4): trimmed,
	// de-duplicated, nil when none.
	ManagerGroups []string
}

// AuthPolicy is the resolved `auth:` block. Its zero value is token mode with
// the default lifetimes, so a Config built without validate (tests) behaves
// like an upgrade with no `auth:` block.
type AuthPolicy struct {
	Mode string
	// ModeDecidedBy names the plane whose value Mode is ("auth.mode" or
	// "LOOMCYCLE_AUTH_MODE") when both set one and they differ; empty
	// otherwise. Boot logs it.
	ModeDecidedBy string
	// ModeSource names the plane Mode came from: "auth.mode" when the yaml
	// asked for it, "LOOMCYCLE_AUTH_MODE" when only the environment did,
	// empty for the default. An error raised because of the mode names it.
	ModeSource   string
	Idle         time.Duration
	Absolute     time.Duration
	ReauthWindow time.Duration
	// Gates is the configured gates, sorted by name.
	Gates []AuthGate
	// TrustedProxies and ClientIPHeader are the validated auth.trusted_proxies
	// and auth.client_ip_header (canonical form).
	TrustedProxies []netip.Prefix
	ClientIPHeader string
	// GRPCTrustedProxies is the validated auth.grpc_trusted_proxies.
	GRPCTrustedProxies []netip.Prefix
	// Lifecycle is the validated auth.lifecycle.new_user (zero: the
	// defaults; read it through NewUserFloor).
	Lifecycle AuthNewUser
	// Removal is the validated removal policy (read it through
	// RemovalPolicy).
	Removal AuthRemovalPolicy
	// Guests is the validated auth.guests.
	Guests AuthGuests
	// TenantPolicies is the validated auth.tenant_policies: tenant → sorted
	// gate names. The admin-managed rows can only narrow it.
	TenantPolicies map[string][]string
	// Clients are the validated auth.clients, sorted by id (read one through
	// Client).
	Clients []AppClient
	// Passkeys is the WebAuthn relying party, set when a password or passkey
	// gate is configured and LOOMCYCLE_PUBLIC_URL can be one (auth_passkey.go).
	Passkeys *AuthPasskeyRP
	// UserTokensGateOnly is auth.strict.user_tokens: gate_only — in strict
	// mode, a per-user token no gate issued is refused on the API too.
	UserTokensGateOnly bool
	// GuardMode is the validated auth.guard.mode (read it through
	// AuthGuardMode).
	GuardMode string
	// GuardEmail is the validated auth.guard.alarm.email, nil when alarms are
	// not emailed.
	GuardEmail *AuthGuardEmail
}

// Strict reports whether the deployment is in strict mode.
func (p AuthPolicy) Strict() bool { return p.Mode == AuthModeStrict }

// StrictFromEnv reports strict mode that only LOOMCYCLE_AUTH_MODE asked for:
// the yaml says token, or nothing. An error about strict mode then points at
// the variable, not at a yaml key that does not say strict.
func (p AuthPolicy) StrictFromEnv() bool {
	return p.Strict() && p.ModeSource == "LOOMCYCLE_AUTH_MODE"
}

// strictLabel names strict mode at the head of an error, by the plane that
// asked for it.
func (p AuthPolicy) strictLabel() string {
	if p.StrictFromEnv() {
		return "strict mode (from LOOMCYCLE_AUTH_MODE)"
	}
	return "auth.mode: strict"
}

// ModeName is the mode as reported to clients.
func (p AuthPolicy) ModeName() string {
	if p.Strict() {
		return AuthModeStrict
	}
	return AuthModeToken
}

// SessionIdle is the idle timeout, defaulted.
func (p AuthPolicy) SessionIdle() time.Duration {
	if p.Idle > 0 {
		return p.Idle
	}
	return DefaultSessionIdle
}

// SessionAbsolute is the absolute lifetime, defaulted.
func (p AuthPolicy) SessionAbsolute() time.Duration {
	if p.Absolute > 0 {
		return p.Absolute
	}
	return DefaultSessionAbsolute
}

// LoginGates are the gates the login page offers. In token mode the paste box
// is always there: when no token gate is listed, an implicit one named "token"
// is added (D1: configuring other gates never takes it away in token mode). In
// strict mode only the listed gates are offered.
func (p AuthPolicy) LoginGates() []AuthGate {
	var out []AuthGate
	for _, g := range p.Gates {
		// An external gate with no callback_url only asserts for non-browser
		// clients (a bridge): there is nothing to offer a person.
		if g.External != nil && !g.External.Interactive() {
			continue
		}
		// A device gate is approved through a login gate, never one itself;
		// a SCIM gate provisions, it signs nobody in.
		if g.Kind == AuthGateKindDevice || g.Kind == AuthGateKindSCIM {
			continue
		}
		out = append(out, g)
	}
	if _, listed := p.listedTokenGate(); !listed && !p.Strict() {
		out = append(out, AuthGate{Name: AuthGateKindToken, Kind: AuthGateKindToken, Label: tokenGateLabel})
	}
	return out
}

// SignInGateNames are the configured gates that sign a person in on their
// own (every listed gate but a token gate, which only pastes a credential
// the server already knows). Under open mode there is nothing for them to
// sign anyone in to: every route is served with no sign-in at all.
func (p AuthPolicy) SignInGateNames() []string {
	var out []string
	for _, g := range p.Gates {
		if g.Kind != AuthGateKindToken {
			out = append(out, g.Name)
		}
	}
	return out
}

// TokenGate is the gate a pasted or handed-off bearer logs in through, and
// whether there is one.
func (p AuthPolicy) TokenGate() (AuthGate, bool) {
	for _, g := range p.LoginGates() {
		if g.Kind == AuthGateKindToken {
			return g, true
		}
	}
	return AuthGate{}, false
}

func (p AuthPolicy) listedTokenGate() (AuthGate, bool) {
	for _, g := range p.Gates {
		if g.Kind == AuthGateKindToken {
			return g, true
		}
	}
	return AuthGate{}, false
}

// authModeRank orders the modes from least to most restrictive.
func authModeRank(mode string) int {
	if mode == AuthModeStrict {
		return 1
	}
	return 0
}

// AuthModeLowered reports whether going from `from` to `to` lowers the mode.
func AuthModeLowered(from, to AuthPolicy) bool {
	return authModeRank(to.ModeName()) < authModeRank(from.ModeName())
}

func parseAuthMode(where, v string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "":
		return "", nil
	case AuthModeToken:
		return AuthModeToken, nil
	case AuthModeStrict:
		return AuthModeStrict, nil
	case "open":
		return "", fmt.Errorf("%s: %q is not a mode: open mode is what a server with no credential "+
			"configured runs as; use token or strict", where, v)
	}
	return "", fmt.Errorf("%s: unknown mode %q (want token or strict)", where, v)
}

func parseSessionDuration(where, v string, def time.Duration) (time.Duration, error) {
	if strings.TrimSpace(v) == "" {
		return def, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("%s: %w", where, err)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s: must be positive, got %s", where, v)
	}
	return d, nil
}

// resolveSession validates auth.session into p.
func resolveSession(c AuthSessionConfig, p *AuthPolicy) (err error) {
	if p.Idle, err = parseSessionDuration("auth.session.idle", c.Idle, DefaultSessionIdle); err != nil {
		return err
	}
	if p.Absolute, err = parseSessionDuration("auth.session.absolute", c.Absolute, DefaultSessionAbsolute); err != nil {
		return err
	}
	if p.ReauthWindow, err = parseSessionDuration("auth.session.reauth_window", c.ReauthWindow, DefaultSessionReauthWindow); err != nil {
		return err
	}
	if p.Idle > p.Absolute {
		return fmt.Errorf("auth.session: idle (%s) is longer than absolute (%s)", p.Idle, p.Absolute)
	}
	return nil
}

// resolveAuth validates c.Auth and fills c.ResolvedAuth.
//
// The mode is the stricter of auth.mode and LOOMCYCLE_AUTH_MODE (token when
// neither is set). Neither plane lowers the other: an operator who sets the
// fleet to strict in the environment is not undone by one config file, and a
// config that asks for strict is not undone by an environment left at token.
// Two values that disagree are not an error; the stricter one holds.
func resolveAuth(c *Config) error {
	envMode, err := parseAuthMode("LOOMCYCLE_AUTH_MODE", c.Env.AuthMode)
	if err != nil {
		return err
	}
	cfgMode, err := parseAuthMode("auth.mode", c.Auth.Mode)
	if err != nil {
		return err
	}
	mode, decidedBy := AuthModeToken, ""
	if authModeRank(cfgMode) > authModeRank(mode) {
		mode = cfgMode
	}
	if authModeRank(envMode) > authModeRank(mode) {
		mode = envMode
	}
	if cfgMode != "" && envMode != "" && cfgMode != envMode {
		decidedBy = "auth.mode"
		if mode == envMode {
			decidedBy = "LOOMCYCLE_AUTH_MODE"
		}
	}
	p := AuthPolicy{Mode: mode, ModeDecidedBy: decidedBy}
	switch {
	case cfgMode == mode:
		p.ModeSource = "auth.mode"
	case envMode == mode:
		p.ModeSource = "LOOMCYCLE_AUTH_MODE"
	}
	if decidedBy != "" {
		// Said with the other advisories, so `validate`, `doctor` and a reload
		// print it as well as the boot. A config resolved twice says it once.
		w := fmt.Sprintf("auth.mode (%s) and LOOMCYCLE_AUTH_MODE (%s) differ: the stricter of the two holds, so the sign-in mode is %s (decided by %s)", cfgMode, envMode, mode, decidedBy)
		if !slices.Contains(c.Warnings, w) {
			c.Warnings = append(c.Warnings, w)
		}
	}
	if err := resolveSession(c.Auth.Session, &p); err != nil {
		return err
	}
	if p.Lifecycle, err = resolveLifecycle(c.Auth.Lifecycle); err != nil {
		return err
	}
	if p.Removal, err = resolveRemoval(c); err != nil {
		return err
	}
	if p.Guests, err = resolveGuests(c.Auth.Guests); err != nil {
		return err
	}
	if p.GuardMode, err = resolveGuardMode(c.Auth.Guard.Mode); err != nil {
		return err
	}
	if p.GuardEmail, err = resolveGuardEmail(c); err != nil {
		return err
	}
	if p.TrustedProxies, err = proxyPrefixes(c, "auth.trusted_proxies", c.Auth.TrustedProxies); err != nil {
		return err
	}
	if p.GRPCTrustedProxies, err = proxyPrefixes(c, "auth.grpc_trusted_proxies", c.Auth.GRPCTrustedProxies); err != nil {
		return err
	}
	if h := strings.TrimSpace(c.Auth.ClientIPHeader); h != "" {
		if len(p.TrustedProxies) == 0 {
			// A client-address header with no proxy allowed to set it would
			// be read from nobody; say so rather than ignore it.
			return fmt.Errorf("auth.client_ip_header: set auth.trusted_proxies too — only a trusted proxy's header is read")
		}
		if !authHeaderNameRE.MatchString(h) {
			return fmt.Errorf("auth.client_ip_header: %q is not a header name", h)
		}
		p.ClientIPHeader = textproto.CanonicalMIMEHeaderKey(h)
	}
	names := make([]string, 0, len(c.Auth.Gates))
	for name := range c.Auth.Gates {
		names = append(names, name)
	}
	sort.Strings(names)
	tokenGates, interactive, deviceGates, scimGates := 0, 0, 0, 0
	for _, name := range names {
		g := c.Auth.Gates[name]
		if !authGateNameRE.MatchString(name) {
			return fmt.Errorf("auth.gates: invalid gate name %q (lowercase letters, digits, - and _, at most 32)", name)
		}
		kind := strings.ToLower(strings.TrimSpace(g.Kind))
		// The one place a gate kind is accepted.
		switch {
		case kind == AuthGateKindToken:
			tokenGates++
			interactive++
		case kind == AuthGateKindPassword:
			interactive++
		case kind == AuthGateKindOIDC:
			interactive++
		case kind == AuthGateKindOAuth:
			interactive++
		case kind == AuthGateKindExternal:
			// Interactive only with a callback_url; counted below.
		case kind == AuthGateKindDevice:
			deviceGates++
		case kind == AuthGateKindHeader:
			// A person signs in to the Web UI through it (the proxy's
			// assertion on the login request).
			interactive++
		case kind == AuthGateKindAWSIAM:
			// Machines only: it issues API tokens, never a session.
		case kind == AuthGateKindSCIM:
			// An identity provider's provisioning service, never a sign-in.
			scimGates++
		case kind == AuthGateKindPasskey:
			// Not counted as interactive: a passkey is registered from a
			// session of another sign-in gate, so it cannot be the only way in.
			if hasPasskeyGateKeys(g) {
				return fmt.Errorf("auth.gates.%s: a passkey gate takes only a label", name)
			}
		case kind == "":
			return fmt.Errorf("auth.gates.%s: kind is required (token, password, oidc, oauth, external, header, awsiam, device, passkey or scim)", name)
		default:
			return fmt.Errorf("auth.gates.%s: unknown kind %q (want token, password, oidc, oauth, external, header, awsiam, device, passkey or scim)", name, g.Kind)
		}
		if g.IdentityMap != nil && (kind == AuthGateKindToken || kind == AuthGateKindPassword) {
			return fmt.Errorf("auth.gates.%s: identity_map does not apply to kind: %s "+
				"(a bearer names its own tenant and subject; a password gate's users come from invites)", name, kind)
		}
		if err := checkExternalOnlyLinkKeys(name, kind, g); err != nil {
			return err
		}
		edge := kind == AuthGateKindHeader || kind == AuthGateKindAWSIAM
		if edge && hasOIDCOnlyKeys(g) {
			return fmt.Errorf("auth.gates.%s: client_secret_env, client_secret, discovery_url, allowed_domains, allowed_tids, "+
				"scopes, end_session and token_auth apply only to kind: oidc", name)
		}
		if kind != AuthGateKindOIDC && kind != AuthGateKindOAuth && !edge && hasOIDCKeys(g) {
			return fmt.Errorf("auth.gates.%s: the OIDC gate's keys (preset, client_id, client_secret_env, issuer, "+
				"discovery_url, allowed_domains, allowed_tids, scopes, end_session, token_auth) apply only to kind: oidc", name)
		}
		var oidc *AuthOIDCGate
		var oauth *AuthOAuthGate
		var idm *AuthIdentityMap
		if g.AllowAnyAccount && kind != AuthGateKindOAuth && kind != AuthGateKindOIDC {
			return fmt.Errorf("auth.gates.%s.allow_any_account applies only to kind: oauth and kind: oidc (preset: google)", name)
		}
		if kind != AuthGateKindOAuth && hasOAuthKeys(g) {
			return fmt.Errorf("auth.gates.%s: base_url, auth_url, token_url, userinfo_url, claims, allowed_orgs and "+
				"require_org apply only to kind: oauth", name)
		}
		if kind == AuthGateKindOAuth {
			if hasPasswordOnlyKeys(g) {
				return fmt.Errorf("auth.gates.%s: the password gate's keys (require_mfa, invites, resets, password, "+
					"new_user, manager_may_recover_owners, manager_groups) do not apply to kind: oauth; use identity_map.new_user", name)
			}
			if oauth, err = resolveOAuthGate(c, name, g); err != nil {
				return err
			}
			if idm, err = resolveIdentityMap(name, g.IdentityMap, p.NewUserFloor(), g.Trusted); err != nil {
				return err
			}
		}
		if kind == AuthGateKindOIDC {
			if hasPasswordOnlyKeys(g) {
				return fmt.Errorf("auth.gates.%s: the password gate's keys (require_mfa, invites, resets, password, "+
					"new_user, manager_may_recover_owners, manager_groups) do not apply to kind: oidc; use identity_map.new_user", name)
			}
			if oidc, err = resolveOIDCGate(c, name, g); err != nil {
				return err
			}
			if idm, err = resolveIdentityMap(name, g.IdentityMap, p.NewUserFloor(), g.Trusted); err != nil {
				return err
			}
			// Every Google account can reach this gate, so a stranger's first
			// sign-in may make at most an account that waits for approval.
			if oidc.AnyAccount && idm.Provision == ProvisionAuto && idm.NewUser.Status != UserStatusPending {
				return fmt.Errorf("auth.gates.%s.allow_any_account: with provision: auto, new users must wait for approval "+
					"(identity_map.new_user.status: pending, or auth.lifecycle.new_user.status: pending); "+
					"or use provision: known to admit only users an operator made", name)
			}
		}
		var ext *AuthExternalGate
		if kind != AuthGateKindSCIM && g.External.MaxSyncCreates != 0 {
			return fmt.Errorf("auth.gates.%s.max_sync_creates applies only to kind: scim", name)
		}
		if kind != AuthGateKindExternal && kind != AuthGateKindSCIM && hasExternalKeys(g) {
			return fmt.Errorf("auth.gates.%s: public_key, hmac_secret_env, callback_url, probe_url, issued_token "+
				"and on_removed apply only to kind: external", name)
		}
		if kind == AuthGateKindExternal {
			if hasPasswordOnlyKeys(g) {
				return fmt.Errorf("auth.gates.%s: the password gate's keys (require_mfa, invites, resets, password, "+
					"new_user, manager_may_recover_owners, manager_groups) do not apply to kind: external; use identity_map.new_user", name)
			}
			if idm, err = resolveIdentityMap(name, g.IdentityMap, p.NewUserFloor(), g.Trusted); err != nil {
				return err
			}
			if ext, err = resolveExternalGate(c, name, g, p.RemovalPolicy()); err != nil {
				return err
			}
			if ext.Interactive() {
				interactive++
			}
		}
		var pw *AuthPasswordGate
		var hdr *AuthHeaderGate
		var aws *AuthAWSIAMGate
		if !edge && hasEdgeOnlyKeys(g) {
			return fmt.Errorf("auth.gates.%s: trusted_proxy_cidrs, team_domain, audience, alb_arn, secret_env, secret, "+
				"server_id, allowed_arns and sts_regions apply only to kind: header and kind: awsiam", name)
		}
		switch {
		case edge:
			if idm, hdr, aws, err = resolveEdgeGate(c, name, kind, g, p.NewUserFloor()); err != nil {
				return err
			}
		case kind == AuthGateKindPassword:
			if pw, err = resolvePasswordGate(c, name, g, p.Strict()); err != nil {
				return err
			}
		case kind != AuthGateKindOIDC && kind != AuthGateKindOAuth && kind != AuthGateKindExternal && kind != AuthGateKindSCIM && hasPasswordKeys(g):
			return fmt.Errorf("auth.gates.%s: the password gate's keys (trusted, require_mfa, invites, resets, "+
				"allowed_return_to, password, new_user, manager_may_recover_owners, manager_groups) apply only to kind: password", name)
		}
		var scim *AuthSCIMGate
		if kind == AuthGateKindSCIM {
			if hasPasswordOnlyKeys(g) || len(g.AllowedReturnTo) > 0 {
				return fmt.Errorf("auth.gates.%s: the password gate's keys do not apply to kind: scim; use identity_map.new_user", name)
			}
			if scim, idm, err = resolveSCIMGate(c, name, g, p.NewUserFloor(), p.RemovalPolicy()); err != nil {
				return err
			}
		}
		if idm != nil {
			preset := ""
			if oidc != nil {
				preset = oidc.Preset
			}
			if err := checkIdentityKey(name, kind, preset, g.IdentityMap); err != nil {
				return err
			}
		}
		var dev *AuthDeviceGate
		if kind == AuthGateKindDevice {
			if dev, err = resolveDeviceGate(c, name, g); err != nil {
				return err
			}
		} else if hasDeviceKeys(g) {
			return fmt.Errorf("auth.gates.%s: token_ttl and rate apply only to kind: device", name)
		}
		label := strings.TrimSpace(g.Label)
		if label == "" {
			label = name
			if kind == AuthGateKindToken {
				label = tokenGateLabel
			}
			if hdr != nil {
				label = headerPresetLabel(hdr.Preset, name)
			}
		}
		p.Gates = append(p.Gates, AuthGate{Name: name, Kind: kind, Label: label, Hidden: g.Hidden, Password: pw, OIDC: oidc, OAuth: oauth,
			Identity: idm, External: ext, Header: hdr, AWSIAM: aws, Device: dev, SCIM: scim})
	}
	if tokenGates > 1 {
		return fmt.Errorf("auth.gates: at most one gate may be kind: token, got %d", tokenGates)
	}
	if scimGates > 1 {
		return fmt.Errorf("auth.gates: at most one gate may be kind: scim, got %d", scimGates)
	}
	if deviceGates > 1 {
		return fmt.Errorf("auth.gates: at most one gate may be kind: device, got %d", deviceGates)
	}
	if err := checkExternalGateKeysExclusive(c, p.Gates); err != nil {
		return err
	}
	if err := checkGatesTogether(p.Gates); err != nil {
		return err
	}
	if err := checkHeaderGatesShareProxies(p.Gates); err != nil {
		return err
	}
	if p.TenantPolicies, err = resolveTenantPolicies(c, p.Gates); err != nil {
		return err
	}
	if c.Auth.OAuth.ClientRequestsPer10m < 0 {
		return errors.New("auth.oauth.client_requests_per_10m may not be negative")
	}
	if err := resolveAuthClients(c, &p); err != nil {
		return err
	}
	// Strict mode with no gate a person can sign in through would lock
	// everyone out of the Web UI.
	if p.Strict() && interactive == p.hiddenSignIns() {
		return fmt.Errorf("%s needs at least one interactive gate in auth.gates that is not hidden "+
			"(e.g. `paste: {kind: token}`), or nobody can sign in to the Web UI", p.strictLabel())
	}
	if err := resolvePasskeys(c, &p); err != nil {
		return err
	}
	if err := resolveStrict(c, &p); err != nil {
		return err
	}
	c.ResolvedAuth = p
	return nil
}

// checkGatesTogether checks what one gate says about another, and where a gate
// may be hidden.
func checkGatesTogether(gates []AuthGate) error {
	for _, g := range gates {
		if g.Hidden && g.Kind != AuthGateKindOIDC && g.Kind != AuthGateKindOAuth && g.Kind != AuthGateKindExternal {
			return fmt.Errorf("auth.gates.%s.hidden applies only to kind: oidc, oauth and external, "+
				"which have a button on the sign-in page", g.Name)
		}
	}
	if err := checkSameSubjectAs(gates); err != nil {
		return err
	}
	return checkAdoptLinks(gates)
}

// hiddenSignIns counts the interactive gates nobody finds from the sign-in
// page: they do not keep a strict deployment reachable.
func (p AuthPolicy) hiddenSignIns() int {
	n := 0
	for _, g := range p.Gates {
		if g.Hidden && (g.External == nil || g.External.Interactive()) {
			n++
		}
	}
	return n
}

// hasPasswordOnlyKeys is hasPasswordKeys without trusted and
// allowed_return_to, which the identity gates take too.
func hasPasswordOnlyKeys(g AuthGateConfig) bool {
	return g.RequireMFA != nil || g.ManagerMayRecoverOwners || g.Invites != (AuthGateInvitesConfig{}) ||
		g.Resets != (AuthGateResetsConfig{}) || g.Password != (AuthGatePasswordConfig{}) ||
		g.NewUser != (AuthGateNewUserConfig{}) || len(g.ManagerGroups) > 0
}

func hasPasswordKeys(g AuthGateConfig) bool {
	return g.Trusted || g.RequireMFA != nil || g.ManagerMayRecoverOwners || g.Invites != (AuthGateInvitesConfig{}) ||
		g.Resets != (AuthGateResetsConfig{}) || len(g.AllowedReturnTo) > 0 || g.Password != (AuthGatePasswordConfig{}) ||
		g.NewUser != (AuthGateNewUserConfig{}) || len(g.ManagerGroups) > 0
}

// resolvePasswordGate validates one kind: password gate. A password gate
// cannot run without LOOMCYCLE_SECRET_KEY (its pepper and the TOTP secrets'
// key derive from it) or LOOMCYCLE_PUBLIC_URL (its invite and reset links are
// built from it), so both are load errors — `loomcycle validate` reports them
// rather than the first invite failing.
func resolvePasswordGate(c *Config, name string, g AuthGateConfig, strict bool) (*AuthPasswordGate, error) {
	where := "auth.gates." + name
	if strings.TrimSpace(c.Env.SecretKey) == "" {
		return nil, fmt.Errorf("%s: a password gate needs LOOMCYCLE_SECRET_KEY (the password pepper and the TOTP secret key derive from it)", where)
	}
	if strings.TrimSpace(c.Env.PublicURL) == "" {
		return nil, fmt.Errorf("%s: a password gate needs LOOMCYCLE_PUBLIC_URL: its invite and reset links are built from it", where)
	}
	pw := &AuthPasswordGate{Trusted: g.Trusted, RequireMFA: strict, ManagerMayRecoverOwners: g.ManagerMayRecoverOwners}
	if g.RequireMFA != nil {
		pw.RequireMFA = *g.RequireMFA
	}
	var err error
	if pw.InviteDefaultTTL, err = parseSessionDuration(where+".invites.default_ttl", g.Invites.DefaultTTL, DefaultInviteTTL); err != nil {
		return nil, err
	}
	if pw.InviteMaxTTL, err = parseSessionDuration(where+".invites.max_ttl", g.Invites.MaxTTL, MaxInviteTTL); err != nil {
		return nil, err
	}
	if pw.InviteMaxTTL > MaxInviteTTL || pw.InviteDefaultTTL > pw.InviteMaxTTL {
		return nil, fmt.Errorf("%s.invites: default_ttl (%s) must not exceed max_ttl (%s), and max_ttl not %s",
			where, pw.InviteDefaultTTL, pw.InviteMaxTTL, MaxInviteTTL)
	}
	if pw.ResetTTL, err = parseSessionDuration(where+".resets.ttl", g.Resets.TTL, DefaultResetTTL); err != nil {
		return nil, err
	}
	if pw.ResetTTL > MaxResetTTL {
		return nil, fmt.Errorf("%s.resets.ttl: at most %s, got %s", where, MaxResetTTL, pw.ResetTTL)
	}
	for _, rt := range g.AllowedReturnTo {
		u, err := url.Parse(strings.TrimSpace(rt))
		loopback := err == nil && u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")
		if err != nil || u.Host == "" || (u.Scheme != "https" && !loopback) || u.User != nil || u.Fragment != "" {
			return nil, fmt.Errorf("%s.allowed_return_to: %q must be an absolute https URL (http only on loopback), with no user info or fragment", where, rt)
		}
		pw.AllowedReturnTo = append(pw.AllowedReturnTo, strings.TrimSpace(rt))
	}
	pw.MaxFailures, pw.Lockout = DefaultMaxFailures, DefaultLockoutMinutes*time.Minute
	if n := g.Password.MaxFailures; n != 0 {
		if n < 1 || n > maxPasswordMaxFailures {
			return nil, fmt.Errorf("%s.password.max_failures: between 1 and %d, got %d", where, maxPasswordMaxFailures, n)
		}
		pw.MaxFailures = n
	}
	if m := g.Password.LockoutMinutes; m != 0 {
		if m < 1 || m > maxLockoutMinutes {
			return nil, fmt.Errorf("%s.password.lockout_minutes: between 1 and %d, got %d", where, maxLockoutMinutes, m)
		}
		pw.Lockout = time.Duration(m) * time.Minute
	}
	if f := strings.TrimSpace(g.Password.DenylistFile); f != "" {
		st, err := os.Stat(f)
		if err != nil || st.IsDir() {
			return nil, fmt.Errorf("%s.password.denylist_file: %q is not a readable file", where, f)
		}
		pw.DenylistFile = f
	}
	switch m := strings.TrimSpace(g.NewUser.AccessMode); m {
	case "", "isolated", "tenant":
		pw.NewUserAccessMode = m
	default:
		return nil, fmt.Errorf("%s.new_user.access_mode: %q (want isolated or tenant)", where, m)
	}
	if pw.NewUserAccessMode == "tenant" && !pw.Trusted {
		// The floor is what anyone the gate provisions gets unasked; a floor
		// of tenant reach on an untrusted gate would hand it to every invitee
		// of a website's credential.
		return nil, fmt.Errorf("%s.new_user.access_mode: tenant needs trusted: true", where)
	}
	switch st := strings.TrimSpace(g.NewUser.Status); st {
	case "", "active":
		pw.NewUserStatus = "active"
	case "pending":
		pw.NewUserStatus = st
	default:
		return nil, fmt.Errorf("%s.new_user.status: %q (want active or pending)", where, st)
	}
	if g.NewUser.Groups != nil {
		pw.NewUserGroups = []string{}
		for _, gr := range *g.NewUser.Groups {
			if gr = strings.TrimSpace(gr); gr != "" {
				pw.NewUserGroups = append(pw.NewUserGroups, gr)
			}
		}
	}
	if pw.ManagerGroups, err = resolveManagerGroups(where, g.ManagerGroups); err != nil {
		return nil, err
	}
	return pw, nil
}

// resolveManagerGroups validates a password gate's manager_groups (RFC HT
// D4): at most authz.MaxExceptGroups valid group names, de-duplicated.
func resolveManagerGroups(where string, names []string) ([]string, error) {
	var out []string
	for _, n := range names {
		n = strings.TrimSpace(n)
		if !authz.ValidName(n) {
			return nil, fmt.Errorf("%s.manager_groups: %q is not a valid group name", where, n)
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	if len(out) > authz.MaxExceptGroups {
		return nil, fmt.Errorf("%s.manager_groups: at most %d groups, got %d", where, authz.MaxExceptGroups, len(out))
	}
	return out, nil
}

// proxyPrefixes validates a list of proxy CIDRs or bare addresses
// (trustedProxyPrefix), refuses a list whose entries together cover a whole
// address family (coversWholeFamily), and warns, on c, about a range
// broader than broadProxyPrefix allows. Every trusted proxy list goes
// through it: auth.trusted_proxies, auth.grpc_trusted_proxies and a header
// gate's trusted_proxy_cidrs.
func proxyPrefixes(c *Config, key string, list []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, cidr := range list {
		pfx, err := trustedProxyPrefix(key, cidr)
		if err != nil {
			return nil, err
		}
		if broadProxyPrefix(pfx) {
			c.Warnings = append(c.Warnings, fmt.Sprintf("%s: %s is a broad range — every address in it may name its own "+
				"client address (throttling, audit, ACL source_cidr); list the proxy's own addresses", key, pfx))
		}
		out = append(out, pfx)
	}
	if coversWholeFamily(out) {
		return nil, fmt.Errorf("%s: %v together trusts every address of a family — list the proxy's own addresses or subnet", key, list)
	}
	return out, nil
}

// normLoginOrigin is a login origin in the form a browser reports one:
// trimmed, with no trailing slash.
func normLoginOrigin(o string) string {
	return strings.TrimRight(strings.TrimSpace(o), "/")
}

// applyAuthLoginOrigins normalises each login origin. An empty entry stops
// the load, and so does one holding a comma or a space: the variable this key
// replaced was one comma-separated value, and an entry copied from it whole
// equals no origin, so the receiver would be on and accept nothing.
func applyAuthLoginOrigins(cfg *Config) error {
	origins := cfg.Auth.LoginOrigins
	for i, o := range origins {
		o = normLoginOrigin(o)
		if o == "" {
			return fmt.Errorf("auth.login_origins: entry %d is empty; write an origin such as https://landing.example", i+1)
		}
		if strings.ContainsAny(o, ", \t\r\n") {
			return fmt.Errorf("auth.login_origins: entry %d holds a comma or a space; write one origin per list item", i+1)
		}
		origins[i] = o
	}
	return nil
}

// checkExternalOnlyLinkKeys refuses the keys that link or unlink a bridge's
// users (legacy_subject_prefix, same_subject_as, on_revoke) on a gate that is
// not kind: external, before any identity map is resolved.
func checkExternalOnlyLinkKeys(name, kind string, g AuthGateConfig) error {
	if kind == AuthGateKindExternal {
		return nil
	}
	if g.IdentityMap != nil && strings.TrimSpace(g.IdentityMap.LegacySubjectPrefix) != "" {
		// It links a bridge's pre-gate users; a sign-in provider has none.
		return fmt.Errorf("auth.gates.%s.identity_map.legacy_subject_prefix applies only to kind: external", name)
	}
	if g.IdentityMap != nil && strings.TrimSpace(g.IdentityMap.SameSubjectAs) != "" {
		// A bridge asserts an identifier another gate already keys on; a
		// sign-in provider makes its own users.
		return fmt.Errorf("auth.gates.%s.identity_map.same_subject_as applies only to kind: external", name)
	}
	if g.External.OnRevoke != "" {
		return fmt.Errorf("auth.gates.%s.on_revoke applies only to kind: external", name)
	}
	return nil
}
