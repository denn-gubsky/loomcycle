// Package lookup is the canonical seam for resolving an agent / skill
// / MCP server NAME to its effective runtime definition. It walks the
// multi-tier lookup chain (tenant-scoped dynamic → static cfg → shared
// dynamic, see Agent for the precedence) and applies the same
// normalizer chain the static boot-time config-load path applies, so a
// name resolved at runtime returns a byte-equivalent definition to one
// resolved at boot. RFC N threaded a tenant axis through the dynamic
// tiers; the default tenant "" preserves the pre-RFC-N order exactly.
//
// # Why this package exists
//
// Loomcycle's pre-v0.8 substrate-era had ONE load path:
//
//	yaml → config.LoadConfig → resolveSkills / resolveAgent → cfg.Agents
//
// v0.8.15 added `dynamic_agents` and v0.8.22 added the AgentDef
// substrate (`agent_defs` + `agent_def_active`). Both new read paths
// skipped the boot-time normalizers — symptom: PR #186 ("set
// SystemPromptBase for runtime-resolved agents") had to bolt on
// `normalizeSystemPromptBase` at the read site after agents started
// silently losing their instructions on every skill-enabled run. The
// JSON-tag mismatch in PR #184 was a separate face of the same drift:
// `config.AgentDef` carries yaml-only tags, but the substrate persists
// snake_case JSON via `mergedDef` — every field silently dropped on
// unmarshal until a `substrateAgentDef` adapter was added.
//
// This package consolidates the lookup chain + normalizer chain + the
// adapter into one place. The runtime contract: a substrate-pushed
// AgentDef MUST produce a config.AgentDef byte-equivalent to the same
// content loaded from yaml. The equivalence is verified by the test
// in agent_equivalence_test.go.
//
// # Architectural pattern for future substrates
//
// When adding a dynamic substrate for a domain type:
//
//  1. The read path MUST walk the same normalizer chain as the
//     boot-time load. If `resolveSkills` (or analogue) sets a
//     derived field for the static path, your read path must set
//     it too. Add a normalizer to this package.
//  2. The persistence shape uses explicit JSON tags. Unmarshal
//     targets a struct WITH JSON tags, then convert to the runtime
//     consumer type via a single named adapter. NEVER `json.Unmarshal`
//     into a yaml-only struct (silently no-ops; the bug PR #184
//     fixed for AgentDef).
//  3. Add an equivalence test: yaml-load vs substrate-load of the
//     same content must produce byte-equivalent runtime defs.
//  4. Add a drift test: reflection-based audit pinning every field
//     in the runtime consumer struct has a corresponding tag in the
//     persistence-shape adapter, so a future field added to one
//     without the other fails the test instead of silently dropping.
package lookup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// AgentStore is the subset of store.Store the agent resolver uses.
// Declared here so tests + callers can mock without depending on the
// full store interface. RFC N: the dynamic lookups carry a tenantID.
type AgentStore interface {
	DynamicAgentGet(ctx context.Context, tenantID, name string) (store.DynamicAgent, error)
	AgentDefGetActive(ctx context.Context, tenantID, name string) (store.AgentDefRow, error)
}

// Agent resolves an agent NAME to its effective config.AgentDef within
// the caller's tenant, walking the lookup chain in precedence order:
//
//  1. (tenantID != "") tenant-scoped dynamic lookup — dynamic_agents
//     then agent_def_active, both WHERE tenant_id=tenantID.
//  2. static cfg.Agents (yaml-defined, pre-normalized at boot) — the
//     shared operator base every tenant inherits.
//  3. shared dynamic lookup (tenant_id="") — dynamic_agents then
//     agent_def_active.
//
// For the default tenant "" step 1 is skipped, so the order collapses to
// static-cfg → shared-dynamic — IDENTICAL to the pre-RFC-N behavior
// ("cfg.Agents first, then dynamic"). This is the critical back-compat
// property: a single-tenant deployment (everything tenant_id="") behaves
// exactly as before.
//
// "static = shared base, tenant-dynamic shadows it" (RFC N §Proposed
// design): a per-tenant dynamic registration shadows the shared static
// base by name; the static yaml stays a shared base every tenant
// inherits unless they override it dynamically.
//
// Returns (zero, false) when no source has the name. Malformed
// persistence JSON also returns (zero, false) — defensive against
// future-field churn or hand-edited rows.
//
// Normalization: every dynamic path applies NormalizeAgentDef before
// returning, equalizing the runtime shape with what config-load
// would have produced for the same yaml content. Static cfg.Agents
// entries already went through config-load's resolveSkills /
// resolveAgent, so the cfg path returns directly without re-
// normalizing (avoids double-baking skill bodies into SystemPrompt).
func Agent(ctx context.Context, s AgentStore, cfg *config.Config, tenantID, name string) (config.AgentDef, bool) {
	// 1. Tenant-scoped dynamic shadow (skipped for the shared "" tenant
	//    so its order stays static-cfg → shared-dynamic, exactly as
	//    pre-RFC-N).
	if tenantID != "" {
		if def, ok := resolveDynamic(ctx, s, tenantID, name); ok {
			keepStaticOverrideLock(cfg, name, &def)
			return def, true
		}
	}
	// 2. Static cfg.Agents — the shared operator base.
	if def, ok := StaticAgent(cfg, name); ok {
		return def, true
	}
	// 3. Shared dynamic (tenant_id="").
	return resolveDynamic(ctx, s, "", name)
}

