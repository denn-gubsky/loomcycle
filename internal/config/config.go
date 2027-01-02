// Package config loads loomcycle.yaml + env vars and validates them.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/agents"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/awsauth"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor"
	"github.com/denn-gubsky/loomcycle/internal/credential"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/search"
	"github.com/denn-gubsky/loomcycle/internal/skillmatch"
	"github.com/denn-gubsky/loomcycle/internal/transcribe/helper"
)

// Config is the top-level YAML structure plus env-derived fields.
type Config struct {
	// SecretSink receives secret values a component obtains at run time (the
	// AWS credentials and minted keys of an auth provider, RFC EM), so the
	// server's redactor masks them wherever they might be echoed. Wired by
	// the server, never from YAML, and carried over on a config reload.
	SecretSink func(string) `yaml:"-" json:"-"`

	Defaults Defaults            `yaml:"defaults"`
	Models   map[string]ModelRef `yaml:"models"`
	Agents   map[string]AgentDef `yaml:"agents"`
	// Skills defines skills INLINE, at the same level as `agents:` — a
	// name→SkillSpec map whose bodies an agent's `skills: [name]` field
	// references, with no LOOMCYCLE_SKILLS_ROOT directory of SKILL.md files
	// required. Inline skills merge by key across config layers (RFC AN)
	// like `agents`/`models`, and OVERLAY the root directory on a name
	// collision (resolveSkills); the root stays supported as a fallback.
	Skills      map[string]SkillSpec `yaml:"skills,omitempty"`
	MCPServers  map[string]MCPServer `yaml:"mcp_servers"`
	Concurrency Concurrency          `yaml:"concurrency"`
	// MCP bounds the connections to those servers; see MCPConfig.
	MCP MCPConfig `yaml:"mcp,omitempty"`
	// Cluster is how the replicas of a cluster work together; see ClusterConfig.
	Cluster ClusterConfig `yaml:"cluster,omitempty"`

	// ContextPlugins is the runtime-wide chain of context-transform plugins
	// (RFC Z / F43) — fast, built-in transforms applied to a COPY of the
	// outbound LLM request on every turn (e.g. secret redaction), in declared
	// order. Empty = no chain. Runtime-wide only in this version; per-agent +
	// tenant scopes (with floor composition) are a follow-up. Built once at
	// server start and shared read-only across runs; the synthetic code-js
	// provider is exempt (the loop skips the chain for it).
	ContextPlugins []ContextPluginSpec `yaml:"context_plugins,omitempty"`

	// LocalAPI declares the OpenAPI-derived MCP gateway (v0.4.0+).
	// One tool is generated per operation; tools forward calls to
	// BaseURL with the agent's `bearer` field as Authorization.
	// Empty SpecPath disables the gateway. See
	// internal/tools/localapi for the wire model.
	LocalAPI LocalAPIConfig `yaml:"local_api"`
	// Storage selects the persistence backend. SQLite (default)
	// covers compact/dev installs; Postgres unblocks horizontal
	// scaling for production deployments. See StorageConfig.
	Storage StorageConfig `yaml:"storage"`

	// ProviderPriority is the library-wide order the resolver walks
	// when an agent declares a tier (low/middle/high) without a
	// per-agent `providers:` override. Cost-floor-first by default
	// (deepseek > ollama > openai > anthropic) — try the cheapest
	// reasonable backend first, escalate when the lower options
	// stall. Empty = use the hardcoded default in
	// internal/resolve/. Per-agent `providers:` fully replaces this.
	ProviderPriority []string `yaml:"provider_priority"`

	// SearchProviders declares the enabled web-search providers (RFC BB) +
	// their per-provider settings (SearXNG base_url). A provider must be
	// listed here to be usable; its operator API key comes from the env var
	// the driver names (BRAVE_API_KEY / SERPER_API_KEY / EXA_API_KEY /
	// TAVILY_API_KEY), overridable per-tenant via CredentialDef.
	SearchProviders map[string]SearchProviderConfig `yaml:"search_providers"`

	// Providers is the RFC BF config-driven LLM provider registry: each entry
	// declares one provider instance (its driver, wire dialect, base URL, key
	// env, concurrency, driver options, capability overrides) keyed by the
	// provider id agents reference in `provider:`. The resolver builds every
	// enabled provider from this map via the driver registry; the embedded
	// default-providers layer supplies the built-ins, so an operator adds a
	// 3rd-party provider by declaring another entry here (or drops the built-ins
	// with LOOMCYCLE_NO_DEFAULT_PROVIDERS). See ProviderConfig.
	Providers map[string]ProviderConfig `yaml:"providers"`

	// TimeoutScaling measures each (provider, model)'s throughput against a
	// reference machine (RFC DT). Defaults applied at load; see TimeoutScaling.
	TimeoutScaling TimeoutScaling `yaml:"timeout_scaling,omitempty"`

	// Metrics is the process metrics sampler; off by default. See
	// MetricsConfig.
	Metrics MetricsConfig `yaml:"metrics,omitempty"`

	// Retention is what the runtime deletes with age, and when. Every family
	// is off by default; see RetentionConfig.
	Retention RetentionConfig `yaml:"retention,omitempty"`

	// SearchPriority is the global default fallback order the WebSearch tool
	// walks when an agent declares no per-agent `search_providers:` list.
	// Every entry must be an enabled SearchProviders key. Empty = the enabled
	// set in map order (non-deterministic — set this for a stable cascade).
	SearchPriority []string `yaml:"search_priority"`

	// Tiers is the library-wide tier → ordered candidate list.
	// Operator-editable so model wire aliases stay out of the
	// binary as the catalog churns. The resolver consults this when
	// an agent declares a tier without a per-agent `models:`
	// override. See doc-internal/rfcs/model-resolution-matrix.md
	// for the May-2026 default matrix; loomcycle.example.yaml has
	// the full operator-facing example.
	Tiers map[string][]TierCandidate `yaml:"tiers"`

	// UserTiers is the v0.8.2 user-facing-tier policy map. Each entry
	// names a tier (e.g. "free" / "low" / "medium" / "high" /
	// "default") and carries the per-tier provider-and-model policy
	// the resolver overlays for runs that carry that user_tier in the
	// POST /v1/runs request body.
	//
	// When this map is set, a "default" entry is REQUIRED — it covers
	// runs that don't specify a user_tier (back-compat with v0.7.x
	// clients) and runs from clients that haven't been bumped yet.
	// When this map is empty / nil, the v0.8.2 user_tier feature is
	// disabled and resolution falls back to the v0.7-era ProviderPriority
	// + Tiers + per-agent override path unchanged.
	//
	// Overlay precedence (low → high):
	//   library ProviderPriority + Tiers   (fallback when no overlay)
	//   user_tier (this map's named entry) (when user_tier in request)
	//   agent.Providers / agent.Models     (per-agent yaml overrides)
	//
	// agent.Providers ∩ user_tier.ProviderPriority is enforced — when
	// empty, the resolver refuses with ErrTierAgentNotAvailable so the
	// client can surface "this agent isn't available for your tier".
	//
	// See docs/PLAN.md → v0.8.2 for the full design rationale.
	UserTiers map[string]UserTier `yaml:"user_tiers"`

	// Channels is the v0.8.4 Channel-tool registry. Operators
	// declare channels explicitly here — no auto-creation — so the
	// namespace is operator-owned and ACL rules in
	// AgentDef.Channels can validate against a closed set.
	//
	// Empty / nil = Channel tool is effectively disabled (every
	// publish/subscribe op refuses with "channel not declared").
	// Re-uses the existing Memory scope vocabulary (agent / user)
	// plus a new "global" scope for cross-tenant fan-out streams.
	Channels map[string]Channel `yaml:"channels"`

	// ScheduledRuns is the v1.x RFC E scheduled-runs registry. Each
	// entry declares either a TEMPLATE (no user_id; orchestrators
	// fork per-user via the ScheduleDef tool) or a STANDALONE
	// schedule (operator-owned periodic cron with explicit user_id +
	// user_credentials_from_env).
	//
	// Empty / nil = the scheduled-runs subsystem is effectively
	// disabled (no yaml templates; substrate forks still work via
	// ScheduleDef tool ops). When set, yaml entries get bootstrapped
	// into v1 substrate rows on first fork — same posture as
	// cfg.Agents + agent_defs.
	//
	// See `Context.help scheduled-runs` for the operator reference
	// and rfcs/scheduled-agent-runs.md for the locked design.
	ScheduledRuns map[string]ScheduledRun `yaml:"scheduled_runs"`

	// A2AServerCards is the v1.x RFC G registry of A2A server-card
	// declarations — which loomcycle agents are exposed over the A2A
	// protocol + the AgentCard metadata served at the well-known URI.
	// Yaml entries are the operator-blessed root; the A2AServerCardDef
	// tool produces the DERIVED layer of orchestrator-authored forks.
	// Empty / nil = no statically-declared cards (substrate forks still
	// work via the tool).
	A2AServerCards map[string]A2AServerCard `yaml:"a2a_server_cards"`

	// A2AAgents is the v1.x RFC G registry of REMOTE A2A peer
	// declarations — how to reach another A2A-speaking agent (its
	// well-known card URL or a direct endpoint+binding) plus the auth
	// + expected-skills manifest. Yaml entries are the operator-blessed
	// root; the A2AAgentDef tool produces the derived fork layer.
	// Empty / nil = no statically-declared peers.
	A2AAgents map[string]A2AAgent `yaml:"a2a_agents"`

	// Webhooks is the v1.x RFC H registry of inbound HTTP webhook
	// declarations — how an external system reaches loomcycle to
	// trigger an agent run (or publish to a channel), plus the auth,
	// rate limit, payload mapping, and on_complete hooks. Yaml entries
	// are the operator-blessed root; the WebhookDef tool produces the
	// derived fork layer. Empty / nil = no statically-declared webhooks.
	Webhooks map[string]Webhook `yaml:"webhooks"`

	// Teams is the RFC GS registry of team workflow graphs, keyed by team
	// name, in the keys TeamDef create takes. A team here is checked as a
	// definition at load (resolveTeams). It is not a static tier that runs
	// read: the boot writes it into the store's shared tier as an ordinary
	// version (RFC GS P2), and runs read that.
	Teams map[string]Team `yaml:"teams"`

	// MemoryBackends is the RFC I MR-3a registry of named memory
	// backend declarations — which backend kind, its
	// connection config, tenancy strategy, and fallback. Yaml entries
	// are the operator-blessed root; the MemoryBackendDef tool produces
	// the derived fork layer. Empty / nil = no statically-declared
	// backends. Nothing consumes these yet — the per-agent routing +
	// factory land in MR-3b.
	MemoryBackends map[string]MemoryBackend `yaml:"memory_backends"`

	// ChangeSubscriptions is the RFC CD Part C (push) registry of outbound
	// change-feed subscriptions — where to POST value-free memory/document
	// change events (HMAC-signed), and the (scope, kinds) filter. Delivered by
	// the change-subscription engine only when LOOMCYCLE_MEMORY_CHANGES_ENABLED.
	// Empty / nil = no push delivery (the SSE feed still works).
	ChangeSubscriptions map[string]ChangeSubscription `yaml:"change_subscriptions"`

	// DocumentSources is the RFC CE registry of remote DOCUMENT sources — peer
	// loomcycle instances whose documents a local document can be bound to
	// (set_remote) and pulled from (Document op=sync). Peer creds mirror
	// memory_backends (base_url + api_key_env + tenancy). Empty / nil = none.
	DocumentSources map[string]DocumentSource `yaml:"document_sources"`

	// OutboundWebhooks bounds the outbound webhooks a tenant writes (RFC HX
	// §7). The definitions themselves are runtime data, not yaml.
	OutboundWebhooks OutboundWebhooksConfig `yaml:"outbound_webhooks,omitempty"`
	// Git is operator policy for the commits the Git tool and git workspaces
	// make: the commit author (RFC ID part A).
	Git GitConfig `yaml:"git,omitempty"`
	// Crypto is operator policy for the keys the Crypto tool uses (RFC JD).
	Crypto CryptoConfig `yaml:"crypto,omitempty"`

	// Volumes is the RFC AH registry of named filesystem volumes — the
	// universe of ro/rw roots an AgentDef may bind to (the filesystem
	// analog of "registered tools" for tools). Each entry's `path`
	// MUST already exist and be a directory (validated at config-load; the
	// runtime never mkdir's a static volume); at most one entry may be
	// `default: true`.
	//
	// RFC AH Phase 3: Volumes are the SOLE filesystem mechanism — the legacy
	// LOOMCYCLE_READ_ROOT / WRITE_ROOT / BASH_CWD jail is gone. No binding =
	// no disk access (sandbox-by-default): an agent bound to no volume (and a
	// deployment with no `default` volume) has every file/exec tool refuse.
	// To restore the old single shared jail, declare one `default` volume:
	//   volumes:
	//     default: { path: /work/sandbox, mode: rw, default: true }
	// Unbound agents bind to `default` when it exists. The dynamic VolumeDef
	// substrate (Phase 2) is a separate, later feature.
	Volumes map[string]Volume `yaml:"volumes"`

	// Interruption is the v0.8.16 top-level config block for the
	// Interruption tool. Operator picks the delivery backend
	// (webui / mcp_server:<name> / cli) and the env-cap defaults.
	// Empty (zero-value) = backend=webui implicitly.
	Interruption InterruptionConfig `yaml:"interruption"`

	// Hooks is the v0.8.17 top-level config block for the tool-use
	// hooks subsystem. Today it only carries the host-widen
	// permission allowlist; the existing hook-registration HTTP
	// endpoints (POST /v1/hooks) are unchanged. See HooksConfig.
	Hooks HooksConfig `yaml:"hooks"`

	// Memory is the v0.9.0 top-level config block for the Memory
	// tool's vector / semantic features. Only sub-field today is
	// `embedder:` (provider + model + timeouts). When unset,
	// vector ops on the Memory tool refuse with
	// embedder_not_configured. K/V Memory is unaffected.
	Memory MemoryConfig `yaml:"memory"`

	// Decision lists the decision models this deployment may ask (see
	// DecisionConfig). Unset, there are none.
	Decision DecisionConfig `yaml:"decision"`

	// Pricing is the operator-owned per-(provider, model) price table used to
	// compute run + per-call cost (RFC AV). Non-secret; empty ⇒ costs are left
	// unpriced (token counts still recorded). A provider-reported cost, when a
	// driver/gateway returns one, overrides this table.
	Pricing PricingConfig `yaml:"pricing,omitempty"`

	// ModelConfig is what a tenant may change of the model blocks above while
	// the service runs (RFC IU). Read live, so a reload applies it.
	ModelConfig ModelConfigConfig `yaml:"model_config,omitempty"`

	// Transcription is the `transcription:` block: the OCR and speech-to-text
	// engines, their caps and helper commands (transcription.go). Absent, both
	// engines are off. Defaults are applied at load (Resolved).
	Transcription TranscriptionConfig `yaml:"transcription,omitempty"`

	// Speech is the `speech:` block: the text-to-speech engine, the voice to
	// use per language, the output format and encoder, and the caps
	// (speech.go). nil (absent) is off. Defaults are applied at load
	// (Resolved).
	Speech *SpeechConfig `yaml:"speech,omitempty"`

	// Media is the `media:` block: the profiles an agent's Media tool makes
	// pictures from, and the caps on them (media.go). nil (absent) is off.
	// Defaults are applied at load (Resolved).
	Media *MediaConfig `yaml:"media,omitempty"`

	// Conversion is the `conversion:` block: whether file conversions run in
	// this process or in worker processes it starts (RFC GO, conversion.go).
	// Absent, they run in process. Defaults are applied at use (Resolved).
	Conversion ConversionConfig `yaml:"conversion,omitempty"`

	// WorkerEndpoint is the `worker_endpoint:` block: the address and TLS of
	// the endpoint workers of their own attach to (worker_endpoint.go). The
	// conversion block's listen, tls and insecure are its older spelling.
	WorkerEndpoint WorkerEndpointConfig `yaml:"worker_endpoint,omitempty"`

	// Workspace is the `workspace:` block: whether the runtime serves
	// workspaces on workers that attach to the worker endpoint (RFC GW,
	// workspace.go). Absent, it serves none. Defaults are applied at use
	// (Resolved).
	Workspace WorkspaceConfig `yaml:"workspace,omitempty"`

	// ChannelListen is the `channel_listen:` block (RFC HL §1): whether a run
	// may listen to a channel and take its messages as turns
	// (channel_listen.go). Absent, nothing listens. Defaults are applied at
	// use (Resolved).
	ChannelListen ChannelListenConfig `yaml:"channel_listen,omitempty"`

	// Observability is the `observability:` block: settings of the trace
	// export that belong in config rather than the OTEL_* environment
	// (observability.go). Read at startup.
	Observability ObservabilityConfig `yaml:"observability,omitempty"`

	// Principals declares static (tenant, subject, scopes) logins, each bound
	// to a bearer secret held in an env var (RFC AO). The map key is an
	// informational handle. Lets an operator declare a stable service identity
	// in config and hand the same token to the Web UI and an MCP thin client so
	// both authenticate as the same (tenant, subject). The secret never appears
	// in yaml — only `token_env` (the env-var name) does.
	Principals map[string]PrincipalDef `yaml:"principals,omitempty"`
	// RFC EY §9: config-declared ACL rule lists, groups and bindings. The
	// resolver merges them under the store's rows (a stored list shadows a
	// static one of the same name). Validated at load into ResolvedACL.
	ACLs        map[string]ACLDefConfig `yaml:"acls,omitempty"`
	Groups      map[string]GroupConfig  `yaml:"groups,omitempty"`
	ACLBindings []ACLBindingConfig      `yaml:"acl_bindings,omitempty"`
	// ResolvedACL is the validated form of the three blocks above; nil when
	// none is declared.
	ResolvedACL *authz.Static `yaml:"-"`
	// ACLModes (RFC EZ P5) raises named tenants' access control mode above
	// the deployment's LOOMCYCLE_ACL: tenant → compat | shadow | enforce,
	// stricter only (shadow < compat < enforce). Validated at load into
	// ResolvedACLModes; read from the live config, so a reload applies it.
	ACLModes map[string]string `yaml:"acl_modes,omitempty"`
	// ResolvedACLModes is ACLModes parsed; nil when none is declared.
	ResolvedACLModes map[string]authz.Mode `yaml:"-"`

	// ResolvedPrincipals is the boot-resolved token→Principal table built from
	// Principals during validate (each token_env read from the environment).
	// The auth-layer bearer resolver matches a presented token against it.
	// Not in YAML; carries the resolved secrets, so it is never serialized.
	ResolvedPrincipals []auth.DeclaredPrincipal `yaml:"-"`

	// Auth is how people sign in to the Web UI (RFC FA): the mode, the session
	// lifetimes and the login gates. Validated at load into ResolvedAuth.
	Auth AuthConfig `yaml:"auth,omitempty"`
	// ResolvedAuth is Auth with the env default applied, durations parsed and
	// the implicit token gate added in token mode.
	ResolvedAuth AuthPolicy `yaml:"-"`

	// Env-derived; not in YAML.
	Env Env `yaml:"-"`

	// Warnings holds non-fatal config advisories accumulated during
	// validate() — surfaced once at boot by main.go (log "config: WARNING:
	// …"), never returned over the wire. Today: the "tool is in tools
	// but its capability gate is unset, so every call default-denies" footgun
	// (e.g. Memory without memory_scopes — F21). Not in YAML.
	Warnings []string `yaml:"-"`
	// mdRemovedUses lists, per markdown agent, the removed tools and fields
	// its front matter names (removed.go). Set by discovery, read once by the
	// load, which refuses them.
	mdRemovedUses map[string][]string
	// bundledWorkspace names the agents whose workspace grant an embedded
	// bundle gave and no operator layer changed (bundledWorkspaceGrants).
	bundledWorkspace map[string]bool
	// bundledGitRemote names the agents whose git_remote an embedded bundle
	// gave and no operator layer changed (bundledGitRemotes).
	bundledGitRemote map[string]bool

	// UndrainedMemory lists the memory scopes agents can enqueue into with
	// Memory op=add (or by banking evicted context) while no enabled schedule
	// drains them, each with the advisory to show.
	//
	// It is not in Warnings because config alone cannot tell whether it
	// matters: every agent with the Memory tool "can" enqueue, so the advisory
	// fired for every deployment that selected a chat agent and had not set up
	// consolidation, whether or not anything was ever queued. The server asks
	// the store at boot and shows the advisory for a scope that has rows
	// waiting. Not in YAML.
	UndrainedMemory []UndrainedMemoryScope `yaml:"-"`

	// Notices holds things the load did that an operator should be able to
	// see but need not act on (a directory adopted by default, a file left
	// out of it). The boot logs each once at Info; unlike Warnings they are
	// not advisories and nothing else reports them.
	Notices []string `yaml:"-"`

	// NotEnforced holds what an offline tool's load (LoadOptions.OfflineTool)
	// let pass where the server's load stops: one entry per refusal it only
	// reported. Always empty after LoadLayers. The tool prints each; entries
	// name variables and never carry a value.
	NotEnforced []string `yaml:"-"`

	// configDir is the directory of the loaded YAML, kept so relative
	// paths inside the config (system_prompt_file, local_api.spec) can
	// be resolved against it.
	configDir string `yaml:"-"`

	// yamlKeys is the dotted path of every key the loaded yaml names, over
	// all layers ("retention.chats.mode"). A struct field cannot tell an
	// absent key from one written with the zero value, and the checks on a
	// retired variable whose setting moved to the yaml need exactly that.
	yamlKeys map[string]bool `yaml:"-"`
}

// LocalAPIConfig is the operator-supplied config for the local-api
// gateway. Mirrors localapi.Config but lives in the config package so
// tests don't need to import the localapi package.
type LocalAPIConfig struct {
	SpecPath       string `yaml:"spec"`
	BaseURL        string `yaml:"base_url"`
	ToolNamePrefix string `yaml:"tool_name_prefix"`
}

// InterruptionConfig is the v0.8.16 top-level config block for the
// Interruption tool. Operator selects which delivery surface the
// "ask" op uses for human input, plus the timeout / heartbeat env
// caps. Most fields have env-var equivalents (see Env.Interruption*)
// for ops who prefer env over yaml; env wins where both are set.
type InterruptionConfig struct {
	// Backend selects the delivery surface. Valid values:
	//   - "webui"             (default) — humans answer via /ui/interrupts
	//   - "mcp_server:<name>" — loomcycle calls <name>'s MCP server
	//                            tool (e.g. mcp__myconsumer__ask)
	//   - "cli"               — local-dev only; a separate process
	//                            (loomcycle-interrupt-cli) subscribes
	//                            to _system/interrupts/pending and
	//                            resolves via the HTTP endpoint
	// Empty = webui.
	Backend string `yaml:"backend"`

	// DefaultTimeoutMS is the timeout applied when an ask doesn't
	// pass timeout_ms. 0 = no timeout (interruption sits pending
	// indefinitely; operators relying on long-running questions
	// SHOULD set a sweeper-friendly value).
	DefaultTimeoutMS int `yaml:"default_timeout_ms"`

	// MaxTimeoutMS is the hard ceiling. timeout_ms above this is
	// clamped down. 0 = no ceiling. Useful for capping
	// model-passed timeouts so the model can't pin a run open for
	// arbitrary time.
	MaxTimeoutMS int `yaml:"max_timeout_ms"`

	// MaxPendingPerRun caps simultaneous pending interrupts on one
	// run. 0 = no cap (operator trusts agent yaml's max_pending
	// alone). Per-agent yaml may narrow further.
	MaxPendingPerRun int `yaml:"max_pending_per_run"`

	// HeartbeatIntervalMS governs the during-block heartbeat
	// ticker. 0 = use the 30-second default. Tighter intervals
	// shorten the post-crash detection window (the sweeper sees
	// missed heartbeats sooner) at the cost of more DB write
	// traffic.
	HeartbeatIntervalMS int `yaml:"heartbeat_interval_ms"`
}

// StorageConfig selects the Store backend and its connection settings.
// Empty Backend defaults to "sqlite" for back-compat with v0.4 configs
// that pre-date this block. SQLite uses Env.DataDir for its on-disk
// path; Postgres uses the PgDSN below (or LOOMCYCLE_PG_DSN env).
//
// Env precedence: where a field names a LOOMCYCLE_* env var, env wins over
// YAML when both are set, so production deploys can keep secrets (PG_DSN)
// out of the version-controlled YAML.
type StorageConfig struct {
	// Backend selects the adapter: "sqlite" or "postgres". Left unset it is
	// inferred: "postgres" when a DSN is configured (PgDSN below or
	// LOOMCYCLE_PG_DSN), "sqlite" otherwise. An explicit value always wins,
	// so `backend: sqlite` keeps SQLite even with a DSN present.
	Backend string `yaml:"backend"`
	// BackendInferred is set by LoadLayers: true when the yaml named no
	// backend and Backend above is what the DSN gave. The boot reports it and
	// refuses an inferred Postgres over an existing SQLite store.
	BackendInferred bool `yaml:"-"`
	// PgDSN is the Postgres connection string (libpq URL form).
	// Required when Backend="postgres". Env: LOOMCYCLE_PG_DSN.
	// Example: postgres://user:pass@host:5432/loomcycle?sslmode=require
	PgDSN string `yaml:"pg_dsn"`
	// PgDirectDSN reaches the same database as PgDSN without a pooler between,
	// for what needs a connection of its own: LISTEN, schema migrations and
	// the sweepers' advisory locks. Empty uses PgDSN, which then must not be a
	// transaction-mode pooler. With it set, a cluster replica needs
	// cluster.session_lock: lease. Env: LOOMCYCLE_PG_DIRECT_DSN.
	PgDirectDSN string `yaml:"pg_direct_dsn"`
	// PgMaxOpenConns caps the pgxpool size. Default 32. Env:
	// LOOMCYCLE_PG_MAX_OPEN_CONNS.
	PgMaxOpenConns int32 `yaml:"pg_max_open_conns"`
	// PgMinIdleConns is the floor of warm idle connections. Default 4.
	// Env: LOOMCYCLE_PG_MIN_IDLE_CONNS.
	PgMinIdleConns int32 `yaml:"pg_min_idle_conns"`
	// PgAutoMigrate controls schema bootstrap on startup. When false
	// (default), Open() refuses to start unless the embedded migration
	// set is at or behind the database — the operator must run
	// `loomcycle migrate up` explicitly. When true, Open() runs
	// migrations transparently. Env: LOOMCYCLE_PG_AUTOMIGRATE=1.
	PgAutoMigrate bool `yaml:"pg_automigrate"`

	// DeletedRetentionDays is how long a deleted document or chunk stays
	// restorable before the retention sweep removes it for good (RFC HW §3.4).
	// 1 to 365; unset means 30. Zero is refused, not read as "keep forever"
	// or "remove at once": keeping deleted data forever is what the window
	// exists to prevent, and an immediate removal is the operator's
	// delete_document purge:true. Read through DeletedRetention.
	DeletedRetentionDays *int `yaml:"deleted_retention_days"`

	// SyncMaxChangePct is the document sync mass-change guard (RFC IC 3.8): the
	// most a sync with a base may change, as a percent of a document's parts or
	// a folder binding's documents, before it writes nothing and asks for
	// allow_mass_change. 1 to 100; unset means 30. Read through
	// SyncMaxChangePercent.
	SyncMaxChangePct *int `yaml:"sync_max_change_percent"`

	// DocumentReleases bounds Document take_release (RFC IB §3.3). A release
	// is the consumer's record and is never pruned on its own, so these are
	// the only thing that stops a caller filling a scope with them: past one,
	// a take is refused. Read through the DocumentReleaseLimits methods.
	DocumentReleases DocumentReleaseLimits `yaml:"document_releases"`

	// --- RFC AA SQL Memory (Phase 1, sqlite-only) ---
	//
	// The per-scope databases are a SEPARATE store from the main loomcycle
	// DB. An agent still needs sql_scopes to run SQL in one.

	// SqlMemEnabled is the operator's explicit choice, nil when the yaml does
	// not make one. Unset, SQL Memory is on with a SQLite store (it needs
	// nothing beyond the data directory) and, with a Postgres store, on when
	// SqlMemPgDSN is configured. `sqlmem_enabled: false` turns it off either
	// way. Read the resolved answer with SQLMemOn.
	SqlMemEnabled *bool `yaml:"sqlmem_enabled"`
	// SqlMemInferred is set by LoadLayers: true when the yaml made no choice
	// and SqlMemEnabled above is what the store gave.
	SqlMemInferred bool `yaml:"-"`
	// SqlMemRoot is the parent dir for per-scope .db files. Empty defaults
	// to <DataDir>/sqlmem. Env: LOOMCYCLE_SQLMEM_ROOT.
	SqlMemRoot string `yaml:"sqlmem_root"`
	// SqlMemQuotaBytes caps a single scope file's on-disk size (checked
	// before each write). 0 = no quota. Per-agent sql_quota_bytes overrides
	// this. Env: LOOMCYCLE_SQLMEM_QUOTA_BYTES.
	SqlMemQuotaBytes int `yaml:"sqlmem_quota_bytes"`
	// SqlMemStatementTimeoutMS bounds a single sql_query/sql_exec. Default
	// 30000.
	SqlMemStatementTimeoutMS int `yaml:"sqlmem_statement_timeout_ms"`
	// SqlMemMaxRows caps the rows a sql_query returns (the rest is dropped
	// and the result is flagged truncated). Default 10000.
	SqlMemMaxRows int `yaml:"sqlmem_max_rows"`
	// SqlMemMaxResultBytes caps the size of what an agent's own SQL returns
	// (Memory sql_query, Document query_chunks sql): rows stop before the
	// budget and the result is flagged truncated; a single row over it is
	// refused. Default 8 MiB; zero or negative takes the default — there is no
	// "unlimited".
	SqlMemMaxResultBytes int `yaml:"sqlmem_max_result_bytes"`
	// SqlMemAuditMode controls how much of an audited statement is recorded:
	// "full" (the default) records the redacted statement text; "metadata"
	// records only op/scope/row counts, never the statement. Env:
	// LOOMCYCLE_SQLMEM_AUDIT_MODE.
	SqlMemAuditMode string `yaml:"sqlmem_audit_mode"`
	// SqlMemPgDSN is the SEPARATE aux-database DSN for the postgres SQL Memory
	// tier (Phase 2), distinct from the main-store PgDSN. Required when the
	// main Backend is "postgres" and SQL Memory is enabled; ignored on the
	// sqlite backend (file-per-scope). Env: LOOMCYCLE_SQLMEM_PG_DSN.
	SqlMemPgDSN string `yaml:"sqlmem_pg_dsn"`
	// SqlMemTxnTimeoutMS bounds how long an explicit transaction (Phase 3a
	// sql_begin) may stay open before the reaper rolls it back — a held scope
	// connection must never leak past a stuck agent. Default 30000. 0 disables
	// the reaper.
	SqlMemTxnTimeoutMS int `yaml:"sqlmem_txn_timeout_ms"`
	// SqlMemMaxOpenTxns caps concurrent open explicit transactions process-wide
	// (each pins a scope connection). Default 64; on Postgres at most half of
	// SqlMemMaxConnections, whatever is set.
	SqlMemMaxOpenTxns int `yaml:"sqlmem_max_open_txns"`
	// SqlMemMaxOpenTxnsPerTenant caps how many of those open transactions one
	// tenant may hold, so one tenant cannot take every slot. 0 = a quarter of
	// SqlMemMaxOpenTxns (at least 1), resolved by sqlmem. The default ("")
	// tenant is exempt and keeps the full cap.
	SqlMemMaxOpenTxnsPerTenant int `yaml:"sqlmem_max_open_txns_per_tenant"`
	// SqlMemMaxScopePools is how many scopes' connection pools the postgres
	// tier keeps open on this replica. Past it
	// the idle one unused longest is closed; one in use never is, so more
	// scopes busy at once than this open more. Default 32.
	SqlMemMaxScopePools int `yaml:"sqlmem_max_scope_pools"`
	// SqlMemMaxConnections bounds this replica's connections to the aux
	// database for all scopes together, idle ones included (Postgres tier). At
	// the bound the idle one unused longest is closed; with none idle an
	// operation waits up to 5 s, then fails as retryable. At least 2, default
	// 64. The few connections of the admin role come on top.
	SqlMemMaxConnections int `yaml:"sqlmem_max_connections"`
	// SqlMemConnectionsPerScope bounds one scope's share of them. Default 2.
	SqlMemConnectionsPerScope int `yaml:"sqlmem_connections_per_scope"`
	// SqlMemMaxTxnDepth caps the SAVEPOINT nesting depth of one explicit
	// transaction (Phase 3b): a nested sql_begin past this errors, bounding the
	// in-memory savepoint stack a looping agent can grow. Default 16. 0 =
	// unbounded.
	SqlMemMaxTxnDepth int `yaml:"sqlmem_max_txn_depth"`
	// SqlMemBatchMaxStatements caps the statements of one POST
	// /v1/_memory/sql/{scope}/batch (RFC HN). Default 50.
	SqlMemBatchMaxStatements int `yaml:"sqlmem_batch_max_statements"`
	// SqlMemDefineInRuns enforces the sqlmem `define` verb (CREATE, ALTER,
	// DROP) inside runs as well as off them (RFC HN D4): a member's run may then
	// not change the tenant scope's tables. Off by default for one release,
	// because a member's run of an agent that creates tenant tables would start
	// failing. Env only: LOOMCYCLE_SQLMEM_DEFINE_IN_RUNS=1.
	SqlMemDefineInRuns bool `yaml:"-"`
	// SqlMemScopeTTLMS turns on durable-scope GC (Phase 3d): a durable
	// (agent/user) scope idle longer than this is dropped by the sweeper. 0 =
	// OFF (the default — GC DISCARDS DATA, so it is opt-in). Run scopes are never
	// GC'd. Env: LOOMCYCLE_SQLMEM_SCOPE_TTL_MS.
	SqlMemScopeTTLMS int `yaml:"sqlmem_scope_ttl_ms"`
	// SqlMemGCIntervalMS is how often the durable-scope GC sweeper runs. 0 → a
	// sensible default (one hour); meaningful when SqlMemScopeTTLMS > 0 OR
	// SqlMemTotalMaxBytes > 0.
	SqlMemGCIntervalMS int `yaml:"sqlmem_gc_interval_ms"`
	// SqlMemTotalMaxBytes turns on size-based GC (Phase 3f.3): when the AGGREGATE
	// on-disk size of all durable (agent/user) scopes exceeds this, the sweeper
	// evicts the largest idle scopes until back under budget (per-scope size is
	// already capped per-write by the quota; this bounds the total). 0 = OFF (the
	// default — GC DISCARDS DATA, so it is opt-in). Complements the TTL sweep.
	// Env: LOOMCYCLE_SQLMEM_TOTAL_MAX_BYTES.
	SqlMemTotalMaxBytes int64 `yaml:"sqlmem_total_max_bytes"`
	// SqlMemSnapshotMaxScopeBytes caps a single SQL Memory scope's serialized
	// dump in a runtime snapshot (Phase 3f.2). A scope over the cap is EXCLUDED
	// from the snapshot and recorded in the section (so one runaway scope can't
	// sink the whole capture or blow the 512 MB envelope cap); it is not
	// restored. 0 = no per-scope cap.
	SqlMemSnapshotMaxScopeBytes int64 `yaml:"sqlmem_snapshot_max_scope_bytes"`
	// SqlMemSharedSchemas lists operator-curated READ-ONLY shared schemas (Phase
	// 3g, postgres tier only). Each is baked onto every scope role's search_path so
	// agents can SELECT/JOIN the operator's reference tables; read-only is
	// engine-enforced (the operator grants SELECT only — see docs/SQL_MEMORY.md).
	// A shared schema is GLOBAL (visible to every tenant's scopes) — put only
	// non-sensitive, non-tenant-specific data there. Invalid/missing names are
	// skipped with a boot warning. Ignored on the sqlite tier. Env (comma-
	// separated): LOOMCYCLE_SQLMEM_SHARED_SCHEMAS.
	SqlMemSharedSchemas []string `yaml:"sqlmem_shared_schemas"`
}

// ConfigDir returns the directory the YAML was loaded from. Used by
// callers that need to resolve relative paths declared in the config
// (the local-api spec path, additional resource files).
func (c *Config) ConfigDir() string { return c.configDir }

// InternalAgentNames returns the names of the agents declared `internal:` —
// loomcycle's own maintenance plumbing, whose sessions are bookkeeping rather
// than conversation. Callers use it to exclude those sessions from memory
// consolidation and from the History listing. Sorted, so a caller that logs or
// tests it gets a stable order; nil when nothing is marked.
//
// SOURCED FROM STATIC CONFIG ONLY, and that is a documented limit rather than an
// oversight. The `internal:` marker round-trips the AgentDef overlay, so a
// runtime-authored def can carry it — but resolving THOSE names would mean
// enumerating every active def on each session listing and each consolidation
// scan, a store round-trip on a hot read to cover an agent nobody has authored
// yet. Every internal agent that exists today is declared in yaml (the bundled
// consolidator and extractor), and a fork of one keeps its name, so the name set
// still covers it. An operator who authors a NEW internal agent purely at
// runtime should also declare the name in their config layer.
func (c *Config) InternalAgentNames() []string {
	if c == nil {
		return nil
	}
	var out []string
	for name, def := range c.Agents {
		if def.Internal {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// HooksConfig is the v0.8.17 top-level config block for the tool-use
// hooks subsystem. Carries operator-side knobs that can't be set via
// the dynamic POST /v1/hooks endpoint — they need a trust boundary
// the registering app can't influence.
type HooksConfig struct {
	// PermitHostWiden lists the (tenant, hook-owner) pairs whose Pre-hook
	// responses are honoured when they include an `allow_hosts` field. A hook
	// registers via POST /v1/hooks with an Owner UID and is stamped with its
	// AUTHORITATIVE tenant; if that (tenant, owner) appears here (exact match on
	// both, no globs), the dispatcher UNIONs the hook's per-call allow_hosts
	// entries into a ctx-scoped extra list that HTTP/WebFetch consult at the
	// host-allowed gate.
	//
	// Each entry is a `[tenant:]owner` string: a bare `owner` (no colon) binds
	// to the shared tenant "" (single-tenant deployments + operator/global
	// hooks); `tenant:owner` confines the grant to that tenant. Keying on
	// (tenant, owner) — not owner alone — stops a second tenant from claiming a
	// permitted owner string and escaping the operator host floor for its own
	// runs (RFC AF follow-up; owner is caller-supplied, only the tenant is
	// authoritative).
	//
	// Without a matching entry, allow_hosts from a hook is silently
	// dropped (with a WARN log + metric increment) — preserving the
	// "operator yaml is the trust-boundary floor" invariant
	// (CLAUDE.md rule #8): the runtime caller and the model both
	// cannot enable widening.
	//
	// The yaml is the only source of this list.
	PermitHostWiden HostWidenPermitConfig `yaml:"permit_host_widen"`

	// PrivateHostAllowlist names hosts (suffix-matched, or CIDR ranges, like
	// http_private_host_allowlist) that a TENANT operator's hook callback
	// may reach although they resolve to a private / loopback / link-local
	// address. A hook receives every matching tool input, so its callback
	// dials through the SSRF guard; only an inline webhook in the operator's
	// static config (a yaml agent's or channel's) is not guarded. Under
	// LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE=cidr_only every entry must
	// be a CIDR range. The yaml is the only source of this list.
	PrivateHostAllowlist []string `yaml:"private_host_allowlist"`
}

// MemoryConfig is the v0.9.0 top-level Memory tool config block.
// Only sub-field today is `embedder:`. K/v Memory ops have no
// per-block config (the byte caps live on Env). When the entire
// block is unset, vector ops refuse with embedder_not_configured.
type MemoryConfig struct {
	// Embedder picks the provider + model loomcycle uses to embed
	// memory rows (when an agent calls Memory.set with embed=true)
	// and queries (Memory.search). Exactly one embedder is
	// supported in v0.9.0 — per-agent overrides ship in v0.10.x.
	//
	// When Provider is empty (default), vector ops on the Memory
	// tool refuse with embedder_not_configured. K/V Memory is
	// unaffected.
	Embedder EmbedderConfig `yaml:"embedder"`

	// Entries lets the operator pre-seed memory rows at boot from
	// yaml. Added in v0.11.5 for n8n test fixtures + static-
	// deployment use cases — operators declare lookup tables,
	// company policies, default values, etc. in yaml instead of
	// scripting Memory.set calls on every fresh boot.
	//
	// Boot loader semantics (cmd/loomcycle/main.go
	// bootstrapMemoryEntries):
	//   - Idempotent. For each entry, check whether (scope, scope_id,
	//     key) already exists in the store; skip if present. Preserves
	//     any runtime updates the operator made between boots.
	//   - Synchronous embed when entry.Embed=true AND an embedder is
	//     configured. Boot log warns about per-entry embed latency so
	//     operators with many embedded entries aren't surprised by
	//     slow starts.
	//   - Failures are logged but don't fail boot — the operator gets
	//     a degraded substrate they can repair without restart.
	Entries []MemoryEntryDecl `yaml:"entries"`

	// Consolidation tunes the background consolidation pass's duplicate
	// detection. Its bands are a property of the CONFIGURED EMBEDDER, not
	// of the procedure, which is why they are config and not constants in
	// a prompt: cosine scale differs per model, and a threshold that is
	// right for one is wrong for another.
	Consolidation ConsolidationConfig `yaml:"consolidation"`

	// Reranker is the model the opt-in search rerank calls. An agent turns the
	// rerank on with `memory_rerank`; this block says what serves it. Shaped like
	// Embedder — a declared provider and a model, with optional endpoint and key
	// overrides — because it is the same kind of operator decision: which model,
	// and whose account, pays for a step no agent chooses.
	//
	// There is no default model. Unset, no search is reranked anywhere, and an
	// agent that enables the rerank gets `reranked: false` with the reason — never
	// an error, because a rerank only reorders what search already found.
	Reranker RerankerConfig `yaml:"reranker"`

	// Classifier is what Document op=classify asks when its rules and neighbourhood
	// vote leave a document undecided (see ClassifierConfig). Unset, it asks nothing.
	Classifier ClassifierConfig `yaml:"classifier"`

	// UnitGenerator is the model that writes Document derived search units, and
	// the Path subtrees marked for them (see UnitGeneratorConfig). Unset, no units
	// are ever generated.
	UnitGenerator UnitGeneratorConfig `yaml:"unit_generator"`

	// FullText sets the language of the Postgres word leg of a search (see
	// FullTextConfig).
	FullText FullTextConfig `yaml:"fulltext"`

	// Projection is the 3D layout of document chunks by meaning (see
	// ProjectionConfig). Off unless enabled.
	Projection ProjectionConfig `yaml:"projection"`

	// NodeStats is the background pass over the taxonomy's node statistics (see
	// NodeStatsConfig). Off unless enabled.
	NodeStats NodeStatsConfig `yaml:"node_stats"`
}

// RerankerConfig is the memory.reranker block. The rerank is one model call over
// the question and the first N search candidates; Kind says how the model is asked.
type RerankerConfig struct {
	// Kind is how the reranker is asked. "listwise" (the default; "" is the same)
	// asks a chat model for a JSON array of candidate numbers and repairs the reply.
	// "decision" asks a decision model one typed choice over the candidates (Ollama's
	// /v1/systemone) and orders them by the probability it returns: there is no
	// reply to parse, and it measured as good as listwise at a third of the latency.
	Kind string `yaml:"kind"`
	// Provider names a provider declared in `providers:` (as for the embedder).
	Provider string `yaml:"provider"`
	// Model is the wire model id the provider is asked for.
	Model string `yaml:"model"`
	// BaseURL and APIKeyEnv override the provider's own endpoint and key, as the
	// embedder's do: empty inherits the provider's.
	BaseURL   string `yaml:"base_url"`
	APIKeyEnv string `yaml:"api_key_env"`
	// TimeoutMs bounds one rerank call. A rerank that has not answered by then
	// returns search's own order. 0 = 30000.
	TimeoutMs int `yaml:"timeout_ms"`
	// Effort is the reasoning hint sent with the call ("" = the provider's
	// default). "low" turns thinking OFF on a hybrid local model (Ollama think),
	// which is how the rerank was measured: with thinking on, the same call takes
	// many times longer and the ranking gains nothing it needs.
	Effort string `yaml:"effort"`
	// ContextTokens is the context window requested for the call, applied by
	// drivers that take one per request (Ollama num_ctx) and ignored by the rest.
	// 0 = 16384. Twenty candidates of 1,200 characters are about 6,000 tokens,
	// and Ollama silently truncates a prompt to its 4,096-token default when no
	// window is sent — the rerank would then rank the candidates it could see.
	ContextTokens int `yaml:"context_tokens"`
	// Sources are the kinds of memory the rerank may reorder, for every agent that
	// enables memory_rerank: documents, facts, notes, traces. A search is reranked
	// when it can return at least one of them. Unset is [documents] — the rule the
	// rerank shipped with — so adding facts and notes is what reranks an agent's
	// `recall`. Measured on LoCoMo memory: recall@5 0.588 -> 0.74.
	Sources []string `yaml:"sources"`
}

// rerankerMaxConcurrentRemoved is the load error for a block that still sets
// the reranker's own cap. See UnmarshalYAML.
const rerankerMaxConcurrentRemoved = "memory.reranker.max_concurrent was removed: a listwise rerank is a chat call, capped by providers.<id>.lanes.chat.max_concurrent (or max_concurrent); a decision rerank by providers.<id>.lanes.decision.max_concurrent"

// UnmarshalYAML refuses the one key the block used to take and no longer does.
// The rest of the block is decoded leniently, like the rest of the config, so
// without this an old `max_concurrent` would be dropped in silence — and the
// operator who set it to protect a model host would run with no cap on reranks
// at all, believing they had one. It runs for a single file and for the merged
// tree of a layered config alike: both end in one decode of the whole.
func (r *RerankerConfig) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value == "max_concurrent" {
				return errors.New(rerankerMaxConcurrentRemoved)
			}
		}
	}
	type plain RerankerConfig // no UnmarshalYAML, so the decode does not recurse
	return n.Decode((*plain)(r))
}

// Configured reports whether a reranker is declared at all. A block naming only
// a models: alias is declared too — the alias supplies the provider.
func (r RerankerConfig) Configured() bool { return r.Provider != "" || r.Model != "" }

// isSet reports whether any field of the block is written: a block that sets only
// some of them is incomplete, and is reported as such rather than ignored. Derived
// from the struct, so a field added later is covered without editing this.
func (r RerankerConfig) isSet() bool { return !reflect.ValueOf(r).IsZero() }

// The kinds of memory memory.reranker.sources may name.
var RerankerSourceNames = []string{"documents", "facts", "notes", "traces"}

// EffectiveSources is Sources with the default applied.
func (r RerankerConfig) EffectiveSources() []string {
	if len(r.Sources) == 0 {
		return []string{"documents"}
	}
	return r.Sources
}

// The memory.reranker kinds.
const (
	RerankerKindListwise = "listwise"
	RerankerKindDecision = "decision"
)

// EffectiveKind is Kind with the default applied.
func (r RerankerConfig) EffectiveKind() string {
	if r.Kind == "" {
		return RerankerKindListwise
	}
	return r.Kind
}

// ConsolidationConfig carries the similarity bands the consolidation pass uses
// to decide whether a candidate fact duplicates an existing memory row. Both
// default (0 = unset) to the values the pass used before they were
// configurable, so an existing deployment is unchanged.
//
// Why this is operator-tunable: the same paraphrase of one fact scores very
// differently per embedding model — measured at 0.7675 on a 768-dim
// embeddinggemma and 0.9005 on a 4096-dim qwen3-embedding. Against the 0.95
// default NEITHER counts as near-identical, so a re-worded fact is written as a
// second row instead of merged into the first. The lever has to be per
// deployment because the embedder is.
type ConsolidationConfig struct {
	// MergeThreshold is the similarity at or above which two facts are the
	// SAME fact in different words — the pass merges them into one row.
	// 0 = DefaultConsolidationMergeThreshold.
	MergeThreshold float64 `yaml:"merge_threshold"`
	// RelatedThreshold is the lower edge of the "related but distinct" band:
	// at or above it (and below MergeThreshold) the facts overlap in subject
	// but make different claims, so the pass adds rather than merges.
	// 0 = DefaultConsolidationRelatedThreshold.
	RelatedThreshold float64 `yaml:"related_threshold"`
	// VerifyWrites turns on the write-time verification pass: after a fact is
	// stored, a judge is asked whether the quote recorded as its evidence
	// actually carries the claim, and a fact the judge refuses stops being
	// returned by the fact surfaces (it is never deleted).
	//
	// OFF BY DEFAULT because it costs a model call per batch of facts on top of
	// the extraction spend, and because no deployment should adopt a classifier
	// in its write path before measuring what that classifier refuses. A
	// deployment that leaves this unset behaves exactly as it did before.
	//
	// Read by the consolidation pass through the capabilities report rather than
	// baked into the bundle: turning verification on must not require restating
	// a code body, and the pass already reads its similarity bands the same way.
	VerifyWrites bool `yaml:"verify_writes"`
	// DetectConflicts turns on conflict DETECTION: for each fact written, the
	// neighbours in the "related but distinct" band — at or above
	// RelatedThreshold and below MergeThreshold — are sent to a judge that is
	// asked whether the pair can both be true of the same subject at once.
	//
	// REPORTS ONLY. It writes nothing: no retirement, no confidence change. The
	// pass counts the verdicts so an operator can read what enforcement WOULD do
	// before allowing it to, which is the only honest way to calibrate the band
	// (the same reason the merge threshold is measured per embedder rather than
	// picked). Acting on a verdict will require its own key, so a deployment that
	// enables detection today cannot start retiring facts on an upgrade without a
	// second, separate decision.
	//
	// OFF BY DEFAULT, and read through the capabilities report rather than baked
	// into the bundle, for the same two reasons VerifyWrites is.
	DetectConflicts bool `yaml:"detect_conflicts"`
}

// DefaultConsolidationMergeThreshold / DefaultConsolidationRelatedThreshold are
// the pre-configurability constants. Applied at use-time (not baked into the
// loaded config) so an unset 0 stays 0 in any content hash.
const (
	DefaultConsolidationMergeThreshold   = 0.95
	DefaultConsolidationRelatedThreshold = 0.85
)

// EffectiveMergeThreshold returns the configured merge band or the default.
func (c ConsolidationConfig) EffectiveMergeThreshold() float64 {
	if c.MergeThreshold == 0 {
		return DefaultConsolidationMergeThreshold
	}
	return c.MergeThreshold
}

// EffectiveRelatedThreshold returns the configured related band or the default.
func (c ConsolidationConfig) EffectiveRelatedThreshold() float64 {
	if c.RelatedThreshold == 0 {
		return DefaultConsolidationRelatedThreshold
	}
	return c.RelatedThreshold
}

// MemoryEntryDecl is one yaml-declared memory entry, loaded on boot
// by cmd/loomcycle/main.go's bootstrapMemoryEntries helper.
type MemoryEntryDecl struct {
	// Scope is "agent" / "user" / "global". Validated at boot —
	// unknown scopes log a warning + skip the entry.
	Scope string `yaml:"scope"`

	// ScopeID is the per-scope identifier:
	//   - scope=agent  → agent name (e.g. "researcher")
	//   - scope=user   → user id (e.g. "alice")
	//   - scope=global → empty string (loomcycle convention)
	ScopeID string `yaml:"scope_id"`

	// Key is the memory key under (scope, scope_id).
	Key string `yaml:"key"`

	// Value is the entry's body. yaml-supported types (string,
	// number, bool, list, map) round-trip through the substrate as
	// JSON.
	Value interface{} `yaml:"value"`

	// Embed, when true, triggers a synchronous embed via the
	// configured embedder during boot. Slow operations log a warning;
	// boots with many embedded entries take proportionally longer.
	// Default false — k/v-only entries are the common case.
	Embed bool `yaml:"embed"`
}

// EmbedderConfig selects the v0.9.0 embedder. Validated at config
// load: Provider must be in the registered set (providers.NewEmbedder
// catches unknown names); Model is required when Provider is set.
type EmbedderConfig struct {
	// Provider is the provider id the embedder is served by: a built-in id with
	// an embedder of its own ("openai", "ollama-local", "anthropic" = Voyage),
	// or any declared provider whose driver has one. Usually carried by the
	// models: alias named in Model instead.
	Provider string `yaml:"provider"`
	// API names the embedder protocol explicitly — one of
	// providers.RegisteredEmbedders(). Empty = derive it from the provider (see
	// EmbedderKey). Needed only where the provider cannot say: a provider that
	// authenticates with AWS credentials (auth:).
	API string `yaml:"api"`
	// Model is the wire model id ("text-embedding-3-large" etc.).
	Model string `yaml:"model"`
	// BaseURL points the embedder at a self-hosted or alternative
	// endpoint (a local Ollama, vLLM, LocalAI, Text Embeddings
	// Inference, an Azure OpenAI deployment, any OpenAI-compatible
	// gateway). Empty = the driver's own default, so every config
	// written before this field existed behaves identically. When set
	// it OVERRIDES the per-provider default cmd/loomcycle picks, and
	// must be an absolute http(s) URL with a host (validated at load).
	BaseURL string `yaml:"base_url"`
	// APIKeyEnv names the ENV VAR holding the credential — never the
	// credential itself, mirroring the `providers:` map convention.
	// Empty = the provider's api_key_env, else (no providers: entry names
	// one) the per-provider default env var (OPENAI_API_KEY etc.), which is
	// sent only when neither base_url re-points the embedder.
	// A self-hosted keyless endpoint needs neither.
	APIKeyEnv string `yaml:"api_key_env"`
	// Dimensions requests a specific output vector width from models
	// that support truncation (Matryoshka). 0 = omit the parameter and
	// keep the model's native size. Honoured today by the `ollama`
	// driver only.
	//
	// Worth setting when the model's native width exceeds 2000: that is
	// pgvector's ceiling for an HNSW/IVFFlat index, and while loomcycle
	// creates no vector index today (sequential scan + scope pre-filter,
	// migration 0017), a wider vector forecloses ever adding one without
	// re-embedding the whole corpus. Changing this on a populated store
	// invalidates the stored vectors — the search path compares the
	// stored `dimension` column first and refuses with
	// dimension_mismatch until POST /v1/_memory/reembed migrates them.
	Dimensions int `yaml:"dimensions"`
	// TimeoutMs caps one embedder HTTP call. 0 or unset = 30000.
	TimeoutMs int `yaml:"timeout_ms"`
	// BatchSize is how many texts go into one embedder call; the provider's
	// own cap still applies on top. 0 or unset = 100; 1 sends one text per
	// call.
	BatchSize int `yaml:"batch_size"`
}

// HostWidenPermitConfig is the per-capability slice of HooksConfig
// for the per-call host-widening capability. Kept as its own struct
// so future widening axes (memory scopes, channel ACLs) can hang off
// HooksConfig without flattening the namespace.
type HostWidenPermitConfig struct {
	// Owners is the exact-match list of `[tenant:]owner` entries whose
	// allow_hosts grants are honoured (bare `owner` = the shared tenant "";
	// `tenant:owner` = that tenant only). Empty / nil = no widening permitted
	// (default — the safe stance).
	Owners []string `yaml:"owners"`
}

// Defaults are the fall-throughs for agents that don't specify them.
type Defaults struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`
}

// ModelRef points one alias at a (provider, model) pair, or — RFC BG — at a
// (provider, model_pattern) glob that resolves to the newest LISTED model
// matching the pattern at resolve time. Exactly one of Model / ModelPattern is
// set (validated at load). ModelRef carries only yaml tags because the alias
// map is NOT content-hashed (unlike the per-agent TierCandidate map), so
// ModelPattern needs no json tag to keep any hash byte-stable.
type ModelRef struct {
	Provider string `yaml:"provider"`
	Model    string `yaml:"model"`

	// ModelPattern is a path.Match glob ("claude-haiku-*") matched against the
	// provider's listed catalog; the resolver picks the newest match (RFC BG).
	// Mutually exclusive with Model and requires an explicit Provider.
	ModelPattern string `yaml:"model_pattern"`

	// Kind says what the model is FOR: "chat" (the default; "" is the same),
	// "decision", "embedder", "transcriber" (speech-to-text), "synthesizer"
	// (text-to-speech), "image_generator" or "audio_generator" (the media:
	// block). They are served by different endpoints, so an alias
	// used where another kind is needed fails at the first call with whatever
	// the provider says about it; tagged, it fails config load naming the alias
	// and the place. It is a check on where the alias may be written, never a
	// routing input.
	Kind string `yaml:"kind"`

	// License marks the model's weights: "" (not stated), "commercial" or
	// "noncommercial" (e.g. CC BY-NC speech voices). Informational: nothing
	// refuses a noncommercial model; a speech voice using one adds a load
	// warning, and the Settings panel can read it to warn.
	License string `yaml:"license"`

	// Stored marks an alias set while the service runs (RFC IU), and Was is the
	// operator's alias of the same name that it stands in front of, if any. A
	// stored alias has its meaning only where it is named alone: beside an
	// explicit provider the name keeps the meaning it has without it. Otherwise
	// an alias named like a model would turn every {provider, that model} pair,
	// an agent's pin included, into another model of that provider.
	Stored bool      `yaml:"-" json:"-"`
	Was    *ModelRef `yaml:"-" json:"-"`
}

// BesideProvider is what the alias means next to an explicit provider; ok is
// false when the name is then a model's own.
func (r ModelRef) BesideProvider() (ref ModelRef, ok bool) {
	if !r.Stored {
		return r, true
	}
	if r.Was == nil {
		return ModelRef{}, false
	}
	return *r.Was, true
}

// The values ModelRef.License accepts besides "".
const (
	ModelLicenseCommercial    = "commercial"
	ModelLicenseNoncommercial = "noncommercial"
)

// The kinds a models: alias may declare.
const (
	ModelKindChat     = "chat"
	ModelKindDecision = "decision"
	ModelKindEmbedder = "embedder"
	// ModelKindTranscriber is a speech-to-text model (transcription.stt.model).
	// It is not a lane kind (see modelKinds). A File tool's speech-to-text calls
	// are made one at a time per call, and a provider lane does not count them.
	ModelKindTranscriber = "transcriber"
	// ModelKindSynthesizer is a text-to-speech model (speech.voices.*.model).
	// Not a lane kind either, for the same reason: speech pieces are
	// synthesised one at a time per run.
	ModelKindSynthesizer = "synthesizer"
	// ModelKindImageGenerator is a model that makes pictures and
	// ModelKindAudioGenerator one that makes sounds or music
	// (media.profiles.*.model). Both are lane kinds: a call holds its engine
	// for tens of seconds.
	ModelKindImageGenerator = "image_generator"
	ModelKindAudioGenerator = "audio_generator"
)

// CheckModelKind refuses a models: alias TAGGED with a kind other than the one
// the place it is written in needs. A model that is not an alias is a literal
// name and is never checked, and neither is an untagged alias: aliases written
// before the tag existed must keep loading (see untaggedAliasAdvice).
func (c *Config) CheckModelKind(model, want string) error {
	return checkModelKind(c.Models, model, want)
}

func checkModelKind(models map[string]ModelRef, model, want string) error {
	ref, ok := models[model]
	if !ok || ref.Kind == "" || ref.Kind == want {
		return nil
	}
	return fmt.Errorf("models.%s is kind: %s, and a model of kind: %s is needed here", model, ref.Kind, want)
}

// untaggedAliasAdvice is the advisory for an untagged alias written where a
// decision or embedder model is needed: it loads, because it always did, but
// nothing stops the same alias being named as an agent's model. "" when model
// is a literal, is tagged, or the place takes a chat model (the normal case).
func (c *Config) untaggedAliasAdvice(place, model, want string) string {
	ref, ok := c.Models[model]
	if !ok || ref.Kind != "" || want == ModelKindChat {
		return ""
	}
	return fmt.Sprintf("%s uses models.%s, which declares no kind: add `kind: %s` to models.%s so it cannot be used as a chat model by mistake", place, model, want, model)
}

// requireModelKind is both halves for one place a service block names a model:
// the refusal, and the advisory appended to Warnings.
func (c *Config) requireModelKind(place, model, want string) error {
	if err := c.CheckModelKind(model, want); err != nil {
		return fmt.Errorf("%s: %w", place, err)
	}
	if w := c.untaggedAliasAdvice(place, model, want); w != "" {
		c.Warnings = append(c.Warnings, w)
	}
	return nil
}

// TierCandidate is one entry in a tier's ordered candidate list.
// The resolver walks tier candidates in declaration order, picking
// the first (provider, model) where the provider is reachable, the
// model is listed by the provider, and neither is currently marked
// stalled in the availability matrix.
//
// json: tags MUST be present + lowercase for the v0.9.x content_sha256
// — without them, encoding/json defaults to capitalized field names and
// the substrate's hash of a non-empty `models:` value diverges from the
// CLI's hash of the same source YAML. See internal/agents.TierCandidate
// for the parallel pin + sign_test.go's known-vector test.
type TierCandidate struct {
	Provider string `json:"provider" yaml:"provider"`
	Model    string `json:"model"    yaml:"model"`
}

// SearchProviderConfig is the per-provider settings block under
// `search_providers:` (RFC BB). Most providers need no settings (the key comes
// from the env var the driver names); SearXNG needs its self-hosted base_url.
type SearchProviderConfig struct {
	BaseURL string `json:"base_url,omitempty" yaml:"base_url"` // SearXNG only, e.g. http://searxng:8080
	// Defaults are this provider's default WebSearch options (RFC HK §3.7): a
	// call's own value wins per field. Validated at load against the driver,
	// so a default the provider cannot apply fails boot.
	Defaults *search.Defaults `json:"defaults,omitempty" yaml:"defaults"`
}

// ProviderConfig is one entry in the RFC BF `providers:` map — a config-declared
// LLM provider instance. The map key is the provider id agents reference in
// `provider:` (e.g. "anthropic", "ollama-local"); this struct says which driver
// serves it and how it is wired. The resolver constructs every enabled provider
// from these entries via the driver registry (providers.NewDriver); the embedded
// default-providers layer declares the built-ins.
//
// The json: tags mirror SearchProviderConfig's style so an admin JSON surface
// can serialize the block; the resolver ordering — not this shape — carries the
// substrate content_sha256 concerns.
type ProviderConfig struct {
	// Driver names the compiled-in driver that serves this provider (one of
	// providers.RegisteredDrivers() — anthropic/openai/gemini/ollama/deepseek/
	// mock/code-js). Required. The driver-name-against-registry cross-check is
	// deferred to P2 (config.go must not import internal/providers in P1).
	Driver string `json:"driver" yaml:"driver"`
	// Dialect selects the wire dialect when a driver speaks more than one; empty
	// = the driver's canonical default. Validated against the driver's dialect
	// set in P2 (registry-aware).
	Dialect string `json:"dialect,omitempty" yaml:"dialect,omitempty"`
	// BaseURL overrides the driver's default endpoint (self-hosted mirror, Vertex
	// Gemini, local Ollama, …). Empty = driver default.
	BaseURL string `json:"base_url,omitempty" yaml:"base_url,omitempty"`
	// APIKeyEnv is the env-var NAME (never the value) whose credential keys this
	// provider and can be overridden per-tenant (RFC AR). Empty = no operator
	// key; tenant credentials then resolve under the driver's vendor key name
	// (e.g. OPENAI_API_KEY) only while BaseURL is unset or the vendor's own API
	// host, and under none elsewhere, so a self-hosted endpoint is called with
	// no key (providers.DriverOptions.KeyEnvNameFor).
	APIKeyEnv string `json:"api_key_env,omitempty" yaml:"api_key_env,omitempty"`
	// MaxConcurrent caps the model CALLS in flight to this provider — the chat
	// lane's cap (see EffectiveLanes). A slot is held for one call, never for a
	// run. 0 = unbounded. Must be >= 0.
	MaxConcurrent int `json:"max_concurrent,omitempty" yaml:"max_concurrent,omitempty"`
	// MaxModelsInFlight is how many DIFFERENT models may compute on this
	// provider at once, across all lanes (some local hosts fail when several
	// do). 0 = unlimited. Must be >= 0.
	MaxModelsInFlight int `json:"max_models_in_flight,omitempty" yaml:"max_models_in_flight,omitempty"`
	// ModelsInFlightExemptKinds lists model kinds (any lane kind, see Lanes)
	// whose calls max_models_in_flight does not count and never holds back;
	// they are still capped by their own lane. For a host that runs a small
	// embedding model beside an LLM without trouble but fails with two LLMs
	// at once (measured: chat + embed passed, chat + decision did not), so
	// `[embedder]` keeps embeddings from waiting for the chat model. Only
	// with max_models_in_flight > 0.
	ModelsInFlightExemptKinds []string `json:"models_in_flight_exempt_kinds,omitempty" yaml:"models_in_flight_exempt_kinds,omitempty"`
	// ModelSwitchMaxWaitMS bounds how long a call for a waiting model can be
	// starved: after this long, newer calls on the in-flight model stop being
	// admitted so it can drain. 0 = the default; read it through
	// ModelSwitchMaxWaitMSOrDefault. Only meaningful with MaxModelsInFlight > 0.
	ModelSwitchMaxWaitMS int `json:"model_switch_max_wait_ms,omitempty" yaml:"model_switch_max_wait_ms,omitempty"`
	// Lanes caps model calls per model kind (the models: `kind` tag — chat /
	// decision / embedder / image_generator / audio_generator). Read them through
	// EffectiveLanes, which folds in the MaxConcurrent shorthand for the chat
	// lane.
	Lanes map[string]ProviderLane `json:"lanes,omitempty" yaml:"lanes,omitempty"`
	// Options carries driver-specific tuning (ollama num_ctx/num_gpu, code-js
	// code_root, …), passed opaquely to the driver factory. Unknown keys are
	// logged and ignored by the driver, never fatal.
	Options map[string]any `json:"options,omitempty" yaml:"options,omitempty"`
	// Capabilities is an optional operator override of the driver's advertised
	// Capabilities (a model behind an OpenAI-compatible base URL that DOES
	// support vision, say). Nil = advertise the driver defaults.
	Capabilities *CapabilityOverride `json:"capabilities,omitempty" yaml:"capabilities,omitempty"`
	// Auth authenticates the provider with AWS credentials instead of a key
	// (RFC EM): SigV4 request signing, or a short-term Bedrock key minted
	// from the credentials. Nil = today's api_key_env path. A provider has one
	// operator credential, so auth and api_key_env are exclusive.
	Auth *ProviderAuth `json:"auth,omitempty" yaml:"auth,omitempty"`
}

// ProviderAuth is a provider's `auth:` block. Credentials come from the
// standard AWS chain (env keys, web identity, profile, container endpoint,
// EC2 instance role); none is ever written in config.
type ProviderAuth struct {
	// Type is aws_sigv4 (sign every request; the default choice) or
	// aws_bedrock_token (mint a short-term Bedrock key and send it as the
	// driver's key, for a path that only forwards a key header).
	Type string `json:"type" yaml:"type"`
	// Region is the signing region. Required, and base_url's host must name
	// the same region: a mismatch is the most common SigV4 failure, and AWS's
	// answer to it does not say which side is wrong.
	Region string `json:"region" yaml:"region"`
	// Service is the SigV4 service name. Empty = from the Bedrock host
	// (bedrock-runtime -> bedrock, bedrock-mantle -> bedrock-mantle);
	// required for any other host.
	Service string `json:"service,omitempty" yaml:"service,omitempty"`
	// RoleARN, when set, is assumed on top of the chain's credentials (a
	// role in another account).
	RoleARN string `json:"role_arn,omitempty" yaml:"role_arn,omitempty"`
	// ExternalIDEnv names the env var holding the ExternalId for RoleARN.
	ExternalIDEnv string `json:"external_id_env,omitempty" yaml:"external_id_env,omitempty"`
	// SessionName is the role session name CloudTrail records. Default
	// "loomcycle".
	SessionName string `json:"session_name,omitempty" yaml:"session_name,omitempty"`
}

// Provider auth types (ProviderAuth.Type).
const (
	ProviderAuthSigV4        = "aws_sigv4"
	ProviderAuthBedrockToken = "aws_bedrock_token"
)

// awsSecretEnvNames are the env vars that carry loomcycle's own AWS secrets.
// While a provider authenticates with AWS credentials, no operator allowlist
// may hand them to a command an agent runs.
var awsSecretEnvNames = []string{"AWS_SECRET_ACCESS_KEY", "AWS_SESSION_TOKEN", "AWS_CONTAINER_AUTHORIZATION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK"}

var (
	roleARNPattern     = regexp.MustCompile(`^arn:aws(-cn|-us-gov|-iso|-iso-b)?:iam::[0-9]{12}:role/[\w+=,.@/-]{1,512}$`)
	sessionNamePattern = regexp.MustCompile(`^[\w+=,.@-]{2,64}$`)
)

// validateAuth checks a provider's auth block (RFC EM §3).
func (p ProviderConfig) validateAuth(id string) error {
	a := p.Auth
	if a == nil {
		return nil
	}
	field := "providers." + id + ".auth"
	switch a.Type {
	case ProviderAuthSigV4, ProviderAuthBedrockToken:
	case "":
		return fmt.Errorf("%s.type is required (%s or %s)", field, ProviderAuthSigV4, ProviderAuthBedrockToken)
	default:
		return fmt.Errorf("%s.type %q is not %s or %s", field, a.Type, ProviderAuthSigV4, ProviderAuthBedrockToken)
	}
	if p.APIKeyEnv != "" {
		return fmt.Errorf("providers.%s: auth and api_key_env cannot both be set (a provider has one operator credential)", id)
	}
	if p.Driver != "anthropic" && p.Driver != "openai" {
		return fmt.Errorf("%s is supported on the anthropic and openai drivers only, not %q", field, p.Driver)
	}
	u, err := url.Parse(p.BaseURL)
	if p.BaseURL == "" || err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("providers.%s: auth needs an https base_url (the Bedrock endpoint)", id)
	}
	if a.Region == "" {
		return fmt.Errorf("%s.region is required", field)
	}
	if !awsauth.HostHasRegion(p.BaseURL, a.Region) {
		return fmt.Errorf("%s.region %q does not match base_url host %q", field, a.Region, u.Hostname())
	}
	if a.Service == "" && awsauth.DefaultService(p.BaseURL) == "" {
		return fmt.Errorf("%s.service is required: %q is not a Bedrock host", field, u.Hostname())
	}
	if a.RoleARN != "" && !roleARNPattern.MatchString(a.RoleARN) {
		return fmt.Errorf("%s.role_arn %q is not an IAM role ARN", field, a.RoleARN)
	}
	if a.ExternalIDEnv != "" && a.RoleARN == "" {
		return fmt.Errorf("%s.external_id_env needs role_arn", field)
	}
	if a.SessionName != "" && !sessionNamePattern.MatchString(a.SessionName) {
		return fmt.Errorf("%s.session_name %q must be 2-64 characters of letters, digits and +=,.@_-", field, a.SessionName)
	}
	return nil
}

// ProviderLane is one model kind's queue on a provider: how many calls of that
// kind are in flight, and how the runs waiting for one take turns.
type ProviderLane struct {
	// MaxConcurrent caps the lane's in-flight calls. 0 = the lane is ungated,
	// and then none of the fields below may be set: they shape a queue that
	// would not exist.
	MaxConcurrent int `json:"max_concurrent,omitempty" yaml:"max_concurrent,omitempty"`
	// QuantumCalls is how many consecutive calls a RUN may make on the slot
	// reserved for it while other runs wait; after that it yields and queues
	// again. 0 = unlimited. Only matters with AffinityHoldMS > 0.
	QuantumCalls int `json:"quantum_calls,omitempty" yaml:"quantum_calls,omitempty"`
	// AffinityHoldMS is how long a slot stays reserved for the run that just
	// used it, so its next call lands on a warm prompt cache. 0 = no
	// reservation: a plain fair queue, call by call.
	AffinityHoldMS int `json:"affinity_hold_ms,omitempty" yaml:"affinity_hold_ms,omitempty"`
	// BackgroundShare is the least fraction of the lane's turns given to
	// background work (consolidation, reindexing) while both it and live runs
	// wait, in [0, 1). 0 = live runs always go first.
	BackgroundShare float64 `json:"background_share,omitempty" yaml:"background_share,omitempty"`
	// ModelCaps caps the calls in flight of one model inside the lane, keyed by
	// model name or `models:` alias (read the concrete names through
	// ResolveModelCaps). For a host that runs some models one request at a
	// time whatever its own parallelism says (Ollama: qwen35moe / qwen35
	// architectures) beside others that run several: a call to a model at its
	// cap waits in loomcycle's queue, not inside the host, and calls to other
	// models go past it. Each value is >= 1 and at most the lane's
	// max_concurrent (a cap that high would do nothing).
	ModelCaps map[string]int `json:"model_caps,omitempty" yaml:"model_caps,omitempty"`
}

// ResolveModelCaps returns a lane's model_caps keyed by the concrete model each
// key names on provider: a `models:` alias of that provider becomes its model
// (ConcreteModel), any other key is a model name already. Nil for none. Two
// keys naming one model, and an alias that names no model of this provider,
// are refused at load (validateLanes); were two to meet here anyway, the lower
// cap wins, so the result never depends on map order.
func ResolveModelCaps(models map[string]ModelRef, provider string, caps map[string]int) map[string]int {
	if len(caps) == 0 {
		return nil
	}
	c := &Config{Models: models}
	out := make(map[string]int, len(caps))
	for key, n := range caps {
		model := c.ConcreteModel(provider, key)
		if prev, ok := out[model]; ok && prev <= n {
			continue
		}
		out[model] = n
	}
	return out
}

// defaultModelSwitchMaxWaitMS is the model-switch wait when
// max_models_in_flight is set and model_switch_max_wait_ms is not.
const defaultModelSwitchMaxWaitMS = 30000

// modelKinds are the lane keys a provider may declare, in the order errors
// list them.
var modelKinds = []string{ModelKindChat, ModelKindDecision, ModelKindEmbedder, ModelKindImageGenerator, ModelKindAudioGenerator}

// EffectiveLanes returns the provider's gated lanes keyed by model kind, with
// the max_concurrent shorthand applied: it is the chat lane's cap when that
// lane sets none. A lane with no cap is ungated and is left out, so a provider
// with neither key returns an empty map.
func (p ProviderConfig) EffectiveLanes() map[string]ProviderLane {
	out := make(map[string]ProviderLane, len(p.Lanes)+1)
	for kind, lane := range p.Lanes {
		if lane.MaxConcurrent > 0 {
			out[kind] = lane
		}
	}
	if _, ok := out[ModelKindChat]; !ok && p.MaxConcurrent > 0 {
		chat := p.Lanes[ModelKindChat]
		chat.MaxConcurrent = p.MaxConcurrent
		out[ModelKindChat] = chat
	}
	return out
}

// ModelSwitchMaxWaitMSOrDefault returns how long a waiting model may be held
// off by newer calls on the in-flight one: the configured value, else 30000.
// 0 when max_models_in_flight is unset — nothing waits for a model switch.
func (p ProviderConfig) ModelSwitchMaxWaitMSOrDefault() int {
	if p.MaxModelsInFlight <= 0 {
		return 0
	}
	if p.ModelSwitchMaxWaitMS > 0 {
		return p.ModelSwitchMaxWaitMS
	}
	return defaultModelSwitchMaxWaitMS
}

// validateLanes checks the per-kind lane block and the two model-switch keys of
// providers.<id>. Lanes are walked in key order so the same config always
// reports the same error. models is the `models:` block, which a lane's
// model_caps keys may name.
func (p ProviderConfig) validateLanes(id string, models map[string]ModelRef) error {
	if p.MaxModelsInFlight < 0 {
		return fmt.Errorf("providers.%s: max_models_in_flight must be >= 0", id)
	}
	if p.ModelSwitchMaxWaitMS < 0 {
		return fmt.Errorf("providers.%s: model_switch_max_wait_ms must be >= 0", id)
	}
	if len(p.ModelsInFlightExemptKinds) > 0 && p.MaxModelsInFlight <= 0 {
		return fmt.Errorf("providers.%s: models_in_flight_exempt_kinds is set but max_models_in_flight is not, so there is no count to leave a kind out of", id)
	}
	for _, kind := range p.ModelsInFlightExemptKinds {
		if !slices.Contains(modelKinds, kind) {
			return fmt.Errorf("providers.%s: models_in_flight_exempt_kinds: unknown kind %q (want one of %v)", id, kind, modelKinds)
		}
	}
	kinds := make([]string, 0, len(p.Lanes))
	for kind := range p.Lanes {
		kinds = append(kinds, kind)
	}
	sort.Strings(kinds)
	for _, kind := range kinds {
		lane := p.Lanes[kind]
		place := fmt.Sprintf("providers.%s.lanes.%s", id, kind)
		if !slices.Contains(modelKinds, kind) {
			return fmt.Errorf("providers.%s: lanes: unknown lane %q (want one of %v)", id, kind, modelKinds)
		}
		if lane.MaxConcurrent < 0 {
			return fmt.Errorf("%s: max_concurrent must be >= 0", place)
		}
		if lane.QuantumCalls < 0 {
			return fmt.Errorf("%s: quantum_calls must be >= 0", place)
		}
		if lane.AffinityHoldMS < 0 {
			return fmt.Errorf("%s: affinity_hold_ms must be >= 0", place)
		}
		// Written as "not in range" so a NaN is refused too.
		if !(lane.BackgroundShare >= 0 && lane.BackgroundShare < 1) {
			return fmt.Errorf("%s: background_share must be >= 0 and < 1", place)
		}
		capped := lane.MaxConcurrent
		if kind == ModelKindChat {
			if lane.MaxConcurrent > 0 && p.MaxConcurrent > 0 && lane.MaxConcurrent != p.MaxConcurrent {
				return fmt.Errorf("providers.%s: max_concurrent (%d) and lanes.chat.max_concurrent (%d) both cap the chat lane and differ: set one of them",
					id, p.MaxConcurrent, lane.MaxConcurrent)
			}
			if capped == 0 {
				capped = p.MaxConcurrent
			}
		}
		if capped == 0 {
			for _, f := range []struct {
				key string
				set bool
			}{
				{"quantum_calls", lane.QuantumCalls != 0},
				{"affinity_hold_ms", lane.AffinityHoldMS != 0},
				{"background_share", lane.BackgroundShare != 0},
				{"model_caps", len(lane.ModelCaps) != 0},
			} {
				if f.set {
					return fmt.Errorf("%s: %s is set but the lane has no max_concurrent, so the lane is ungated and %s would do nothing", place, f.key, f.key)
				}
			}
		}
		if err := validateModelCaps(place, id, capped, lane.ModelCaps, models); err != nil {
			return err
		}
	}
	return nil
}

// validateModelCaps checks one lane's model_caps against the lane's cap and
// the `models:` aliases its keys may name. Keys are walked in order so the same
// config always reports the same error.
func validateModelCaps(place, provider string, laneCap int, caps map[string]int, models map[string]ModelRef) error {
	keys := make([]string, 0, len(caps))
	for k := range caps {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	named := make(map[string]string, len(keys)) // concrete model -> the key naming it
	for _, key := range keys {
		n := caps[key]
		if strings.TrimSpace(key) == "" {
			return fmt.Errorf("%s: model_caps: a key is empty; name a model or a models: alias", place)
		}
		if n < 1 {
			return fmt.Errorf("%s: model_caps.%s must be >= 1", place, key)
		}
		if n > laneCap {
			return fmt.Errorf("%s: model_caps.%s (%d) is above the lane's max_concurrent (%d), so it would do nothing", place, key, n, laneCap)
		}
		// An alias that names no single model of this provider would leave a
		// cap no call is ever matched against: refuse it rather than ignore it.
		if ref, ok := models[key]; ok {
			if ref.ModelPattern != "" {
				return fmt.Errorf("%s: model_caps.%s is a model_pattern alias, which names no single model; cap the model it resolves to", place, key)
			}
			if ref.Provider != "" && ref.Provider != provider {
				return fmt.Errorf("%s: model_caps.%s is an alias of provider %q, not %q, so no call in this lane is to it", place, key, ref.Provider, provider)
			}
		}
		model := (&Config{Models: models}).ConcreteModel(provider, key)
		if other, ok := named[model]; ok {
			return fmt.Errorf("%s: model_caps.%s and model_caps.%s both name model %q: set one of them", place, other, key, model)
		}
		named[model] = key
	}
	return nil
}

// CapabilityOverride is the operator-facing override of a driver's advertised
// providers.Capabilities (RFC BF), under a `providers:` entry's `capabilities:`
// block. Every field is a pointer so "unset" (nil) is distinct from "false"/"0":
// an override that only flips one capability must not silently zero the rest.
// The nil-safe overlay lives on the providers side (providers.CapabilityPatch);
// cmd/loomcycle translates this → that at the composition root.
type CapabilityOverride struct {
	SupportsThinking  *bool `json:"supports_thinking,omitempty" yaml:"supports_thinking,omitempty"`
	SupportsVision    *bool `json:"supports_vision,omitempty" yaml:"supports_vision,omitempty"`
	SupportsEffort    *bool `json:"supports_effort,omitempty" yaml:"supports_effort,omitempty"`
	NativePromptCache *bool `json:"native_prompt_cache,omitempty" yaml:"native_prompt_cache,omitempty"`
	ParallelToolCalls *bool `json:"parallel_tool_calls,omitempty" yaml:"parallel_tool_calls,omitempty"`
	MaxContextTokens  *int  `json:"max_context_tokens,omitempty" yaml:"max_context_tokens,omitempty"`
}

// SearchHostKey returns the operator host API key for a search-provider id
// (from the env), or "" for a keyless (searxng) or unknown provider. The single
// place the id → env-field mapping lives; the WebSearch tool wiring reads it.
func (c *Config) SearchHostKey(id string) string {
	switch id {
	case "brave":
		return c.Env.BraveAPIKey
	case "serper":
		return c.Env.SerperAPIKey
	case "exa":
		return c.Env.ExaAPIKey
	case "tavily":
		return c.Env.TavilyAPIKey
	}
	return ""
}

// UnmarshalYAML lets a `tools:` entry carry that tool's hooks — `{name:
// WebFetch, hooks: {pre: [...], post: [...]}}` beside plain names. The entry
// becomes its name in Tools and its hooks in ToolHooks, so every reader of
// Tools keeps seeing names.
func (a *AgentDef) UnmarshalYAML(n *yaml.Node) error {
	type plain AgentDef
	var toolHooks hooks.ToolHooks
	if n.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(n.Content); i += 2 {
			if n.Content[i].Value != "tools" || n.Content[i+1].Kind != yaml.SequenceNode {
				continue
			}
			seq := n.Content[i+1]
			for j, item := range seq.Content {
				if item.Kind != yaml.MappingNode {
					continue
				}
				var entry struct {
					Name  string           `yaml:"name"`
					Hooks hooks.EventHooks `yaml:"hooks"`
				}
				if err := item.Decode(&entry); err != nil {
					return fmt.Errorf("tools[%d]: %w", j, err)
				}
				if entry.Name == "" {
					return fmt.Errorf("tools[%d]: a tool entry with hooks needs a name", j)
				}
				if toolHooks == nil {
					toolHooks = hooks.ToolHooks{}
				}
				toolHooks[entry.Name] = mergeEventHooks(toolHooks[entry.Name], entry.Hooks)
				seq.Content[j] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: entry.Name}
			}
		}
	}
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*a = AgentDef(p)
	for name, ev := range toolHooks {
		if a.ToolHooks == nil {
			a.ToolHooks = hooks.ToolHooks{}
		}
		a.ToolHooks[name] = mergeEventHooks(a.ToolHooks[name], ev)
	}
	return nil
}

// ValidateAgentHooks checks an agent's hooks: known events, tool events only
// under a tool, well-formed entries, and each tool's hooks on a tool the agent
// has — a hook on a tool it cannot call would never fire, and a gate that
// never fires is a gate someone believes is there.
func ValidateAgentHooks(a AgentDef) error {
	if err := a.Hooks.Validate(""); err != nil {
		return err
	}
	if err := a.ToolHooks.Validate(); err != nil {
		return err
	}
	// EffectiveTools: a resolution-time default (Calc) is a tool the agent has
	// though its list does not name it.
	held := EffectiveTools(a.Tools)
	for tool := range a.ToolHooks {
		found := false
		for _, t := range held {
			if t == tool {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("tool_hooks: %s is not in the agent's tools", tool)
		}
	}
	return nil
}

// mergeEventHooks appends b's entries after a's, per event.
func mergeEventHooks(a, b hooks.EventHooks) hooks.EventHooks {
	if len(b) == 0 {
		return a
	}
	if a == nil {
		a = hooks.EventHooks{}
	}
	for phase, entries := range b {
		a[phase] = append(a[phase], entries...)
	}
	return a
}

// UnmarshalYAML accepts a tier candidate written EITHER as a mapping
// ({provider: X, model: Y}) or as a bare scalar string. A bare string is
// taken as the model with an empty provider — the natural way to name a
// models: alias (the alias supplies the provider) without repeating the
// pair, e.g. `- local-qwen`. Without this, a bare scalar fails to unmarshal
// into the struct ("cannot unmarshal !!str into config.TierCandidate"), which
// surprised an operator authoring an all-aliases tier list. Only the YAML
// INPUT shape is affected — the struct still marshals to the same JSON
// object, so content_sha256 (see the json: tags above) is unchanged.
func (tc *TierCandidate) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		tc.Provider = ""
		tc.Model = value.Value
		return nil
	}
	// Mapping form: decode via an alias type so we don't recurse into this
	// method.
	type rawTierCandidate TierCandidate
	var raw rawTierCandidate
	if err := value.Decode(&raw); err != nil {
		return err
	}
	*tc = TierCandidate(raw)
	return nil
}

// UserTier is one named user-facing-tier policy. Operators define
// these in the top-level `user_tiers:` map; clients reference them by
// name via the `user_tier` field on POST /v1/runs. See Config.UserTiers
// for the precedence semantics.
//
// The "default" tier is required (validated at config-load) and covers
// requests that don't carry user_tier in the body — preserves v0.7.x
// behaviour for clients that haven't been bumped to the new wire field.
type UserTier struct {
	// ProviderPriority is the order the resolver walks for runs
	// carrying this user_tier (overlays the library-wide
	// ProviderPriority). Per-agent `providers:` overrides still apply
	// on top — when both are set, the agent's order wins WITHIN the
	// intersection of (agent.Providers, user_tier.ProviderPriority).
	// Empty intersection → resolver refuses with a typed error so the
	// client can render "agent not available for your tier".
	ProviderPriority []string `yaml:"provider_priority"`

	// Tiers is the per-task-tier (low/middle/high) candidate map for
	// this user_tier, overlaying the library-wide Tiers. Same per-
	// agent override semantics: agent.Models[tier] takes precedence
	// when set; otherwise this map; otherwise library.Tiers[tier].
	Tiers map[string][]TierCandidate `yaml:"tiers"`

	// FallbackOnError selects the v0.8.2 PR 2 runtime behaviour when
	// a provider call returns a retryable error (429, 5xx, network
	// timeout, stream-idle deadline). When true, the resolver re-
	// picks the next provider in the candidate list and the loop
	// continues with the new provider (subject to MaxFallbackAttempts).
	// When false, the error propagates to the client — the cost-cap
	// semantic for free tiers, where cascading would defeat the
	// budget guarantee.
	//
	// There is no default: an omitted key is false, on the "default" tier
	// too. A config with no user_tiers block has no mid-run fallback at all
	// (fallbackForRun finds no overlay to read the flag from).
	FallbackOnError bool `yaml:"fallback_on_error"`

	// MaxFallbackAttempts caps cumulative provider switches per run.
	// A run that hits Anthropic → DeepSeek → Gemini under fallback
	// would consume 3 attempts (the original + 2 fallbacks). Default
	// 3. PR 2 consumes this; PR 1 just plumbs it through. Zero falls
	// back to the default.
	MaxFallbackAttempts int `yaml:"max_fallback_attempts"`

	// RetryAttempts caps same-provider retries on retryable errors
	// (v0.12.9) before MarkRateLimited cools the matrix entry and
	// tryProviderFallback escalates to the next provider. Real
	// providers' 429s often clear within seconds (much shorter than
	// the 30s MarkRateLimited cooldown), so retrying the same
	// (provider, model) 1-3 times with exponential backoff often
	// recovers the run cheaper than escalating.
	//
	// 0 (default) preserves v0.12.x behaviour — the FIRST retryable
	// error invokes MarkRateLimited + fallback immediately. 1-3 is
	// the recommended range; backoff is 100ms / 300ms / 900ms so
	// even three attempts add at most 1.3s before fallback engages.
	// Capped internally at 5 to avoid pathological retry storms.
	//
	// Applies to BOTH the Call() error path (driver refused the
	// stream) and the in-stream EventError path (driver opened the
	// stream then surfaced an error mid-flight). Distinct from
	// MaxFallbackAttempts: retries stay on the same (provider,
	// model); fallbacks switch.
	RetryAttempts int `yaml:"retry_attempts"`

	// RateLimitCooldownMs overrides the resolver's hardcoded
	// 30-second MarkRateLimited cooldown per user_tier. The
	// resolver flips a (provider, model) entry to "unavailable"
	// for this many milliseconds after a 429 — Resolve() refuses
	// to pick the pair during the window, letting tryProviderFallback
	// engage cleanly without waiting on the periodic probe.
	//
	// Why per-tier: real providers' Retry-After windows vary widely.
	// Anthropic burst limits clear in 1-10s; Voyage AI per-minute
	// caps may take 30-60s; some self-hosted providers recover
	// instantly. A single hardcoded value (30s) is conservative for
	// some providers and wasteful for others. Operators tune per
	// the tier's actual fleet.
	//
	// 0 (default) keeps the v0.12.x behaviour — 30s default applied
	// inside the resolver. Values in [1_000, 600_000] (1 s to 10
	// min) accepted; positive out-of-range values silently clamp to
	// that window when the resolver overlay is built (see
	// clampRateLimitCooldownMs in internal/api/http/server.go — the
	// single source of truth for the bound), and a negative value is
	// rejected at config-load by validate(). Sub-second cooldowns would
	// defeat the purpose (the cascade would re-fire on the next call);
	// >10 min becomes meaningless because the periodic probe (default
	// 15 min) clears the matrix before the cooldown expires anyway.
	RateLimitCooldownMs int `yaml:"rate_limit_cooldown_ms"`
}

// AgentDef is one agent the API can address by name.
type AgentDef struct {
	// OperatorAuthored reports whether an OPERATOR wrote this definition —
	// their yaml, or an off-run call under an operator token — rather than an
	// agent writing it at runtime. Resolved, never authored: `json:"-"` and no
	// yaml tag, so it is neither persisted nor hashed nor settable from a
	// definition body. lookup sets it from the source it resolved the agent
	// from; a static cfg.Agents entry is operator-authored by construction,
	// because it IS the operator's yaml.
	//
	// It gates only the WIDENED prompt-expansion families, never the ones that
	// already existed — gating those would strip expansion from every
	// agent-authored def the moment the migration ran, and a guard that breaks
	// working defs on upgrade is an outage, not a guard.
	OperatorAuthored bool `json:"-" yaml:"-"`

	// OwnerTenant is the tenant that owns this definition ("" for the operator's
	// yaml or a shared definition). Resolved like OperatorAuthored, never
	// authored. The agent's HookDef references resolve here, not in the run's
	// tenant, so a tenant cannot replace an operator's hook by naming its own
	// HookDef the same.
	OwnerTenant string `json:"-" yaml:"-"`

	// DefID is the agent_defs row (the AgentDef version) this definition was
	// read from, or "" for the operator's yaml and a registered agent, which
	// have no versions. Resolved like OwnerTenant, never authored. A run records
	// it at start so a resume continues on this version, not on whatever
	// version the name resolves to by then.
	DefID string `json:"-" yaml:"-"`

	// RegisteredSHA256 is a digest of the dynamic_agents row (a registered
	// agent) this definition was read from, or "" for any other source.
	// Registered agents have no versions — re-registering a name rewrites its
	// row in place — so a run records this at start, and a resume refuses a
	// row that changed since. Resolved like DefID, never authored.
	RegisteredSHA256 string `json:"-" yaml:"-"`

	// Static reports that this definition was read from the operator's static
	// configuration (cfg.Agents: yaml, presets, bundles), which a registered
	// agent or an AgentDef of the same name can shadow. A run records it at
	// start so a resume reads the static definition again instead of whatever
	// the name resolves to by then. Resolved like DefID, never authored.
	Static bool `json:"-" yaml:"-"`

	// TeamDefID is the team_defs row (the TeamDef version) this definition was
	// read from when it is one of a team's OWN agents, declared inside that
	// team's definition; "" for every other agent. Such an agent has no row of
	// its own and resolves only inside a walk of its team. A run records it at
	// start so a resume reads the agent from the same team version. Resolved
	// like DefID, never authored.
	TeamDefID string `json:"-" yaml:"-"`

	Provider string `yaml:"provider"` // optional override of Defaults
	Model    string `yaml:"model"`    // alias or full model ID
	// Code is the inline code-js orchestrator source (RFC J). When set
	// and Provider is "code-js", the provider executes this body instead
	// of reading agent_code/<name>/index.js — the symmetry that lets a
	// code agent be ingested via AgentDef / yaml with no host filesystem
	// bind (containers, pure-cloud). Empty = fall back to the filesystem.
	Code string `yaml:"code"`
	// SystemPrompt is the agent's system prompt as an inline YAML
	// string. Mutually exclusive with SystemPromptFile.
	SystemPrompt string `yaml:"system_prompt"`
	// SystemPromptBase is the pre-skill-bake SystemPrompt as it was
	// at config-load (before resolveSkills appended any skill
	// bodies). v0.8.22 SkillDef per-run resolution rebuilds the
	// effective SystemPrompt from this base + each skill's
	// DB-active-or-static body. Not yaml-driven; set by
	// resolveSkills.
	SystemPromptBase string `yaml:"-"`
	// SystemPromptFile points at a file whose contents become
	// SystemPrompt. Resolved relative to the YAML config file's
	// directory (so "agents/qa.md" works regardless of cwd). Useful
	// for prompts that don't fit inline — long .md files with
	// frontmatter, etc. The frontmatter is loaded verbatim; if you
	// want to strip it, use SystemPrompt + a preprocessor.
	SystemPromptFile string `yaml:"system_prompt_file"`
	// Tools is the agent's tool allowlist: exact names and trailing-* globs.
	// An entry "-Name" instead removes a tool the runtime adds by default
	// (DefaultTools); read it only through SplitTools.
	Tools []string `yaml:"tools"`
	// Skills lists skill names (each = a subdirectory under
	// LOOMCYCLE_SKILLS_ROOT containing SKILL.md) whose bodies are
	// concatenated onto SystemPrompt at config-load. Approach A in
	// doc-internal/skills-design.md: static bundling lets the skill
	// body land inside the cacheable system block, paying the
	// cache-write cost once per 5-min TTL.
	//
	// SECURITY: each named skill's allowed-tools frontmatter must be a
	// SUBSET of this agent's Tools. resolveSkills enforces this
	// at config-load — a skill may only narrow, never widen, the tool
	// set the operator granted to the agent.
	Skills []string `yaml:"skills"`

	// MaxTokens caps per-iteration assistant output. Zero = use the
	// provider driver's default (4096 in anthropic, far below
	// haiku-4-5's 64k ceiling). Set explicitly for agents that emit
	// large structured output (verdict JSON for big batches, long
	// rewrites): without it, output truncates mid-response and the
	// caller's parser fails. Recommended values: 8192 for general
	// use, 16384+ for batch scoring agents.
	MaxTokens int `yaml:"max_tokens"`

	// MaxContextTokens sets the context WINDOW this agent uses (RFC CJ) —
	// distinct from MaxTokens, which is the OUTPUT cap. 0 = unset → today's
	// behavior exactly. Local (Ollama): sent as options.num_ctx, sizing the real
	// KV-cache window (Ollama caps it at the model's trained context). Cloud: the
	// window is fixed by the model, so this caps the agent's EFFECTIVE/advertised
	// window — a compaction budget clamped to the model's maximum (it can only
	// LOWER, never enlarge). Behaviour-bearing (a smaller window truncates the
	// prompt → different output), so content-identifying like sampling; omitempty
	// keeps every pre-feature agent row byte-stable in content_sha256.
	MaxContextTokens int `yaml:"max_context_tokens,omitempty"`

	// MaxIterations caps the agent loop at this many provider calls
	// before terminating with stop_reason="max_iterations". Zero =
	// use the loop default (16). Set higher for discovery-style
	// agents whose workflow is intrinsically iterative
	// (search → enumerate → fetch → score across many tool calls).
	// The default 16 is fine for tightly-scoped agents (ats-filter,
	// qa-agent, cv-adapter) but too low for job-searcher /
	// employer-profiler / job-site-searcher which observed
	// max_iterations stop_reason in production at the 16-cap
	// (2026-05-21).
	MaxIterations int `yaml:"max_iterations"`

	// UnboundedIterations lifts the MaxIterations soft-cap for an LLM agent
	// (the 1<<20 hard backstop in the loop still applies as a runaway guard).
	// Cancel is the stop, and LLM runs have no wall-clock timeout — use this
	// for interactive / terminal-driven agents whose turn count is
	// operator-driven, not bounded by a fixed task. Code-js agents are
	// already exempt via their provider Capabilities().UnboundedIterations;
	// this is the LLM-side opt-in.
	UnboundedIterations bool `yaml:"unbounded_iterations"`

	// MaxConcurrentChildren caps how many sub-agents this agent may
	// spawn in parallel via Agent.parallel_spawn (v0.11.8+). Zero =
	// use the runtime default (4 — see builtin.DefaultMaxConcurrentChildren).
	// Sequential Agent.spawn calls are unaffected; the cap only
	// applies to a single parallel_spawn op's `spawns` array. Set
	// higher for orchestrator agents whose workflow legitimately
	// fans out to many specialists at once; keep at default for
	// linear-pipeline agents that don't need parallelism.
	MaxConcurrentChildren int `yaml:"max_concurrent_children"`

	// RunTimeoutSeconds is the per-agent wall-clock budget for a code-js
	// agent (RFC J), overriding the global LOOMCYCLE_CODE_AGENTS_RUN_TIMEOUT_
	// SECONDS. 0 = use the global. A fan-out orchestrator's budget includes
	// the time it spends blocked in Agent.parallel_spawn awaiting LLM
	// children, so the CPU-oriented global default (120s) is structurally too
	// low for one — set this on the orchestrator agent rather than raising the
	// global for every code agent. Ignored by LLM agents. A /v1/runs request
	// may override this per-call (per-run > per-agent > global).
	RunTimeoutSeconds int `yaml:"run_timeout_seconds"`

	// Tier is the model-tier the resolver should pick from when
	// the agent doesn't declare an explicit Provider+Model pin.
	// One of "low" / "middle" / "high". Empty = no tier-based
	// resolution; the agent must use the explicit pin path.
	// Mutually exclusive with the explicit Provider+Model pin —
	// validation rejects setting both.
	Tier string `yaml:"tier"`

	// Effort is the reasoning-effort hint passed to the resolved
	// model where supported. One of "low" / "medium" / "high" or
	// empty (= no hint, driver default). Anthropic maps this to
	// thinking.budget_tokens; OpenAI to reasoning_effort; DeepSeek
	// V4 to its thinking-mode toggle. Silently ignored on models
	// without a reasoning surface (haiku-4-5, gpt-5.4-mini, etc.).
	// Real per-driver translation lands in PR 3 of the resolve-
	// matrix series; PR 1 plumbs the field through unchanged.
	Effort string `yaml:"effort"`

	// Routing is how the agent's provider and model are chosen at run start
	// (RFC EI P4): `queue_aware` passes over a candidate whose provider is busy
	// enough that the first call would wait past `switch_after_ms`. nil =
	// today's choice exactly. Content-identifying, like Sampling.
	Routing *AgentRouting `yaml:"routing,omitempty"`

	// Sampling tunes the per-agent LLM sampling parameters (temperature,
	// top_p, …). nil = use the provider/model defaults. Per-run callers can
	// override individual fields via the /v1/runs `sampling` block (per-run
	// wins per-field; see MergeSampling). Each driver maps the params it
	// supports and drops the rest (the same translate-or-drop contract as
	// Effort). Pointer so a no-sampling agent stays byte-identical pre-feature.
	Sampling *Sampling `yaml:"sampling,omitempty"`

	// ToolChoice constrains whether and which tool the model must call, and
	// for how many calls (RFC DI). nil = the provider's own default (auto).
	// A per-run tool_choice REPLACES it whole: its fields depend on each
	// other, so a per-field merge could pair one layer's mode with another's
	// tool name. Content-identifying, like Sampling.
	ToolChoice *ToolChoice `yaml:"tool_choice,omitempty"`

	// OutputFormat constrains the model's final answer to a JSON schema
	// (RFC DI) — structured output, the portable replacement for assistant
	// prefill. nil = free text. A per-run output_format REPLACES it whole.
	// Content-identifying, like Sampling.
	OutputFormat *OutputFormat `yaml:"output_format,omitempty"`

	// Compaction is the per-agent context-compaction block (yaml/JSON
	// `compaction:`). Controls keep-last-N / keep-first, the auto-compact
	// trigger, the summary target size, and an optional cheaper summary model.
	// nil = compaction disabled (auto) with defaults applied where a manual
	// compact runs. Inherited down the spawn tree (parent-set fields win; a
	// child def fills gaps), overridable per-spawn via the Agent tool.
	Compaction *Compaction `yaml:"compaction,omitempty"`

	// Context is the per-agent layered-context / retention block (yaml/JSON
	// `context:`, RFC CR). Selects the feed-side distillation strategy —
	// `mode: append` (default, byte-identical) or `mode: recap` (L1 reasoning
	// distillation). nil = append. Inherited down the spawn tree (parent-set
	// fields win; a child def fills gaps), overridable per-spawn via the Agent
	// tool — the same precedence as Compaction.
	Context *Context `yaml:"context,omitempty"`

	// Transcription is the per-agent `transcription:` block: whether the agent
	// opts in to OCR (default never — it spends tokens per page), whether it may
	// transcribe speech (default on when the operator configured an engine), and
	// per-run caps that may only LOWER the operator's (a higher one is refused at
	// load and at AgentDef create/fork). Merged per field like Compaction.
	// Content-identifying. Not per-run overridable: that would be a run-request
	// field on every transport.
	Transcription *AgentTranscription `yaml:"transcription,omitempty"`

	// Speech is the per-agent `speech:` block: whether the agent may speak
	// (default yes when the operator configured an engine) and a per-run
	// character cap that may only LOWER the operator's (a higher one is refused
	// at load and at AgentDef create/fork). Merged per field like Compaction.
	// Content-identifying. Not per-run overridable, like Transcription.
	Speech *AgentSpeech `yaml:"speech,omitempty"`

	// Media is the per-agent `media:` block: which of the operator's media
	// profiles the agent may use, its defaults among them, and lower caps
	// (AgentMedia). nil narrows nothing. An override replaces it whole.
	// Content-identifying. Not per-run overridable, like Decision.
	Media *AgentMedia `yaml:"media,omitempty"`

	// Telemetry is the per-agent `telemetry:` block (RFC GG P3):
	// `content_capture: never` keeps the agent's runs' content off every span
	// whatever its tenant's capture policy. It only ever takes capture away.
	// Content-identifying. Not per-run overridable: no run-request field
	// carries it (a run could only narrow it, and none needs to yet).
	Telemetry *AgentTelemetry `yaml:"telemetry,omitempty"`

	// HistoryPreload is the per-agent `history_preload:` block (RFC HE F3):
	// present (even empty) means the first run of a NEW top-level session
	// starts with the same user's latest chats with this agent, and the
	// session is recapped when a top-level run of it ends. Merged per field.
	// Content-identifying. A run may only switch it off.
	HistoryPreload *HistoryPreload `yaml:"history_preload,omitempty"`

	// PromptCache is the per-agent `prompt_cache:` block (RFC IL §3.5): whether
	// the provider is asked to cache the conversation as well as the system
	// prompt, and for how long. nil = conversation auto, ttl 5m. Merged per
	// field. Not content-identifying: it changes cost, not output (RFC IL Q7).
	PromptCache *PromptCache `yaml:"prompt_cache,omitempty"`

	// Suggestions is the per-agent `suggestions:` block (RFC IS §4.1): whether
	// a parked interactive run predicts the operator's next message. nil = off.
	// Merged per field. Not content-identifying: it adds a call after a turn,
	// it does not change the turn.
	Suggestions *Suggestions `yaml:"suggestions,omitempty"`

	// Volumes is the RFC AH Phase 1 filesystem-volume binding list — the
	// names of top-level `volumes:` entries the agent's file/exec tools
	// (Read/Write/Edit/Glob/Grep/NotebookEdit) may resolve paths
	// against. Validated at config-load to reference declared volumes
	// (mirrors how tools validates against registered tools). An
	// agent that declares NO volumes is implicitly bound to [default]
	// (backward-compatible). An agent that declares volumes is confined
	// to EXACTLY those — it does NOT implicitly also get `default`.
	// Sub-agents inherit a NARROW-ONLY intersection of (child-declared) ∩
	// (parent's active bindings); see server.runSubAgent.
	Volumes []string `yaml:"volumes"`

	// Providers is the per-agent override of the library
	// ProviderPriority for tier resolution. Full replacement
	// semantics: when set, the resolver uses this list verbatim
	// for this agent and ignores the library default. Has no
	// effect on agents using the explicit Provider+Model pin.
	Providers []string `yaml:"providers"`

	// SearchProviders is the per-agent web-search fallback list (RFC BB) —
	// the ordered providers the WebSearch tool tries. Empty = the library
	// SearchPriority default. Full replacement, like Providers. Every entry
	// must be an enabled top-level SearchProviders key. Content-identifying
	// (kept in content_sha256, like Providers — it changes behaviour).
	SearchProviders []string `yaml:"search_providers"`

	// Models is the per-agent override of the library Tiers map
	// (per-tier candidate lists). Same semantics as the library
	// version: keyed by tier name (low/middle/high), each value is
	// an ordered candidate list. Full replacement — when set for a
	// given tier, the resolver uses this list verbatim and ignores
	// the library tier definition. Useful for narrowing an agent
	// to a specific subset of providers (e.g. CV generator that
	// must stay on Anthropic for sensitive paths).
	Models map[string][]TierCandidate `yaml:"models"`

	// MemoryScopes is the Memory tool scope allowlist. Accepts
	// "agent", "user", "run" and "tenant".
	//
	// UNSET IS NO LONGER DENY. It used to be: an agent holding Memory with no
	// memory_scopes had every call refused, and nothing said so until the model
	// tried. An unset gate now resolves to what the caller already OWNS — `user`,
	// plus `tenant` for a non-isolated member — via tools.EffectiveMemoryScopes.
	// A declared list is still authoritative and is never widened.
	//
	// To grant nothing, say so: `memory_scopes: ["-*"]`. An empty list cannot
	// mean that, because the substrate's agent shape tags this `omitempty` and a
	// stored `[]` reads back indistinguishable from never having been set.
	//
	// The default is applied at POLICY-RESOLUTION time, never written here: this
	// field is content-identifying, so materialising a default would change
	// content_sha256 and fork every agent that never set it.
	MemoryScopes []string `yaml:"memory_scopes"`

	// MemoryQuotaBytes overrides the global per-(scope, scope_id)
	// byte cap (LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES) for this agent.
	// 0 = use the global default. Set higher for agents that
	// legitimately maintain large state (cv-adapter); set lower for
	// noisy agents you want to keep on a tight leash.
	MemoryQuotaBytes int `yaml:"memory_quota_bytes"`

	// SqlScopes is the RFC AA SQL Memory ACL — the closed set of
	// per-scope sqlite databases the agent may run sql_query / sql_exec
	// against. Closed enum {agent, user, run}.
	//
	// UNSET IS NO LONGER DENY: it resolves to ["user"] — the caller's own
	// database — via tools.EffectiveSqlScopes. Not "agent", which is durable and
	// shared across every run of the agent; not "tenant", because a tenant
	// Document write needs the grant on BOTH this and memory_scopes and half a
	// capability fails more confusingly than none. To grant nothing:
	// `sql_scopes: ["-*"]`. Resolved at policy time; this field is
	// content-identifying and a materialised default would fork every agent.
	//
	//   - "agent" → this agent's durable DB (tenant-keyed, cross-run)
	//   - "user"  → this end-user's durable DB (tenant-keyed, cross-agent)
	//   - "run"   → an ephemeral DB dropped when the top-level run ends
	//
	// Same trust posture as MemoryScopes: the model picks the scope, the
	// operator-resolved config decides which scopes exist at all.
	SqlScopes []string `yaml:"sql_scopes"`

	// SqlQuotaBytes overrides the global per-scope SQL DB byte cap
	// (LOOMCYCLE_SQLMEM_QUOTA_BYTES) for this agent. 0 = use the global
	// default. Checked before each write (approximate; see internal/sqlmem).
	SqlQuotaBytes int `yaml:"sql_quota_bytes"`

	// MemoryBackend names a memory_backends entry / MemoryBackendDef
	// this agent routes its Memory ops through. Empty = the
	// operator-default backend (in-process). RFC I MR-3b. The name is
	// operator-resolved (static yaml or substrate Def); it is NEVER
	// model-supplied — same trust posture as MemoryScopes.
	MemoryBackend string `yaml:"memory_backend"`

	// CoreBlocks is the RFC BL P1 core-memory-block attachment list. Each
	// block's value lives at the reserved Memory key `core/<label>` in the
	// block's scope; the block is rendered into the system prompt via
	// {{memory:core_blocks}} (or implicitly appended). read_only blocks are
	// operator-authored — the agent's Memory writes to them are refused;
	// limit_bytes caps an agent write to a block (mirroring the quota refusal).
	// Empty = no core blocks. Behaviour-bearing, so content-identifying.
	CoreBlocks []CoreBlock `yaml:"core_blocks,omitempty"`

	// InheritCoreBlocks lets a SUB-agent additionally receive the parent run's
	// user/tenant-scope core blocks (agent-scope blocks never cross the spawn
	// boundary). Default false — a sub-agent sees only its OWN declared blocks.
	InheritCoreBlocks bool `yaml:"inherit_core_blocks"`

	// MemoryInjectMaxTokens caps the TOTAL {{memory:...}}-injected content
	// (chars/4 estimate) for this agent. 0 = the DefaultMemoryInjectMaxTokens
	// default (applied at use-time so 0 stays byte-stable in the content hash).
	MemoryInjectMaxTokens int `yaml:"memory_inject_max_tokens"`

	// InjectToolGuide opts the agent into automatic runtime-knowledge injection:
	// when set, prompt assembly implicitly appends the {{tool:Context.capabilities}}
	// and {{tool:Context.guide}} placeholders it does not already place, so the
	// agent's system prompt carries what the deployment supports and how to call
	// its own tools — without the operator hand-placing the refs. It exists because
	// small/local models under-attend to the tool schemas the loop already sends
	// and start "blind," making avoidable tool-call errors.
	//
	// Behaviour-bearing (it changes what the runtime injects into every run of this
	// def), so content-identifying — like memory_protocol/internal, and unlike the
	// *_def_scopes authority gates which are excluded from the hash. `omitempty` on
	// the false default keeps every existing agent row byte-stable.
	InjectToolGuide bool `yaml:"inject_tool_guide,omitempty"`

	// Internal marks the agent as loomcycle's own MAINTENANCE plumbing rather
	// than something a person talks to. A run of an internal agent still records
	// a session like any other, but that session is runtime bookkeeping, not a
	// conversation: it is excluded from memory consolidation and hidden from
	// History list/search by default.
	//
	// It exists because the consolidator was consolidating its own output. Each
	// pass spawns one `memory/extractor` child per chat, and each child's session
	// TRANSCRIPT CONTAINS the chat it was extracting — so on the next pass those
	// sessions became consolidation candidates themselves, and the pipeline
	// re-extracted nested copies of its own input. On the live store 7 of the
	// last 8 chats were extractor sessions, growing ~15 a pass, unbounded. The
	// consolidator already excluded ITSELF by name; one exclusion was never
	// enough, and a per-agent declaration means any future maintenance agent gets
	// the behaviour without a name hardcoded in a store call.
	//
	// Behaviour-bearing (it changes what the runtime does with every run of this
	// def), so content-identifying — unlike the *_def_scopes authority gates,
	// which are excluded from the hash. `omitempty` on the false default keeps
	// every existing agent row byte-stable.
	Internal bool `yaml:"internal"`

	// MemoryProtocol, when set, opts the agent into the memory-usage protocol
	// note (P1 seam — the note body lands with the entity/consolidation tiers).
	// Behaviour-bearing, so content-identifying.
	MemoryProtocol bool `yaml:"memory_protocol"`

	// MemoryConsolidation grants the agent the memory consolidation control ops
	// (the cursor/lease/watermark, pending-queue drain/ack, and supersede ops on
	// the Memory tool). Default-deny like every capability gate: without it those
	// ops refuse regardless of memory_scopes. Behaviour-bearing → content-
	// identifying (a fork that toggles it mints a distinct content_sha256).
	MemoryConsolidation bool `yaml:"memory_consolidation"`

	// RecallIncludeTurns makes `Memory op=recall` attach the conversation turn each
	// fact was distilled from, for THIS agent, without the model asking (RFC DF).
	//
	// OPERATOR-SET, and that is the entire point. The parameter exists on the tool
	// too, but a tool parameter is a decision the model makes — and measured across
	// three local models, they do not make it: handed the same prompt and tool,
	// deepseek issued 214 trace retrievals across 150 questions where qwen3.6 issued
	// 7 and an agentic-tuned ornith-1.5:35b issued 17. Instructing the model harder
	// is worse, not better: an imperative procedure took compliance to 100% and
	// accuracy to 0.0034 of 1.0.
	//
	// So an operator who wants the turns declares it once here, and the runtime sets
	// it on every recall that agent makes. Same trust posture as memory_scopes:
	// resolved operator-side, never model-supplied.
	RecallIncludeTurns bool `yaml:"recall_include_turns"`

	// RecallAttachTraces makes `Memory op=recall` also search the trace index with
	// the same query and return those turns as a separate block. Needs the trace
	// index enabled AND backfilled; an empty index yields zero turns silently, which
	// is why the response reports how many it found.
	RecallAttachTraces bool `yaml:"recall_attach_traces"`

	// MemoryRerank opts this agent's document searches into the listwise rerank
	// served by memory.reranker (see MemoryRerank). nil = off. Operator-set only:
	// no tool parameter and no per-run override. Content-identifying — it changes
	// what every search the agent makes returns.
	MemoryRerank *MemoryRerank `yaml:"memory_rerank,omitempty"`

	// MemoryUnits: false makes this agent's searches ignore Document derived search
	// units. nil (unset) uses them wherever an operator generated them — which is
	// only where an operator chose to. Content-identifying: it changes what every
	// document search returns. Operator-set only, like memory_rerank.
	MemoryUnits *bool `yaml:"memory_units,omitempty"`

	// Decision narrows which of the operator's decision models this agent's
	// Decision calls may name, and sets its default (see AgentDecision). nil =
	// the operator's list and default. Content-identifying: it decides which
	// model answers the agent's calls.
	Decision *AgentDecision `yaml:"decision,omitempty"`

	// Hooks are the agent's own hooks: the run events (agent_start, agent_stop,
	// …) and tool events that apply to every tool. Each entry is a HookDef name
	// ("gate", or "gate@3" pinned) or an inline webhook {name, url, fail_mode,
	// timeout_ms}. A run takes these verbatim; what a run adds never removes one.
	Hooks hooks.EventHooks `yaml:"hooks"`

	// ToolHooks are each tool's own pre / post / post_failure hooks in this
	// agent. Written in yaml as a `tools:` entry `{name: WebFetch, hooks: {...}}`
	// (or under tool_hooks); the tool's name also stays in Tools.
	ToolHooks hooks.ToolHooks `yaml:"tool_hooks"`

	// MemoryIndexMaxBytes is the soft size cap the memory protocol surfaces to
	// the agent for its /memory/index document — the agent is asked to keep the
	// index under it and move detail into /memory/topics/<slug>. 0 = the
	// DefaultMemoryIndexMaxBytes default (applied at use-time so 0 stays
	// byte-stable in the content hash). Only meaningful with memory_protocol.
	// Behaviour-bearing (feeds the injected protocol text), so content-identifying.
	MemoryIndexMaxBytes int `yaml:"memory_index_max_bytes"`

	// MemoryRoots controls provisioning of the operator-authored user-root
	// document that composes into {{memory:user_info}}. "" / "lazy" (default) =
	// render its template until the user saves one, and create nothing; "force" =
	// create it from the template on a run, if the user has none; "suppress" =
	// render a saved one only. Behaviour-bearing (changes whether the doc renders),
	// so content-identifying.
	MemoryRoots string `yaml:"memory_roots"`

	// Channels is the v0.8.4 Channel tool ACL for this agent —
	// per-side (publish / subscribe) allowlists naming channels the
	// agent may post to or read from. Entries may use a trailing
	// "/*" wildcard (`findings/*` matches `findings/alpha` but NOT
	// `findings`). Same trust model as Tools / MemoryScopes —
	// operator-yaml is the floor; the model can never enlarge its
	// own access. Sub-agents inherit the parent's ACL via ctx.
	Channels AgentChannelACL `yaml:"channels"`

	// AgentDefScopes is the v0.8.5 AgentDef tool capability gate.
	// Default-deny when empty. Mirrors MemoryScopes' shape — having
	// AgentDef in tools is necessary but not sufficient; this
	// list narrows which mutation paths the agent can take. Closed
	// set:
	//
	//   - "self"         → may fork/promote/retire its OWN name
	//                       (== tools.AgentName(ctx))
	//   - "named:<name>" → may operate on the specified single name
	//                       (multi-entry: "named:foo" + "named:bar")
	//   - "any"          → unrestricted (operator-blessed orchestrator
	//                       privilege)
	//
	// "any" is intentionally a single string ("any") rather than a
	// wildcard pattern so the model never authors mass-mutation
	// access via a templated string.
	AgentDefScopes []string `yaml:"agent_def_scopes"`

	// ScheduleDefScopes is the v1.x RFC E ScheduleDef tool capability
	// gate. Default-deny when empty. Same closed set as
	// AgentDefScopes: "self" / "named:<name>" / "any".
	// Lets operator-blessed orchestrators author + fork schedules at
	// runtime; arbitrary agents have no access.
	ScheduleDefScopes []string `yaml:"schedule_def_scopes"`

	// A2AServerCardDefScopes is the v1.x RFC G A2AServerCardDef tool
	// capability gate. Default-deny when empty. Same closed set as
	// ScheduleDefScopes: "self" / "named:<name>" / "any".
	A2AServerCardDefScopes []string `yaml:"a2a_server_card_def_scopes"`

	// A2AAgentDefScopes is the v1.x RFC G A2AAgentDef tool capability
	// gate. Default-deny when empty. Same closed set as
	// ScheduleDefScopes: "self" / "named:<name>" / "any".
	A2AAgentDefScopes []string `yaml:"a2a_agent_def_scopes"`

	// (WebhookDefScopes removed in the v0.16.0 QA pass — dead config, the
	// identical defect class #316 removed for MemoryBackendDefScopes: the
	// WebhookDef tool is operator-admin-only, kept out of the agent registry,
	// and its callers build the policy with a hardcoded Scopes:["any"], so a
	// per-agent webhook_def_scopes yaml field was parsed but never read. Per
	// CLAUDE.md "no backward-compat shims for unused code", deleted.)

	// SkillDefScopes is a REMOVED-field tombstone (RFC BA). The old
	// `skill_def_scopes` SkillDef capability gate (v0.8.22) is gone —
	// skill authoring is now governed by the unified `skills:` pattern
	// allowlist (see internal/skillmatch). This field exists ONLY so
	// config-load can DETECT a stale `skill_def_scopes:` key and reject
	// it with a migration error (validate()); it is never consumed at
	// runtime and is deliberately absent from merge/overlay/hash.
	SkillDefScopes []string `yaml:"skill_def_scopes"`

	// VolumeDefScopes is the RFC AH Phase 2a VolumeDef tool capability
	// gate. Default-deny when empty. No "self" (a volume has no agent
	// identity). Closed set:
	//
	//   - "named:<volume-name>" → may create/delete/purge the named
	//                             single volume (multi-entry)
	//   - "any"                 → unrestricted (operator-blessed
	//                             dynamic-ensemble launcher privilege)
	//
	// Gates create/delete/purge only; get/list are tenant-scoped reads
	// available to any bound agent (mirrors the other Def families'
	// read posture).
	VolumeDefScopes []string `yaml:"volume_def_scopes"`

	// DesignDefScopes is the DesignSystemDef tool's capability gate (RFC HM
	// Amendment 4 §A4.9): which stored FluidUI design systems of its tenant
	// the agent may write. Default-deny when empty. Closed set:
	//
	//   - "named:<design-name>" → may create/fork/retire/promote that design
	//   - "any"                 → every design name of the tenant
	//
	// Gates the writes only. Every agent of the tenant may USE a stored
	// design by name (Surface design.system) and read it (get/list).
	// Authority, not content: excluded from the content hash like the other
	// *_def_scopes gates.
	DesignDefScopes []string `yaml:"design_def_scopes"`

	// AllowOverrides: false makes every run of this agent run on the
	// definition as written: a request that sets a per-run override (the
	// fields auth.LockableOverrides lists — model, effort, limits, sampling,
	// hooks, …) is refused, whoever sends it, an operator and a schedule
	// included. Unset or true leaves the overrides to the caller.
	//
	// The same lock a token can carry (auth.Restrictions.Overrides), set
	// where the agent is defined instead of where the caller is. Authority,
	// not content: it is not part of content_sha256.
	AllowOverrides *bool `yaml:"allow_overrides,omitempty"`

	// EphemeralVolumes: "ro" gives this agent every ephemeral volume of its
	// run read-only, whatever mode the volume was created with, and the same
	// to every agent it spawns. The only value is "ro"; unset leaves a
	// volume's own mode to decide.
	//
	// It lets a definition promise that it never writes to a run's scratch
	// space, whoever spawns it and however the volume was made. Authority,
	// not content: it is not part of content_sha256.
	EphemeralVolumes string `yaml:"ephemeral_volumes,omitempty"`

	// Retention: "none" makes every run of this agent a no-trace run: its
	// content is delivered to the caller and stored nowhere — events are kept
	// as markers, the result and error as a class. Unset (or "default")
	// stores everything, as before.
	//
	// A run can also ask for it, and a token can require it; the strictest
	// wins and nothing loosens it. Authority, not content: it is not part of
	// content_sha256.
	Retention string `yaml:"retention,omitempty"`

	// EvaluationScopes is the v0.8.5 Evaluation tool capability gate.
	// Multi-select; default-deny when empty. Closed set:
	//
	//   - "submit_self"        → may emit evaluations against own runs
	//   - "submit_siblings"    → may emit evaluations against sibling
	//                             runs (same parent_agent_id)
	//   - "submit_descendants" → may emit evaluations against the
	//                             agent's spawn-tree descendants
	//   - "submit_any"         → unrestricted submit (operator
	//                             override; emitter_role = "unrelated"
	//                             when the agent has no kinship)
	//   - "read_any"           → may call list/aggregate ops against
	//                             any def or run
	//
	// Emitter role is derived server-side from the emitter's ctx vs
	// the target run's identity; the model never supplies it. The
	// scope list gates WHICH emitter roles the agent is allowed to
	// produce.
	//
	// UNSET IS NO LONGER DENY: it resolves to ["submit_self"] — evaluating its
	// OWN run, which reaches nothing else. Every other value crosses to another
	// run or agent and stays default-deny. To grant nothing:
	// `evaluation_scopes: ["-*"]`.
	EvaluationScopes []string `yaml:"evaluation_scopes"`

	// CryptoScopes gates the key-backed operations of the Crypto tool: which
	// key scopes the agent's signing, encryption and decryption may use.
	// Multi-select, closed set:
	//
	//   - "agent"  → keys owned by this agent
	//   - "user"   → keys owned by the run's end-user
	//   - "tenant" → keys shared across the caller's tenant
	//   - "run"    → keys that live only as long as the run tree
	//
	// DEFAULT-DENY, and unlike memory_scopes or evaluation_scopes there is no
	// default: unset grants no key scope, so the agent may use only the
	// keyless operations (hashing, random bytes and the like). `["-*"]` is
	// accepted and means the same. An unknown value is refused at load.
	//
	// A sub-agent holds only the scopes both it and its parent run hold. Not
	// per-run overridable. Authority, not content: like the *_def_scopes gates
	// it is not part of content_sha256.
	CryptoScopes []string `yaml:"crypto_scopes"`

	// RestoreScopes grants a run of this agent Document restore_document and
	// Memory restore (RFC HW §3.3, §3.5) in the listed scopes: a closed set of
	// "agent", "user", "tenant". A restore can undo an owner's deliberate
	// delete, so it is DEFAULT-DENY with no implied default: unset grants no
	// restore from a run. `["-*"]` is accepted and means the same. The grant
	// adds no reach: the scope must also be one memory_scopes and sql_scopes
	// reach, and a run holding Document in read or no_delete mode, or Memory in
	// no_delete mode, is refused that tool's restore whatever this says. An off-run restore (the scope's owner, the
	// tenant's operator, the admin) needs no grant.
	//
	// A sub-agent holds only the scopes both it and its parent run hold; an
	// in-run author cannot grant a scope it does not hold. Not per-run
	// overridable. Authority, not content: not part of content_sha256.
	RestoreScopes []string `yaml:"restore_scopes"`

	// ReleaseScopes grants a run of this agent Document take_release and
	// delete_release (RFC IB Q7) in the listed scopes: a closed set of "agent",
	// "user", "tenant". A release is the record a consumer keeps of a set of
	// documents, so taking or deleting one is DEFAULT-DENY with no implied
	// default: the scope's write grant is not enough, and unset grants neither
	// from a run. `["-*"]` is accepted and means the same. The grant adds no
	// reach: the scope must also be one memory_scopes and sql_scopes reach. An
	// off-run take or delete (the scope's owner, the tenant's operator, the
	// admin) needs no grant.
	//
	// A sub-agent holds only the scopes both it and its parent run hold; an
	// in-run author cannot grant a scope it does not hold. Not per-run
	// overridable. Authority, not content: not part of content_sha256.
	ReleaseScopes []string `yaml:"release_scopes"`

	// ToolModes narrows a granted tool to some of its operations (RFC GL D6):
	// a map from tool name to mode, e.g. {Document: read, Path: read}. A tool
	// in read mode runs only its read operations; a tool in no_delete mode
	// (WP-5 part A) runs every operation except the ones that delete stored
	// data. A refused operation is refused at dispatch, before the tool runs,
	// whoever made the call (the model, a code-js agent, a hook, a sub-agent's
	// own run). Absent: every listed tool is granted whole, as before the field
	// existed.
	//
	// Closed sets, refused at load: the tool is one of ToolModeTools, the mode
	// one that tool accepts there (Document read or no_delete, Path read,
	// Memory no_delete), and the tool must be granted by `tools`. Sticky down
	// the spawn tree: a sub-agent holds its own modes plus every mode of the
	// run that spawned it, the stricter winning, so a read-mode run cannot
	// write, and a no_delete run cannot delete, through a child that holds the
	// tool whole. Not per-run overridable. Authority, not content: not
	// part of content_sha256, like crypto_scopes.
	ToolModes map[string]string `yaml:"tool_modes"`

	// RemovedFields names the removed fields (removed.go) a stored or
	// registered definition still holds, e.g. shell_credentials: set only by
	// the readers of stored JSON, never from yaml (where such a field refuses
	// the start), and read once per run to say what it was not given (RFC GW
	// P15 Q2). Not part of any wire, hash or override.
	RemovedFields []string `yaml:"-" json:"-"`

	// GitRemote says which network operations the agent's Git tool may
	// perform (RFC FB): "fetch" (clone, fetch, pull, ls_remote) and "push".
	// Absent and `[]` both mean none: the tool works on local repositories
	// only. "push" needs "fetch" alongside it, since a push without the
	// fetch it rests on is not a workflow; ["push"] alone is refused at load,
	// as is any other value.
	//
	// A sub-agent may perform an operation only when both it and its parent
	// run may. Not per-run overridable. Authority, not content: not part of
	// content_sha256.
	GitRemote []string `yaml:"git_remote"`

	// DocumentSync says in which directions a run of this agent may bind a
	// document to an outside copy and sync it (RFC IC 3.8, ruling Q8):
	// "pull" and "push". It is asked on Document set_remote, sync, diff_remote and unbind
	// before the remote is reached: the binding's direction must be listed
	// ("both" needs both). A push writes to someone else's system, so this is
	// DEFAULT-DENY: absent and `[]` both mean none from a run, whatever the run
	// may write. An off-run caller (operator, MCP) needs no grant; the
	// document's sync and write checks still apply. It is separate from
	// git_remote, which keeps governing the Git tool.
	//
	// A sub-agent holds a direction only when both it and its parent run hold
	// it. Not per-run overridable. Authority, not content: not part of
	// content_sha256.
	DocumentSync []string `yaml:"document_sync"`

	// Workspace is the agent's workspace grant (RFC GW): which operations it
	// may perform in a workspace, whether it may open its own, and the least
	// isolating engine it accepts. nil grants nothing. A sub-agent holds what
	// both it and its parent run hold. Not per-run overridable. Authority, not
	// content: not part of content_sha256.
	Workspace *AgentWorkspace `yaml:"workspace"`

	// Webhooks names the outbound webhooks (OutboundWebhookDef, RFC HX) the
	// agent's Webhook tool may call: exact names, no patterns, at most
	// MaxAgentWebhooks, each one a webhook name could be. Absent and [] both
	// mean none — default deny. Not the top-level `webhooks:`, which declares
	// INBOUND webhooks.
	//
	// A sub-agent may call a webhook only when both it and its parent run
	// may. Not per-run overridable. Authority, not content: not part of
	// content_sha256.
	Webhooks []string `yaml:"webhooks"`

	// StatementMethods is which methods the agent may stamp on the document
	// relations it writes: "rule" (code found it) and/or "extractor" (a
	// model it drives found it). A run then names its method per write
	// (method: rule:<name>); without the grant every relation it writes is
	// stamped manual, as a person's would be. "judge" is the third value and
	// stamps nothing: it lets the run record verdicts on the proposals the
	// review policy routes to the judge, and rule on them above the floor
	// (Document op=judge_statements). It does not, alone, make the agent a
	// statement maintainer (maintain_statement, the document lease,
	// Document op=mark_source). "annotate" stamps nothing either: it lets the
	// run write annotations (Document op=set_annotation, annotation_inputs,
	// delete_annotation) and hold the scope's "annotator" lease, and grants no
	// other write. "ontology" stamps nothing and grants no write: it lets the
	// run read the tenant's ontology signals (Document op=ontology_signals, RFC
	// GQ P6.2) and hold the scope's "ontologist" lease.
	//
	// Honoured only for `provider: code-js`, because only a code-js body is
	// code: a model-driven agent declaring it is refused at load and at
	// AgentDef create/fork. Absent and [] both mean none. Not per-run
	// overridable; a sub-agent holds only its own definition's grant.
	// Authority, not content: not part of content_sha256.
	StatementMethods []string `yaml:"statement_methods"`

	// Spawn bounds which agents this agent's Agent tool may start (RFC HV):
	// agent names or `/`-globs, a `-pattern` entry denying (see SpawnList).
	// Unset: no bound from the definition. `[]`: no child at all; the Agent
	// tool keeps its other ops. Matched against the name the child runs
	// under, on every path that starts a child from a run (spawn, each
	// parallel_spawn index, a resident open, code-js Agent.<op>), before the
	// access rules are asked and before the child's row exists. A team walk's
	// members are the team definition's, not bound by it. Each agent's own:
	// a child is bound by its own list, not its parent's. Not per-run
	// overridable. Authority, not content: not part of content_sha256.
	Spawn *SpawnList `yaml:"spawn,omitempty"`

	// HistoryScope gates the RFC BE History tool (browse/search/annotate
	// past chats). Owner-scope vocabulary:
	//
	//	"self"   — the agent's own chats (sessions where agent == this agent)
	//	"user"   — the end-user's chats (same user_id, within the tenant)
	//	"tenant" — every chat within the caller's tenant
	//	"global" — chats across ALL tenants. Cross-tenant, so it is honored
	//	           ONLY under an admin principal; a tenant-scoped run has it
	//	           silently stripped at policy-resolution time (a tenant agent
	//	           with `global` in yaml still sees only its own tenant).
	//
	// Legacy migration: "any" is accepted as an alias for "global" (existing
	// configs keep working); the never-implemented "siblings"/"descendants"/
	// "named:<n>" values are retired and rejected at config-load.
	//
	// UNSET IS NO LONGER DENY: it resolves to ["user"] — a user always has access
	// to their own chats — via tools.EffectiveHistoryScopes. Note `self` is the
	// AGENT's chats across every user, which is wider than the caller's own, so
	// it is not part of the default. To grant nothing: `history_scope: ["-*"]`.
	// Resolved at policy-resolution time; this field is content-identifying and a
	// materialised default would fork every agent's content_sha256.
	HistoryScope []string `yaml:"history_scope"`

	// DisableContext opts the agent OUT of the v0.8.7 default-add
	// behaviour. Normally every agent's tools is augmented
	// with "Context" at config-load — introspection is foundational
	// for self-evolving agents and missing it is a footgun. Operators
	// running airgapped or strictly-deterministic agents can set
	// `disable_context: true` to skip the default-add for that agent.
	//
	// Note: this only controls the AUTO-ADD. If an operator explicitly
	// lists "Context" in tools, that wins regardless of this
	// flag (explicit beats default).
	DisableContext bool `yaml:"disable_context"`

	// Interruption is the v0.8.16 Interruption tool ACL. Default-
	// deny: an absent block means Enabled is false and every
	// Interruption op returns is_error with a clear refusal.
	// Mirror of the substrate-ACL pattern (memory_scopes,
	// agent_def_scopes, evaluation_scopes) — operator-yaml is the
	// floor; the model can never enlarge its own access.
	Interruption AgentInterruptionACL `yaml:"interruption"`

	// RetryAttempts overrides the user_tier's same-provider retry
	// budget (UserTier.RetryAttempts) for this agent. Nullable so
	// "unset" (use tier default) is distinguishable from "0"
	// (explicitly NO retries — high-stakes agents force this even
	// under generous tiers).
	//
	// Why per-agent: a tier sets fleet-wide policy (free tier = 0
	// retries, paid tier = 2 retries), but specific high-stakes
	// agents (cv-adapter, evaluator, anything with side effects)
	// may want to refuse retries regardless of the tier. Adding
	// retries to side-effectful flows is a foot-gun; this gives
	// operators a per-agent escape hatch.
	//
	// Resolution order (in s.retryAttemptsForAgent):
	//   1. agent.RetryAttempts (if non-nil) wins
	//   2. user_tier.RetryAttempts otherwise
	//   3. 0 if neither is set
	//
	// A pointer keeps the yaml-omitted case ("unset") distinct from
	// the yaml-zero case ("explicitly disable retries"). When set,
	// must be >= 0; validator refuses negatives at config-load.
	RetryAttempts *int `yaml:"retry_attempts,omitempty"`
}

// Sampling is the per-agent LLM sampling-parameter block (the yaml/JSON
// `sampling:` object). Every field is a pointer (or, for Stop, a slice) so
// "unset" (nil) is distinct from a meaningful zero value — temperature 0.0 is
// DETERMINISTIC, not "use the default". Each provider driver maps the params
// it supports and silently drops the rest. nil Sampling = full provider/model
// defaults.
type Sampling struct {
	// Temperature: sampling randomness. Provider ranges differ (Anthropic
	// 0–1, OpenAI/Gemini 0–2); validated to 0–2 here, the API is the backstop.
	Temperature *float64 `json:"temperature,omitempty" yaml:"temperature"`
	// TopP: nucleus sampling probability mass (0–1).
	TopP *float64 `json:"top_p,omitempty" yaml:"top_p"`
	// TopK: top-k token cutoff (>=1). Anthropic / Gemini / Ollama only.
	TopK *int `json:"top_k,omitempty" yaml:"top_k"`
	// FrequencyPenalty / PresencePenalty (-2..2). OpenAI/DeepSeek/Ollama only.
	FrequencyPenalty *float64 `json:"frequency_penalty,omitempty" yaml:"frequency_penalty"`
	PresencePenalty  *float64 `json:"presence_penalty,omitempty" yaml:"presence_penalty"`
	// Seed: deterministic-sampling seed where the provider supports it
	// (OpenAI/DeepSeek/Gemini/Ollama). Useful for reproducible breeder variants.
	Seed *int `json:"seed,omitempty" yaml:"seed"`
	// Stop: up to a few stop sequences.
	Stop []string `json:"stop,omitempty" yaml:"stop"`
}

// IsZero reports whether no sampling field is set (so callers can collapse an
// empty block to nil — keeps content hashes byte-stable for no-sampling agents).
func (s *Sampling) IsZero() bool {
	return s == nil || (s.Temperature == nil && s.TopP == nil && s.TopK == nil &&
		s.FrequencyPenalty == nil && s.PresencePenalty == nil && s.Seed == nil && len(s.Stop) == 0)
}

// Clone returns a deep copy (pointers + slice) so a merged result never aliases
// either input's fields.
func (s *Sampling) Clone() *Sampling {
	if s == nil {
		return nil
	}
	out := &Sampling{Stop: append([]string(nil), s.Stop...)}
	if s.Temperature != nil {
		v := *s.Temperature
		out.Temperature = &v
	}
	if s.TopP != nil {
		v := *s.TopP
		out.TopP = &v
	}
	if s.TopK != nil {
		v := *s.TopK
		out.TopK = &v
	}
	if s.FrequencyPenalty != nil {
		v := *s.FrequencyPenalty
		out.FrequencyPenalty = &v
	}
	if s.PresencePenalty != nil {
		v := *s.PresencePenalty
		out.PresencePenalty = &v
	}
	if s.Seed != nil {
		v := *s.Seed
		out.Seed = &v
	}
	return out
}

// MergeSampling overlays `over` onto `base` PER FIELD — a field set in `over`
// wins, an unset (nil) field in `over` keeps `base`'s value. Used for both the
// AgentDef fork overlay (a fork that sets only temperature keeps the parent's
// top_p) and the per-run override (a /v1/runs sampling field wins over the
// agent's, field by field). Returns nil only when both inputs contribute
// nothing. Never aliases either input.
func MergeSampling(base, over *Sampling) *Sampling {
	if base.IsZero() && over.IsZero() {
		return nil
	}
	out := base.Clone()
	if out == nil {
		out = &Sampling{}
	}
	if over == nil {
		return out
	}
	if over.Temperature != nil {
		v := *over.Temperature
		out.Temperature = &v
	}
	if over.TopP != nil {
		v := *over.TopP
		out.TopP = &v
	}
	if over.TopK != nil {
		v := *over.TopK
		out.TopK = &v
	}
	if over.FrequencyPenalty != nil {
		v := *over.FrequencyPenalty
		out.FrequencyPenalty = &v
	}
	if over.PresencePenalty != nil {
		v := *over.PresencePenalty
		out.PresencePenalty = &v
	}
	if over.Seed != nil {
		v := *over.Seed
		out.Seed = &v
	}
	if len(over.Stop) > 0 {
		out.Stop = append([]string(nil), over.Stop...)
	}
	return out
}

// Validate checks light per-field bounds (the provider API is the final
// authority). Returns a descriptive error naming the offending field.
func (s *Sampling) Validate() error {
	if s == nil {
		return nil
	}
	if s.Temperature != nil && (*s.Temperature < 0 || *s.Temperature > 2) {
		return fmt.Errorf("sampling.temperature %.3f out of range [0,2]", *s.Temperature)
	}
	if s.TopP != nil && (*s.TopP < 0 || *s.TopP > 1) {
		return fmt.Errorf("sampling.top_p %.3f out of range [0,1]", *s.TopP)
	}
	if s.TopK != nil && *s.TopK < 1 {
		return fmt.Errorf("sampling.top_k %d out of range (>=1)", *s.TopK)
	}
	if s.FrequencyPenalty != nil && (*s.FrequencyPenalty < -2 || *s.FrequencyPenalty > 2) {
		return fmt.Errorf("sampling.frequency_penalty %.3f out of range [-2,2]", *s.FrequencyPenalty)
	}
	if s.PresencePenalty != nil && (*s.PresencePenalty < -2 || *s.PresencePenalty > 2) {
		return fmt.Errorf("sampling.presence_penalty %.3f out of range [-2,2]", *s.PresencePenalty)
	}
	if len(s.Stop) > 8 {
		return fmt.Errorf("sampling.stop has %d sequences (max 8)", len(s.Stop))
	}
	return nil
}

// ToolChoice is the per-agent / per-run `tool_choice:` block (RFC DI): whether
// and which tool the model must call, and for how many calls.
//
// Until exists because a forced choice is a property of a CALL, not of a run:
// a choice forced on every call never lets the model give a final answer, so
// the run can only end at its iteration cap.
type ToolChoice struct {
	// Mode: "auto" (the provider default), "none" (no tool calls), "required"
	// (some tool), "tool" (the tool named in Name).
	Mode string `json:"mode" yaml:"mode"`
	// Name is the tool to call; required with mode "tool", refused otherwise.
	Name string `json:"name,omitempty" yaml:"name"`
	// Until bounds how long the choice applies: "first_call" (the default: the
	// run's first model call only), "until_called" (every call until the model
	// makes a call that satisfies it), "always" (every call — refused for the
	// forcing modes, which could then never finish).
	Until string `json:"until,omitempty" yaml:"until"`
}

// OutputFormat is the per-agent / per-run `output_format:` block (RFC DI): the
// JSON schema the model's answer must follow. The parsed answer lands in the
// run's result as `structured`.
type OutputFormat struct {
	// Type is "json_schema" — the one kind today, named so a later kind is an
	// addition rather than a reinterpretation. Empty means json_schema, so a
	// caller (or an editor with no defaults) need only give the schema.
	Type string `json:"type,omitempty" yaml:"type"`
	// Name labels the schema where a provider requires one (OpenAI does).
	// Defaults to "output". [A-Za-z0-9_-]{1,64}.
	Name string `json:"name,omitempty" yaml:"name"`
	// Schema is the JSON Schema. Its root must be an object: every provider
	// that constrains output requires one.
	Schema map[string]any `json:"schema" yaml:"schema"`
}

// OutputFormatJSONSchema is the one output_format type.
const OutputFormatJSONSchema = "json_schema"

var outputFormatNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// IsZero reports whether the block asks for nothing.
func (o *OutputFormat) IsZero() bool { return o == nil || (o.Type == "" && len(o.Schema) == 0) }

// EffectiveType is Type with its default applied.
func (o *OutputFormat) EffectiveType() string {
	if o == nil || o.Type == "" {
		return OutputFormatJSONSchema
	}
	return o.Type
}

// EffectiveName is Name with its default applied.
func (o *OutputFormat) EffectiveName() string {
	if o == nil || o.Name == "" {
		return "output"
	}
	return o.Name
}

// Validate refuses a block no provider could apply.
func (o *OutputFormat) Validate() error {
	if o == nil {
		return nil
	}
	if o.EffectiveType() != OutputFormatJSONSchema {
		return fmt.Errorf("output_format.type %q is not supported (want json_schema)", o.Type)
	}
	if o.Name != "" && !outputFormatNameRe.MatchString(o.Name) {
		return fmt.Errorf("output_format.name %q must match [A-Za-z0-9_-]{1,64}", o.Name)
	}
	if len(o.Schema) == 0 {
		return fmt.Errorf("output_format.schema is required")
	}
	if t, _ := o.Schema["type"].(string); t != "object" {
		return fmt.Errorf("output_format.schema must have type \"object\" at its root (got %v)", o.Schema["type"])
	}
	return nil
}

// Clone returns a deep copy (via JSON, since Schema is an arbitrary tree).
func (o *OutputFormat) Clone() *OutputFormat {
	if o == nil {
		return nil
	}
	c := &OutputFormat{Type: o.Type, Name: o.Name}
	if o.Schema != nil {
		b, _ := json.Marshal(o.Schema)
		_ = json.Unmarshal(b, &c.Schema)
	}
	return c
}

// MergeOutputFormat: `over` REPLACES `base` whole when set. A schema is one
// object; merging two would describe an answer neither layer asked for.
func MergeOutputFormat(base, over *OutputFormat) *OutputFormat {
	if over != nil {
		return over.Clone()
	}
	return base.Clone()
}

// Tool-choice modes and until values.
const (
	ToolChoiceModeAuto     = "auto"
	ToolChoiceModeNone     = "none"
	ToolChoiceModeRequired = "required"
	ToolChoiceModeTool     = "tool"

	ToolChoiceUntilFirstCall   = "first_call"
	ToolChoiceUntilUntilCalled = "until_called"
	ToolChoiceUntilAlways      = "always"
)

// IsZero reports whether the block asks for nothing: absent, or plain auto.
func (t *ToolChoice) IsZero() bool {
	return t == nil || t.Mode == "" || t.Mode == ToolChoiceModeAuto
}

// EffectiveUntil is Until with its default applied.
func (t *ToolChoice) EffectiveUntil() string {
	if t == nil || t.Until == "" {
		return ToolChoiceUntilFirstCall
	}
	return t.Until
}

// Forces reports whether the choice makes the model call a tool.
func (t *ToolChoice) Forces() bool {
	return t != nil && (t.Mode == ToolChoiceModeRequired || t.Mode == ToolChoiceModeTool)
}

// Validate refuses a block that could not mean what it says.
func (t *ToolChoice) Validate() error {
	if t == nil {
		return nil
	}
	switch t.Mode {
	case ToolChoiceModeAuto, ToolChoiceModeNone, ToolChoiceModeRequired, ToolChoiceModeTool:
	case "":
		return fmt.Errorf("tool_choice.mode is required (auto, none, required or tool)")
	default:
		return fmt.Errorf("tool_choice.mode %q is not one of auto, none, required, tool", t.Mode)
	}
	if t.Mode == ToolChoiceModeTool && t.Name == "" {
		return fmt.Errorf("tool_choice.mode \"tool\" needs a tool name")
	}
	if t.Mode != ToolChoiceModeTool && t.Name != "" {
		return fmt.Errorf("tool_choice.name %q is only meaningful with mode \"tool\"", t.Name)
	}
	switch t.Until {
	case "", ToolChoiceUntilFirstCall, ToolChoiceUntilUntilCalled, ToolChoiceUntilAlways:
	default:
		return fmt.Errorf("tool_choice.until %q is not one of first_call, until_called, always", t.Until)
	}
	if t.Until == ToolChoiceUntilUntilCalled && !t.Forces() {
		return fmt.Errorf("tool_choice.until \"until_called\" needs mode required or tool — with mode %q there is no call to wait for", t.Mode)
	}
	if t.Until == ToolChoiceUntilAlways && t.Forces() {
		return fmt.Errorf("tool_choice.until \"always\" with mode %q would force a tool on every call, "+
			"so the model could never give a final answer — use first_call or until_called", t.Mode)
	}
	return nil
}

// Clone returns a copy that aliases nothing.
func (t *ToolChoice) Clone() *ToolChoice {
	if t == nil {
		return nil
	}
	c := *t
	return &c
}

// MergeToolChoice returns the effective choice: `over` REPLACES `base` whole
// when set. Not per field, unlike MergeSampling — the fields constrain each
// other (a name is only valid with mode tool), so mixing layers could produce
// a combination neither layer asked for. Never aliases either input.
func MergeToolChoice(base, over *ToolChoice) *ToolChoice {
	if over != nil {
		return over.Clone()
	}
	return base.Clone()
}

// Compaction is the per-agent context-compaction block (the yaml/JSON
// `compaction:` object). Every field is a pointer so "unset" (nil) is distinct
// from a meaningful value — and so the per-field merge (parent/child/per-run/
// per-spawn) can tell "inherit" from "explicitly set". nil = no compaction
// configured (auto off; a manual compact uses the documented defaults).
type Compaction struct {
	// Enabled turns AUTO-compaction on. Default off (nil/false): the manual
	// Compact button + Context op=compact still work, but the loop never
	// auto-triggers. Opt-in so existing agents are byte-identical.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled"`
	// TargetPercentage shapes the summary: aim for ~N% of the compacted span's
	// length. Range 10..50; default 10 (aggressive).
	TargetPercentage *int `json:"target_percentage,omitempty" yaml:"target_percentage"`
	// KeepLastN keeps the last N messages verbatim (snapped to a clean user-turn
	// boundary so a tool_use/tool_result pair is never split). Default 4. 0 =
	// keep none (summarize the whole conversation).
	KeepLastN *int `json:"keep_last_n,omitempty" yaml:"keep_last_n"`
	// KeepFirst pins the first user message (the task) verbatim — never
	// summarized — so a long autonomous agent never loses its objective.
	// Default true.
	KeepFirst *bool `json:"keep_first,omitempty" yaml:"keep_first"`
	// AutoCompactAtPct is the trigger: auto-compact when used/window >= N%.
	// Range 50..95; default 80. Only consulted when Enabled and the provider
	// reports a context window.
	AutoCompactAtPct *int `json:"autocompact_at_pct,omitempty" yaml:"autocompact_at_pct"`
	// Model optionally runs the summary call on a cheaper/faster model SERVED BY
	// THE SAME PROVIDER (e.g. a haiku-class model). "" / nil = the run's model.
	Model *string `json:"model,omitempty" yaml:"model"`
	// MemoryFlush banks the span a compaction is about to discard into the same
	// pending queue `Memory op=add infer=true` writes to, so the consolidator
	// extracts durable facts from it on its next pass (RFC BL P3). Default off.
	//
	// It exists for a coverage gap, not a capability gap: consolidation only
	// selects sessions whose runs are all terminal, so an interactive or
	// long-running agent that compacts repeatedly is never consolidated from
	// transcript at all. This puts those conversations on the queue.
	//
	// It BANKS, it does not flush — facts land when the consolidator next runs,
	// the same eventual consistency the `add` queue already documents.
	//
	// Per-agent ONLY, deliberately not a per-run override like the fields above.
	// Those are tuning; this decides whether conversation content becomes durable
	// memory, so a wire caller could otherwise make an agent persist what its def
	// never authorized. Mirrors `memory_consolidation`, the other memory-authority
	// field, which is likewise per-agent only.
	//
	// The bridge that reads this lands separately; the field is plumbed first so
	// the overlay/hash plumbing is reviewable on its own.
	MemoryFlush *bool `json:"memory_flush,omitempty" yaml:"memory_flush"`
}

// Compaction defaults — applied at use-time when a field is unset.
const (
	CompactionDefaultTargetPct = 10
	CompactionDefaultKeepLastN = 4
	CompactionDefaultKeepFirst = true
	CompactionDefaultAutoAtPct = 80
)

// IsZero reports whether no compaction field is set (collapse to nil → byte-
// stable content hashes for agents that don't configure compaction).
func (c *Compaction) IsZero() bool {
	return c == nil || (c.Enabled == nil && c.TargetPercentage == nil && c.KeepLastN == nil &&
		c.KeepFirst == nil && c.AutoCompactAtPct == nil && c.Model == nil &&
		c.MemoryFlush == nil)
}

// Clone deep-copies (every field is a pointer) so a merge never aliases an input.
func (c *Compaction) Clone() *Compaction {
	if c == nil {
		return nil
	}
	out := &Compaction{}
	if c.Enabled != nil {
		v := *c.Enabled
		out.Enabled = &v
	}
	if c.TargetPercentage != nil {
		v := *c.TargetPercentage
		out.TargetPercentage = &v
	}
	if c.KeepLastN != nil {
		v := *c.KeepLastN
		out.KeepLastN = &v
	}
	if c.KeepFirst != nil {
		v := *c.KeepFirst
		out.KeepFirst = &v
	}
	if c.AutoCompactAtPct != nil {
		v := *c.AutoCompactAtPct
		out.AutoCompactAtPct = &v
	}
	if c.Model != nil {
		v := *c.Model
		out.Model = &v
	}
	if c.MemoryFlush != nil {
		v := *c.MemoryFlush
		out.MemoryFlush = &v
	}
	return out
}

// MergeCompaction overlays `over` onto `base` PER FIELD — a field set in `over`
// wins, an unset field keeps `base`'s value. Drives the AgentDef fork overlay,
// the per-run override, AND the spawn precedence blend (a child fills the gaps
// its parent left unset: MergeCompaction(childDef, parentSparse)). Returns nil
// only when both inputs are empty; never aliases either input.
func MergeCompaction(base, over *Compaction) *Compaction {
	if base.IsZero() && over.IsZero() {
		return nil
	}
	out := base.Clone()
	if out == nil {
		out = &Compaction{}
	}
	if over == nil {
		return out
	}
	if over.Enabled != nil {
		v := *over.Enabled
		out.Enabled = &v
	}
	if over.TargetPercentage != nil {
		v := *over.TargetPercentage
		out.TargetPercentage = &v
	}
	if over.KeepLastN != nil {
		v := *over.KeepLastN
		out.KeepLastN = &v
	}
	if over.KeepFirst != nil {
		v := *over.KeepFirst
		out.KeepFirst = &v
	}
	if over.AutoCompactAtPct != nil {
		v := *over.AutoCompactAtPct
		out.AutoCompactAtPct = &v
	}
	if over.Model != nil {
		v := *over.Model
		out.Model = &v
	}
	if over.MemoryFlush != nil {
		v := *over.MemoryFlush
		out.MemoryFlush = &v
	}
	return out
}

// MergeMaxContextTokens resolves the per-agent context WINDOW (RFC CJ) against
// a per-run override. MaxContextTokens is a plain scalar where 0 means "unset"
// (fall through to the provider/driver default), so — unlike sampling, where an
// explicit 0 is meaningful — the merge is a simple "per-run wins when set".
// A non-positive override (0 or a nonsensical negative) is ignored so a caller
// can never widen or corrupt the window with a bad value; the agent's own cap
// (or the provider default when that is 0 too) stands.
func MergeMaxContextTokens(base, override int) int {
	if override > 0 {
		return override
	}
	return base
}

// Validate checks per-field bounds. Returns a descriptive error naming the field.
func (c *Compaction) Validate() error {
	if c == nil {
		return nil
	}
	if c.TargetPercentage != nil && (*c.TargetPercentage < 10 || *c.TargetPercentage > 50) {
		return fmt.Errorf("compaction.target_percentage %d out of range [10,50]", *c.TargetPercentage)
	}
	if c.KeepLastN != nil && *c.KeepLastN < 0 {
		return fmt.Errorf("compaction.keep_last_n %d must be >= 0", *c.KeepLastN)
	}
	if c.AutoCompactAtPct != nil && (*c.AutoCompactAtPct < 50 || *c.AutoCompactAtPct > 95) {
		return fmt.Errorf("compaction.autocompact_at_pct %d out of range [50,95]", *c.AutoCompactAtPct)
	}
	return nil
}

// Context is the per-agent layered-context / retention block (the yaml/JSON
// `context:` object, RFC CR). It selects the FEED-SIDE distillation strategy for
// a run's growing history — how the model's per-step input is assembled from the
// full (still-retained) transcript. The store side is untouched: the complete
// transcript is always persisted for audit, replay, and facts-extraction; this
// block changes only what is FED to the model.
//
// Every field is a pointer so "unset" (nil) is distinct from a meaningful value,
// and so the per-field merge (parent/child/per-run/per-spawn) can tell "inherit"
// from "explicitly set". nil = "append": today's behavior, byte-identical to
// pre-feature (the separate `compaction:` block still governs L0 summarization).
type Context struct {
	// Mode selects the retention strategy:
	//   "append" — the default. Full history is fed; the `compaction:` block may
	//              still summarize at its threshold. Byte-identical to pre-feature.
	//   "recap"  — L1 reasoning distillation: keep the re-derived preamble + the
	//              last-N tool_use/tool_result pairs verbatim, and replace the
	//              evicted assistant REASONING with a running recap note. Choosing
	//              recap turns auto-recap ON (no separate enable flag). When set,
	//              recap takes precedence over the `compaction:` auto-trigger.
	//   "stateful" — L2 structured execution state: the loop feeds the model only
	//              (preamble, the structured state Σ, the latest observation) and it
	//              emits a state patch + the next action each step. Σ replaces the
	//              growing history entirely. Needs `state_schema` (optional — a
	//              patch is validated against it when present).
	Mode *string `json:"mode,omitempty" yaml:"mode"`
	// KeepLastN keeps the last N messages verbatim in recap mode, snapped to a
	// clean user-turn boundary so a tool_use/tool_result pair is never split.
	// Default 6. 0 = keep none. Mirrors compaction.keep_last_n.
	KeepLastN *int `json:"keep_last_n,omitempty" yaml:"keep_last_n"`
	// Reasoning is the R-layer policy in recap mode:
	//   "recap" — the default: replace evicted assistant reasoning with a running
	//             short recap ("what has been tried / concluded so far").
	//   "drop"  — discard evicted reasoning with no recap (cheapest; no extra call).
	//   "keep"  — leave evicted reasoning verbatim (recap is a no-op; the A/B
	//             control that isolates the recap's contribution).
	// Ignored in append mode.
	Reasoning *string `json:"reasoning,omitempty" yaml:"reasoning"`
	// RecapMaxChars bounds the running reasoning-recap note. Default 512.
	RecapMaxChars *int `json:"recap_max_chars,omitempty" yaml:"recap_max_chars"`
	// Model optionally runs the RECAP call on a different model SERVED BY THE
	// SAME PROVIDER. "" / nil = the run's own model.
	//
	// ⚠️ THE POINT IS THE MODEL'S BEHAVIOUR, NOT ITS CONTEXT WINDOW. A recap
	// reads a span of transcript and writes a short note; it is never the call
	// that runs out of window. What breaks it is a reasoning model, which
	// spends its output budget thinking before it writes — so what this buys is
	// a cheap NON-THINKING summarizer beside a thinking chat model.
	//
	// Mirrors compaction.model, which has had this since compaction shipped;
	// recap simply never got the same knob.
	Model *string `json:"model,omitempty" yaml:"model"`
	// AutoRecapAtPct is the recap trigger: recap when used/window >= N%. Range
	// 50..95; default 80. Only consulted in recap mode when the provider reports a
	// context window. Mirrors compaction.autocompact_at_pct.
	AutoRecapAtPct *int `json:"autorecap_at_pct,omitempty" yaml:"autorecap_at_pct"`
	// StateSchema is the JSON-Schema (a subset — object with typed properties +
	// required) each Σ patch is validated against in stateful mode. yaml.v3 parses
	// the nested object as map[string]any (string keys → JSON-marshalable), so it
	// hashes deterministically. Optional: absent → patches are accepted unvalidated
	// (permissive, so a stateful run can start before a schema is adopted). Only
	// consulted in stateful mode.
	StateSchema map[string]any `json:"state_schema,omitempty" yaml:"state_schema"`
	// OnInvalidPatch is the stateful-mode policy when a patch fails schema
	// validation: "retry" (default) re-prompts the model with the error up to
	// MaxPatchRetries times; "fail" ends the run. Only consulted in stateful mode.
	OnInvalidPatch *string `json:"on_invalid_patch,omitempty" yaml:"on_invalid_patch"`
	// MaxPatchRetries bounds the rollback-retry loop on an invalid patch
	// (on_invalid_patch=retry). Default 2. Only consulted in stateful mode.
	MaxPatchRetries *int `json:"max_patch_retries,omitempty" yaml:"max_patch_retries"`
	// Recall opts the run into recall-augmented distillation: every span the
	// context distillation (compaction / recap / stateful) evicts is embedded into
	// a run-scoped index, and the agent gains a `Recall` tool that fetches the most
	// similar ORIGINAL spans by free-text query — with a silent fallback to the
	// agent's durable memory. Distillation shrinks the fed context while GROWING a
	// searchable index of what it dropped, so a needle buried past a distillation
	// boundary stays reachable. Off (nil/false) = today's behavior, byte-identical.
	// Needs an embedder (memory.embedder); a deployment without one degrades the
	// run-index leg to a no-op (the persistent fallback still applies). Applies in
	// every retention mode. Content-identifying — a fork that flips it mints a
	// distinct hash.
	Recall *bool `json:"recall,omitempty" yaml:"recall"`
	// HarvestToMemory opts the run into persistent-memory harvest: as the context
	// distillation (compaction / recap / stateful) evicts a span, that span is
	// BANKED onto the consolidation queue so the memory consolidator extracts its
	// durable facts into the agent's long-term memory later. It generalizes the
	// L0-only compaction.memory_flush to every distillation mode, and needs the same
	// prerequisite — the agent must have `user` in memory_scopes and the run must
	// carry a user_id (the consolidator drains user scopes). It is DEFERRED, not
	// inline: banking hands raw spans to the existing consolidator rather than
	// extracting inline — a measurement (RFC CU Probe 2) showed per-span isolated
	// extraction loses coreference-dependent facts a span named earlier, which the
	// consolidator's whole/batched extraction retains. Off (nil/false) = today's
	// behavior. Content-identifying — a fork that flips it mints a distinct hash.
	HarvestToMemory *bool `json:"harvest_to_memory,omitempty" yaml:"harvest_to_memory"`
	// Evict lets the agent take tool results out of its own context (RFC JN):
	// with the block present, even empty, Context op=context_items and
	// op=evict work for the run; without it they are refused. nil = today's
	// behavior, byte-identical. Content-identifying, like the rest of the block.
	Evict *ContextEvict `json:"evict,omitempty" yaml:"evict"`
}

// Values of ContextEvict.Apply.
const (
	ContextEvictApplyDeferred = "deferred"
	ContextEvictApplyNow      = "now"
)

// ContextEvict is the `context.evict:` block (RFC JN). Its presence is the
// grant; its fields tune how an eviction is carried out, and what the runtime
// evicts without being asked.
type ContextEvict struct {
	// Apply says when an eviction replaces the text: "deferred" waits for a
	// moment that does not waste the prompt cache, "now" replaces it before
	// the next model call. nil = the serving provider's default: deferred
	// where a cache read is billed below plain input, now for a local
	// provider and for one with no prompt cache.
	Apply *string `json:"apply,omitempty" yaml:"apply"`
	// ToolResults turns the automatic policy on: the runtime evicts tool
	// results by age and size, under the same timing as an agent's own
	// request. Present, even empty, is on (its fields have defaults); nil is
	// off.
	ToolResults *ContextEvictToolResults `json:"tool_results,omitempty" yaml:"tool_results"`
	// Duplicates keeps one copy when a call is repeated and returns the same
	// text: the new result becomes a stub that points at the earlier one. nil
	// = on, since the block is present; false turns it off.
	Duplicates *bool `json:"duplicates,omitempty" yaml:"duplicates"`
	// DuplicatesChanged evicts the earlier result when a repeated call that
	// only reads returns different text: the newer one is the current state.
	// nil = off.
	DuplicatesChanged *bool `json:"duplicates_changed,omitempty" yaml:"duplicates_changed"`
	// DuplicatesTools corrects which calls DuplicatesChanged takes to be
	// reads. `Tool` or `Tool.op` adds one the runtime does not know to be a
	// read (an MCP tool without the read-only hint); `-Tool` or `-Tool.op`
	// removes one.
	DuplicatesTools []string `json:"duplicates_tools,omitempty" yaml:"duplicates_tools"`
}

// ContextEvictToolResults is `context.evict.tool_results`, the automatic
// policy. The defaults were chosen from a replay of the policy on stored
// transcripts (RFC JN section 9.4).
type ContextEvictToolResults struct {
	// OlderThanCalls: a result is a candidate once this many model calls
	// have been made since it arrived. nil = ContextEvictDefaultOlderThanCalls.
	OlderThanCalls *int `json:"older_than_calls,omitempty" yaml:"older_than_calls"`
	// MinChars: a smaller result is left alone. nil = ContextEvictDefaultMinChars.
	MinChars *int `json:"min_chars,omitempty" yaml:"min_chars"`
	// KeepLast: the newest results are never candidates. nil =
	// ContextEvictDefaultKeepLast.
	KeepLast *int `json:"keep_last,omitempty" yaml:"keep_last"`
	// ExcludeTools are never candidates: `Tool`, or `Tool.op` for one
	// operation of a tool that takes an `op`.
	ExcludeTools []string `json:"exclude_tools,omitempty" yaml:"exclude_tools"`
}

// Defaults of the automatic policy.
const (
	ContextEvictDefaultOlderThanCalls = 10
	ContextEvictDefaultMinChars       = 2000
	ContextEvictDefaultKeepLast       = 3
)

// Bounds on the block's lists and numbers.
const (
	contextEvictMaxToolNames   = 64
	contextEvictMaxToolNameLen = 200
	contextEvictMaxCalls       = 100000
)

// Clone deep-copies. An empty block stays an empty block, never nil: its
// presence is the grant.
func (e *ContextEvict) Clone() *ContextEvict {
	if e == nil {
		return nil
	}
	out := &ContextEvict{
		Apply:             clonePtr(e.Apply),
		ToolResults:       e.ToolResults.Clone(),
		Duplicates:        clonePtr(e.Duplicates),
		DuplicatesChanged: clonePtr(e.DuplicatesChanged),
	}
	if e.DuplicatesTools != nil {
		out.DuplicatesTools = append([]string{}, e.DuplicatesTools...)
	}
	return out
}

// Clone deep-copies. An empty block stays an empty block: its presence turns
// the policy on.
func (r *ContextEvictToolResults) Clone() *ContextEvictToolResults {
	if r == nil {
		return nil
	}
	out := &ContextEvictToolResults{
		OlderThanCalls: clonePtr(r.OlderThanCalls),
		MinChars:       clonePtr(r.MinChars),
		KeepLast:       clonePtr(r.KeepLast),
	}
	if r.ExcludeTools != nil {
		out.ExcludeTools = append([]string{}, r.ExcludeTools...)
	}
	return out
}

func clonePtr[T any](p *T) *T {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

// merged returns e with over's set fields laid on top, per field: an empty
// `evict: {}` grants without discarding what is set below it. A list given
// replaces the one below; an empty one clears it.
func (e *ContextEvict) merged(over *ContextEvict) *ContextEvict {
	if over == nil {
		return e.Clone()
	}
	out := e.Clone()
	if out == nil {
		out = &ContextEvict{}
	}
	if over.Apply != nil {
		out.Apply = clonePtr(over.Apply)
	}
	if over.Duplicates != nil {
		out.Duplicates = clonePtr(over.Duplicates)
	}
	if over.DuplicatesChanged != nil {
		out.DuplicatesChanged = clonePtr(over.DuplicatesChanged)
	}
	if over.DuplicatesTools != nil {
		out.DuplicatesTools = append([]string{}, over.DuplicatesTools...)
	}
	if r := over.ToolResults; r != nil {
		if out.ToolResults == nil {
			out.ToolResults = &ContextEvictToolResults{}
		}
		if r.OlderThanCalls != nil {
			out.ToolResults.OlderThanCalls = clonePtr(r.OlderThanCalls)
		}
		if r.MinChars != nil {
			out.ToolResults.MinChars = clonePtr(r.MinChars)
		}
		if r.KeepLast != nil {
			out.ToolResults.KeepLast = clonePtr(r.KeepLast)
		}
		if r.ExcludeTools != nil {
			out.ToolResults.ExcludeTools = append([]string{}, r.ExcludeTools...)
		}
	}
	return out
}

// Validate checks the block's values. It is its own method because the
// AgentDef and per-run paths check this block without the rest of `context`.
func (e *ContextEvict) Validate() error {
	if e == nil {
		return nil
	}
	if e.Apply != nil {
		switch *e.Apply {
		case ContextEvictApplyDeferred, ContextEvictApplyNow:
		default:
			return fmt.Errorf("context.evict.apply %q invalid (want deferred|now)", *e.Apply)
		}
	}
	if err := validateEvictToolNames("context.evict.duplicates_tools", e.DuplicatesTools, true); err != nil {
		return err
	}
	r := e.ToolResults
	if r == nil {
		return nil
	}
	if v := r.OlderThanCalls; v != nil && (*v < 1 || *v > contextEvictMaxCalls) {
		return fmt.Errorf("context.evict.tool_results.older_than_calls %d out of range [1,%d]", *v, contextEvictMaxCalls)
	}
	if v := r.MinChars; v != nil && *v < 0 {
		return fmt.Errorf("context.evict.tool_results.min_chars %d must be >= 0", *v)
	}
	if v := r.KeepLast; v != nil && (*v < 0 || *v > contextEvictMaxCalls) {
		return fmt.Errorf("context.evict.tool_results.keep_last %d out of range [0,%d]", *v, contextEvictMaxCalls)
	}
	return validateEvictToolNames("context.evict.tool_results.exclude_tools", r.ExcludeTools, false)
}

// validateEvictToolNames checks a list of `Tool` / `Tool.op` names; signed
// also allows a leading `-`.
func validateEvictToolNames(key string, names []string, signed bool) error {
	if len(names) > contextEvictMaxToolNames {
		return fmt.Errorf("%s has %d entries (at most %d)", key, len(names), contextEvictMaxToolNames)
	}
	for _, n := range names {
		name := n
		if signed {
			name = strings.TrimPrefix(name, "-")
		}
		if name == "" || len(n) > contextEvictMaxToolNameLen || strings.ContainsAny(name, " \t\r\n") || strings.HasPrefix(name, "-") {
			return fmt.Errorf("%s entry %q invalid (want a tool name, or Tool.op)", key, n)
		}
	}
	return nil
}

// AutoPolicy is the automatic policy with its defaults filled in; on is false
// when the block does not ask for it.
func (e *ContextEvict) AutoPolicy() (p ContextEvictAutoPolicy, on bool) {
	if e == nil || e.ToolResults == nil {
		return p, false
	}
	r := e.ToolResults
	p = ContextEvictAutoPolicy{OlderThanCalls: ContextEvictDefaultOlderThanCalls,
		MinChars: ContextEvictDefaultMinChars, KeepLast: ContextEvictDefaultKeepLast, ExcludeTools: r.ExcludeTools}
	if r.OlderThanCalls != nil {
		p.OlderThanCalls = *r.OlderThanCalls
	}
	if r.MinChars != nil {
		p.MinChars = *r.MinChars
	}
	if r.KeepLast != nil {
		p.KeepLast = *r.KeepLast
	}
	return p, true
}

// ContextEvictAutoPolicy is ContextEvictToolResults resolved.
type ContextEvictAutoPolicy struct {
	OlderThanCalls int
	MinChars       int
	KeepLast       int
	ExcludeTools   []string
}

// DedupeSame reports whether a repeated call's identical result is replaced
// by a pointer to the earlier copy: on with the block unless turned off.
func (e *ContextEvict) DedupeSame() bool {
	return e != nil && (e.Duplicates == nil || *e.Duplicates)
}

// DedupeChanged reports whether a repeated read's changed result evicts the
// earlier one.
func (e *ContextEvict) DedupeChanged() bool {
	return e != nil && e.DuplicatesChanged != nil && *e.DuplicatesChanged
}

// Context mode values.
const (
	ContextModeAppend   = "append"
	ContextModeRecap    = "recap"
	ContextModeStateful = "stateful"
	// ContextModeAuto tier-routes at run start (RFC CR): the resolved provider
	// picks the concrete mode — a local backend → recap, a frontier API →
	// stateful. Opt-in (an agent with no context block stays append, byte-
	// identical); an explicit recap/stateful still wins.
	ContextModeAuto = "auto"
)

// Context defaults — applied at use-time when a field is unset (never baked into
// the struct, so an unset field stays nil and the content hash stays byte-stable).
const (
	ContextDefaultKeepLastN       = 6
	ContextDefaultReasoning       = "recap"
	ContextDefaultRecapMaxChars   = 512
	ContextDefaultAutoRecapAtPct  = 80
	ContextDefaultOnInvalidPatch  = "retry"
	ContextDefaultMaxPatchRetries = 2
)

// IsZero reports whether no context field is set (collapse to nil → byte-stable
// content hashes for agents that don't configure a context block).
func (c *Context) IsZero() bool {
	return c == nil || (c.Mode == nil && c.KeepLastN == nil && c.Reasoning == nil &&
		c.RecapMaxChars == nil && c.AutoRecapAtPct == nil &&
		len(c.StateSchema) == 0 && c.OnInvalidPatch == nil && c.MaxPatchRetries == nil &&
		c.Recall == nil && c.HarvestToMemory == nil && c.Model == nil && c.Evict == nil)
}

// Clone deep-copies (every field is a pointer) so a merge never aliases an input.
func (c *Context) Clone() *Context {
	if c == nil {
		return nil
	}
	out := &Context{}
	if c.Mode != nil {
		v := *c.Mode
		out.Mode = &v
	}
	if c.KeepLastN != nil {
		v := *c.KeepLastN
		out.KeepLastN = &v
	}
	if c.Reasoning != nil {
		v := *c.Reasoning
		out.Reasoning = &v
	}
	if c.RecapMaxChars != nil {
		v := *c.RecapMaxChars
		out.RecapMaxChars = &v
	}
	if c.AutoRecapAtPct != nil {
		v := *c.AutoRecapAtPct
		out.AutoRecapAtPct = &v
	}
	out.StateSchema = cloneAnyMap(c.StateSchema)
	if c.OnInvalidPatch != nil {
		v := *c.OnInvalidPatch
		out.OnInvalidPatch = &v
	}
	if c.MaxPatchRetries != nil {
		v := *c.MaxPatchRetries
		out.MaxPatchRetries = &v
	}
	if c.Recall != nil {
		v := *c.Recall
		out.Recall = &v
	}
	if c.HarvestToMemory != nil {
		v := *c.HarvestToMemory
		out.HarvestToMemory = &v
	}
	if c.Model != nil {
		v := *c.Model
		out.Model = &v
	}
	out.Evict = c.Evict.Clone()
	return out
}

// cloneAnyMap deep-copies a parsed JSON/YAML object via a JSON round-trip. Used
// for the Context.StateSchema so a fork/merge never aliases the operator's map.
// Returns nil for a nil/empty map (keeps IsZero + the content-hash collapse stable).
func cloneAnyMap(m map[string]any) map[string]any {
	if len(m) == 0 {
		return nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		return nil
	}
	return out
}

// MergeContext overlays `over` onto `base` PER FIELD — a field set in `over`
// wins, an unset field keeps `base`'s value. Drives the AgentDef fork overlay,
// the per-run override, AND the spawn precedence blend (a child fills the gaps
// its parent left unset: MergeContext(childDef, parentSparse)). Returns nil only
// when both inputs are empty; never aliases either input.
func MergeContext(base, over *Context) *Context {
	if base.IsZero() && over.IsZero() {
		return nil
	}
	out := base.Clone()
	if out == nil {
		out = &Context{}
	}
	if over == nil {
		return out
	}
	if over.Mode != nil {
		v := *over.Mode
		out.Mode = &v
	}
	if over.KeepLastN != nil {
		v := *over.KeepLastN
		out.KeepLastN = &v
	}
	if over.Reasoning != nil {
		v := *over.Reasoning
		out.Reasoning = &v
	}
	if over.RecapMaxChars != nil {
		v := *over.RecapMaxChars
		out.RecapMaxChars = &v
	}
	if over.AutoRecapAtPct != nil {
		v := *over.AutoRecapAtPct
		out.AutoRecapAtPct = &v
	}
	// StateSchema replaces wholesale (a schema override is not a per-key merge).
	if len(over.StateSchema) > 0 {
		out.StateSchema = cloneAnyMap(over.StateSchema)
	}
	if over.OnInvalidPatch != nil {
		v := *over.OnInvalidPatch
		out.OnInvalidPatch = &v
	}
	if over.MaxPatchRetries != nil {
		v := *over.MaxPatchRetries
		out.MaxPatchRetries = &v
	}
	if over.Recall != nil {
		v := *over.Recall
		out.Recall = &v
	}
	if over.HarvestToMemory != nil {
		v := *over.HarvestToMemory
		out.HarvestToMemory = &v
	}
	if over.Model != nil {
		v := *over.Model
		out.Model = &v
	}
	if over.Evict != nil {
		out.Evict = out.Evict.merged(over.Evict)
	}
	return out
}

// HarvestToMemoryEnabled reports whether the resolved context policy opts into
// persistent-memory harvest (banking evicted spans for the consolidator). nil
// context / unset field = off, so the default distillation path is unchanged.
func HarvestToMemoryEnabled(c *Context) bool {
	return c != nil && c.HarvestToMemory != nil && *c.HarvestToMemory
}

// Validate checks per-field bounds. Returns a descriptive error naming the field.
func (c *Context) Validate() error {
	if c == nil {
		return nil
	}
	if c.Mode != nil {
		switch *c.Mode {
		case ContextModeAppend, ContextModeRecap, ContextModeStateful, ContextModeAuto:
			// ok
		default:
			return fmt.Errorf("context.mode %q invalid (want append|recap|stateful|auto)", *c.Mode)
		}
	}
	if c.KeepLastN != nil && *c.KeepLastN < 0 {
		return fmt.Errorf("context.keep_last_n %d must be >= 0", *c.KeepLastN)
	}
	if c.Reasoning != nil {
		switch *c.Reasoning {
		case "recap", "drop", "keep":
			// ok
		default:
			return fmt.Errorf("context.reasoning %q invalid (want recap|drop|keep)", *c.Reasoning)
		}
	}
	if c.RecapMaxChars != nil && *c.RecapMaxChars < 0 {
		return fmt.Errorf("context.recap_max_chars %d must be >= 0", *c.RecapMaxChars)
	}
	if c.AutoRecapAtPct != nil && (*c.AutoRecapAtPct < 50 || *c.AutoRecapAtPct > 95) {
		return fmt.Errorf("context.autorecap_at_pct %d out of range [50,95]", *c.AutoRecapAtPct)
	}
	if c.OnInvalidPatch != nil {
		switch *c.OnInvalidPatch {
		case "retry", "fail":
			// ok
		default:
			return fmt.Errorf("context.on_invalid_patch %q invalid (want retry|fail)", *c.OnInvalidPatch)
		}
	}
	if c.MaxPatchRetries != nil && *c.MaxPatchRetries < 0 {
		return fmt.Errorf("context.max_patch_retries %d must be >= 0", *c.MaxPatchRetries)
	}
	if err := c.Evict.Validate(); err != nil {
		return err
	}
	// A state_schema, when given, must be a JSON-Schema object ("type":"object"
	// with a properties map). The runtime validates patches against the subset the
	// hand-rolled validator supports; a malformed schema is a config error, not a
	// silent no-op. Only meaningful in stateful mode, but validated whenever set.
	if len(c.StateSchema) > 0 {
		if t, _ := c.StateSchema["type"].(string); t != "" && t != "object" {
			return fmt.Errorf("context.state_schema type %q unsupported (top level must be object)", t)
		}
		if props, ok := c.StateSchema["properties"]; ok {
			if _, ok := props.(map[string]any); !ok {
				return fmt.Errorf("context.state_schema properties must be an object")
			}
		}
	}
	return nil
}

// DefaultMemoryInjectMaxTokens is the fallback cap on {{memory:...}}-injected
// system-prompt content when an agent leaves memory_inject_max_tokens unset (0).
// Applied at use-time (not baked into config) so 0 stays byte-stable in the
// content hash.
const DefaultMemoryInjectMaxTokens = 1024

// DefaultMemoryIndexMaxBytes is the fallback soft cap on the /memory/index
// document surfaced to the agent via the memory protocol when an agent leaves
// memory_index_max_bytes unset (0). Applied at use-time so 0 stays byte-stable
// in the content hash. It is agent-maintained guidance, not a hard enforcement.
const DefaultMemoryIndexMaxBytes = 24576

// CoreBlock is one RFC BL P1 core-memory-block attachment. Its value is a
// reserved KV Memory entry `core/<label>` in the block's scope, rendered into
// the system prompt as reference data via the {{memory:core_blocks}} expander.
type CoreBlock struct {
	// Label names the block; the backing Memory key is `core/<label>`. Must be
	// a non-empty single path segment (no `/`, no whitespace).
	Label string `json:"label" yaml:"label"`
	// Scope is where the block's value lives: agent | user | tenant. agent-scope
	// blocks are private to the agent and never cross a spawn boundary.
	Scope string `json:"scope,omitempty" yaml:"scope"`
	// LimitBytes caps an AGENT write to this block (bytes of the JSON value); 0
	// = no per-block cap (the scope-wide memory_quota_bytes still applies). An
	// over-cap agent write is refused, mirroring the quota refusal.
	LimitBytes int `json:"limit_bytes,omitempty" yaml:"limit_bytes"`
	// ReadOnly marks the block operator-authored: the agent's Memory writes to
	// it are refused entirely (the operator seeds it out-of-band).
	ReadOnly bool `json:"read_only,omitempty" yaml:"read_only"`
}

// validCoreBlockScopes is the closed set of core-block scopes. tenant is
// accepted (forward-compat) though it resolves to empty in P1.
var validCoreBlockScopes = map[string]bool{"agent": true, "user": true, "tenant": true}

// ContextPluginSpec is one entry in the runtime-wide context-transform plugin
// chain (RFC Z / F43). `Name` selects a built-in transformer from the
// contextplugin registry (the only built-in today is "redact"). The chain runs
// in declared order on a COPY of the outbound LLM request. This is plain
// config data (no behaviour) so the config package stays free of a dependency
// on the contextplugin/providers transform layer.
type ContextPluginSpec struct {
	// Name selects the built-in transformer (e.g. "redact"). Required.
	Name string `json:"name" yaml:"name"`
	// Enabled toggles this entry. nil/true = on; an explicit false leaves the
	// entry in the config (documented intent) but skips building it.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// RedactToolInput (redact plugin only): also scrub tool_use inputs in the
	// outbound request, not just text blocks. nil/false = text only.
	RedactToolInput *bool `json:"redact_tool_input,omitempty" yaml:"redact_tool_input,omitempty"`
}

// IsEnabled reports whether this spec should be built (nil Enabled = on).
func (s ContextPluginSpec) IsEnabled() bool { return s.Enabled == nil || *s.Enabled }

// knownContextPluginNames mirrors the internal/contextplugin registry for
// load-time validation (config can't import contextplugin — cycle). Keep in
// sync when a built-in plugin is added.
var knownContextPluginNames = map[string]bool{"redact": true}

// AgentInterruptionACL is the per-agent Interruption tool policy.
// Three fields:
//
//   - Enabled is now OPTIONAL. Listing the `Interruption` tool in the agent's
//     `tools` allowlist enables the tool automatically (that default-deny grant
//     is the opt-in — interruptionPolicyForAgent derives Enabled from tool
//     presence). Setting Enabled: true still works and additionally enables it
//     even without the tool listed (unusual). It no longer needs to be paired
//     with the tool — that redundant gate caused live "not enabled" errors.
//   - Kinds is the allowlist of interrupt kinds this agent may
//     create. Currently only "question" is supported. Empty (when
//     the tool is enabled) defaults to ["question"]. Future "pause" /
//     "wait_until" / "approval" kinds land here as additive opt-ins
//     without a yaml shape change.
//   - MaxPending caps simultaneous pending interrupts on a single
//     run. 0 = use the operator's global default
//     (LOOMCYCLE_INTERRUPTION_MAX_PENDING_PER_RUN). The lower of
//     the agent and operator caps wins.
type AgentInterruptionACL struct {
	// json tags mirror the yaml so the substrate (agentdef overlay /
	// register_agent) JSON shape is clean snake_case — the yaml-load path is
	// unaffected.
	Enabled    bool     `yaml:"enabled" json:"enabled,omitempty"`
	Kinds      []string `yaml:"kinds" json:"kinds,omitempty"`
	MaxPending int      `yaml:"max_pending" json:"max_pending,omitempty"`
}

// Channel is one operator-declared channel in the top-level
// `channels:` block. Operators must declare a channel explicitly
// before any agent yaml may grant publish/subscribe on it — there
// is no auto-creation. The fields here set per-channel defaults
// (overridable per-publish-call where it makes sense):
//
//   - Scope is the channel's cursor-isolation axis. Re-uses the
//     Memory vocabulary (agent / user) plus a new "global" scope
//     for cross-tenant fan-out (a global channel has ONE cursor
//     for the whole channel, regardless of which agent or user
//     reads from it).
//   - DefaultTTL is the per-message TTL in seconds applied when the
//     publish call doesn't supply one. Zero = no default (message
//     lives until the operator runs a manual purge or hits
//     MaxMessages).
//   - MaxMessages is the bounded-storage cap. When a publish would
//     push the per-(channel, scope, scope_id) count past this
//     value, the OLDEST rows are trimmed inside the same txn
//     (lossy-on-overflow per the v0.8.4 RFC — publishers never
//     block). Zero = unbounded.
//   - Semantic is "queue" or "broadcast" — informational only at
//     the storage level (the wire shape is identical). The tool
//     surface uses it for documentation and to warn at boot when
//     an ACL pattern looks wrong for the semantic (e.g. multiple
//     subscribers on a queue-shaped channel with the same scope
//     will compete for messages).
//
// Volume is one entry in the top-level `volumes:` map (RFC AH Phase 1)
// — a named filesystem root plus its access mode. It is the root the
// file/exec tools resolve paths against; an agent binds to a set of
// these by name via AgentDef.Volumes.
//
// Trust posture: static volumes are OPERATOR-AUTHORED (the same trust
// the legacy jail roots carry) and may map anywhere on disk, but the
// path MUST already exist + be a directory (validated at config-load —
// the runtime never creates a static volume). The dynamic, confined,
// auto-provisioned VolumeDef substrate is Phase 2, not in this struct.
type Volume struct {
	// Path is the absolute-or-relative directory root. Resolved to an
	// absolute path at config-load and validated to exist + be a dir.
	Path string `yaml:"path"`
	// Mode is "rw" (read+write) or "ro" (read-only). Empty defaults to
	// "rw" — validated to one of the two. Write/Edit/NotebookEdit require
	// "rw"; Read/Glob/Grep operate on either.
	Mode string `yaml:"mode"`
	// Default marks this volume as the one a tool call uses when it omits
	// the `volume` argument. At most one volume may set this (validated).
	Default bool `yaml:"default"`
	// DynamicRoot marks this static volume as the parent under which the
	// RFC AH Phase 2a dynamic VolumeDef substrate provisions per-tenant
	// directories (`<path>/<tenant-segment>/<name>`). At most ONE static
	// volume may set this (validated). When no volume sets it, `VolumeDef
	// create` refuses — there is no operator-blessed root to confine
	// dynamic volumes inside. The dynamic root itself must (already) exist
	// + be a directory, exactly like any static volume; a dynamic volume's
	// mode (ro/rw) is caller-chosen, independent of the root's mode.
	DynamicRoot bool `yaml:"dynamic_root"`
	// Downloads opens the volume's files to GET /v1/volumes/{volume}/files/
	// (RFC HS S2, D5). Off by default: a static volume may map any host path
	// and is shared by every tenant, and the tenant-operator baseline allows
	// every verb on volume:*, so the access rules alone would open it to
	// every tenant operator; this flag is the operator's own consent per
	// volume. Refused beside dynamic_root, and on a volume whose path holds
	// the dynamic root or is inside it (either would open tenants' dynamic
	// volumes under a name every tenant shares).
	Downloads bool `yaml:"downloads"`
}

// ReadOnly reports whether this volume is read-only. Empty Mode (the
// default) is read+write; only an explicit "ro" is read-only. Mode is
// validated to {rw, ro, ""} at config-load, so a non-empty non-"ro"
// value here is already "rw".
func (v Volume) ReadOnly() bool { return v.Mode == "ro" }

type Channel struct {
	Scope       string `yaml:"scope"`
	DefaultTTL  int    `yaml:"default_ttl"`
	MaxMessages int    `yaml:"max_messages"`
	Semantic    string `yaml:"semantic"`

	// Description is an operator-visible documentation field. Not
	// used by the substrate; pure metadata surfaced in /v1/_channels
	// listings + the Web UI. Empty is fine — existing yaml without
	// a description loads unchanged. Added in v0.11.5 alongside
	// runtime channel CRUD; runtime-declared channels also carry
	// this field.
	Description string `yaml:"description"`

	// v0.8.6 system channels:
	//
	// Publisher restricts who may publish to this channel:
	//   - "" (default) — agents may publish if their ACL allows;
	//     admin endpoint may publish (bearer-authed).
	//   - "system" — agent ACL publishes are REFUSED. Only
	//     loomcycle's internal Go publisher AND the admin endpoint
	//     (POST /v1/_channels/_system/{name}/publish) may publish.
	//     Used for heartbeats, runtime-state, provider-events.
	//
	// Period sets the cadence for system-driven cadence publishes
	// (heartbeats). Required when Publisher == "system" AND the
	// channel name is NOT in the hard-coded event-driven set (see
	// eventDrivenSystemChannels in validate()). Parsed as a Go
	// time.Duration string (e.g. "1m", "5m", "1h") via the
	// PeriodDuration() helper. Empty string when not declared.
	//
	// Channel names starting with `_system/` are reserved — only
	// operator yaml may declare them; agents may subscribe (if their
	// ACL allows) but may not publish regardless of Publisher value.
	Publisher string `yaml:"publisher"`
	Period    string `yaml:"period"`

	// Hold turns the channel into a BREAKPOINT: a publish is stored but
	// never delivered and never wakes a subscriber, until an operator (or
	// an agent with publish rights) releases it — `Channel op=release`, or
	// POST /v1/_channels/{name}/release.
	//
	// A held message keeps its TTL, so a hold never becomes a way to keep a
	// message past the retention its publisher declared, and overflow trims
	// the oldest exactly as on any other channel.
	//
	// Why an operator wants this: a workflow whose stages are wired through
	// channels can be single-stepped by holding one of them — the wave
	// upstream runs, its results queue, and nothing downstream starts until
	// a human says go. Default false: every existing channel delivers as
	// before.
	Hold bool `yaml:"hold"`

	// Hooks decide on each message published to the channel, by anyone,
	// before any reader sees it: release it (as it is, or rewritten), drop
	// it, or hold it for a person. `channel_publish` is the only event; its
	// entries are HookDef names or inline webhooks, run in order. A hold on
	// the same channel applies to what the hooks release.
	Hooks hooks.EventHooks `yaml:"hooks"`

	// Webhooks are the outbound webhooks each message published to the
	// channel is delivered to (RFC HX §5A), through the outbox. A static
	// channel's bindings are checked for shape and scope at load only: the
	// webhooks are runtime definitions, so a name that does not resolve, or
	// a param the definition refuses, is found by the forwarder and recorded
	// per message as a refused delivery.
	Webhooks []ChannelWebhook `yaml:"webhooks"`
}

// HasHooks reports whether the channel carries any channel_publish hook.
func (c Channel) HasHooks() bool { return len(c.Hooks[hooks.PhaseChannelPublish]) > 0 }

// PeriodDuration parses Period as a Go time.Duration. Returns 0 + nil
// when Period is empty; an error when the string is non-parseable.
func (c Channel) PeriodDuration() (time.Duration, error) {
	if c.Period == "" {
		return 0, nil
	}
	return time.ParseDuration(c.Period)
}

// AgentChannelACL carries the per-agent publish / subscribe
// allowlists for the v0.8.4 Channel tool. Empty Publish / Subscribe
// means no access on that side — the tool surfaces a typed refusal.
type AgentChannelACL struct {
	// json tags mirror the yaml so the substrate (agentdef overlay /
	// register_agent) JSON shape is clean snake_case — yaml-load is unaffected.
	Publish   []string `yaml:"publish" json:"publish,omitempty"`
	Subscribe []string `yaml:"subscribe" json:"subscribe,omitempty"`
	// Listen is the channels a run of this agent may listen to (RFC HL §1):
	// whoever may publish there can start a turn in the run, so it is an
	// allowlist of its own, never implied by Subscribe. Matched like the
	// other two (an exact name or a trailing "/*").
	Listen []string `yaml:"listen" json:"listen,omitempty"`
}

// ScheduledRun is one entry in the v1.x RFC E `scheduled_runs:` yaml
// block. Two entry styles share this shape; the validator picks the
// path by inspecting `UserID`:
//
//   - TEMPLATE (UserID empty): orchestrators fork per user via the
//     ScheduleDef tool; the template supplies the agent + prompt +
//     per-tier cron defaults + required_credentials manifest.
//   - STANDALONE (UserID set): operator-owned periodic cron with
//     explicit identity. `UserCredentialsFromEnv` resolves
//     per-credential bearers from the env allowlist at boot.
//
// See rfcs/scheduled-agent-runs.md and `Context.help scheduled-runs`.
type ScheduledRun struct {
	// Delivery is WHAT a tick does. "" / "run" (the default) invokes the
	// agent, which is every schedule that existed before this field. "channel"
	// publishes to Channel and starts NO run — a cadence signal, symmetric
	// with the `delivery: channel` a Webhook already has. "team" starts a
	// detached walk of Team with Vars and Input, and starts no agent run of
	// its own.
	//
	// Why a tick without a run: a workflow driven off a channel needs a clock,
	// and today reaching a channel on a cron means burning an agent run whose
	// only job is to publish. That costs a model call and a run row for a
	// message the scheduler could write itself.
	//
	// A channel tick carries the schedule name, the fire time, and this def's
	// Metadata as its payload — Metadata being the operator-authored non-secret
	// structured data already on the def, and the only thing there is to say
	// when no agent ran.
	Delivery string `yaml:"delivery"`

	// Channel is the publish target for delivery=channel. Required there,
	// forbidden otherwise. Resolved at the channel's DECLARED scope, the same
	// as an on_complete channel.publish hook.
	Channel string `yaml:"channel"`

	// Team is the team whose walk a delivery=team tick starts. Required
	// there, forbidden otherwise. Teams are runtime definitions, so whether
	// it exists is known only when the tick fires — in the schedule's own
	// tenant (TenantID).
	Team string `yaml:"team"`

	// Vars are the walk's variable values for delivery=team: name → literal
	// text, exactly what a caller passes when starting the walk by hand. Only
	// names the team declares are accepted, which is checked at fire.
	Vars map[string]string `yaml:"vars"`

	// Input is the optional literal input a delivery=team walk starts with.
	Input string `yaml:"input"`

	// DocumentSync is the delivery=sync target (RFC IC P4): a bound document
	// or folder a tick syncs instead of starting a run. Required there,
	// forbidden otherwise.
	DocumentSync *TriggerDocumentSync `yaml:"document_sync"`

	// Agent is the agent name to invoke. Must resolve via lookup.Agent
	// (static cfg.Agents or substrate). Required for delivery=run.
	Agent string `yaml:"agent"`

	// Prompt is the input segments. Operators typically use
	// `trusted-text` here. Required.
	Prompt []ScheduledRunSegment `yaml:"prompt"`

	// Schedule is the cron expression (standard 5-field form per
	// `robfig/cron/v3`'s ParseStandard). For STANDALONE entries this
	// is required; for TEMPLATE entries it's optional (replaced by
	// UserTierSchedules per-tier defaults).
	Schedule string `yaml:"schedule"`

	// UserTierSchedules is the per-tier cron map for TEMPLATE entries.
	// Keys are operator-named tiers ("low" / "middle" / "high" /
	// operator-defined); values are cron expressions. Forks pick a
	// tier via the ScheduleDef fork op's `tier` overlay field, OR
	// supply an explicit `schedule` override.
	//
	// Mutually exclusive with `Schedule:` — a template can't fix one
	// cron AND offer per-tier defaults.
	UserTierSchedules map[string]string `yaml:"user_tier_schedules"`

	// RequiredCredentials lists the credential KEYS that forks must
	// populate in `user_credentials`. The fork op refuses with a
	// loud `ErrCredentialsIncomplete` if any required key is missing.
	// Names map to mcp_servers.<name> by convention; see
	// `Context.help per-run-credentials` (RFC F).
	RequiredCredentials []string `yaml:"required_credentials"`

	// Timezone is the cron-interpretation tz (IANA name, e.g.
	// "Europe/Berlin"). Empty defaults to UTC. Per RFC E sharp edge.
	Timezone string `yaml:"timezone"`

	// Enabled is the operator-yaml kill-switch. False = the sweeper
	// skips this schedule entirely without removing the entry. Useful
	// for staged rollouts + emergency disable.
	Enabled bool `yaml:"enabled"`

	// CatchUpMax is how many missed slots a schedule runs after an outage,
	// a pause, or a run that outlived several slots (RFC DZ). 0 (default):
	// the missed slots collapse into one fire, the rest counted as dropped.
	// N: the newest N run in slot order, each knowing its slot (slot_at);
	// under concurrency_policy allow up to N of them at once. At most
	// MaxScheduleCatchUp.
	CatchUpMax int `yaml:"catch_up_max"`

	// MaxFires bounds the schedule's LIFETIME fire count (RFC S / F36).
	// 0 (default) = fire indefinitely until retired; N > 0 = the sweeper
	// auto-retires the def after its Nth fire (1 = one-shot). Fires of any
	// status count (a wedged schedule still retires); catch-up fires count
	// too — it's a hard lifetime cap regardless of cadence.
	MaxFires int `yaml:"max_fires"`

	// ConcurrencyPolicy is what a slot does when the schedule's previous run
	// (or walk) is still going (RFC DZ): forbid (default — skip the slot,
	// recorded as skipped_overlap, not counted toward max_fires), allow
	// (start another), or replace (cancel the running one, then start).
	// Refused on delivery: channel, which starts nothing.
	ConcurrencyPolicy string `yaml:"concurrency_policy"`

	// UserID is the run's identity anchor for STANDALONE entries.
	// Empty = TEMPLATE entry (orchestrators fork with their per-user
	// identity supplied via the ScheduleDef tool overlay).
	UserID string `yaml:"user_id"`

	// UserCredentialsFromEnv maps credential KEYS to env-var names
	// for STANDALONE entries. The env var must be in the LOOMCYCLE_*
	// allowlist (validated at config-load). Templates set their
	// credentials via fork-time overlay; STANDALONE schedules use
	// this env-indirection escape valve.
	UserCredentialsFromEnv map[string]string `yaml:"user_credentials_from_env"`

	// UserBearer is the fired run's bearer, "$cred:<name>" only: resolved
	// for each MCP request, for that server's URL (trigger_bearer.go).
	UserBearer string `yaml:"user_bearer"`

	// OnComplete is the closed-set delivery hooks fired after a
	// successful run. Kinds: channel.publish, mcp.call, memory.set.
	// Operator-yaml authoring. Runtime hooks added via the admin HTTP
	// surface live in the substrate state, not here.
	OnComplete []ScheduledRunHook `yaml:"on_complete"`

	// Metadata is NON-SECRET structured metadata passed to the agent as
	// TRUSTED (operator-authored) via RunInput.Metadata. Per-fork metadata
	// (e.g. a different repo per fork) falls out of the overlay naturally.
	// Not for secrets — those use UserCredentials / user_credentials_from_env.
	Metadata map[string]any `yaml:"metadata"`

	// TenantID is the tenant the fired run EXECUTES as (RFC N follow-up).
	// It flows to RunInput.TenantID, so the run resolves that tenant's
	// agents/skills/MCP and isolates its memory/runs. "" = shared/default
	// (no tenant scoping). Operator-authored (def content), never inbound.
	TenantID string `json:"tenant_id,omitempty" yaml:"tenant_id"`
}

// ScheduledRunSegment mirrors the loop.PromptSegment wire shape but
// stays in the config layer to avoid a circular import. The runtime
// converts at sweeper-fire time.
type ScheduledRunSegment struct {
	Role    string                       `yaml:"role"`
	Content []ScheduledRunSegmentContent `yaml:"content"`
}

// ScheduledRunSegmentContent mirrors the loop.PromptSegmentContent wire shape.
type ScheduledRunSegmentContent struct {
	Type string `yaml:"type"`
	Text string `yaml:"text"`
	// Kind labels an untrusted-block's source, as `kind` on a run's segments
	// (e.g. "code", kept exactly as written). Empty is "untrusted".
	Kind string `yaml:"kind,omitempty"`
}

// ScheduledRunHook is one entry in OnComplete. Kind is enum-restricted
// at validation time (`channel.publish` / `mcp.call` / `memory.set`).
// The remaining fields are kind-specific; the dispatcher consults Kind
// to know which fields to read. JSON-as-yaml shape (operators can use
// inline yaml shortcuts).
type ScheduledRunHook struct {
	Kind    string                 `yaml:"kind"`
	Channel string                 `yaml:"channel"` // for kind=channel.publish
	Server  string                 `yaml:"server"`  // for kind=mcp.call
	Tool    string                 `yaml:"tool"`    // for kind=mcp.call
	Scope   string                 `yaml:"scope"`   // for kind=memory.set
	Key     string                 `yaml:"key"`     // for kind=memory.set
	Args    map[string]interface{} `yaml:"args"`    // for kind=mcp.call
	Payload map[string]interface{} `yaml:"payload"` // for kind=channel.publish + memory.set value
	// IncludeResult (kind=channel.publish only, RFC HR D17) adds the run's
	// final output to the published message as `result` (see
	// internal/hookresult). Off by default, so an existing hook publishes
	// exactly what it did. The json tag is explicit because a WebhookDef
	// stores this struct as JSON with its keys checked as written: the
	// untagged fields above are read in any case, and Go would not find
	// "include_result" for this one by case-folding.
	IncludeResult bool `yaml:"include_result,omitempty" json:"include_result,omitempty"`
}

// A2AServerCard is one entry in the v1.x RFC G `a2a_server_cards:`
// yaml block. It declares which loomcycle agents are exposed over the
// A2A protocol + the AgentCard metadata served at the peer-facing
// well-known URI. Field set + yaml tags MUST mirror the tool-layer
// mergedA2AServerCardDef + lookup.SubstrateA2AServerCardDef shapes; a
// 3-way drift test pins parity.
type A2AServerCard struct {
	Name            string                `yaml:"name"`
	Description     string                `yaml:"description"`
	Provider        A2AServerCardProvider `yaml:"provider"`
	Capabilities    A2AServerCardCaps     `yaml:"capabilities"`
	ExposedAgents   []A2AExposedAgent     `yaml:"exposed_agents"`
	SecuritySchemes []A2ASecurityScheme   `yaml:"security_schemes"`
	// SignWithKeyEnv names the env var holding the per-tenant signing
	// key used to sign the served AgentCard. The env-allowlist check
	// is enforced at card-serving time (a later slice), NOT here.
	SignWithKeyEnv string `yaml:"sign_with_key_env"`
}

// A2AServerCardProvider mirrors the AgentCard `provider` block.
type A2AServerCardProvider struct {
	Organization string `yaml:"organization"`
	URL          string `yaml:"url"`
}

// A2AServerCardCaps mirrors the AgentCard `capabilities` block.
type A2AServerCardCaps struct {
	Streaming         bool `yaml:"streaming"`
	PushNotifications bool `yaml:"push_notifications"`
	ExtendedAgentCard bool `yaml:"extended_agent_card"`
}

// A2AExposedAgent declares one loomcycle agent exposed as an A2A skill.
type A2AExposedAgent struct {
	AgentName   string   `yaml:"agent_name"`
	SkillID     string   `yaml:"skill_id"`
	SkillName   string   `yaml:"skill_name"`
	Description string   `yaml:"description"`
	Tags        []string `yaml:"tags"`
	InputModes  []string `yaml:"input_modes"`
	OutputModes []string `yaml:"output_modes"`
}

// A2ASecurityScheme mirrors one AgentCard security scheme entry. Kind
// is enum-restricted at validation time ("http"/"apiKey"/"oauth2"/"mtls").
type A2ASecurityScheme struct {
	Kind   string `yaml:"kind"`
	Scheme string `yaml:"scheme"`
}

// A2AAgent is one entry in the v1.x RFC G `a2a_agents:` yaml block. It
// declares a REMOTE A2A peer: either its well-known card URL, OR a
// direct endpoint+binding, plus the auth + expected-skills manifest.
// Field set + yaml tags MUST mirror the tool-layer mergedA2AAgentDef +
// lookup.SubstrateA2AAgentDef shapes; a 3-way drift test pins parity.
type A2AAgent struct {
	AgentCardURL     string             `yaml:"agent_card_url"`
	Endpoint         string             `yaml:"endpoint"`
	Binding          string             `yaml:"binding"`
	Auth             A2AAgentAuth       `yaml:"auth"`
	ExpectedSkills   []A2AExpectedSkill `yaml:"expected_skills"`
	VerifySignedCard bool               `yaml:"verify_signed_card"`
}

// A2AAgentAuth mirrors the remote-peer auth block. Scheme is
// enum-restricted ("http"/"apiKey"/"oauth2"/"mtls"). BearerCredentialRef
// names a key in the run's UserCredentials map.
type A2AAgentAuth struct {
	Scheme              string `yaml:"scheme"`
	BearerCredentialRef string `yaml:"bearer_credential_ref"`
}

// A2AExpectedSkill is one skill the remote peer is expected to expose.
type A2AExpectedSkill struct {
	ID       string `yaml:"id"`
	Required bool   `yaml:"required"`
}

// Webhook is one entry in the v1.x RFC H `webhooks:` yaml block. It
// declares an INBOUND HTTP webhook: how an external system reaches
// loomcycle to trigger an agent run (delivery=spawn), publish to a
// channel (delivery=channel) or start a team walk (delivery=team), plus
// the auth, rate limit, payload mapping, and on_complete hooks.
//
// Unlike the A2A config structs (yaml-only), Webhook carries BOTH json
// and yaml tags: the SAME field set backs the tool-layer merged shape
// (WH-2), which persists snake_case JSON into webhook_defs.definition.
// A 3-way drift test (yaml ↔ lookup.SubstrateWebhookDef ↔ json) pins
// parity. on_complete reuses ScheduledRunHook — the same hook shape
// ScheduleDef uses — rather than a parallel type.
// ChangeSubscription declares one outbound memory/document change-feed
// subscription (RFC CD Part C push). The engine tails the tenant's change feed,
// filters by (scope, kinds), and POSTs value-free batches to CallbackURL,
// HMAC-signed with the key named by SecretEnv. Delivery is at-least-once (a
// persisted per-subscription cursor resumes across restarts; the subscriber
// dedupes on the monotonic seq).
type ChangeSubscription struct {
	// CallbackURL is the HTTP(S) endpoint that receives the signed batch POST.
	CallbackURL string `json:"callback_url,omitempty" yaml:"callback_url"`
	// SecretEnv is the env-var NAME of the HMAC signing key (allowlist-gated,
	// like a credential env). The value is sent to no one — it signs the body,
	// carried as X-Loomcycle-Signature = hex(hmac-sha256(secret, body)), the
	// same scheme loomcycle's inbound webhook verifier checks. Empty = unsigned.
	SecretEnv string `json:"secret_env,omitempty" yaml:"secret_env"`
	// TenantID is WHICH tenant's change feed to deliver: a named tenant sees
	// only that tenant's changes. "" = the operator's feed of EVERY tenant,
	// each change naming its tenant (subscriptions are operator-declared only).
	TenantID string `json:"tenant_id,omitempty" yaml:"tenant_id"`
	// Scope, when set, filters to changes in that memory scope (agent/user/tenant).
	Scope string `json:"scope,omitempty" yaml:"scope"`
	// Kinds, when non-empty, filters to these change types. Accepts exact types
	// (memory.set, document.chunk.updated, …) OR the family shorthands "memory"
	// / "document". Empty = all changes.
	Kinds []string `json:"kinds,omitempty" yaml:"kinds"`
	// AllowPrivateHost opts this subscription's callback in to a private-network
	// address (a sibling service on the same host/tailnet). Off by default: the
	// delivery client blocks private/loopback/metadata dials (SSRF) unless the
	// operator vouches for the host here.
	AllowPrivateHost bool `json:"allow_private_host,omitempty" yaml:"allow_private_host"`
	// Disabled turns the subscription off without removing it.
	Disabled bool `json:"disabled,omitempty" yaml:"disabled"`
}

type Webhook struct {
	Enabled  bool   `json:"enabled,omitempty" yaml:"enabled"`
	Delivery string `json:"delivery,omitempty" yaml:"delivery"`
	Agent    string `json:"agent,omitempty" yaml:"agent"`
	// UserTier PINS the spawned run's user_tier (provider/model routing +
	// cost). SECURITY: it comes from this STATIC operator-authored def ONLY —
	// the inbound payload can NOT select it (a signed sender must not be able
	// to pick the most expensive tier). "" = the resolver's default tier. A
	// payload_mapping that targets user_tier is ignored (a load-time warning
	// flags it). To route different senders to different tiers, declare
	// separate webhooks.
	UserTier               string            `json:"user_tier,omitempty" yaml:"user_tier"`
	Channel                string            `json:"channel,omitempty" yaml:"channel"`
	Auth                   WebhookAuth       `json:"auth,omitempty" yaml:"auth"`
	RateLimit              WebhookRateLimit  `json:"rate_limit,omitempty" yaml:"rate_limit"`
	BodySizeLimitBytes     int               `json:"body_size_limit_bytes,omitempty" yaml:"body_size_limit_bytes"`
	UserCredentialsFromEnv map[string]string `json:"user_credentials_from_env,omitempty" yaml:"user_credentials_from_env"`
	// UserCredentials maps credential KEY → explicit bearer VALUE (RFC F),
	// parity with ScheduleDef forks. Resolved into the spawned run's
	// UserCredentials + substituted at the MCP transport. Receiver
	// precedence: env-resolved < these fork-time values < payload-projected
	// `user_credentials.<name>` (the live per-delivery token wins). NOTE: a
	// literal secret here is baked into the signed/content-hashed/snapshotted
	// def — the weaker posture vs env/payload; prefer those.
	UserCredentials map[string]string `json:"user_credentials,omitempty" yaml:"user_credentials"`
	// UserBearer is the spawned run's bearer, "$cred:<name>" only: resolved
	// for each MCP request, for that server's URL (trigger_bearer.go).
	UserBearer string `json:"user_bearer,omitempty" yaml:"user_bearer"`
	// Metadata is NON-SECRET structured metadata (repo, review policy,
	// preferred skills, …) passed to the agent as TRUSTED (def-authored) via
	// RunInput.Metadata. Not for secrets — those use UserCredentials*.
	Metadata map[string]any `json:"metadata,omitempty" yaml:"metadata"`
	// TenantID is the tenant the spawned run EXECUTES as (RFC N follow-up).
	// It flows to RunInput.TenantID so the run resolves that tenant's
	// agents/skills/MCP and isolates its memory/runs. "" = shared/default.
	// SECURITY: tenant comes from this STATIC operator-authored def ONLY —
	// NEVER from the inbound payload / payload_mapping (attacker-influenceable).
	TenantID       string              `json:"tenant_id,omitempty" yaml:"tenant_id"`
	PayloadMapping map[string]string   `json:"payload_mapping,omitempty" yaml:"payload_mapping"`
	SyncResponse   WebhookSyncResponse `json:"sync_response,omitempty" yaml:"sync_response"`
	OnComplete     []ScheduledRunHook  `json:"on_complete,omitempty" yaml:"on_complete"`
	// Provider names a forge preset (github, gitea, gitlab): defaults for
	// the auth kind and headers, the event header, the ping and the shapes
	// of the events it knows. A field the definition sets overrides it. See
	// webhook_events.go.
	Provider string `json:"provider,omitempty" yaml:"provider"`
	// EventHeader is the request header naming a delivery's event.
	EventHeader string `json:"event_header,omitempty" yaml:"event_header"`
	// Events, when set, are the only events that start anything: another
	// is answered 202 ignored, the provider's ping 200, and a listed event
	// counts only when the signed body has its shape. Unset: every
	// delivery is handled as before.
	Events []string `json:"events,omitempty" yaml:"events"`
	// EventShapes are the JSONPaths the body of a listed event must hold,
	// for an event the provider has no shape for, or in place of its.
	EventShapes map[string][]string `json:"event_shapes,omitempty" yaml:"event_shapes"`
	// Filters are conditions on the signed body every delivery must meet to
	// start anything; one that misses is answered 202 filtered. See
	// webhook_filters.go.
	Filters []WebhookFilter `json:"filters,omitempty" yaml:"filters"`
	// DedupKey lists the JSONPaths of the signed body whose values together
	// name one event: a delivery with the same values is a duplicate,
	// whatever its delivery id or bytes. See webhook_dedup.go.
	DedupKey []string `json:"dedup_key,omitempty" yaml:"dedup_key"`
	// DedupTTLSeconds is how long a dedup_key is held: 0 is 7 days, and the
	// most is 90.
	DedupTTLSeconds int `json:"dedup_ttl_seconds,omitempty" yaml:"dedup_ttl_seconds"`
	// RequireKnownUser refuses a delivery whose mapped user_id is not an
	// active user of TenantID. Off, the name is a label nobody checks.
	RequireKnownUser bool `json:"require_known_user,omitempty" yaml:"require_known_user"`
	// ActAsUser makes a delivery's run act as its mapped user: a $cred: it
	// resolves is looked up in that user's own scope too, and the user's
	// access rules bind it beside the author's. Implies RequireKnownUser.
	// Only operator yaml and an admin outside a run may set it. See
	// CheckWebhookActAsUser.
	ActAsUser bool `json:"act_as_user,omitempty" yaml:"act_as_user"`
	// ActAsUsers, when set, are the only users ActAsUser accepts.
	ActAsUsers []string `json:"act_as_users,omitempty" yaml:"act_as_users"`
	// DefID is the stored version this was read from, for an audit record;
	// "" for operator yaml. Set by the lookup, never read from a definition.
	DefID string `json:"-" yaml:"-"`
	// DefCreatedAt is when that version, and so its ACLOwner, was written.
	DefCreatedAt time.Time `json:"-" yaml:"-"`
	// Team is the team whose walk a delivery=team webhook starts, detached,
	// with the raw request body as its input. Looked up in TenantID only, when
	// a delivery arrives (teams are runtime definitions).
	Team string `json:"team,omitempty" yaml:"team"`
	// Vars fill the walk's variables for delivery=team: name → strict-subset
	// JSONPath into the delivery's body (the payload_mapping dialect). A path
	// the body does not have leaves that variable at the team's default. The
	// projected value is UNTRUSTED text and is checked like any value a caller
	// supplies at start; one that fails refuses the delivery.
	Vars map[string]string `json:"vars,omitempty" yaml:"vars"`
	// DocumentSync is the delivery=sync target (RFC IC P4): a bound document
	// or folder a delivery syncs instead of starting a run. The target is the
	// definition's only; nothing in the payload reaches it.
	DocumentSync *TriggerDocumentSync `json:"document_sync,omitempty" yaml:"document_sync"`
	// OperatorKeyRestricted is the RFC AX negative permission bit. For a DYNAMIC
	// WebhookDef it is CAPTURED from the authoring principal (server authority);
	// the receiver copies it into RunInput so the fired run keeps its creator's
	// operator-key restriction. A static operator-authored yaml webhook leaves it
	// false (the operator is unrestricted). Flows write→read→consumer alongside
	// TenantID; drift-tested against mergedWebhookDef / SubstrateWebhookDef.
	OperatorKeyRestricted bool `json:"operator_key_restricted,omitempty" yaml:"operator_key_restricted"`
	// Isolated is the RFC BX P2b confinement bit. For a DYNAMIC WebhookDef it is
	// CAPTURED from the authoring principal (server authority); the receiver copies
	// it into RunInput so the fired run keeps its creator's confinement. A static
	// operator-authored yaml webhook leaves it false (the operator is unconfined).
	// Flows write→read→consumer alongside OperatorKeyRestricted; drift-tested
	// against mergedWebhookDef / SubstrateWebhookDef.
	Isolated bool `json:"isolated,omitempty" yaml:"isolated"`
	// ACLOwner is, for a DYNAMIC WebhookDef, the author whose access-control set
	// (RFC EY) binds each delivery's run (RFC EZ §1.5), captured at create/fork
	// (server authority). Never operator yaml (yaml:"-"): a static webhook has
	// no owner and fires as before. Drift-tested against mergedWebhookDef /
	// SubstrateWebhookDef.
	ACLOwner *authz.SubjectRef `json:"acl_owner,omitempty" yaml:"-"`
	// CaptureDisabled is set only on a DYNAMIC WebhookDef that a snapshot
	// restore brought back without its literal user_credentials (they never
	// travel). Server authority, never operator yaml (yaml:"-"): the receiver
	// treats a marked def as disabled whatever Enabled says, until a fork
	// re-supplies every listed key. Drift-tested against mergedWebhookDef /
	// SubstrateWebhookDef.
	CaptureDisabled *WebhookCaptureDisabled `json:"capture_disabled,omitempty" yaml:"-"`
}

// WebhookCaptureDisabled lists the credential keys a snapshot stripped from a
// webhook def and a fork has not yet re-supplied.
type WebhookCaptureDisabled struct {
	StrippedCredentials []string `json:"stripped_credentials,omitempty" yaml:"-"`
}

// WebhookAuth declares how inbound webhook requests are authenticated.
// Kind is "hmac" (default) or "bearer". For hmac, the signature header
// carries an HMAC of the body keyed by the secret in SigningSecretEnv.
//
// Secret is the other way to name that secret: a "$cred:<name>" reference to
// a tenant-level credential of the definition's own tenant, read on each
// delivery, in place of SigningSecretEnv or BearerTokenEnv. PreviousSecret,
// with it, is a second one accepted while a secret is rotated.
type WebhookAuth struct {
	Kind             string `json:"kind,omitempty" yaml:"kind"`
	Algorithm        string `json:"algorithm,omitempty" yaml:"algorithm"`
	Header           string `json:"header,omitempty" yaml:"header"`
	SigningSecretEnv string `json:"signing_secret_env,omitempty" yaml:"signing_secret_env"`
	DeliveryIDHeader string `json:"delivery_id_header,omitempty" yaml:"delivery_id_header"`
	BearerTokenEnv   string `json:"bearer_token_env,omitempty" yaml:"bearer_token_env"`
	Secret           string `json:"secret,omitempty" yaml:"secret"`
	PreviousSecret   string `json:"previous_secret,omitempty" yaml:"previous_secret"`
}

// WebhookRateLimit bounds inbound request volume per webhook.
type WebhookRateLimit struct {
	RequestsPerMinute int `json:"requests_per_minute,omitempty" yaml:"requests_per_minute"`
	Burst             int `json:"burst,omitempty" yaml:"burst"`
}

// WebhookSyncResponse, when enabled, holds the inbound HTTP request
// open until the triggered run completes (or TimeoutMs elapses).
type WebhookSyncResponse struct {
	Enabled   bool `json:"enabled,omitempty" yaml:"enabled"`
	TimeoutMs int  `json:"timeout_ms,omitempty" yaml:"timeout_ms"`
}

// MemoryBackend is one entry in the RFC I MR-3a `memory_backends:` yaml
// block. It declares a named memory backend: the kind (only "inprocess"
// ships), connection config, tenancy strategy, and fallback behaviour.
//
// Like Webhook (and unlike the A2A yaml-only structs), MemoryBackend
// carries BOTH json and yaml tags: the SAME field set backs the
// tool-layer merged shape, which persists snake_case JSON into
// memory_backend_defs.definition. A 3-way drift test (yaml ↔
// lookup.SubstrateMemoryBackendDef ↔ json) pins parity. RFC I MR-3a /
// mirrors Webhook. Nothing consumes this yet — the per-agent routing +
// factory land in MR-3b.
type MemoryBackend struct {
	// Name is stamped from the registry key by the MemoryBackendDef tool
	// (like A2AServerCardDef) so the persisted def is self-describing —
	// a MemoryBackendDef is addressed by name. On the yaml side the key
	// is the name, so this is normally left empty in operator config.
	Name                       string               `json:"name,omitempty" yaml:"name"`
	Kind                       string               `json:"kind,omitempty" yaml:"kind"`
	Config                     MemoryBackendConfig  `json:"config,omitempty" yaml:"config"`
	TenancyStrategy            MemoryBackendTenancy `json:"tenancy_strategy,omitempty" yaml:"tenancy_strategy"`
	FallbackOnError            string               `json:"fallback_on_error,omitempty" yaml:"fallback_on_error"`
	HealthCheckIntervalSeconds int                  `json:"health_check_interval_seconds,omitempty" yaml:"health_check_interval_seconds"`
}

// MemoryBackendConfig holds the connection config for a remote memory
// backend. api_key_env is an env-var NAME — the value is
// resolved (allowlist-gated) at use time in MR-4, never at config load.
type MemoryBackendConfig struct {
	BaseURL    string `json:"base_url,omitempty" yaml:"base_url"`
	APIVersion string `json:"api_version,omitempty" yaml:"api_version"`
	APIKeyEnv  string `json:"api_key_env,omitempty" yaml:"api_key_env"`
}

// MemoryBackendTenancy declares how a shared backend is partitioned per
// tenant. key_per_tenant resolves a distinct API key per tenant via
// EnvPattern; shared_key_with_prefix namespaces a single key's keyspace
// via PrefixPattern. Both patterns interpolate {tenant_id}.
type MemoryBackendTenancy struct {
	Kind          string `json:"kind,omitempty" yaml:"kind"`
	EnvPattern    string `json:"env_pattern,omitempty" yaml:"env_pattern"`
	PrefixPattern string `json:"prefix_pattern,omitempty" yaml:"prefix_pattern"`
}

// DocumentSource declares a remote DOCUMENT source — a peer loomcycle whose
// /v1/_document a local document syncs from (RFC CE). Mirrors MemoryBackend's
// connection shape; api_key_env is an env-var NAME resolved (allowlist-gated)
// at use time, never at config load.
type DocumentSource struct {
	// Kind is what the source is (RFC IC 3.1): "" or "loomcycle" (the default)
	// is a peer loomcycle; "git" is an https repository (config.base_url), its
	// credential a "$cred:" or "$ghapp:" reference in config.api_key_env
	// (ValidateGitDocumentSource); "skybits" is a Skybits doc and
	// "google_docs" a Google Doc, each reached through the mounted MCP server
	// config.mcp_server names (ValidateMCPDocumentSource). Not to be confused
	// with tenancy_strategy.kind.
	Kind            string                `json:"kind,omitempty" yaml:"kind"`
	Config          DocumentSourceConfig  `json:"config,omitempty" yaml:"config"`
	TenancyStrategy DocumentSourceTenancy `json:"tenancy_strategy,omitempty" yaml:"tenancy_strategy"`
	// Trust is how a pull from this peer files the statements it carries:
	// "" or "proposed" (the default) files each as a proposal for review, its
	// peer status and method kept as attributes; "asserted" keeps them
	// asserted, the operator vouching for the peer. Only the operator plane
	// may author a runtime definition that declares "asserted".
	Trust string `json:"trust,omitempty" yaml:"trust"`
}

// Document source trust levels (DocumentSource.Trust).
const (
	DocumentSourceTrustProposed = "proposed"
	DocumentSourceTrustAsserted = "asserted"
)

// Document source kinds (DocumentSource.Kind, RFC IC 3.1).
const (
	DocumentSourceKindLoomcycle  = "loomcycle"
	DocumentSourceKindGit        = "git"
	DocumentSourceKindSkybits    = "skybits"
	DocumentSourceKindGoogleDocs = "google_docs"
)

// ValidateDocumentSourceKind accepts the kinds a source may declare: "",
// loomcycle, git, skybits and google_docs.
func ValidateDocumentSourceKind(kind string) error {
	switch kind {
	case "", DocumentSourceKindLoomcycle, DocumentSourceKindGit, DocumentSourceKindSkybits, DocumentSourceKindGoogleDocs:
		return nil
	}
	return fmt.Errorf("kind %q must be loomcycle (the default), git, skybits or google_docs", kind)
}

// IsMCPDocumentSourceKind reports a kind whose remote is reached through a
// mounted MCP server (RFC IC 3.6): skybits and google_docs.
func IsMCPDocumentSourceKind(kind string) bool {
	return kind == DocumentSourceKindSkybits || kind == DocumentSourceKindGoogleDocs
}

// mcpServerNameRe is a name an MCP-backed source may give its MCP server: the
// shape the MCP tool names it is called by (mcp__<server>__<tool>) can carry.
var mcpServerNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)

// ValidateMCPDocumentSource checks a source of kind skybits or google_docs
// (RFC IC 3.6): config.mcp_server names the mounted MCP server its bindings
// are synced through, and nothing else is set. The server carries its own
// credential (an $oauth: or $cred: header, resolved for each binding's
// subject), so the source names none; whether the server exists for a
// binding's tenant is asked at each sync, since a tenant may mount it at run
// time.
func ValidateMCPDocumentSource(ds DocumentSource) error {
	k := ds.Kind
	if !mcpServerNameRe.MatchString(ds.Config.MCPServer) || strings.Contains(ds.Config.MCPServer, "__") {
		return fmt.Errorf("config.mcp_server %q must name the MCP server the source syncs through (letters, digits, '.', '_' and '-', no '__')", ds.Config.MCPServer)
	}
	switch {
	case ds.Config.BaseURL != "":
		return fmt.Errorf("config.base_url is not used by a %s source: its MCP server (config.mcp_server) says where it is", k)
	case ds.Config.APIKeyEnv != "":
		return fmt.Errorf("config.api_key_env is not used by a %s source: its MCP server carries the credential, resolved for each binding's subject", k)
	case ds.Config.APIVersion != "":
		return fmt.Errorf("config.api_version is not used by a %s source", k)
	case ds.Config.AllowDefaultBranch:
		return fmt.Errorf("config.allow_default_branch is for a git source")
	case ds.TenancyStrategy.Kind != "" || ds.TenancyStrategy.EnvPattern != "":
		return fmt.Errorf("tenancy_strategy is not used by a %s source: its credential resolves for the binding's subject", k)
	case ds.Trust != "":
		return fmt.Errorf("trust is for a peer loomcycle's statements; a %s source carries none", k)
	}
	return nil
}

// gitSourceCredentialRe is the credential a git source may name: a stored
// credential ("$cred:") or a GitHub App ("$ghapp:"), as the Git tool takes them.
// An env-var name is not taken: a git credential is resolved for the binding's
// subject and only for a repository its allowed_urls cover.
var gitSourceCredentialRe = regexp.MustCompile(`^\$(cred|ghapp):[A-Za-z0-9_-]{1,128}$`)

// ValidateGitDocumentSource checks a source of kind git (RFC IC 3.5): base_url
// is the repository, an https URL with a host and nothing but a path;
// api_key_env is empty (anonymous) or a "$cred:" / "$ghapp:" reference; there
// is no per-tenant key pattern and no API version. Which hosts it may reach is
// the operator's git host lists, asked at each sync.
func ValidateGitDocumentSource(ds DocumentSource) error {
	u, err := url.Parse(ds.Config.BaseURL)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		strings.Trim(u.Path, "/") == "" {
		return fmt.Errorf("config.base_url %q must be the repository's https URL (https://host/owner/repo.git), with no user, query or fragment", ds.Config.BaseURL)
	}
	if ds.Config.APIKeyEnv != "" && !gitSourceCredentialRe.MatchString(ds.Config.APIKeyEnv) {
		return fmt.Errorf("config.api_key_env %q must be a $cred:<name> or $ghapp:<name> reference for a git source", ds.Config.APIKeyEnv)
	}
	if ds.Config.APIVersion != "" {
		return fmt.Errorf("config.api_version is not used by a git source")
	}
	if ds.TenancyStrategy.Kind != "" || ds.TenancyStrategy.EnvPattern != "" {
		return fmt.Errorf("tenancy_strategy is not used by a git source: its credential resolves for the binding's subject")
	}
	if ds.Trust != "" {
		return fmt.Errorf("trust is for a peer loomcycle's statements; a git source carries none")
	}
	return nil
}

// ValidDocumentSourceTrust reports a trust value a document source may declare.
func ValidDocumentSourceTrust(t string) bool {
	return t == "" || t == DocumentSourceTrustProposed || t == DocumentSourceTrustAsserted
}

type DocumentSourceConfig struct {
	BaseURL    string `json:"base_url,omitempty" yaml:"base_url"`
	APIVersion string `json:"api_version,omitempty" yaml:"api_version"`
	APIKeyEnv  string `json:"api_key_env,omitempty" yaml:"api_key_env"`
	// AllowDefaultBranch lets a binding of a git source push to the
	// repository's default branch (RFC IC ruling Q3). Off, a push to the branch
	// the remote's HEAD names is refused. Only the operator may set it: in yaml,
	// or on a definition authored from the operator plane.
	AllowDefaultBranch bool `json:"allow_default_branch,omitempty" yaml:"allow_default_branch"`
	// MCPServer names the mounted MCP server a skybits or google_docs source's
	// bindings are synced through (RFC IC 3.6); used by no other kind.
	MCPServer string `json:"mcp_server,omitempty" yaml:"mcp_server"`
}

// DocumentSourceTenancy: key_per_tenant resolves a distinct peer key per local
// tenant via EnvPattern (interpolating {tenant_id}). shared_key_with_prefix is
// NOT supported (no key-prefix semantics for the document proxy).
type DocumentSourceTenancy struct {
	Kind       string `json:"kind,omitempty" yaml:"kind"`
	EnvPattern string `json:"env_pattern,omitempty" yaml:"env_pattern"`
}

// MCPServer declares one MCP server. Transport "stdio" or "http".
type MCPServer struct {
	Transport string            `yaml:"transport"`
	Command   string            `yaml:"command"` // stdio
	Args      []string          `yaml:"args"`    // stdio
	Env       map[string]string `yaml:"env"`     // stdio
	// PassEnv names the host variables a stdio server gets from loomcycle's
	// own environment. A server otherwise starts from PATH plus its env:
	// entries (see ValidatePassEnv for the names it may never pass).
	PassEnv  []string          `yaml:"pass_env"` // stdio
	URL      string            `yaml:"url"`      // http
	Headers  map[string]string `yaml:"headers"`  // http
	PoolSize int               `yaml:"pool_size"`
	// Tools narrows which of the server's discovered tools are
	// exposed to agents. Empty (default) = expose every tool the server
	// advertises via tools/list. Use this to opt out of expensive or
	// unwanted tools without forking the MCP server itself.
	Tools []string `yaml:"tools"`
	// BinaryResults is how the server's text blocks are treated:
	// "passthrough" (the default, also "") hands them to the model as they
	// came; "capture" keeps a file the server returns as base64 inside a
	// text block in the run's inbox and hands the model a one-line stub.
	// Opt-in because a server may return a long opaque token that looks
	// like base64. See ValidateBinaryResults.
	BinaryResults string `yaml:"binary_results"`
	// BinaryResultsMinBytes is the shortest base64 string capture considers
	// a file on this server; 0 (absent) is DefaultBinaryResultsMinBytes. A
	// server that returns small files as base64 lowers it. Meaningful only
	// with BinaryResults capture. See ValidateBinaryResultsMinBytes.
	BinaryResultsMinBytes int `yaml:"binary_results_min_bytes"`
	// Discovery is whose credential lists the server's tools (initialize and
	// tools/list, at boot and at run start): "tenant" (the default, also "")
	// the tenant's stored one, "anonymous" none — no header that names a
	// credential is sent. A tool call always uses the run's own. No effect on
	// a stdio server, which has no headers. See ValidateMCPDiscovery.
	Discovery string `yaml:"discovery"`
	// CallTimeoutSeconds is how long one tool call to the server may take: 0
	// (the default) leaves an http server its built-in 5 minutes and a stdio
	// server no limit of its own. See ValidateMCPCallTimeout.
	CallTimeoutSeconds int `yaml:"call_timeout_seconds"`
	// ImageResults is where a picture the server returns goes: "inbox" (the
	// default, also "") keeps it in the run's inbox and hands the model a
	// reference; "model" also shows it to a model that can see images. See
	// ValidateMCPImageResults.
	ImageResults string `yaml:"image_results"`
}

// The values of an MCP server's image_results.
const (
	MCPImageResultsInbox = "inbox"
	MCPImageResultsModel = "model"
)

// ValidateMCPImageResults refuses an image_results value that is neither inbox
// nor model. "" is inbox. Shared by the yaml loader and the MCPServerDef
// substrate.
func ValidateMCPImageResults(v string) error {
	switch v {
	case "", MCPImageResultsInbox, MCPImageResultsModel:
		return nil
	}
	return fmt.Errorf("image_results %q is not one of %q, %q", v, MCPImageResultsInbox, MCPImageResultsModel)
}

// MaxMCPCallTimeoutSeconds is the longest call_timeout_seconds a server may
// set. The call holds its run, and the run's slot, for as long as it takes.
const MaxMCPCallTimeoutSeconds = 3600

// ValidateMCPCallTimeout refuses a call_timeout_seconds outside
// 1..MaxMCPCallTimeoutSeconds. 0 is unset. Shared by the yaml loader and the
// MCPServerDef substrate.
func ValidateMCPCallTimeout(n int) error {
	if n < 0 || n > MaxMCPCallTimeoutSeconds {
		return fmt.Errorf("call_timeout_seconds %d is not between 1 and %d", n, MaxMCPCallTimeoutSeconds)
	}
	return nil
}

// The values of an MCP server's discovery.
const (
	MCPDiscoveryTenant    = "tenant"
	MCPDiscoveryAnonymous = "anonymous"
)

// ValidateMCPDiscovery refuses a discovery value that is neither tenant nor
// anonymous. "" is tenant. Shared by the yaml loader and the MCPServerDef
// substrate.
func ValidateMCPDiscovery(v string) error {
	switch v {
	case "", MCPDiscoveryTenant, MCPDiscoveryAnonymous:
		return nil
	}
	return fmt.Errorf("discovery %q is not one of %q, %q", v, MCPDiscoveryTenant, MCPDiscoveryAnonymous)
}

// The values of an MCP server's binary_results.
const (
	BinaryResultsPassthrough = "passthrough"
	BinaryResultsCapture     = "capture"
)

// DefaultBinaryResultsMinBytes is the shortest base64 string capture
// considers a file when a server does not set binary_results_min_bytes:
// short enough for a small scan, long enough that an ordinary id or hash is
// never a candidate.
//
// BinaryResultsMinBytesFloor is the lowest value a server may set. Ids and
// cursors that servers hand back run to about 200 characters; the capture
// leaves one that decodes to nothing readable, and the floor keeps the
// shorter ones from being judged at all.
const (
	DefaultBinaryResultsMinBytes = 4 << 10
	BinaryResultsMinBytesFloor   = 128
)

// ValidateBinaryResults refuses a binary_results value that is neither
// passthrough nor capture. "" is passthrough. Shared by the yaml loader and
// the MCPServerDef substrate, so both refuse the same values.
func ValidateBinaryResults(v string) error {
	switch v {
	case "", BinaryResultsPassthrough, BinaryResultsCapture:
		return nil
	}
	return fmt.Errorf("binary_results %q is not one of %q, %q", v, BinaryResultsPassthrough, BinaryResultsCapture)
}

// ValidateBinaryResultsMinBytes refuses a binary_results_min_bytes under the
// floor, and one set on a server that does not capture: there it would do
// nothing, and the operator who wrote it expects small files to be kept.
// 0 is unset. There is no upper bound: a larger minimum only makes fewer
// strings candidates and the scan cheaper, the worst case being the
// passthrough the server would have without capture. Shared by the yaml
// loader and the MCPServerDef substrate.
func ValidateBinaryResultsMinBytes(mode string, n int) error {
	if n == 0 {
		return nil
	}
	if n < BinaryResultsMinBytesFloor {
		return fmt.Errorf("binary_results_min_bytes %d is under the floor of %d bytes: a shorter string is an id or a cursor, not a file", n, BinaryResultsMinBytesFloor)
	}
	if mode != BinaryResultsCapture {
		return fmt.Errorf("binary_results_min_bytes is set but binary_results is not %q: the minimum applies only to capture", BinaryResultsCapture)
	}
	return nil
}

// Concurrency caps for the runtime.
type Concurrency struct {
	MaxConcurrentRuns int `yaml:"max_concurrent_runs"`
	// MaxQueueDepth bounds how many requests may wait at once: queued runs
	// (waiting for a slot, or on their user's or tenant's cap) and direct requests waiting
	// for a run slot. Past it a new run is refused with backpressure (429).
	MaxQueueDepth int `yaml:"max_queue_depth"`
	// MaxConcurrentRunsPerUser caps the runs per non-empty (tenant, user)
	// that hold a run slot or wait for one, inside the global
	// MaxConcurrentRuns cap. Default 0 = unlimited per user. Over it a new run
	// queues (status "queued") until one of the user's runs ends — up to
	// MaxQueuedRunsPerUser of them — or, sent with `admission: "reject"`, is
	// refused with HTTP 429 `code: "per_user_quota_exhausted"` +
	// `Retry-After: 5`.
	MaxConcurrentRunsPerUser int `yaml:"max_concurrent_runs_per_user"`
	// MaxQueuedRunsPerUser is how many runs one (tenant, user) may have
	// queued on its MaxConcurrentRunsPerUser cap. Default 16; 0 refuses a run
	// over the cap at once, as before runs could queue. In cluster mode the
	// bound is per replica. With no per-user cap it bounds instead how many
	// places one (tenant, user) holds in the queue for a run slot (runs
	// naming no user share their tenant's), so one caller cannot fill it.
	MaxQueuedRunsPerUser int `yaml:"max_queued_runs_per_user"`
	// MaxConcurrentRunsPerTenant caps the runs of one tenant that work or
	// wait for a slot, over all replicas. Default 0 = no cap. Over it a new
	// run queues until one of the tenant's runs ends or waits for a person
	// (such a run does not count, and is not refused when it goes on, so a
	// tenant can be over the cap for a while). A tenant's runs waiting on the
	// cap take at most half of MaxQueueDepth; past that, or sent with
	// `admission: "reject"`, a run is refused with HTTP 429
	// `code: "per_tenant_quota_exhausted"` + `Retry-After: 5`.
	MaxConcurrentRunsPerTenant int `yaml:"max_concurrent_runs_per_tenant"`
	// MaxQueuedWalksPerGroup is how many team walks may wait in one walk group
	// (RFC JR). Default 100; 0 = none, so a walk over its group's limit is
	// refused. Past it a start is refused with HTTP 429 `walk_queue_full`.
	MaxQueuedWalksPerGroup int `yaml:"max_queued_walks_per_group"`

	// MaxConcurrentSubRuns caps the sub-agents that work at once on one
	// replica, whoever's they are. Default 0 = no cap: a tree works under the
	// one slot its top-level run holds. Over it a sub-agent waits, and is never
	// refused. One that waits for its own children, a person or a provider's
	// lane does not count, so a cap of 1 still finishes a deep tree.
	MaxConcurrentSubRuns int `yaml:"max_concurrent_sub_runs"`
	// MaxParkedRuns is how many runs on this replica may have lent their slot
	// while they wait for a person, those woken and waiting for a slot again
	// included. Each is a goroutine and a conversation in memory. Past it a
	// waiting run keeps its slot, and takes one of MaxConcurrentRuns from runs
	// that work. Default 512.
	MaxParkedRuns int `yaml:"max_parked_runs"`
	// ProviderQueueDepth is how many requests that hold NO run slot may wait
	// for a capped provider (max_concurrent / lanes) at once. 0 (default) =
	// inherit MaxQueueDepth.
	//
	// A provider's cap counts model calls, and a call made by a run always
	// waits for its slot: the run was admitted, and the global run cap already
	// bounds how many runs can be waiting. A request sent directly, outside any
	// run (today: the document image-describe route), has no such bound, so
	// this is it — past the depth the request is refused with
	// provider_concurrency_exhausted instead of queueing. A wait for a provider
	// never times out.
	ProviderQueueDepth int `yaml:"provider_queue_depth"`
}

// ProviderQueueDepthOrDefault returns how many requests holding no run slot
// may wait for a capped provider, inheriting the global MaxQueueDepth when
// unset.
func (c Concurrency) ProviderQueueDepthOrDefault() int {
	if c.ProviderQueueDepth > 0 {
		return c.ProviderQueueDepth
	}
	return c.MaxQueueDepth
}

// Env is the secrets layer, loaded from process environment.
type Env struct {
	OpenAIAPIKey string
	// VoyageAPIKey enables the v0.10.2 Voyage AI embedder, registered
	// under the `anthropic` provider slot (Anthropic has no native
	// embeddings API and explicitly recommends Voyage AI). When
	// `memory.embedder.provider: anthropic` is set in yaml, main.go's
	// buildEmbedder uses this key, not the Anthropic one, for the
	// Voyage HTTP calls. Empty = the anthropic embedder driver
	// constructs but every Embed() call surfaces 401. Voyage's
	// canonical env-var name is reused verbatim.
	// Env: VOYAGE_API_KEY.
	VoyageAPIKey string
	// OllamaBaseURL is the local-network Ollama endpoint. Drives the
	// `ollama-local` provider registration. Default
	// `http://localhost:11434` keeps existing deploys unchanged across
	// the v0.8.3 split — operators with this var set keep working with
	// no further action. Setting `OLLAMA_BASE_URL=disabled` opts out
	// of registering `ollama-local`.
	OllamaBaseURL string
	// OllamaAPIKey enables the `ollama` provider (hosted ollama.com,
	// Bearer auth). Empty = provider not registered. Same on/off
	// semantics as the other paid-cloud providers (Anthropic / OpenAI /
	// DeepSeek / Gemini).
	OllamaAPIKey string
	// OllamaCloudBaseURL overrides the hosted ollama.com endpoint
	// (https://ollama.com) for staged rollouts or vendor mirrors.
	// Defaults to the public hosted endpoint; ignored when
	// OllamaAPIKey is empty.
	OllamaCloudBaseURL string
	// OllamaLocalNumCtx sets options.num_ctx on every chat request the
	// `ollama-local` driver sends. Default 0 = omit (Ollama server
	// uses model's Modelfile PARAMETER num_ctx, falling back to 4096).
	// The 4096 default is the load-bearing reason this knob exists:
	// without an explicit value, Ollama silently truncates prompts at
	// 4096 tokens with no error — a long input produces a partial
	// completion that doesn't reach end_turn. See
	// internal/providers/ollama/driver.go Driver.WithNumCtx for the
	// full incident context. Env: LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX; it wins
	// over providers.ollama-local.options.num_ctx.
	OllamaLocalNumCtx int
	// DeepSeekBaseURL overrides the public DeepSeek endpoint
	// (https://api.deepseek.com/v1) for self-hosted OpenAI-
	// compatible mirrors (e.g. an internal vLLM serving a DeepSeek
	// model). Empty = use the public endpoint.
	DeepSeekBaseURL string
	// GeminiAPIKey enables the `provider: gemini` driver. Empty =
	// provider not registered. Set to a Google AI Studio key
	// (https://aistudio.google.com/apikey) or a Vertex AI service
	// account credential exchanged for a `gcloud auth print-access-token`
	// when GeminiBaseURL points at a Vertex AI gateway.
	GeminiAPIKey string
	// GeminiBaseURL overrides the public generativelanguage.googleapis.com
	// endpoint. Set to a Vertex AI Gemini endpoint
	// (https://{region}-aiplatform.googleapis.com/v1beta) for
	// production deployments that route through GCP project quotas
	// rather than the public AI Studio API. Empty = public endpoint.
	GeminiBaseURL string
	ListenAddr    string
	// PublicURL is the operator's externally-reachable base URL for THIS
	// loomcycle instance (e.g. behind a tunnel/proxy). Advertised to agents via
	// `Context op=self` (server.url) so an agent — especially one connected over
	// the MCP transport — can identify the server it's talking to. Empty = unset;
	// self then reports only the bind ListenAddr (and the A2A advertise URL if
	// that's configured). LOOMCYCLE_PUBLIC_URL.
	PublicURL string
	// MaxRequestBytes caps the JSON body the run-ingest paths accept
	// (POST /v1/runs and POST /v1/sessions/{id}/messages). Default 16 MiB —
	// raised from the historical 1 MiB so a request can carry inline base64
	// image content (RFC AT). MaxBytesReader still hard-stops at this bound;
	// operators tune it down to shrink the per-request memory ceiling.
	// LOOMCYCLE_MAX_REQUEST_BYTES (bytes; <=0 ignored, default kept).
	MaxRequestBytes int64
	// AudioMaxInflight bounds how many engine requests each audio route
	// (POST /v1/audio/speech and /v1/audio/transcriptions) has in flight at
	// once, server-wide: each direction has its own queue of this size. A request over the bound waits for a slot while its caller
	// stays connected rather than being refused: a self-hosted speech engine
	// serves a few requests at a time, and a client is better served by a slow
	// answer than by a retry loop. A slot is held for one engine request, so a
	// long text or recording cut into pieces takes turns with shorter ones.
	// Default 2. LOOMCYCLE_AUDIO_MAX_INFLIGHT (<=0 or malformed keeps the
	// default).
	AudioMaxInflight int
	// KMSVaultAllowHTTP admits a plain http:// Vault address for a crypto
	// key held in Vault Transit (a dev server). Off by default: the Vault
	// token travels in a header. LOOMCYCLE_KMS_VAULT_ALLOW_HTTP=1.
	KMSVaultAllowHTTP bool
	// AuthMode (LOOMCYCLE_AUTH_MODE: token | strict) is the fleet's sign-in
	// mode (RFC FA §4). The effective mode is the stricter of this and the
	// yaml's `auth.mode`: neither lowers the other.
	AuthMode string
	// UIInsecureCookies (LOOMCYCLE_UI_INSECURE_COOKIES=1) lets strict mode
	// create Web UI sessions over plain HTTP, with a cookie that is not
	// Secure — for a private network such as a tailnet. Warned at boot.
	UIInsecureCookies bool
	// WebUIDir (LOOMCYCLE_WEBUI_DIR) names a directory holding an unpacked Web
	// UI bundle (the built SPA plus manifest.json) to serve instead of the
	// embedded UI. Read once at startup; operator-set only, because a bundle
	// runs same-origin with the session cookie. A bundle that fails
	// verification falls back to the embedded UI (internal/webui). Non-secret.
	WebUIDir string
	// WebUIBundleURL (LOOMCYCLE_WEBUI_BUNDLE_URL) and WebUIBundleSHA256
	// (LOOMCYCLE_WEBUI_BUNDLE_SHA256) name a Web UI bundle archive (.tar.gz) to
	// fetch once over https, verify against the pinned digest, unpack under
	// <DataDir>/webui/<sha256>/ and serve instead of the embedded UI. Set both
	// or neither, and not with WebUIDir; validate refuses the rest at load. The
	// URL is not logged beyond its host: a query string may carry a token.
	WebUIBundleURL    string
	WebUIBundleSHA256 string
	AuthToken         string
	// OperatorTokenPepper is prepended to a bearer before SHA-256 when
	// hashing OperatorTokenDef tokens (RFC L). A stolen DB dump without
	// the pepper yields no usable token lookup. Secret — never logged.
	OperatorTokenPepper string
	// SecretKey (LOOMCYCLE_SECRET_KEY) is the deployment master key (KEK) for
	// the RFC AR CredentialDef inline backend: a base64-encoded 32-byte value
	// from which a per-tenant DEK is derived (HKDF) to AES-256-GCM-encrypt
	// stored credentials. Unset → the inline backend is disabled (fail-closed;
	// external backends still work). Secret — never logged, never interpolated.
	SecretKey string
	// SecretKeyPrevious (LOOMCYCLE_SECRET_KEY_PREVIOUS) is the prior KEK during
	// a rotation grace window: rows sealed under it still decrypt while new
	// writes use SecretKey. Optional. Secret.
	SecretKeyPrevious string
	// AuditLogPath is the JSONL sink for OperatorTokenDef mutations
	// (RFC L). Empty = no file audit (a NopSink is wired).
	AuditLogPath string
	// AuditStore (LOOMCYCLE_AUDIT_STORE=1) turns on the store-backed,
	// hash-chained audit stream (RFC FZ Part E) where the posture does not
	// already require it (see Config.AuditStoreRequired). AuditStoreOff records
	// an explicit LOOMCYCLE_AUDIT_STORE=0, which config load refuses when the
	// stream is required: there is no opt-out where it matters.
	AuditStore    bool
	AuditStoreOff bool
	// AuditRetention (LOOMCYCLE_AUDIT_RETENTION_DAYS) is how long the store
	// keeps audit rows; older ones are pruned behind a signed anchor by the
	// retention sweeper. Zero (the default) keeps them forever.
	AuditRetention time.Duration
	// ACLMode (LOOMCYCLE_ACL) is the RFC EY rollout mode: compat (the
	// default: the scope gates decide, an explicit ACL deny is honoured on
	// top), shadow (the scope gates decide, the engine's divergences are
	// logged) or enforce (the engine decides; no matching rule is a
	// refusal). Parsed by authz.ParseMode at boot.
	ACLMode string
	// ACLCacheTTLSeconds (LOOMCYCLE_ACL_CACHE_TTL_SECONDS, default 5) bounds
	// how long a replica trusts a compiled ACL set before re-reading the
	// tenant's acl_version; a bus message drops it sooner.
	ACLCacheTTLSeconds int
	// TokenAuthorityInherit (LOOMCYCLE_TOKEN_AUTHORITY_INHERIT=1) makes
	// "inherit" the default authority of per-user tokens (RFC EY §8, D4): a
	// tenant's POST /v1/_users/{subject}/tokens and every token an auth gate
	// issues then take their ceiling from the user's CURRENT access_mode on
	// each request instead of freezing the scopes it granted at mint. Default
	// OFF ⇒ those tokens are minted frozen, byte-identical to before; a mint
	// may still ask for either mode explicitly. Operator tokens and config
	// principals are always frozen. Existing tokens keep the mode they were
	// minted with.
	TokenAuthorityInherit bool
	// ACLLive (LOOMCYCLE_ACL_LIVE=1 or true; unset, on under enforce) makes a run re-read its
	// caller's ACL set during the run — at each iteration and before each
	// tool call — and narrow by the current rules within the set it started
	// with (RFC EY §3.7, Q-B). Off: the set is frozen at the run's start.
	ACLLive bool
	// ACLLiveSet is whether LOOMCYCLE_ACL_LIVE is set at all. Unset, a run
	// follows its caller's rules live exactly when the caller's tenant runs
	// under enforce (review 2026-11-29 B11); set, the value decides.
	ACLLiveSet bool
	// OperatorKeyRestriction (LOOMCYCLE_OPERATOR_KEY_RESTRICTION=1) is the
	// RFC AX deployment gate. Default OFF ⇒ byte-identical behavior for every
	// existing token (a granular token minted before providers:operator-key
	// existed keeps operator-key access). When ON, a run whose principal lacks
	// the scope is restricted from the operator's host provider key. Stage 1
	// only THREADS the resulting bit; enforcement lands in stage 2.
	OperatorKeyRestriction bool
	// CodeJSAuthoring (LOOMCYCLE_CODEJS_AUTHORING=admin|tenant|member) is who
	// may store new or changed code (RFC JF). Kept as written: load refuses a
	// value codeauthor.Parse does not know, and Config.CodeAuthoring reads it.
	// Unset, the default follows the number of principals. There is no yaml
	// form, so no config file or preset can open it.
	CodeJSAuthoring string
	// PublicConfig (LOOMCYCLE_PUBLIC_CONFIG=1) lets GET /v1/config be read with
	// NO bearer, returning a deliberately narrowed public view. Default OFF, so
	// every existing deployment keeps requiring auth on upgrade and nothing about
	// it becomes world-readable without the operator asking.
	//
	// It exists for a hosted instance that wants its landing page to show which
	// providers and models are live. The public view therefore drops everything
	// that is either operator infrastructure or an operational signal beyond
	// up/down: no provider error strings, no user_tier (plan) names, no storage
	// backend, no limits, and no counts or volumes. A presented-but-invalid
	// bearer still fails rather than silently downgrading to the public view —
	// a bad credential is an error, not an invitation to show less.
	PublicConfig bool
	// AllowOpenMode (LOOMCYCLE_ALLOW_OPEN_MODE=1) lets the server start in open
	// mode — no LOOMCYCLE_AUTH_TOKEN and no admin operator token, so every route
	// is unauthenticated — on a listener beyond loopback. Without it such a boot
	// is refused (RFC ES #8); on loopback open mode needs no opt-in, unless
	// the store has ever held an admin operator token.
	AllowOpenMode bool
	// AllowShortSecrets (LOOMCYCLE_ALLOW_SHORT_SECRETS=1) lets the server start
	// on a listener beyond loopback with a hand-set bearer secret under
	// MinHandSetSecretLen characters. Without it such a boot is refused.
	AllowShortSecrets bool
	DataDir           string
	// HTTPHostAllowlist is the comma-separated list of hostnames the
	// HTTP and WebFetch tools may reach. Empty = both tools refuse all
	// calls. Suffix-matched: an entry "example.com" matches both
	// "example.com" and "api.example.com". RFC1918, loopback, and
	// link-local addresses are HARD-blocked regardless of allowlist.
	// Loopback aliases (localhost, 127.0.0.1, ::1, *.localhost) are
	// stripped at startup — use HTTPPrivateHostAllowlist below to
	// permit specific loopback hosts at the IP layer.
	HTTPHostAllowlist []string
	// HTTPPrivateHostAllowlist names hosts whose resolved private IPs
	// are allowed at dial time. Suffix-matched. Use to permit agent
	// callbacks to a localhost-bound application API. Default empty
	// (no exception). Example: "localhost,127.0.0.1". An entry may also
	// be a CIDR range ("100.64.0.0/10" for a whole tailnet), matched
	// against each resolved address; a malformed range fails validate.
	HTTPPrivateHostAllowlist []string
	// HTTPPrivateHostAllowlistMode is LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE:
	// "any" (the default, also when unset) or "cidr_only", which refuses a
	// host-name entry in HTTPPrivateHostAllowlist at load, so a deployment
	// that must trust no DNS answer can state it as a flag. Validated by
	// netguard.ValidatePrivateHostAllowlistMode; an unknown value fails load.
	HTTPPrivateHostAllowlistMode string
	// HelperWrapper is LOOMCYCLE_HELPER_WRAPPER: a command (argv words, no
	// shell, no placeholder) the transcription and speech helpers run under,
	// e.g. "bwrap --ro-bind / / --dev /dev --bind /tmp /tmp --bind <inbox
	// root> <inbox root> --unshare-net --die-with-parent --": the helpers
	// write their output under the inbox root (File tool) and TMPDIR (the
	// /v1/audio routes), so both stay writable. Empty runs them
	// directly, as the loomcycle user. Parsed at load; see helper.ParseWrapper.
	HelperWrapper string
	// RenderPDFCommand is LOOMCYCLE_RENDER_PDF_COMMAND: the typesetter a PDF
	// render runs in this process and in the local workers this boot starts
	// (RFC GR), in place of convert.DefaultPDFCommand. {in} is main.typ, {out}
	// the PDF to write and {dir} the job folder that holds main.typ and its
	// images. A remote worker reads its own LOOMCYCLE_WORKER_WRITE_COMMAND.
	// Checked at load; empty is the default.
	RenderPDFCommand string
	// RenderDiagramCommand is LOOMCYCLE_RENDER_DIAGRAM_COMMAND: the Mermaid
	// renderer (RFC GR P4d) in this process and the local workers, in place
	// of convert.DefaultDiagramCommand. {in} is the diagram source and {out}
	// the PNG to write, at twice the size it is shown. A remote worker reads
	// its own LOOMCYCLE_WORKER_MERMAID_COMMAND. Checked at load.
	RenderDiagramCommand string
	// MCPAllowPrivateIPs controls whether the MCP-HTTP client may dial
	// private/loopback/metadata IPs. DEFAULT true (MCP servers are commonly
	// operator-run on localhost / a private network — incl. loomcycle's own
	// jobs-search-agent /api/mcp consumer). Set LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS=0
	// to enable a dial-time DNS-rebinding block; HTTPPrivateHostAllowlist then
	// exempts specific internal MCP hosts. It covers the operator's own
	// servers only (yaml, or a version saved with operator authority): a
	// server a tenant registered at runtime always dials through the block.
	MCPAllowPrivateIPs bool
	// HTTPCallerAuthoritative flips the per-request allowed_hosts
	// trust model: when true, caller's list is the sole policy
	// (operator's HTTPHostAllowlist becomes a fallback for runs that
	// don't carry their own list). When false (default), caller can
	// only narrow operator's list, never widen. Operator opts in once
	// via LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE=1.
	HTTPCallerAuthoritative bool
	// HTTPUserAgent replaces the User-Agent the outbound tools (HTTP, WebFetch,
	// File's transfers, WebSearch) send when a call names none. Sourced from
	// LOOMCYCLE_HTTP_USER_AGENT; empty = DefaultToolUserAgent. A value with a
	// control character refuses the boot (header injection).
	HTTPUserAgent string
	// TeamSubscriptions enables the armed-subscription sweep: a PROMOTED team
	// whose entry state is a Starter is driven automatically when its source
	// channel has work, with no human asking for each run.
	//
	// Default OFF, and this one earns the gate rather than inheriting it. It is
	// the only part of the runtime that starts agent runs unprompted, so
	// turning it on turns a definition plane into a spend commitment: every
	// message on a subscribed source becomes a wave of agent runs. An operator
	// should arrive at that deliberately. Unset, the sweep never ticks and a
	// promoted team runs only when something asks it to — exactly as before.
	//
	// LOOMCYCLE_TEAM_SUBSCRIPTIONS=1.
	TeamSubscriptions bool
	// MaxInteractiveChildren caps how many resident interactive sub-agents (RFC
	// BK Agent op=open) one run may hold open at once. 0 = the code default (8).
	// Exceeding it fails op=open (the parent must close one first).
	MaxInteractiveChildren int
	// MaxLiveChildrenPerRun caps how many children one run has alive at once,
	// across every Agent op that starts one — spawn and parallel_spawn
	// children (a parallel_spawn child queued for a slot counts) and resident
	// children, which keep their own MaxInteractiveChildren cap as well. A
	// spawn that would exceed it is refused. 0 = the code default (32). Per
	// run, not per tree: a child's children count against the child.
	// Env: LOOMCYCLE_MAX_LIVE_CHILDREN_PER_RUN.
	MaxLiveChildrenPerRun int
	// MaxAgentDepth caps how deep a chain of sub-agents may go: a top-level run
	// is depth 0, its children depth 1, and a run at this depth may start no
	// child (Agent spawn, parallel_spawn, open, or a TeamDef op=run walk).
	// Env: LOOMCYCLE_MAX_AGENT_DEPTH, 1..MaxAgentDepthBound; default
	// MaxAgentDepthDefault. Operator-only: no agent, run or caller sets it.
	MaxAgentDepth int
	// InteractiveIdleTimeout ends a top-level interactive run (or a detached
	// interactive continuation) that has waited parked for its operator this
	// long: it finishes with stop reason idle_timeout and releases what it
	// holds, and its session can be continued. Default 1h; 0 waits forever.
	// Resident sub-agents (their own idle rule) and review holds (their
	// review TTL) have their own bounds. Env: LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT
	// (a Go duration).
	InteractiveIdleTimeout time.Duration
	// BatchJoinTimeout bounds how long a batch in mode "join" (POST
	// /v1/runs:batch, MCP spawn_runs, gRPC SpawnRunBatch) waits for its
	// children when the request gives no timeout_ms of its own. 0 = no server
	// bound: the join then ends only when its children do or its caller
	// leaves. Env: LOOMCYCLE_BATCH_JOIN_TIMEOUT (a Go duration).
	BatchJoinTimeout time.Duration
	// BraveAPIKey enables the WebSearch tool. Empty = WebSearch refuses
	// every call. Lives at https://api.search.brave.com/.
	BraveAPIKey string
	// Serper/Exa/Tavily host keys for the RFC BB search-provider catalog.
	// Empty = that provider is unusable unless a tenant supplies its own via
	// CredentialDef. All are auto-redacted by the *_API_KEY suffix rule.
	SerperAPIKey string
	ExaAPIKey    string
	TavilyAPIKey string
	// WebSearchProvenance appends a "(via <provider>)" footer to a successful
	// WebSearch result naming which search provider answered + any fallover
	// (RFC BB). Off by default (byte-identical output); LOOMCYCLE_WEBSEARCH_PROVENANCE=1.
	WebSearchProvenance bool
	// GitPushHosts is the operator's allowlist of hosts the Git tool may push
	// to (RFC FB). Empty (default): no push anywhere, whatever an agent's
	// git_remote says. Sourced from LOOMCYCLE_GIT_PUSH_HOSTS (comma-separated).
	GitPushHosts []string
	// GitAuthorName and GitAuthorEmail are the author and committer the Git
	// tool writes on the commits it makes (RFC FB). Sourced from
	// LOOMCYCLE_GIT_AUTHOR_NAME and LOOMCYCLE_GIT_AUTHOR_EMAIL.
	GitAuthorName  string
	GitAuthorEmail string
	// FileMaxBytes caps one file a tool returns that the runtime keeps in the
	// run's inbox (RFC FF); FileInboxMaxBytes caps the run tree's inbox.
	// Sourced from LOOMCYCLE_FILE_MAX_BYTES (default 64 MiB) and
	// LOOMCYCLE_FILE_INBOX_MAX_BYTES (default 1 GiB).
	FileMaxBytes      int64
	FileInboxMaxBytes int64
	// FileClientPutMaxBytes caps one file a run's owner puts into its inbox
	// (RFC HE F1, PUT /v1/runs/{run_id}/inbox/{name}). Sourced from
	// LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES (default 20 MiB) and never above
	// FileMaxBytes: a person's upload is a kept file like any other.
	FileClientPutMaxBytes int64
	// FileSessionInboxTTL is how long a chat's inbox (a top-level interactive
	// run's, kept by session, RFC HE F2) is kept after the chat's last run.
	// Sourced from LOOMCYCLE_FILE_SESSION_INBOX_TTL (a duration such as 7d or
	// 12h; default 7d).
	FileSessionInboxTTL time.Duration
	// ExtractConcurrency bounds the file extractions the process runs at once
	// (File op=extract, op=import and the PDF page cuts OCR makes; RFC FZ
	// Part B). Sourced from LOOMCYCLE_EXTRACT_CONCURRENCY; unset, zero or
	// negative takes GOMAXPROCS, resolved at load.
	ExtractConcurrency int
	// MCPMaxFrameBytes caps one MCP response: a stdio JSON-RPC line and an
	// HTTP response body alike. Sourced from LOOMCYCLE_MCP_MAX_FRAME_BYTES;
	// default MCPMaxFrameBytesDefault.
	MCPMaxFrameBytes int64
	// HTTPMaxResponseBytes is the operator's ceiling on what one HTTP tool
	// call's max_bytes (and WebFetch's max_raw_bytes, never below 2 MiB) may
	// read (RFC HO D1). Sourced from LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES;
	// default HTTPMaxResponseBytesDefault, at most HTTPMaxResponseBytesBound.
	// A ceiling above the default raises no call's default cap.
	HTTPMaxResponseBytes int64
	// SkillsRoot points at a directory holding subdirectories of the
	// shape `<name>/SKILL.md`. When unset, agents may not list skills
	// (resolveSkills errors loudly to surface the misconfiguration —
	// silently dropping skill bodies would defeat the prompts that
	// reference them). Sourced from LOOMCYCLE_SKILLS_ROOT; unset, it is
	// <LOOMCYCLE_CONFIG_DIR>/skills when that directory exists (contentRoot).
	SkillsRoot string

	// AgentsRoot points at a directory of flat `<name>.md` files.
	// Each file's YAML frontmatter is parsed as an AgentDef base; the
	// body becomes SystemPrompt. When set, discovered agents seed
	// cfg.Agents BEFORE the yaml `agents:` block; yaml entries with
	// matching names override per-field (mergeAgentDef in this file).
	// Empty AgentsRoot leaves cfg.Agents to the yaml-only path —
	// today's behaviour.
	//
	// Why this exists: synchronising the yaml `agents:` block with
	// the .claude/agents/<name>.md files referenced from
	// system_prompt_file is recurring operational pain (every dev↔main
	// branch divergence breaks loomcycle on the deploy box). The
	// directory becomes the single source of truth in normal
	// operation; yaml entries shrink to per-environment overrides.
	// Sourced from LOOMCYCLE_AGENTS_ROOT; unset, it is
	// <LOOMCYCLE_CONFIG_DIR>/agents when that directory exists.
	AgentsRoot string

	// HelpRoot points at a directory of flat `<name>.md` files holding
	// help topics for the Context.help op. When set, files at this root
	// overlay the binary's bundled topics (filesystem wins per topic
	// name). When unset, only bundled topics are available. Operators
	// use this to publish deployment-specific guidance (e.g. local
	// policy docs, internal MCP server walkthroughs) without rebuilding
	// loomcycle. Sourced from LOOMCYCLE_HELP_ROOT; unset, it is
	// <LOOMCYCLE_CONFIG_DIR>/help when that directory exists.
	HelpRoot string

	// HeartbeatStaleAfter is the cutoff: runs with last_heartbeat_at
	// (or started_at, when no heartbeat ever fired) older than this
	// are swept. Default 10 minutes. Should be ≥ 2× the loop's
	// expected per-iteration time so live runs in long tool calls
	// aren't sweeped. Env: LOOMCYCLE_HEARTBEAT_STALE_MS.
	HeartbeatStaleAfter time.Duration

	// ConfiguredRunTTL bounds how long a configured (created, not started) run
	// is kept before the expiry sweep discards it with its session (RFC DI D5).
	// Default 24h; 0 disables the sweep. Env: LOOMCYCLE_CONFIGURED_RUN_TTL_MS.
	ConfiguredRunTTL time.Duration
	// MaxConfiguredRunsPerUser caps how many drafts one (tenant, user) may hold
	// at once. Default 100; 0 = no cap. Env:
	// LOOMCYCLE_MAX_CONFIGURED_RUNS_PER_USER.
	MaxConfiguredRunsPerUser int

	// UsageDetailRetention is the cutoff: token_usage rows older than
	// this are rolled up into usage_archive and pruned. Default 720h
	// (30 days). Yaml: retention.usage_detail.max_age.
	UsageDetailRetention time.Duration

	// --- RFC BM data-retention sweeper (OPT-IN; default OFF). ---
	// Purges retired-and-old substrate def versions (agent/skill/team/mcp_server/
	// schedule/a2a/webhook/memory_backend). Unlike the lossless usage rollup this
	// DELETES data, so it defaults off and its DefsMode defaults to "off".

	// RetentionEnabled turns the sweeper goroutine on. Yaml: retention.enabled.
	RetentionEnabled bool
	// RetentionInterval is the sweep tick rate. Default 1h.
	// Yaml: retention.interval.
	RetentionInterval time.Duration
	// RetentionMaxPassDuration bounds the time one pass deletes aged chats for.
	// 0 = the sweeper's default, 10m. Yaml: retention.max_pass_duration.
	RetentionMaxPassDuration time.Duration
	// RetentionExportDir is where export+prune writes def JSON (per-day/per-def-type
	// subdir, one file per version). Required for the export+prune mode.
	// Yaml: retention.export_dir.
	RetentionExportDir string
	// RetentionDefsMode is "off" (default) | "prune" | "export+prune".
	// Yaml: retention.defs.mode.
	RetentionDefsMode string
	// RetentionDefsMaxAge is the age cutoff: only versions created before
	// now-RetentionDefsMaxAge are eligible. 0 = no minimum age.
	// Yaml: retention.defs.max_age.
	RetentionDefsMaxAge time.Duration
	// RetentionDefsKeepLastN keeps the N most-recent purgeable versions per
	// (tenant, name) as lineage history. Default 5. 0 = purge all.
	// Yaml: retention.defs.keep_last_n.
	RetentionDefsKeepLastN int
	// RetentionChatsMode is the RFC BM Phase 2 aged-chat archiver mode:
	// "off" (default / "") | "prune" | "export+prune" — deletes aged sessions +
	// their runs + events (pinned sessions always exempt). Independent of
	// RetentionDefsMode. Yaml: retention.chats.mode.
	RetentionChatsMode string
	// RetentionChatsMaxAge is the age cutoff for the chats archiver: a session
	// whose runs are ALL terminal and whose latest completed_at is older than this
	// is exported (per the mode) and cascade-deleted. 0 = no minimum age.
	// Yaml: retention.chats.max_age.
	RetentionChatsMaxAge time.Duration
	// RetentionMemMode is the RFC BM Phase 3 retired-agent memory-reclamation
	// mode: "off" (default / "") | "prune" | "export+prune". Reclaims a
	// fully-retired agent's SQL-Memory scope + dirents (per tenant) and its
	// base-memory k/v (only when the name is retired in every tenant). Independent
	// of RetentionDefsMode/RetentionChatsMode. Yaml: retention.mem.mode.
	RetentionMemMode string
	// RetentionMemMaxAge is the age cutoff for memory reclamation: an agent whose
	// latest def version was updated before now-this is eligible. 0 = no minimum
	// age. Yaml: retention.mem.max_age.
	RetentionMemMaxAge time.Duration
	// RetentionMemContentMode is the RFC BL P4d class-aware memory-CONTENT prune
	// mode: "off" (default), "prune", or "export+prune". Independent of every other
	// retention family. Yaml: retention.mem_content.mode.
	//
	// Prunes retired entity-tier content out of LIVE scopes, which is what
	// supersede-not-delete makes necessary: a corrected fact is kept so questions
	// about an earlier moment still have an answer, so retired rows accumulate
	// forever unless something reaps them. `evidential` content is exempt at any age.
	RetentionMemContentMode string
	// RetentionMemContentMaxAge is the age cutoff for the content prune: content
	// retired before Now()-this is eligible. Yaml:
	// retention.mem_content.max_age.
	RetentionMemContentMaxAge time.Duration
	// MemoryTraceIndexEnabled turns on the RFC CI trace index: each USER turn is
	// stored and embedded so conversations are searchable by what was said, not only
	// by their auto-generated title. Env: LOOMCYCLE_MEMORY_TRACE_INDEX (default OFF).
	//
	// OFF BY DEFAULT because it changes posture, not just behaviour: indexing raw
	// turns copies personal data into a second place. Assistant turns are NOT indexed
	// at any setting — they are the bulk of the volume and the most redundant with the
	// fact layer, since a fact distilled from a reply is already searchable.
	MemoryTraceIndexEnabled bool
	// MemoryTraceAssistantTurns also indexes the ASSISTANT's turns, not only the
	// user's. Env: LOOMCYCLE_MEMORY_TRACE_ASSISTANT (default OFF, and off even when
	// the trace index itself is on).
	//
	// Separately flagged because the two are different trades. Assistant text is the
	// bulk of the volume and the most redundant with the fact layer — a fact distilled
	// from a reply is already searchable — so a deployment that wants its own words
	// findable should not be made to pay for the model's as well. It is indexed at run
	// COMPLETION, where a turn boundary exists; assistant text is persisted one row per
	// streamed delta, so anything reading raw rows would index fragments.
	MemoryTraceAssistantTurns bool
	// MemoryTraceMaxAge is how long an indexed turn stays searchable. Yaml:
	// retention.trace.max_age. Zero uses the 30-day default.
	//
	// Implemented as the row's TTL rather than as a retention family, so the window is
	// enforced at READ (an expired row is missing before any sweeper runs), swept by
	// the existing MemorySweep, and its embedding cascades on that delete. The
	// transcript itself is untouched and stays complete behind the window.
	MemoryTraceMaxAge time.Duration
	// RetentionEmptyDossierMode sweeps subject documents left with no facts and
	// nothing pointing at them: "off" (default), "prune", or "export+prune".
	// Independent of every other retention family. Yaml:
	// retention.empty_dossier.mode.
	//
	// Off by default as a DECISION, not a habit. An empty dossier records that an
	// entity was once known, and it usually becomes empty as a side effect of
	// someone ELSE's erasure — so sweeping it automatically would make one user's
	// erasure silently delete a record another user could see.
	RetentionEmptyDossierMode string
	// RetentionEmptyDossierMaxAge is the age cutoff, read against the document's
	// updated_at: only a dossier untouched for longer is eligible. Yaml:
	// retention.empty_dossier.max_age.
	//
	// "Empty" is a state a dossier passes THROUGH — mid-consolidation, or between an
	// erasure and a re-derivation — so without an age gate a sweep landing in that
	// window deletes a record that was about to be filled.
	RetentionEmptyDossierMaxAge time.Duration
	// ReplicasSweepInterval is the dead-replica reaper's tick rate.
	// Default 60s. Tunable mostly for tests / crash-recovery load
	// experiments — leave at default in production.
	// Env: LOOMCYCLE_REPLICAS_SWEEP_INTERVAL_MS.
	ReplicasSweepInterval time.Duration
	// ReplicasStaleAfter is the cutoff for marking a replica's heartbeat
	// stale and reaping its in-flight runs (status='failed',
	// stop_reason='replica_died') + reclaiming its quota.
	// Default 90s — should be > the replica heartbeat interval (30s) by
	// enough margin to absorb a missed beat. Crash-recovery load tests
	// drive it down to ~15s so the reap fires in-window.
	// Env: LOOMCYCLE_REPLICAS_STALE_AFTER_MS.
	ReplicasStaleAfter time.Duration

	// GrpcAddr is the gRPC listener address (e.g. ":8788" or
	// "127.0.0.1:8788"). Empty disables the gRPC surface; HTTP+SSE
	// always listens on ListenAddr regardless. Both surfaces share
	// the same Store / cancel registry / config — operators can
	// run with one, the other, or both. Env: LOOMCYCLE_GRPC_ADDR.
	GrpcAddr string

	// MetricsListenAddr, when set (e.g. "127.0.0.1:9464", or "0.0.0.0:9464"
	// inside a compose network), opens a second plain-HTTP listener that
	// serves GET /metrics only, with NO authentication, for a scraper on the
	// same host or a protected network. The main listener keeps its
	// authenticated /metrics. Empty = no listener. Env:
	// LOOMCYCLE_METRICS_LISTEN.
	MetricsListenAddr string

	// FallbackPinAfterSuccess, when true, suppresses provider
	// fallback on retryable errors AFTER the run has completed at
	// least one successful turn (assistant message appended to
	// the conversation history). The initial turn can still fall
	// back — so a stale-probe initial pick survives — but once a
	// provider has touched the transcript, the run sticks with
	// it. Same-provider rate-limit retry (internal/providers/
	// ratelimit/) still covers transient errors.
	//
	// Why: cross-provider mid-conversation fallback exposes a
	// growing surface of provider-specific transcript translation
	// bugs (the 2026-05-13 DeepSeek "reasoning_content must be
	// passed back" 400 was one instance; thoughtSignature, tool_call
	// shape, etc. are others). Pinning closes the class of bug.
	//
	// Default OFF in v0.8.x; plan to flip default-on in v0.9.x
	// once production-validated. Env:
	// LOOMCYCLE_FALLBACK_PIN_AFTER_SUCCESS.
	FallbackPinAfterSuccess bool

	// ---- RFC J synthetic code-js provider (opt-in) ----

	// CodeAgentsRoot is the filesystem root holding
	// agent_code/<name>/index.js. Default ./agent_code. Env:
	// LOOMCYCLE_CODE_AGENTS_ROOT.
	CodeAgentsRoot string

	// ---- v0.8.x process-resource metrics sampler (opt-in) ----

	// MetricsEnabled enables the periodic process_samples
	// recorder. Default OFF; yaml metrics.enabled. When false, the sampler goroutine
	// is not started at all — zero runtime overhead.
	MetricsEnabled bool
	// MetricsSampleInterval is the tick rate. Default 5s.
	// Values below 1s are rejected at config-load (preventing
	// accidental write-storms). Yaml: metrics.sample_interval.
	MetricsSampleInterval time.Duration
	// MetricsRetentionDays is how many days of process_samples
	// rows the periodic sweeper keeps. Default 7. Cleared rows
	// are gone. 0 means "no automatic cleanup" (operator must
	// prune manually, or the table grows unbounded). Env:
	// LOOMCYCLE_METRICS_RETENTION_DAYS.
	MetricsRetentionDays int
	// MetricsCollectSystem enables /proc/stat + /proc/meminfo
	// reads for system-wide CPU% + memory usage in addition to
	// loomcycle's own RSS. Linux only; silently ignored on other
	// platforms. Yaml: metrics.collect_system.
	MetricsCollectSystem bool

	// ---- Settings the boot code used to read for itself (applyEnvRuntime) ----

	// MCPSpawnRunTimeoutMS (LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS) bounds one
	// spawn_run over the MCP surfaces. 0 = none: the run's own budget decides.
	MCPSpawnRunTimeoutMS int
	// ContextWaitCapMS (LOOMCYCLE_CONTEXT_WAIT_CAP_MS) is the longest one
	// Context op=wait blocks (RFC II); a longer ms is clamped to it. 0 turns
	// the op off. Default ContextWaitCapMSDefault, at most
	// ContextWaitCapMSCeiling.
	ContextWaitCapMS int
	// SuggestionTimeoutMS (LOOMCYCLE_SUGGESTION_TIMEOUT_MS) bounds one
	// suggested-next-message call (RFC IS). Default
	// SuggestionTimeoutMSDefault; at least 1.
	SuggestionTimeoutMS int
	// OperatorTokenRotationGraceSeconds
	// (LOOMCYCLE_OPERATOR_TOKEN_ROTATION_GRACE_SECONDS) is how long a
	// rotated operator token keeps working. 0 = unset, which is 24h.
	OperatorTokenRotationGraceSeconds int
	// AuthCacheTTLSeconds (LOOMCYCLE_AUTH_CACHE_TTL_SECONDS) is the
	// per-replica token-resolution cache TTL. Default 30; 0 turns the cache
	// off.
	AuthCacheTTLSeconds int
	// UserTokenMaxTTLSeconds (LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS) caps a
	// delegated user token's lifetime. 0 = no cap.
	UserTokenMaxTTLSeconds int
	// RunRatePerMinute and RunRateBurst (LOOMCYCLE_RUN_RATE_PER_MINUTE,
	// LOOMCYCLE_RUN_RATE_BURST) are the default run-start rate for a caller
	// whose token carries none. RunRatePerMinute 0 = no default; the burst is
	// read only beside a rate.
	RunRatePerMinute int
	RunRateBurst     int
	// LimitsEnforceStrict (LOOMCYCLE_LIMITS_ENFORCE=strict) also checks a
	// hard token budget before each model call and sub-agent start.
	LimitsEnforceStrict bool
	// MemoryChangesEnabled (LOOMCYCLE_MEMORY_CHANGES_ENABLED=1) wraps the
	// store in the change-data-capture feed.
	MemoryChangesEnabled bool
	// MockEnabled (LOOMCYCLE_MOCK_ENABLED=1) registers the mock and
	// mock-stable providers.
	MockEnabled bool
	// AnthropicOAuthDevEnabled (LOOMCYCLE_ANTHROPIC_OAUTH_DEV_ENABLED=1)
	// registers the anthropic-oauth-dev provider.
	AnthropicOAuthDevEnabled bool
	// GitSourceHosts (LOOMCYCLE_GIT_SOURCE_HOSTS) are the hosts a git-sourced
	// volume and the Git tool may fetch from, lower-cased. Empty = the
	// feature is off.
	GitSourceHosts []string

	// ---- v0.12.0 multi-replica HA (opt-in) ----

	// ReplicaID activates cluster mode. When unset, loomcycle runs
	// in single-replica mode exactly like v0.11.x — no backplane, no
	// replicas table writes, no /healthz cluster-view fields. When
	// set, the operator must use the Postgres store (SQLite refuses
	// to start). Validated against [A-Za-z0-9][A-Za-z0-9_-]{0,63} at
	// config-load; UUID4 is the recommended default but short labels
	// ("replica-a", "lc-1") are accepted for human-friendly cluster
	// admin. Env: LOOMCYCLE_REPLICA_ID.
	ReplicaID string

	// TraceURLTemplate links a run to its trace in the operator's tracing UI:
	// an http(s) URL in which {trace_id} is replaced by the run's trace id
	// (e.g. https://grafana.example/explore?traceId={trace_id}). Empty = no
	// link. Shown to every signed-in Web UI user who can see the run.
	// Env: LOOMCYCLE_TRACE_URL_TEMPLATE.
	TraceURLTemplate string

	// ShutdownPauseTimeoutMs bounds how long a SIGTERM/SIGINT shutdown waits
	// for this replica's in-flight runs to park before it exits, so the next
	// boot resumes them (pause.Manager.PauseForShutdown). At three quarters of
	// it, the tool calls of the runs not yet parked are interrupted. Default
	// DefaultShutdownPauseTimeoutMs; 0 skips the pause (runs are abandoned to
	// the stale-run sweeper, as before). Capped at pause.MaxPauseTimeout. Env:
	// LOOMCYCLE_SHUTDOWN_PAUSE_TIMEOUT_MS.
	ShutdownPauseTimeoutMs int64

	// MCPAllowPrivilegedTools — v0.8.15. When true, dynamically-
	// registered agents may include Write/Edit in their
	// tools. Default false: those are stripped from
	// any register_agent request, matching the v0.8.7/v0.8.8
	// default-deny pattern for new tool surfaces. Env:
	// LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS.
	MCPAllowPrivilegedTools bool

	// MCPAllowDynamicStdio — F31. When true, the MCPServerDef substrate
	// (POST /v1/_mcpserverdef, the `mcpserverdef` tool) may register a
	// `transport: stdio` server at runtime. Default false: dynamic
	// registration is http/streamable-http only, because a stdio server
	// runs an ARBITRARY LOCAL COMMAND (with no outbound-host-allowlist
	// mediation). It is operator-gated and off by default; static yaml `mcp_servers:`
	// stdio entries are unaffected (operator-authored = trusted). Env:
	// LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO.
	MCPAllowDynamicStdio bool

	// MCPDialUnattributedEnv — the opt-out from refusing unattributed defs.
	// By default the MCP pool refuses to dial a runtime MCP server def that
	// holds a ${NAME} env reference but was not saved with operator authority
	// (no operator_authored bit: a row stored before authoring refused one, a
	// restored older snapshot, a hand edit), because dialing it would expand
	// this process's environment into a host nobody with authority chose.
	// When true, such a def still dials as it did before the authoring rule,
	// with a WARNING once per def version per process — an upgrade escape
	// hatch while an admin re-saves the defs the boot audit lists.
	//
	// The field is named for the opt-out so its zero value is the safe one:
	// a Config built without Load (tests, future construction paths) refuses.
	// Env: LOOMCYCLE_MCP_REFUSE_UNATTRIBUTED_ENV=0 (or false/no/off) sets it;
	// unset, 1, or an unrecognised value leaves it false (refuse).
	MCPDialUnattributedEnv bool

	// RedactSecrets — F32. When true (the DEFAULT), tool I/O is scanned for
	// secret-shaped substrings and masked BEFORE it is persisted to the
	// events.payload BLOB (and thus to snapshots + the /v1/_events audit API).
	// This is defense-in-depth for the runtime-inline leak: an agent that
	// inlines a token on a Bash cmdline (`curl -H "Authorization: token …"`) or
	// a tool result that echoes one would otherwise be stored in cleartext at
	// rest. The live SSE stream is NOT redacted (the caller already holds the
	// secret). Opt out with LOOMCYCLE_REDACT_SECRETS=0. See internal/redact.
	RedactSecrets bool

	// MemoryMaxScopeBytes is the default per-(scope, scope_id) byte
	// cap. Per-agent yaml `memory_quota_bytes` overrides this.
	// Default 1048576 (1 MB). Set to 0 to disable.
	// Env: LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES.
	MemoryMaxScopeBytes int

	// DeadLinkGC is the mode of the dead-link reconciliation, the layer that
	// collects chunk references nothing can reach (a body whose chunk is gone,
	// an edge to a chunk that does not exist): DeadLinkGCOn, DeadLinkGCDryRun
	// or DeadLinkGCOff.
	//
	// ON BY DEFAULT, unlike the retention sweeper, because everything it deletes is
	// unreachable by definition: it restores an invariant rather than applying a
	// policy. It runs every DeadLinkGCInterval.
	//
	// A dry run COUNTS without deleting, so an operator can see what it would
	// collect before letting it. Reported at the same log level either way,
	// which is the point: a dry run that logged nothing would be
	// indistinguishable from a clean store.
	// Env: LOOMCYCLE_DEADLINK_GC (off | dry-run | on).
	DeadLinkGC string

	// MemoryPendingDrainedTTL is how long a consolidation-queue row is kept
	// after a pass acks it. An hourly prune deletes older drained rows; an
	// undrained row is never pruned. Default 7 days. 0 or negative disables the
	// prune and keeps drained rows (and their raw chat payloads) forever.
	// Env: LOOMCYCLE_MEMORY_PENDING_DRAINED_TTL_MS.
	MemoryPendingDrainedTTL time.Duration

	// PgvectorEnabled opts in to v0.9.0 Vector Memory on the
	// Postgres backend. When true, Open() probes the `vector`
	// extension and refuses to start if it's not loaded; Memory's
	// `search` op + `embed: true` field become available. When
	// false (default), vector ops refuse with ErrVectorUnsupported.
	// SQLite is unaffected — sqlite-vec ships in v0.9.1.
	// Env: LOOMCYCLE_PGVECTOR_ENABLED.
	PgvectorEnabled bool

	// ChannelsLongPollCapMS caps the wait_ms an agent may request
	// on a Channel.subscribe call (v0.8.4). Default 30000 (30 s) —
	// long enough for "wake me when there's new work" semantics,
	// short enough that a hung subscribe doesn't leak goroutines
	// on agent crash. 0 disables long-poll entirely.
	// Env: LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS.
	ChannelsLongPollCapMS int

	// SchedulerTickSeconds is the sweeper poll cadence. Default 30.
	// Lower values trade DB load for tighter punctuality. Env:
	// LOOMCYCLE_SCHEDULER_TICK_SECONDS.
	SchedulerTickSeconds int

	// MaxConsolidationTargets bounds how many memory-consolidation targets ONE
	// fan-out tick dispatches (RFC BL P2). 0 → the scheduler default (32). The
	// per-target watermark makes the fan-out resumable, so the cap defers work to
	// the next tick rather than dropping it, and a truncated tick is always
	// logged. Env: LOOMCYCLE_MAX_CONSOLIDATION_TARGETS.
	MaxConsolidationTargets int

	// MaxConsolidationConcurrency bounds PARALLEL consolidation children when the
	// resolved model is not local. 0 → the scheduler default (4). A local model
	// runtime is always dispatched serially regardless of this value. Each child
	// is a full LLM run, so this is deliberately small — and it is the operator's
	// escape hatch when the local-provider heuristic does not recognise their
	// runtime by name. Env: LOOMCYCLE_MAX_CONSOLIDATION_CONCURRENCY.
	MaxConsolidationConcurrency int

	// SchedulerEnvAllowlist is the comma-separated env-var name
	// allowlist for `user_credentials_from_env` resolution. Empty
	// (default) disables env-credential lookup entirely — a
	// safe-by-default posture. Operators opt in by setting
	// LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST="VAR1,VAR2" — only those
	// var names will be readable by scheduled runs.
	//
	// This same allowlist gates the v1.x RFC H webhook receiver's
	// signing-secret + bearer-token + user_credentials_from_env reads
	// (RFC F shared trigger-credential gate). The webhook receiver
	// reuses it rather than a parallel list so an operator declares
	// the env-var floor once for all autonomous-run triggers. Webhook
	// operators may also use the better-named LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST
	// (merged with this one at receiver construction); and a webhook's own
	// statically-declared secret + a LOOMCYCLE_*-named verify secret resolve
	// without any allowlist entry. See internal/api/webhook.BuildEnvAllowlist.
	SchedulerEnvAllowlist []string

	// WebhooksEnvAllowlist is the webhook-specific, correctly-named twin of
	// SchedulerEnvAllowlist (LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST="VAR1,VAR2").
	// Webhook operators kept reaching for a LOOMCYCLE_*ENV_ALLOWLIST and
	// missing the scheduler-named knob; this names the gate after the
	// subsystem. Merged with SchedulerEnvAllowlist at receiver construction
	// (union, not replacement) — declaring either authorizes the name.
	WebhooksEnvAllowlist []string

	// WebhooksAllowUnauthenticated opts into the trusted-network ingress
	// posture: a webhook with auth.kind="none" skips signature verification
	// entirely. Default OFF — a none-auth webhook 503s
	// "unauthenticated_mode_disabled" until the operator sets
	// LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED=1. For deployments where the
	// receiver is only reachable over an already-authenticated transport
	// (WireGuard/tailnet, mTLS mesh) and HMAC is redundant.
	WebhooksAllowUnauthenticated bool

	// A2AServerEnabled enables the v1.x RFC G A2A server HTTP surface
	// (the well-known AgentCard URI + the three protocol-binding mounts
	// on the existing mux) and registers the outbound a2a__* tools. Default
	// OFF. Derived at load: true when A2AServerCardName is set. When false,
	// the A2AServerCardDef tool still works for authoring; nothing is
	// mounted and no card is served.
	A2AServerEnabled bool

	// A2AServerCardName names the active A2AServerCardDef whose card the
	// server serves and whose exposed_agents drive skill→agent routing.
	// Env: LOOMCYCLE_A2A_SERVER_CARD. Setting it turns the A2A surface on.
	A2AServerCardName string

	// A2ATenancyRouting selects how the inbound tenant is derived for
	// the A2A surface: "" / "none" (single-tenant, served at host root),
	// "host" (tenant-{id}.<host> subdomain), or "path"
	// (/{tenant}/.well-known/... + /{tenant}/a2a/*). The tenant is a
	// TRUST BOUNDARY: it comes ONLY from the routed host/path, never
	// from a request body field. Env: LOOMCYCLE_A2A_TENANCY_ROUTING.
	A2ATenancyRouting string

	// A2APublicBaseURL is the externally-reachable base URL advertised
	// in the AgentCard's interface URLs (e.g. https://agents.example.com).
	// Empty falls back to a relative path, which is valid for same-origin
	// clients but not for cross-host discovery. Env:
	// LOOMCYCLE_A2A_PUBLIC_BASE_URL.
	A2APublicBaseURL string
}

// Load reads, env-expands, merges, and validates one or more config FILES.
// With a single path it is byte-identical to the historical single-file load.
// With multiple paths (RFC AN config layering) the files are deep-merged at the
// YAML-tree level left→right, last-layer-wins (so the operator's authoritative
// file goes LAST); every replaced leaf is reported (a startup Warning, or a fatal
// load error under LOOMCYCLE_CONFIG_STRICT=1). An empty/"" path is ignored
// (the MDs-only / no-yaml deployment). It is a thin wrapper over LoadLayers —
// the embedded-preset path (RFC AQ) calls LoadLayers directly with in-memory
// layers prepended as the base.
func Load(paths ...string) (*Config, error) {
	layers := make([]Layer, len(paths))
	for i, p := range paths {
		layers[i] = Layer{Name: p}
	}
	return LoadLayers(layers...)
}

// LoadLayers is Load generalised to in-memory layers (RFC AQ embedded presets +
// bundles). A Layer is either a disk file (Data == nil → read Name) or
// pre-resolved bytes (Data != nil — an embedded preset/bundle). Layers deep-merge
// left→right, last wins, so embedded presets go FIRST (the base) and the
// operator's authoritative file LAST. A single disk-file layer takes the
// historical byte-identical fast path; everything else goes through the RFC AN
// merge. Downstream — AGENTS_ROOT discovery, system_prompt_file resolution, the
// env block, validate() — runs once over the assembled whole, unchanged.
// splitCommaTrim splits a comma-separated env value into trimmed, non-empty
// entries with any trailing slash removed (so an origin compares exactly).
// Returns nil for an empty/blank input.
func splitCommaTrim(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if v := strings.TrimRight(strings.TrimSpace(part), "/"); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// LoadLayers runs these steps in this order. Each applyEnv block writes its own
// fields, but the order still matters three ways:
//   - applyEnvCore replaces cfg.Env whole, so every block that sets an Env
//     field runs after it;
//   - a block that reads another's result runs after it (applyEnvNetPolicy
//     reads the allowlist applyEnvCore set);
//   - the blocks that refuse a bad value report the first one in this order,
//     which is what an operator fixing them one boot at a time sees
//     (TestLoadLayers_EnvRefusalsReportInLoadOrder).
//
// The retired-jail check runs before any env block; the tool defaults and the
// helper wrapper run after them, and validate last.
func LoadLayers(layers ...Layer) (*Config, error) {
	return LoadLayersWith(LoadOptions{}, layers...)
}

// LoadOptions are the ways a caller may ask for a load other than the
// server's.
type LoadOptions struct {
	// OfflineTool is for the commands an operator runs against the store
	// while the server is down or will not start (tokens rewrap, audit
	// verify, migrate). The server's load stops on a retired variable whose
	// value it would loosen by ignoring (the gates, the bounds, and a
	// setting that moved to a yaml key the yaml does not name), and on a bad
	// value in one of the settings applyEnvRuntime reads or in
	// LOOMCYCLE_DEADLINK_GC; none of those settings is used by such a tool,
	// and stopping it would leave the operator without the tool that
	// repairs the deployment. With OfflineTool each of those is recorded in
	// Config.NotEnforced instead, for the tool to print, and the setting is
	// left as if unset, or off where unset would start something: the
	// dead-link sweep.
	//
	// LOOMCYCLE_PG_AUTOMIGRATE is the one such setting a tool does use:
	// tokens and audit open the store with it. A value that is neither 1 nor
	// 0 is recorded too, and read as 0, never as unset: unset would leave a
	// yaml `pg_automigrate: true` in force and migrate the schema under a
	// variable the operator may have written to prevent that. `migrate`
	// loads the same way; it does not read the setting, and migrates when
	// its verb says so.
	//
	// Nothing about which store is opened is relaxed: a retired variable
	// that named the store (retiredStoreEnv) still stops the load, and so
	// does every other error.
	OfflineTool bool
}

// LoadLayersWith is LoadLayers with options. The zero LoadOptions is
// LoadLayers.
func LoadLayersWith(opts LoadOptions, layers ...Layer) (*Config, error) {
	cfg, primaryPath, err := loadLayerTree(layers)
	if err != nil {
		return nil, err
	}
	if err := loadAgentFiles(cfg, primaryPath); err != nil {
		return nil, err
	}
	if err := resolveTeams(cfg, primaryPath); err != nil {
		return nil, err
	}

	applyEnvCore(cfg)

	// A removed variable is deleted with no compatibility read. One whose
	// value asked for something tighter than what now applies, or for data to
	// live elsewhere, stops the load;
	// the rest are said once, where boot, `validate` and `doctor` all print
	// advisories.
	refused := retiredEnvRefusals(os.Environ(), cfg)
	if opts.OfflineTool {
		// Only a refusal about the store itself stops an offline tool.
		var store []string
		for _, r := range refused {
			if name, _, _ := strings.Cut(r, ": "); retiredStoreEnv[name] {
				store = append(store, r)
				continue
			}
			cfg.NotEnforced = append(cfg.NotEnforced, "the server refuses to start with this retired variable set as it is, and this command ignores it: "+r)
		}
		refused = store
	}
	if len(refused) > 0 {
		return nil, fmt.Errorf("retired environment variables are set to something this version does not apply (a tighter bound, a feature kept off, another store, data kept or deleted differently, or a setting that moved to the yaml and is not there), and ignoring them would change this deployment; act on each, then remove its line: %s", strings.Join(refused, " | "))
	}
	cfg.Warnings = append(cfg.Warnings, retiredEnvWarnings(os.Environ())...)
	// What v1.172.0 removed (RFC GW §9 step 4): an operator's agent that
	// still names it stops the start, every use in one error. The variables
	// are refused above, as retired ones.
	if uses := removedUseErrors(layers, cfg.mdRemovedUses); len(uses) > 0 {
		return nil, joinRemoved(uses)
	}
	cfg.bundledWorkspace = bundledWorkspaceGrants(cfg, layers)
	cfg.bundledGitRemote = bundledGitRemotes(cfg, layers)

	if err := applyEnvStorage(cfg, opts.OfflineTool); err != nil {
		return nil, err
	}
	applyEnvSQLMem(cfg)
	applyEnvNetPolicy(cfg)
	applyEnvListeners(cfg)
	applyEnvSweepers(cfg)
	if err := applyEnvAudit(cfg); err != nil {
		return nil, err
	}
	if err := applyEnvACLLive(cfg); err != nil {
		return nil, err
	}
	applyEnvTraceIndex(cfg)
	if err := applyRetention(cfg); err != nil {
		return nil, err
	}
	if err := applyTenantTelemetry(cfg); err != nil {
		return nil, err
	}
	if err := applyAuthLoginOrigins(cfg); err != nil {
		return nil, err
	}
	applyEnvClusterSweeps(cfg)
	applyEnvLoopTuning(cfg)
	applyEnvMemory(cfg)
	if err := applyEnvDeadLinkGC(cfg, opts.OfflineTool); err != nil {
		return nil, err
	}
	if err := applyEnvToolLimits(cfg); err != nil {
		return nil, err
	}
	applyEnvChannels(cfg)
	if err := applyEnvCodeAgents(cfg); err != nil {
		return nil, err
	}
	applyEnvMetrics(cfg)
	if err := applyMetrics(cfg); err != nil {
		return nil, err
	}
	applyEnvScheduler(cfg)
	applyEnvWebhooks(cfg)
	if err := applyEnvA2A(cfg); err != nil {
		return nil, err
	}
	if err := applyEnvCluster(cfg); err != nil {
		return nil, err
	}
	applyEnvMCP(cfg)
	if err := applyEnvRuntime(cfg, opts.OfflineTool); err != nil {
		return nil, err
	}

	// The throughput-measurement block's defaults.
	applyTimeoutScaling(cfg)

	// RFC BA: skills are on-demand (loaded via the Skill tool), not bundled
	// into the prompt. Auto-add the Skill tool to every agent that may use a
	// skill so on-demand access is the default. No skills-root/prompt work
	// here anymore — the SkillsRoot registry is loaded once at boot in
	// cmd/loomcycle (shared with the Skill/SkillDef tools + the Library).
	addSkillToolDefaults(cfg)

	// v0.8.7 default-add: every agent gets Context auto-appended to its tools
	// unless `disable_context: true` is set.
	addContextToolDefaults(cfg)

	// RFC FZ D8: one operator wrapper confines every helper command.
	cfg.Env.HelperWrapper = strings.TrimSpace(os.Getenv("LOOMCYCLE_HELPER_WRAPPER"))
	cfg.Env.RenderPDFCommand = strings.TrimSpace(os.Getenv("LOOMCYCLE_RENDER_PDF_COMMAND"))
	cfg.Env.RenderDiagramCommand = strings.TrimSpace(os.Getenv("LOOMCYCLE_RENDER_DIAGRAM_COMMAND"))
	stampHelperWrapper(cfg)

	if err := validate(cfg); err != nil {
		return nil, err
	}
	return cfg, nil
}

// loadLayerTree builds the defaulted Config and merges the layers into it.
// It returns the last disk layer's path, which prompt files resolve against.
func loadLayerTree(layers []Layer) (*Config, string, error) {
	cfg := &Config{
		Concurrency: Concurrency{
			MaxConcurrentRuns:      8,
			MaxQueueDepth:          32,
			MaxQueuedRunsPerUser:   16,
			MaxQueuedWalksPerGroup: 100,
		},
	}

	// Drop the no-yaml sentinel (a "" path / empty in-memory layer = the
	// MDs-only path).
	src := make([]Layer, 0, len(layers))
	for _, l := range layers {
		if l.Data == nil && l.Name == "" {
			continue
		}
		src = append(src, l)
	}
	// Before any layer's text is ${...}-expanded.
	cfg.Warnings = append(cfg.Warnings, denyDeclaredPrincipalBearers(src)...)

	// primaryPath is the LAST disk-file layer — used for configDir + relative
	// system_prompt_file resolution. Embedded layers (Data != nil) have no
	// directory and never set it; a presets-only stack leaves it "" (relative
	// prompts then resolve against cwd, matching the no-yaml path). A relative
	// system_prompt_file in an operator layer resolves against the LAST file's
	// directory; bundles inline the prompt (RFC AN P1 caveat).
	primaryPath := ""
	for _, l := range src {
		if l.Data == nil {
			primaryPath = l.Name
		}
	}
	// What the layer assembly had to say about a layer (see Layer.Warnings).
	for _, l := range src {
		cfg.Warnings = append(cfg.Warnings, l.Warnings...)
	}

	switch {
	case len(src) == 1 && src[0].Data == nil:
		// Single disk file — the historical path, byte-identical (no merge round-trip).
		raw, err := os.ReadFile(src[0].Name)
		if err != nil {
			return nil, "", fmt.Errorf("read %s: %w", src[0].Name, err)
		}
		expanded := expandLayer(string(raw))
		if err := refuseAssemblyKeys(src[0], expanded); err != nil {
			return nil, "", err
		}
		var doc yaml.Node
		if err := yaml.Unmarshal([]byte(expanded), &doc); err != nil {
			return nil, "", fmt.Errorf("parse %s: %w", src[0].Name, err)
		}
		if len(doc.Content) > 0 {
			nodes := yamlKeyNodes(doc.Content[0])
			if err := checkDurationKeys(nodes); err != nil {
				return nil, "", err
			}
			cfg.yamlKeys = keySet(nodes)
		}
		if err := yaml.Unmarshal([]byte(expanded), cfg); err != nil {
			return nil, "", fmt.Errorf("parse %s: %w", src[0].Name, err)
		}
		if abs, err := filepath.Abs(filepath.Dir(src[0].Name)); err == nil {
			cfg.configDir = abs
		}
	case len(src) >= 1:
		// RFC AN/AQ: deep-merge the YAML trees (≥2 layers, or a single in-memory
		// preset/bundle), then unmarshal the merged whole.
		merged, overrides, err := mergeLayers(src)
		if err != nil {
			return nil, "", err
		}
		if len(overrides) > 0 {
			if os.Getenv("LOOMCYCLE_CONFIG_STRICT") == "1" {
				return nil, "", fmt.Errorf("config: %d cross-layer override(s) with LOOMCYCLE_CONFIG_STRICT=1: %s", len(overrides), strings.Join(overrides, "; "))
			}
			for _, o := range overrides {
				cfg.Warnings = append(cfg.Warnings, "config layer override: "+o)
			}
		}
		nodes := yamlKeyNodes(merged)
		if err := checkDurationKeys(nodes); err != nil {
			return nil, "", err
		}
		cfg.yamlKeys = keySet(nodes)
		out, err := yaml.Marshal(merged)
		if err != nil {
			return nil, "", fmt.Errorf("re-marshal merged config: %w", err)
		}
		if err := yaml.Unmarshal(out, cfg); err != nil {
			return nil, "", fmt.Errorf("parse merged config: %w", err)
		}
		if primaryPath != "" {
			if abs, err := filepath.Abs(filepath.Dir(primaryPath)); err == nil {
				cfg.configDir = abs
			}
		}
	}
	return cfg, primaryPath, nil
}

// loadAgentFiles discovers the MD-defined agents and resolves every
// system_prompt_file. Part of LoadLayers.
func loadAgentFiles(cfg *Config, primaryPath string) error {
	// Discover MD-defined agents BEFORE resolveSystemPromptFiles so
	// the file-resolution pass sees a merged map. We read the env var
	// inline here because the full Env struct is populated later in
	// this function — re-shuffling that order would risk subtler
	// regressions for one early reader. The book-keeping copy onto
	// cfg.Env.AgentsRoot lands in the env-block below.
	//
	// Discovery runs OUTSIDE the `if path != ""` guard so the
	// MDs-as-sole-source-of-truth deployment works (operator sets
	// LOOMCYCLE_AGENTS_ROOT and omits the yaml entirely; cfg.Agents
	// is populated purely from MDs).
	if root, defaulted := contentRoot("LOOMCYCLE_AGENTS_ROOT", "agents"); root != "" {
		if err := discoverAgents(cfg, root, defaulted); err != nil {
			return err
		}
	}
	// Resolve any agent's system_prompt_file → system_prompt (for both
	// yaml-declared and discovered agents that set the field). Also
	// outside the path-guard for the MDs-only path. With path == "",
	// configDir is empty → relative paths resolve against cwd; absolute
	// paths still work; this matches the documented semantic ("relative
	// paths resolve against the YAML config file's directory" reduces
	// to "the process's cwd" when there is no YAML).
	if err := resolveSystemPromptFiles(cfg, primaryPath); err != nil {
		return err
	}
	return nil
}

// applyEnvCore builds cfg.Env from the provider keys, listener, auth and
// tool switches, with the sweeper and retention defaults the later blocks
// read. It replaces cfg.Env whole, so it runs before every applyEnv block.
func applyEnvCore(cfg *Config) {
	cfg.Env = Env{
		OpenAIAPIKey:             os.Getenv("OPENAI_API_KEY"),
		VoyageAPIKey:             os.Getenv("VOYAGE_API_KEY"),
		OllamaBaseURL:            getenvDefault("OLLAMA_BASE_URL", "http://localhost:11434"),
		OllamaAPIKey:             os.Getenv("OLLAMA_API_KEY"),
		OllamaCloudBaseURL:       getenvDefault("OLLAMA_CLOUD_BASE_URL", "https://ollama.com"),
		DeepSeekBaseURL:          os.Getenv("DEEPSEEK_BASE_URL"),
		GeminiAPIKey:             os.Getenv("GEMINI_API_KEY"),
		GeminiBaseURL:            os.Getenv("GEMINI_BASE_URL"),
		ListenAddr:               getenvDefault("LOOMCYCLE_LISTEN_ADDR", "127.0.0.1:8787"),
		PublicURL:                strings.TrimRight(strings.TrimSpace(os.Getenv("LOOMCYCLE_PUBLIC_URL")), "/"),
		AuthMode:                 strings.TrimSpace(os.Getenv("LOOMCYCLE_AUTH_MODE")),
		UIInsecureCookies:        os.Getenv("LOOMCYCLE_UI_INSECURE_COOKIES") == "1",
		WebUIDir:                 strings.TrimSpace(os.Getenv("LOOMCYCLE_WEBUI_DIR")),
		WebUIBundleURL:           strings.TrimSpace(os.Getenv("LOOMCYCLE_WEBUI_BUNDLE_URL")),
		WebUIBundleSHA256:        strings.TrimSpace(os.Getenv("LOOMCYCLE_WEBUI_BUNDLE_SHA256")),
		AuthToken:                os.Getenv("LOOMCYCLE_AUTH_TOKEN"),
		OperatorTokenPepper:      os.Getenv("LOOMCYCLE_OPERATOR_TOKEN_PEPPER"),
		SecretKey:                os.Getenv("LOOMCYCLE_SECRET_KEY"),
		SecretKeyPrevious:        os.Getenv("LOOMCYCLE_SECRET_KEY_PREVIOUS"),
		AuditLogPath:             os.Getenv("LOOMCYCLE_AUDIT_LOG_PATH"),
		OperatorKeyRestriction:   os.Getenv("LOOMCYCLE_OPERATOR_KEY_RESTRICTION") == "1",
		CodeJSAuthoring:          os.Getenv(codeauthor.EnvVar),
		ACLMode:                  os.Getenv("LOOMCYCLE_ACL"),
		ACLCacheTTLSeconds:       getenvInt("LOOMCYCLE_ACL_CACHE_TTL_SECONDS", 5),
		TokenAuthorityInherit:    os.Getenv("LOOMCYCLE_TOKEN_AUTHORITY_INHERIT") == "1",
		PublicConfig:             os.Getenv("LOOMCYCLE_PUBLIC_CONFIG") == "1",
		AllowOpenMode:            os.Getenv("LOOMCYCLE_ALLOW_OPEN_MODE") == "1",
		AllowShortSecrets:        os.Getenv("LOOMCYCLE_ALLOW_SHORT_SECRETS") == "1",
		DataDir:                  getenvDefault("LOOMCYCLE_DATA_DIR", "./data"),
		HTTPHostAllowlist:        splitCSV(os.Getenv("LOOMCYCLE_HTTP_HOST_ALLOWLIST")),
		HTTPPrivateHostAllowlist: splitCSV(os.Getenv("LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST")),
		MCPAllowPrivateIPs:       getenvBool("LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS", true),
		HTTPCallerAuthoritative:  os.Getenv("LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE") == "1",
		HTTPUserAgent:            strings.TrimSpace(os.Getenv("LOOMCYCLE_HTTP_USER_AGENT")),
		TeamSubscriptions:        os.Getenv("LOOMCYCLE_TEAM_SUBSCRIPTIONS") == "1",
		MaxInteractiveChildren:   getenvInt("LOOMCYCLE_MAX_INTERACTIVE_CHILDREN", 0),
		MaxLiveChildrenPerRun:    getenvInt("LOOMCYCLE_MAX_LIVE_CHILDREN_PER_RUN", 0),
		BraveAPIKey:              os.Getenv("BRAVE_API_KEY"),
		SerperAPIKey:             os.Getenv("SERPER_API_KEY"),
		ExaAPIKey:                os.Getenv("EXA_API_KEY"),
		TavilyAPIKey:             os.Getenv("TAVILY_API_KEY"),
		WebSearchProvenance:      os.Getenv("LOOMCYCLE_WEBSEARCH_PROVENANCE") == "1",
		GitPushHosts:             splitCSV(os.Getenv("LOOMCYCLE_GIT_PUSH_HOSTS")),
		GitAuthorName:            strings.TrimSpace(os.Getenv("LOOMCYCLE_GIT_AUTHOR_NAME")),
		GitAuthorEmail:           strings.TrimSpace(os.Getenv("LOOMCYCLE_GIT_AUTHOR_EMAIL")),
		SkillsRoot:               defaultedRoot(cfg, "LOOMCYCLE_SKILLS_ROOT", "skills"),
		AgentsRoot:               defaultedRoot(cfg, "LOOMCYCLE_AGENTS_ROOT", "agents"),
		HelpRoot:                 defaultedRoot(cfg, "LOOMCYCLE_HELP_ROOT", "help"),
		ConfiguredRunTTL:         24 * time.Hour,
		MaxConfiguredRunsPerUser: 100,
		// Retention defaults: every family's mode is off, and the definitions
		// family keeps 5 versions. applyRetention overrides these from the
		// yaml `retention:` block.
		RetentionDefsMode:      "off",
		RetentionDefsKeepLastN: retentionDefsKeepLastNDefault,
	}
}

// contentRoot resolves one content directory (skills, agents, help topics).
// The variable wins whenever it is set, including set to the empty string,
// which means "no root" and is how an operator declines the default. Unset,
// the root is <LOOMCYCLE_CONFIG_DIR>/<sub> when that directory exists, so a
// deployment that keeps its content beside its yaml needs no second path.
// Anything else (no config dir, no such subdirectory, a stat error) is no
// root, as before the default existed.
//
// defaulted is true only when the returned root is that adopted subdirectory.
func contentRoot(envName, sub string) (root string, defaulted bool) {
	if v, ok := os.LookupEnv(envName); ok {
		return v, false
	}
	dir := strings.TrimSpace(os.Getenv("LOOMCYCLE_CONFIG_DIR"))
	if dir == "" {
		return "", false
	}
	p := filepath.Join(dir, sub)
	// #nosec G703 -- the operator's own LOOMCYCLE_CONFIG_DIR joined with one of three constant subdirectory names; no request or model input reaches it
	if fi, err := os.Stat(p); err == nil && fi.IsDir() {
		return p, true
	}
	return "", false
}

// defaultedRoot is contentRoot for the Env block: it also records, for the
// boot to log, a root that was adopted by default. An operator who did not set
// the variable should be able to see that a directory is being read.
func defaultedRoot(cfg *Config, envName, sub string) string {
	root, defaulted := contentRoot(envName, sub)
	if defaulted {
		cfg.Notices = append(cfg.Notices, envName+" is not set: using "+root+", found under LOOMCYCLE_CONFIG_DIR")
	}
	return root
}

// applyEnvStorage reads the storage block's env overrides and defaults the
// backend. Part of LoadLayers. offlineTool (LoadOptions.OfflineTool) records a
// bad automigrate value in cfg.NotEnforced and reads it as 0.
func applyEnvStorage(cfg *Config, offlineTool bool) error {
	// Env-overrides for the storage block. Env wins over YAML so prod
	// deploys can keep PG_DSN out of version-controlled config files.
	// Empty env values fall through to whatever YAML provided.
	// A value of only whitespace is no DSN (see inferStorageBackend).
	if v := os.Getenv("LOOMCYCLE_PG_DSN"); strings.TrimSpace(v) != "" {
		cfg.Storage.PgDSN = v
	}
	if v := os.Getenv("LOOMCYCLE_PG_DIRECT_DSN"); strings.TrimSpace(v) != "" {
		cfg.Storage.PgDirectDSN = v
	}
	if strings.TrimSpace(cfg.Storage.PgDirectDSN) == "" {
		cfg.Storage.PgDirectDSN = ""
	}
	if cfg.Storage.PgDirectDSN != "" && strings.TrimSpace(cfg.Storage.PgDSN) == "" && cfg.Storage.Backend != "sqlite" {
		return errors.New("storage.pg_direct_dsn (LOOMCYCLE_PG_DIRECT_DSN) is set and storage.pg_dsn (LOOMCYCLE_PG_DSN) is not: the direct address only adds to it")
	}
	// The pool sizes are int32: parse at that width so an out-of-range value
	// is refused like any typo instead of wrapping into another number.
	if v := os.Getenv("LOOMCYCLE_PG_MAX_OPEN_CONNS"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 32); err == nil && n > 0 {
			cfg.Storage.PgMaxOpenConns = int32(n)
		}
	}
	if v := os.Getenv("LOOMCYCLE_PG_MIN_IDLE_CONNS"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 32); err == nil && n >= 0 {
			cfg.Storage.PgMinIdleConns = int32(n)
		}
	}
	// 1 and 0 are the two settings. Anything else stops the load: read as
	// "not a setting", a `false` written to keep migration off left a yaml
	// `pg_automigrate: true` in force and the schema migrated at boot.
	switch strings.TrimSpace(os.Getenv("LOOMCYCLE_PG_AUTOMIGRATE")) {
	case "":
	case "1":
		cfg.Storage.PgAutoMigrate = true
	case "0":
		cfg.Storage.PgAutoMigrate = false
	default:
		const bad = "LOOMCYCLE_PG_AUTOMIGRATE: the value is not 1 (migrate the schema at boot) or 0 (do not)"
		if !offlineTool {
			return errors.New(bad)
		}
		// Off, not the yaml's setting: see LoadOptions.OfflineTool.
		cfg.Storage.PgAutoMigrate = false
		cfg.NotEnforced = append(cfg.NotEnforced, "the server refuses to start with this value, and this command reads it as 0 (it does not migrate the schema when it opens the store): "+bad)
	}
	cfg.Storage.BackendInferred = cfg.Storage.Backend == ""
	cfg.Storage.Backend = inferStorageBackend(cfg.Storage.Backend, cfg.Storage.PgDSN)
	return nil
}

// SeparateDirectDSN reports whether the store has a second address, past the
// pooler that PgDSN then is.
func (s StorageConfig) SeparateDirectDSN() bool {
	return s.PgDirectDSN != "" && s.PgDirectDSN != s.PgDSN
}

// SQLMemOn reports whether SQL Memory is on: the yaml's explicit choice, else
// what LoadLayers inferred from the store.
func (s StorageConfig) SQLMemOn() bool {
	return s.SqlMemEnabled != nil && *s.SqlMemEnabled
}

// SQLMemOffForMissingDSN reports SQL Memory left off only because a Postgres
// store has no aux DSN, for the boot to warn about. It is false when the yaml
// turned SQL Memory off: that is a choice, not an omission.
func (s StorageConfig) SQLMemOffForMissingDSN() bool {
	return s.SqlMemInferred && s.Backend == "postgres" && !s.SQLMemOn()
}

// inferSQLMemEnabled answers for a yaml that does not say. backend is the
// resolved store backend. SQLite hosts the scopes as files under the data
// directory, so nothing more is needed. Postgres hosts them in a separate
// database, so the aux DSN is the operator's opt-in: without one SQL Memory
// stays off rather than stopping the boot. An unexpanded ${NAME} reference is
// not a DSN (see inferStorageBackend).
func inferSQLMemEnabled(backend, sqlMemPgDSN string) bool {
	if backend != "postgres" {
		return true
	}
	dsn := strings.TrimSpace(sqlMemPgDSN)
	return dsn != "" && !strings.HasPrefix(dsn, "${")
}

// inferStorageBackend resolves the backend the operator did not name: a
// configured DSN means Postgres, none means SQLite. An explicit yaml value is
// returned untouched (an unknown one is refused when the store is opened), so
// a config that says sqlite stays on SQLite whatever DSN the environment
// carries.
func inferStorageBackend(explicit, pgDSN string) string {
	if explicit != "" {
		return explicit
	}
	// A yaml pg_dsn that is still a ${NAME} reference is not a DSN: the
	// loader never interpolates the store's own DSN, so the text is left as
	// written when the environment does not carry the variable. Neither is
	// one of only whitespace, which an env file leaves behind a blanked line.
	if dsn := strings.TrimSpace(pgDSN); dsn != "" && !strings.HasPrefix(dsn, "${") {
		return "postgres"
	}
	return "sqlite"
}

// applyEnvSQLMem reads the SQL Memory env overrides, then defaults every
// bound the operator left unset. Part of LoadLayers.
func applyEnvSQLMem(cfg *Config) {
	// A path of this host, like the data dir: it stays an env setting so one
	// yaml serves hosts that keep their scope files in different places.
	if v := os.Getenv("LOOMCYCLE_SQLMEM_ROOT"); v != "" {
		cfg.Storage.SqlMemRoot = v
	}
	if v := os.Getenv("LOOMCYCLE_SQLMEM_QUOTA_BYTES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.Storage.SqlMemQuotaBytes = n
		}
	}
	if v := os.Getenv("LOOMCYCLE_SQLMEM_AUDIT_MODE"); v != "" {
		cfg.Storage.SqlMemAuditMode = v
	}
	if v := os.Getenv("LOOMCYCLE_SQLMEM_PG_DSN"); v != "" {
		cfg.Storage.SqlMemPgDSN = v
	}
	if cfg.Storage.SqlMemEnabled == nil {
		on := inferSQLMemEnabled(cfg.Storage.Backend, cfg.Storage.SqlMemPgDSN)
		cfg.Storage.SqlMemEnabled = &on
		cfg.Storage.SqlMemInferred = true
	}
	if v := os.Getenv("LOOMCYCLE_SQLMEM_SCOPE_TTL_MS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			cfg.Storage.SqlMemScopeTTLMS = n
		}
	}
	if v := os.Getenv("LOOMCYCLE_SQLMEM_TOTAL_MAX_BYTES"); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
			cfg.Storage.SqlMemTotalMaxBytes = n
		}
	}
	if v := os.Getenv("LOOMCYCLE_SQLMEM_SHARED_SCHEMAS"); v != "" {
		var names []string
		for _, n := range strings.Split(v, ",") {
			if n = strings.TrimSpace(n); n != "" {
				names = append(names, n)
			}
		}
		cfg.Storage.SqlMemSharedSchemas = names
	}
	// Defaults for the bounds the operator did not set. quota stays 0 (off);
	// timeout/rows get sensible ceilings; audit defaults to full.
	if cfg.Storage.SqlMemStatementTimeoutMS == 0 {
		cfg.Storage.SqlMemStatementTimeoutMS = 30000
	}
	if cfg.Storage.SqlMemMaxRows == 0 {
		cfg.Storage.SqlMemMaxRows = 10000
	}
	// The same value as sqlmem.DefaultMaxResultBytes (which also applies when a
	// Manager is built without it); config does not import sqlmem for one
	// constant. A non-positive yaml value takes the default, never "no cap".
	if cfg.Storage.SqlMemMaxResultBytes <= 0 {
		cfg.Storage.SqlMemMaxResultBytes = 8 << 20
	}
	if cfg.Storage.SqlMemAuditMode == "" {
		cfg.Storage.SqlMemAuditMode = "full"
	}
	// Explicit-transaction bounds (Phase 3a). A txn TTL ensures a held scope
	// connection is reclaimed if an agent abandons a transaction; the
	// MaxOpenTxns cap bounds total pinned connections. Both apply only when the
	// agent uses sql_begin.
	if cfg.Storage.SqlMemTxnTimeoutMS == 0 {
		cfg.Storage.SqlMemTxnTimeoutMS = 30000
	}
	if cfg.Storage.SqlMemMaxOpenTxns == 0 {
		cfg.Storage.SqlMemMaxOpenTxns = DefaultSqlMemMaxOpenTxns
	}
	applyCapacityDefaults(cfg)
	// SAVEPOINT nesting depth cap (Phase 3b). Bounds the in-memory savepoint
	// stack per transaction; a nested sql_begin past it errors.
	if cfg.Storage.SqlMemMaxTxnDepth == 0 {
		cfg.Storage.SqlMemMaxTxnDepth = 16
	}
	if cfg.Storage.SqlMemBatchMaxStatements <= 0 {
		cfg.Storage.SqlMemBatchMaxStatements = 50
	}
	if v := os.Getenv("LOOMCYCLE_SQLMEM_DEFINE_IN_RUNS"); v != "" {
		cfg.Storage.SqlMemDefineInRuns, _ = strconv.ParseBool(v)
	}
}

// addContextToolDefaults appends "Context" to every agent's
// Tools unless DisableContext is set (or "Context" is already
// listed). v0.8.7 introspection is foundational for self-evolving
// agents; missing it is a footgun. Operators with airgapped agents
// opt out per-agent via `disable_context: true`.
func addContextToolDefaults(cfg *Config) {
	for name, def := range cfg.Agents {
		AddContextToolDefault(&def)
		cfg.Agents[name] = def
	}
}

// AddContextToolDefault applies the Context default-add to ONE agent. It is
// exported because an agent defined at runtime never passes through config
// load: the runtime resolver (lookup.NormalizeAgentDef) calls this too, so a
// runtime-created agent gets the tool a yaml agent gets, by the same rule.
// Idempotent. Calc, the other default tool, deliberately does not follow this
// path: it is added at resolution only (EffectiveTools), so it never enters a
// static agent's hashed list as Context does here.
func AddContextToolDefault(def *AgentDef) {
	if def.DisableContext {
		return
	}
	if _, removed := SplitTools(def.Tools); ToolRemoved("Context", removed) {
		return
	}
	for _, t := range def.Tools {
		// Case-insensitive match. An operator's lowercase
		// `tools: [context]` is a typo, not an explicit
		// listing — but case-sensitive eq would let the typo
		// double-add (yielding [context, Context]) and confuse
		// the per-run dispatcher's case-sensitive registry
		// lookup. PR 3 review fix.
		if strings.EqualFold(t, "Context") {
			return
		}
	}
	// A fresh slice: def.Tools may share its backing array with a stored or
	// cached definition, which an in-place append would write through.
	def.Tools = append(append([]string(nil), def.Tools...), "Context")
}

// DefaultTools are the tools the runtime adds to an agent's tools by default,
// and so the only names a "-Name" entry in tools may remove. Skill is not one:
// its auto-add is governed by the skills allowlist (`skills: [-*]`). They are
// added at two different points: Context into the tools list itself (at
// config load and when a runtime definition is read, AddContextToolDefault),
// the rest only when a run's toolset is resolved (EffectiveTools).
func DefaultTools() []string { return []string{"Context", "Calc"} }

// resolvedDefaultTools are the default tools added only at resolution, never
// written into a tools list that is stored, hashed or used as a fork ceiling:
// an agent's tools are content-identifying, so a default added there would
// change the hash of every existing definition the version it ships in.
// Context predates this and keeps its load/read add.
func resolvedDefaultTools() []string { return []string{"Calc"} }

// IsResolvedDefaultTool reports whether name is a default tool added at
// resolution (EffectiveTools). Every agent holds one unless its tools remove
// it, so a tools ceiling treats it as held: listing it explicitly widens
// nothing the agent would not have had.
func IsResolvedDefaultTool(name string) bool {
	for _, d := range resolvedDefaultTools() {
		if name == d {
			return true
		}
	}
	return false
}

// EffectiveTools is an agent's tools as a run resolves them: the list itself,
// plus each resolution-time default tool (Calc) the list neither removes nor
// already grants. It is the one place that default is added — a run's toolset
// (filterTools), the patterns a skill is checked against, the hooks a run may
// name and the listings all call it — and it is never written back, so no
// stored definition or content hash carries it. It returns tools itself when
// nothing is added.
func EffectiveTools(tools []string) []string {
	grants, removed := SplitTools(tools)
	var add []string
	for _, d := range resolvedDefaultTools() {
		if ToolRemoved(d, removed) || grantsByName(grants, d) {
			continue
		}
		add = append(add, d)
	}
	if len(add) == 0 {
		return tools
	}
	// A fresh slice: tools may share its backing array with a stored or cached
	// definition, which an in-place append would write through.
	return append(append([]string(nil), tools...), add...)
}

// grantsByName reports whether grants already covers name: listed as is, or
// by a trailing-* pattern (the glob the tool policy honours). Only to keep
// EffectiveTools from restating a tool; a duplicate would grant nothing more.
func grantsByName(grants []string, name string) bool {
	for _, g := range grants {
		if g == name || (strings.HasSuffix(g, "*") && strings.HasPrefix(name, g[:len(g)-1])) {
			return true
		}
	}
	return false
}

// HoldsTool reports whether an agent's tools list grants the tool name: listed
// or matched by a trailing-* pattern, and not removed. The same rule
// CheckAgentWorkspaceApp holds an app grant's tools to.
func HoldsTool(tools []string, name string) bool {
	grants, removed := SplitTools(EffectiveTools(tools))
	return grantsByName(grants, name) && !ToolRemoved(name, removed)
}

// SplitTools separates an agent's tools into the grants (names and globs, as
// written) and the removals: the names of the "-Name" entries, without the
// minus. Every reader of a tools list goes through this rather than parsing
// the minus itself, so the one rule cannot drift between them. A removal is
// applied after the grants are matched, so tools: ["*", "-Context"] does not
// grant Context.
func SplitTools(tools []string) (grants, removed []string) {
	for _, t := range tools {
		if name, ok := strings.CutPrefix(t, "-"); ok {
			removed = append(removed, name)
			continue
		}
		grants = append(grants, t)
	}
	return grants, removed
}

// ToolRemoved reports whether removed (from SplitTools) removes the tool name.
// Case-insensitive, as the Context default-add matches an explicit listing.
func ToolRemoved(name string, removed []string) bool {
	for _, r := range removed {
		if strings.EqualFold(r, name) {
			return true
		}
	}
	return false
}

// WithRemovals returns tools with every removal entry of from that tools does
// not already carry appended, so a definition derived from another (a fork of
// its lineage root, a stored version over its static base) cannot drop the
// other's removal by restating its tools without it. It returns tools itself
// when nothing is added, so a definition without removals is unchanged.
func WithRemovals(tools, from []string) []string {
	_, have := SplitTools(tools)
	_, want := SplitTools(from)
	var add []string
	for _, name := range want {
		if !ToolRemoved(name, have) {
			add = append(add, "-"+name)
			have = append(have, name)
		}
	}
	if len(add) == 0 {
		return tools
	}
	// A fresh slice: tools may share its backing array with a stored definition.
	return append(append([]string(nil), tools...), add...)
}

// ValidateToolRemovals refuses a "-Name" entry in tools that names no default
// tool. Only removals are judged: an ordinary name stays unvalidated, as it
// always was. Removing a tool the runtime does not add would do nothing, so
// the entry is refused rather than stored to look like a gate.
func ValidateToolRemovals(tools []string) error {
	_, removed := SplitTools(tools)
	for _, name := range removed {
		if strings.EqualFold(name, "Skill") {
			return fmt.Errorf("tools: `-%s`: the Skill tool is not removed in tools; `skills: [-*]` turns it off", name)
		}
		known := false
		for _, d := range DefaultTools() {
			if strings.EqualFold(name, d) {
				known = true
				break
			}
		}
		if !known {
			return fmt.Errorf("tools: `-%s`: only a default tool (%s) can be removed; leave it out instead", name, strings.Join(DefaultTools(), ", "))
		}
	}
	return nil
}

// validateVolumes checks the top-level `volumes:` map (RFC AH Phase 1)
// and normalises each path to absolute in place. Rules:
//   - Mode is one of "ro" / "rw" / "" (empty defaults to rw).
//   - Path is required, must already exist, and must be a directory.
//     Static volumes map EXISTING infrastructure — the runtime never
//     creates one — so a missing/non-dir path is a config-load error
//     (surfaced here rather than as a baffling call-time failure).
//   - At most one volume may be `default: true`.
//
// Paths are resolved to absolute so the run-start binding resolution +
// the tools' resolveInsideRoot get a stable root independent of process
// cwd. Symlinks are left intact here; resolveInsideRoot EvalSymlinks at
// call time (the TOCTOU-safe containment check is unchanged).
func validateVolumes(c *Config) error {
	defaultSeen := ""
	dynamicRootSeen := ""
	// Deterministic iteration order so the "two defaults" error names a
	// stable pair across runs (Go map order is randomised).
	names := make([]string, 0, len(c.Volumes))
	for name := range c.Volumes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v := c.Volumes[name]
		if name == "" {
			return fmt.Errorf("volumes: empty volume name")
		}
		switch v.Mode {
		case "", "rw", "ro":
		default:
			return fmt.Errorf("volumes.%s: invalid mode %q (want \"rw\", \"ro\", or empty for rw)", name, v.Mode)
		}
		if v.Path == "" {
			return fmt.Errorf("volumes.%s: path is required", name)
		}
		abs, err := filepath.Abs(v.Path)
		if err != nil {
			return fmt.Errorf("volumes.%s: resolve path %q: %w", name, v.Path, err)
		}
		info, err := os.Stat(abs)
		if err != nil {
			return fmt.Errorf("volumes.%s: path %q must already exist (static volumes map existing infrastructure; the runtime never creates them): %w", name, abs, err)
		}
		if !info.IsDir() {
			return fmt.Errorf("volumes.%s: path %q is not a directory", name, abs)
		}
		v.Path = abs
		c.Volumes[name] = v
		if v.Default {
			if defaultSeen != "" {
				return fmt.Errorf("volumes: at most one volume may be default:true (found %q and %q)", defaultSeen, name)
			}
			defaultSeen = name
		}
		// RFC AH Phase 2a: at most one static volume may be the dynamic
		// root — the single operator-blessed parent the VolumeDef substrate
		// provisions (and confines) dynamic volumes inside. Two roots would
		// make "which parent does a create land in" ambiguous.
		if v.DynamicRoot {
			if dynamicRootSeen != "" {
				return fmt.Errorf("volumes: at most one volume may be dynamic_root:true (found %q and %q)", dynamicRootSeen, name)
			}
			dynamicRootSeen = name
		}
	}
	return validateVolumeDownloads(c, dynamicRootSeen)
}

// validateVolumeDownloads refuses downloads: true where it would open
// tenants' dynamic volumes to the download route under a shared name: on the dynamic root itself, and on
// a volume at, above or inside it (<dynamic_root>/<tenant>/<name> is one
// tenant's volume). Without downloads a volume inside the dynamic root only
// warns: an operator may have mapped one on purpose, but the file tools reach
// it from every tenant's agents. Paths are compared resolved, so a symlinked
// layout is caught too. Run after every path is made absolute.
func validateVolumeDownloads(c *Config, dynamicRoot string) error {
	var dynReal string
	if dynamicRoot != "" {
		r, err := filepath.EvalSymlinks(c.Volumes[dynamicRoot].Path)
		if err != nil {
			return fmt.Errorf("volumes.%s: resolve path: %w", dynamicRoot, err)
		}
		dynReal = r
	}
	names := make([]string, 0, len(c.Volumes))
	for name := range c.Volumes {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		v := c.Volumes[name]
		if v.DynamicRoot {
			if v.Downloads {
				return fmt.Errorf("volumes.%s: downloads: true cannot be set on the dynamic_root volume (it holds every tenant's dynamic volumes)", name)
			}
			continue
		}
		if dynReal == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(v.Path)
		if err != nil {
			return fmt.Errorf("volumes.%s: resolve path: %w", name, err)
		}
		switch holds, inside := PathHolds(real, dynReal), PathHolds(dynReal, real); {
		case holds && v.Downloads:
			return fmt.Errorf("volumes.%s: downloads: true cannot be set on a volume whose path holds the dynamic_root volume %q", name, dynamicRoot)
		case holds:
			// The file tools fence the dynamic root off through such a volume.
		case inside && v.Downloads:
			return fmt.Errorf("volumes.%s: downloads: true cannot be set on a volume whose path is inside the dynamic_root volume %q: it would open one tenant's files to the download route under a name every tenant shares; move it out of that directory", name, dynamicRoot)
		case inside:
			c.Warnings = append(c.Warnings, fmt.Sprintf("volumes.%s: path is inside the dynamic_root volume %q, where each tenant's own volumes are kept; "+
				"a static volume is shared by every tenant, so agents of any tenant bound to it reach those files. Move it out of that directory unless you mean that.", name, dynamicRoot))
		}
	}
	return nil
}

// PathHolds reports whether dir is p or a directory above it. It compares the
// text of two clean paths: resolve symlinks first where they matter.
func PathHolds(dir, p string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ResolveAgentModel returns (provider, model, pattern) for the named agent,
// walking model aliases and provider defaults. pattern is non-empty (and model
// "") when the agent pins a RFC BG model_pattern alias — the resolver turns the
// glob into a concrete model at run admission.
func (c *Config) ResolveAgentModel(agent string) (provider string, model string, pattern string, err error) {
	def, ok := c.Agents[agent]
	if !ok {
		return "", "", "", fmt.Errorf("unknown agent %q", agent)
	}
	return c.ResolveAgentDefModel(agent, def)
}

// ExpandServiceModel resolves the model of a SERVICE block — memory.embedder,
// memory.reranker — the way an agent's model resolves: a key in the top-level
// models: map expands to its concrete model, and fills the provider when the
// block names none (an explicit provider still wins). So an operator who keeps
// every model name in one models: map can point the embedder at `local-embedding`
// instead of repeating the concrete tag — which before this reached the provider
// as a literal model name ("model local-embedding not found").
//
// A model_pattern alias is refused: it resolves against the live model list at
// run admission, and a service block is built once, at boot, with no such list.
// field names the block in the error.
func (c *Config) ExpandServiceModel(field, provider, model string) (string, string, error) {
	p, m, pattern := ExpandModelAlias(c.Models, provider, model)
	if pattern != "" {
		return "", "", fmt.Errorf("%s.model: %q is a model_pattern alias, which resolves only against a live model list at run time — name a concrete model, or an alias with `model:`", field, model)
	}
	return p, m, nil
}

// EmbedderKey names the registered embedder constructor that memory.embedder
// uses for provider, the provider id the block resolved to (ExpandServiceModel).
// Config validation and the embedder factory both call it, so the embedder a
// config is checked against is the one that gets built.
//
// The order, first match wins:
//
//  1. memory.embedder.api, which must be registered.
//  2. A provider with an auth: block is refused unless step 1 chose bedrock: no
//     embedder derived from its id or driver speaks AWS auth, and the per-id key
//     fallback would send that vendor's key to the Bedrock host.
//  3. The provider id, when an embedder is registered under it. This keeps every
//     config that loaded before byte-identical: ollama-local stays the local
//     flavour (its driver would make it the cloud one) and anthropic stays
//     Voyage.
//  4. The provider's driver, when an embedder is registered under it — except
//     anthropic: that driver has no embeddings API, and the Voyage embedder
//     registered as "anthropic" must not inherit a custom Anthropic provider.
//     This is what lets `my-gateway: {driver: openai}` embed.
//  5. Otherwise an error naming the provider, its driver and what is registered.
func (c *Config) EmbedderKey(provider string) (string, error) {
	registered := providers.RegisteredEmbedders()
	isRegistered := func(k string) bool { return slices.Contains(registered, k) }
	pc, declared := c.Providers[provider]

	if api := c.Memory.Embedder.API; api != "" {
		if !isRegistered(api) {
			return "", fmt.Errorf("memory.embedder.api: unknown embedder %q (registered: %v)", api, registered)
		}
		if declared && pc.Auth != nil && api != EmbedderAPIBedrock {
			return "", fmt.Errorf("memory.embedder: provider %q authenticates with AWS credentials (auth:), which the %q embedder does not speak — set memory.embedder.api: %s", provider, api, EmbedderAPIBedrock)
		}
		if api == EmbedderAPIBedrock {
			if err := c.checkBedrockEmbedder(provider, pc, declared); err != nil {
				return "", err
			}
		}
		return api, nil
	}
	if declared && pc.Auth != nil {
		return "", fmt.Errorf("memory.embedder: provider %q authenticates with AWS credentials (auth:), so its embedder protocol cannot be derived — set memory.embedder.api: %s", provider, EmbedderAPIBedrock)
	}
	if isRegistered(provider) {
		return provider, nil
	}
	if declared && pc.Driver != "anthropic" && isRegistered(pc.Driver) {
		return pc.Driver, nil
	}
	if !declared {
		return "", fmt.Errorf("memory.embedder.provider: unknown provider %q (registered embedders: %v)", provider, registered)
	}
	return "", fmt.Errorf("memory.embedder.provider: provider %q (driver %q) has no embedder (registered embedders: %v); set memory.embedder.api to one of them if the provider serves its protocol", provider, pc.Driver, registered)
}

// EmbedderAPIBedrock is the memory.embedder.api value for Amazon Bedrock's
// InvokeModel embeddings, the one embedder protocol a provider with an auth:
// block can speak.
const EmbedderAPIBedrock = "bedrock"

// checkBedrockEmbedder holds memory.embedder.api: bedrock to the one place the
// provider's AWS credentials may go (RFC EV §4): the provider's own Bedrock
// runtime host, signed as bedrock. The embedder block's own base_url and
// api_key_env are refused rather than dropped, so a config cannot read as if
// it pointed the credentials somewhere else.
func (c *Config) checkBedrockEmbedder(provider string, pc ProviderConfig, declared bool) error {
	if !declared || pc.Auth == nil {
		return fmt.Errorf("memory.embedder: api: bedrock needs a provider that authenticates with AWS credentials (an auth: block); provider %q has none", provider)
	}
	if c.Memory.Embedder.BaseURL != "" {
		return fmt.Errorf("memory.embedder.base_url cannot be set with api: bedrock: the embedder uses provider %q's own Bedrock host, the only one its AWS credentials may go to", provider)
	}
	if c.Memory.Embedder.APIKeyEnv != "" {
		return fmt.Errorf("memory.embedder.api_key_env cannot be set with api: bedrock: the embedder authenticates with provider %q's AWS credentials", provider)
	}
	u, err := url.Parse(pc.BaseURL)
	if err != nil {
		return fmt.Errorf("memory.embedder: provider %q base_url: %w", provider, err)
	}
	if awsauth.DefaultService(pc.BaseURL) == "bedrock-mantle" {
		return fmt.Errorf("memory.embedder: provider %q is on bedrock-mantle, which serves no embeddings; api: bedrock needs a provider on bedrock-runtime.%s.amazonaws.com", provider, pc.Auth.Region)
	}
	if want := "bedrock-runtime." + pc.Auth.Region + ".amazonaws.com"; u.Scheme != "https" || u.Host != want {
		return fmt.Errorf("memory.embedder: api: bedrock needs provider %q's base_url on https://%s, not %q", provider, want, pc.BaseURL)
	}
	if pc.Auth.Service != "" && pc.Auth.Service != "bedrock" {
		return fmt.Errorf("memory.embedder: api: bedrock signs as service \"bedrock\"; provider %q sets auth.service %q", provider, pc.Auth.Service)
	}
	return nil
}

// ExpandModelAlias resolves a model-alias (a key in the top-level models:
// map) to its concrete provider/model, plus (RFC BG) a model_pattern glob when
// the alias is a pattern alias. The alias only fills an EMPTY provider — an
// explicit provider on the pin/candidate always wins — so the tier path and the
// pin path expand aliases identically. A nil/absent map or a non-alias model is
// a no-op (the model is treated as a literal, pattern ""). This is the single
// source of truth for alias expansion, shared by the pin path
// (ResolveAgentDefModel) and the tier path (the resolver-boundary converters
// in internal/api/http and cmd/loomcycle); keeping it in one place stops the
// two paths from drifting.
//
// For a pattern alias the returned model is "" and pattern is the glob — the
// resolver (which owns the live catalog) turns the glob into a concrete model.
func ExpandModelAlias(models map[string]ModelRef, provider, model string) (rProvider, rModel, rPattern string) {
	ref, ok := models[model]
	if ok && provider != "" {
		ref, ok = ref.BesideProvider()
	}
	if ok {
		model = ref.Model
		rPattern = ref.ModelPattern
		if provider == "" {
			provider = ref.Provider
		}
	}
	return provider, model, rPattern
}

// ConcreteModel names the concrete model a (provider, model) pair refers to: a
// `models:` alias for this provider becomes the model it names, anything else is
// returned unchanged. A usage report can carry an alias where the routing view
// carries the concrete model (a provider echoes its own name for what it served),
// and a per-model statistic keyed on both would split one model in two.
//
// A pattern alias is left as it is — which model it names depends on the live
// catalog, which config cannot see — and so is an alias pointing at ANOTHER
// provider: a model this provider served under that name is not the alias's.
func (c *Config) ConcreteModel(provider, model string) string {
	aliasProvider, concrete, pattern := ExpandModelAlias(c.Models, "", model)
	if pattern != "" || concrete == "" || (aliasProvider != "" && aliasProvider != provider) {
		return model
	}
	return concrete
}

// ResolveAgentDefModel mirrors ResolveAgentModel but resolves against
// a caller-supplied AgentDef instead of looking it up in c.Agents.
// Used by the sub-agent path when an overlay has already produced an
// effective def whose Provider/Model differ from the static yaml.
// Same alias-expansion + defaults-fallback rules as ResolveAgentModel. A
// non-empty pattern return (with model "") means the def pins a RFC BG
// model_pattern alias; the caller (the HTTP resolver boundary) resolves the
// glob against the live catalog. config can't resolve it here — it has no
// access to the availability matrix.
func (c *Config) ResolveAgentDefModel(agent string, def AgentDef) (provider string, model string, pattern string, err error) {
	model = def.Model
	provider = def.Provider

	// code-js agents (RFC J) have no LLM model: the synthetic provider
	// resolves code by agent name (agent_code/<name>/index.js), not by
	// model. A model value is therefore cosmetic here — default it to the
	// agent name when unset so resolution succeeds and run records carry a
	// meaningful identifier. Usage/OTEL report loomcycle/code-js regardless
	// (see internal/providers/codejs). An explicit model still wins.
	if provider == "code-js" && model == "" {
		return provider, agent, "", nil
	}

	// A def authored at run time is not seen by config load, so the kind of the
	// alias it pins is checked here, where every pin resolves.
	if err := c.CheckModelKind(model, ModelKindChat); err != nil {
		return "", "", "", fmt.Errorf("agent %q: model: %w", agent, err)
	}
	// If model is an alias in models:, expand it (may surface a pattern).
	provider, model, pattern = ExpandModelAlias(c.Models, provider, model)
	if provider == "" {
		provider = c.Defaults.Provider
	}
	// A pattern alias supplies no concrete model — the defaults fallback and
	// the "no model resolved" check below apply only to the non-pattern path.
	if model == "" && pattern == "" {
		model = c.Defaults.Model
	}
	if provider == "" {
		return "", "", "", fmt.Errorf("agent %q: no provider resolved", agent)
	}
	if model == "" && pattern == "" {
		return "", "", "", fmt.Errorf("agent %q: no model resolved", agent)
	}
	return provider, model, pattern, nil
}

// envVarRe matches ${VAR} interpolation tokens in the YAML source.
var envVarRe = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// expandEnv replaces ${VAR} with the value of VAR, but only for VARs whose
// names match ExpandEnvAllowed. Other ${VAR} tokens pass through verbatim.
//
// Why an allowlist: a malicious or compromised YAML in a GitOps / shared-
// config setup could otherwise inject `${ANTHROPIC_API_KEY}` into outbound
// fields (MCP server URL, args, system prompt) and exfiltrate the secret.
// We restrict expansion to a known-safe set of names that the project
// explicitly publishes for this purpose.
//
// To add a new var that needs to be referenceable from YAML, add it here.
// Provider keys (ANTHROPIC_API_KEY, OPENAI_API_KEY) are intentionally NOT
// in this list — they reach providers through the Env struct, not via the
// YAML interpolation path.
func expandEnv(s string) string {
	return envVarRe.ReplaceAllStringFunc(s, func(m string) string {
		name := m[2 : len(m)-1]
		if !ExpandEnvAllowed(name) || envNameDenied(name) {
			return m // leave verbatim — caller sees the literal ${...}
		}
		v := os.Getenv(name)
		// exp7 I6: env values are interpolated into raw YAML bytes BEFORE
		// yaml.Unmarshal, so a value carrying a newline could inject new
		// keys/structure into the document. A legitimate scalar is never
		// multi-line, so refuse to expand it — leaving the literal ${name}
		// is a visible "didn't expand" signal and cannot corrupt the
		// document structure (vs. an error path that would change this
		// helper's signature, which the runtime ExpandEnv path also uses).
		if strings.ContainsAny(v, "\r\n") {
			return m
		}
		return v
	})
}

// ExpandEnv is the exported entry point for substrate paths that register
// servers OUTSIDE yaml-load and must mirror its ${LOOMCYCLE_*} expansion.
// A yaml-configured MCP server gets expansion for free in Load() (the whole
// document passes through expandEnv at line ~1852); a server registered at
// runtime via MCPServerDef never passes through Load, so it calls this on its
// operator-authored string fields to get the identical, same-allowlist
// behaviour. Without it the inner ${LOOMCYCLE_TOKEN} in a header like
// `Bearer ${run.credentials.x:-${LOOMCYCLE_TOKEN}}` survives verbatim and the
// request-time substituter truncates on the nested brace.
func ExpandEnv(s string) string { return expandEnv(s) }

// HasEnvRef reports whether s holds a ${NAME} token, the form ExpandEnv reads
// from this process's environment. ${run.*} late-bound tokens and $cred:
// references do not match (a "." or ":" is not a NAME character), and neither
// does the POSIX-default form ${NAME:-x}, which ExpandEnv does not expand.
func HasEnvRef(s string) bool { return envVarRe.MatchString(s) }

// validateTraceURLTemplate accepts "" (no link) or an absolute http(s) URL
// naming {trace_id}. The Web UI puts the result in a link's href, so any
// other scheme (javascript:, data:) is refused here rather than trusted there.
func validateTraceURLTemplate(t string) error {
	if t == "" {
		return nil
	}
	if !strings.Contains(t, "{trace_id}") {
		return errors.New("must contain {trace_id}")
	}
	u, err := url.Parse(strings.ReplaceAll(t, "{trace_id}", "0"))
	if err != nil {
		return fmt.Errorf("not a URL: %w", err)
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return errors.New("must be an absolute http or https URL")
	}
	return nil
}

// ExpandEnvAllowed reports whether the given env-var name may be expanded
// inside YAML. Allowlist:
//   - any LOOMCYCLE_-prefixed variable (the project's own namespace)
//   - well-known third-party keys MCP servers commonly need
//
// Exported because the v1.x RFC H webhook receiver reuses this exact
// predicate as the VERIFICATION-secret namespace auto-allow: a webhook
// whose signing_secret_env / bearer_token_env is LOOMCYCLE_*-prefixed (or
// one of the known third-party names) resolves without an explicit
// allowlist entry, mirroring the YAML ${LOOMCYCLE_*} posture. The verify
// secret is consumed by the receiver and never reaches the agent, so the
// auto-allow carries no exfiltration risk. (The agent-reachable
// user_credentials_from_env path does NOT use this predicate — see
// internal/api/webhook/runinput.go — so a runtime-authored webhook cannot
// inject an arbitrary LOOMCYCLE_* value into a run.)
//
// Note on the v0.8.x ${run.user_bearer} tokens: these are intentionally
// NOT handled here. envVarRe above requires var names matching
// [A-Za-z_][A-Za-z0-9_]*; the "." in "run.user_bearer" structurally
// cannot match, so those tokens survive yaml-load verbatim. Per-run
// substitution happens at MCP outbound request time in
// internal/tools/mcp/http/client.go Client.do(). This means a yaml
// header value like `Bearer ${run.user_bearer:-${LOOMCYCLE_STATIC}}`
// has its inner ${LOOMCYCLE_STATIC} resolved here, while the outer
// ${run.user_bearer:-...} flows through to the request-time substitution.
func ExpandEnvAllowed(name string) bool {
	if strings.HasPrefix(name, "LOOMCYCLE_") {
		return true
	}
	switch name {
	case "BRAVE_API_KEY",
		"SERPER_API_KEY",
		"EXA_API_KEY",
		"TAVILY_API_KEY",
		"GITHUB_TOKEN",
		"SLACK_BOT_TOKEN",
		"REDIS_URL",
		// SANDBOX_AUTH_TOKEN is the builder-sidecar's shared secret (deploy/builder).
		// The `sandbox` bundle forwards it in the sidecar's MCP Authorization header,
		// and the sidecar authenticates against the same name — so both services use
		// ONE env var instead of a LOOMCYCLE_-prefixed alias. Not a loomcycle infra
		// secret (expandDenyNames) nor a principal's bearer (principalBearerEnvs),
		// so allowlisting it here is safe.
		"SANDBOX_AUTH_TOKEN":
		return true
	}
	return false
}

// EnvNameCredentialSafe reports whether an env-var NAME supplied by a runtime
// author may be used to resolve a credential: allowlisted AND not one of
// loomcycle's own infrastructure secrets.
//
// Both halves are required, and the denylist is why. ExpandEnvAllowed admits any
// LOOMCYCLE_-prefixed name, which on its own would admit LOOMCYCLE_AUTH_TOKEN —
// the operator bearer. A def naming that as its credential source, paired with a
// def-supplied base_url, is a one-request exfiltration of the runtime's own admin
// token. The inline pair at expandYAMLEnv already spells this out; exported here
// so substrate validators enforce the same rule instead of re-deriving half of it.
func EnvNameCredentialSafe(name string) bool {
	return ExpandEnvAllowed(name) && !envNameDenied(name)
}

// IsInfraSecretEnv reports whether name is one of loomcycle's own
// infrastructure secrets (expandDenyNames), a declared principal's bearer
// (principalBearerEnvs) or a forward-auth gate's secret
// (forwardAuthSecretEnvs), which no definition may name as the source of a
// secret — not even one only ever compared, such as a webhook's verification
// secret.
func IsInfraSecretEnv(name string) bool {
	return envNameDenied(name)
}

// envNameDenied reports whether name may never be interpolated or named as a
// credential source: a built-in infra secret, or a name a config declares as
// holding one of loomcycle's own secrets: a principal's token_env, a
// forward-auth gate's secret_env, or another name the layer scan read.
func envNameDenied(name string) bool {
	return expandDenyNames[name] || principalBearerEnvs.has(name) || forwardAuthSecretEnvs.has(name) || scannedSecretEnvs.has(name)
}

// principalBearerEnvs holds the token_env of every principal a config load in
// this process has declared, so ${...} interpolation can never send a
// principal's bearer to a definition's server (the same exfil the infra set
// closes). It is its own set because expandDenyNames is what resolvePrincipals
// checks token_env against: written there, a principal's own name read as an
// infra secret on the next load, so every config reload with principals failed.
//
// Process-wide and add-only, not per-load, on purpose: its readers
// (ExpandEnv at MCP dial time, the credential-name checks) run without a
// config, and a load that is never served — a reload dry run, a refused reload,
// `loomcycle validate` — must not be able to take a name off the set. Guarded,
// because a reload resolves principals while those readers run.
var principalBearerEnvs = &envNameSet{m: map[string]bool{}}

// forwardAuthSecretEnvs holds the secret_env of every forward-auth-hmac gate a
// config load in this process has declared, kept as principalBearerEnvs is and
// for the same reason. It is its own set because that gate may not take a
// principal's bearer as its secret: written there, its own name would read as
// one on the next load.
var forwardAuthSecretEnvs = &envNameSet{m: map[string]bool{}}

type envNameSet struct {
	mu sync.RWMutex
	m  map[string]bool
}

func (s *envNameSet) add(name string) {
	s.mu.Lock()
	s.m[name] = true
	s.mu.Unlock()
}

func (s *envNameSet) has(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.m[name]
}

// expandDenyNames is the authoritative set of loomcycle's OWN infrastructure /
// admin secrets that must NEVER be interpolated into a YAML/MCP field, even
// though the LOOMCYCLE_ prefix (or a bare third-party name) would otherwise
// allow it (exp7 C2 + the v0.34.0 security review S1). These are loomcycle's
// own credentials — the DB DSN, the operator bearer, the operator-token hashing
// pepper, the thin-client upstream MCP token, and the OTEL exporter headers
// (which carry collector auth like x-honeycomb-team). Interpolating any of them
// into an attacker-controlled outbound MCP URL/header/arg (a runtime-authored
// MCPServerDef → config.ExpandEnv at dial time) would exfiltrate the secret to
// a third party. They reach the system via the Env struct, never via YAML
// interpolation, so denying them here breaks no legitimate use.
//
// Deliberately a tight NAMED set, NOT the broad IsSecretEnvName suffix match —
// a suffix deny would also block the legitimate operator pattern of referencing
// a per-MCP auth token via ${LOOMCYCLE_*_TOKEN} / ${LOOMCYCLE_STATIC_BEARER} in
// THAT server's own header (documented in docs/ARCHITECTURE.md). The
// completeness this named set needs — every loomcycle-OWNED infra secret denied
// — is enforced by TestExpandDenyNames_CoversInfraSecretReads, which finds every
// secret-shaped LOOMCYCLE_ name in cmd/ and internal/ and fails CI if one is
// neither listed here nor on the test's own list of names a definition may use.
//
// Never written after init: declared principals' bearers live in
// principalBearerEnvs.
var expandDenyNames = map[string]bool{
	"PG_DSN":                          true,
	"LOOMCYCLE_PG_DSN":                true,
	"LOOMCYCLE_PG_DIRECT_DSN":         true,
	"LOOMCYCLE_SQLMEM_PG_DSN":         true, // RFC AA aux-DB DSN (carries the aux credentials)
	"LOOMCYCLE_AUTH_TOKEN":            true,
	"LOOMCYCLE_OPERATOR_TOKEN_PEPPER": true, // RFC L token-hash pepper (S1: the high-value miss)
	"LOOMCYCLE_MCP_UPSTREAM_TOKEN":    true, // thin-client upstream MCP bearer
	"LOOMCYCLE_WORKER_TOKEN":          true, // attaches a worker, which is then sent users' files
	// The path of the worker's client key file, read by the worker process.
	// A yaml field that needs a key path (worker_endpoint.tls.key_file) takes
	// the path itself.
	"LOOMCYCLE_WORKER_TLS_KEY": true,
	// Collector auth headers, read by the OTLP exporter itself. Not
	// interpolatable anyway (no LOOMCYCLE_ prefix, not allowlisted); listed so
	// a definition can never name them as a secret's source, even where an
	// operator allowlist would admit the name.
	"OTEL_EXPORTER_OTLP_HEADERS":         true,
	"OTEL_EXPORTER_OTLP_TRACES_HEADERS":  true,
	"OTEL_EXPORTER_OTLP_METRICS_HEADERS": true,
	"OTEL_EXPORTER_OTLP_LOGS_HEADERS":    true,
	// The retired LOOMCYCLE_ name stays denied: a stale value left in an
	// operator's environment is still a live collector secret, and the
	// LOOMCYCLE_ prefix would otherwise make it interpolatable. A protection,
	// not a config read.
	"LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS": true, // retired name, still denied
	// Names the file holding the collector secret; nothing in yaml needs it.
	"LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE": true,
	"LOOMCYCLE_SECRET_KEY":                      true, // RFC AR CredentialDef master KEK
	"LOOMCYCLE_SECRET_KEY_PREVIOUS":             true, // RFC AR KEK rotation grace key
}

// secretEnvSuffixes are the env-var NAME patterns this project classifies as
// secret (CLAUDE.md §security). A name ending in one of these denotes a
// credential whose VALUE must be kept out of persisted transcripts (F32).
var secretEnvSuffixes = []string{
	"_KEY", "_TOKEN", "_SECRET", "_AUTH", "_PASSWORD", "_CREDENTIAL", "_CREDENTIALS",
	// _DSN: a database DSN embeds the DB password (postgres://user:pass@host or
	// the keyword-form password=…), so its VALUE must be redacted out of
	// persisted transcripts / snapshots / the /v1/_events audit surface. This
	// classifies the NAME for the redactor only — it does NOT gate env
	// expansion (that's the separate expandDenyNames named set).
	"_DSN",
}

// IsSecretEnvName reports whether an env-var name denotes a secret VALUE, by the
// documented suffix classification (case-insensitive). Used by the secret
// redactor (internal/redact) to decide which env values to mask from persisted
// tool transcripts. Deliberately NOT keyed off ExpandEnvAllowed: that allows
// every LOOMCYCLE_*-prefixed var (incl. non-secrets like LOOMCYCLE_LISTEN_ADDR),
// so reusing it would collect non-secret values and risk masking benign
// substrings. The suffix list catches both LOOMCYCLE_* secrets and provider keys
// (ANTHROPIC_API_KEY, OPENAI_API_KEY, …) without a hard-coded name list.
func IsSecretEnvName(name string) bool {
	up := strings.ToUpper(name)
	if collectorHeaderEnvNames[up] {
		return true
	}
	for _, suf := range secretEnvSuffixes {
		if strings.HasSuffix(up, suf) {
			return true
		}
	}
	return false
}

// collectorHeaderEnvNames are the OTLP collector-header variables: secrets
// (collector auth) whose names no suffix catches. Named rather than matched as
// *_HEADERS, which would also take ordinary settings such as a CORS header
// list and mask their common values everywhere. The retired LOOMCYCLE_ name
// stays, for a stale value still set.
var collectorHeaderEnvNames = map[string]bool{
	"OTEL_EXPORTER_OTLP_HEADERS":           true,
	"OTEL_EXPORTER_OTLP_TRACES_HEADERS":    true,
	"OTEL_EXPORTER_OTLP_METRICS_HEADERS":   true,
	"OTEL_EXPORTER_OTLP_LOGS_HEADERS":      true,
	"LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS": true, // retired name, still a secret
}

// IsCollectorHeaderEnvName reports whether name is an OTLP collector-header
// variable (see collectorHeaderEnvNames), which no child process is handed.
func IsCollectorHeaderEnvName(name string) bool {
	return collectorHeaderEnvNames[strings.ToUpper(name)]
}

// SecretEnvValues maps each secret env var in environ ("NAME=value" entries,
// IsSecretEnvName) to its value, for a redactor's exact-match tier. A
// collector-header variable also contributes each header's value on its own
// (as NAME[header]): the whole "k=v,k2=v2" string rarely appears verbatim, a
// single token often does. Empty values are skipped.
func SecretEnvValues(environ []string) map[string]string {
	out := make(map[string]string)
	for _, kv := range environ {
		name, val, ok := strings.Cut(kv, "=")
		if !ok || name == "" || val == "" || !IsSecretEnvName(name) {
			continue
		}
		out[name] = val
		if !IsCollectorHeaderEnvName(name) {
			continue
		}
		for _, pair := range strings.Split(val, ",") {
			k, v, ok := strings.Cut(pair, "=")
			if !ok {
				continue
			}
			if dv, err := url.PathUnescape(v); err == nil {
				v = dv
			}
			if v = strings.TrimSpace(v); v != "" {
				out[name+"["+strings.TrimSpace(k)+"]"] = v
			}
		}
	}
	return out
}

func getenvDefault(name, dflt string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return dflt
}

// getenvBool reads a boolean env var with an explicit default. Unset → dflt;
// "1"/"true"/"yes"/"on" → true; "0"/"false"/"no"/"off" → false (case-
// insensitive). An unrecognised non-empty value → dflt (fail-safe to the
// documented default rather than silently flipping).
func getenvBool(name string, dflt bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return dflt
	}
}

// getenvInt reads a positive integer env var, falling back to dflt when unset,
// unparseable, or non-positive.
func getenvInt(name string, dflt int) int {
	if v := strings.TrimSpace(os.Getenv(name)); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return dflt
}

// discoverAgents walks LOOMCYCLE_AGENTS_ROOT, parses each `<name>.md`
// frontmatter as an AgentDef base, and merges the result into
// cfg.Agents — yaml entries override per-field on conflict.
//
// Resolution-order constraint: this runs AFTER yaml.Unmarshal but
// BEFORE resolveSystemPromptFiles. The latter needs to see the merged
// map so a yaml `system_prompt_file` for a same-named MD agent works
// (yaml's pointer wins over MD's body — see mergeAgentDef's special
// case). resolveSkills runs later and also operates on the merged map.
//
// Discovered AgentDefs use the same field set as yaml-defined ones; no
// new validation rules are introduced here. validate() runs unchanged
// over the merged set, so a merge that produces both Pin and Tier
// (e.g. MD `model: haiku` + yaml override `tier: low`) gets caught by
// the existing post-load check.
//
// defaulted says the root was adopted because it sits under the config dir,
// not named by LOOMCYCLE_AGENTS_ROOT. There a file with no frontmatter is left
// out and reported in cfg.Notices: an existing agents/ directory may hold
// prompt bodies and READMEs that nobody meant to register as agents.
func discoverAgents(cfg *Config, root string, defaulted bool) error {
	var (
		set     *agents.Set
		skipped []string
		err     error
	)
	if defaulted {
		set, skipped, err = agents.LoadSetFrontmatterOnly(root)
	} else {
		set, err = agents.LoadSet(root)
	}
	if err != nil {
		return fmt.Errorf("agents discovery: %w", err)
	}
	for _, path := range skipped {
		cfg.Notices = append(cfg.Notices, "agents: skipped "+path+": it has no frontmatter, and a file without one in a defaulted agents directory is not read as an agent (set LOOMCYCLE_AGENTS_ROOT to this directory to load every .md file)")
	}
	if cfg.Agents == nil {
		cfg.Agents = make(map[string]AgentDef)
	}
	for _, name := range set.Names() {
		discovered, _ := set.Get(name)
		if uses := removedItemsOfMarkdownAgent(discovered); len(uses) > 0 {
			if cfg.mdRemovedUses == nil {
				cfg.mdRemovedUses = map[string][]string{}
			}
			cfg.mdRemovedUses[name] = uses
		}
		base := agentFromDiscovered(discovered)
		// yaml-as-override: if cfg.Agents[name] already exists from
		// the yaml unmarshal, the yaml fields beat the discovered
		// ones for any non-zero override slot.
		yamlEntry, hasYaml := cfg.Agents[name]
		if hasYaml {
			cfg.Agents[name] = mergeAgentDef(base, yamlEntry)
		} else {
			cfg.Agents[name] = base
		}
	}
	return nil
}

// agentFromDiscovered converts the agents-package shape (which can't
// import config without creating a cycle) to AgentDef. Field-for-field
// passthrough except Models, where the local TierCandidate type is
// converted to config.TierCandidate.
func agentFromDiscovered(d *agents.Agent) AgentDef {
	def := AgentDef{
		Provider:         d.Provider,
		Model:            d.Model,
		Code:             d.Code,
		SystemPrompt:     d.SystemPrompt,
		SystemPromptFile: d.SystemPromptFile,
		Tools:            d.Tools,
		Skills:           d.Skills,
		MaxTokens:        d.MaxTokens,
		MaxContextTokens: d.MaxContextTokens,
		MaxIterations:    d.MaxIterations,
		// MaxConcurrentChildren rounds out the loop-budget trio (with
		// MaxTokens/MaxIterations) — it lives on agents.Agent + the MD
		// frontmatter, so dropping it here silently capped an MD-declared
		// agent at the runtime default (4) instead of its declared value.
		MaxConcurrentChildren: d.MaxConcurrentChildren,
		Tier:                  d.Tier,
		Effort:                d.Effort,
		Providers:             d.Providers,
		SearchProviders:       d.SearchProviders,
		MemoryScopes:          d.MemoryScopes,
		MemoryQuotaBytes:      d.MemoryQuotaBytes,
		MemoryBackend:         d.MemoryBackend,
		// RFC BL P1 core memory blocks (mirrors MemoryScopes' MD round-trip).
		InheritCoreBlocks:     d.InheritCoreBlocks,
		MemoryInjectMaxTokens: d.MemoryInjectMaxTokens,
		InjectToolGuide:       d.InjectToolGuide,
		MemoryProtocol:        d.MemoryProtocol,
		MemoryConsolidation:   d.MemoryConsolidation,
		MemoryIndexMaxBytes:   d.MemoryIndexMaxBytes,
		MemoryRoots:           d.MemoryRoots,
		Channels: AgentChannelACL{
			Publish:   d.Channels.Publish,
			Subscribe: d.Channels.Subscribe,
			Listen:    d.Channels.Listen,
		},
		AgentDefScopes:   d.AgentDefScopes,
		VolumeDefScopes:  d.VolumeDefScopes,
		DesignDefScopes:  d.DesignDefScopes,
		AllowOverrides:   d.AllowOverrides,
		EphemeralVolumes: d.EphemeralVolumes,
		Retention:        d.Retention,
		EvaluationScopes: d.EvaluationScopes,
		CryptoScopes:     d.CryptoScopes,
		RestoreScopes:    d.RestoreScopes,
		ReleaseScopes:    d.ReleaseScopes,
		ToolModes:        d.ToolModes,
		GitRemote:        d.GitRemote,
		DocumentSync:     d.DocumentSync,
		Workspace:        workspaceFromDiscovered(d.Workspace),
		Webhooks:         d.Webhooks,
		StatementMethods: d.StatementMethods,
		// F14: an MD-declared `interruption:` block now flows to config
		// (parity with channels) so it takes effect at runtime AND the
		// content hash matches the substrate.
		Interruption: AgentInterruptionACL{
			Enabled:    d.Interruption.Enabled,
			Kinds:      d.Interruption.Kinds,
			MaxPending: d.Interruption.MaxPending,
		},
	}
	if len(d.Models) > 0 {
		def.Models = make(map[string][]TierCandidate, len(d.Models))
		for tier, cands := range d.Models {
			out := make([]TierCandidate, 0, len(cands))
			for _, c := range cands {
				out = append(out, TierCandidate{Provider: c.Provider, Model: c.Model})
			}
			def.Models[tier] = out
		}
	}
	// RFC BL P1: convert the local agents.CoreBlock shape (the agents package
	// can't import config) to config.CoreBlock, mirroring the Models conversion.
	if len(d.CoreBlocks) > 0 {
		def.CoreBlocks = make([]CoreBlock, 0, len(d.CoreBlocks))
		for _, b := range d.CoreBlocks {
			def.CoreBlocks = append(def.CoreBlocks, CoreBlock{
				Label: b.Label, Scope: b.Scope, LimitBytes: b.LimitBytes, ReadOnly: b.ReadOnly,
			})
		}
	}
	return def
}

// mergeAgentDef returns base with override's non-zero fields applied
// on top. Per-field shallow merge: each AgentDef field is replaced
// independently when the override's value is non-zero, otherwise
// base's value carries through.
//
// Slices/maps: yaml.Unmarshal produces nil for absent keys and
// non-nil-empty for explicit empty entries (`tools: []`).
// We treat nil as "absent in yaml — keep discovered" and non-nil as
// "explicit override — take yaml". This lets ops zero-out a list by
// writing the empty form in yaml.
//
// Special case: SystemPromptFile in the yaml override clears the
// discovered SystemPrompt. Otherwise resolveSystemPromptFiles would
// load the file's contents and concatenate alongside the MD body,
// confusing the prompt with two sources. The yaml SystemPromptFile
// is the explicit "use this file instead of the MD body" signal.
func mergeAgentDef(base, override AgentDef) AgentDef {
	out := base
	if override.Provider != "" {
		out.Provider = override.Provider
	}
	if override.Model != "" {
		out.Model = override.Model
	}
	if override.Code != "" {
		out.Code = override.Code
	}
	// Either prompt-source override clears the OTHER source on the
	// merged struct. Without this, a discovered MD that sets
	// system_prompt_file in its frontmatter merging with a yaml
	// override that sets inline system_prompt (or vice versa) would
	// produce both fields populated and trip resolveSystemPromptFiles'
	// mutual-exclusion check downstream — making yaml overrides for
	// the prompt source unusable. The yaml override is the explicit
	// "use this prompt source instead" signal, regardless of which
	// shape it takes.
	if override.SystemPrompt != "" {
		out.SystemPrompt = override.SystemPrompt
		out.SystemPromptFile = ""
	}
	if override.SystemPromptFile != "" {
		out.SystemPromptFile = override.SystemPromptFile
		out.SystemPrompt = ""
	}
	if override.Tools != nil {
		out.Tools = override.Tools
	}
	if override.Volumes != nil {
		out.Volumes = override.Volumes
	}
	if override.Skills != nil {
		out.Skills = override.Skills
	}
	if override.MaxTokens != 0 {
		out.MaxTokens = override.MaxTokens
	}
	if override.MaxContextTokens != 0 {
		out.MaxContextTokens = override.MaxContextTokens
	}
	if override.MaxIterations != 0 {
		out.MaxIterations = override.MaxIterations
	}
	if override.MaxConcurrentChildren != 0 {
		out.MaxConcurrentChildren = override.MaxConcurrentChildren
	}
	// Bool overlays build up (a yaml override can enable, not disable — same
	// documented limit as InheritCoreBlocks / Interruption above).
	if override.UnboundedIterations {
		out.UnboundedIterations = true
	}
	if override.Internal {
		out.Internal = true
	}
	if override.RunTimeoutSeconds != 0 {
		out.RunTimeoutSeconds = override.RunTimeoutSeconds
	}
	if override.Tier != "" {
		out.Tier = override.Tier
	}
	if override.Effort != "" {
		out.Effort = override.Effort
	}
	// Sampling / Compaction merge PER FIELD, mirroring the substrate overlay:
	// a yaml override that sets only temperature keeps the MD's top_p.
	if !override.Sampling.IsZero() {
		out.Sampling = MergeSampling(out.Sampling, override.Sampling)
	}
	if !override.Compaction.IsZero() {
		out.Compaction = MergeCompaction(out.Compaction, override.Compaction)
	}
	if !override.Context.IsZero() {
		out.Context = MergeContext(out.Context, override.Context)
	}
	if !override.Transcription.IsZero() {
		out.Transcription = MergeAgentTranscription(out.Transcription, override.Transcription)
	}
	if !override.Speech.IsZero() {
		out.Speech = MergeAgentSpeech(out.Speech, override.Speech)
	}
	if !override.Media.IsZero() {
		out.Media = override.Media.Clone()
	}
	if !override.Telemetry.IsZero() {
		out.Telemetry = MergeAgentTelemetry(out.Telemetry, override.Telemetry)
	}
	if override.HistoryPreload != nil {
		out.HistoryPreload = MergeHistoryPreload(out.HistoryPreload, override.HistoryPreload)
	}
	if !override.PromptCache.IsZero() {
		out.PromptCache = MergePromptCache(out.PromptCache, override.PromptCache)
	}
	if !override.Suggestions.IsZero() {
		out.Suggestions = MergeSuggestions(out.Suggestions, override.Suggestions)
	}
	if override.Providers != nil {
		out.Providers = override.Providers
	}
	if override.SearchProviders != nil {
		out.SearchProviders = override.SearchProviders
	}
	if override.Models != nil {
		out.Models = override.Models
	}
	if override.MemoryScopes != nil {
		out.MemoryScopes = override.MemoryScopes
	}
	if override.MemoryQuotaBytes != 0 {
		out.MemoryQuotaBytes = override.MemoryQuotaBytes
	}
	if override.SqlScopes != nil {
		out.SqlScopes = override.SqlScopes
	}
	if override.SqlQuotaBytes != 0 {
		out.SqlQuotaBytes = override.SqlQuotaBytes
	}
	if override.MemoryBackend != "" {
		out.MemoryBackend = override.MemoryBackend
	}
	// RFC BL P1 core memory blocks. A non-nil slice is an explicit override
	// (mirrors MemoryScopes); the bools build up like Interruption/Unbounded
	// (a yaml override can enable, not disable — author a fresh def to blank).
	if override.CoreBlocks != nil {
		out.CoreBlocks = override.CoreBlocks
	}
	if override.InheritCoreBlocks {
		out.InheritCoreBlocks = true
	}
	if override.MemoryInjectMaxTokens != 0 {
		out.MemoryInjectMaxTokens = override.MemoryInjectMaxTokens
	}
	if override.InjectToolGuide {
		out.InjectToolGuide = true
	}
	if override.MemoryProtocol {
		out.MemoryProtocol = true
	}
	if override.MemoryConsolidation {
		out.MemoryConsolidation = true
	}
	if override.MemoryIndexMaxBytes != 0 {
		out.MemoryIndexMaxBytes = override.MemoryIndexMaxBytes
	}
	if override.MemoryRoots != "" {
		out.MemoryRoots = override.MemoryRoots
	}
	if override.Channels.Publish != nil {
		out.Channels.Publish = override.Channels.Publish
	}
	if override.Channels.Subscribe != nil {
		out.Channels.Subscribe = override.Channels.Subscribe
	}
	if override.Channels.Listen != nil {
		out.Channels.Listen = override.Channels.Listen
	}
	if override.AgentDefScopes != nil {
		out.AgentDefScopes = override.AgentDefScopes
	}
	if override.ScheduleDefScopes != nil {
		out.ScheduleDefScopes = override.ScheduleDefScopes
	}
	if override.StatementMethods != nil {
		out.StatementMethods = override.StatementMethods
	}
	if override.Spawn != nil {
		out.Spawn = override.Spawn
	}
	if override.A2AServerCardDefScopes != nil {
		out.A2AServerCardDefScopes = override.A2AServerCardDefScopes
	}
	if override.A2AAgentDefScopes != nil {
		out.A2AAgentDefScopes = override.A2AAgentDefScopes
	}
	if override.VolumeDefScopes != nil {
		out.VolumeDefScopes = override.VolumeDefScopes
	}
	if override.DesignDefScopes != nil {
		out.DesignDefScopes = override.DesignDefScopes
	}
	if override.AllowOverrides != nil {
		v := *override.AllowOverrides
		out.AllowOverrides = &v
	}
	if override.EphemeralVolumes != "" {
		out.EphemeralVolumes = override.EphemeralVolumes
	}
	if override.Retention != "" {
		out.Retention = override.Retention
	}
	if override.Hooks != nil {
		out.Hooks = override.Hooks
	}
	if override.ToolHooks != nil {
		out.ToolHooks = override.ToolHooks
	}
	if override.EvaluationScopes != nil {
		out.EvaluationScopes = override.EvaluationScopes
	}
	if override.CryptoScopes != nil {
		out.CryptoScopes = override.CryptoScopes
	}
	if override.RestoreScopes != nil {
		out.RestoreScopes = override.RestoreScopes
	}
	if override.ReleaseScopes != nil {
		out.ReleaseScopes = override.ReleaseScopes
	}
	if override.ToolModes != nil {
		out.ToolModes = override.ToolModes
	}
	if override.GitRemote != nil {
		out.GitRemote = override.GitRemote
	}
	if override.DocumentSync != nil {
		out.DocumentSync = override.DocumentSync
	}
	if override.Workspace != nil {
		out.Workspace = override.Workspace.Clone()
	}
	if override.Webhooks != nil {
		out.Webhooks = override.Webhooks
	}
	if override.HistoryScope != nil {
		out.HistoryScope = override.HistoryScope
	}
	if override.DisableContext {
		out.DisableContext = true
	}
	// *int, so a yaml override can express an explicit "force 0 retries" as
	// distinct from "not set" — the same reason the substrate overlay uses a
	// pointer here.
	if override.RetryAttempts != nil {
		out.RetryAttempts = override.RetryAttempts
	}
	// F14: yaml interruption override replaces the MD-discovered block when
	// the operator set any field. Mirrors the substrate applyOverlay's
	// "any non-zero field signals intent" rule (and shares its known limit:
	// flipping enabled true→false via override isn't expressible — the
	// all-zero block reads as "not set").
	if override.Interruption.Enabled || len(override.Interruption.Kinds) > 0 || override.Interruption.MaxPending != 0 {
		out.Interruption = override.Interruption
	}
	return out
}

// resolveSystemPromptFiles populates each agent's SystemPrompt from
// SystemPromptFile when set. Relative paths are resolved against the
// YAML config file's directory so the operator's "agents/qa.md" works
// regardless of the process's cwd.
//
// Errors:
//   - both SystemPrompt and SystemPromptFile set on the same agent
//   - SystemPromptFile points at a missing or unreadable file
//
// SECURITY: the YAML config is treated as fully trusted operator
// input. SystemPromptFile values may use "../" relative paths that
// escape configDir, and os.ReadFile follows symlinks — both are
// intentional. This is fine when the operator owns the YAML (typical
// deployment: a sysadmin checks the file in alongside the binary).
//
// If you ever load YAML from a less-trusted source — multi-tenant
// control plane, GitOps from PR branches, shared file shares — you
// MUST clamp paths to configDir (reject relative segments containing
// ".." after Clean) and open with O_NOFOLLOW. The current code makes
// neither check; an attacker who can write YAML can read any file
// the loomcycle process can.
func resolveSystemPromptFiles(cfg *Config, configPath string) error {
	configDir, err := filepath.Abs(filepath.Dir(configPath))
	if err != nil {
		return fmt.Errorf("config dir: %w", err)
	}
	for name, def := range cfg.Agents {
		if def.SystemPromptFile == "" {
			continue
		}
		if def.SystemPrompt != "" {
			return fmt.Errorf("agent %q: system_prompt and system_prompt_file are mutually exclusive", name)
		}
		p := def.SystemPromptFile
		if !filepath.IsAbs(p) {
			p = filepath.Join(configDir, p)
		}
		// #nosec G304 -- system_prompt_file from static config, relative to the config dir; no runtime def can set it (overridability: notOverridable)
		body, err := os.ReadFile(p)
		if err != nil {
			return fmt.Errorf("agent %q: read system_prompt_file %s: %w", name, p, err)
		}
		def.SystemPrompt = string(body)
		// SystemPromptFile is preserved on the struct — no harm, and
		// surfaces the source path for anyone debugging the config.
		cfg.Agents[name] = def
	}
	return nil
}

// SkillSpec is an INLINE skill definition — the value type of the top-level
// `skills:` map. It mirrors a SKILL.md loaded from LOOMCYCLE_SKILLS_ROOT but is
// defined in YAML: the map key is the skill name an agent's `skills: [name]`
// references; Body is the markdown bundled onto the agent's system_prompt at
// config-load; Tools is the skill's tool requirement, which resolveSkills
// enforces is a SUBSET of the bundling agent's tools (a skill may never
// widen the agent's tool set). Uses the canonical `tools` key to match
// the rest of the loomcycle YAML (the SKILL.md frontmatter keeps the
// hyphenated `allowed-tools` as a Claude Code import alias).
type SkillSpec struct {
	Description string   `yaml:"description"`
	Tools       []string `yaml:"tools"`
	Body        string   `yaml:"body"`
}

// addSkillToolDefaults auto-appends the "Skill" tool to every agent that may
// use any skill, so RFC BA on-demand skill access is the default — an agent
// with NO `skills:` field (the default = all allowed), a whitelist, or a
// blacklist all get the tool. Mirror of addContextToolDefaults. Skipped ONLY
// for `skills: [-*]` (a deny-all allowlist → no skill access at all). No-op
// when "Skill" is already listed (case-insensitive, so a lowercase typo
// doesn't double-add and confuse the case-sensitive per-run dispatcher).
//
// RFC BA changed `skills:` from an exact-name BUNDLE list (whose bodies were
// concatenated onto SystemPrompt here) into a pattern ALLOWLIST that is
// authority, not content: it is EXCLUDED from the content hash and NOT baked
// into the prompt. Skill bodies are loaded on demand via the Skill tool; the
// optional whitelist NOTE is injected at run-start (api/http applySkillNote),
// never persisted — so two agents differing only in their skills: patterns
// hash identically. Per-skill tool-subset enforcement moved to Skill invoke +
// SkillDef authorship (a pattern allowlist can't be resolved to a concrete
// skill set at config-load).
func addSkillToolDefaults(cfg *Config) {
	for name, def := range cfg.Agents {
		if skillmatch.DeniesAll(def.Skills) {
			continue
		}
		already := false
		for _, t := range def.Tools {
			if strings.EqualFold(t, "Skill") {
				already = true
				break
			}
		}
		if already {
			continue
		}
		def.Tools = append(def.Tools, "Skill")
		cfg.Agents[name] = def
	}
}

// DefaultShutdownPauseTimeoutMs is the shutdown pause's bound when
// LOOMCYCLE_SHUTDOWN_PAUSE_TIMEOUT_MS is unset. The pause runs alongside the
// listeners' drains (5 s each), so 7 s leaves about 3 s of Docker's default
// 10 s stop grace for what follows it: the final flushes, the replica
// heartbeat's DELETE in a cluster, and the store and MCP pool closing. That is
// ample in the common case, not a guarantee — each of those has its own
// worst-case timeout, and a slow store can still meet the SIGKILL. Runs get
// 5.25 s to park on their own, then 1.75 s after their tool calls are
// interrupted. A deployment that grants a longer grace period
// (stop_grace_period, terminationGracePeriodSeconds) can raise it to let longer
// model calls finish.
const DefaultShutdownPauseTimeoutMs = 7000

// The inbox caps (RFC FF): one kept file, and a run tree's whole inbox.
const (
	FileMaxBytesDefault      = 64 << 20
	FileInboxMaxBytesDefault = 1 << 30
	// FileClientPutMaxBytesDefault is the cap on one client put (RFC HE F1).
	FileClientPutMaxBytesDefault = 20 << 20
	// FileSessionInboxTTLDefault is how long a chat's inbox outlives its last
	// run (RFC HE F2).
	FileSessionInboxTTLDefault = 7 * 24 * time.Hour
)

// MCPMaxFrameBytesDefault caps one MCP response. 16 MiB was the stdio line
// cap before it was configurable; the HTTP body had none.
const MCPMaxFrameBytesDefault = 16 << 20

// HTTPMaxResponseBytesDefault is the HTTP tools' response ceiling: the 256 KiB
// the HTTP tool always returned. HTTPMaxResponseBytesBound is the most an
// operator may raise it to.
const (
	HTTPMaxResponseBytesDefault = 256 << 10
	HTTPMaxResponseBytesBound   = 64 << 20
)

// MaxAgentDepthDefault is the sub-agent depth limit when
// LOOMCYCLE_MAX_AGENT_DEPTH is unset. MaxAgentDepthBound is the most it may be
// set to: every level can fan out, so the tree a deeper limit allows grows
// fast, and no workflow has needed more than a handful of levels.
const (
	MaxAgentDepthDefault = 5
	MaxAgentDepthBound   = 16
)

// splitCSV trims whitespace and drops empties from a comma-separated env value.
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if t := strings.TrimSpace(p); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// validProviderIDs is the built-in provider VALIDATION FLOOR. Provider
// references (agent pins, tier candidates, model aliases, provider_priority)
// validate against knownProviderIDs() = this floor UNION the operator's declared
// `providers:` keys, so a config-declared 3rd-party provider validates too, while
// every config referencing a built-in stays valid whether or not it declares a
// `providers:` block.
//
// This floor is deliberate and permanent — NOT transitional scaffolding. The
// hardcoded provider *construction/registration* was removed under RFC BF (the
// embedded default-providers layer, internal/embedded/providers.default.yaml,
// is the sole source of the built-ins at runtime, and both the server and the CLI
// prepend it). This set exists only so validate() stays a total function that does
// not depend on that layer having been applied first — it still runs on configs
// assembled WITHOUT the default layer: unit tests that build a Config directly,
// and LOOMCYCLE_NO_DEFAULT_PROVIDERS runs. Removing it would make validate() reject
// a built-in reference in those contexts (see
// TestValidate_ThirdPartyProvider_AcceptedAsReference, which asserts the
// floor-plus-declared behavior). anthropic-oauth-dev is the only member the
// default layer does NOT declare (its Refresher lifecycle is owned by main), so
// the floor is the sole thing that keeps it a valid reference.
var validProviderIDs = map[string]bool{
	"anthropic":    true,
	"openai":       true,
	"deepseek":     true,
	"ollama":       true, // hosted ollama.com (Bearer auth)
	"ollama-local": true, // local-network Ollama (no auth)
	"gemini":       true,
	// v0.11.9 — opt-in OAuth-dev provider. config-load accepts the ID;
	// the resolver returns a clear "not registered" error at request
	// time if LOOMCYCLE_ANTHROPIC_OAUTH_DEV_ENABLED=1 isn't set or no
	// token file exists. See docs/PROVIDERS.md.
	"anthropic-oauth-dev": true,
	// v0.12.8 — synthetic mock provider for cost-free stress testing.
	// config-load accepts the ID; the resolver returns a clear "not
	// configured" error at request time if LOOMCYCLE_MOCK_ENABLED=1
	// isn't set. See internal/providers/mock/driver.go.
	"mock": true,
	// v0.12.9 — companion stable variant; same gate as `mock`.
	// Lets operators configure tier candidate lists like
	// `[{provider: mock, ...}, {provider: mock-stable, ...}]` for
	// fallback-recovery testing without a real second provider.
	"mock-stable": true,
}

// knownProviderIDs is the set a provider reference may name: the built-in floor
// (validProviderIDs) UNION the operator's declared `providers:` keys (RFC BF P2a).
// A declared 3rd-party provider validates in tier candidates / agent pins /
// provider_priority / model aliases; the built-ins always validate so no existing
// config regresses.
func (c *Config) knownProviderIDs() map[string]bool {
	out := make(map[string]bool, len(validProviderIDs)+len(c.Providers))
	for id := range validProviderIDs {
		out[id] = true
	}
	for id := range c.Providers {
		out[id] = true
	}
	return out
}

// KnownProviderIDs is the set a provider reference may name; the caller must
// not modify it.
func (c *Config) KnownProviderIDs() map[string]bool { return c.knownProviderIDs() }

// ValidTierName reports whether name is one of the tiers (low, middle, high).
func ValidTierName(name string) bool { return validTierNames[name] }

// validTierNames is the closed set of tier names. Operators choose
// per-agent which tier they want; the names are not user-extensible
// today (would require coordinating with the library matrix shape).
var validTierNames = map[string]bool{
	"low":    true,
	"middle": true,
	"high":   true,
}

// validEffortLevels mirrors the Claude / OpenAI reasoning-effort
// vocabulary. Empty string means "no hint" (driver default).
var validEffortLevels = map[string]bool{
	"":       true,
	"low":    true,
	"medium": true,
	"high":   true,
}

// validMemoryScopes is the closed set of Memory tool scope names
// accepted in agent yaml.
//
// `tenant` is SHARED-WRITE across every user and agent in the tenant, so an
// agent granted it can store state that every other agent and user then reads
// as ground truth. That is the poisoning surface the memory design flags, and
// the grant IS the gate — there is deliberately no second mechanism, because two
// places to get this wrong is worse than one. Grant it to curator-shaped agents,
// not to anything that ingests untrusted text.
var validMemoryScopes = map[string]bool{
	"agent":  true,
	"user":   true,
	"tenant": true,
}

// validSqlScopes is the closed set of RFC AA SQL Memory scope names
// accepted in agent yaml. Unlike Memory's k/v scopes it also includes
// `run` — an ephemeral per-run database dropped at run completion.
var validSqlScopes = map[string]bool{
	"agent":  true,
	"user":   true,
	"run":    true,
	"tenant": true, // shared-write across the tenant — see validMemoryScopes
}

// looksLikeAnOverrideOnly reports whether an agent declaration carries nothing
// but capability grants — the shape of an operator overlay that was meant to
// widen an existing agent, not to define a new one.
func looksLikeAnOverrideOnly(a AgentDef) bool {
	if a.Code != "" || strings.TrimSpace(a.SystemPrompt) != "" {
		return false
	}
	return len(a.MemoryScopes) > 0 || len(a.SqlScopes) > 0 || len(a.HistoryScope) > 0 ||
		len(a.Volumes) > 0 || len(a.EvaluationScopes) > 0 || len(a.CryptoScopes) > 0 || len(a.RestoreScopes) > 0 || len(a.ReleaseScopes) > 0 ||
		len(a.GitRemote) > 0 || len(a.DocumentSync) > 0 || a.Workspace.Grants() || len(a.StatementMethods) > 0 ||
		len(a.Webhooks) > 0
}

// sqlScopeNames renders validSqlScopes for an error message. Derived from the
// set rather than restated, so the message cannot fall behind the enum.
func sqlScopeNames() string { return scopeNames(validSqlScopes) }

// memoryScopeNames renders validMemoryScopes for an error message, for the
// same reason: the message read "agent, user" long after `tenant` was added.
func memoryScopeNames() string { return scopeNames(validMemoryScopes) }

func scopeNames(set map[string]bool) string {
	names := make([]string, 0, len(set))
	for k := range set {
		names = append(names, k)
	}
	sort.Strings(names)
	return strings.Join(names, ", ")
}

// validChannelScopes is the closed set of Channel tool scope names
// accepted on a top-level `channels:` entry. agent + user mirror
// Memory's vocabulary; global is the cross-tenant fan-out shape.
// ValidateChannelHooks checks a channel's hooks where they are declared (yaml
// at load, a runtime channel on save): the shape, and that the channel may
// carry hooks at all. The runtime's own channels may not: an asking hook on
// `_system/interrupts/*` would ask through the channel it is deciding, the
// decisions channel is under `_system/`, a document's change feed is the
// store's own record, and a `publisher: system` channel is written only by
// loomcycle itself.
func ValidateChannelHooks(name, publisher string, h hooks.EventHooks) error {
	if len(h) == 0 {
		return nil
	}
	switch {
	case strings.HasPrefix(name, "_system/"):
		return fmt.Errorf("hooks: a _system/ channel cannot carry hooks")
	case strings.HasPrefix(name, "documents/"):
		return fmt.Errorf("hooks: a documents/ channel cannot carry hooks")
	case publisher == "system":
		return fmt.Errorf("hooks: a publisher: system channel cannot carry hooks")
	}
	return hooks.ValidateChannelHooks(h)
}

var validChannelScopes = map[string]bool{
	"agent":  true,
	"user":   true,
	"global": true,
	// One queue shared by the whole tenant (scope_id ""), isolated from other
	// tenants by the store's tenant column. The runtime publishes tenant-scope
	// events there (memory/subjects), so a bundle has to be able to declare one;
	// every reader (the Channel tool, schedules, team subscriptions) handles it.
	"tenant": true,
}

// validChannelSemantics is informational at the storage level (the
// wire shape is identical for queue and broadcast) — the tool layer
// uses it for documentation + boot warnings.
var validChannelSemantics = map[string]bool{
	"queue":     true,
	"broadcast": true,
}

// eventDrivenSystemChannels is the closed set of `publisher: system`
// channel names that publish on internal state transitions rather
// than on a fixed cadence. These channels do NOT require `period:`
// in operator yaml because loomcycle wires them via event hooks
// (v0.8.6 PR 3 + downstream feature PRs).
//
// New entries here document the convention; the runtime hooks live
// in the respective subsystems (heartbeat goroutine for cadence
// channels; loop / runner / pause-state handlers for event-driven
// channels).
var eventDrivenSystemChannels = map[string]bool{
	// PUBLISHED today — the call sites are real.
	"_system/interrupts/pending":  true, // Interruption `ask` (internal/tools/builtin/interruption.go)
	"_system/interrupts/resolved": true, // the resolve endpoint + the interrupt sweeper
	// The channel-hook worker's decision records (internal/channelhooks),
	// written at tenant scope in the tenant whose definition carries the hook.
	"_system/channel_hooks/decisions": true,
	// The Document tool's subject events (adoption, and the merge, re-type, removal
	// and erasure of a subject), in the subject's scope. System-published so no
	// agent can forge one: a forged merge would have the links agent re-point a
	// subject's statements onto another.
	"memory/subjects": true,
	// The Document tool's ingest events (a document created, imported or
	// reimported), in the document's scope. System-published so no agent can
	// plant one: the links agent would work on the document it names, and one
	// naming another scope stops its drain.
	"documents/ingested": true,
	// The Document tool's release events (RFC IB §3.3: a release taken and
	// complete), in the release's scope. System-published so no agent can
	// announce a release that was never taken.
	"documents/released": true,

	// RESERVED, NOT PUBLISHED. Nothing in the runtime writes these: a sweep of
	// every SystemPublisher call site finds only the publishers above. They stay in
	// the set so an operator who declares one still gets a config that loads
	// (removing them would turn a working-but-silent declaration into a fatal
	// "requires a period"), and so the names stay claimed.
	//
	// Their comments used to read like the publishers existed, which is worse
	// than no comment: the next person to wire a consumer would have believed
	// them. Declare a consumer against these only after wiring the publisher.
	"_system/runtime-state":   true, // intended: pause/resume/restore transitions
	"_system/provider-events": true, // intended: provider fallback / cache-invalidated
}

// eventDrivenSystemChannelNames returns the deterministic list for
// error messages.
func eventDrivenSystemChannelNames() []string {
	out := make([]string, 0, len(eventDrivenSystemChannels))
	for n := range eventDrivenSystemChannels {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

// validEvaluationScopes is the closed set of Evaluation-tool scope
// strings. See AgentDef.EvaluationScopes docstring for the meaning
// of each.
var validEvaluationScopes = map[string]bool{
	"submit_self":        true,
	"submit_siblings":    true,
	"submit_descendants": true,
	"submit_any":         true,
	"read_any":           true,
}

// validCryptoScopes is the closed set of Crypto-tool key scopes. See
// AgentDef.CryptoScopes for the meaning of each. tools.EffectiveCryptoScopes
// reads it through IsCryptoScope, so the load-time check and the run-time
// policy cannot disagree about what a value means.
var validCryptoScopes = map[string]bool{
	"agent":  true,
	"user":   true,
	"tenant": true,
	"run":    true,
}

// cryptoDenyAll is the explicit "grant nothing" spelling. It mirrors
// tools.DenyAllScopes, which config cannot import.
const cryptoDenyAll = "-*"

// IsCryptoScope reports whether s is a known crypto_scopes value. The deny-all
// marker is not a scope.
func IsCryptoScope(s string) bool { return validCryptoScopes[s] }

// validRestoreScopes is the closed set of restore_scopes values: the Document
// and Memory scopes a run may restore in (RFC HW §3.3).
var validRestoreScopes = map[string]bool{
	"agent":  true,
	"user":   true,
	"tenant": true,
}

// IsRestoreScope reports whether s is a known restore_scopes value.
func IsRestoreScope(s string) bool { return validRestoreScopes[s] }

// ValidateRestoreScopes refuses a restore_scopes list holding an unknown value,
// or the deny-all entry beside another.
func ValidateRestoreScopes(scopes []string) error {
	for i, sc := range scopes {
		if sc == cryptoDenyAll {
			if len(scopes) > 1 {
				return fmt.Errorf("restore_scopes[%d]: %q must be the only entry (it grants no scope)", i, sc)
			}
			continue
		}
		if !validRestoreScopes[sc] {
			return fmt.Errorf("restore_scopes[%d]: unknown scope %q (want one of: %s, or [\"-*\"] for none)", i, sc, scopeNames(validRestoreScopes))
		}
	}
	return nil
}

// validReleaseScopes is the closed set of release_scopes values: the Document
// scopes a run may take or delete a release in (RFC IB Q7).
var validReleaseScopes = map[string]bool{
	"agent":  true,
	"user":   true,
	"tenant": true,
}

// IsReleaseScope reports whether s is a known release_scopes value.
func IsReleaseScope(s string) bool { return validReleaseScopes[s] }

// ValidateReleaseScopes refuses a release_scopes list holding an unknown value,
// or the deny-all entry beside another.
func ValidateReleaseScopes(scopes []string) error {
	for i, sc := range scopes {
		if sc == cryptoDenyAll {
			if len(scopes) > 1 {
				return fmt.Errorf("release_scopes[%d]: %q must be the only entry (it grants no scope)", i, sc)
			}
			continue
		}
		if !validReleaseScopes[sc] {
			return fmt.Errorf("release_scopes[%d]: unknown scope %q (want one of: %s, or [\"-*\"] for none)", i, sc, scopeNames(validReleaseScopes))
		}
	}
	return nil
}

// ValidateCryptoScopes refuses a crypto_scopes list holding an unknown value,
// or the deny-all marker beside a scope (a list that both grants and denies
// says two things; refusing it is cheaper than guessing which was meant).
//
// One function for every place a definition is authored — operator yaml, the
// AgentDef substrate overlay, register_agent — so a value refused at boot is
// not quietly kept by a runtime write.
// ValidateGitRemote refuses a git_remote list (RFC FB) holding a value other
// than "fetch" or "push", a duplicate, or "push" without "fetch". One function
// for every place a definition is authored — operator yaml, the AgentDef
// substrate overlay, register_agent — so a value refused at boot is not
// quietly kept by a runtime write.
func ValidateGitRemote(ops []string) error {
	seen := map[string]bool{}
	for i, op := range ops {
		if op != "fetch" && op != "push" {
			return fmt.Errorf("git_remote[%d]: unknown operation %q (want fetch, or fetch and push)", i, op)
		}
		if seen[op] {
			return fmt.Errorf("git_remote[%d]: %q is listed twice", i, op)
		}
		seen[op] = true
	}
	if seen["push"] && !seen["fetch"] {
		return fmt.Errorf("git_remote: push needs fetch too (a push starts from what was fetched); write [fetch, push]")
	}
	return nil
}

// ValidateDocumentSync refuses a document_sync list (RFC IC Q8) holding a
// value other than "pull" or "push", or a duplicate. As ValidateGitRemote, one
// function for every place a definition is authored. Push does not need pull:
// a push-only binding reads nothing from the remote.
func ValidateDocumentSync(dirs []string) error {
	seen := map[string]bool{}
	for i, d := range dirs {
		if d != "pull" && d != "push" {
			return fmt.Errorf("document_sync[%d]: unknown direction %q (want pull, push, or both of them)", i, d)
		}
		if seen[d] {
			return fmt.Errorf("document_sync[%d]: %q is listed twice", i, d)
		}
		seen[d] = true
	}
	return nil
}

// CodeJSProvider is the provider id of an agent that runs code instead of a
// model.
const CodeJSProvider = "code-js"

// ValidateStatementMethods refuses a statement_methods list holding a value
// other than "rule", "extractor", "judge", "link", "remember", "annotate" or
// "ontology", a duplicate, or a code-only value (rule, extractor, judge,
// annotate, ontology) on an agent whose provider is not code-js. One function for every place a definition is authored — operator
// yaml and the AgentDef create/fork overlay — so a grant refused at boot is not
// quietly kept by a runtime write. provider is the definition's own `provider:`
// field, after any fork has been merged.
func ValidateStatementMethods(provider string, methods []string) error {
	seen := map[string]bool{}
	for i, m := range methods {
		if !StatementMethodKnown(m) {
			return fmt.Errorf("statement_methods[%d]: unknown method %q (want rule, extractor, judge, link, remember, annotate and/or ontology)", i, m)
		}
		if seen[m] {
			return fmt.Errorf("statement_methods[%d]: %q is listed twice", i, m)
		}
		seen[m] = true
		if StatementMethodCodeOnly(m) && provider != CodeJSProvider {
			return fmt.Errorf("statement_methods %q is honoured only for provider: %s (a relation stamped rule: claims code made it, and only a code-js body is code); this agent's provider is %q", m, CodeJSProvider, provider)
		}
	}
	return nil
}

// StatementMethodKnown reports a statement_methods value this build knows.
func StatementMethodKnown(m string) bool {
	switch m {
	case "rule", "extractor", "judge", "link", "remember", "annotate", "ontology":
		return true
	}
	return false
}

// StatementMethodCodeOnly reports a statement_methods value only a code-js
// agent may hold: rule and extractor stamp a method that says code made the
// statement, judge rules above the policy's floor, and annotate writes the text
// shown to every reader about a document, which only the driver that computes
// its inputs hash should write. ontology reads counts over every user's scope
// of the tenant, which a model run could carry into its answer. link (a run's
// link_chunks in the tenant scope is asserted, not filed as a proposal) and remember (a run
// may file a fact as a person's statement) stamp nothing and claim no code, so
// any agent may be granted them.
func StatementMethodCodeOnly(m string) bool {
	return m == "rule" || m == "extractor" || m == "judge" || m == "annotate" || m == "ontology"
}

func ValidateCryptoScopes(scopes []string) error {
	for i, sc := range scopes {
		if sc == cryptoDenyAll {
			if len(scopes) > 1 {
				return fmt.Errorf("crypto_scopes[%d]: %q must be the only entry (it grants no scope)", i, sc)
			}
			continue
		}
		if !validCryptoScopes[sc] {
			return fmt.Errorf("crypto_scopes[%d]: unknown scope %q (want one of: %s, or [\"-*\"] for none)", i, sc, scopeNames(validCryptoScopes))
		}
	}
	return nil
}

// validHistoryScopes is the closed set of History-tool (RFC BE) owner-scope
// strings: "self" / "user" / "tenant" / "global". "any" is accepted as a
// legacy alias for "global" (normalized at policy-resolution time). The
// never-implemented "siblings"/"descendants"/"named:<n>" values are retired.
var validHistoryScopes = map[string]bool{
	"self":   true,
	"user":   true,
	"tenant": true,
	"global": true,
	"any":    true, // legacy alias for "global"
}

// ValidateRoutingMode refuses a definition that names both a provider/model
// pin and a tier. Pinning a model and asking for a tier is ambiguous, and
// silently picking one would surprise the next reader of the definition.
//
// Exported because the substrate write path (AgentDef create and fork) has to
// refuse the same thing operator yaml does, with the same words: a row stored
// with both used to keep the tier's paid fallback armed behind a pin the
// author believed was in force.
func ValidateRoutingMode(provider, model, tier string) error {
	if (provider != "" || model != "") && tier != "" {
		return errors.New("cannot set both explicit provider/model pin and tier (pick one)")
	}
	return nil
}

// AgentRouting is the per-agent `routing:` block (RFC EI P4): how the agent's
// provider and model are chosen when the run starts.
type AgentRouting struct {
	// QueueAware passes over a cascade candidate whose provider is so busy
	// that the run's first call would wait longer than SwitchAfterMS, for the
	// next available candidate. Tier-routed agents only.
	QueueAware bool `json:"queue_aware,omitempty" yaml:"queue_aware,omitempty"`
	// SwitchAfterMS is the estimated wait that makes a candidate be passed
	// over. 0 = the default (DefaultSwitchAfterMS).
	SwitchAfterMS int `json:"switch_after_ms,omitempty" yaml:"switch_after_ms,omitempty"`
}

// DefaultSwitchAfterMS is routing.switch_after_ms when queue_aware is set
// without it.
const DefaultSwitchAfterMS = 20000

// MaxSwitchAfterMS is the largest routing.switch_after_ms accepted: a day. A
// longer threshold passes nothing over, and a large enough one overflows the
// duration SwitchAfter makes of it into a negative wait, under which every
// candidate counts as over.
const MaxSwitchAfterMS = 24 * 60 * 60 * 1000

// SwitchAfter is the wait that passes a candidate over: switch_after_ms, or
// the default.
func (r *AgentRouting) SwitchAfter() time.Duration {
	if r == nil || r.SwitchAfterMS <= 0 {
		return DefaultSwitchAfterMS * time.Millisecond
	}
	return time.Duration(r.SwitchAfterMS) * time.Millisecond
}

// IsZero reports a block that sets nothing, which reads as no block.
func (r *AgentRouting) IsZero() bool { return r == nil || (!r.QueueAware && r.SwitchAfterMS == 0) }

// Clone returns a copy, nil for nil, so a merged definition never shares the
// block with the layer it came from.
func (r *AgentRouting) Clone() *AgentRouting {
	if r == nil {
		return nil
	}
	c := *r
	return &c
}

// ValidateAgentRouting refuses a routing block that cannot do what it says.
// Queue-aware routing chooses among a tier's candidates, so a pinned agent —
// which has one place to go — cannot have it. Exported for the substrate
// write path (AgentDef create and fork), which refuses the same thing.
func ValidateAgentRouting(r *AgentRouting, provider, model string) error {
	if r == nil {
		return nil
	}
	if r.SwitchAfterMS < 0 {
		return errors.New("routing.switch_after_ms must be >= 0")
	}
	if r.SwitchAfterMS > MaxSwitchAfterMS {
		return fmt.Errorf("routing.switch_after_ms must be <= %d (24h)", MaxSwitchAfterMS)
	}
	if r.QueueAware && (provider != "" || model != "") {
		return errors.New("routing.queue_aware chooses among a tier's candidates; a provider/model pin has only one")
	}
	return nil
}

// ValidateNamedScopePattern checks the pattern half of a `named:<pattern>`
// capability grant — the segment-glob matcher lives in the AgentDef tool
// (matchNamedScope), and this is the shape it will accept.
//
// EVERY REFUSAL HERE IS A GRANT THAT WOULD NEVER FIRE, or one that fires far
// wider than it reads. A pattern the matcher silently never matches is worse
// than a boot error: the operator believes an authority was granted, and finds
// out when the agent is refused at 3am.
//
// Exported because the substrate write path (an agent authoring another
// agent's def) has to apply the same rule as operator yaml. A check that runs
// on only one of the two planes teaches an operator a rule the other plane
// does not keep.
func ValidateNamedScopePattern(pattern string) error {
	if pattern == "" {
		return fmt.Errorf("agent_def_scopes: \"named:\" requires a non-empty name (e.g. \"named:coder\")")
	}
	// A BARE wildcard matches every name at that depth, which is so close to
	// `any` that writing it is almost certainly a mistake rather than an
	// intent — and an operator who does mean "everything" should say `any`,
	// where it reads as the grant it is. Refused rather than warned: a log
	// line at config load is not seen by the person editing the yaml.
	if pattern == "*" || pattern == "**" {
		return fmt.Errorf("agent_def_scopes: \"named:%s\" grants every agent name — write \"any\" if that is the intent, "+
			"or scope the pattern (e.g. \"named:sdlc/**\")", pattern)
	}
	segs := strings.Split(pattern, "/")
	for i, seg := range segs {
		if !strings.Contains(seg, "*") {
			continue
		}
		// A segment is either a literal or a whole wildcard. `sdlc*` reads like
		// a prefix match and is not one — the matcher compares segments, so it
		// would match only an agent literally named `sdlc*`, which
		// agents.ValidateName forbids. Dead on arrival, so refuse it.
		if seg != "*" && seg != "**" {
			return fmt.Errorf("agent_def_scopes: \"named:%s\" — a wildcard must be a whole segment (%q is neither a literal name nor \"*\"/\"**\"); "+
				"write \"named:sdlc/*\" for one level or \"named:sdlc/**\" for the subtree", pattern, seg)
		}
		// `**` means "all remaining segments", so anything after it can never
		// be reached. `a/**/b` matches nothing at all today.
		if seg == "**" && i != len(segs)-1 {
			return fmt.Errorf("agent_def_scopes: \"named:%s\" — \"**\" matches all remaining segments, so it must be last; "+
				"a pattern with segments after it can never match", pattern)
		}
	}
	return nil
}

// validateAgentDefScope checks one entry in an agent's
// agent_def_scopes list. Closed set:
//
//   - "self"
//   - "any"
//   - "named:<name>" where <name> is non-empty
//
// "descendants" is refused with DescendantsUnsupported.
//
// The "named:" prefix is the only stringly-typed exception — keeps
// the yaml authoring ergonomic. Empty name in "named:" is rejected
// at config-load.
func validateAgentDefScope(sc string) error {
	switch sc {
	case "self", "any":
		return nil
	case "descendants":
		return errors.New(DescendantsUnsupported)
	}
	if ref, ok := strings.CutPrefix(sc, "named:"); ok {
		return ValidateNamedScopePattern(ref)
	}
	return fmt.Errorf("unknown scope %q (want one of: self, any, or \"named:<name>\")", sc)
}

// DescendantsUnsupported is the refusal of a `descendants` entry in a
// *_def_scopes gate. It never walked the lineage it promised and granted every
// name, as `any` does, so it is refused at load and at write (RFC GD D1), and
// a definition stored earlier that carries one is denied by it.
const DescendantsUnsupported = "descendants is not supported; use self, named:<name> or any"

// validateVolumeDefScope checks one entry in an agent's
// volume_def_scopes list (RFC AH Phase 2a). Closed set (volumes have
// no lineage, so no "descendants"):
//
//   - "any"
//   - "named:<volume-name>" where <volume-name> is non-empty
func validateVolumeDefScope(sc string) error {
	// "source:git" lets the agent create a volume from a git source. It is a
	// grant of its own: "any" is about volume NAMES and does not imply it.
	if sc == "any" || sc == "source:git" {
		return nil
	}
	if strings.HasPrefix(sc, "named:") {
		ref := strings.TrimPrefix(sc, "named:")
		if ref == "" {
			return fmt.Errorf("volume_def_scopes: \"named:\" requires a non-empty volume name (e.g. \"named:repo-a\")")
		}
		return nil
	}
	return fmt.Errorf("unknown scope %q (want \"any\", \"named:<volume-name>\" or \"source:git\")", sc)
}

// validateDesignDefScope checks one entry in an agent's design_def_scopes
// list (RFC HM Amendment 4 §A4.9). Closed set, as volume_def_scopes without
// its source grant: "any", or "named:<design-name>" with a name a stored
// design may take.
func validateDesignDefScope(sc string) error {
	if sc == "any" {
		return nil
	}
	if ref, ok := strings.CutPrefix(sc, "named:"); ok {
		if ref == "" {
			return fmt.Errorf("design_def_scopes: \"named:\" requires a non-empty design name (e.g. \"named:acme\")")
		}
		return nil
	}
	return fmt.Errorf("unknown scope %q (want \"any\" or \"named:<design-name>\")", sc)
}

// validateAgentChannelEntry checks one publish/subscribe entry on
// an AgentDef.Channels list. Exact match → must reference a declared
// channel. Trailing "/*" wildcard → must match at least one declared
// channel's prefix. Wildcards mid-string are rejected so operators
// can't accidentally grant "*" access.
func validateAgentChannelEntry(declared map[string]Channel, entry string) error {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return fmt.Errorf("empty channel reference")
	}
	if strings.Contains(entry, "*") && !strings.HasSuffix(entry, "/*") {
		return fmt.Errorf("channel %q: wildcards must be a trailing \"/*\" suffix (no mid-string globs)", entry)
	}
	if strings.HasSuffix(entry, "/*") {
		prefix := strings.TrimSuffix(entry, "*") // keep trailing /
		for name := range declared {
			if strings.HasPrefix(name, prefix) && len(name) > len(prefix) {
				return nil
			}
		}
		return fmt.Errorf("channel %q: no declared channel matches the prefix", entry)
	}
	if _, ok := declared[entry]; !ok {
		return fmt.Errorf("channel %q: not in operator-declared channels:", entry)
	}
	return nil
}

// agentGateWarnings returns the non-fatal "tool present but its capability gate
// is unset" advisories for one agent (F21). Each named tool DEFAULT-DENIES every
// call when its gate is empty, so the agent runs but the tool silently refuses —
// easy to miss (it looks like the agent "chose" not to use the tool). Pure +
// deterministic order (Memory, Evaluation, Channel, Interruption) so it is
// unit-testable; the caller (validate) accumulates these onto Config.Warnings.
// agentGateWarnings reports tools an agent holds whose capability gate is empty.
//
// ⚠️ NOT EVERY EMPTY GATE DENIES ANY MORE. memory_scopes, history_scope,
// sql_scopes and evaluation_scopes resolve to what the caller already owns; the
// def-authoring gates and Channel still grant nothing. The warnings below say
// which, because a warning that states the wrong consequence sends an operator
// to fix what is not broken and teaches them to ignore the channel — and these
// said "will default-deny" for a while after that stopped being true.
func agentGateWarnings(name string, a AgentDef) []string {
	has := func(tool string) bool {
		for _, t := range a.Tools {
			if t == tool {
				return true
			}
		}
		return false
	}
	var w []string
	if has("Memory") && len(a.MemoryScopes) == 0 {
		w = append(w, fmt.Sprintf("agent %q: tools includes Memory but memory_scopes is empty — it will resolve to the caller's own data (user, plus tenant for a non-isolated member) and to NOTHING for a run with no user id; set memory_scopes explicitly to widen or narrow, or [\"-*\"] to grant none", name))
	}
	// RFC BL P1: core blocks / the memory protocol need Memory in tools AND a
	// matching memory_scopes, or the blocks can neither be read for injection
	// nor written by the agent — a silent no-op like the F21 traps above.
	if len(a.CoreBlocks) > 0 || a.MemoryProtocol {
		if !has("Memory") || len(a.MemoryScopes) == 0 {
			w = append(w, fmt.Sprintf("agent %q: core_blocks/memory_protocol is set but Memory is not in tools (or memory_scopes is empty) — core blocks won't be readable/writable and {{memory:...}} will render empty; add Memory to tools, and set memory_scopes explicitly (it defaults to the caller's own data, which is NOT the agent scope core blocks live in)", name))
		}
	}
	// RFC BL P2: the consolidation control ops need Memory in tools AND a
	// matching memory_scopes, or the grant is inert (every consolidation op
	// default-denies) — a silent no-op like the core_blocks trap above.
	if a.MemoryConsolidation {
		if !has("Memory") || len(a.MemoryScopes) == 0 {
			w = append(w, fmt.Sprintf("agent %q: memory_consolidation is set but Memory is not in tools (or memory_scopes is empty) — the consolidation control ops will not reach the agent scope; add Memory to tools, and set memory_scopes: [agent] (the default is the caller's own data, not the agent's)", name))
		}
	}
	if has("Evaluation") && len(a.EvaluationScopes) == 0 {
		w = append(w, fmt.Sprintf("agent %q: tools includes Evaluation but evaluation_scopes is empty — it will resolve to [submit_self], so the agent may evaluate its OWN run and nothing else; set evaluation_scopes to widen, or [\"-*\"] to grant none", name))
	}
	// A workspace.link grant makes Channel live with no allowlist: the agent's
	// own workspace channels (@<workspace>/<name>) need none (RFC HL §2).
	if has("Channel") && len(a.Channels.Publish) == 0 && len(a.Channels.Subscribe) == 0 && len(a.Channels.Listen) == 0 && !ownsWorkspaceChannels(a.Workspace, has) {
		w = append(w, fmt.Sprintf("agent %q: tools includes Channel but channels.publish and channels.subscribe are both empty — every Channel op will default-deny", name))
	}
	w = append(w, cryptoGateWarnings(name, a, has(CryptoToolName))...)
	w = append(w, webhookGateWarnings(name, a, has(WebhookToolName))...)
	// The def-authoring tools are each gated by a per-agent `*_def_scopes`
	// capability list; an empty list default-denies EVERY op (checkScopeForName
	// gates reads too, not just mutations), so a tool listed without its scope
	// is silently dead — the same trap the warnings above catch for
	// Memory/Evaluation/Channel.
	if has("AgentDef") && len(a.AgentDefScopes) == 0 {
		w = append(w, fmt.Sprintf("agent %q: tools includes AgentDef but agent_def_scopes is empty — every AgentDef op will default-deny; add agent_def_scopes (e.g. [any] or [self])", name))
	}
	// ScheduleDef and the A2A def tools are operator-surface tools: no run is
	// given them, whatever their *_def_scopes say, so the advice is to drop
	// them rather than to set the scope.
	for _, op := range []struct{ tool, gate string }{
		{"ScheduleDef", "schedule_def_scopes"},
		{"A2AServerCardDef", "a2a_server_card_def_scopes"},
		{"A2AAgentDef", "a2a_agent_def_scopes"},
	} {
		if has(op.tool) {
			w = append(w, fmt.Sprintf("agent %q: %s", name, OperatorOnlyToolMessage(op.tool, op.gate)))
		}
	}
	if has("VolumeDef") && len(a.VolumeDefScopes) == 0 {
		w = append(w, fmt.Sprintf("agent %q: tools includes VolumeDef but volume_def_scopes is empty — every VolumeDef op will default-deny; add volume_def_scopes (e.g. [any] or [named:<vol>])", name))
	}
	if has("DesignSystemDef") && len(a.DesignDefScopes) == 0 {
		w = append(w, fmt.Sprintf("agent %q: tools includes DesignSystemDef but design_def_scopes is empty — it may read the tenant's designs but every write (create, fork, retire, promote) will default-deny; add design_def_scopes (e.g. [any] or [named:<design>])", name))
	}
	// NOTE: no Interruption warning — listing the Interruption tool in `tools`
	// now enables it automatically (interruptionPolicyForAgent derives Enabled
	// from tool presence), so a missing `interruption.enabled` is not a
	// misconfiguration. Context's history_scope + Memory's sql_scopes are
	// per-OP gates within multi-op tools (the tool works without them for its
	// other ops), so a bare tool-presence check would false-positive — omitted
	// deliberately.
	return w
}

// InertContextSetting names a context/compaction setting that is CONFIGURED but
// cannot take effect, with the reason and what to set instead.
//
// Structured rather than a formatted string because two surfaces render it —
// the boot warnings and the effective-config report — and the RFC's whole point
// is that a configuration which silently does nothing is the defect. Two
// independently-written predicates would eventually disagree about which
// settings are dead, which is the same failure one level up.
type InertContextSetting struct {
	// Setting is the yaml path, e.g. "compaction.autocompact_at_pct".
	Setting string `json:"setting"`
	// Reason says why it cannot take effect, in terms of the OTHER setting
	// that disables it — the thing the operator has to change their mind about.
	Reason string `json:"reason"`
	// Fix names the setting that DOES work for what they were trying to do.
	// An advisory without this makes the operator hunt for the live knob.
	Fix string `json:"fix,omitempty"`
}

// contextModeOf resolves the declared mode, treating an absent context block as
// append (the documented default: an agent with no context block is byte-
// identical to pre-RFC-CR behaviour).
func contextModeOf(a AgentDef) string {
	if a.Context != nil && a.Context.Mode != nil && *a.Context.Mode != "" {
		return *a.Context.Mode
	}
	return ContextModeAppend
}

// InertContextSettings reports the context/compaction settings this agent
// declares that CANNOT take effect, and why.
//
// ⚠️ THE COMPACTION AUTO-PATH IS BYPASSED BY EVERY NON-APPEND MODE, which is
// broader than it first looks and is why this is unconditional rather than
// hedged on how `auto` resolves:
//
//   - mode: recap    — the gate takes the recap branch, so shouldAutoCompact is
//     never consulted; the live threshold is context.autorecap_at_pct.
//   - mode: stateful — runStateful returns BEFORE the gate exists ("the
//     append/recap machinery below does not apply"), and never reads Compaction
//     at all.
//   - mode: auto     — resolves to one of those two at run start. Both bypass
//     the compaction gate, so the resolution does not need to be known here.
//
// Only mode: append (or no context block) leaves the compaction auto-path live.
func InertContextSettings(a AgentDef) []InertContextSetting {
	mode := contextModeOf(a)
	if mode == ContextModeAppend {
		return nil
	}
	var out []InertContextSetting

	// ⚠️ THE `autocompact_at_pct` ADVISORY IS GONE, and its removal is the
	// point. It used to say the threshold "does nothing" outside append mode.
	// That was true when compaction was reachable only from append; it stopped
	// being true when compaction became the BACKSTOP for every mode.
	//
	// Leaving it would have been the exact defect this advisory channel exists
	// to remove — configuration whose stated effect is not its real one — and
	// worse than the original silence, because it tells an operator to delete a
	// setting that is now load-bearing. In stateful it is the threshold that
	// drives Σ eviction.
	//
	// ⚠️ AND NOTHING REPLACES IT. The obvious candidate was an ordering
	// warning: a backstop at or below the primary threshold sounds like it
	// would pre-empt the cheaper path. It does not. The tiers are tried IN
	// ORDER within a single gate opening — the mode's own distiller runs first
	// and compaction only sees what it declined — so the thresholds decide WHEN
	// the gate opens, never WHICH tier goes first. The ordering is harmless,
	// and the defaults (80/80) are equal, so such a warning would have fired on
	// every recap agent that never configured anything. That is the noise
	// failure this channel has already had to be rescued from twice.

	// memory_flush installs the banking callback but the recap and stateful
	// paths both gate the actual bank on context.harvest_to_memory, so the flag
	// alone banks nothing. Not reported when harvest_to_memory is already set:
	// the spans ARE banked then, and the flag is merely redundant.
	if a.Compaction != nil && a.Compaction.MemoryFlush != nil && *a.Compaction.MemoryFlush &&
		!HarvestToMemoryEnabled(a.Context) {
		out = append(out, InertContextSetting{
			Setting: "compaction.memory_flush",
			Reason: fmt.Sprintf("context.mode is %q, and that path banks evicted spans only when"+
				" context.harvest_to_memory is set", mode),
			Fix: "context.harvest_to_memory",
		})
	}
	return out
}

// contextCompactionWarnings renders InertContextSettings as boot advisories.
//
// It lives beside agentGateWarnings rather than in Compaction.Validate()
// because the verdict depends on context.mode, and Validate is a method on
// *Compaction which cannot see it. That is also why this is a warning and not
// an error: the combination is legal, merely useless, and an operator mid-way
// through changing modes should not be unable to boot.
//
// Appended at the per-agent validate loop, which carries it to the boot log,
// ReloadResult.Warnings and snapshots for free.
func contextCompactionWarnings(name string, a AgentDef) []string {
	inert := InertContextSettings(a)
	if len(inert) == 0 {
		return nil
	}
	out := make([]string, 0, len(inert))
	for _, s := range inert {
		msg := fmt.Sprintf("agent %q: %s is set but does nothing — %s", name, s.Setting, s.Reason)
		if s.Fix != "" {
			msg += fmt.Sprintf("; set %s instead", s.Fix)
		}
		out = append(out, msg)
	}
	return out
}

// sqlMemConfigWarnings returns the non-fatal advisory when an agent is
// configured for RFC AA SQL Memory (Memory in tools + a non-empty
// sql_scopes) but the subsystem is disabled at the storage layer — the agent
// boots, but every sql_query/sql_exec refuses with "not enabled". Kept pure +
// separate from agentGateWarnings because it needs the storage flag, not just
// the AgentDef. The inverse (sql_scopes empty → default-deny) is enforced at
// runtime, not flagged here.
func sqlMemConfigWarnings(name string, a AgentDef, sqlMemEnabled bool) []string {
	has := func(tool string) bool {
		for _, t := range a.Tools {
			if t == tool {
				return true
			}
		}
		return false
	}
	if has("Memory") && len(a.SqlScopes) > 0 && !sqlMemEnabled {
		return []string{fmt.Sprintf("agent %q: sql_scopes is set but SQL Memory is off — every sql_query/sql_exec will refuse; on a Postgres store set LOOMCYCLE_SQLMEM_PG_DSN, and remove storage.sqlmem_enabled: false if the yaml sets it", name)}
	}
	return nil
}

// validateScheduleDelivery checks a schedule's delivery target (RFC CY),
// mirroring validateStaticWebhook below: a mismatched target means the
// schedule can never do anything useful, and failing loud at boot beats a
// per-fire error nobody reads.
//
// delivery=channel FORBIDS the run-shaped fields rather than ignoring them. A
// prompt that is never sent or an on_complete that never fires — there being
// no run to complete — is a setting the operator believes they made, which is
// the failure this codebase has paid for before.
func validateScheduleDelivery(name string, sr ScheduledRun) error {
	if err := CheckTriggerUserBearer(sr.UserBearer); err != nil {
		return fmt.Errorf("scheduled_runs.%s: %w", name, err)
	}
	switch sr.Delivery {
	case "", "run":
		if sr.Agent == "" {
			return fmt.Errorf("scheduled_runs.%s: agent is required (delivery=run)", name)
		}
		if sr.Channel != "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=run forbids `channel` (set delivery: channel to publish instead of running)", name)
		}
		if scheduleHasTeamFields(sr) {
			return fmt.Errorf("scheduled_runs.%s: delivery=run forbids `team`, `vars` and `input` (set delivery: team to start a team walk instead of running)", name)
		}
	case "sync":
		if err := CheckTriggerDocumentSync(sr.DocumentSync); err != nil {
			return fmt.Errorf("scheduled_runs.%s: %w", name, err)
		}
		if sr.DocumentSync.Scope == "user" && sr.UserID == "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=sync in scope user requires `user_id` (whose user scope holds the binding)", name)
		}
		if field := ScheduleSyncDeliveryForbids(sr.Agent, sr.Channel, len(sr.Prompt) > 0, len(sr.OnComplete) > 0,
			len(sr.RequiredCredentials) > 0 || len(sr.UserCredentialsFromEnv) > 0 || sr.UserBearer != "", len(sr.Metadata) > 0, scheduleHasTeamFields(sr)); field != "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=sync forbids %s", name, field)
		}
	case "team":
		if err := CheckScheduleTeamDelivery(sr.Team, sr.Vars); err != nil {
			return fmt.Errorf("scheduled_runs.%s: %w", name, err)
		}
		// The same refusals a channel tick makes, for the same reason: each
		// of these configures an agent run, and a team tick starts a walk.
		if sr.Agent != "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=team forbids `agent` (the walk runs the team's own members)", name)
		}
		if sr.Channel != "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=team forbids `channel` (set delivery: channel to publish instead)", name)
		}
		if len(sr.Prompt) > 0 {
			return fmt.Errorf("scheduled_runs.%s: delivery=team forbids `prompt` (nothing reads it — the walk starts with `input`, and its prompts read `vars`)", name)
		}
		if len(sr.OnComplete) > 0 {
			return fmt.Errorf("scheduled_runs.%s: delivery=team forbids `on_complete` (a team schedule dispatches no hooks — put what follows the walk in the team's own hooks)", name)
		}
		if len(sr.RequiredCredentials) > 0 || len(sr.UserCredentialsFromEnv) > 0 || sr.UserBearer != "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=team forbids credentials (they are handed to one agent run, and a walk's members resolve their own)", name)
		}
		if len(sr.Metadata) > 0 {
			return fmt.Errorf("scheduled_runs.%s: delivery=team forbids `metadata` (nothing reads it — pass values to the walk in `vars`)", name)
		}
	case "channel":
		if sr.Channel == "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=channel requires `channel`", name)
		}
		if err := CheckChannelTarget(sr.Channel); err != nil {
			return fmt.Errorf("scheduled_runs.%s: %w", name, err)
		}
		if scheduleHasTeamFields(sr) {
			return fmt.Errorf("scheduled_runs.%s: delivery=channel forbids `team`, `vars` and `input` (set delivery: team to start a team walk instead of publishing)", name)
		}
		if sr.Agent != "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=channel forbids `agent` (a channel tick starts no run)", name)
		}
		if len(sr.Prompt) > 0 {
			return fmt.Errorf("scheduled_runs.%s: delivery=channel forbids `prompt` (nothing reads it — put the tick's content in `metadata`)", name)
		}
		if len(sr.OnComplete) > 0 {
			return fmt.Errorf("scheduled_runs.%s: delivery=channel forbids `on_complete` (there is no run to complete — the publish IS the delivery)", name)
		}
		if len(sr.RequiredCredentials) > 0 || len(sr.UserCredentialsFromEnv) > 0 || sr.UserBearer != "" {
			return fmt.Errorf("scheduled_runs.%s: delivery=channel forbids credentials (they exist to authorize a run, and no run fires)", name)
		}
	default:
		return fmt.Errorf("scheduled_runs.%s: unknown delivery %q (want run, channel, team or sync)", name, sr.Delivery)
	}
	if sr.Delivery != "sync" && sr.DocumentSync != nil {
		return fmt.Errorf("scheduled_runs.%s: `document_sync` is read only by delivery: sync", name)
	}
	return nil
}

// scheduleHasTeamFields reports whether a schedule sets any field only a team
// delivery reads.
func scheduleHasTeamFields(sr ScheduledRun) bool {
	return sr.Team != "" || len(sr.Vars) > 0 || sr.Input != ""
}

// validateStaticWebhook checks a static `webhooks:` entry's delivery target +
// auth.kind at config-load (F24). A mismatched delivery target (spawn with no
// agent, channel with no channel) means the webhook can NEVER fire — failing
// loud at boot is a better operator signal than a 404/500 at request time. The
// receiver normalizes an empty `delivery` to spawn and an empty `auth.kind` to
// hmac, so the empty cases validate as those. Secret RESOLVABILITY is a
// separate, non-fatal boot WARNING (the receiver's UnresolvableStaticSecrets).
func validateStaticWebhook(name string, w Webhook) error {
	switch w.Delivery {
	case "", "spawn":
		if w.Agent == "" {
			return fmt.Errorf("webhooks.%s: delivery=spawn requires `agent`", name)
		}
		if w.Channel != "" {
			return fmt.Errorf("webhooks.%s: delivery=spawn forbids `channel` (set agent, not channel)", name)
		}
		if w.Team != "" || len(w.Vars) > 0 {
			return fmt.Errorf("webhooks.%s: delivery=spawn forbids `team` and `vars` (set delivery: team to start a team walk)", name)
		}
	case "channel":
		if w.Channel == "" {
			return fmt.Errorf("webhooks.%s: delivery=channel requires `channel`", name)
		}
		if err := CheckChannelTarget(w.Channel); err != nil {
			return fmt.Errorf("webhooks.%s: %w", name, err)
		}
		if w.Agent != "" {
			return fmt.Errorf("webhooks.%s: delivery=channel forbids `agent` (set channel, not agent)", name)
		}
		if w.Team != "" || len(w.Vars) > 0 {
			return fmt.Errorf("webhooks.%s: delivery=channel forbids `team` and `vars` (set delivery: team to start a team walk)", name)
		}
		if w.UserBearer != "" {
			return fmt.Errorf("webhooks.%s: delivery=channel forbids `user_bearer` (it authorizes a run, and a channel delivery starts none)", name)
		}
	case "team":
		if err := CheckWebhookTeamDelivery(w.Team, w.Vars); err != nil {
			return fmt.Errorf("webhooks.%s: %w", name, err)
		}
		if field := WebhookTeamDeliveryForbids(w); field != "" {
			return fmt.Errorf("webhooks.%s: delivery=team forbids %s", name, field)
		}
	case "sync":
		if err := CheckTriggerDocumentSync(w.DocumentSync); err != nil {
			return fmt.Errorf("webhooks.%s: %w", name, err)
		}
		// A yaml webhook has no author whose user scope it could reach, and
		// the payload never names one.
		if w.DocumentSync.Scope != "tenant" {
			return fmt.Errorf("webhooks.%s: a yaml delivery=sync webhook syncs scope tenant only (a WebhookDef syncs its author's user scope)", name)
		}
		if field := WebhookSyncDeliveryForbids(w); field != "" {
			return fmt.Errorf("webhooks.%s: delivery=sync forbids %s", name, field)
		}
	default:
		return fmt.Errorf("webhooks.%s: unknown delivery %q (want spawn, channel, team or sync)", name, w.Delivery)
	}
	if w.Delivery != "sync" && w.DocumentSync != nil {
		return fmt.Errorf("webhooks.%s: `document_sync` is read only by delivery: sync", name)
	}
	if err := CheckOnCompleteChannels(w.OnComplete); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	switch strings.ToLower(strings.TrimSpace(w.Auth.Kind)) {
	case "", "hmac", "bearer", "none":
	default:
		return fmt.Errorf("webhooks.%s: unknown auth.kind %q (want hmac, bearer, or none)", name, w.Auth.Kind)
	}
	if err := CheckWebhookSecretRefs(w.Auth); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	if err := CheckTriggerUserBearer(w.UserBearer); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	if err := CheckWebhookEvents(w); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	if err := CheckWebhookFilters(w); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	if err := CheckWebhookDedupKey(w); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	if err := CheckWebhookKnownUser(w); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	if err := CheckWebhookActAsUser(w); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	if err := CheckWebhookAuthoring(w); err != nil {
		return fmt.Errorf("webhooks.%s: %w", name, err)
	}
	return nil
}

// CheckWebhookSecretRefs checks the stored-credential form of a webhook's
// verification secret: auth.secret and auth.previous_secret each one whole
// "$cred:<name>" reference, never a literal, which would be kept in the
// definition and readable at rest; auth.secret in place of the env-var name,
// not beside it; previous_secret only beside secret. The yaml load and the
// WebhookDef tool both check through here. A webhook that sets neither field
// is not affected.
//
// A refusal never quotes the value: a literal here is a secret.
func CheckWebhookSecretRefs(a WebhookAuth) error {
	if a.Secret == "" {
		if a.PreviousSecret != "" {
			return fmt.Errorf("auth.previous_secret is accepted beside auth.secret while it is rotated; set auth.secret with it")
		}
		return nil
	}
	for _, f := range []struct{ field, value string }{{"auth.secret", a.Secret}, {"auth.previous_secret", a.PreviousSecret}} {
		if f.value == "" {
			continue
		}
		if _, ok := credential.ParseRef(f.value); !ok {
			return fmt.Errorf("%s takes only a stored credential, written \"$cred:<name>\": a literal secret would be kept in the definition, readable at rest", f.field)
		}
	}
	if a.SigningSecretEnv != "" || a.BearerTokenEnv != "" {
		return fmt.Errorf("auth.secret replaces auth.signing_secret_env and auth.bearer_token_env: set one of the two forms, not both")
	}
	return nil
}

// CheckWebhookKnownUser refuses require_known_user on a webhook that names no
// user: every delivery would be refused, or the setting would check nothing.
func CheckWebhookKnownUser(w Webhook) error {
	if !w.RequireKnownUser {
		return nil
	}
	switch w.Delivery {
	case "", "spawn", "team":
	default:
		return fmt.Errorf("require_known_user is read only by delivery: spawn and team; delivery %q runs as no user", w.Delivery)
	}
	if w.PayloadMapping["user_id"] == "" {
		return fmt.Errorf("require_known_user needs payload_mapping.user_id: without it no delivery names a user")
	}
	return nil
}

// Inert reports whether w must refuse every delivery, as an unknown name is. A
// def a snapshot restored without its literal credentials is inert whatever its
// `enabled` says: it must not run without them. The receiver, the /test dry-run
// and the boot scan of stored webhooks all ask this, so none promises what
// another refuses.
func (w Webhook) Inert() bool { return !w.Enabled || w.CaptureDisabled != nil }

// ChecksUser reports whether a delivery's user must be a user of the tenant.
func (w Webhook) ChecksUser() bool { return w.RequireKnownUser || w.ActAsUser }

// CheckWebhookActAsUser refuses act_as_user where a delivery could not be
// trusted to name the user, or names none: it needs a signature over the body
// (a bearer secret can be sent again with another body) by a key only the
// operator sets, a mapped user_id and a delivery that runs as a user. Asked
// when the webhook is written and again at each delivery.
func CheckWebhookActAsUser(w Webhook) error {
	if !w.ActAsUser {
		if len(w.ActAsUsers) > 0 {
			return fmt.Errorf("act_as_users limits act_as_user, which is not set")
		}
		return nil
	}
	switch w.Delivery {
	case "", "spawn", "team":
	default:
		return fmt.Errorf("act_as_user is read only by delivery: spawn and team; delivery %q runs as no user", w.Delivery)
	}
	if kind := w.WithProviderDefaults().Auth.Kind; kind != "" && kind != "hmac" {
		return fmt.Errorf("act_as_user needs auth.kind: hmac, whose signature covers the body that names the user; this webhook's is %q", kind)
	}
	if w.Auth.Secret != "" || w.Auth.PreviousSecret != "" {
		return fmt.Errorf("act_as_user needs auth.signing_secret_env: a secret stored as a credential can be replaced by anyone who may write the tenant's credentials, who could then sign a delivery as any user")
	}
	if w.PayloadMapping["user_id"] == "" {
		return fmt.Errorf("act_as_user needs payload_mapping.user_id: without it no delivery names a user")
	}
	if slices.Contains(w.ActAsUsers, "") {
		return fmt.Errorf("act_as_users holds an empty user id")
	}
	return nil
}

// WebhookTeamDeliveryForbids names the first field a delivery=team webhook
// sets that configures an agent run, with why — "" when it sets none. Each is
// REFUSED rather than ignored: a tier that pins nothing or a hook that never
// fires is a setting the author believes they made. One list for the yaml load
// and the WebhookDef tool, which both hold this def shape.
//
// payload_mapping keeps one target, user_id: it attributes the walk to a user
// the way it attributes a spawned run. Every other target feeds a run's prompt,
// credentials or metadata, and the walk has `vars` and the raw body instead.
func WebhookTeamDeliveryForbids(w Webhook) string {
	switch {
	case w.Agent != "":
		return "`agent` (the walk runs the team's own members)"
	case w.Channel != "":
		return "`channel` (set delivery: channel to publish instead)"
	case w.UserTier != "":
		return "`user_tier` (it pins one agent run's tier, and a walk's members resolve their own)"
	case len(w.UserCredentials) > 0 || len(w.UserCredentialsFromEnv) > 0 || w.UserBearer != "":
		return "credentials (they are handed to one agent run, and a walk's members resolve their own)"
	case len(w.Metadata) > 0:
		return "`metadata` (nothing reads it — pass values to the walk in `vars`)"
	case len(w.OnComplete) > 0:
		return "`on_complete` (the delivery ends when the walk STARTS — put what follows the walk in the team's own hooks)"
	case w.SyncResponse.Enabled:
		return "`sync_response` (a walk is started detached; the response carries its run id to follow it by)"
	}
	for _, target := range sortedVarNames(w.PayloadMapping) {
		if target != "user_id" {
			return fmt.Sprintf("payload_mapping target %q (only `user_id` applies to a walk — project body values into the team's variables with `vars`)", target)
		}
	}
	return ""
}

// validateTierCandidate checks one tier candidate at config-load. A candidate
// may name a models: alias as a bare model with an empty provider — the alias
// supplies the provider at resolve time (ExpandModelAlias) — so an empty
// provider is valid IFF the model is a defined alias. Otherwise the provider
// must be a known ID and the model non-empty. Without the alias carve-out an
// all-aliases tier list fails load with `unknown provider ""`.
func validateTierCandidate(cand TierCandidate, models map[string]ModelRef, known map[string]bool) error {
	if err := checkModelKind(models, cand.Model, ModelKindChat); err != nil {
		return err
	}
	if cand.Provider == "" {
		if _, ok := models[cand.Model]; !ok {
			return fmt.Errorf("empty provider and %q is not a model alias (define it under models: or set an explicit provider)", cand.Model)
		}
		return nil
	}
	if !known[cand.Provider] {
		return fmt.Errorf("unknown provider %q", cand.Provider)
	}
	if cand.Model == "" {
		return fmt.Errorf("model is required")
	}
	return nil
}

// validate checks the blocks in this order and returns the first error it
// meets; callers show only that one, so the order is what an operator fixing a
// config sees (TestValidate_ReportsTheFirstBrokenBlockInCheckOrder). Beyond
// that, the order is load-bearing where a check reads what an earlier one
// built:
//   - known (the provider floor plus the declared providers) and the enabled
//     search set are built before the aliases, tiers and agents checked
//     against them;
//   - validateAccess resolves the principals and auth, and validateMediaCaps
//     the operator audio caps, before the agents loop judges each agent
//     against them;
//   - each agent is checked routing, then memory, then grants
//     (TestValidate_ReportsAnAgentsFirstBrokenFieldInCheckOrder);
//   - the orphan-add advisory runs last, over the fully checked agents and
//     schedules.
func validate(c *Config) error {
	if err := validateRuntimeBounds(c); err != nil {
		return err
	}
	if err := validateCluster(c); err != nil {
		return err
	}
	if w := clusterPoolWarning(c); w != "" {
		c.Warnings = append(c.Warnings, w)
	}
	if err := validateEnvPolicy(c); err != nil {
		return err
	}
	if err := validateInlineSkills(c); err != nil {
		return err
	}
	// known = the built-in floor UNION the declared `providers:` keys (RFC BF P2a).
	// Every provider reference below (priority lists, tier candidates, agent pins,
	// model aliases) validates against this so a config-declared 3rd-party provider
	// is accepted while every built-in stays valid.
	known := c.knownProviderIDs()
	if err := validateProviderPriority(c, known); err != nil {
		return err
	}
	enabledSearch, err := validateSearchProviders(c)
	if err != nil {
		return err
	}
	if err := validateProviderRegistry(c); err != nil {
		return err
	}
	if err := validateModelAliases(c, known); err != nil {
		return err
	}
	if err := validateTiers(c, known); err != nil {
		return err
	}
	if err := validateMemoryBackends(c); err != nil {
		return err
	}
	if err := validateChangeSubscriptions(c); err != nil {
		return err
	}
	if err := validateDocumentSources(c); err != nil {
		return err
	}
	if err := validateStaticWebhooks(c); err != nil {
		return err
	}
	if err := validateAccess(c); err != nil {
		return err
	}
	if err := validateMediaCaps(c); err != nil {
		return err
	}
	if err := validateConversion(c); err != nil {
		return err
	}
	if err := validateOutboundWebhooks(c.OutboundWebhooks); err != nil {
		return err
	}
	if err := validateWorkspace(c); err != nil {
		return err
	}
	if err := validateChannelListen(c.ChannelListen); err != nil {
		return err
	}
	for name, agent := range c.Agents {
		if err := validateAgentRouting(c, name, agent, known, enabledSearch); err != nil {
			return err
		}
		if err := validateAgentMemory(c, name, agent); err != nil {
			return err
		}
		if err := validateAgentGrants(c, name, agent); err != nil {
			return err
		}
	}
	if err := validateChannels(c); err != nil {
		return err
	}
	if err := validateMCPServers(c); err != nil {
		return err
	}
	if err := validateScheduledRuns(c); err != nil {
		return err
	}
	if err := validateEmbedder(c); err != nil {
		return err
	}
	if err := validateReranker(c); err != nil {
		return err
	}
	if err := c.Memory.UnitGenerator.validate(c); err != nil {
		return err
	}
	if err := c.Memory.Classifier.validate(c); err != nil {
		return err
	}
	if err := c.Memory.FullText.validate(); err != nil {
		return err
	}
	if _, err := c.Memory.Projection.resolve(); err != nil {
		return err
	}
	if _, err := c.Memory.NodeStats.resolve(); err != nil {
		return err
	}
	if err := c.Decision.validate(c); err != nil {
		return err
	}
	if err := validateConsolidationBands(c); err != nil {
		return err
	}
	// Memory scopes that can enqueue but have no consolidator to drain them.
	// Runs last so it sees the fully-validated agents + schedules. Kept apart
	// from Warnings: see UndrainedMemory.
	c.UndrainedMemory = orphanAdds(c.Agents, c.ScheduledRuns)
	return nil
}

// validateRuntimeBounds checks the concurrency bounds, the timeout scaling
// and tracing blocks, and the context-plugin chain. Part of validate.
func validateRuntimeBounds(c *Config) error {
	if c.Concurrency.MaxConcurrentRuns < 1 {
		return fmt.Errorf("concurrency.max_concurrent_runs must be >= 1")
	}
	if err := validateTimeoutScaling(c); err != nil {
		return err
	}
	if err := c.ModelConfig.TenantPolicy.Validate(); err != nil {
		return fmt.Errorf("model_config.tenant_policy.%w", err)
	}
	if err := lcotel.ValidateTenantSamplerRatios("observability.tracing.tenant_sampler_ratios", c.Observability.Tracing.TenantSamplerRatios); err != nil {
		return err
	}
	// Runtime-wide context-transform plugin chain (RFC Z). Validate names
	// loudly at load — a typo'd plugin name must fail startup, not silently
	// drop a (possibly security-critical) transform like redaction. The
	// authoritative registry lives in internal/contextplugin (config can't
	// import it — that would cycle); knownContextPluginNames mirrors it and
	// must be kept in sync as built-in plugins are added.
	for i, p := range c.ContextPlugins {
		if p.Name == "" {
			return fmt.Errorf("context_plugins[%d]: name is required", i)
		}
		if !knownContextPluginNames[p.Name] {
			return fmt.Errorf("context_plugins[%d]: unknown plugin %q (want one of: redact)", i, p.Name)
		}
	}
	if c.Concurrency.MaxQueuedRunsPerUser < 0 {
		return fmt.Errorf("concurrency.max_queued_runs_per_user must be >= 0")
	}
	if c.Concurrency.MaxConcurrentRunsPerTenant < 0 {
		return fmt.Errorf("concurrency.max_concurrent_runs_per_tenant must be >= 0")
	}
	if c.Concurrency.MaxQueuedWalksPerGroup < 0 {
		return fmt.Errorf("concurrency.max_queued_walks_per_group must be >= 0")
	}
	if c.Concurrency.MaxConcurrentSubRuns < 0 {
		return fmt.Errorf("concurrency.max_concurrent_sub_runs must be >= 0")
	}
	if c.Concurrency.MaxQueueDepth < 0 {
		return fmt.Errorf("concurrency.max_queue_depth must be >= 0")
	}
	return validateCapacity(c)
}

// validateEnvPolicy checks the private-host allowlists against the network
// policy, the helper wrapper and the Web UI bundle source. Part of validate.
func validateEnvPolicy(c *Config) error {
	// The private-host allowlists accept CIDR entries (a whole tailnet in one
	// line). A malformed range would never match — fail-closed but invisible — so
	// refuse it here where the operator sees it.
	if err := netguard.ValidatePrivateHostAllowlist(c.Env.HTTPPrivateHostAllowlist); err != nil {
		return fmt.Errorf("LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST: %w", err)
	}
	if err := netguard.ValidatePrivateHostAllowlistMode(c.Env.HTTPPrivateHostAllowlistMode, c.Env.HTTPPrivateHostAllowlist); err != nil {
		return fmt.Errorf("LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE: %w", err)
	}
	// A CR or LF in a header value would start another header; Go refuses any
	// control character at send time, which would fail every fetch instead.
	if strings.ContainsFunc(c.Env.HTTPUserAgent, unicode.IsControl) {
		return errors.New("LOOMCYCLE_HTTP_USER_AGENT: contains a control character (CR, LF, tab or other); a User-Agent is one line of printable text")
	}
	// The mode is one policy over every private-address exemption: a name
	// in the hooks list, or MCP servers free to reach any private address
	// their name resolves to, would trust DNS as much as a name in the HTTP
	// list. The operator's remote peers follow it at dial
	// (netguard.Policy.VouchEntryForHost).
	netPolicy := c.Env.NetPolicy()
	if err := netPolicy.ValidateAllowlist(c.Hooks.PrivateHostAllowlist); err != nil {
		return fmt.Errorf("hooks.private_host_allowlist: %w", err)
	}
	if netPolicy.CIDROnly() && c.Env.MCPAllowPrivateIPs {
		return fmt.Errorf("LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS=1 lets the operator's MCP servers reach any private address their name resolves to, which %s refuses; unset it and list the servers' addresses as CIDR ranges in LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST", netguard.PrivateHostAllowlistModeCIDROnly)
	}
	if c.Env.HelperWrapper != "" {
		if _, err := helper.ParseWrapper(c.Env.HelperWrapper); err != nil {
			return fmt.Errorf("LOOMCYCLE_HELPER_WRAPPER: %w", err)
		}
	}
	if err := validateRenderCommand("LOOMCYCLE_RENDER_PDF_COMMAND", c.Env.RenderPDFCommand, []string{"in", "out", "dir"}); err != nil {
		return err
	}
	if err := validateRenderCommand("LOOMCYCLE_RENDER_DIAGRAM_COMMAND", c.Env.RenderDiagramCommand, []string{"in", "out"}); err != nil {
		return err
	}
	if err := validateWebUIBundleSource(c.Env); err != nil {
		return err
	}
	return nil
}

// validateRenderCommand checks an operator's render helper the way the
// runner will read it, so a broken one fails the boot rather than the first
// render: its syntax, a program name, only the placeholders the job fills,
// and both {in} and {out}, without which it cannot do the job.
func validateRenderCommand(name, cmd string, allowed []string) error {
	if cmd == "" {
		return nil
	}
	if err := helper.Validate(cmd, allowed); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	if _, err := helper.Program(cmd); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	for _, p := range []string{"{in}", "{out}"} {
		if !strings.Contains(cmd, p) {
			return fmt.Errorf("%s must reference %s", name, p)
		}
	}
	return nil
}

// validateInlineSkills checks the inline skill names. Part of validate.
func validateInlineSkills(c *Config) error {
	// RFC BA: inline skill names (top-level `skills:` map keys) share the
	// `/`-grouped grammar with SkillsRoot dir names + SkillDef create/fork
	// targets. Validate here so a malformed inline key (glob char, `..`,
	// leading/trailing slash) fails loud at load, not at first Skill call.
	for name := range c.Skills {
		if err := skillmatch.ValidateName(name); err != nil {
			return fmt.Errorf("skills: inline skill %q: %w", name, err)
		}
	}
	return nil
}

// validateAccess checks the volumes, resolves the principals, auth and ACL
// blocks, and checks the audit stream settings. Part of validate.
func validateAccess(c *Config) error {
	// RFC AH: validate the top-level `volumes:` map. Each path must
	// already exist + be a directory (static volumes map existing
	// infrastructure; the runtime never creates them — a missing/non-dir
	// path is a config-load error surfaced here rather than a baffling
	// call-time failure).
	// At most one volume may be `default: true`. Mode must be ro/rw/empty.
	// Paths are resolved to absolute IN PLACE so the run-start binding
	// resolution gets a stable absolute Root regardless of process cwd.
	if err := validateVolumes(c); err != nil {
		return err
	}
	// RFC AO: validate the principals: block + build the resolved token→Principal
	// table (reads each token_env from the environment). A bad scope/env-name
	// fails load; an empty token_env makes that principal inert + warns.
	if err := resolvePrincipals(c); err != nil {
		return err
	}
	// RFC FA: the auth mode, session lifetimes and login gates.
	if err := resolveAuth(c); err != nil {
		return err
	}
	// After the gates resolve: an email gate auth.gates does not declare
	// is warned about.
	if err := validateCrypto(c); err != nil {
		return err
	}
	if err := validateGitAuthor(c); err != nil {
		return err
	}
	// After the principals and the gates resolve, which it counts.
	if err := c.CheckWorkspaceLocalShared(0); err != nil {
		return err
	}
	if err := c.CheckWorkspaceAppHostEngine(0); err != nil {
		return err
	}
	if r := c.AuditRequiredReason(0); c.Env.AuditStoreOff && r != "" {
		return fmt.Errorf("LOOMCYCLE_AUDIT_STORE=0: the store-backed audit stream cannot be turned off "+
			"while %s", r)
	}
	if err := c.checkAuditKey(); err != nil {
		return err
	}
	// RFC EY §9: validate the acls / groups / acl_bindings blocks with the
	// engine's own strict parser, so an unenforceable entry fails the load.
	if err := ResolveACLConfig(c); err != nil {
		return err
	}
	// RFC EZ P5: per-tenant modes, stricter than LOOMCYCLE_ACL only.
	if err := ResolveACLModes(c); err != nil {
		return err
	}
	if _, err := codeauthor.Parse(c.Env.CodeJSAuthoring); err != nil {
		return err
	}
	return nil
}

// validateMediaCaps resolves the operator transcription, speech and media caps the
// agents are judged against. Part of validate.
func validateMediaCaps(c *Config) error {
	// Before the agents loop: each agent's transcription, speech and media
	// caps are judged against the resolved operator caps.
	if err := resolveTranscription(c); err != nil {
		return err
	}
	if err := resolveSpeech(c); err != nil {
		return err
	}
	return resolveMedia(c)
}

// requireHTTPBaseURL rejects an operator-supplied endpoint that is not an
// absolute http(s) URL with a host. Same shape as the A2A Def check in
// internal/tools/builtin (requireHTTPURL) — kept local rather than imported
// because config must not depend on the tools layer. Catching "localhost:11434"
// (no scheme → url.Parse yields Scheme "localhost", no Host) or a stray
// file:// at load beats a confusing dial error on the first Memory.search.
func requireHTTPBaseURL(field, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("%s %q is not a valid URL: %v", field, raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("%s must be an http or https URL (got %q)", field, raw)
	}
	if u.Host == "" {
		return fmt.Errorf("%s %q has no host", field, raw)
	}
	return nil
}

// orphanAddWarnings returns the non-fatal advisory for a memory scope that can
// reach `add` but has no scheduled consolidator to drain it.
//
// `add` ENQUEUES: it returns "pending" and hands the turns to a background
// consolidation pass. With no such pass configured the queue grows and nothing
// ever becomes durable memory — the agent looks like it is remembering and a
// later `recall` finds nothing. That is a silent, slow failure exactly like the
// F21 ungated-tool traps, so it is a WARNING, never a refusal: `add` still has
// to work (an operator may enable the consolidator later, and the queued rows
// are then drained retroactively).
//
// "Can reach add" is approximated by Memory in tools + a non-empty
// memory_scopes — whether an agent actually calls `add` is a runtime question
// config cannot answer. "Has a consolidator" means some ENABLED scheduled run
// invokes an agent holding the consolidation grant whose own memory_scopes
// cover that scope.
//
// A consolidator schedule that exists but is DISABLED gets its own, softer line.
// The two situations need different advice and the distinction is the common one:
// a consolidation bundle ships staged-off (it spends real tokens on a cadence), so
// "you have no consolidator, add one" would be wrong and confusing for the
// operator who has already selected it. Naming the schedule turns a paragraph of
// setup into one flag flip.
//
// Aggregated per SCOPE rather than per agent: a deployment with ten
// memory-capable agents needs one line, not ten. Pure + deterministically
// ordered so it is unit-testable.
func orphanAddWarnings(agents map[string]AgentDef, schedules map[string]ScheduledRun) []string {
	found := orphanAdds(agents, schedules)
	out := make([]string, 0, len(found))
	for _, f := range found {
		out = append(out, f.Advisory)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// UndrainedMemoryScope is one memory scope that can be enqueued into and is
// drained by nothing, with the advisory that says so.
type UndrainedMemoryScope struct {
	Scope    string
	Advisory string
}

// orphanAdds is orphanAddWarnings with each advisory's scope.
func orphanAdds(agents map[string]AgentDef, schedules map[string]ScheduledRun) []UndrainedMemoryScope {
	hasMemoryTool := func(a AgentDef) bool {
		for _, t := range a.Tools {
			if t == "Memory" {
				return true
			}
		}
		return false
	}

	// Scopes covered by a scheduled consolidator, plus — for the scopes NOT
	// covered — the disabled schedules that would cover them if enabled.
	covered := map[string]bool{}
	stagedOff := map[string][]string{}
	for name, sr := range schedules {
		agent, ok := agents[sr.Agent]
		if !ok {
			continue // substrate-only agent: resolved at runtime, invisible here
		}
		if !agent.MemoryConsolidation || !hasMemoryTool(agent) {
			continue
		}
		for _, scope := range agent.MemoryScopes {
			if sr.Enabled {
				covered[scope] = true
			} else {
				// A disabled schedule drains nothing, so it is NOT coverage — it
				// only changes the advice.
				stagedOff[scope] = append(stagedOff[scope], name)
			}
		}
	}

	// Scopes that can enqueue, with the agents that can reach them.
	enqueuers := map[string][]string{}
	for name, agent := range agents {
		if !hasMemoryTool(agent) || len(agent.MemoryScopes) == 0 {
			continue
		}
		if agent.MemoryConsolidation {
			continue // the consolidator's own scopes are its business
		}
		for _, scope := range agent.MemoryScopes {
			enqueuers[scope] = append(enqueuers[scope], name)
		}
	}

	uncovered := make([]string, 0, len(enqueuers))
	for scope := range enqueuers {
		if !covered[scope] {
			uncovered = append(uncovered, scope)
		}
	}
	sort.Strings(uncovered)

	var out []UndrainedMemoryScope
	for _, scope := range uncovered {
		names := append([]string(nil), enqueuers[scope]...)
		sort.Strings(names)
		if staged := stagedOff[scope]; len(staged) > 0 {
			staged = append([]string(nil), staged...)
			sort.Strings(staged)
			out = append(out, UndrainedMemoryScope{Scope: scope, Advisory: fmt.Sprintf(
				"memory scope %q: %d agent(s) can enqueue with Memory op=add (%s) and a consolidator schedule exists but is disabled — enable %s to drain scope %q. Until then queued items never become durable memory, so a later op=recall finds nothing.",
				scope, len(names), strings.Join(names, ", "), strings.Join(staged, ", "), scope)})
			continue
		}
		out = append(out, UndrainedMemoryScope{Scope: scope, Advisory: fmt.Sprintf(
			"memory scope %q: %d agent(s) can enqueue with Memory op=add (%s) but no enabled scheduled run drains it — queued items never become durable memory, so a later op=recall finds nothing. Add a scheduled run for an agent with memory_consolidation: true covering scope %q (the bundled `memory` preset ships one).",
			scope, len(names), strings.Join(names, ", "), scope)})
	}
	return out
}

// replicaIDPattern duplicates internal/coord.replicaIDPattern. We
// can't import coord here because main.go composes config.Load + the
// coord backplane wiring — config has to validate independently. The
// two patterns must stay in sync; TestReplicaIDPatternsAreInSync in
// internal/coord/replica_store_test.go cross-checks them on a shared
// input corpus so any drift fails CI.
var replicaIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// ValidateReplicaID is the exported config-side validator (mirrors
// coord.ValidateReplicaID with the same accept/reject decisions but
// different error text). Exported so the drift-checking test in the
// coord package can call it without re-implementing the regex.
func ValidateReplicaID(id string) error {
	return validateReplicaID(id)
}

// validateWebUIBundleSource checks LOOMCYCLE_WEBUI_BUNDLE_URL and
// LOOMCYCLE_WEBUI_BUNDLE_SHA256 at load. Only an operator sets them, so a
// mistake is refused here, where the operator sees it, rather than discovered
// as a fallback to the embedded UI after a boot; a failed DOWNLOAD still only
// falls back (internal/webui). With LOOMCYCLE_WEBUI_DIR as well there is no
// obvious winner, so that is refused too rather than given a silent
// precedence. User info is refused because these variables are not handled as
// secrets; a signed URL's query string is accepted and kept out of the logs.
// No error quotes the URL.
func validateWebUIBundleSource(e Env) error {
	const urlVar, shaVar = "LOOMCYCLE_WEBUI_BUNDLE_URL", "LOOMCYCLE_WEBUI_BUNDLE_SHA256"
	if e.WebUIBundleURL == "" && e.WebUIBundleSHA256 == "" {
		return nil
	}
	if e.WebUIBundleURL == "" || e.WebUIBundleSHA256 == "" {
		return fmt.Errorf("%s and %s must be set together", urlVar, shaVar)
	}
	if e.WebUIDir != "" {
		return fmt.Errorf("%s and LOOMCYCLE_WEBUI_DIR are both set; set one of them", urlVar)
	}
	u, err := url.Parse(e.WebUIBundleURL)
	switch {
	case err != nil:
		return fmt.Errorf("%s is not a valid URL", urlVar)
	case u.Scheme != "https":
		return fmt.Errorf("%s must be an https URL", urlVar)
	case u.Host == "":
		return fmt.Errorf("%s has no host", urlVar)
	case u.User != nil:
		return fmt.Errorf("%s must not carry user info; use a signed query string or a public URL", urlVar)
	}
	if len(e.WebUIBundleSHA256) != 64 || strings.Trim(e.WebUIBundleSHA256, "0123456789abcdef") != "" {
		return fmt.Errorf("%s must be the archive's SHA-256 as 64 lowercase hex characters", shaVar)
	}
	return nil
}

func validateReplicaID(id string) error {
	if !replicaIDPattern.MatchString(id) {
		return fmt.Errorf("must match [A-Za-z0-9][A-Za-z0-9_-]{0,63} (got %q)", id)
	}
	return nil
}

// EphemeralVolumesReadOnly is the one value AgentDef.EphemeralVolumes takes.
const EphemeralVolumesReadOnly = "ro"

// ValidateEphemeralVolumes checks an agent's ephemeral_volumes setting: unset,
// or "ro". There is no "rw": the setting only takes access away, and a value
// that asked for it back would read as a grant the runtime does not make.
func ValidateEphemeralVolumes(v string) error {
	if v == "" || v == EphemeralVolumesReadOnly {
		return nil
	}
	return fmt.Errorf("ephemeral_volumes: unknown value %q (the only value is %q; leave it unset for a volume's own mode)", v, EphemeralVolumesReadOnly)
}

// validateAWSSecretAllowlists refuses, while any provider authenticates with
// AWS credentials, an operator env allowlist that would pass loomcycle's own
// AWS secrets to something an agent or a trigger runs (RFC EM §9.3). Without
// an auth provider those names may carry other AWS credentials an operator
// meant to share, so they are left alone.
func validateAWSSecretAllowlists(c *Config) error {
	usesAWS := false
	for _, pc := range c.Providers {
		if pc.Auth != nil {
			usesAWS = true
			break
		}
	}
	if !usesAWS {
		return nil
	}
	lists := []struct {
		env   string
		names []string
	}{
		{"LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST", c.Env.SchedulerEnvAllowlist},
		{"LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST", c.Env.WebhooksEnvAllowlist},
	}
	for _, l := range lists {
		for _, n := range l.names {
			if slices.Contains(awsSecretEnvNames, strings.TrimSpace(n)) {
				return fmt.Errorf("%s names %s, which carries loomcycle's own AWS credentials while a provider uses auth: remove it", l.env, n)
			}
		}
	}
	return nil
}

// gitRemoteWarnings advises on an agent's git_remote (RFC FB), never fatally:
// it reaches nothing on an agent with neither the Git tool nor Workspace
// (whose git workspaces it governs too, RFC GW P11), and a push needs a host
// in LOOMCYCLE_GIT_PUSH_HOSTS, so with that list empty every push is refused
// whatever the agent lists. bundled says an embedded bundle gave the agent
// this git_remote and no operator layer changed it: a default install loads
// without advising on what the operator has not asked for (RFC GW P14, as
// D-P14-18 for a bundle's workspace grant).
func gitRemoteWarnings(name string, a AgentDef, env Env, bundled bool) []string {
	if len(a.GitRemote) == 0 {
		return nil
	}
	var out []string
	if !slices.Contains(a.Tools, "Git") && !slices.Contains(a.Tools, "Workspace") {
		out = append(out, fmt.Sprintf("agent %q: git_remote is set but neither Git nor Workspace is in tools, so it allows nothing", name))
	}
	if slices.Contains(a.GitRemote, "push") && len(env.GitPushHosts) == 0 && !bundled {
		out = append(out, fmt.Sprintf("agent %q: git_remote lists push but LOOMCYCLE_GIT_PUSH_HOSTS is empty, so every push will be refused", name))
	}
	return out
}

// workspaceWarnings advises on an agent's workspace grant (RFC GW), never
// fatally: it reaches nothing on an agent without the Workspace tool, nor
// while the runtime serves no workspaces (mode is workspace.mode, resolved).
func workspaceWarnings(name string, a AgentDef, mode string) []string {
	if !a.Workspace.Grants() {
		return nil
	}
	if !slices.Contains(a.Tools, "Workspace") {
		return []string{fmt.Sprintf("agent %q: workspace is set but Workspace is not in tools, so it allows nothing", name)}
	}
	if mode == WorkspaceModeOff {
		return []string{fmt.Sprintf("agent %q: workspace is granted but workspace.mode is off, so every Workspace call is refused; set workspace.mode to serve workspaces", name)}
	}
	return nil
}

// workspaceEgressWarnings advises on route names an agent's workspace grant
// lists that are no operator route while tenant routes are off: no route can
// ever have that name, so the name reaches nothing. Never fatal: the
// operator may add the route later. With tenant routes on, a tenant may
// write the route, so nothing is said.
func workspaceEgressWarnings(name string, a AgentDef, eg WorkspaceEgressConfig) []string {
	if a.Workspace == nil || eg.TenantRoutes {
		return nil
	}
	var out []string
	for _, r := range a.Workspace.Egress {
		if _, ok := eg.Routes[r]; !ok {
			out = append(out, fmt.Sprintf("agent %q: workspace.egress names %q, which is no route in workspace.egress.routes, and workspace.egress.tenant_routes is off, so it reaches nothing", name, r))
		}
	}
	return out
}

// workspaceLinkWarnings advises on an agent granted workspace.link while
// the operator's workspace.link is off: every declaration it makes is
// refused, so the grant reaches nothing. Never fatal: the operator may turn
// the link on later.
func workspaceLinkWarnings(name string, a AgentDef, link WorkspaceLinkConfig) []string {
	if a.Workspace == nil || !a.Workspace.Link || link.Enabled {
		return nil
	}
	return []string{fmt.Sprintf("agent %q: workspace.link is granted but workspace.link.enabled is off, so every channel declaration is refused; set workspace.link.enabled to let it declare workspace channels", name)}
}

// workspaceAppWarnings advises on an agent granted workspace.app while the
// operator's workspace.app is off: no workspace of its gets the app address,
// so the grant reaches nothing. Never fatal: the operator may turn it on
// later.
//
// It also advises on a grant setting workspace.app.shared while the
// operator's workspace.app.allow_shared is off: its programs are refused on
// a shared surface all the same (RFC IO Q8).
func workspaceAppWarnings(name string, a AgentDef, app WorkspaceAppConfig) []string {
	if a.Workspace == nil || a.Workspace.App == nil {
		return nil
	}
	if !app.Enabled {
		return []string{fmt.Sprintf("agent %q: workspace.app is granted but workspace.app.enabled is off, so no program of its workspaces can call loomcycle; set workspace.app.enabled to offer it", name)}
	}
	if a.Workspace.App.Shared && !app.AllowShared {
		return []string{fmt.Sprintf("agent %q: workspace.app.shared is set but workspace.app.allow_shared is off, so its programs are still refused while a surface on their workspace is shared with other people; set workspace.app.allow_shared to allow it", name)}
	}
	return nil
}

// workspaceSurfaceWarnings advises on an agent granted workspace.surface
// that cannot open a surface: the operator's workspace.surface is off, or
// the grant lacks what opening one also does (declare the surface's
// channels, expose its page, open the workspace). The runtime serves the
// page itself, so no command runs: exec is not needed. Never fatal: the
// operator may complete either later.
func workspaceSurfaceWarnings(name string, a AgentDef, ws WorkspaceConfig) []string {
	w := a.Workspace
	if w != nil && w.SurfaceShare && !w.Surface {
		return []string{fmt.Sprintf("agent %q: workspace.surface_share is granted without workspace.surface, so it has no surface to share; grant surface too, or drop surface_share", name)}
	}
	if w != nil && w.SurfacePersist && (!w.Surface || !w.Durable) {
		return []string{fmt.Sprintf("agent %q: workspace.surface_persist is granted without workspace.surface and workspace.durable, so it has no surface to keep; grant both, or drop surface_persist", name)}
	}
	var out []string
	if w != nil && w.SurfaceJoin && !ws.Surface.Sharing.Enabled {
		out = append(out, fmt.Sprintf("agent %q: workspace.surface_join is granted but workspace.surface.sharing.enabled is off, so it can join no surface; set workspace.surface.sharing.enabled to let it act on surfaces shared with its user", name))
	}
	if w != nil && w.SurfaceJoin && !slices.Contains(a.Tools, "Surface") {
		out = append(out, fmt.Sprintf("agent %q: workspace.surface_join is granted but Surface is not in tools, so it can join no surface; add Surface to its tools, or drop surface_join", name))
	}
	if w == nil || !w.Surface {
		return out
	}
	if w.SurfaceShare && !ws.Surface.Sharing.Enabled {
		out = append(out, fmt.Sprintf("agent %q: workspace.surface_share is granted but workspace.surface.sharing.enabled is off, so every share it makes is refused; set workspace.surface.sharing.enabled to let its surfaces have members", name))
	}
	if w.SurfacePersist && !ws.Surface.Persist.Enabled {
		out = append(out, fmt.Sprintf("agent %q: workspace.surface_persist is granted but workspace.surface.persist.enabled is off, so every surface it keeps is refused; set workspace.surface.persist.enabled to let its surfaces outlive its runs", name))
	}
	if !ws.Surface.Enabled {
		out = append(out, fmt.Sprintf("agent %q: workspace.surface is granted but workspace.surface.enabled is off, so every surface it opens is refused; set workspace.surface.enabled (with workspace.link and workspace.expose) to let it open FluidUI surfaces", name))
	}
	var missing []string
	for _, g := range []struct {
		name string
		ok   bool
	}{{"open", w.Open}, {"link", w.Link}, {"expose", w.Expose}} {
		if !g.ok {
			missing = append(missing, g.name)
		}
	}
	if len(missing) > 0 {
		out = append(out, fmt.Sprintf("agent %q: workspace.surface is granted without %s, which opening a surface also needs (it opens a workspace, declares the surface's channels and exposes its page), so it can open none; grant them too", name, strings.Join(missing, ", ")))
	}
	return out
}

// workspaceFromDiscovered converts a Markdown agent's workspace grant (the
// agents package cannot import config, so it keeps its own copy of the shape).
func workspaceFromDiscovered(w *agents.AgentWorkspace) *AgentWorkspace {
	if w == nil {
		return nil
	}
	return &AgentWorkspace{Ops: append([]string(nil), w.Ops...), Open: w.Open, Share: w.Share, Expose: w.Expose, Connect: w.Connect, Durable: w.Durable, Templates: w.Templates,
		Roots: w.Roots, Link: w.Link, Surface: w.Surface, SurfaceShare: w.SurfaceShare, SurfacePersist: w.SurfacePersist, SurfaceJoin: w.SurfaceJoin, Egress: append([]string(nil), w.Egress...), Engine: w.Engine, Toolchains: append([]string(nil), w.Toolchains...),
		FeedTools: append([]string(nil), w.FeedTools...), App: appFromDiscovered(w.App)}
}

// appFromDiscovered converts a Markdown agent's workspace.app grant.
func appFromDiscovered(a *agents.AgentWorkspaceApp) *AgentWorkspaceApp {
	if a == nil {
		return nil
	}
	out := &AgentWorkspaceApp{Scopes: append([]string(nil), a.Scopes...), RatePerS: a.RatePerS, Shared: a.Shared}
	if a.Tools != nil {
		out.Tools = make(map[string][]string, len(a.Tools))
		for tool, names := range a.Tools {
			out.Tools[tool] = append([]string(nil), names...)
		}
	}
	if b := a.ModelBudget; b != nil {
		out.ModelBudget = &AppModelBudget{Tokens: b.Tokens, USD: b.USD}
	}
	return out
}

// NetPolicy is the operator's private-address policy (netguard.Policy), the
// one every private-host exemption is checked against.
// DefaultToolUserAgent is the User-Agent the outbound tools send when neither
// the call nor the operator names one: the binary and its version, so a site
// owner can tell the fetches apart from a bare Go client (which many sites
// refuse) and find the project. It names no operator, host or tenant.
func DefaultToolUserAgent(version string) string {
	name := "loomcycle"
	if version != "" {
		name += "/" + version
	}
	return name + " (+https://github.com/denn-gubsky/loomcycle)"
}

// ToolUserAgent is the User-Agent the outbound tools send: the operator's
// LOOMCYCLE_HTTP_USER_AGENT whole, else DefaultToolUserAgent(version).
func (e Env) ToolUserAgent(version string) string {
	if e.HTTPUserAgent != "" {
		return e.HTTPUserAgent
	}
	return DefaultToolUserAgent(version)
}

func (e Env) NetPolicy() netguard.Policy {
	return netguard.Policy{Mode: e.HTTPPrivateHostAllowlistMode}
}

// CredentialCleartextPolicy is the private-host allowlist as it admits a
// restricted credential over plain http (RFC IG): the same list and mode, no
// second one.
func (e Env) CredentialCleartextPolicy() credential.CleartextPolicy {
	return credential.CleartextPolicy{
		Allowlist: e.HTTPPrivateHostAllowlist,
		CIDROnly:  e.NetPolicy().CIDROnly(),
	}
}
