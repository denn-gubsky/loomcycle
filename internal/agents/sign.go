// sign.go — deterministic SHA-256 signing of an agent's content
// fields. Used by AgentDef set/fork to persist content_sha256 on
// every row, by the CLI `loomcycle hash agent <path>` subcommand
// for operator CI, and by the AgentDef `verify` op to answer "is
// this hash deployed?" without re-fetching the full Definition.
//
// The hash basis is documented + stable: same input bytes always
// produce the same hash, across loomcycle versions and platforms.
// The single source of truth for the algorithm is this file — the
// CLI helper and the in-process row writer both call Sign(), so
// the producer side and the verifier side never drift.
//
// What gets hashed (content-only — NOT metadata or identity):
//
//	name, description, system_prompt, tools, model,
//	provider, tier, effort, sampling, max_tokens, max_iterations,
//	max_concurrent_children, code_body, providers, models, memory_scopes,
//	memory_quota_bytes, memory_backend, channels, evaluation_scopes,
//	interruption
//
// RFC BA — `skills:` is EXCLUDED. It was repurposed from an exact-name
// bundle list (content) into a per-agent pattern ALLOWLIST (authority: an
// ACL governing which skills the agent may list/use/author). Authority is
// not content — hashing it would make two agents that differ only in their
// skill-access policy mint distinct content hashes, and it does not describe
// the agent's authored behavior. This matches the *_def_scopes exclusion.
//
// Explicitly excluded (would defeat the "did the content change?"
// question): def_id, version, parent_def_id, created_at,
// created_by_agent_id, created_by_run_id, retired,
// bootstrapped_from_static.
//
// Also excluded — the *tool-capability* ACLs that gate which substrate
// tools an agent may CALL but are NOT part of its authored definition:
//
//	agent_def_scopes (and the other *_def_scopes gates), crypto_scopes,
//	restore_scopes, release_scopes, document_sync
//
// crypto_scopes (the Crypto tool's key-scope grant) round-trips through
// `AgentDef set` and the MD loader like evaluation_scopes, but it is classed
// with the *_def_scopes gates: authority over keys, not authored behaviour, and
// a fork that only changes it must not look like new content.
//
// tool_modes (RFC GL: a granted tool narrowed to its read operations) is
// excluded for the same reason: it narrows authority over the store a tool
// reaches, it does not change what the agent was written to do, and keeping
// it out leaves every existing definition's hash byte-stable.
//
// prompt_cache (RFC IL Q7) is excluded too: it decides what the provider is
// asked to cache, which changes what a run costs and never what it answers.
// So is suggestions (RFC IS): a call made after a turn, never part of one.
//
// These are operator-yaml-only declarations resolved at boot; the in-DB
// agent_defs row never stores them, so hashing them would make a
// YAML-loaded agent and the same agent pushed via the substrate diverge.
//
// F14 (channels / evaluation_scopes / interruption): these three WERE
// excluded for the same round-trip reason, but they now DO round-trip
// through `AgentDef set` (mergedDef → agent_defs.definition JSONB) and
// through the MD loader (agents.Agent), so they are part of the hash on
// BOTH paths. The hash basis MUST match the closed set of fields that
// round-trip both paths — and these three now do. Empty values still
// omit (pointer/omitempty + normalize collapse), so every pre-F14 row
// without these fields hashes byte-identically.
//
// Canonical encoding rules:
//   - Go's encoding/json renders struct fields in declaration order
//     (stable across Go versions) and map keys in sorted order
//     (since Go 1.12) — these two properties give us a deterministic
//     byte sequence without an external JCS library.
//   - Empty slices and maps normalise to nil before encoding so the
//     `omitempty` tags collapse them out. An agent with `tools: []`
//     hashes identically to one with no `tools` key at all.
//   - system_prompt is trimmed of trailing whitespace; CR/LF line
//     endings normalise to LF. (Editor drift is the biggest unforced-
//     error source — operators who edit MDs in Windows-line-ending
//     editors would otherwise see spurious drift.)
//   - String slices preserve declaration order (semantic order
//     matters for tools, skills, providers).
//
// Output: "sha256:" + 64 lowercase hex chars. The prefix matches
// Docker's image-digest convention and leaves room for future algos
// (e.g. "sha512:" or "blake3:") without breaking parsers that split
// on the colon.
package agents

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/hooks"
)