// keepStaticOverrideLock carries the operator's allow_overrides: false onto a
// tenant's own version of the same agent. A tenant version shadows the static
// definition whole, so without this a lock the operator wrote in the config
// would stop applying the moment a tenant forked the agent — and a version
// forked before the lock was added would never pick it up. The operator's
// lock is removed in the operator's config and nowhere else.
func keepStaticOverrideLock(cfg *config.Config, name string, def *config.AgentDef) {
	if cfg == nil {
		return
	}
	static, ok := cfg.Agents[name]
	if !ok {
		return
	}
	if static.AllowOverrides != nil && !*static.AllowOverrides {
		locked := false
		def.AllowOverrides = &locked
	}
	// Read-only ephemeral volumes hold over the tenant's version too: a
	// tenant that re-created the agent without the setting would otherwise
	// have handed it write access the operator's config withholds.
	if static.EphemeralVolumes == config.EphemeralVolumesReadOnly {
		def.EphemeralVolumes = config.EphemeralVolumesReadOnly
	}
	// The operator's retention mode holds over the tenant's version the same
	// way, and for the same reason: "none" written in the config must not
	// stop applying because a tenant forked the agent.
	if static.Retention == retentionmode.None {
		def.Retention = retentionmode.None
	}
	// The operator's "-Name" tools removals (-Context, -Calc) hold over the
	// tenant's version the same way: a fork keeps its root's removals when it
	// is written (execFork), but a version forked before the operator added one
	// would otherwise keep the default tool. Applied here, at resolution, so no
	// stored version or its content hash changes.
	def.Tools = config.WithRemovals(def.Tools, static.Tools)
	// The operator's modes (tool_modes) hold over the tenant's version too,
	// the stricter mode winning: a version forked before the operator added
	// one would otherwise hold the tool whole.
	for tool, mode := range static.ToolModes {
		if config.ToolModeWithin(def.ToolModes[tool], mode) {
			continue
		}
		modes := make(map[string]string, len(def.ToolModes)+1)
		for k, v := range def.ToolModes {
			modes[k] = v
		}
		modes[tool] = mode
		def.ToolModes = modes
	}
}

// AgentChecked is Agent for a caller that must tell "no such agent" from "could
// not look": it walks the same chain in the same order and returns the same
// definition, but a store fault on any tier it had to read is returned as an
// error instead of being read as "not there".
//
// Agent folds the two together, which is right for a caller that goes on to
// say "unknown agent" either way. It is wrong for a caller DECIDING something
// on absence — that a name is free, that no other agent shares it — where a
// fault read as absence is a decision made on nothing.
func AgentChecked(ctx context.Context, s AgentStore, cfg *config.Config, tenantID, name string) (config.AgentDef, bool, error) {
	if tenantID != "" {
		def, ok, err := resolveDynamicChecked(ctx, s, tenantID, name)
		if err != nil || ok {
			if ok {
				keepStaticOverrideLock(cfg, name, &def)
			}
			return def, ok, err
		}
	}
	if def, ok := StaticAgent(cfg, name); ok {
		return def, true, nil
	}
	return resolveDynamicChecked(ctx, s, "", name)
}

// resolveDynamicChecked is resolveDynamic with store faults reported: an
// error from either tier that is not "no such row" comes back as err, whatever
// else was found. A row that is absent, retired or unreadable is "not found".
func resolveDynamicChecked(ctx context.Context, s AgentStore, tenantID, name string) (config.AgentDef, bool, error) {
	def, ok, fault := resolveDynamicTiers(ctx, s, tenantID, name)
	if fault != nil {
		return config.AgentDef{}, false, fmt.Errorf("look up agent %q: %w", name, fault)
	}
	return def, ok, nil
}

// StaticAgent is the static cfg.Agents entry for name, exactly as Agent serves
// it when no tenant definition shadows it. A resume of a run that started on a
// static agent reads it here, past any shadow that has appeared since.
func StaticAgent(cfg *config.Config, name string) (config.AgentDef, bool) {
	if cfg == nil {
		return config.AgentDef{}, false
	}
	def, ok := cfg.Agents[name]
	if !ok {
		return config.AgentDef{}, false
	}
	// The operator's own yaml, by construction.
	def.OperatorAuthored = true
	def.Static = true
	return def, true
}

// resolveDynamic runs the two dynamic tiers for one tenant pass:
//
//	dynamic_agents (RegisterAgent path) → agent_def_active + agent_defs
//	(AgentDef substrate)
//
// both scoped to tenantID. Returns (zero, false) when neither tier has
// the name for that tenant (or the store is nil). Called once for the
// tenant pass and once for the shared "" pass by Agent.
func resolveDynamic(ctx context.Context, s AgentStore, tenantID, name string) (config.AgentDef, bool) {
	def, ok, _ := resolveDynamicTiers(ctx, s, tenantID, name)
	return def, ok
}

