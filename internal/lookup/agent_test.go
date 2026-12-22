package lookup_test

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// stubStore is a minimal in-memory AgentStore for the equivalence
// tests. Sufficient for unit-level coverage of the resolver chain;
// the integration tests in api/http/server_test.go exercise the
// real store-backed paths.
type stubStore struct {
	dyn  map[string]store.DynamicAgent
	defs map[string]store.AgentDefRow // keyed by name (active)
}

// stubKey composes the (tenant, name) map key so the stub honours the
// RFC N tenant axis. Tests that don't care about tenancy use "".
func stubKey(tenantID, name string) string { return tenantID + "\x00" + name }

func (s *stubStore) DynamicAgentGet(_ context.Context, tenantID, name string) (store.DynamicAgent, error) {
	if row, ok := s.dyn[stubKey(tenantID, name)]; ok {
		return row, nil
	}
	return store.DynamicAgent{}, &store.ErrNotFound{Kind: "dynamic_agent", ID: name}
}

func (s *stubStore) AgentDefGetActive(_ context.Context, tenantID, name string) (store.AgentDefRow, error) {
	if row, ok := s.defs[stubKey(tenantID, name)]; ok {
		return row, nil
	}
	return store.AgentDefRow{}, &store.ErrNotFound{Kind: "agent_def_active", ID: name}
}