// AgentContent is the closed set of fields that participate in the
// content-hash. Field order matches the json tags' alphabetical
// order so the underlying JSON encoding is stable (Go encoding/json
// emits struct fields in declaration order; declaring them in tag-
// alphabetical order keeps the canonical form independent of any
// future field reordering for readability).
//
// Tag order matters; do NOT reorder without bumping the hash-format
// version on every existing row + re-running the backfill.
type AgentContent struct {
	// Channels is the Channel-tool ACL (F14). Pointer + omitempty so an
	// agent without a channels block omits the key entirely — an empty
	// AgentChannelACL is a VALUE struct that would serialise as
	// `"channels":{}` and change every pre-F14 row's hash; normalize()
	// collapses an all-empty pointer back to nil so both the
	// no-channels-agent and the substrate-read path (`"channels":{}` in the
	// persisted def) hash identically to before. Tag "channels" sorts
	// first (before code_body).
	Channels *AgentChannelACL `json:"channels,omitempty"`
	// CodeBody is the inline code-js orchestrator source (RFC J). Empty
	// for every LLM agent and for filesystem-backed static code agents
	// (whose body lives on disk, not in the definition) — so with
	// omitempty it serialises away and every pre-existing row hashes
	// byte-for-byte as before. NOT run through normalizeText: JS
	// whitespace/CRLF is semantically load-bearing and must match the
	// operator's `loomcycle hash agent` CI. Tag "code_body" sorts between
	// channels and compaction, preserving the alphabetical order.
	CodeBody string `json:"code_body,omitempty"`
	// Compaction is the per-agent context-compaction block (mirrors
	// config.Compaction; the agents package stays config-free). Content-
	// identifying — a fork that only changes a compaction field mints a distinct
	// content_sha256. Pointer + omitempty + normalize-collapse so a no-compaction
	// agent omits the key and hashes byte-identical to pre-feature rows. Tag
	// "compaction" sorts between code_body and description.
	Compaction *Compaction `json:"compaction,omitempty"`
	// Context is the per-agent layered-context / retention block (mirrors
	// config.Context; RFC CR). Content-identifying — a fork that only changes a
	// context field (e.g. append→recap) mints a distinct content_sha256. Pointer
	// + omitempty + normalize-collapse so an append-mode/no-context agent omits
	// the key and hashes byte-identical to pre-feature rows. Tag "context" sorts
	// between compaction and core_blocks.
	Context *Context `json:"context,omitempty"`
	// CoreBlocks is the RFC BL P1 core-memory-block attachment list. Content-
	// identifying: a fork that changes an attached block's scope/limit/read-only
	// (or adds/removes a block) mints a distinct content_sha256. omitempty +
	// normalize-collapse keep pre-feature rows byte-identical. Tag "core_blocks"
	// sorts between compaction and description.
	CoreBlocks []CoreBlock `json:"core_blocks,omitempty"`
	// Decision (decision, between core_blocks and description) is
	// content-identifying: it decides which model answers the agent's Decision
	// calls, so two agents differing only there are not the same agent.
	Decision    *Decision `json:"decision,omitempty"`
	Description string    `json:"description,omitempty"`
	Effort      string    `json:"effort,omitempty"`
	// EvaluationScopes / Interruption are the remaining interactive/
	// multi-agent ACL fields (F14). evaluation_scopes is a slice (nil →
	// omitted); interruption is a pointer for the same empty-struct reason
	// as Channels above. Tags sort between effort and max_concurrent_children.
	EvaluationScopes []string `json:"evaluation_scopes,omitempty"`
	// HistoryScope is the History-tool owner-scope gate. Content-identifying
	// like MemoryScopes: a fork that changes only which chats the agent may
	// read must mint a distinct content_sha256, not dedup as identical content.
	// omitempty keeps an agent that never sets it byte-stable against
	// pre-feature rows. Tag "history_scope" sorts between evaluation_scopes and
	// inherit_core_blocks (declaration order = JSON emit order = hash input).
	HistoryScope []string `json:"history_scope,omitempty"`
	// HistoryPreload is the per-agent history_preload block (mirrors
	// config.HistoryPreload; RFC HE F3). Content-identifying: an agent whose
	// new chats start knowing the user's recent ones is not the same agent.
	// Pointer + omitempty so an agent without it hashes byte-identical to
	// pre-feature rows. Unlike the sibling blocks an EMPTY block is NOT
	// collapsed: `history_preload: {}` turns the preload on.
	HistoryPreload *HistoryPreload `json:"history_preload,omitempty"`
	// Hooks / ToolHooks are the agent's hooks — content: two agents gated
	// differently are not the same agent.
	Hooks     hooks.EventHooks `json:"hooks,omitempty"`
	ToolHooks hooks.ToolHooks  `json:"tool_hooks,omitempty"`
	// InheritCoreBlocks (RFC BL P1) is content-identifying — a fork that flips
	// it must mint a distinct hash. bool + omitempty keeps pre-feature rows
	// byte-identical. Tag "inherit_core_blocks" sorts between evaluation_scopes
	// and interruption.
	InheritCoreBlocks bool `json:"inherit_core_blocks,omitempty"`
	// InjectToolGuide opts the agent into automatic runtime-knowledge injection
	// (the {{tool:Context.capabilities}} + {{tool:Context.guide}} placeholders are
	// implicitly appended at prompt assembly). It changes what every run of this
	// def is TOLD — behaviour, not authority — so it is content-identifying, like
	// memory_protocol/internal and unlike the *_def_scopes gates. Its tag sorts
	// between inherit_core_blocks and internal, so it is declared here to keep the
	// alphabetical invariant (declaration order = JSON emit order = the hash
	// input); omitempty keeps every pre-feature row byte-identical.
	InjectToolGuide bool `json:"inject_tool_guide,omitempty"`
	// Internal marks the agent as the runtime's own maintenance plumbing, which
	// changes what happens to every run's SESSION (excluded from memory
	// consolidation, hidden from the chat listing). That is behaviour, not
	// authority — an internal agent can do nothing more or less than it otherwise
	// could — so unlike the *_def_scopes gates and the `skills:` allowlist it is
	// content-identifying, alongside MemoryConsolidation and UnboundedIterations.
	// A fork that flips it mints a distinct content_sha256, which is right: the
	// two defs behave differently.
	//
	// Its tag sorts between inherit_core_blocks and interruption, so it is
	// declared here to keep the alphabetical invariant (declaration order = JSON
	// emit order = the hash input); omitempty keeps every pre-feature row
	// byte-identical, since a false bool emits no key at all.
	//
	// Not mirrored on agents.Agent (MD frontmatter), deliberately: `internal:` is
	// an operator decision about the runtime's own plumbing, not something a
	// discovered agent file declares about itself — the same posture as
	// unbounded_iterations, which has no loader mirror either.
	Internal              bool                  `json:"internal,omitempty"`
	Interruption          *AgentInterruptionACL `json:"interruption,omitempty"`
	MaxConcurrentChildren int                   `json:"max_concurrent_children,omitempty"`
	MaxContextTokens      int                   `json:"max_context_tokens,omitempty"` // RFC CJ — per-agent context window; content-identifying
	MaxIterations         int                   `json:"max_iterations,omitempty"`
	MaxTokens             int                   `json:"max_tokens,omitempty"`
	// Media is the per-agent media block (mirrors config.AgentMedia).
	// Content-identifying: which profiles the agent may use and its caps
	// change what its runs make and spend. Pointer + omitempty +
	// normalize-collapse so an agent without it hashes as before. Tag "media"
	// sorts between max_tokens and memory_backend.
	Media         *Media `json:"media,omitempty"`
	MemoryBackend string `json:"memory_backend,omitempty"`
	// MemoryConsolidation is the RFC BL P2 capability grant, content-identifying
	// like MemoryProtocol. Its tag sorts between memory_backend and
	// memory_index_max_bytes, so it is declared here to keep the alphabetical
	// invariant (declaration order = JSON emit order = the hash input); omitempty
	// keeps an agent that never sets it byte-stable against pre-feature rows.
	MemoryConsolidation bool `json:"memory_consolidation,omitempty"`
	// RecallIncludeTurns is the RFC DF grant: recall attaches each fact's
	// originating turn for this agent, without the model asking. Content-identifying
	// like MemoryConsolidation — it changes what the agent SEES on every recall, so
	// two agents differing only in this are not the same agent.
	RecallIncludeTurns bool `json:"recall_include_turns,omitempty"`

	// RecallAttachTraces is the question-anchored grant. Content-identifying for the
	// same reason its sibling is: it changes what the model is shown, so two agents
	// differing only here are not the same agent.
	RecallAttachTraces bool `json:"recall_attach_traces,omitempty"`
	// MemoryIndexMaxBytes / MemoryInjectMaxTokens / MemoryProtocol / MemoryRoots
	// (RFC BL P1) are content-identifying. Tags are kept in alphabetical order:
	// memory_index_max_bytes < memory_inject_max_tokens < memory_protocol, and
	// memory_roots sorts between memory_quota_bytes and memory_scopes.
	// MemoryRerank (memory_rerank, between memory_quota_bytes and memory_roots) is
	// content-identifying too: it changes what every search the agent makes
	// returns, so two agents differing only there are not the same agent.
	MemoryIndexMaxBytes   int                        `json:"memory_index_max_bytes,omitempty"`
	MemoryInjectMaxTokens int                        `json:"memory_inject_max_tokens,omitempty"`
	MemoryProtocol        bool                       `json:"memory_protocol,omitempty"`
	MemoryQuotaBytes      int                        `json:"memory_quota_bytes,omitempty"`
	MemoryRerank          *MemoryRerank              `json:"memory_rerank,omitempty"`
	MemoryRoots           string                     `json:"memory_roots,omitempty"`
	MemoryScopes          []string                   `json:"memory_scopes,omitempty"`
	MemoryUnits           *bool                      `json:"memory_units,omitempty"`
	Model                 string                     `json:"model,omitempty"`
	Models                map[string][]TierCandidate `json:"models,omitempty"`
	Name                  string                     `json:"name,omitempty"`
	// OutputFormat (RFC DI) is content-identifying: a fork that changes only
	// the answer's schema is a different definition. Tag "output_format" sorts
	// between name and provider; omitempty keeps pre-feature rows byte-stable.
	OutputFormat *OutputFormat `json:"output_format,omitempty"`
	Provider     string        `json:"provider,omitempty"`
	Providers    []string      `json:"providers,omitempty"`
	// SearchProviders is the per-agent web-search fallback list (RFC BB) —
	// content-identifying like Providers (a fork that changes it must mint a
	// distinct content_sha256). omitempty keeps pre-feature rows byte-stable;
	// normalize() collapses an empty slice to nil.
	SearchProviders []string `json:"search_providers,omitempty"`
	// Routing (RFC EI P4) is content-identifying, like Sampling: a fork that
	// only turns on queue-aware routing must mint a distinct content_sha256.
	// Pointer + omitempty so an agent without one hashes byte-identical to
	// pre-feature rows; normalize() collapses an empty block to nil.
	Routing *Routing `json:"routing,omitempty"`
	// Sampling is the per-agent LLM sampling block (mirrors config.Sampling;
	// the agents package stays config-free, so it's a local type). Content-
	// identifying: a fork that only changes temperature must mint a distinct
	// content_sha256. Pointer + omitempty so a no-sampling agent omits the key
	// and hashes byte-identical to pre-feature rows; normalize() collapses an
	// all-nil pointer back to nil. Tag "sampling" sorts between providers and
	// system_prompt.
	//
	// (RFC BA: `skills:` is deliberately NOT a field here — it is the agent's
	// pattern-allowlist ACL, excluded from the hash. See the package doc.)
	Sampling *Sampling `json:"sampling,omitempty"`
	// Speech is the per-agent text-to-speech block (mirrors config.AgentSpeech).
	// Content-identifying: whether the agent may speak and how much changes
	// what its runs do and spend. Pointer + omitempty + normalize-collapse so
	// an agent without it hashes byte-identical to pre-feature rows. Tag
	// "speech" sorts between sampling and sql_quota_bytes.
	Speech *Speech `json:"speech,omitempty"`
	// SqlQuotaBytes / SqlScopes are the SQL-Memory ACL + per-scope byte cap —
	// content-identifying siblings of MemoryQuotaBytes / MemoryScopes, for the
	// same reason. omitempty keeps pre-feature rows byte-stable. Tags sort
	// between sampling/search_providers and system_prompt.
	//
	// (`volumes:` is deliberately NOT a field here, for BYTE-STABILITY — the
	// same reason the F40 *_def_scopes gates are excluded. Static agents that
	// declare `volumes:` already exist in the wild, and AgentContent is built
	// from static yaml too (staticToMergedDef → signFromMergedDef, and
	// FromYAMLAgent for `loomcycle hash agent`), so adding it here re-hashes
	// every such agent and invalidates any recorded verify-or-fork hash with no
	// migration path. sql_scopes / history_scope cost nothing by comparison
	// because no existing agent carries them.
	//
	// NOT because a volume name "resolves differently per host": that is true
	// of `tools` (an mcp__* name resolves against the operator's mounted
	// servers), `model`/`tier` (operator provider config) and `memory_scopes`
	// too, and all of those ARE hashed. The hash covers the definition TEXT,
	// not what it resolves to — two hosts declaring `volumes: [workspace]`
	// hash identically either way.
	//
	// The tradeoff this buys: a create/fork that changes ONLY an unhashed
	// field would dedup against the active row and silently hand back the old
	// definition. builtin.unhashedCapabilityTags closes that at the dedup
	// probe instead; keep the two in sync (a drift test pins it).
	SqlQuotaBytes int      `json:"sql_quota_bytes,omitempty"`
	SqlScopes     []string `json:"sql_scopes,omitempty"`
	SystemPrompt  string   `json:"system_prompt,omitempty"`
	// Telemetry is the per-agent telemetry block (mirrors
	// config.AgentTelemetry; RFC GG P3). Content-identifying: an agent that
	// opts out of content capture keeps its runs' content off every span.
	// Pointer + omitempty + normalize-collapse so an agent without it hashes
	// byte-identical to pre-feature rows. Tag "telemetry" sorts between
	// system_prompt and tier.
	Telemetry *Telemetry `json:"telemetry,omitempty"`
	Tier      string     `json:"tier,omitempty"`
	// ToolChoice (RFC DI) is content-identifying, like Sampling: a fork that
	// only changes which tool the model must call must mint a distinct
	// content_sha256. Pointer + omitempty so an agent without one hashes
	// byte-identical to pre-feature rows. Tag "tool_choice" sorts between tier
	// and tools.
	ToolChoice *ToolChoice `json:"tool_choice,omitempty"`
	// Tools is the agent's tool allowlist (the capability ceiling). Tag
	// "tools" sorts between tier and unbounded_iterations.
	Tools []string `json:"tools,omitempty"`
	// Transcription is the per-agent OCR / speech-to-text block (mirrors
	// config.AgentTranscription). Content-identifying: whether the agent OCRs
	// and how much it may transcribe changes what its runs do and spend.
	// Pointer + omitempty + normalize-collapse so an agent without it hashes
	// byte-identical to pre-feature rows. Tag "transcription" sorts between
	// tools and unbounded_iterations.
	Transcription *Transcription `json:"transcription,omitempty"`
	// UnboundedIterations is content-identifying (like MaxIterations): a fork
	// that only flips it must get a distinct content_sha256, not silently
	// dedup (cf. F14). omitempty keeps pre-existing rows byte-identical.
	UnboundedIterations bool `json:"unbounded_iterations,omitempty"`
}