// resolveDynamicTiers is the two-tier read behind resolveDynamic. fault is the
// first store error that was not "no such row"; def and ok are what
// resolveDynamic returns regardless of it (a fault on the first tier still
// falls through to the second, as it always has).
func resolveDynamicTiers(ctx context.Context, s AgentStore, tenantID, name string) (def config.AgentDef, ok bool, fault error) {
	if s == nil {
		return config.AgentDef{}, false, nil
	}
	var nf *store.ErrNotFound
	// Tier A — dynamic_agents. Persistence uses config.AgentDef's JSON
	// tags directly; safe to unmarshal into config.AgentDef.
	row, err := s.DynamicAgentGet(ctx, tenantID, name)
	if err == nil {
		var def config.AgentDef
		if uerr := json.Unmarshal(row.Definition, &def); uerr == nil {
			NormalizeAgentDef(&def)
			def.RemovedFields = config.RemovedFieldsInJSON(row.Definition)
			def.OwnerTenant = tenantID
			def.RegisteredSHA256 = registeredDigest(row.Definition)
			return def, true, nil
		}
	} else if !errors.As(err, &nf) {
		fault = err
	}
	// Tier B — substrate (agent_def_active overlay → agent_defs row).
	// Persistence uses mergedDef's snake_case JSON tags; must unmarshal
	// into a json-tagged adapter then convert.
	activeRow, err := s.AgentDefGetActive(ctx, tenantID, name)
	if err != nil {
		if fault == nil && !errors.As(err, &nf) {
			fault = err
		}
		return config.AgentDef{}, false, fault
	}
	// A retired def must never be served, even if the active pointer still
	// references it. The retire-of-active path now clears the pointer, so
	// this is defense-in-depth for legacy/corrupt rows (ActiveRetired) — a
	// run for a retired-but-active name falls through to static/none rather
	// than silently running a retired definition.
	if activeRow.Retired {
		return config.AgentDef{}, false, fault
	}
	def, ok = AgentFromDefRow(activeRow)
	if !ok {
		return config.AgentDef{}, false, fault
	}
	def.OwnerTenant = tenantID
	return def, true, fault
}

