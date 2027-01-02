package config

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
)

func TestLoadExample(t *testing.T) {
	examplePath := filepath.Join("..", "..", "loomcycle.example.yaml")
	if _, err := os.Stat(examplePath); err != nil {
		t.Skip("example yaml not found")
	}

	t.Setenv("OPENAI_API_KEY", "sk-test")
	cfg, err := Load(examplePath)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Defaults.Provider != "anthropic" {
		t.Errorf("defaults.provider = %q", cfg.Defaults.Provider)
	}
	if cfg.Concurrency.MaxConcurrentRuns != 8 {
		t.Errorf("concurrency.max_concurrent_runs = %d", cfg.Concurrency.MaxConcurrentRuns)
	}
	if cfg.Env.OpenAIAPIKey != "sk-test" {
		t.Errorf("env not loaded: %q", cfg.Env.OpenAIAPIKey)
	}

	provider, model, _, err := cfg.ResolveAgentModel("default")
	if err != nil {
		t.Fatalf("ResolveAgentModel: %v", err)
	}
	// Example's `default` agent uses `model: smart`, which resolves
	// via the models alias to anthropic/claude-sonnet-5-5. If you
	// change the example's smart alias, update this assertion.
	if provider != "anthropic" || model != "claude-sonnet-5-5" {
		t.Errorf("resolved (%s, %s)", provider, model)
	}
}

func TestValidate_RefusesAnHTTPMCPServerWithNoURL(t *testing.T) {
	refuseYAML(t, yamlDefaults+"mcp_servers: { bad: { transport: http } }\n", "mcp_servers.bad: http transport requires url")
}

// RFC CD Part C (push).
func TestValidate_ChangeSubscriptions(t *testing.T) {
	for _, c := range []struct{ name, yaml, want string }{
		{"every field", `s1: { callback_url: "https://example.com/hook", secret_env: LOOMCYCLE_SUB_SECRET, scope: user, kinds: [memory, document.chunk.updated] }`, ""},
		{"no callback_url", `s1: { secret_env: LOOMCYCLE_SUB_SECRET }`, "callback_url is required"},
		{"a callback that is not http(s)", `s1: { callback_url: "ftp://example.com" }`, "must be an http(s) URL"},
		{"a secret_env off the allowlist", `s1: { callback_url: "https://example.com", secret_env: SOME_RANDOM_SECRET }`, `secret_env "SOME_RANDOM_SECRET" is not an allowed`},
		{"an unknown scope", `s1: { callback_url: "https://example.com", scope: cluster }`, `scope "cluster" must be`},
		{"an unknown kind", `s1: { callback_url: "https://example.com", kinds: [bogus] }`, `unknown kind "bogus"`},
		{"a disabled one is not checked", `s1: { disabled: true }`, ""},
		// RFC IC P4: the runtime's own cursors share the table under this prefix.
		{"a reserved name, even disabled", `"loomcycle:document_sync_push": { disabled: true }`, `"loomcycle:" is reserved`},
	} {
		t.Run(c.name, func(t *testing.T) {
			checkYAML(t, yamlDefaults+"change_subscriptions:\n  "+c.yaml+"\n", c.want)
		})
	}
}

// checkYAML wants src to load when want is empty, and otherwise to be refused
// with an error that says want.
func checkYAML(t *testing.T, src, want string) {
	t.Helper()
	if want == "" {
		mustLoadYAML(t, src)
		return
	}
	refuseYAML(t, src, want)
}

