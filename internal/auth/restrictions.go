package auth

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
)

// Restrictions narrows what one credential may do, below what its scopes
// allow. A scope says which kind of thing a principal may do ("create runs");
// a restriction says which ones ("of this agent only"). Every field narrows,
// measured against a credential with no restrictions at all, so a tenant
// operator may set any of them on a token it mints: no restriction grants
// anything such a credential could not already do.
//
// Surfaces is the one field that loosens another: it names off-run surfaces a
// credential confined by Agents may still reach. It never reaches past what an
// unrestricted credential reaches, and Within holds it to the minter's own.
//
// WorkerShared is the exception to all of the above: it widens a worker token
// from its own tenant to every tenant. Only an admin's mint sets it (the
// tenant operator's mint path refuses the field), and CheckScopes holds it to
// a workers:attach token, which reaches no API surface at all.
//
// The zero value restricts nothing, and is what every token minted before
// restrictions existed carries.
type Restrictions struct {
	// Agents, when set, is the complete list of agents this credential may
	// start as a top-level run. It also confines the credential to the run
	// plane (see RunPlaneOnly). An agent the listed one spawns is not gated:
	// that follows the agent's own definition.
	Agents []string `json:"agents,omitempty"`
	// Surfaces, with Agents set, names the off-run surfaces the credential may
	// still call though it is confined to the run plane: a chat bridge's user
	// token that also transcribes voice notes and reads replies aloud (RFC
	// GA). Each is one of KnownSurfaces. Without Agents it is refused: an
	// unconfined credential already reaches every surface its scopes allow.
	Surfaces []string `json:"surfaces,omitempty"`
	// Overrides, when set, locks the per-run overrides: a run this credential
	// starts runs on its agent's own settings, except for the fields the
	// policy allows. Nil locks nothing.
	Overrides *OverridePolicy `json:"overrides,omitempty"`
	// Rate, when set, bounds how often this credential may start runs. Nil
	// leaves it to the server's default, if there is one.
	Rate *RateLimit `json:"rate,omitempty"`
	// Retention, when "none", makes every run this credential starts a
	// no-trace run: its content is delivered and stored nowhere. A request or
	// an agent cannot loosen it, and neither can the operator's timed
	// override. "" leaves the mode to the request and the agent.
	Retention string `json:"retention,omitempty"`
	// TenantMetrics, on a metrics:read token, confines its scrape of /metrics
	// to its own tenant: the series labelled with its tenant and nothing that
	// is the whole runtime's. A scrape token carries a tenant whatever it is
	// for, so the tenant alone cannot say which view it gets; this does. Only
	// a token whose scopes are exactly [metrics:read] may hold it (CheckScopes).
	TenantMetrics bool `json:"tenant_metrics,omitempty"`
	// WorkerShared, on a workers:attach token, makes the worker serve every
	// tenant instead of its token's own (RFC GW §8, ruling Q2). Kept in this
	// record rather than a column of its own because it is a mint-time
	// attribute of one token kind, like TenantMetrics, and a build that does
	// not know the key refuses the token (ParseRestrictions) instead of
	// reading it as tenant-bound. Only a token whose scopes are exactly
	// [workers:attach] may hold it (CheckScopes).
	WorkerShared bool `json:"worker_shared,omitempty"`
	// WorkerPersonal, on a workers:attach token, makes the worker a personal
	// worker of the token's own subject (RFC GW §4.5, P13): it serves that
	// user's runs and nobody else's. Like WorkerShared a mint-time attribute
	// of the token, kept here so a build that does not know it refuses the
	// token. Only a token whose scopes are exactly [workers:attach] may hold
	// it, and never with WorkerShared (CheckScopes); never taken from a
	// minter (Within).
	WorkerPersonal bool `json:"worker_personal,omitempty"`
	// SqlScopes lists the SQL Memory scopes (user, tenant) the credential may
	// reach over the SQL Memory routes, POST /v1/_memory/sql/{scope}/... (RFC
	// HN §3.4). On an app's token (an OAuth client's, RFC FL) the default is
	// none: an app gets no SQL until its client lists the scopes. On any other
	// token it is unrestricted when absent and capped when set.
	SqlScopes []string `json:"sql_scopes,omitempty"`
}