// Sign returns "sha256:" + the lowercase-hex SHA-256 of the canonical
// JSON encoding of c. Always returns a 71-character string
// ("sha256:" + 64 hex chars). Deterministic: equal AgentContent values
// always produce equal hashes; equal hashes imply equal canonical
// bytes (collision-resistant per SHA-256).
//
// Safe to call on a zero-value AgentContent — returns the hash of "{}".
func Sign(c AgentContent) string {
	normalize(&c)
	// Note: json.Marshal on a struct emits fields in declaration order,
	// and on a map emits keys in sorted order. Both are stable since
	// Go 1.12.
	buf, err := json.Marshal(c)
	if err != nil {
		// json.Marshal on a struct of basic types + string slices +
		// string maps cannot fail under normal conditions. If it ever
		// did, returning the zero-bytes hash is more useful than
		// panicking — callers can spot the sentinel and investigate.
		buf = []byte("{}")
	}
	sum := sha256.Sum256(buf)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// normalize collapses zero-equivalent values so an agent declared
// with `skills: []` hashes identically to one with no `skills` key.
// Also normalises trailing whitespace + line endings on long string
// fields where editor drift would otherwise cause spurious mismatch.
func normalize(c *AgentContent) {
	// Empty slices → nil. The encoding/json behaviour difference between
	// []string{} (emits "[]") and []string(nil) (omitted via omitempty)
	// is the load-bearing detail here.
	if len(c.Tools) == 0 {
		c.Tools = nil
	}
	if len(c.MemoryScopes) == 0 {
		c.MemoryScopes = nil
	}
	if len(c.Providers) == 0 {
		c.Providers = nil
	}
	if len(c.SearchProviders) == 0 {
		c.SearchProviders = nil
	}
	if len(c.Models) == 0 {
		c.Models = nil
	}
	if len(c.EvaluationScopes) == 0 {
		c.EvaluationScopes = nil
	}
	if len(c.HistoryScope) == 0 {
		c.HistoryScope = nil
	}
	if len(c.SqlScopes) == 0 {
		c.SqlScopes = nil
	}
	if len(c.CoreBlocks) == 0 {
		c.CoreBlocks = nil
	}
	// F14: collapse an all-empty channels/interruption pointer to nil so it
	// omits. CRITICAL for backward-compat + path convergence: a no-channels
	// agent (signFromMergedDef passes nil OR an empty struct) and the
	// substrate-read path (FromOverlay unmarshals `"channels":{}` from the
	// persisted def into a non-nil &{}) must both collapse to nil → no
	// "channels" key → byte-identical to every pre-F14 row. Only an agent
	// that actually sets publish/subscribe (or an interruption field)
	// contributes to the hash.
	if c.Channels != nil && len(c.Channels.Publish) == 0 && len(c.Channels.Subscribe) == 0 && len(c.Channels.Listen) == 0 {
		c.Channels = nil
	}
	if c.Interruption != nil && !c.Interruption.Enabled && len(c.Interruption.Kinds) == 0 && c.Interruption.MaxPending == 0 {
		c.Interruption = nil
	}
	// Collapse an all-nil Sampling pointer to nil so a `"sampling":{}` (e.g. a
	// substrate read of a no-sampling def) hashes identically to a pre-feature
	// row. A meaningful temperature:0.0 is a non-nil *float64 and is preserved.
	if c.Sampling != nil && c.Sampling.Temperature == nil && c.Sampling.TopP == nil &&
		c.Sampling.TopK == nil && c.Sampling.FrequencyPenalty == nil && c.Sampling.PresencePenalty == nil &&
		c.Sampling.Seed == nil && len(c.Sampling.Stop) == 0 {
		c.Sampling = nil
	}
	// An empty decision block narrows nothing, so it hashes as absent.
	if c.Decision != nil && c.Decision.Default == "" && len(c.Decision.Models) == 0 {
		c.Decision = nil
	}
	// An empty memory_rerank block asks for nothing, so it hashes as absent.
	if c.MemoryRerank != nil && c.MemoryRerank.Enabled == nil && c.MemoryRerank.Candidates == 0 && c.MemoryRerank.MaxChars == 0 {
		c.MemoryRerank = nil
	}
	if c.OutputFormat != nil && c.OutputFormat.Type == "" && len(c.OutputFormat.Schema) == 0 {
		c.OutputFormat = nil
	}
	// An empty routing block changes nothing, so it hashes as absent.
	if c.Routing != nil && !c.Routing.QueueAware && c.Routing.SwitchAfterMS == 0 {
		c.Routing = nil
	}
	// An empty or auto tool_choice asks for nothing, so it hashes as absent.
	if c.ToolChoice != nil && (c.ToolChoice.Mode == "" || c.ToolChoice.Mode == "auto") {
		c.ToolChoice = nil
	}
	// An empty transcription block asks for nothing, so it hashes as absent.
	if c.Transcription != nil && *c.Transcription == (Transcription{}) {
		c.Transcription = nil
	}
	// Same for an empty speech block.
	if c.Speech != nil && *c.Speech == (Speech{}) {
		c.Speech = nil
	}
	// And for an empty media block.
	if m := c.Media; m != nil && len(m.Profiles) == 0 && len(m.Defaults) == 0 && m.MaxPicturesPerRun == 0 && m.MaxAudioSecondsPerRun == 0 && m.MaxCostPerRun == 0 {
		c.Media = nil
	}
	// And for an empty telemetry block.
	if c.Telemetry != nil && *c.Telemetry == (Telemetry{}) {
		c.Telemetry = nil
	}
	// Same all-nil collapse for compaction (a substrate read of a no-compaction
	// def yields `"compaction":{}`) → hashes identically to a pre-feature row.
	if c.Compaction != nil && c.Compaction.Enabled == nil && c.Compaction.TargetPercentage == nil &&
		c.Compaction.KeepLastN == nil && c.Compaction.KeepFirst == nil &&
		c.Compaction.AutoCompactAtPct == nil && c.Compaction.Model == nil &&
		c.Compaction.MemoryFlush == nil {
		c.Compaction = nil
	}
	// Same all-nil collapse for context (a substrate read of an append-mode/
	// no-context def yields `"context":{}`) → hashes identically to a pre-feature
	// row. An explicit mode:"append" is a non-nil *string and is preserved.
	if c.Context != nil && c.Context.Mode == nil && c.Context.KeepLastN == nil &&
		c.Context.Reasoning == nil && c.Context.RecapMaxChars == nil &&
		c.Context.Model == nil &&
		c.Context.AutoRecapAtPct == nil && len(c.Context.StateSchema) == 0 &&
		c.Context.OnInvalidPatch == nil && c.Context.MaxPatchRetries == nil &&
		c.Context.Recall == nil && c.Context.HarvestToMemory == nil &&
		c.Context.Evict == nil {
		c.Context = nil
	}

	// Trim + normalise the system_prompt to insulate the hash from
	// editor drift (Windows line endings, trailing blank lines).
	c.SystemPrompt = normalizeText(c.SystemPrompt)
}

// normalizeText converts CRLF to LF, drops a trailing CR, and trims
// trailing whitespace + newlines. Idempotent.
func normalizeText(s string) string {
	if s == "" {
		return s
	}
	// CRLF → LF, then a lone trailing CR → "".
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.TrimRight(s, " \t\n\r")
	return s
}

// FromYAMLAgent builds an AgentContent from a parsed *Agent (boot-time
// load + CLI `hash agent` subcommand path). F14: channels /
// evaluation_scopes / interruption now DO round-trip through `AgentDef
// set` (they live in mergedDef → the agent_defs.definition JSONB), so they
// are part of the hash on both paths. The *_def_scopes ACLs
// (agent_def_scopes, …) and Path still do not round-trip
// and stay excluded — see the package doc. The channels/interruption
// pointers are nil when empty so a no-ACL agent hashes exactly as before
// (normalize() also collapses an all-empty pointer defensively).
func FromYAMLAgent(a *Agent) AgentContent {
	if a == nil {
		return AgentContent{}
	}
	c := AgentContent{
		Name:                  a.Name,
		Description:           a.Description,
		Provider:              a.Provider,
		Model:                 a.Model,
		CodeBody:              a.Code,
		Tier:                  a.Tier,
		Effort:                a.Effort,
		MaxTokens:             a.MaxTokens,
		MaxContextTokens:      a.MaxContextTokens,
		MaxIterations:         a.MaxIterations,
		MaxConcurrentChildren: a.MaxConcurrentChildren,
		Tools:                 a.Tools,
		SystemPrompt:          a.SystemPrompt,
		Providers:             a.Providers,
		SearchProviders:       a.SearchProviders,
		Models:                a.Models,
		MemoryScopes:          a.MemoryScopes,
		MemoryQuotaBytes:      a.MemoryQuotaBytes,
		MemoryBackend:         a.MemoryBackend,
		EvaluationScopes:      a.EvaluationScopes,
		SqlScopes:             a.SqlScopes,
		SqlQuotaBytes:         a.SqlQuotaBytes,
		HistoryScope:          a.HistoryScope,
		// RFC BL P1: core-block config is content-identifying (see AgentContent).
		CoreBlocks:            a.CoreBlocks,
		InheritCoreBlocks:     a.InheritCoreBlocks,
		InjectToolGuide:       a.InjectToolGuide,
		MemoryInjectMaxTokens: a.MemoryInjectMaxTokens,
		MemoryProtocol:        a.MemoryProtocol,
		MemoryConsolidation:   a.MemoryConsolidation,
		RecallIncludeTurns:    a.RecallIncludeTurns,
		RecallAttachTraces:    a.RecallAttachTraces,
		MemoryRerank:          a.MemoryRerank,
		MemoryUnits:           a.MemoryUnits,
		Decision:              a.Decision,
		MemoryIndexMaxBytes:   a.MemoryIndexMaxBytes,
		MemoryRoots:           a.MemoryRoots,
	}
	if len(a.Channels.Publish) > 0 || len(a.Channels.Subscribe) > 0 || len(a.Channels.Listen) > 0 {
		c.Channels = &AgentChannelACL{Publish: a.Channels.Publish, Subscribe: a.Channels.Subscribe, Listen: a.Channels.Listen}
	}
	if a.Interruption.Enabled || len(a.Interruption.Kinds) > 0 || a.Interruption.MaxPending != 0 {
		c.Interruption = &AgentInterruptionACL{Enabled: a.Interruption.Enabled, Kinds: a.Interruption.Kinds, MaxPending: a.Interruption.MaxPending}
	}
	return c
}

// FromOverlay parses a JSON overlay (the structured form `AgentDef set` /
// `AgentDef fork` passes over the wire) into an AgentContent. Unknown
// fields are silently dropped — the operator-supplied overlay shape
// MAY carry extra metadata the substrate doesn't recognise; including
// it in the hash would defeat forward-compatibility.
//
// The overlay's resolved-against-active-row form is what's persisted
// in the agent_defs.definition JSONB column, so the same FromOverlay
// call applied to the persisted definition produces the same hash.
func FromOverlay(definition json.RawMessage) (AgentContent, error) {
	var c AgentContent
	if len(definition) == 0 {
		return c, nil
	}
	if err := json.Unmarshal(definition, &c); err != nil {
		return AgentContent{}, err
	}
	return c, nil
}