// RFC CE (remote documents) and RFC IC (its other kinds).
func TestValidate_DocumentSources(t *testing.T) {
	const git = `base_url: "https://git.example.com/acme/docs.git"`
	for _, c := range []struct{ name, source, want string }{
		{"a peer", `config: { base_url: "https://peer.example.com" }`, ""},
		{"a peer, named by its kind", `kind: loomcycle, config: { base_url: "https://peer.example.com" }`, ""},
		{"a key per tenant", `config: { base_url: "https://peer.example.com", api_key_env: LOOMCYCLE_PEERA_KEY }, tenancy_strategy: { kind: key_per_tenant, env_pattern: "LOOMCYCLE_PEERA_{tenant_id}_KEY" }`, ""},
		{"no base_url", `config: {}`, "config.base_url is required"},
		{"a base_url that is not http(s)", `config: { base_url: "ftp://peer" }`, "must be an http(s) URL with a host"},
		{"a base_url with no host", `config: { base_url: "http:///v1" }`, "must be an http(s) URL with a host"},
		{"an infrastructure secret as the key", `config: { base_url: "https://peer", api_key_env: LOOMCYCLE_AUTH_TOKEN }`, `"LOOMCYCLE_AUTH_TOKEN" is not an allowed credential`},
		{"a key off the allowlist", `config: { base_url: "https://peer", api_key_env: RANDOM_SECRET }`, `"RANDOM_SECRET" is not an allowed credential`},
		{"an unknown tenancy", `config: { base_url: "https://peer" }, tenancy_strategy: { kind: shared_key }`, `tenancy_strategy.kind "shared_key"`},
		{"a key per tenant that names no tenant", `config: { base_url: "https://peer" }, tenancy_strategy: { kind: key_per_tenant, env_pattern: "LOOMCYCLE_PEER_KEY" }`, "must contain {tenant_id}"},
		{"an unknown kind", `kind: ftp, config: { base_url: "https://peer.example.com" }`, `kind "ftp" must be`},
		// RFC IC 3.5: a git source is a repository's https URL and a $cred: / $ghapp: credential.
		{"git with a stored credential", `kind: git, config: { ` + git + `, api_key_env: "$cred:forge", allow_default_branch: true }`, ""},
		{"git with a GitHub App", `kind: git, config: { ` + git + `, api_key_env: "$ghapp:app" }`, ""},
		{"git with no credential", `kind: git, config: { ` + git + ` }`, ""},
		{"git over http", `kind: git, config: { base_url: "http://git.example.com/acme/docs.git" }`, "must be the repository's https URL"},
		{"git with no repository path", `kind: git, config: { base_url: "https://git.example.com" }`, "must be the repository's https URL"},
		{"git with an env-var credential", `kind: git, config: { ` + git + `, api_key_env: LOOMCYCLE_GIT_KEY }`, "must be a $cred:<name> or $ghapp:<name>"},
		{"git with a tenancy strategy", `kind: git, config: { ` + git + ` }, tenancy_strategy: { kind: key_per_tenant }`, "tenancy_strategy is not used by a git source"},
		{"git with trust", `kind: git, trust: asserted, config: { ` + git + ` }`, "trust is for a peer"},
		{"allow_default_branch on a peer", `config: { base_url: "https://peer.example.com", allow_default_branch: true }`, "allow_default_branch is for a git source"},
		// RFC IC 3.6: these name the mounted MCP server they sync through, and nothing else.
		{"skybits", `kind: skybits, config: { mcp_server: skybits }`, ""},
		{"skybits with no server", `kind: skybits`, `config.mcp_server "" must name`},
		{"skybits with a base_url", `kind: skybits, config: { mcp_server: skybits, base_url: "https://peer.example.com" }`, "base_url is not used by a skybits source"},
		{"skybits with a credential", `kind: skybits, config: { mcp_server: skybits, api_key_env: "$cred:sb" }`, "api_key_env is not used by a skybits source"},
		{"skybits with __ in the server's name", `kind: skybits, config: { mcp_server: a__b }`, `config.mcp_server "a__b" must name`},
		{"mcp_server on a peer", `config: { base_url: "https://peer.example.com", mcp_server: skybits }`, "mcp_server is for a skybits or google_docs source"},
		{"google_docs", `kind: google_docs, config: { mcp_server: gdocs }`, ""},
		{"google_docs with no server", `kind: google_docs`, `config.mcp_server "" must name`},
		{"google_docs with a base_url", `kind: google_docs, config: { mcp_server: gdocs, base_url: "https://peer.example.com" }`, "base_url is not used by a google_docs source"},
		{"google_docs with a credential", `kind: google_docs, config: { mcp_server: gdocs, api_key_env: "$cred:gd" }`, "api_key_env is not used by a google_docs source"},
	} {
		t.Run(c.name, func(t *testing.T) {
			checkYAML(t, yamlDefaults+"document_sources: { s: { "+c.source+" } }\n", c.want)
		})
	}
}

func TestValidate_Channels(t *testing.T) {
	for _, c := range []struct{ name, yaml, want string }{
		{"a period with no system publisher", "oops: { scope: global, period: 1m }", "period is only valid"},
		{"a system publisher with no period", "_system/custom: { scope: global, publisher: system }", "requires a `period:`"},
		// Event-driven: the runtime publishes them when something happens.
		{"runtime-state needs no period", "_system/runtime-state: { scope: global, publisher: system }", ""},
		{"documents/released needs no period (RFC IB)", "documents/released: { scope: tenant, publisher: system, semantic: queue }", ""},
		{"an unknown publisher", "bad: { scope: global, publisher: external }", "unknown publisher"},
		{"an unknown scope", "memory/subjects: { scope: galaxy, semantic: queue }", "unknown scope"},
	} {
		t.Run(c.name, func(t *testing.T) {
			checkYAML(t, yamlDefaults+"channels: { "+c.yaml+" }\n", c.want)
		})
	}
}

func TestLoad_ChannelFields(t *testing.T) {
	ch := mustLoadYAML(t, yamlDefaults+`channels:
  _system/heartbeat-1m: { scope: global, publisher: system, period: 1m }
  memory/subjects: { scope: tenant, semantic: queue, description: "subjects that changed" }
`).Channels
	if d, err := ch["_system/heartbeat-1m"].PeriodDuration(); err != nil || d != time.Minute || ch["_system/heartbeat-1m"].Publisher != "system" {
		t.Errorf("heartbeat = %+v, period %v (%v); want publisher system every minute", ch["_system/heartbeat-1m"], d, err)
	}
	if c := ch["memory/subjects"]; c.Scope != "tenant" || c.Description != "subjects that changed" {
		t.Errorf("memory/subjects = %+v, want scope tenant and its description", c)
	}
}