// KnownSqlScopes are the scopes SqlScopes may name: the ones the SQL Memory
// routes serve.
var KnownSqlScopes = []string{"user", "tenant"}

// SqlScopeAllowed reports whether a credential may reach SQL Memory scope over
// the SQL Memory routes. oauthClient is the principal's app, "" when its token
// did not come from one.
func (r Restrictions) SqlScopeAllowed(oauthClient, scope string) bool {
	if len(r.SqlScopes) == 0 {
		return oauthClient == ""
	}
	for _, s := range r.SqlScopes {
		if s == scope {
			return true
		}
	}
	return false
}

// ParseRetention reads a retention setting as written on a mint surface:
// "none", or no setting spelled "default" or left empty.
func ParseRetention(s string) (string, error) {
	switch s {
	case "", "default":
		return "", nil
	case retentionmode.None:
		return retentionmode.None, nil
	}
	return "", fmt.Errorf("retention: %q is not a mode (use %q or %q)", s, retentionmode.None, "default")
}

// RateLimit is a token bucket for run creation: PerMinute runs a minute once
// the bucket is empty, with Burst allowed at once from a full one. It bounds
// how often a caller may START work, which a concurrency cap does not: one
// run at a time still allows thousands of short runs an hour.
type RateLimit struct {
	PerMinute int `json:"per_minute"`
	// Burst is the bucket's size. Zero means PerMinute.
	Burst int `json:"burst,omitempty"`
}

// Bounds on a rate. The floor is one run a minute; the ceilings are far above
// any use and exist so a typo cannot build a bucket that never empties.
const (
	MaxRatePerMinute = 60000
	MaxRateBurst     = 60000
)

// EffectiveBurst is the bucket's size.
func (r RateLimit) EffectiveBurst() int {
	if r.Burst > 0 {
		return r.Burst
	}
	return r.PerMinute
}

// Validate checks a rate as a caller supplied it.
func (r RateLimit) Validate() error {
	if r.PerMinute < 1 || r.PerMinute > MaxRatePerMinute {
		return fmt.Errorf("rate: per_minute must be between 1 and %d", MaxRatePerMinute)
	}
	if r.Burst < 0 || r.Burst > MaxRateBurst {
		return fmt.Errorf("rate: burst must be between 0 and %d (0 means per_minute)", MaxRateBurst)
	}
	return nil
}

// The off-run surfaces a run-plane credential may be granted (Surfaces). Each
// names the routes it opens in the transports that serve them; the HTTP layer
// maps routes to these names and a test holds the two lists together.
const (
	SurfaceSpeech        = "speech"        // read a text aloud
	SurfaceTranscription = "transcription" // turn a recording into text
	SurfaceInboxPut      = "inbox_put"     // put a file into one's own run's inbox (RFC HE F1)
	SurfaceVolumeFiles   = "volume_files"  // download a file of a named volume (RFC HS S2)
)

// KnownSurfaces is every surface a credential may be granted.
var KnownSurfaces = []string{SurfaceSpeech, SurfaceTranscription, SurfaceInboxPut, SurfaceVolumeFiles}

// LockableOverrides is every per-run override a policy locks, by wire name:
// the fields of a run request that change which model answers, how it is
// asked, how much it may spend, or how the run behaves. A request field that
// can only narrow the run (tools, allowed_hosts), bound it (max_wall_seconds)
// or name and deliver it (idempotency_key, metadata, credentials) is not an
// override and is not here.
//
// The HTTP layer maps each name to the request field that carries it, and a
// test there holds the two lists equal and makes every new request field be
// classified as one or the other.
var LockableOverrides = []string{
	// routing: which model answers
	"model", "provider", "tier", "effort", "user_tier", "routing",
	// resources: how much it may spend
	"max_tokens", "max_iterations", "unbounded_iterations", "max_concurrent_children",
	"run_timeout_seconds",
	// tuning: how it is asked
	"sampling", "compaction", "context", "max_context_tokens",
	"tool_choice", "output_format", "web_search_filter",
	"retry_attempts", "memory_inject_max_tokens", "memory_index_max_bytes", "inject_tool_guide",
	"prompt_cache", "suggestions",
	// behaviour: how the run is driven and what watches it
	"interactive", "review", "review_ttl_seconds", "interruption", "hooks", "tool_hooks",
	"wake_on_child_end",
	// context: what a new session starts with (RFC HE F3; only "off")
	"history_preload",
}