// TestAgent_EquivalenceYamlVsSubstrate pins the architectural contract:
// loading the same content via the yaml path (cfg.Agents) vs the
// substrate path (agent_defs row, decoded by lookup.Agent) MUST
// produce byte-equivalent config.AgentDef structs after normalization.
//
// This catches the entire class of drift bugs PRs #184 + #186 fixed:
// any future field added to config.AgentDef that needs a static-path
// normalization but not a dynamic one — or vice versa — fails this
// test. The two paths must stay in lockstep.
func TestAgent_EquivalenceYamlVsSubstrate(t *testing.T) {
	// Seed agent — representative of a realistic content shape:
	// non-trivial system_prompt, tools, skills, model+tier.
	yamlAgent := config.AgentDef{
		Provider:              "anthropic",
		Model:                 "claude-sonnet-4-6",
		Tier:                  "smart",
		MaxTokens:             4096,
		MaxIterations:         32,
		MaxConcurrentChildren: 8,
		SystemPrompt:          "You are a careful researcher. Ask questions before acting.",
		SystemPromptBase:      "You are a careful researcher. Ask questions before acting.",
		Tools:                 []string{"Read", "Memory", "Channel"},
		Skills:                []string{"voice-applier"},
		MemoryScopes:          []string{"agent", "user"},
		MemoryQuotaBytes:      65536,
		MemoryBackend:         "team-memory",
	}
	// Simulate boot-time normalization on the yaml side: resolveSkills
	// would set SystemPromptBase = SystemPrompt for an agent with
	// skills. The fixture already reflects that.

	// Persist via the substrate shape (snake_case json tags via
	// lookup.SubstrateAgentDef). This mirrors what AgentDef.create
	// stores after the write-side normalize() of commit 3.
	substrateShape := lookup.SubstrateAgentDef{
		Provider:              yamlAgent.Provider,
		Model:                 yamlAgent.Model,
		Tier:                  yamlAgent.Tier,
		MaxTokens:             yamlAgent.MaxTokens,
		MaxIterations:         yamlAgent.MaxIterations,
		MaxConcurrentChildren: yamlAgent.MaxConcurrentChildren,
		SystemPrompt:          yamlAgent.SystemPrompt,
		SystemPromptBase:      yamlAgent.SystemPromptBase,
		Tools:                 yamlAgent.Tools,
		Skills:                yamlAgent.Skills,
		MemoryScopes:          yamlAgent.MemoryScopes,
		MemoryQuotaBytes:      yamlAgent.MemoryQuotaBytes,
		MemoryBackend:         yamlAgent.MemoryBackend,
	}
	defJSON, err := json.Marshal(substrateShape)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	// Config load adds Context to every yaml agent, so a yaml agent's
	// RUNTIME tool list carries it; the substrate path must arrive at the same.
	config.AddContextToolDefault(&yamlAgent)

	// Resolve via the dynamic-substrate path.
	ss := &stubStore{
		dyn: map[string]store.DynamicAgent{},
		defs: map[string]store.AgentDefRow{
			stubKey("", "researcher"): {
				DefID:      "def_researcher_v1",
				Name:       "researcher",
				Version:    1,
				Definition: defJSON,
				CreatedAt:  time.Now(),
			},
		},
	}
	resolved, ok := lookup.Agent(context.Background(), ss, &config.Config{}, "", "researcher")
	if !ok {
		t.Fatal("resolver returned !ok")
	}

	// Equivalence: every field that crosses the wire must arrive intact.
	// (HistoryScope and other yaml-only ACL fields stay at their zero
	// value on the substrate path — that's by design; the substrate's
	// mergedDef deliberately excludes them so a fork can't widen
	// operator-policy fields.)
	if resolved.Provider != yamlAgent.Provider ||
		resolved.Model != yamlAgent.Model ||
		resolved.Tier != yamlAgent.Tier ||
		resolved.MaxTokens != yamlAgent.MaxTokens ||
		resolved.MaxIterations != yamlAgent.MaxIterations ||
		resolved.MaxConcurrentChildren != yamlAgent.MaxConcurrentChildren {
		t.Errorf("scalar mismatch:\n  yaml: %+v\n  resolved: %+v", yamlAgent, resolved)
	}
	if resolved.SystemPrompt != yamlAgent.SystemPrompt {
		t.Errorf("SystemPrompt mismatch:\n  yaml: %q\n  resolved: %q", yamlAgent.SystemPrompt, resolved.SystemPrompt)
	}
	if resolved.SystemPromptBase != yamlAgent.SystemPromptBase {
		t.Errorf("SystemPromptBase mismatch:\n  yaml: %q\n  resolved: %q", yamlAgent.SystemPromptBase, resolved.SystemPromptBase)
	}
	if !reflect.DeepEqual(resolved.Tools, yamlAgent.Tools) {
		t.Errorf("Tools mismatch:\n  yaml: %v\n  resolved: %v", yamlAgent.Tools, resolved.Tools)
	}
	if !reflect.DeepEqual(resolved.Skills, yamlAgent.Skills) {
		t.Errorf("Skills mismatch:\n  yaml: %v\n  resolved: %v", yamlAgent.Skills, resolved.Skills)
	}
	if !reflect.DeepEqual(resolved.MemoryScopes, yamlAgent.MemoryScopes) {
		t.Errorf("MemoryScopes mismatch:\n  yaml: %v\n  resolved: %v", yamlAgent.MemoryScopes, resolved.MemoryScopes)
	}
	if resolved.MemoryQuotaBytes != yamlAgent.MemoryQuotaBytes {
		t.Errorf("MemoryQuotaBytes mismatch:\n  yaml: %d\n  resolved: %d", yamlAgent.MemoryQuotaBytes, resolved.MemoryQuotaBytes)
	}
	if resolved.MemoryBackend != yamlAgent.MemoryBackend {
		t.Errorf("MemoryBackend mismatch:\n  yaml: %q\n  resolved: %q", yamlAgent.MemoryBackend, resolved.MemoryBackend)
	}
}