// system_prompt_file is read at load. A relative path is under the config
// file's directory, so "prompts/qa.md" works from any working directory.
func TestLoad_SystemPromptFile(t *testing.T) {
	elsewhere := filepath.Join(t.TempDir(), "prompt.md")
	if err := os.WriteFile(elsewhere, []byte("You are QA."), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, fields, want string }{
		{"relative to the config file", "system_prompt_file: prompts/qa.md", ""},
		{"absolute", "system_prompt_file: " + elsewhere, ""},
		{"beside an inline prompt", "system_prompt: inline, system_prompt_file: prompts/qa.md", "mutually exclusive"},
		{"missing", "system_prompt_file: nope.md", "read system_prompt_file"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := loadDir(t, map[string]string{
				"prompts/qa.md": "You are QA.",
				"c.yaml":        yamlDefaults + "agents: { qa: { model: claude-sonnet-4-6, " + c.fields + " } }\n",
			})
			if c.want != "" {
				wantError(t, err, `agent "qa"`, c.want)
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Agents["qa"].SystemPrompt; got != "You are QA." {
				t.Errorf("SystemPrompt = %q, want the file's", got)
			}
		})
	}
}

// loadDir writes files under a fresh directory and loads its c.yaml.
func loadDir(t *testing.T, files map[string]string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	tree := map[string]string{}
	for name, body := range files {
		tree[filepath.Join(dir, name)] = body
	}
	writeTree(t, tree)
	return Load(filepath.Join(dir, "c.yaml"))
}

// An agent field whose value means nothing stops the load, naming the agent's
// mistake. Dropped in silence, a mistyped scope would leave an agent whose
// every call is denied at run time.
func TestLoad_RefusesAnAgentFieldWithABadValue(t *testing.T) {
	for _, c := range []struct {
		name, fields string
		wants        []string
	}{
		// `skills:` is a pattern allowlist; config load checks the patterns only.
		{"a skills pattern that escapes", `skills: ["doc/../escape"]`, []string{"skills"}},
		// RFC BE closed set: self, user, tenant, global, and the old alias "any".
		{"an unknown history scope", "history_scope: [nonsense]", []string{`history_scope[0]: unknown scope "nonsense"`}},
		// Values of v0.8.7 that were never implemented.
		{"the retired history scope siblings", "history_scope: [siblings]", []string{`unknown scope "siblings"`}},
		{"the retired history scope descendants", "history_scope: [descendants]", []string{`unknown scope "descendants"`}},
		{"the retired history scope named:", `history_scope: ["named:friend"]`, []string{`unknown scope "named:friend"`}},
		{"an unknown SQL scope", "sql_scopes: [bogus]", []string{"sql_scopes", "bogus"}},
		{"a negative retry count", "retry_attempts: -1", []string{"retry_attempts"}},
		// RFC BA removed the field: ignoring it would drop the authoring gate the
		// operator meant, so the refusal points at what replaced it.
		{"the removed skill_def_scopes", "skill_def_scopes: [any]", []string{"skill_def_scopes", "skills:"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+"agents: { bad: { model: claude-sonnet-4-6, "+c.fields+" } }\n", append(c.wants, `"bad"`)...)
		})
	}
}

// The message lists what the loader accepts, from the set it checks against. It
// read "agent, user" after `tenant` became valid, so an operator who mistyped
// one scope was told a list that left out a scope they could have used.
func TestLoad_RefusesAnUnknownMemoryScopeListingEveryAcceptedOne(t *testing.T) {
	wants := []string{`unknown scope "session"`}
	for scope := range validMemoryScopes {
		wants = append(wants, scope)
	}
	refuseYAML(t, yamlDefaults+"agents: { bad: { model: claude-sonnet-4-6, memory_scopes: [agent, session] } }\n", wants...)
}

func TestLoad_KeepsTheAgentFieldsItAccepts(t *testing.T) {
	agents := mustLoadYAML(t, yamlDefaults+`agents:
  scoped:
    model: claude-sonnet-4-6
    memory_scopes: [agent, user, tenant]
    memory_quota_bytes: 5000000
    sql_scopes: [agent, run, tenant]
    sql_quota_bytes: 1048576
    history_scope: [self, user, tenant, global, any]
    retry_attempts: 5
  cautious: { model: claude-sonnet-4-6, retry_attempts: 0 }
  plain: { model: claude-sonnet-4-6 }
`).Agents
	a := agents["scoped"]
	for field, c := range map[string]struct{ got, want []string }{
		"memory_scopes": {a.MemoryScopes, []string{"agent", "user", "tenant"}},
		"sql_scopes":    {a.SqlScopes, []string{"agent", "run", "tenant"}},
		"history_scope": {a.HistoryScope, []string{"self", "user", "tenant", "global", "any"}},
	} {
		if !slices.Equal(c.got, c.want) {
			t.Errorf("%s = %v, want %v", field, c.got, c.want)
		}
	}
	if a.MemoryQuotaBytes != 5_000_000 || a.SqlQuotaBytes != 1_048_576 {
		t.Errorf("quotas = %d and %d, want 5000000 and 1048576", a.MemoryQuotaBytes, a.SqlQuotaBytes)
	}
	// "No retries" (0) and "the tier's default" (absent) are different answers.
	if r := a.RetryAttempts; r == nil || *r != 5 {
		t.Errorf("retry_attempts: 5 = %v", r)
	}
	if r := agents["cautious"].RetryAttempts; r == nil || *r != 0 {
		t.Errorf("retry_attempts: 0 = %v, want an explicit 0", r)
	}
	if r := agents["plain"].RetryAttempts; r != nil {
		t.Errorf("no retry_attempts = %d, want nil", *r)
	}
}