// OverridePolicy locks the per-run overrides except those it allows. On the
// wire it is the string "none" (nothing allowed) or the list of allowed
// fields.
type OverridePolicy struct {
	// Allow is the overrides the credential may still set. Empty = none.
	Allow []string
}

// MarshalJSON renders "none" or the allow list.
func (p OverridePolicy) MarshalJSON() ([]byte, error) {
	if len(p.Allow) == 0 {
		return []byte(`"none"`), nil
	}
	return json.Marshal(p.Allow)
}

// UnmarshalJSON reads "none" or a list of field names. Anything else is an
// error: a policy that could not be read must never become a looser one.
func (p *OverridePolicy) UnmarshalJSON(b []byte) error {
	var word string
	if err := json.Unmarshal(b, &word); err == nil {
		if word != "none" {
			return fmt.Errorf(`overrides: %q is not a policy (use "none" or a list of fields)`, word)
		}
		p.Allow = nil
		return nil
	}
	var list []string
	if err := json.Unmarshal(b, &list); err != nil {
		return fmt.Errorf(`overrides: want "none" or a list of fields`)
	}
	if len(list) == 0 {
		return fmt.Errorf(`overrides: an empty list is ambiguous; write "none" to lock every override`)
	}
	p.Allow = list
	return nil
}

// ParseOverridePolicy reads a policy written as text: "none", or field names
// separated by commas (a CLI flag, a yaml scalar).
func ParseOverridePolicy(s string) (*OverridePolicy, error) {
	s = strings.TrimSpace(s)
	if s == "none" {
		return &OverridePolicy{}, nil
	}
	var allow []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			allow = append(allow, f)
		}
	}
	if len(allow) == 0 {
		return nil, fmt.Errorf(`overrides: want "none" or a list of fields`)
	}
	return &OverridePolicy{Allow: allow}, nil
}

// OverrideAllowed reports whether the credential may set the named per-run
// override.
func (r Restrictions) OverrideAllowed(field string) bool {
	if r.Overrides == nil {
		return true
	}
	for _, a := range r.Overrides.Allow {
		if a == field {
			return true
		}
	}
	return false
}

// MaxRestrictedAgents bounds an allowlist. It is a list of the few agents a
// client-held token is for, not a catalogue.
const MaxRestrictedAgents = 64