// registeredDigest identifies one dynamic_agents row's content. It is the
// stored bytes, not agents.Sign: that hash deliberately leaves out authority
// (scopes, the skills allowlist), and a registration changed to widen those is
// exactly the change a resume must notice.
func registeredDigest(definition []byte) string {
	sum := sha256.Sum256(definition)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// AgentFromDefRow is the definition one agent_defs row holds, exactly as Agent
// serves it when that row is the active version. It does not look at Retired:
// Agent never serves a retired version to a new run, but a run that started on
// a version keeps it when it resumes (resumePausedRun), retired or not.
// Malformed persistence JSON returns (zero, false).
func AgentFromDefRow(row store.AgentDefRow) (config.AgentDef, bool) {
	var sd SubstrateAgentDef
	if err := json.Unmarshal(row.Definition, &sd); err != nil {
		return config.AgentDef{}, false
	}
	def := sd.ToConfigDef()
	NormalizeAgentDef(&def)
	// What the row holds of a removed field (RFC GW P15): the field left
	// SubstrateAgentDef, so only the raw JSON shows it.
	def.RemovedFields = config.RemovedFieldsInJSON(row.Definition)
	// From the ROW, not the definition body: authorship is authority and is
	// deliberately not part of the persisted def (nor of its content hash), so
	// a def cannot claim it by containing it.
	def.OperatorAuthored = row.OperatorAuthored
	def.OwnerTenant = row.TenantID
	def.DefID = row.DefID
	return def, true
}

// SubstrateAgentDef mirrors the JSON shape `AgentDef.create` persists
// in `agent_defs.definition` (snake_case via the json tags on
// `mergedDef` in internal/tools/builtin/agentdef.go). The runtime
// consumer (`config.AgentDef`) carries ONLY yaml tags — unmarshalling
// substrate JSON directly into it silently drops every field because
// json.Unmarshal then matches against Go field names instead.
//
// This adapter + ToConfigDef is the seam. Kept in sync with
// `mergedDef`; TestAgentDef_DriftDetection in drift_test.go pins the
// field set so a future field added to mergedDef without a matching
// addition here fails the build.
type SubstrateAgentDef struct {
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
	// Code mirrors config.AgentDef.Code — the inline code-js body (RFC J).
	// Persisted in the agent_defs definition JSONB; "" = filesystem
	// fallback. Tag "code_body" matches mergedDef + AgentContent.
	Code   string `json:"code_body,omitempty"`
	Tier   string `json:"tier,omitempty"`
	Effort string `json:"effort,omitempty"`
	// Sampling: per-agent LLM sampling params (mirrors config.Sampling /
	// mergedDef). Pointer so substrate JSON persists nil (provider default)
	// vs an explicit temperature:0.0 (deterministic).
	Sampling *config.Sampling `json:"sampling,omitempty"`
	// Routing: how the provider and model are chosen at run start (mirrors
	// config.AgentDef.Routing / mergedDef).
	Routing *config.AgentRouting `json:"routing,omitempty"`
	// MemoryRerank: the agent's opt-in to the listwise search rerank (mirrors
	// config.AgentDef.MemoryRerank). Kept in sync with builtin.mergedDef.
	MemoryRerank *config.MemoryRerank `json:"memory_rerank,omitempty"`
	// MemoryUnits mirrors config.AgentDef.MemoryUnits. Kept in sync with builtin.mergedDef.
	MemoryUnits *bool `json:"memory_units,omitempty"`
	// Decision mirrors config.AgentDef.Decision. Kept in sync with builtin.mergedDef.
	Decision *config.AgentDecision `json:"decision,omitempty"`
	// ToolChoice (RFC DI): mirrors config.ToolChoice / mergedDef.
	ToolChoice *config.ToolChoice `json:"tool_choice,omitempty"`
	// OutputFormat (RFC DI): mirrors config.OutputFormat / mergedDef.
	OutputFormat *config.OutputFormat `json:"output_format,omitempty"`
	// Compaction: per-agent context-compaction settings (mirrors config.Compaction
	// / mergedDef).
	Compaction *config.Compaction `json:"compaction,omitempty"`
	// Transcription: the per-agent OCR / speech-to-text block (mirrors
	// config.AgentTranscription / mergedDef).
	Transcription *config.AgentTranscription `json:"transcription,omitempty"`
	// Speech: the per-agent text-to-speech block (mirrors config.AgentSpeech /
	// mergedDef).
	Speech *config.AgentSpeech `json:"speech,omitempty"`
	// Media: the per-agent media block (mirrors config.AgentMedia / mergedDef).
	Media *config.AgentMedia `json:"media,omitempty"`
	// PromptCache: the per-agent `prompt_cache:` block (RFC IL; mirrors
	// config.PromptCache / mergedDef). Not content-identifying.
	PromptCache *config.PromptCache `json:"prompt_cache,omitempty"`
	// Suggestions: the per-agent `suggestions:` block (RFC IS; mirrors
	// config.Suggestions / mergedDef). Not content-identifying.
	Suggestions *config.Suggestions `json:"suggestions,omitempty"`
	// Telemetry: the per-agent `telemetry:` block (mirrors config.AgentTelemetry
	// / mergedDef; RFC GG P3).
	Telemetry *config.AgentTelemetry `json:"telemetry,omitempty"`
	// HistoryPreload: the per-agent `history_preload:` block (mirrors
	// config.HistoryPreload / mergedDef; RFC HE F3).
	HistoryPreload *config.HistoryPreload `json:"history_preload,omitempty"`
	// Context: per-agent layered-context / retention block (mirrors config.Context
	// / mergedDef; RFC CR).
	Context          *config.Context `json:"context,omitempty"`
	MaxTokens        int             `json:"max_tokens,omitempty"`
	MaxContextTokens int             `json:"max_context_tokens,omitempty"` // RFC CJ; content-identifying
	MaxIterations    int             `json:"max_iterations,omitempty"`
	// UnboundedIterations lifts the MaxIterations soft-cap for an LLM agent
	// (interactive runs). Mirrors mergedDef; the drift test pins parity.
	UnboundedIterations bool `json:"unbounded_iterations,omitempty"`
	// MaxConcurrentChildren caps how many sub-agents this agent may
	// spawn in parallel via Agent.parallel_spawn. 0 = use runtime
	// default (DefaultMaxConcurrentChildren = 4). Mirrors the
	// config.AgentDef yaml field.
	MaxConcurrentChildren int `json:"max_concurrent_children,omitempty"`
	// RunTimeoutSeconds mirrors config.AgentDef.RunTimeoutSeconds — the
	// per-agent code-js wall-clock budget (RFC J). 0 = global default.
	RunTimeoutSeconds int    `json:"run_timeout_seconds,omitempty"`
	SystemPrompt      string `json:"system_prompt,omitempty"`
	// SystemPromptBase carries the pre-skill-bake snapshot when the
	// substrate write path (commit 3 of this PR) persisted it.
	// Read-side normalizers fall back to SystemPrompt when this is
	// empty (legacy rows that pre-date the write-side fix).
	SystemPromptBase string   `json:"system_prompt_base,omitempty"`
	Tools            []string `json:"tools,omitempty"`
	Skills           []string `json:"skills,omitempty"`
	Providers        []string `json:"providers,omitempty"`
	// SearchProviders mirrors config.AgentDef.SearchProviders (RFC BB) so a
	// runtime-authored agent's web-search fallback list survives the substrate
	// round-trip instead of being silently dropped before the run. Kept in sync
	// with builtin.mergedDef (the drift test pins it).
	SearchProviders  []string                          `json:"search_providers,omitempty"`
	Models           map[string][]config.TierCandidate `json:"models,omitempty"`
	MemoryScopes     []string                          `json:"memory_scopes,omitempty"`
	MemoryQuotaBytes int                               `json:"memory_quota_bytes,omitempty"`
	// SqlScopes / SqlQuotaBytes / HistoryScope / Volumes mirror config.AgentDef.
	// Without them a runtime-authored (or forked) agent came back DEFAULT-DENY
	// on its SQL-Memory, History and filesystem reach — the same class as the
	// F40 *_def_scopes gap. Kept in sync with builtin.mergedDef (the drift test
	// pins it).
	SqlScopes     []string `json:"sql_scopes,omitempty"`
	SqlQuotaBytes int      `json:"sql_quota_bytes,omitempty"`
	HistoryScope  []string `json:"history_scope,omitempty"`
	Volumes       []string `json:"volumes,omitempty"`
	// MemoryBackend mirrors config.AgentDef.MemoryBackend — the named
	// memory backend this agent routes through. RFC I MR-3b.
	MemoryBackend string `json:"memory_backend,omitempty"`
	// CoreBlocks / InheritCoreBlocks / MemoryInjectMaxTokens / MemoryProtocol
	// mirror config.AgentDef (RFC BL P1) so a runtime-authored agent's core-block
	// config survives the substrate round-trip instead of being dropped before
	// the run. Kept in sync with builtin.mergedDef (the drift test pins it).
	CoreBlocks            []config.CoreBlock `json:"core_blocks,omitempty"`
	InheritCoreBlocks     bool               `json:"inherit_core_blocks,omitempty"`
	MemoryInjectMaxTokens int                `json:"memory_inject_max_tokens,omitempty"`
	InjectToolGuide       bool               `json:"inject_tool_guide,omitempty"` // auto tool-guide/capabilities injection; content-identifying
	MemoryProtocol        bool               `json:"memory_protocol,omitempty"`
	Internal              bool               `json:"internal,omitempty"`             // maintenance plumbing; content-identifying
	MemoryConsolidation   bool               `json:"memory_consolidation,omitempty"` // RFC BL P2 grant
	RecallIncludeTurns    bool               `json:"recall_include_turns,omitempty"` // RFC DF grant
	RecallAttachTraces    bool               `json:"recall_attach_traces,omitempty"` // question-anchored grant
	MemoryIndexMaxBytes   int                `json:"memory_index_max_bytes,omitempty"`
	MemoryRoots           string             `json:"memory_roots,omitempty"`
	// RetryAttempts mirrors config.AgentDef.RetryAttempts — per-agent
	// same-provider retry budget override. *int so substrate JSON can
	// persist the operator-meaningful "force 0" intent as distinct
	// from "field not set" (use the tier default).
	RetryAttempts *int `json:"retry_attempts,omitempty"`
	// Channels / EvaluationScopes / Interruption mirror config.AgentDef so an
	// agent authored via the substrate (agentdef create/fork) round-trips a
	// COMPLETE interactive/multi-agent config, not just tool-bearing (F14).
	// Kept in sync with builtin.mergedDef (the drift test pins it).
	Channels         config.AgentChannelACL      `json:"channels,omitempty"`
	EvaluationScopes []string                    `json:"evaluation_scopes,omitempty"`
	Interruption     config.AgentInterruptionACL `json:"interruption,omitempty"`
	// CryptoScopes mirrors config.AgentDef.CryptoScopes. Kept in sync with
	// builtin.mergedDef: a key-scope grant that did not survive the read would
	// come back default-deny. Not part of content_sha256 (authority).
	CryptoScopes []string `json:"crypto_scopes,omitempty"`
	// RestoreScopes mirrors config.AgentDef.RestoreScopes (RFC HW). Kept in sync
	// with builtin.mergedDef, for the same reason. Not part of content_sha256.
	RestoreScopes []string `json:"restore_scopes,omitempty"`
	// ReleaseScopes mirrors config.AgentDef.ReleaseScopes (RFC IB). Kept in sync
	// with builtin.mergedDef, for the same reason. Not part of content_sha256.
	ReleaseScopes []string `json:"release_scopes,omitempty"`
	// ToolModes mirrors config.AgentDef.ToolModes (RFC GL). Kept in sync with
	// builtin.mergedDef: dropped on the read, a stored read-only agent would
	// come back holding Document or Path whole. Not part of content_sha256.
	ToolModes map[string]string `json:"tool_modes,omitempty"`
	// GitRemote mirrors config.AgentDef.GitRemote (RFC FB). Kept in sync
	// with builtin.mergedDef: dropped on the read, a stored agent's Git tool
	// would lose its network grant. Absent and [] both mean none, so a plain
	// omitempty list is enough here.
	GitRemote []string `json:"git_remote,omitempty"`
	// DocumentSync mirrors config.AgentDef.DocumentSync (RFC IC). Kept in sync
	// with builtin.mergedDef, for the same reason. Not part of content_sha256.
	DocumentSync []string `json:"document_sync,omitempty"`
	// Workspace mirrors config.AgentDef.Workspace (RFC GW). Kept in sync with
	// builtin.mergedDef: dropped on the read, a stored agent would lose its
	// workspace grant. nil grants nothing.
	Workspace *config.AgentWorkspace `json:"workspace,omitempty"`
	// Webhooks mirrors config.AgentDef.Webhooks (RFC HX). Kept in sync with
	// builtin.mergedDef: dropped on the read, a stored agent's Webhook tool
	// would lose its grant. Absent and [] both mean none. Not part of
	// content_sha256.
	Webhooks []string `json:"webhooks,omitempty"`
	// StatementMethods mirrors config.AgentDef.StatementMethods. Kept in sync
	// with builtin.mergedDef: dropped on the read, a stored code-js agent
	// would stamp every relation it writes manual.
	StatementMethods []string `json:"statement_methods,omitempty"`
	// Spawn mirrors config.AgentDef.Spawn (RFC HV). Kept in sync with
	// builtin.mergedDef: dropped on the read, a stored agent bound to some
	// children would come back able to start any. A pointer, because unset
	// (any child) and [] (none) differ.
	Spawn *config.SpawnList `json:"spawn,omitempty"`
	// F40: the *_def_scopes capability gates — the substrate-def slice of the
	// F14 closure, so a runtime-authored meta-agent's fork/schedule/etc.
	// authority survives the round-trip instead of defaulting to deny. The
	// drift test pins parity with builtin.mergedDef.
	// (The SkillDef def-scope gate was removed in RFC BA — see builtin.mergedDef;
	// the drift test pins that this struct stays in parity.)
	AgentDefScopes         []string `json:"agent_def_scopes,omitempty"`
	ScheduleDefScopes      []string `json:"schedule_def_scopes,omitempty"`
	A2AServerCardDefScopes []string `json:"a2a_server_card_def_scopes,omitempty"`
	A2AAgentDefScopes      []string `json:"a2a_agent_def_scopes,omitempty"`
	// VolumeDefScopes (RFC AH Phase 2a) — the dynamic-volume slice of the
	// F40 closure, so a runtime-authored ensemble launcher's volume
	// authority survives the round-trip instead of defaulting to deny.
	VolumeDefScopes []string `json:"volume_def_scopes,omitempty"`
	// DesignDefScopes (RFC HM Amendment 4 §A4.9) — the stored-design slice
	// of the F40 closure: a runtime-authored agent's design authority
	// survives the round-trip instead of defaulting to deny.
	DesignDefScopes []string `json:"design_def_scopes,omitempty"`
	// AllowOverrides mirrors config.AgentDef.AllowOverrides. Kept in sync with
	// builtin.mergedDef: a lock that did not survive the read would come back
	// open.
	AllowOverrides *bool `json:"allow_overrides,omitempty"`
	// EphemeralVolumes mirrors config.AgentDef.EphemeralVolumes. Kept in sync
	// with builtin.mergedDef: a read that dropped it would hand the agent
	// write access to its run's scratch volumes.
	EphemeralVolumes string `json:"ephemeral_volumes,omitempty"`
	// Retention mirrors config.AgentDef.Retention. Kept in sync with
	// builtin.mergedDef: a mode that did not survive the read would store
	// what it promised not to.
	Retention string `json:"retention,omitempty"`
	// Hooks / ToolHooks mirror config.AgentDef / builtin.mergedDef.
	Hooks     hooks.EventHooks `json:"hooks,omitempty"`
	ToolHooks hooks.ToolHooks  `json:"tool_hooks,omitempty"`
}

// ToConfigDef projects the substrate JSON shape onto config.AgentDef
// for the runtime to consume. Pure data shuffling; no normalization
// happens here (NormalizeAgentDef is called afterward by Agent).
// SubstrateAgentDefFromConfig is the inverse of ToConfigDef: it lifts an
// operator's static `agents:` entry into the substrate wire shape.
//
// It exists so the Library can hand the UI ONE shape for both static and
// runtime-authored agents. That surface used to carry a hand-maintained third
// mirror of this struct, which drifted to 19 of 46 fields — `sql_scopes`,
// `history_scope`, `memory_consolidation`, `internal`, the *_def_scopes gates
// and eighteen more were simply absent from the wire, so an operator inspecting
// a static agent could not see half of what it was allowed to do. A converter
// plus this struct means there is nothing left to drift.
//
// Three AgentDef fields are deliberately absent from SubstrateAgentDef and so
// cannot be carried: SystemPromptFile (a load-time path; a runtime def has no
// filesystem), DisableContext (load-time — it bakes into Tools before anything
// resolves), and SkillDefScopes (a removed-field tombstone, RFC BA). The
// round-trip test names each one.
func SubstrateAgentDefFromConfig(def config.AgentDef) SubstrateAgentDef {
	return SubstrateAgentDef{
		Provider:               def.Provider,
		Model:                  def.Model,
		Code:                   def.Code,
		Tier:                   def.Tier,
		Effort:                 def.Effort,
		Sampling:               def.Sampling,
		Routing:                def.Routing,
		ToolChoice:             def.ToolChoice,
		OutputFormat:           def.OutputFormat,
		Compaction:             def.Compaction,
		Transcription:          def.Transcription.Clone(),
		Speech:                 def.Speech.Clone(),
		Media:                  def.Media.Clone(),
		PromptCache:            def.PromptCache.Clone(),
		Suggestions:            def.Suggestions.Clone(),
		Telemetry:              def.Telemetry.Clone(),
		HistoryPreload:         def.HistoryPreload.Clone(),
		Context:                def.Context,
		MaxTokens:              def.MaxTokens,
		MaxContextTokens:       def.MaxContextTokens,
		MaxIterations:          def.MaxIterations,
		UnboundedIterations:    def.UnboundedIterations,
		MaxConcurrentChildren:  def.MaxConcurrentChildren,
		RunTimeoutSeconds:      def.RunTimeoutSeconds,
		SystemPrompt:           def.SystemPrompt,
		SystemPromptBase:       def.SystemPromptBase,
		Tools:                  def.Tools,
		Skills:                 def.Skills,
		Providers:              def.Providers,
		SearchProviders:        def.SearchProviders,
		Models:                 def.Models,
		MemoryScopes:           def.MemoryScopes,
		MemoryQuotaBytes:       def.MemoryQuotaBytes,
		SqlScopes:              def.SqlScopes,
		SqlQuotaBytes:          def.SqlQuotaBytes,
		HistoryScope:           def.HistoryScope,
		Volumes:                def.Volumes,
		MemoryBackend:          def.MemoryBackend,
		CoreBlocks:             def.CoreBlocks,
		InheritCoreBlocks:      def.InheritCoreBlocks,
		MemoryInjectMaxTokens:  def.MemoryInjectMaxTokens,
		InjectToolGuide:        def.InjectToolGuide,
		MemoryProtocol:         def.MemoryProtocol,
		Internal:               def.Internal,
		MemoryConsolidation:    def.MemoryConsolidation,
		RecallIncludeTurns:     def.RecallIncludeTurns,
		RecallAttachTraces:     def.RecallAttachTraces,
		MemoryRerank:           config.MergeMemoryRerank(nil, def.MemoryRerank),
		MemoryUnits:            copyBoolPtr(def.MemoryUnits),
		Decision:               def.Decision.Clone(),
		MemoryIndexMaxBytes:    def.MemoryIndexMaxBytes,
		MemoryRoots:            def.MemoryRoots,
		RetryAttempts:          def.RetryAttempts,
		Channels:               def.Channels,
		EvaluationScopes:       def.EvaluationScopes,
		CryptoScopes:           def.CryptoScopes,
		RestoreScopes:          def.RestoreScopes,
		ReleaseScopes:          def.ReleaseScopes,
		ToolModes:              def.ToolModes,
		GitRemote:              def.GitRemote,
		DocumentSync:           def.DocumentSync,
		Workspace:              def.Workspace.Clone(),
		Webhooks:               def.Webhooks,
		StatementMethods:       def.StatementMethods,
		Spawn:                  config.CloneSpawn(def.Spawn),
		Interruption:           def.Interruption,
		AgentDefScopes:         def.AgentDefScopes,
		ScheduleDefScopes:      def.ScheduleDefScopes,
		A2AServerCardDefScopes: def.A2AServerCardDefScopes,
		A2AAgentDefScopes:      def.A2AAgentDefScopes,
		VolumeDefScopes:        def.VolumeDefScopes,
		DesignDefScopes:        def.DesignDefScopes,
		AllowOverrides:         copyBoolPtr(def.AllowOverrides),
		EphemeralVolumes:       def.EphemeralVolumes,
		Retention:              def.Retention,
		Hooks:                  def.Hooks,
		ToolHooks:              def.ToolHooks,
	}
}

func (s SubstrateAgentDef) ToConfigDef() config.AgentDef {
	return config.AgentDef{
		Provider:              s.Provider,
		Model:                 s.Model,
		Code:                  s.Code,
		Tier:                  s.Tier,
		Effort:                s.Effort,
		Sampling:              s.Sampling,
		Routing:               s.Routing,
		ToolChoice:            s.ToolChoice,
		OutputFormat:          s.OutputFormat,
		Compaction:            s.Compaction,
		Transcription:         s.Transcription.Clone(),
		Speech:                s.Speech.Clone(),
		Media:                 s.Media.Clone(),
		PromptCache:           s.PromptCache.Clone(),
		Suggestions:           s.Suggestions.Clone(),
		Telemetry:             s.Telemetry.Clone(),
		HistoryPreload:        s.HistoryPreload.Clone(),
		Context:               s.Context,
		MaxTokens:             s.MaxTokens,
		MaxContextTokens:      s.MaxContextTokens,
		MaxIterations:         s.MaxIterations,
		UnboundedIterations:   s.UnboundedIterations,
		MaxConcurrentChildren: s.MaxConcurrentChildren,
		RunTimeoutSeconds:     s.RunTimeoutSeconds,
		SystemPrompt:          s.SystemPrompt,
		SystemPromptBase:      s.SystemPromptBase,
		Tools:                 s.Tools,
		Skills:                s.Skills,
		Providers:             s.Providers,
		SearchProviders:       s.SearchProviders,
		Models:                s.Models,
		MemoryScopes:          s.MemoryScopes,
		MemoryQuotaBytes:      s.MemoryQuotaBytes,
		MemoryBackend:         s.MemoryBackend,
		// Surface the capability gates to the policy layer, or the run resolves
		// them as empty = default-deny.
		SqlScopes:     s.SqlScopes,
		SqlQuotaBytes: s.SqlQuotaBytes,
		HistoryScope:  s.HistoryScope,
		Volumes:       s.Volumes,
		// RFC BL P1 core memory blocks.
		CoreBlocks:            s.CoreBlocks,
		InheritCoreBlocks:     s.InheritCoreBlocks,
		MemoryInjectMaxTokens: s.MemoryInjectMaxTokens,
		InjectToolGuide:       s.InjectToolGuide,
		MemoryProtocol:        s.MemoryProtocol,
		Internal:              s.Internal,
		MemoryConsolidation:   s.MemoryConsolidation,
		RecallIncludeTurns:    s.RecallIncludeTurns,
		RecallAttachTraces:    s.RecallAttachTraces,
		MemoryRerank:          config.MergeMemoryRerank(nil, s.MemoryRerank),
		MemoryUnits:           copyBoolPtr(s.MemoryUnits),
		Decision:              s.Decision.Clone(),
		MemoryIndexMaxBytes:   s.MemoryIndexMaxBytes,
		MemoryRoots:           s.MemoryRoots,
		RetryAttempts:         s.RetryAttempts,
		Channels:              s.Channels,
		EvaluationScopes:      s.EvaluationScopes,
		CryptoScopes:          s.CryptoScopes,
		RestoreScopes:         s.RestoreScopes,
		ReleaseScopes:         s.ReleaseScopes,
		ToolModes:             s.ToolModes,
		GitRemote:             s.GitRemote,
		DocumentSync:          s.DocumentSync,
		Workspace:             s.Workspace.Clone(),
		Webhooks:              s.Webhooks,
		StatementMethods:      s.StatementMethods,
		Spawn:                 config.CloneSpawn(s.Spawn),
		Interruption:          s.Interruption,
		// F40: surface the capability gates to the policy layer so a
		// runtime-authored meta-agent's AgentDef/Schedule/etc. scopes apply.
		AgentDefScopes:         s.AgentDefScopes,
		ScheduleDefScopes:      s.ScheduleDefScopes,
		A2AServerCardDefScopes: s.A2AServerCardDefScopes,
		A2AAgentDefScopes:      s.A2AAgentDefScopes,
		VolumeDefScopes:        s.VolumeDefScopes,
		DesignDefScopes:        s.DesignDefScopes,
		AllowOverrides:         copyBoolPtr(s.AllowOverrides),
		EphemeralVolumes:       s.EphemeralVolumes,
		Retention:              s.Retention,
		Hooks:                  s.Hooks,
		ToolHooks:              s.ToolHooks,
	}
}

// NormalizeAgentDef applies the boot-time normalization chain that
// `config.LoadConfig` / `resolveSkills` applied to statically-yaml-
// defined agents. Called by Agent() on every dynamic-load path before
// returning, so substrate-resolved agents reach the runtime with the
// same effective shape as yaml-resolved ones.
//
// Steps (each is idempotent under the static cfg path — re-applying
// them to a static cfg.AgentDef is a no-op):
//
//  1. SystemPromptBase invariant — fills SystemPromptBase from
//     SystemPrompt when empty. `resolveSkills` sets this at boot for
//     any yaml agent that lists skills, capturing the pre-skill-bake
//     snapshot for resolveSkillBodiesForRun to rebuild from. Agents
//     resolved at runtime never go through resolveSkills, so without
//     this normalization the rebuild starts from "" and concatenates
//     the skill body — silently replacing the agent's instructions.
//     See PR #186 for the production bug + the symptom.
//
// Future normalizers go here. Each MUST be idempotent under the
// static cfg path (so re-applying to an already-normalized agent is a
// no-op) and MUST mirror exactly what the equivalent boot-time helper
// does for yaml-defined agents.
func NormalizeAgentDef(def *config.AgentDef) {
	if def.SystemPromptBase == "" {
		def.SystemPromptBase = def.SystemPrompt
	}
	// 2. Context default-add — config load gives every yaml agent the
	//    Context tool (unless disable_context). A runtime-created agent
	//    never passes through load, so it ran without Context: no
	//    introspection, no tool call formats, no scope report, and none of
	//    the help the dispatcher derives from holding it. Applied here, at
	//    resolve time, rather than written into the stored definition: the
	//    stored tools list is the fork ceiling and is content-identifying.
	//    Calc, the other default tool, is not added here: it is added where a
	//    run's toolset is built (config.EffectiveTools), for static agents too.
	config.AddContextToolDefault(def)
}

// copyBoolPtr copies an optional bool so a converted def never aliases its source.
func copyBoolPtr(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}