func TestLoad_AgentMemoryBackend(t *testing.T) {
	const declared = "memory_backends: { team-store: { kind: inprocess } }\n"
	for _, c := range []struct{ name, backends, backend, want string }{
		{"a declared one", declared, "team-store", ""},
		{"a typo of a declared one", declared, "tema-store", "tema-store"},
		{"the built-in, which needs no declaration", declared, "inprocess", ""},
		// It may be a MemoryBackendDef created later; the Memory tool falls back.
		{"any name when none is declared", "", "created-at-runtime", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			src := yamlDefaults + c.backends + "agents: { a: { model: claude-sonnet-4-6, tools: [Memory], memory_scopes: [agent], memory_backend: " + c.backend + " } }\n"
			if c.want != "" {
				refuseYAML(t, src, c.want)
				return
			}
			if got := mustLoadYAML(t, src).Agents["a"].MemoryBackend; got != c.backend {
				t.Errorf("MemoryBackend = %q, want %q", got, c.backend)
			}
		})
	}
}

// A static backend does not pass the MemoryBackendDef tool's validator. With
// no {tenant_id} in the prefix every tenant would share one keyspace.
func TestLoad_RefusesASharedMemoryKeyPrefixWithNoTenant(t *testing.T) {
	refuseYAML(t, yamlDefaults+`memory_backends:
  shared:
    kind: inprocess
    config: { base_url: "https://m.example.com", api_key_env: LOOMCYCLE_M_KEY }
    tenancy_strategy: { kind: shared_key_with_prefix }
`, "{tenant_id}")
}

func TestValidate_UserTiers(t *testing.T) {
	for _, c := range []struct{ name, yaml, want string }{
		// Clients of v0.7 send no user_tier.
		{"no default", "free: { provider_priority: [gemini, ollama] }", `"default"`},
		// Else the run fails later, with "no candidates available".
		{"a mistyped provider", "default: { provider_priority: [anthropic] }, bad: { provider_priority: [anthopic] }", "anthopic"},
		{"a negative fallback count", "default: { provider_priority: [anthropic], max_fallback_attempts: -1 }", "max_fallback_attempts"},
	} {
		t.Run(c.name, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+"user_tiers: { "+c.yaml+" }\n", c.want)
		})
	}
}