// restrictedAgentNameRe is what an allowlisted name may look like. It is
// deliberately as wide as any agent name the runtime accepts and no wider than
// a name can be: a listed name that cannot exist simply admits nothing. That
// includes `/`: agents are named in groups (chat/medium).
var restrictedAgentNameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.:/-]{0,127}$`)

// IsZero reports whether nothing is restricted.
func (r Restrictions) IsZero() bool {
	return len(r.Agents) == 0 && len(r.Surfaces) == 0 && r.Overrides == nil && r.Rate == nil && r.Retention == "" && !r.TenantMetrics && !r.WorkerShared && !r.WorkerPersonal && len(r.SqlScopes) == 0
}

// CheckScopes refuses a record that does not fit the scopes of the token it
// narrows. TenantMetrics confines a scrape and WorkerShared widens a worker,
// and nothing else: on any other token either would be stored, shown, and
// decide nothing.
func (r Restrictions) CheckScopes(scopes []string) error {
	if r.TenantMetrics && !(len(scopes) == 1 && scopes[0] == ScopeMetricsRead) {
		return fmt.Errorf("tenant_metrics applies only to a token whose scopes are exactly [%s]", ScopeMetricsRead)
	}
	if r.WorkerShared && !(len(scopes) == 1 && scopes[0] == ScopeWorkersAttach) {
		return fmt.Errorf("worker_shared applies only to a token whose scopes are exactly [%s]", ScopeWorkersAttach)
	}
	if r.WorkerPersonal && !(len(scopes) == 1 && scopes[0] == ScopeWorkersAttach) {
		return fmt.Errorf("worker_personal applies only to a token whose scopes are exactly [%s]", ScopeWorkersAttach)
	}
	if r.WorkerPersonal && r.WorkerShared {
		return fmt.Errorf("a worker token is worker_shared or worker_personal, never both")
	}
	return nil
}

// RunPlaneOnly reports whether the credential is confined to the run plane:
// starting, continuing, reading and controlling runs, and nothing else.
//
// A credential limited to certain agents must not be able to reach an agent
// some other way, and there are many other ways: authoring a definition (or
// redefining the listed agent), starting a team walk, firing a schedule, a
// direct model call through the gateway or a decision. Refusing each by name
// would miss the next one added, so the rule is the other way round: such a
// credential may use the run endpoints and is refused everywhere else.
func (r Restrictions) RunPlaneOnly() bool { return len(r.Agents) > 0 }

// SurfaceAllowed reports whether a credential confined to the run plane may
// still call the named off-run surface. A credential that is not confined
// reaches every surface its scopes allow, so the answer is true for it.
func (r Restrictions) SurfaceAllowed(name string) bool {
	if !r.RunPlaneOnly() {
		return true
	}
	for _, s := range r.Surfaces {
		if s == name {
			return true
		}
	}
	return false
}

// AgentAllowed reports whether name may be started as a top-level run.
func (r Restrictions) AgentAllowed(name string) bool {
	if len(r.Agents) == 0 {
		return true
	}
	for _, a := range r.Agents {
		if a == name {
			return true
		}
	}
	return false
}

// Validate checks a restrictions record as a caller supplied it.
//
// An empty agents list is refused rather than read as "no agents" or as "no
// restriction": the two readings are opposite, and a mint must not have to
// guess which the caller meant. Leave the field out for no restriction.
func (r Restrictions) Validate(agentsWasSet bool) error {
	if agentsWasSet && len(r.Agents) == 0 {
		return fmt.Errorf("agents must list at least one agent; omit it to leave the token unrestricted")
	}
	if len(r.Agents) > MaxRestrictedAgents {
		return fmt.Errorf("agents lists %d names; the limit is %d", len(r.Agents), MaxRestrictedAgents)
	}
	seen := make(map[string]bool, len(r.Agents))
	for _, a := range r.Agents {
		if !restrictedAgentNameRe.MatchString(a) {
			return fmt.Errorf("agents: %q is not a valid agent name", a)
		}
		if seen[a] {
			return fmt.Errorf("agents: %q is listed twice", a)
		}
		seen[a] = true
	}
	if err := validateSurfaces(r.Surfaces); err != nil {
		return err
	}
	if err := validateSqlScopes(r.SqlScopes); err != nil {
		return err
	}
	if len(r.Surfaces) > 0 && len(r.Agents) == 0 {
		return fmt.Errorf("surfaces applies only with agents: a token not limited to agents already reaches every surface its scopes allow")
	}
	if r.Rate != nil {
		if err := r.Rate.Validate(); err != nil {
			return err
		}
	}
	// The stored form only: a surface that takes "default" turns it into ""
	// before it gets here (ParseRetention). An unknown value is refused, here
	// and when a stored record is read: it must never read as "no setting".
	if r.Retention != "" && r.Retention != retentionmode.None {
		return fmt.Errorf("retention: %q is not a mode (use %q)", r.Retention, retentionmode.None)
	}
	if r.Overrides != nil {
		lockable := make(map[string]bool, len(LockableOverrides))
		for _, f := range LockableOverrides {
			lockable[f] = true
		}
		allowed := make(map[string]bool, len(r.Overrides.Allow))
		for _, f := range r.Overrides.Allow {
			if !lockable[f] {
				return fmt.Errorf("overrides: %q is not a per-run override (one of: %s)", f, strings.Join(LockableOverrides, ", "))
			}
			if allowed[f] {
				return fmt.Errorf("overrides: %q is listed twice", f)
			}
			allowed[f] = true
		}
	}
	return nil
}

// validateSurfaces refuses a surface this build does not know, and a repeat.
func validateSurfaces(surfaces []string) error {
	seen := make(map[string]bool, len(surfaces))
	for _, s := range surfaces {
		if !knownSurface(s) {
			return fmt.Errorf("surfaces: %q is not a surface (one of: %s)", s, strings.Join(KnownSurfaces, ", "))
		}
		if seen[s] {
			return fmt.Errorf("surfaces: %q is listed twice", s)
		}
		seen[s] = true
	}
	return nil
}

// validateSqlScopes refuses a scope the SQL Memory routes do not serve, and a
// repeat.
func validateSqlScopes(scopes []string) error {
	seen := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		if s != "user" && s != "tenant" {
			return fmt.Errorf("sql_scopes: %q is not a scope (one of: %s)", s, strings.Join(KnownSqlScopes, ", "))
		}
		if seen[s] {
			return fmt.Errorf("sql_scopes: %q is listed twice", s)
		}
		seen[s] = true
	}
	return nil
}

func knownSurface(s string) bool {
	for _, k := range KnownSurfaces {
		if k == s {
			return true
		}
	}
	return false
}

// Within is r held to what a minting credential is itself held to: for each
// field, the stricter of the two. A restricted credential mints nothing looser
// than itself — otherwise minting would be the way out of every restriction.
//
// Agents is the intersection; an empty one is an error, because an empty list
// in this record means "unrestricted", the opposite of what it would be.
//
// WorkerShared and WorkerPersonal are r's own and never taken from the
// minter: neither is a restriction to inherit, and a worker token mints
// nothing.
func (r Restrictions) Within(minter Restrictions) (Restrictions, error) {
	out := r
	// A minter confined to its tenant's metrics mints nothing that reads more.
	if minter.TenantMetrics {
		out.TenantMetrics = true
	}
	if minter.Retention == retentionmode.None {
		out.Retention = retentionmode.None
	}
	if m := minter.Rate; m != nil {
		if out.Rate == nil {
			rate := *m
			out.Rate = &rate
		} else {
			out.Rate = &RateLimit{
				PerMinute: min(out.Rate.PerMinute, m.PerMinute),
				Burst:     min(out.Rate.EffectiveBurst(), m.EffectiveBurst()),
			}
		}
	}
	if m := minter.Overrides; m != nil {
		if out.Overrides == nil {
			out.Overrides = &OverridePolicy{Allow: append([]string(nil), m.Allow...)}
		} else {
			out.Overrides = &OverridePolicy{Allow: intersect(out.Overrides.Allow, m.Allow)}
		}
	}
	// SqlScopes, like Agents: the intersection, and an empty one is an error
	// because an empty list here means "unrestricted" on a token not an app's.
	if len(minter.SqlScopes) > 0 {
		if len(out.SqlScopes) == 0 {
			out.SqlScopes = append([]string(nil), minter.SqlScopes...)
		} else if out.SqlScopes = intersect(out.SqlScopes, minter.SqlScopes); len(out.SqlScopes) == 0 {
			return Restrictions{}, fmt.Errorf("sql_scopes: none of the listed scopes is one the minting token may reach")
		}
	}
	if len(minter.Agents) > 0 {
		// Surfaces first, while out.Agents still says whether the record was
		// confined of its own accord. An unconfined record reaches every
		// surface, so held to a confined minter it gets the minter's surfaces;
		// a confined one keeps only those both name. Either way it is never
		// granted a surface the minter does not hold.
		if len(out.Agents) == 0 {
			out.Surfaces = append([]string(nil), minter.Surfaces...)
		} else {
			out.Surfaces = intersect(out.Surfaces, minter.Surfaces)
		}
		if len(out.Agents) == 0 {
			out.Agents = append([]string(nil), minter.Agents...)
		} else if out.Agents = intersect(out.Agents, minter.Agents); len(out.Agents) == 0 {
			return Restrictions{}, fmt.Errorf("agents: none of the listed agents is one the minting token may start")
		}
	}
	return out, nil
}

// intersect is the members of a that are also in b, in a's order.
func intersect(a, b []string) []string {
	in := make(map[string]bool, len(b))
	for _, s := range b {
		in[s] = true
	}
	var out []string
	for _, s := range a {
		if in[s] {
			out = append(out, s)
		}
	}
	return out
}

// Describe renders the record for an error or a log line. Never secret.
func (r Restrictions) Describe() string {
	if r.IsZero() {
		return "none"
	}
	var parts []string
	if len(r.Agents) > 0 {
		parts = append(parts, "agents=["+strings.Join(r.Agents, ",")+"]")
	}
	if r.Overrides != nil {
		if len(r.Overrides.Allow) == 0 {
			parts = append(parts, "overrides=none")
		} else {
			parts = append(parts, "overrides=["+strings.Join(r.Overrides.Allow, ",")+"]")
		}
	}
	if len(r.Surfaces) > 0 {
		parts = append(parts, "surfaces=["+strings.Join(r.Surfaces, ",")+"]")
	}
	if r.Rate != nil {
		parts = append(parts, fmt.Sprintf("rate=%d/min burst=%d", r.Rate.PerMinute, r.Rate.EffectiveBurst()))
	}
	if r.TenantMetrics {
		parts = append(parts, "tenant_metrics")
	}
	if r.WorkerShared {
		parts = append(parts, "worker_shared")
	}
	if r.WorkerPersonal {
		parts = append(parts, "worker_personal")
	}
	if len(r.SqlScopes) > 0 {
		parts = append(parts, "sql_scopes=["+strings.Join(r.SqlScopes, ",")+"]")
	}
	return strings.Join(parts, " ")
}

// MayStartAgent reports whether the principal on hand may start name as a
// top-level run. True when there is no principal (open mode, a trigger firing
// under a definition's identity): a restriction belongs to a credential, and
// there is none.
func MayStartAgent(p Principal, ok bool, name string) bool {
	return !ok || p.Restrictions.AgentAllowed(name)
}

// MarshalRestrictions renders a record for storage: "" for the zero value, so
// an unrestricted token's row is the row it always was.
func MarshalRestrictions(r Restrictions) (string, error) {
	if r.IsZero() {
		return "", nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ParseRestrictions reads a stored record. "" is the zero value.
//
// A record that cannot be read is an ERROR, never "no restrictions": the
// caller must refuse the token, because treating an unreadable narrowing as
// absent would hand a restricted credential the full power of its scopes.
// Unknown keys are refused for the same reason — a row written by a newer
// version may carry a restriction this one does not know how to enforce.
func ParseRestrictions(s string) (Restrictions, error) {
	if strings.TrimSpace(s) == "" {
		return Restrictions{}, nil
	}
	dec := json.NewDecoder(strings.NewReader(s))
	dec.DisallowUnknownFields()
	var r Restrictions
	if err := dec.Decode(&r); err != nil {
		return Restrictions{}, fmt.Errorf("restrictions: %w", err)
	}
	// A value this build does not know is refused like a key it does not
	// know: read as "no setting", it would store what the token's holder was
	// told is never stored.
	if r.Retention != "" && r.Retention != retentionmode.None {
		return Restrictions{}, fmt.Errorf("restrictions: retention %q is not a mode this build knows", r.Retention)
	}
	// A surface this build does not know opens a route it cannot name, so the
	// record is refused rather than read without it.
	if err := validateSurfaces(r.Surfaces); err != nil {
		return Restrictions{}, fmt.Errorf("restrictions: %w", err)
	}
	if err := validateSqlScopes(r.SqlScopes); err != nil {
		return Restrictions{}, fmt.Errorf("restrictions: %w", err)
	}
	return r, nil
}