// TestAgent_LegacyRowGetsSystemPromptBaseFilledOnRead verifies the
// belt-and-suspenders posture: a row persisted BEFORE the
// commit-3 write-side normalize() (i.e., system_prompt_base missing
// from the JSON) is still served correctly because the read-side
// NormalizeAgentDef fills it. This is the production scenario the
// SystemPromptBase backfill exists to close — but it must also
// work on a row that hasn't been backfilled yet.
func TestAgent_LegacyRowGetsSystemPromptBaseFilledOnRead(t *testing.T) {
	// Persist WITHOUT system_prompt_base (legacy shape).
	defJSON, err := json.Marshal(map[string]any{
		"system_prompt": "be helpful",
		"tools":         []string{"Read"},
		"skills":        []string{"summariser"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ss := &stubStore{
		dyn: map[string]store.DynamicAgent{},
		defs: map[string]store.AgentDefRow{
			stubKey("", "legacy"): {
				DefID:      "def_legacy_v1",
				Name:       "legacy",
				Version:    1,
				Definition: defJSON,
				CreatedAt:  time.Now(),
			},
		},
	}
	resolved, ok := lookup.Agent(context.Background(), ss, &config.Config{}, "", "legacy")
	if !ok {
		t.Fatal("resolver returned !ok")
	}
	if resolved.SystemPromptBase != "be helpful" {
		t.Errorf("SystemPromptBase not filled by read-side normalizer: got %q, want %q",
			resolved.SystemPromptBase, "be helpful")
	}
	if resolved.SystemPrompt != "be helpful" {
		t.Errorf("SystemPrompt unexpectedly mutated: %q", resolved.SystemPrompt)
	}
}

// TestAgent_TenantResolutionPrecedence pins the RFC N resolution
// model: a tenant-scoped dynamic registration shadows the shared
// static base by name, while a different tenant resolving the same name
// falls through to the shared static base (it cannot see tenant A's
// private def).
func TestAgent_TenantResolutionPrecedence(t *testing.T) {
	tenantDefJSON, err := json.Marshal(map[string]any{"system_prompt": "tenant-A private"})
	if err != nil {
		t.Fatal(err)
	}
	ss := &stubStore{
		dyn: map[string]store.DynamicAgent{},
		defs: map[string]store.AgentDefRow{
			stubKey("tenant-a", "shared"): {
				DefID:      "def_a_v1",
				Name:       "shared",
				Version:    1,
				Definition: tenantDefJSON,
			},
		},
	}
	cfg := &config.Config{Agents: map[string]config.AgentDef{
		"shared": {SystemPrompt: "operator shared base"},
	}}

	// Tenant A: its dynamic def shadows the shared static base.
	gotA, ok := lookup.Agent(context.Background(), ss, cfg, "tenant-a", "shared")
	if !ok {
		t.Fatal("tenant-a resolve !ok")
	}
	if gotA.SystemPrompt != "tenant-A private" {
		t.Errorf("tenant-a: got %q, want its own dynamic def", gotA.SystemPrompt)
	}

	// Tenant B: no private def → falls through to the shared static base.
	// It must NOT see tenant A's private def.
	gotB, ok := lookup.Agent(context.Background(), ss, cfg, "tenant-b", "shared")
	if !ok {
		t.Fatal("tenant-b resolve !ok")
	}
	if gotB.SystemPrompt != "operator shared base" {
		t.Errorf("tenant-b: got %q, want the shared static base (no cross-tenant leak)", gotB.SystemPrompt)
	}
}

// TestAgent_DefaultTenantPreservesStaticFirstOrder pins the back-compat
// invariant: for the default tenant "", a name present in BOTH static
// cfg.Agents AND the shared dynamic tier resolves to the STATIC one —
// identical to the pre-RFC-N "cfg.Agents first, then dynamic" order.
func TestAgent_DefaultTenantPreservesStaticFirstOrder(t *testing.T) {
	dynJSON, err := json.Marshal(map[string]any{"system_prompt": "dynamic shadow"})
	if err != nil {
		t.Fatal(err)
	}
	ss := &stubStore{
		dyn: map[string]store.DynamicAgent{
			stubKey("", "dual"): {Name: "dual", Definition: dynJSON},
		},
		defs: map[string]store.AgentDefRow{},
	}
	cfg := &config.Config{Agents: map[string]config.AgentDef{
		"dual": {SystemPrompt: "static wins"},
	}}
	got, ok := lookup.Agent(context.Background(), ss, cfg, "", "dual")
	if !ok {
		t.Fatal("resolve !ok")
	}
	if got.SystemPrompt != "static wins" {
		t.Errorf("default tenant precedence broke: got %q, want the static cfg.Agents entry", got.SystemPrompt)
	}
}

// TestAgent_DriftDetection pins the SubstrateAgentDef field set
// against an explicit `want` enumeration. A field added to or removed
// from SubstrateAgentDef without updating this enumeration fails.
//
// This test catches one direction of drift: changes to
// SubstrateAgentDef. The complementary direction — a field added to
// mergedDef in internal/tools/builtin/agentdef.go but accidentally
// NOT mirrored in SubstrateAgentDef — is covered by
// TestMergedDef_DriftDetection_VsLookupSubstrateAgentDef in the
// builtin package, where mergedDef is in-scope for reflection. Both
// tests are needed to close the full drift loop.
func TestAgent_DriftDetection(t *testing.T) {
	// Expected json tags on SubstrateAgentDef as of v0.9.x. Keep in
	// sync with mergedDef + SubstrateAgentDef field definitions.
	// Adding a field to either WITHOUT adding it here is the bug
	// this test is designed to catch.
	want := map[string]bool{
		"provider":                true,
		"model":                   true,
		"code_body":               true, // RFC J inline code-js body
		"tier":                    true,
		"effort":                  true,
		"sampling":                true, // per-agent LLM sampling params (temperature, top_p, …)
		"routing":                 true, // RFC EI P4: queue-aware provider/model choice at run start
		"tool_choice":             true, // RFC DI: whether and which tool the model must call
		"output_format":           true, // RFC DI: the JSON schema the answer must follow
		"compaction":              true, // per-agent context-compaction settings
		"context":                 true, // RFC CR — per-agent layered-context / retention block (content-identifying; mirror mergedDef)
		"max_tokens":              true,
		"max_context_tokens":      true, // RFC CJ — per-agent context window (content-identifying; mirror mergedDef)
		"max_iterations":          true,
		"unbounded_iterations":    true, // lift the iteration soft-cap for interactive LLM agents
		"max_concurrent_children": true,
		"system_prompt":           true,
		"system_prompt_base":      true,
		"tools":                   true,
		"skills":                  true,
		"providers":               true,
		"search_providers":        true, // RFC BB — per-agent web-search fallback list
		"models":                  true,
		"memory_scopes":           true,
		"memory_quota_bytes":      true,
		"memory_backend":          true,
		// RFC BL P1 — core memory blocks (content-identifying; mirror mergedDef).
		"core_blocks":              true,
		"inherit_core_blocks":      true,
		"internal":                 true,
		"memory_inject_max_tokens": true,
		"inject_tool_guide":        true, // auto tool-guide/capabilities injection (content-identifying; mirror mergedDef)
		"memory_protocol":          true,
		"memory_consolidation":     true, // RFC BL P2 — consolidation control-ops grant (content-identifying)
		"recall_include_turns":     true, // RFC DF — recall attaches source turns (content-identifying; gated by history_scope too)
		"recall_attach_traces":     true, // question-anchored turns: recall also runs the trace search (content-identifying; gated by history_scope too)
		"memory_rerank":            true, // opt-in listwise rerank of document searches (content-identifying; operator-set, no tool parameter)
		"memory_units":             true, // false = ignore Document derived search units (content-identifying; operator-set)
		"decision":                 true, // narrows the operator's decision models for the agent (content-identifying)
		"memory_index_max_bytes":   true, // RFC BL P1 — /memory/index soft cap surfaced to the agent
		"memory_roots":             true, // RFC BL P1 — user-root provisioning control (lazy|force|suppress)
		"retry_attempts":           true,
		"run_timeout_seconds":      true, // RFC J per-agent code-js budget (operational, not hashed)
		"channels":                 true, // F14 — Channel tool ACL on MCP/HTTP-authored agents
		"evaluation_scopes":        true, // F14 — Evaluation tool scope gate
		"crypto_scopes":            true, // Crypto tool key-scope gate (authority, not hashed)
		"restore_scopes":           true, // RFC HW restore grant (authority, not hashed)
		"release_scopes":           true, // RFC IB document release grant (authority, not hashed)
		"prompt_cache":             true, // RFC IL prompt-cache block (cost, not hashed)
		"suggestions":              true, // RFC IS suggestion block (cost, not hashed)
		"tool_modes":               true, // read-only tool grant, RFC GL (authority, not hashed)
		"git_remote":               true, // RFC FB Git tool network grant (authority, not hashed)
		"document_sync":            true, // RFC IC Document sync grant (authority, not hashed)
		"webhooks":                 true, // RFC HX D7 outbound webhook grant (authority, not hashed)
		"workspace":                true, // RFC GW workspace grant (authority, not hashed)
		"statement_methods":        true, // relation methods a code-js agent may stamp (authority, not hashed)
		"spawn":                    true, // RFC HV: which agents the Agent tool may start (authority, not hashed)
		"interruption":             true, // F14 — Interruption tool gate (enabled/kinds/max_pending)
		// F40 — the *_def_scopes capability gates (substrate-def slice of the
		// F14 closure) so a runtime-authored meta-agent can fork/schedule others.
		"agent_def_scopes":           true,
		"schedule_def_scopes":        true,
		"a2a_server_card_def_scopes": true,
		"a2a_agent_def_scopes":       true,
		// RFC AH Phase 2a — the dynamic-volume slice of the F40 closure.
		"volume_def_scopes": true,
		"design_def_scopes": true, // RFC HM A4 §A4.9
		"allow_overrides":   true,
		"ephemeral_volumes": true,
		"retention":         true,
		"hooks":             true, // the agent's own hooks (run events, all-tool events); content-identifying
		"tool_hooks":        true, // each tool's own pre/post hooks; content-identifying
		"transcription":     true, // per-agent OCR / speech-to-text block; content-identifying
		"media":             true, // per-agent media block; content-identifying
		"speech":            true, // per-agent text-to-speech block; content-identifying
		"telemetry":         true, // per-agent content-capture opt-out (RFC GG P3); content-identifying
		"history_preload":   true, // RFC HE F3 history preload block; content-identifying
		// v1.34.0 — the capability gates that were missing from the overlay
		// entirely, so any fork of an agent using them was born default-deny
		// (same class as the F40 gap above). sql_scopes / sql_quota_bytes /
		// history_scope are content-identifying; volumes is not, for
		// byte-stability — static agents declaring `volumes:` already exist and
		// hashing it would re-hash every one of them (see agents.AgentContent).
		"sql_scopes":      true,
		"sql_quota_bytes": true,
		"history_scope":   true,
		"volumes":         true,
	}
	have := jsonTagsOf(reflect.TypeOf(lookup.SubstrateAgentDef{}))
	for tag := range want {
		if !have[tag] {
			t.Errorf("SubstrateAgentDef missing json tag %q (must mirror mergedDef in internal/tools/builtin/agentdef.go)", tag)
		}
	}
	for tag := range have {
		if !want[tag] {
			t.Errorf("SubstrateAgentDef has json tag %q not in expected set — if this field was deliberately added, update the `want` map in this test to confirm the addition was conscious", tag)
		}
	}
}

// TestSubstrateAgentDef_UnboundedIterations_ToConfigDef pins the read-side
// projection: a substrate def with unbounded_iterations resolves to a
// config.AgentDef carrying it (catches a dropped ToConfigDef line).
func TestSubstrateAgentDef_UnboundedIterations_ToConfigDef(t *testing.T) {
	got := lookup.SubstrateAgentDef{UnboundedIterations: true}.ToConfigDef()
	if !got.UnboundedIterations {
		t.Error("ToConfigDef dropped UnboundedIterations")
	}
}

// TestSubstrateAgentDef_InjectToolGuide_ToConfigDef pins the read-side
// projection: a substrate def opting into auto tool-guide injection resolves to
// a config.AgentDef carrying the flag (catches a dropped ToConfigDef line, which
// would leave a runtime-authored agent silently starting blind on reload).
func TestSubstrateAgentDef_InjectToolGuide_ToConfigDef(t *testing.T) {
	got := lookup.SubstrateAgentDef{InjectToolGuide: true}.ToConfigDef()
	if !got.InjectToolGuide {
		t.Error("ToConfigDef dropped InjectToolGuide")
	}
}

// jsonTagsOf walks a struct's exported fields and returns the set of
// json tag names (the part before any "," for `,omitempty` etc.).
func jsonTagsOf(t reflect.Type) map[string]bool {
	out := map[string]bool{}
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		// Strip ",omitempty" and similar.
		for j, c := range tag {
			if c == ',' {
				tag = tag[:j]
				break
			}
		}
		out[tag] = true
	}
	return out
}

// TestAgent_StaticRevealedWhenNoActiveDynamic pins the invariant behind the
// "static agent buried under retired dynamic versions" bug: when a name has a
// static cfg.Agents base AND substrate history but NO active pointer (the
// v0.29.0 soft-reclaim clears the pointer when the active def is retired),
// lookup.Agent must fall through to the STATIC def at the caller's tenant. The
// non-active version rows in agent_defs are irrelevant to resolution — only an
// active pointer shadows the static base.
func TestAgent_StaticRevealedWhenNoActiveDynamic(t *testing.T) {
	cfg := &config.Config{Agents: map[string]config.AgentDef{
		"code-guru": {SystemPrompt: "STATIC-BASE"},
	}}
	// jobember has substrate history but an EMPTY active pointer (defs map has
	// no entry for it) — mirrors the live state (v1/v4 retired, v2/v3 inactive,
	// agent_def_active empty).
	ss := &stubStore{
		dyn:  map[string]store.DynamicAgent{},
		defs: map[string]store.AgentDefRow{},
	}
	got, ok := lookup.Agent(context.Background(), ss, cfg, "jobember", "code-guru")
	if !ok {
		t.Fatal("static base must resolve when no dynamic version is active")
	}
	if got.SystemPrompt != "STATIC-BASE" {
		t.Errorf("resolved %q, want the STATIC base", got.SystemPrompt)
	}
}

// TestAgent_RetiredActivePointerFallsThroughToStatic covers the defense-in-depth
// branch (agent.go: a retired def referenced by a stale active pointer must
// never be served): resolution falls through to the static base instead.
func TestAgent_RetiredActivePointerFallsThroughToStatic(t *testing.T) {
	cfg := &config.Config{Agents: map[string]config.AgentDef{
		"code-guru": {SystemPrompt: "STATIC-BASE"},
	}}
	ss := &stubStore{
		dyn: map[string]store.DynamicAgent{},
		defs: map[string]store.AgentDefRow{
			stubKey("jobember", "code-guru"): {
				DefID:      "def_codeguru_v4",
				Name:       "code-guru",
				Version:    4,
				Retired:    true,
				Definition: json.RawMessage(`{"system_prompt":"RETIRED-DYNAMIC"}`),
			},
		},
	}
	got, ok := lookup.Agent(context.Background(), ss, cfg, "jobember", "code-guru")
	if !ok {
		t.Fatal("must resolve to static even when the active pointer is on a retired def")
	}
	if got.SystemPrompt != "STATIC-BASE" {
		t.Errorf("resolved %q, want the STATIC base (a retired def must never be served)", got.SystemPrompt)
	}
}

// RFC GY P1 PR 9a: a tenant version of a static agent, forked before the
// operator added "-Calc" or "-Context" to the yaml, picks the removal up when
// it is resolved, as it picks up the operator's other restrictions. The stored
// version is not rewritten; Calc itself is never in a resolved list (it is
// added where the run's toolset is built).
func TestAgent_TenantVersionKeepsTheStaticAgentsToolRemovals(t *testing.T) {
	stale, err := json.Marshal(lookup.SubstrateAgentDef{SystemPrompt: "p", Tools: []string{"Read"}})
	if err != nil {
		t.Fatal(err)
	}
	ss := &stubStore{defs: map[string]store.AgentDefRow{
		stubKey("acme", "worker"): {DefID: "def_w", Name: "worker", TenantID: "acme", Version: 1, Definition: stale},
	}}
	cfg := &config.Config{Agents: map[string]config.AgentDef{
		"worker": {SystemPrompt: "static", Tools: []string{"Read", "-Calc", "-Context"}},
	}}
	got, ok := lookup.Agent(context.Background(), ss, cfg, "acme", "worker")
	if !ok || got.SystemPrompt != "p" {
		t.Fatalf("fixture: the tenant version did not resolve (ok=%v, prompt %q)", ok, got.SystemPrompt)
	}
	_, removed := config.SplitTools(got.Tools)
	if !config.ToolRemoved("Calc", removed) || !config.ToolRemoved("Context", removed) {
		t.Errorf("tools = %v; want the static agent's -Calc and -Context carried over", got.Tools)
	}
	if slices.Contains(config.EffectiveTools(got.Tools), "Calc") {
		t.Errorf("effective tools %v hold Calc despite the operator's -Calc", config.EffectiveTools(got.Tools))
	}
	// Without a static agent of that name nothing is carried.
	got, _ = lookup.Agent(context.Background(), ss, &config.Config{}, "acme", "worker")
	if _, removed := config.SplitTools(got.Tools); len(removed) != 0 {
		t.Errorf("tools = %v; want no removal without a static base", got.Tools)
	}
}

// TestAgent_RuntimeDefGetsContextByDefault: config load gives every yaml agent
// the Context tool unless disable_context, and a runtime-created agent never
// passes through load. Without this default it ran with no Context at all — no
// introspection, no tool call formats, no scope report — although nothing in its
// definition asked for that.
func TestAgent_RuntimeDefGetsContextByDefault(t *testing.T) {
	substrate, err := json.Marshal(lookup.SubstrateAgentDef{SystemPrompt: "p", Tools: []string{"Memory"}})
	if err != nil {
		t.Fatal(err)
	}
	explicit, err := json.Marshal(lookup.SubstrateAgentDef{SystemPrompt: "p", Tools: []string{"Memory", "context"}})
	if err != nil {
		t.Fatal(err)
	}
	// dynamic_agents rows persist config.AgentDef itself, so they can carry the opt-out.
	optOut, err := json.Marshal(config.AgentDef{SystemPrompt: "p", Tools: []string{"Memory"}, DisableContext: true})
	if err != nil {
		t.Fatal(err)
	}
	ss := &stubStore{
		dyn: map[string]store.DynamicAgent{
			stubKey("", "scratch-airgapped"): {Name: "scratch-airgapped", Definition: optOut},
		},
		defs: map[string]store.AgentDefRow{
			stubKey("", "authored"): {DefID: "def_a", Name: "authored", Version: 1, Definition: substrate},
			stubKey("", "listed"):   {DefID: "def_l", Name: "listed", Version: 1, Definition: explicit},
		},
	}
	for _, tc := range []struct {
		name string
		want []string
	}{
		{"authored", []string{"Memory", "Context"}},
		{"listed", []string{"Memory", "context"}}, // already listed, in any case: not added twice
		{"scratch-airgapped", []string{"Memory"}}, // disable_context is honoured
	} {
		got, ok := lookup.Agent(context.Background(), ss, &config.Config{}, "", tc.name)
		if !ok {
			t.Fatalf("%s: did not resolve", tc.name)
		}
		if !reflect.DeepEqual(got.Tools, tc.want) {
			t.Errorf("%s: tools = %v, want %v", tc.name, got.Tools, tc.want)
		}
	}
}