func TestLoad_UserTiers(t *testing.T) {
	got := mustLoadYAML(t, yamlDefaults+`user_tiers:
  default:
    provider_priority: [anthropic, deepseek]
    tiers: { middle: [{ provider: anthropic, model: claude-sonnet-4-6 }] }
    fallback_on_error: true
    max_fallback_attempts: 3
  free: { provider_priority: [gemini, ollama], fallback_on_error: false }
`).UserTiers
	want := map[string]UserTier{
		"default": {
			ProviderPriority:    []string{"anthropic", "deepseek"},
			Tiers:               map[string][]TierCandidate{"middle": {{Provider: "anthropic", Model: "claude-sonnet-4-6"}}},
			FallbackOnError:     true,
			MaxFallbackAttempts: 3,
		},
		"free": {ProviderPriority: []string{"gemini", "ollama"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("user_tiers = %+v, want %+v", got, want)
	}
	if got := mustLoadYAML(t, yamlDefaults).UserTiers; len(got) != 0 {
		t.Errorf("no block: user_tiers = %v, want none", got)
	}
}

func TestLoad_MemoryEmbedder(t *testing.T) {
	got := mustLoadYAML(t, yamlDefaults+"memory: { embedder: { provider: openai, model: text-embedding-3-large, timeout_ms: 60000, batch_size: 50 } }\n").Memory.Embedder
	if got.Provider != "openai" || got.Model != "text-embedding-3-large" || got.TimeoutMs != 60000 || got.BatchSize != 50 {
		t.Errorf("embedder = %+v", got)
	}
	if got := mustLoadYAML(t, yamlDefaults).Memory.Embedder.Provider; got != "" {
		t.Errorf("no block: provider = %q, want none", got)
	}
	for _, c := range []struct {
		name, yaml string
		wants      []string
	}{
		{"an unknown provider, listing the known ones", "provider: cohere, model: embed-v3", []string{"cohere", "openai", "gemini"}},
		{"no model", "provider: openai", []string{"model is required"}},
		{"no provider", "model: text-embedding-3-large", []string{"provider is required"}},
		{"a negative timeout", "provider: openai, model: text-embedding-3-large, timeout_ms: -1", []string{"timeout_ms"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			refuseYAML(t, yamlDefaults+"memory: { embedder: { "+c.yaml+" } }\n", c.wants...)
		})
	}
}

// Rows seeded from the yaml keep the type each value was written in.
func TestLoad_MemoryEntries(t *testing.T) {
	got := mustLoadYAML(t, yamlDefaults+`memory:
  embedder: { provider: openai, model: text-embedding-3-small }
  entries:
    - { scope: global, scope_id: "", key: company-policy, value: "Respect rate limits." }
    - { scope: agent, scope_id: researcher, key: default-format, value: { format: json, version: 1 }, embed: true }
    - { scope: user, scope_id: alice, key: tier, value: 42 }
`).Memory.Entries
	want := []MemoryEntryDecl{
		{Scope: "global", Key: "company-policy", Value: "Respect rate limits."},
		{Scope: "agent", ScopeID: "researcher", Key: "default-format", Value: map[string]any{"format": "json", "version": 1}, Embed: true},
		{Scope: "user", ScopeID: "alice", Key: "tier", Value: 42},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("entries = %+v, want %+v", got, want)
	}
}

// RFC AF: a permit is a (tenant, owner) pair. The list the yaml gives, fed to
// the registry as the runtime feeds it, grants each pair and no other.
func TestLoad_HostWidenPermitsReachTheRegistry(t *testing.T) {
	owners := mustLoadYAML(t, yamlDefaults+"hooks: { permit_host_widen: { owners: [\"acme:scraper\", \"beta:search-web\"] } }\n").Hooks.PermitHostWiden.Owners
	r := hooks.NewPermits(owners)
	for _, c := range []struct {
		tenant, owner string
		want          bool
	}{
		{"acme", "scraper", true},
		{"beta", "search-web", true},
		{"", "search-web", false}, // the shared tenant inherits no tenant's grant
		{"acme", "search-web", false},
	} {
		if got := r.Has(c.tenant, c.owner); got != c.want {
			t.Errorf("Has(%q, %q) = %v, want %v", c.tenant, c.owner, got, c.want)
		}
	}
}

// TestAgentGateWarnings pins the F21 "tool present but capability gate unset"
// advisories: each named tool default-denies when its gate is empty.
func TestAgentGateWarnings(t *testing.T) {
	cases := []struct {
		name  string
		agent AgentDef
		want  []string // expected substrings, in order (nil = no warnings)
	}{
		{"memory no scopes", AgentDef{Tools: []string{"Read", "Memory"}}, []string{"memory_scopes is empty"}},
		{"memory with scopes", AgentDef{Tools: []string{"Memory"}, MemoryScopes: []string{"user"}}, nil},
		{"memory tool absent", AgentDef{Tools: []string{"Read"}}, nil},
		{"eval no scopes", AgentDef{Tools: []string{"Evaluation"}}, []string{"evaluation_scopes is empty"}},
		{"channel no acl", AgentDef{Tools: []string{"Channel"}}, []string{"channels.publish and channels.subscribe are both empty"}},
		{"channel publish-only is fine", AgentDef{Tools: []string{"Channel"}, Channels: AgentChannelACL{Publish: []string{"x"}}}, nil},
		// listen is one of the Channel tool's ops, so a listen list alone is a grant.
		{"channel listen-only is fine", AgentDef{Tools: []string{"Channel"}, Channels: AgentChannelACL{Listen: []string{"x"}}}, nil},
		// Listing the Interruption tool now auto-enables it → no warning either way.
		{"interruption tool present, no flag", AgentDef{Tools: []string{"Interruption"}}, nil},
		{"interruption enabled", AgentDef{Tools: []string{"Interruption"}, Interruption: AgentInterruptionACL{Enabled: true}}, nil},
		{"multiple gates, deterministic order", AgentDef{Tools: []string{"Memory", "Evaluation"}}, []string{"memory_scopes is empty", "evaluation_scopes is empty"}},
		// def-authoring tools: listed without their *_def_scopes → silent default-deny.
		{"agentdef no scope", AgentDef{Tools: []string{"AgentDef"}}, []string{"agent_def_scopes is empty"}},
		{"agentdef with scope", AgentDef{Tools: []string{"AgentDef"}, AgentDefScopes: []string{"any"}}, nil},
		// Operator-surface tools: no run is given them, so listing one is inert
		// whatever its scope says, and the advice is to drop it.
		{"scheduledef no scope", AgentDef{Tools: []string{"ScheduleDef"}}, []string{"ScheduleDef is not available to agents"}},
		{"scheduledef with scope", AgentDef{Tools: []string{"ScheduleDef"}, ScheduleDefScopes: []string{"any"}}, []string{"ScheduleDef is not available to agents"}},
		{"a2a server-card def no scope", AgentDef{Tools: []string{"A2AServerCardDef"}}, []string{"A2AServerCardDef is not available to agents"}},
		{"a2a agent def with scope", AgentDef{Tools: []string{"A2AAgentDef"}, A2AAgentDefScopes: []string{"any"}}, []string{"A2AAgentDef is not available to agents"}},
		{"volumedef no scope", AgentDef{Tools: []string{"VolumeDef"}}, []string{"volume_def_scopes is empty"}},
		{"volumedef with scope", AgentDef{Tools: []string{"VolumeDef"}, VolumeDefScopes: []string{"named:work"}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := agentGateWarnings("a", tc.agent)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d warnings %v, want %d (%v)", len(got), got, len(tc.want), tc.want)
			}
			for i, sub := range tc.want {
				if !strings.Contains(got[i], sub) {
					t.Errorf("warning[%d]=%q does not contain %q", i, got[i], sub)
				}
			}
		})
	}
}

// What the gate check says reaches the load's warnings, which the boot prints.
func TestLoad_WarnsAboutAToolWhoseGateIsUnset(t *testing.T) {
	cfg := mustLoadYAML(t, yamlDefaults+"agents: { porous: { model: claude-sonnet-4-6, tools: [Read, Memory] } }\n")
	if !warned(cfg, `"porous"`, "memory_scopes is empty") {
		t.Errorf("no memory_scopes warning for the agent; warnings = %q", cfg.Warnings)
	}
}

// TestSqlMemConfigWarnings_FlagsDisabledSubsystem confirms the boot warning
// fires when sql_scopes is set + Memory is allowed but the subsystem is off.
func TestSqlMemConfigWarnings_FlagsDisabledSubsystem(t *testing.T) {
	a := AgentDef{Tools: []string{"Memory"}, SqlScopes: []string{"agent"}}
	if w := sqlMemConfigWarnings("x", a, false); len(w) != 1 {
		t.Fatalf("expected 1 warning when subsystem disabled, got %v", w)
	}
	if w := sqlMemConfigWarnings("x", a, true); len(w) != 0 {
		t.Fatalf("expected 0 warnings when subsystem enabled, got %v", w)
	}
	// No Memory in tools → no warning even if sql_scopes set.
	b := AgentDef{SqlScopes: []string{"agent"}}
	if w := sqlMemConfigWarnings("x", b, false); len(w) != 0 {
		t.Fatalf("expected 0 warnings without Memory tool, got %v", w)
	}
}

// F24: a static webhook with a mismatched delivery target can never fire, so
// validateStaticWebhook rejects it at config-load.
func TestValidateStaticWebhook(t *testing.T) {
	cases := []struct {
		name    string
		wh      Webhook
		wantErr string // substring; "" = no error
	}{
		{"spawn ok", Webhook{Delivery: "spawn", Agent: "a"}, ""},
		{"empty delivery is spawn, ok", Webhook{Agent: "a"}, ""},
		{"spawn without agent", Webhook{Delivery: "spawn"}, "requires `agent`"},
		{"spawn with channel", Webhook{Delivery: "spawn", Agent: "a", Channel: "c"}, "forbids `channel`"},
		{"channel ok", Webhook{Delivery: "channel", Channel: "c"}, ""},
		{"channel without channel", Webhook{Delivery: "channel"}, "requires `channel`"},
		{"channel with agent", Webhook{Delivery: "channel", Channel: "c", Agent: "a"}, "forbids `agent`"},
		{"unknown delivery", Webhook{Delivery: "carrier-pigeon", Agent: "a"}, "unknown delivery"},
		{"auth none ok", Webhook{Delivery: "spawn", Agent: "a", Auth: WebhookAuth{Kind: "none"}}, ""},
		{"unknown auth.kind", Webhook{Delivery: "spawn", Agent: "a", Auth: WebhookAuth{Kind: "magic"}}, "unknown auth.kind"},
		{"stored secret ok", Webhook{Agent: "a", Auth: WebhookAuth{Secret: "$cred:hook", PreviousSecret: "$cred:hook-old"}}, ""},
		{"literal secret", Webhook{Agent: "a", Auth: WebhookAuth{Secret: "plain-value"}}, "auth.secret takes only a stored credential"},
		{"secret beside env", Webhook{Agent: "a", Auth: WebhookAuth{Secret: "$cred:hook", SigningSecretEnv: "LOOMCYCLE_S"}}, "one of the two forms"},
		{"previous alone", Webhook{Agent: "a", Auth: WebhookAuth{SigningSecretEnv: "LOOMCYCLE_S", PreviousSecret: "$cred:old"}}, "set auth.secret with it"},
		{"github push", Webhook{Agent: "a", Provider: "github", Events: []string{"push"}}, ""},
		{"unknown provider", Webhook{Agent: "a", Provider: "bitbucket"}, `provider "bitbucket" is not one`},
		{"event without a shape", Webhook{Agent: "a", Provider: "github", Events: []string{"star"}}, "has no shape"},
		{"events without a header", Webhook{Agent: "a", Events: []string{"x"}, EventShapes: map[string][]string{"x": {"$.a"}}}, "set event_header, or a provider"},
		{"a filter", Webhook{Agent: "a", Filters: []WebhookFilter{{Path: "$.ref", Op: "glob", Value: "refs/heads/*"}}}, ""},
		{"a filter with a bad op", Webhook{Agent: "a", Filters: []WebhookFilter{{Path: "$.ref", Op: "regex", Value: "x"}}}, `filters[0]: op "regex"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateStaticWebhook("wh", tc.wh)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("want no error, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("err = %v, want contains %q", err, tc.wantErr)
			}
		})
	}
}

// The check is wired into the load (F24).
func TestLoad_RefusesAWebhookThatCanNeverFire(t *testing.T) {
	refuseYAML(t, yamlDefaults+"webhooks: { broken: { enabled: true, delivery: spawn } }\n", "requires `agent`")
}

// RFC Z: a mistyped plugin name must not silently drop a transform such as
// redaction.
func TestValidate_ContextPlugins(t *testing.T) {
	for _, c := range []struct{ plugin, want string }{
		{"redact", ""},
		{"redcat", "unknown plugin"},
		{`""`, "name is required"},
	} {
		t.Run(c.plugin, func(t *testing.T) {
			checkYAML(t, yamlDefaults+"context_plugins: [{ name: "+c.plugin+" }]\n", c.want)
		})
	}
}

// Both lists of private hosts the operator vouches for take names and CIDR
// ranges. A malformed range fails the load instead of never matching at dial
// time. Mode cidr_only refuses names in either list, and stops the operator's
// MCP servers from dialing private addresses freely, which is their default.
func TestLoad_PrivateHostPolicy(t *testing.T) {
	const (
		list    = "LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST"
		mode    = "LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE"
		mcp     = "LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS"
		hooksAt = "hooks.private_host_allowlist"
	)
	for _, c := range []struct {
		name, http, mode, mcp, hooks string
		wants                        []string // empty: the load succeeds
		mcpFree                      bool
	}{
		{name: "names and ranges", http: "localhost,100.64.0.0/10,100.101.102.103/32", hooks: "fd7a:115c:a1e0::/48", mcpFree: true},
		{name: "a malformed HTTP range", http: "localhost,100.64.0.0/33", wants: []string{list}},
		{name: "a malformed hooks range", hooks: "10.0.0/8", wants: []string{hooksAt}},
		{name: "cidr_only with ranges", mode: "cidr_only", http: "100.64.0.0/10,10.0.0.7/32", hooks: "10.0.0.0/8"},
		{name: "cidr_only with an HTTP name", mode: "cidr_only", http: "100.64.0.0/10,gitea.internal", wants: []string{mode, "gitea.internal"}},
		{name: "cidr_only with a hooks name", mode: "cidr_only", hooks: "hooks.internal", wants: []string{hooksAt, "hooks.internal"}},
		{name: "cidr_only with the MCP exemption asked for", mode: "cidr_only", mcp: "1", wants: []string{mcp}},
		{name: "the MCP exemption in the default mode", mcp: "1", mcpFree: true},
		{name: "an unknown mode", mode: "cidr", wants: []string{"unknown mode"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(list, c.http)
			t.Setenv(mode, c.mode)
			t.Setenv(mcp, c.mcp)
			src := yamlDefaults
			if c.hooks != "" {
				src += "hooks: { private_host_allowlist: [\"" + c.hooks + "\"] }\n"
			}
			if len(c.wants) > 0 {
				refuseYAML(t, src, c.wants...)
				return
			}
			if got := mustLoadYAML(t, src).Env.MCPAllowPrivateIPs; got != c.mcpFree {
				t.Errorf("MCPAllowPrivateIPs = %v, want %v", got, c.mcpFree)
			}
		})
	}
}

// LOOMCYCLE_HELPER_WRAPPER is checked at load and copied onto every configured
// helper command, so each caller runs its helper confined.
func TestLoad_HelperWrapperReachesEveryHelperCommand(t *testing.T) {
	const src = yamlDefaults + `transcription:
  ocr:
    engine: vision
    rasterize: { command: "pdftoppm -r 150 -png {in} {out_prefix}" }
    djvu:
      text: { command: "djvutxt --detail=page --page={pages} {in}" }
      rasterize: { command: "ddjvu -format=tiff -page={page} -size={size} {in} {out}" }
`
	const wrap = "bwrap --ro-bind / / --dev /dev --unshare-net --"
	t.Setenv("LOOMCYCLE_HELPER_WRAPPER", wrap)
	ocr := mustLoadYAML(t, src).Transcription.OCR
	if ocr.Rasterize.Wrapper != wrap || ocr.DjVu.Rasterize.Wrapper != wrap {
		t.Errorf("wrappers = %q and %q, want %q on both", ocr.Rasterize.Wrapper, ocr.DjVu.Rasterize.Wrapper, wrap)
	}
	for _, bad := range []string{"bwrap --ro-bind / / | tee", "bwrap {in} --"} {
		t.Setenv("LOOMCYCLE_HELPER_WRAPPER", bad)
		refuseYAML(t, src, "LOOMCYCLE_HELPER_WRAPPER")
	}
}

// A `tools:` entry may carry that tool's hooks; it becomes the tool's name in
// Tools and its hooks in ToolHooks, beside the agent's own hooks.
func TestAgentDef_YAMLToolEntryCarriesItsHooks(t *testing.T) {
	var a AgentDef
	src := `
tools:
  - Read
  - name: WebFetch
    hooks:
      pre: [deny-internal, {name: url-gate, url: "https://app.example/g", fail_mode: closed}]
hooks:
  agent_stop: [cite-sources@3]
`
	if err := yaml.Unmarshal([]byte(src), &a); err != nil {
		t.Fatal(err)
	}
	if strings.Join(a.Tools, ",") != "Read,WebFetch" {
		t.Fatalf("tools = %v", a.Tools)
	}
	pre := a.ToolHooks["WebFetch"][hooks.PhasePre]
	if len(pre) != 2 || pre[0].Ref != "deny-internal" || pre[1].Inline == nil || pre[1].Inline.Name != "url-gate" {
		t.Fatalf("WebFetch hooks = %+v", pre)
	}
	if a.Hooks[hooks.PhaseAgentStop][0].Ref != "cite-sources@3" {
		t.Fatalf("agent hooks = %+v", a.Hooks)
	}
	if err := ValidateAgentHooks(a); err != nil {
		t.Fatalf("valid hooks refused: %v", err)
	}
	a.Tools = []string{"Read"}
	if err := ValidateAgentHooks(a); err == nil {
		t.Fatalf("hooks on a tool the agent lacks were accepted")
	}
}

// TestValidateTraceURLTemplate_OnlyHTTPLinksNamingTheTraceID: the Web UI puts
// the template in an href, so only an absolute http(s) URL with {trace_id}
// passes the boot.
func TestValidateTraceURLTemplate_OnlyHTTPLinksNamingTheTraceID(t *testing.T) {
	for tmpl, ok := range map[string]bool{
		"": true,
		"https://grafana.example/explore?traceId={trace_id}": true,
		"http://jaeger:16686/trace/{trace_id}":               true,
		"https://grafana.example/explore":                    false,
		"javascript:alert('{trace_id}')":                     false,
		"data:text/html,{trace_id}":                          false,
		"/trace/{trace_id}":                                  false,
	} {
		if err := validateTraceURLTemplate(tmpl); (err == nil) != ok {
			t.Errorf("validateTraceURLTemplate(%q) = %v, want ok=%v", tmpl, err, ok)
		}
	}
}

// TestSecretEnvValues_MasksEachCollectorHeader: the collector-header variables
// are secrets, and each header's own value is masked, not only the whole
// "k=v,k2=v2" string, which rarely appears verbatim. An ordinary *_HEADERS
// setting stays plain.
func TestSecretEnvValues_MasksEachCollectorHeader(t *testing.T) {
	got := SecretEnvValues([]string{
		"OTEL_EXPORTER_OTLP_HEADERS=authorization=Bearer%20tok-abc123, x-scope-orgid=tenant-a",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS=x-honeycomb-team=hc-key-987",
		"CORS_ALLOW_HEADERS=Content-Type",
		"LOOMCYCLE_LISTEN_ADDR=:8787",
	})
	want := map[string]string{
		"OTEL_EXPORTER_OTLP_HEADERS":                          "authorization=Bearer%20tok-abc123, x-scope-orgid=tenant-a",
		"OTEL_EXPORTER_OTLP_HEADERS[authorization]":           "Bearer tok-abc123",
		"OTEL_EXPORTER_OTLP_HEADERS[x-scope-orgid]":           "tenant-a",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS":                   "x-honeycomb-team=hc-key-987",
		"OTEL_EXPORTER_OTLP_TRACES_HEADERS[x-honeycomb-team]": "hc-key-987",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SecretEnvValues = %v, want %v", got, want)
	}
	for _, n := range []string{"OTEL_EXPORTER_OTLP_METRICS_HEADERS", "OTEL_EXPORTER_OTLP_LOGS_HEADERS", "otel_exporter_otlp_headers"} {
		if !IsSecretEnvName(n) {
			t.Errorf("IsSecretEnvName(%q) = false", n)
		}
	}
	if IsSecretEnvName("CORS_ALLOW_HEADERS") {
		t.Error("an ordinary *_HEADERS setting is classified as a secret")
	}
}

// The render helpers an operator names (RFC GR) are checked at load: one the
// runner could not run, or that could not do the job, fails the boot rather
// than the first render.
func TestLoad_RenderCommandsCheckedAtLoad(t *testing.T) {
	const pdf, diagram = "LOOMCYCLE_RENDER_PDF_COMMAND", "LOOMCYCLE_RENDER_DIAGRAM_COMMAND"
	t.Setenv(pdf, " /opt/typst/bin/typst compile --root {dir} {in} {out} ")
	t.Setenv(diagram, "mmdc -i {in} -o {out} -s 2")
	if e := mustLoadYAML(t, "agents: {}\n").Env; e.RenderPDFCommand != "/opt/typst/bin/typst compile --root {dir} {in} {out}" || e.RenderDiagramCommand != "mmdc -i {in} -o {out} -s 2" {
		t.Errorf("read %q and %q", e.RenderPDFCommand, e.RenderDiagramCommand)
	}
	for _, c := range []struct{ name, env, cmd string }{
		{"no {out}", pdf, "typst compile {in}"},
		{"a placeholder the job does not fill", pdf, "typst compile {in} {out} {lang}"},
		{"a placeholder in the program", pdf, "{dir}/typst compile {in} {out}"},
		{"{dir} for a diagram, which has no folder", diagram, "merman-cli render -o {out} {in} {dir}"},
		{"an open quote", diagram, "merman-cli render -o {out} 'unterminated {in}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv(pdf, "")
			t.Setenv(diagram, "")
			t.Setenv(c.env, c.cmd)
			refuseYAML(t, "agents: {}\n", c.env)
		})
	}
}
