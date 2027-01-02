package connector

import (
	"encoding/json"
	"errors"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/codeauthor/stored"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/decision"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

// ToolResult is the output of a builtin-tool invocation through the
// Connector. Mirrors tools.Result but lives in the connector package
// so transport adapters don't need to depend on internal/tools.
//
// Text is the model-facing payload (typically JSON for builtin tools).
// IsError signals a failed execution — the MCP wire layer maps this
// to `{"isError": true}` in the tool/call response so the orchestrator
// can render it differently.
type ToolResult struct {
	Text    string `json:"text"`
	IsError bool   `json:"is_error,omitempty"`

	// Count is how many items a collection-returning tool actually returned.
	// A pointer because 0 is the interesting value — it separates "the query
	// ran and matched nothing" from "the query did not run" — and a plain int
	// cannot tell either of those from a tool that never counts.
	Count *int `json:"count,omitempty"`

	// ErrorInfo is a failure's structure: its category, whether resending can
	// succeed, the next step, and the correct call format. Nil on a success.
	// Not serialized with this struct: each transport renders it in its own
	// shape (MCP structuredContent, the HTTP refusal envelope).
	ErrorInfo *tools.ErrorInfo `json:"-"`
}

// --- Run lifecycle types ---

// SpawnRunRequest is the input to SpawnRun. Mirrors the union of
// HTTP runRequest + runner.RunInput + gRPC RunRequest. Field
// semantics match POST /v1/runs (when SessionID is empty) and
// POST /v1/sessions/{id}/messages (when SessionID is non-empty).
type SpawnRunRequest struct {
	// Agent is the registered agent name. Required for fresh runs;
	// ignored for continuations (session's stored agent is the
	// source of truth).
	Agent string `json:"agent"`

	// SessionID — empty starts a fresh session+run; non-empty
	// continues an existing session and creates a new run inside it.
	SessionID string `json:"session_id,omitempty"`

	// TenantID is recorded on a fresh session. Ignored for continuations.
	TenantID string `json:"tenant_id,omitempty"`

	// Segments is the call's input prompt content. The caller does
	// NOT prepend the agent's system_prompt — the runner does that.
	Segments []loop.PromptSegment `json:"segments"`

	// Tools narrows the agent's tool surface for this call.
	// Empty = use the agent's full configured allowlist.
	Tools []string `json:"tools,omitempty"`

	// AllowedHosts narrows HTTP / WebFetch / WebSearch host policy.
	// nil = no narrowing; &[]string{} = deny-all; &[]string{"foo"} =
	// intersection with operator's static list.
	AllowedHosts *[]string `json:"allowed_hosts,omitempty"`

	// WebSearchFilter is "drop" or "keep". Ignored when AllowedHosts is nil.
	WebSearchFilter string `json:"web_search_filter,omitempty"`

	// UserID binds the run to a user. Optional for fresh runs;
	// ignored for continuations (inherited from the session).
	UserID string `json:"user_id,omitempty"`

	// AgentID is the caller-supplied tracking handle. Optional;
	// the runner generates one when empty and returns it in result.
	AgentID string `json:"agent_id,omitempty"`

	// UserTier is the v0.8.2 user-facing-tier policy name. Empty
	// falls through to the tenant's "default" user tier when there is one.
	UserTier string `json:"user_tier,omitempty"`

	// UserBearer is the v0.8.14 per-run MCP bearer token. Substituted
	// into MCP HTTP header values containing ${run.user_bearer}.
	UserBearer string `json:"user_bearer,omitempty"`

	// UserCredentials is the v1.x RFC F named-credentials map.
	// Per-tool/per-MCP-server bearers keyed by operator-chosen
	// name. Substituted into MCP HTTP header values containing
	// ${run.credentials.<name>}. Sub-agents inherit the whole map.
	// See rfcs/per-run-credentials.md for the locked design.
	UserCredentials map[string]string `json:"user_credentials,omitempty"`

	// ParentContext is opaque caller-tracking lineage (v0.12.x) carried
	// verbatim, inherited by every sub-agent the Agent tool spawns,
	// persisted on each run row, and echoed on the per-agent report
	// surfaces. Not a secret. Nil = no context (back-compat).
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`

	// IdempotencyKey makes starting this run safe to retry: a second request
	// with the same key, from the same tenant and user, starts nothing and is
	// answered with the run the first one started (SpawnRunResult.
	// Deduplicated). For a fresh run only. See ValidateIdempotencyKey.
	IdempotencyKey string `json:"idempotency_key,omitempty"`

	// MaxWallSeconds bounds how long this run may LIVE, in seconds (0 = no
	// bound). Past it the run is cancelled, with what it started, and ends
	// with stop_reason "wall_limit". Waits count; time the runtime is paused
	// does not. It belongs to the run, not to the call, so it is the bound a
	// detached run takes where timeout_ms is refused.
	MaxWallSeconds int `json:"max_wall_seconds,omitempty"`

	// Admission is what the run does when it cannot start at once: "wait"
	// (the default) queues it, status "queued", until a run slot frees;
	// "reject" refuses it at once with per_user_quota_exhausted,
	// per_tenant_quota_exhausted or backpressure.
	Admission string `json:"admission,omitempty"`

	// Retention: "none" makes this a no-trace run — its content is delivered
	// to the caller and stored nowhere (events as markers, the result and
	// error as a class). "default" or absent leaves it to the agent and the
	// caller's token, either of which may still make it "none": the strictest
	// wins. A no-trace run cannot be interactive, held for review, continued
	// or retuned.
	Retention string `json:"retention,omitempty"`

	// Metadata is the optional NON-SECRET structured metadata passed to the
	// agent (repo name, review policy, …) — the same trusted channel the HTTP
	// /v1/runs `metadata` field feeds, so a gRPC / LoomCycle-MCP spawn_run /
	// connector caller reaches it too. A code-js agent reads it as
	// input.metadata; an LLM agent receives it as a trusted prompt block. Not
	// a secret — credentials use UserCredentials. Nil = none (back-compat).
	Metadata map[string]any `json:"metadata,omitempty"`

	// Sampling is an optional per-RUN LLM sampling override (temperature,
	// top_p, …), merged PER FIELD over the agent's own sampling (this wins;
	// unset fields inherit). nil = inherit entirely. Mirrors the HTTP /v1/runs
	// `sampling` field so a gRPC / LoomCycle-MCP spawn_run / fan-out child
	// reaches the same per-run knob. Carried verbatim to runner.RunInput.
	Sampling *config.Sampling `json:"sampling,omitempty"`

	// ToolChoice is an optional per-RUN tool_choice (RFC DI), REPLACING the
	// agent's whole. Mirrors the HTTP /v1/runs `tool_choice` field; carried
	// verbatim to runner.RunInput, which validates it.
	ToolChoice *config.ToolChoice `json:"tool_choice,omitempty"`

	// OutputFormat is an optional per-RUN answer schema (RFC DI), REPLACING
	// the agent's whole. Mirrors the HTTP /v1/runs `output_format` field;
	// carried verbatim to runner.RunInput, which validates it.
	OutputFormat *config.OutputFormat `json:"output_format,omitempty"`

	// Routing is an optional per-RUN `routing:` block (queue_aware,
	// switch_after_ms), REPLACING the agent's whole. Mirrors the HTTP /v1/runs
	// `routing` field; carried verbatim to runner.RunInput, which validates it.
	Routing *config.AgentRouting `json:"routing,omitempty"`

	// Compaction is an optional per-RUN context-compaction override, merged PER
	// FIELD over the agent's own compaction block (this wins; unset fields
	// inherit). nil = inherit the agent's entirely. Mirrors the HTTP /v1/runs
	// `compaction` field so a gRPC / LoomCycle-MCP spawn_run / fan-out child
	// reaches the same per-run knob. Carried verbatim to runner.RunInput.
	Compaction *config.Compaction `json:"compaction,omitempty"`

	// Context is an optional per-RUN layered-context / retention override (RFC CR)
	// — merged PER FIELD over the agent's own `context:` block (this wins; unset
	// fields inherit). nil = inherit the agent's entirely. Mirrors the HTTP
	// /v1/runs `context` field so a LoomCycle-MCP spawn_run / fan-out child reaches
	// the same per-run knob. Carried verbatim to runner.RunInput.
	Context *config.Context `json:"context,omitempty"`

	// MaxContextTokens is an optional per-RUN context-WINDOW override (RFC CJ) —
	// wins over the agent's own max_context_tokens when > 0, else inherits it.
	// Mirrors the HTTP /v1/runs `max_context_tokens` field so a gRPC / LoomCycle-
	// MCP spawn_run / fan-out child reaches the same per-run knob. Carried
	// verbatim to runner.RunInput.
	MaxContextTokens int `json:"max_context_tokens,omitempty"`

	// PromptCache is an optional per-RUN prompt-cache choice (RFC IL) —
	// merged PER FIELD over the agent's own `prompt_cache:` block (this wins;
	// an empty field inherits). Mirrors the HTTP /v1/runs `prompt_cache` field;
	// carried verbatim to runner.RunInput, which validates it.
	PromptCache *config.PromptCache `json:"prompt_cache,omitempty"`

	// RFC DC per-run OVERRIDES — the shared shape for gRPC SpawnRun and the MCP
	// spawn_run / spawn_runs tools, so both reach the same validation the HTTP
	// endpoint uses and are refused for the same reasons.
	//
	// Routing selects WITHIN what the agent's definition declares and cannot
	// widen it. The budget knobs are raisable except MaxConcurrentChildren,
	// which may only be LOWERED — it is the only bound on sub-agent fan-out
	// that exists. The tuning pointers exist so "turn it off" stays
	// expressible; each has a meaningful zero.
	Model                 string `json:"model,omitempty"`
	Provider              string `json:"provider,omitempty"`
	Tier                  string `json:"tier,omitempty"`
	Effort                string `json:"effort,omitempty"`
	MaxTokens             int    `json:"max_tokens,omitempty"`
	MaxIterations         int    `json:"max_iterations,omitempty"`
	UnboundedIterations   *bool  `json:"unbounded_iterations,omitempty"`
	MaxConcurrentChildren int    `json:"max_concurrent_children,omitempty"`
	RetryAttempts         *int   `json:"retry_attempts,omitempty"`
	MemoryInjectMaxTokens *int   `json:"memory_inject_max_tokens,omitempty"`
	MemoryIndexMaxBytes   *int   `json:"memory_index_max_bytes,omitempty"`
	InjectToolGuide       *bool  `json:"inject_tool_guide,omitempty"`

	// Interactive parks the run at its turn boundaries instead of finishing, so
	// an operator can steer it. A POINTER: absent keeps what the run has, which
	// is what a retune of anything else must not disturb.
	Interactive *bool `json:"interactive,omitempty"`
	// WakeOnChildEnd (RFC IA) lets the interactive run, parked for its
	// operator, take a turn by itself when a background child it started
	// with notify ends. Ignored on a run that is not interactive.
	WakeOnChildEnd *bool `json:"wake_on_child_end,omitempty"`

	// Review holds the run for an operator's verdict when its model finishes.
	// A blocking spawn returns once the answer is approved or rejected.
	Review *bool `json:"review,omitempty"`
	// ReviewTTLSeconds ends a held answer that gets no verdict within it as
	// rejected. 0 = no deadline.
	ReviewTTLSeconds int `json:"review_ttl_seconds,omitempty"`

	// Hooks / ToolHooks are hooks the run adds to its agent's own (run and
	// all-tool events; each tool's pre / post hooks). Added only.
	Hooks     hooks.EventHooks `json:"hooks,omitempty"`
	ToolHooks hooks.ToolHooks  `json:"tool_hooks,omitempty"`

	// Interruption narrows this run's interruption policy (kinds, max_pending,
	// enabled:false switches it off); it never grants the Interruption tool to
	// an agent whose definition does not hold it. nil = the definition's.
	Interruption *config.AgentInterruptionACL `json:"interruption,omitempty"`

	// HistoryPreload "off" starts this new session without the agent's
	// history_preload (RFC HE F3). Narrow-only; "" keeps the agent's.
	HistoryPreload string `json:"history_preload,omitempty"`
}

// SpawnRunResult is the final outcome of a SpawnRun call (returned
// only after the run completes — use streaming notifications at the
// transport layer for live progress).
type SpawnRunResult struct {
	AgentID   string `json:"agent_id"`
	RunID     string `json:"run_id"`
	SessionID string `json:"session_id"`
	// UserID is the user the run belongs to, read from its row. An
	// authenticated token decides it: the request's user_id is ignored for one
	// that names another user, and this is where the caller sees that. Empty
	// for a run that never started, and for one no user started.
	UserID     string           `json:"user_id,omitempty"`
	Status     string           `json:"status"` // "completed" | "failed" | "cancelled"; "running" for a detached batch child
	StopReason string           `json:"stop_reason,omitempty"`
	FinalText  string           `json:"final_text,omitempty"`
	Usage      *providers.Usage `json:"usage,omitempty"`
	Error      string           `json:"error,omitempty"`
	// ErrorInfo is the machine-readable half of Error, classified at the point
	// the TYPED error still exists. It has to be captured here because this
	// struct is where the type is destroyed: a failed run is reported as
	// (result, nil) with Error set to runErr.Error(), so by the time the MCP
	// handler sees it there is nothing left to match on but a string.
	// Nil when the failure is not one the runtime knows how to categorise.
	ErrorInfo *tools.ErrorInfo `json:"-"`
	// QueueCapacity / QueuedNow: a run refused because an admission queue was
	// at its bound names the bound and how many runs held it (RFC GK D6), so a
	// caller can size the next batch. Omitted on every other outcome.
	QueueCapacity int `json:"queue_capacity,omitempty"`
	QueuedNow     int `json:"queued_now,omitempty"`
	// Limits carries any RFC AW per-scope token-budget crossings observed
	// during the run (soft warnings), so an MCP spawn_run caller sees the
	// budget banner in the tool result itself — not only on the streamed
	// run_event notifications. Populated on the streaming spawn path (the
	// only path with per-event access); nil + omitted otherwise. Mirrors the
	// structured Usage field rather than corrupting FinalText.
	Limits []providers.LimitInfo `json:"limits,omitempty"`
	// ParentContext echoes the run's tracking lineage back to the
	// caller (v0.12.x) so a sub-agent's usage can be attributed to the
	// root request. Nil when the run carried no context.
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// Deduplicated is set when the request's idempotency_key was already
	// held by a run: the ids, status and result are that run's, and this
	// request started nothing. The result is read from the run's row, so
	// FinalText is the stored (redacted) answer and Limits is absent.
	Deduplicated bool `json:"deduplicated,omitempty"`
}

// MaxBatchSpawns bounds a single external fan-out call (RFC Y). Matches the
// in-loop Agent op=parallel_spawn child cap so in-loop and external fan-out
// share the same ceiling.
const MaxBatchSpawns = 32

// BatchSpawnRequest is the input to SpawnRunBatch — the RFC Y external fan-out
// run. Each entry in Spawns is a FRESH-run SpawnRunRequest (its SessionID is
// ignored; batch children never continue an existing session). SpawnRunBatch
// runs all children server-side concurrent under the existing per-user
// admission gate and joins them; per-child failures are captured in-envelope
// and never fail the whole batch (mirrors Agent op=parallel_spawn).
type BatchSpawnRequest struct {
	// Spawns is the set of child runs to fan out. Capped at MaxBatchSpawns;
	// an over-cap request is rejected explicitly (never silently truncated).
	Spawns []SpawnRunRequest `json:"spawns"`

	// Mode is "join" (default): block until every child settles, then return
	// the combined envelope. "detach": return as soon as every child has
	// started (status "running", with its run_id/agent_id/session_id) or been
	// refused (in its slot, as join reports a failure); the started runs go on
	// after the call returns and are read by run id (GET /v1/runs/{run_id},
	// get_run, GetRun) and stopped by cancel. Any other value is refused.
	Mode string `json:"mode,omitempty"`

	// TimeoutMS optionally caps the join. A child still running when the
	// deadline passes is cancelled and reported with a cancelled status
	// in-envelope. 0 = no batch-level deadline (a child's own timeout, if any,
	// still applies). Refused with mode "detach", which has no join to bound.
	TimeoutMS int `json:"timeout_ms,omitempty"`

	// OnChildSettled, when set, is called once per child as its slot in the
	// envelope is filled, with the child's index and result, so a transport
	// can report progress while a join is open (RFC GK D7). It is called from
	// the children's goroutines, concurrently, and never after SpawnRunBatch
	// returns. Not wire state.
	OnChildSettled func(index int, result SpawnRunResult) `json:"-"`
}

// BatchSpawnResult is the combined outcome of a SpawnRunBatch. Results is
// index-aligned with the request's Spawns (a per-child error lives in that
// child's SpawnRunResult.Error/Status). Spawned is the number of children
// dispatched (== len(Results)). In mode "detach" a started child's Status is
// "running": the state when the call returned, not a final one.
type BatchSpawnResult struct {
	Results []SpawnRunResult `json:"results"`
	Spawned int              `json:"spawned"`
}

// CancelRunResult reports the outcome of CancelRun.
type CancelRunResult struct {
	Cancelled    bool `json:"cancelled"`
	CascadeCount int  `json:"cascade_count"` // sub-runs also cancelled
	AlreadyEnded bool `json:"already_ended"` // run had already completed/failed
}

// DeleteRunTreeRequest names what DeleteRunTree deletes: exactly one of a run
// (it and its descendants) or a session (every run of it, each with its
// descendants).
type DeleteRunTreeRequest struct {
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// SourceAddr is the caller's network address, for the audit record. Set
	// by a transport that knows it; never read from a request body.
	SourceAddr string `json:"-"`
}

// RunTreeDeletion is DeleteRunTree's answer.
type RunTreeDeletion struct {
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	// DeletedRuns is how many runs went (the root and its descendants).
	DeletedRuns int `json:"deleted_runs"`
	// Counts is rows removed, by table. Every table the delete covers is
	// present, at zero when nothing went, so an absent key never has to be
	// read as "not looked at".
	Counts map[string]int `json:"counts"`
	// Kept is what the delete leaves in place on purpose, and why.
	Kept map[string]string `json:"kept"`
	// NotReached is where a copy of the deleted content may still be, that
	// this delete cannot remove. Empty when nothing was deleted.
	NotReached []NotReached `json:"not_reached"`
}

// NotReached is one place a run-tree delete could not reach.
type NotReached struct {
	Name string `json:"name"`
	// Count is how many items may be affected, when that is cheap to know.
	Count *int `json:"count,omitempty"`
	// CountIsFloor: the count stopped at a bound, so there may be more.
	CountIsFloor bool   `json:"count_is_floor,omitempty"`
	Reason       string `json:"reason"`
}

// CompactResult is the outcome of CompactRun — summarize a run's conversation
// to free context. Mirrors POST /v1/runs/{run_id}/compact's response body.
type CompactResult struct {
	RunID        string `json:"run_id"`
	Compacted    bool   `json:"compacted"`
	BeforeTokens int    `json:"before_tokens"`
	AfterTokens  int    `json:"after_tokens"`
	// Applied: "live" (pushed to the running loop), "marker" (persisted for a
	// terminal run's next continuation), or one of the noop_* verdicts below.
	//
	// The noops are DISTINGUISHED because "nothing to compact" was a lie of
	// omission: a caller at 92% of its window was told it was fine, when the
	// real answer was "keep_last_n pins every message there is". They call for
	// different actions, so they are different values:
	//
	//	noop                 — fewer than 4 messages; genuinely nothing to do.
	//	                       UNCHANGED from before, so an existing consumer
	//	                       matching "noop" keeps working; the new detail
	//	                       rides Reason/Messages/KeepLastN instead.
	//	noop_keep_spans_all  — keep_last_n pins the whole conversation. Lower it.
	//	noop_not_smaller     — the summary came back no smaller, so it was
	//	                       refused rather than applied.
	//
	// The two noop_* values are ADDITIVE. A consumer that has not learned them
	// still sees compacted=false, which was always the field to branch on.
	Applied string `json:"applied"`
	// Reason is a human-readable line for a noop_* verdict, naming the numbers
	// that explain it. Empty on success.
	Reason string `json:"reason,omitempty"`
	// Messages / KeepLastN are the noop_keep_spans_all diagnosis — this many
	// messages in the session, this many pinned by policy.
	Messages  int `json:"messages,omitempty"`
	KeepLastN int `json:"keep_last_n,omitempty"`
}

// ReplaySessionRequest carries the inputs to ReplaySession: the SOURCE session
// whose transcript is carried over, the TARGET agent the new session binds, and
// whether to compress the carried history to a summary + recent tail. Mirrors
// POST /v1/sessions/{id}/replay.
type ReplaySessionRequest struct {
	SourceSessionID string
	Agent           string // target agent for the new session
	Compress        bool   // collapse the carried history to a summary + recent tail
}

// ReplaySessionResult is the outcome of ReplaySession — the new session (bound to
// the target agent) seeded with the source conversation. Continue it with the
// normal messages endpoint; the seeded context replays automatically.
type ReplaySessionResult struct {
	NewSessionID string `json:"new_session_id"`
	SeedRunID    string `json:"seed_run_id"`
	EventsCopied int    `json:"events_copied"`
	Compacted    bool   `json:"compacted"`
}

// Run is the status snapshot returned by GetRun / GetRunByRunID / ListRuns. Distinct
// from store.Run — this is the wire shape (no internal-only fields).
type Run struct {
	AgentID       string `json:"agent_id"`
	RunID         string `json:"run_id"`
	SessionID     string `json:"session_id"`
	UserID        string `json:"user_id,omitempty"`
	Agent         string `json:"agent"`
	ParentAgentID string `json:"parent_agent_id,omitempty"`
	ParentRunID   string `json:"parent_run_id,omitempty"`
	// RootRunID is the run at the top of this one's spawn tree, the run itself
	// when it is top-level. Single-run reads only; absent when the tree's rows
	// are gone and the root cannot be told.
	RootRunID   string     `json:"root_run_id,omitempty"`
	Status      string     `json:"status"` // "queued" | "running" | "completed" | "failed" | "cancelled"
	StartedAt   time.Time  `json:"started_at"`
	CompletedAt *time.Time `json:"completed_at,omitempty"`
	StopReason  string     `json:"stop_reason,omitempty"`
	// Retention is "none" for a no-trace run, whose content was not stored.
	Retention string `json:"retention,omitempty"`
	// TraceID is the OpenTelemetry trace the run was recorded in; empty when
	// tracing was off or the trace unsampled.
	TraceID string           `json:"trace_id,omitempty"`
	Usage   *providers.Usage `json:"usage,omitempty"`
	Error   string           `json:"error,omitempty"`
	// Result is the run's answer (RFC DI): {final_text, state}. Set by GetRun,
	// and by ListWalkRuns on the walk's own row only; ListRuns leaves it empty
	// so a listing stays small.
	Result json.RawMessage `json:"result,omitempty"`
	// Spec is the run's own configuration record (RFC DI) — the overrides it
	// ran with, merged over its definition. Set by GetRun only, like Result.
	Spec json.RawMessage `json:"spec,omitempty"`
	// Draft is a configured run's stored request — what it will start with —
	// as HTTP GET /v1/agents/{id} and gRPC GetAgent return it. Set by GetRun
	// only, and only while the run is configured.
	Draft json.RawMessage `json:"draft,omitempty"`
	// ParentContext is the caller-tracking lineage the run carries (inherited
	// from its root for a sub-agent), so a child's cost can be attributed to
	// the request that started it. Omitted when the run carried none.
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// Interactive marks a run that parks at end_turn for operator input.
	Interactive bool `json:"interactive,omitempty"`
	// ReplicaID is the replica that owns the run's live handles; empty in a
	// single-replica deployment.
	ReplicaID string `json:"replica_id,omitempty"`
	// AwaitedState / AwaitedOn: what a RUNNING run is blocked on — "channel"
	// (AwaitedOn = the channel), "interrupted" (AwaitedOn = the ask's kind),
	// "review" (AwaitedOn = the agent_stop hook holding it, if one did) or
	// "input" (an interactive run parked for the operator's next turn); empty
	// while it is making progress. Set by the single-run reads and the walk
	// listing, as on HTTP and gRPC, since each costs a store read.
	AwaitedState string `json:"awaited_state,omitempty"`
	AwaitedOn    string `json:"awaited_on,omitempty"`
	// HeldReview is the answer a run held for review waits for a verdict on.
	// Set by the single-run reads, and only while the run is held.
	HeldReview *HeldReview `json:"held_review,omitempty"`
	// TeamProgress is, on a team walk's run, the state it is in and how much of
	// its loop limits it has used. Set by the single-run reads.
	TeamProgress *providers.TeamProgressInfo `json:"team_progress,omitempty"`
	// Team and Terminal are a walk's team and the end state it reached. Set by
	// ListWalks.
	Team     string `json:"team,omitempty"`
	Terminal string `json:"terminal,omitempty"`
	// NeedsPerson is, on a team walk's run, which runs in the walk wait for a
	// person now. Set by the single-run reads and the listing of walks, and
	// only while somebody is needed.
	NeedsPerson *awaited.PersonNeeded `json:"needs_person,omitempty"`
	// QueuePosition / QueueReason: where a QUEUED run stands now — 1 is the
	// next to start — and why it waits ("user_cap" or "global_cap"; for
	// user_cap the position counts only the same user's waiting runs). Set by
	// the single-run reads, on the replica that holds the run's wait. A team
	// walk that waits for its walk group has QueueReasonWalkLimit, a position
	// over the whole group, and both in the listing of walks too.
	QueuePosition int    `json:"queue_position,omitempty"`
	QueueReason   string `json:"queue_reason,omitempty"`
	// Content is "withheld" on a run another person started, shown because a
	// rule grants reading its walk (RFC JQ); see Withhold. Empty otherwise.
	Content string `json:"content,omitempty"`
}

// Withhold leaves out what was said in the run: its result, spec, draft, error
// text, held answer and a typed cancel reason.
func (r *Run) Withhold() {
	r.Result, r.Spec, r.Draft, r.HeldReview, r.Error = nil, nil, nil, nil, ""
	r.StopReason = store.WithheldStopReason(store.RunStatus(r.Status), r.StopReason)
	r.Content = walkaccess.Withheld
}

// HeldReview is an answer held for a verdict: what a reviewer rules on. It is
// not the run's result, which a run has only once it has ended.
type HeldReview struct {
	// Round counts the holds so far. Send it with the verdict so a revision
	// that replaced this answer is not ruled on by mistake.
	Round int `json:"round"`
	// HeldBy names the agent_stop hook that held the answer; absent when
	// review arming did.
	HeldBy string `json:"held_by,omitempty"`
	// ExpiresAt (RFC 3339) is when the hold ends as rejected if nobody rules;
	// absent with no review deadline.
	ExpiresAt string `json:"expires_at,omitempty"`
	// Answer is the text held. Empty for a no-trace run, whose text is not
	// stored.
	Answer string `json:"answer"`
}

// ListRunsFilter selects which runs ListRuns returns. Empty fields
// mean "no filter on this dimension". Multiple non-empty fields are
// AND-combined.
type ListRunsFilter struct {
	UserID string `json:"user_id,omitempty"`
	Status string `json:"status,omitempty"`
	Limit  int    `json:"limit,omitempty"` // 0 = adapter default
}

// WalkRuns is one page of a team walk's runs (ListWalkRuns), or of one run's
// children (ListChildRuns). NextCursor is "" on the last page.
type WalkRuns struct {
	Runs       []Run  `json:"runs"`
	NextCursor string `json:"next_cursor"`
}

// --- Agent management types ---

// RegisterAgentRequest is the input to RegisterAgent. Mirrors a
// subset of config.AgentDef sufficient for runtime-registered agents.
type RegisterAgentRequest struct {
	Name         string   `json:"name"`
	SystemPrompt string   `json:"system_prompt"`
	Tools        []string `json:"tools"`
	Tier         string   `json:"tier,omitempty"`
	Provider     string   `json:"provider,omitempty"`
	Model        string   `json:"model,omitempty"`
	Effort       string   `json:"effort,omitempty"` // "minimal" | "low" | "medium" | "high"
	MaxTokens    int      `json:"max_tokens,omitempty"`
	MemoryScopes []string `json:"memory_scopes,omitempty"`
	Description  string   `json:"description,omitempty"`

	// MaxIterations / Channels / EvaluationScopes / Interruption let an
	// MCP-registered agent be a COMPLETE interactive/multi-agent agent, not
	// just a tool-bearing one (F11/F14). They mirror config.AgentDef and flow
	// through DynamicAgent.Definition unchanged.
	MaxIterations    int                         `json:"max_iterations,omitempty"`
	Channels         config.AgentChannelACL      `json:"channels,omitempty"`
	EvaluationScopes []string                    `json:"evaluation_scopes,omitempty"`
	Interruption     config.AgentInterruptionACL `json:"interruption,omitempty"`
	// CryptoScopes is the Crypto tool's key-scope grant (config.AgentDef.
	// CryptoScopes): agent / user / tenant / run, or ["-*"]. Unset = none.
	CryptoScopes []string `json:"crypto_scopes,omitempty"`
	// RestoreScopes is the restore grant (config.AgentDef.RestoreScopes, RFC
	// HW): the scopes a run may restore a deleted document or a previous
	// Memory value in — agent / user / tenant, or ["-*"]. Unset = none.
	RestoreScopes []string `json:"restore_scopes,omitempty"`
	// ReleaseScopes is the document release grant
	// (config.AgentDef.ReleaseScopes, RFC IB): the scopes a run may take and
	// delete document releases in — agent / user / tenant, or ["-*"]. Unset =
	// none.
	ReleaseScopes []string `json:"release_scopes,omitempty"`
	// ToolModes narrows a granted tool to its read operations, or to every
	// operation but its deletes (config.AgentDef.ToolModes, RFC GL, WP-5):
	// {Document: read, Path: read}, {Document: no_delete, Memory: no_delete}.
	// Absent = every tool whole.
	ToolModes map[string]string `json:"tool_modes,omitempty"`
	// GitRemote is the Git tool's network grant (config.AgentDef.GitRemote,
	// RFC FB): [fetch] or [fetch, push]. Absent or [] = none.
	GitRemote []string `json:"git_remote,omitempty"`
	// DocumentSync is the Document sync grant (config.AgentDef.DocumentSync,
	// RFC IC): the directions a run may bind and sync a document in — pull,
	// push. Absent or [] = none.
	DocumentSync []string `json:"document_sync,omitempty"`
	// Workspace is the workspace grant (config.AgentDef.Workspace, RFC GW):
	// {ops, open, engine}. Absent = none.
	Workspace *config.AgentWorkspace `json:"workspace,omitempty"`
	// StatementMethods is which methods a code-js agent may stamp on the
	// document relations it writes (config.AgentDef.StatementMethods):
	// [rule], [extractor] or both. Refused on any other provider. Absent or
	// [] = none.
	StatementMethods []string `json:"statement_methods,omitempty"`
	// Webhooks names the outbound webhooks the agent's Webhook tool may call
	// (config.AgentDef.Webhooks, RFC HX): exact names. Absent or [] = none.
	Webhooks []string `json:"webhooks,omitempty"`

	// TTLSeconds is how long this dynamic agent should live. When
	// 0, the agent lives 24h. A value of -1 means "no expiry" (operator
	// must explicitly UnregisterAgent).
	TTLSeconds int `json:"ttl_seconds,omitempty"`
}

// AgentDescriptor is the public-facing view of an agent (static or
// dynamic). Distinct from config.AgentDef — this omits operator
// secrets like the resolved API key path.
type AgentDescriptor struct {
	Name        string     `json:"name"`
	Source      string     `json:"source"` // "static" | "dynamic"
	Tools       []string   `json:"tools"`
	Tier        string     `json:"tier,omitempty"`
	Provider    string     `json:"provider,omitempty"`
	Model       string     `json:"model,omitempty"`
	Description string     `json:"description,omitempty"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"` // dynamic only
	CreatedAt   *time.Time `json:"created_at,omitempty"` // dynamic only

	// EffectiveTools is Tools as a run resolves them: with the default tools
	// the runtime adds (Context, Calc) unless the list removes them, so a
	// default the stored list does not name is not invisible.
	EffectiveTools []string `json:"effective_tools,omitempty"`
}

// --- Pause/Resume/Snapshot types (real in v0.8.18) ---
//
// Wire shapes locked in v0.8.15; real implementations landed in
// v0.8.18 behind the same field shapes. The FeatureStatus field is
// retained on every response type as `omitempty` for back-compat
// with v0.8.15 PREVIEW clients (the field is now always left empty
// in real responses).

// PauseResult reports the outcome of PauseRuntime.
type PauseResult struct {
	Status              string `json:"status"`                // "paused"
	DurationMS          int64  `json:"duration_ms"`           // time taken to reach paused state
	ForceCancelledCount int    `json:"force_cancelled_count"` // always 0: pause cancels no tool call
	PausedRunsCount     int    `json:"paused_runs_count"`     // runs marked pause_state='paused' in the store
	// UnpausableRunsCount is the no-trace runs on the serving replica that
	// the pause did not park: they have nothing stored to resume from, keep
	// running, and are left out of a snapshot. Absent when zero.
	UnpausableRunsCount int      `json:"unpausable_runs_count,omitempty"`
	Warnings            []string `json:"warnings,omitempty"`       // non-fatal issues encountered during pause
	FeatureStatus       string   `json:"feature_status,omitempty"` // empty in v0.8.18+; "preview" historically
	Note                string   `json:"note,omitempty"`           // human-readable feature-status explanation
}

// ResumeResult reports the outcome of ResumeRuntime.
type ResumeResult struct {
	Status          string   `json:"status"`             // "running"
	ResumedRunCount int      `json:"resumed_run_count"`  // paused runs resumed
	Warnings        []string `json:"warnings,omitempty"` // non-fatal issues encountered during resume
	FeatureStatus   string   `json:"feature_status,omitempty"`
	Note            string   `json:"note,omitempty"`
}

// RuntimeState is the response shape for GetRuntimeState.
type RuntimeState struct {
	Status         string     `json:"status"` // "running" | "pausing" | "paused"
	PausedAt       *time.Time `json:"paused_at,omitempty"`
	PausedRunCount int        `json:"paused_run_count"`
	SnapshotsCount int        `json:"snapshots_count"`
	FeatureStatus  string     `json:"feature_status,omitempty"`
}

// ResolverMatrix is the response shape for ResolveProbe — the resolver
// availability matrix captured immediately after a forced re-probe.
// JSON tags match the HTTP GET /v1/_resolver wire shape so dashboards
// reading either endpoint see identical fields.
type ResolverMatrix struct {
	GeneratedAt time.Time                               `json:"generated_at"`
	Providers   map[string]ResolverProviderAvailability `json:"providers"`
}

// ResolverProviderAvailability is one provider's row in the matrix.
type ResolverProviderAvailability struct {
	Excluded  bool                           `json:"excluded"`
	Reachable bool                           `json:"reachable"`
	Models    map[string]ResolverModelStatus `json:"models"`
	LastCheck time.Time                      `json:"last_check"`
	LastError string                         `json:"last_error,omitempty"`
}

// ResolverModelStatus is one model's status within a provider row.
type ResolverModelStatus struct {
	Listed  bool `json:"listed"`
	Stalled bool `json:"stalled"`
}

// CreateSnapshotRequest is the input to CreateSnapshot.
type CreateSnapshotRequest struct {
	IncludeHistory bool       `json:"include_history,omitempty"`
	SinceTS        *time.Time `json:"since_ts,omitempty"`
	Description    string     `json:"description,omitempty"`
	// MaxBytes is the size cap for this call, in bytes. 0 = use the
	// default, 512 MiB.
	MaxBytes int64 `json:"max_bytes,omitempty"`
}

// SnapshotDescriptor is the response shape for CreateSnapshot /
// elements of ListSnapshots.
type SnapshotDescriptor struct {
	SnapshotID      string     `json:"snapshot_id"`
	CreatedAt       time.Time  `json:"created_at"`
	SizeBytes       int64      `json:"size_bytes"`
	IncludesHistory bool       `json:"includes_history"`
	SinceTS         *time.Time `json:"since_ts,omitempty"`
	Description     string     `json:"description,omitempty"`
	FormatVersion   string     `json:"format_version"`
	FeatureStatus   string     `json:"feature_status,omitempty"`
	// Warnings names what the capture carried that the operator should act on
	// (a literal-looking credential in a captured definition — headers, URLs,
	// stdio env/command/args — or a paused run parked on a pending interrupt),
	// by location, never by value. Set on the CreateSnapshot response only; a
	// listing leaves it empty — the envelope's capture_findings section keeps
	// them.
	Warnings []string `json:"warnings,omitempty"`
}

// SnapshotEnvelope is the response shape for GetSnapshot — the full
// stored snapshot row including the JSON content. Distinct from
// ExportSnapshotResult, which is operator-facing "where did this
// land on the host" semantics.
type SnapshotEnvelope struct {
	SnapshotID    string          `json:"snapshot_id"`
	CreatedAt     time.Time       `json:"created_at"`
	Description   string          `json:"description,omitempty"`
	FormatVersion string          `json:"format_version"`
	SizeBytes     int64           `json:"size_bytes"`
	JSONContent   json.RawMessage `json:"json_content"`
}

// ExportSnapshotResult is the response shape for ExportSnapshot.
// In v0.8.18+, the canonical envelope bytes are returned via the
// RawJSON field — transports that want to stream the export use
// these bytes (HTTP /v1/_snapshots/{id}/export, gRPC streaming).
// FilePath / Checksum remain operator-facing fields for transports
// that materialise the export to disk first (CLI's --out flag); they
// are empty when the bytes-only path is used.
//
// RawJSON is typed as json.RawMessage so it marshals onto the JSON
// wire AS-IS (a nested JSON object), not as a base64-encoded string —
// Go's default []byte marshalling would base64-encode it, breaking
// any caller that tries to pipe `export_snapshot` output back into
// `restore_snapshot` input. gRPC transports convert their proto
// `bytes` field into this via json.RawMessage(...) cast.
type ExportSnapshotResult struct {
	SnapshotID    string          `json:"snapshot_id"`
	FilePath      string          `json:"file_path,omitempty"` // absolute path on the loomcycle host (when materialised)
	Checksum      string          `json:"checksum,omitempty"`  // "sha256:..." (when materialised)
	SizeBytes     int64           `json:"size_bytes"`
	RawJSON       json.RawMessage `json:"raw_json,omitempty"` // canonical envelope bytes (v0.8.18+); see type comment for marshalling rationale
	FeatureStatus string          `json:"feature_status,omitempty"`
}

// RestoreSnapshotRequest is the input to RestoreSnapshot. Exactly
// one of SnapshotID (restore from same-instance snapshot), RawJSON
// (cross-instance restore from inline bytes), or FilePath (load
// from disk) must be non-empty.
//
// RawJSON is typed as json.RawMessage so JSON-encoded transports
// (MCP, HTTP body) accept the envelope as a nested JSON object
// rather than a base64-encoded string — see ExportSnapshotResult's
// type comment for the same-shape rationale.
type RestoreSnapshotRequest struct {
	SnapshotID     string          `json:"snapshot_id,omitempty"`
	FilePath       string          `json:"file_path,omitempty"`
	RawJSON        json.RawMessage `json:"raw_json,omitempty"`
	IncludeHistory bool            `json:"include_history,omitempty"`
}

// RestoreSnapshotResult is the response shape for RestoreSnapshot.
// Restored carries EVERY restore counter, keyed by name
// (snapshot.RestoreResult.Counts) — the extensible form a new section adds a
// key to. The typed counter fields stay frozen at the subset they always
// carried, for transports that want strongly-typed access.
//
// PausedRunsResumed is how many paused runs the restore re-dispatched as live
// loops; a run that cannot resume is named in Warnings instead.
type RestoreSnapshotResult struct {
	Restored                   map[string]int `json:"restored"`
	AgentDefsRestored          int            `json:"agent_defs_restored"`
	AgentDefActiveRestored     int            `json:"agent_def_active_restored"`
	MemoryRestored             int            `json:"memory_restored"`
	ChannelMessagesRestored    int            `json:"channel_messages_restored"`
	ChannelCursorsRestored     int            `json:"channel_cursors_restored"`
	EvaluationsRestored        int            `json:"evaluations_restored"`
	PausedRunsRestored         int            `json:"paused_runs_restored"`
	PausedRunsResumed          int            `json:"paused_runs_resumed"`
	SynthesizedSessions        int            `json:"synthesized_sessions"`
	TranscriptEventsRestored   int            `json:"transcript_events_restored"`
	InteractionHistoryRestored int            `json:"interaction_history_restored"`
	Warnings                   []string       `json:"warnings,omitempty"`
	// SqlMemSkipped lists the SQL Memory scopes the restore did not bring back, and
	// why. Restored["sqlmem_scopes_skipped"] and ["sqlmem_scopes_failed"] add up to
	// its length.
	SqlMemSkipped []SqlMemSkippedRestore `json:"sqlmem_skipped,omitempty"`
	// CodeDefsUnvouched names the definitions in force after the restore whose
	// code no operator is known to have stored (RFC JF).
	CodeDefsUnvouched []stored.Def `json:"code_defs_unvouched,omitempty"`
	FormatMigrations  []string     `json:"format_migrations,omitempty"`
	FeatureStatus     string       `json:"feature_status,omitempty"`
}

// SqlMemSkippedRestore is one SQL Memory scope a restore did not bring back
// (snapshot.SqlMemSkippedRestore on the wire). Reason is "rows_in_the_way" (Tables
// names the live tables), "failed", "partly_written", "wrong_tier", "sqlmem_off"
// or "not_in_snapshot".
type SqlMemSkippedRestore struct {
	Tenant  string               `json:"tenant"`
	Scope   string               `json:"scope"`
	ScopeID string               `json:"scope_id"`
	Reason  string               `json:"reason"`
	Tables  []SqlMemSkippedTable `json:"tables"`
}

// SqlMemSkippedTable is one such table. Reason is "has_rows",
// "documents_moved", "not_a_table" or "columns_differ".
type SqlMemSkippedTable struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

// ---- v0.9.x n8n RFC Phase 0 ----

// ChannelDescriptor is one row in ListChannels. Joins the operator-
// declared yaml channel with the runtime aggregate stats over
// channel_messages. Channels declared with no published messages
// still surface (MessageCount=0); rows for channels NOT declared but
// holding orphaned messages also surface, for forensics.
type ChannelDescriptor struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope,omitempty"`
	Semantic    string `json:"semantic,omitempty"`
	Publisher   string `json:"publisher,omitempty"`
	Period      string `json:"period,omitempty"`
	DefaultTTL  int    `json:"default_ttl,omitempty"`
	MaxMessages int    `json:"max_messages,omitempty"`
	Hold        bool   `json:"hold,omitempty"` // stores without delivering until released
	// Hooks decide each message before any reader sees it.
	Hooks hooks.EventHooks `json:"hooks,omitempty"`
	// Webhooks are the outbound webhooks each message is delivered to (RFC
	// HX §5A), as the channel's definition binds them. Shown wherever the
	// channel is shown; an operator yaml channel's params are left out for a
	// caller confined to one tenant, as its hooks' endpoints are.
	Webhooks     []config.ChannelWebhook `json:"webhooks,omitempty"`
	MessageCount int64                   `json:"message_count"`
	// HeldCount counts the messages held for a release, AwaitingHooksCount
	// those waiting for the channel's hooks; both are in MessageCount.
	HeldCount          int64  `json:"held_count,omitempty"`
	AwaitingHooksCount int64  `json:"awaiting_hooks_count,omitempty"`
	OldestVisibleAt    string `json:"oldest_visible_at,omitempty"` // RFC3339; empty when count=0
	NewestVisibleAt    string `json:"newest_visible_at,omitempty"`
	// v0.11.5: discriminator between yaml-declared (static, immutable)
	// and runtime-declared (substrate-persisted, CRUD-mutable) rows.
	// "yaml" | "runtime" | "orphan" (no declaration, only orphan
	// messages on the underlying tables) | "document" (a document's change
	// feed, documents/<document_id>/chunks: undeclared by design).
	Source string `json:"source,omitempty"`
	// Workspace is set on a workspace's own channel (Source "workspace"):
	// which workspace declared it, and how.
	Workspace *ChannelWorkspace `json:"workspace,omitempty"`
}

// ChannelWorkspace describes a workspace's own channel in a listing (RFC HL
// §2). The channel is declared on the workspace's row, never in a channel
// definition, and is read and written only by the run that opened the
// workspace and the workspace's application: a listing shows it, nothing
// else addresses it by its stored name.
type ChannelWorkspace struct {
	// ID and Name are the workspace's: the agent names the channel
	// @<Name>/<Channel>.
	ID   string `json:"id"`
	Name string `json:"name"`
	// TenantID is the workspace's tenant, shown to a caller who sees every
	// tenant.
	TenantID   string `json:"tenant_id,omitempty"`
	State      string `json:"state"`
	OwnerRunID string `json:"owner_run_id,omitempty"`
	// Channel is the name within the workspace.
	Channel string `json:"channel"`
	// From is who publishes: "app" (the application; the agent reads),
	// "agent" (the agent; the application reads) or "runtime" (the
	// runtime's own notices, on _runtime).
	From string `json:"from"`
	// Wake and Listen are a from-app channel's (and _runtime's): a message
	// wakes the parked run; the run listens to it.
	Wake         bool            `json:"wake,omitempty"`
	Listen       *bool           `json:"listen,omitempty"`
	MaxPerMinute int             `json:"max_per_minute,omitempty"`
	MaxBytes     int             `json:"max_bytes,omitempty"`
	Schema       json.RawMessage `json:"schema,omitempty"`
}

// WorkspaceChannelPeekResult is a page of a workspace's own channel, as
// GET /v1/_channels/_workspace/{id}/{name}/peek reads it: oldest first, and
// NextCursor ("" on the last page) to read on from. Reading moves no cursor.
type WorkspaceChannelPeekResult struct {
	WorkspaceID string                    `json:"workspace_id"`
	Workspace   string                    `json:"workspace"`
	Channel     string                    `json:"channel"`
	Messages    []WorkspaceChannelMessage `json:"messages"`
	NextCursor  string                    `json:"next_cursor,omitempty"`
}

// WorkspaceChannelMessage is one message of a workspace's channel.
// PublishedBy is who wrote it: _workspace_app (the application), _system
// (the runtime) or the agent's user.
type WorkspaceChannelMessage struct {
	ID          string          `json:"id"`
	Value       json.RawMessage `json:"value"`
	PublishedAt string          `json:"published_at"`
	PublishedBy string          `json:"published_by,omitempty"`
}

// ChannelSourceWorkspace tags a workspace's own channel in a channel
// listing. Agents (MCP) and n8n (gRPC) are never shown these: neither can
// address one.
const ChannelSourceWorkspace = "workspace"

// WithoutWorkspaceChannels drops the workspaces' own channels from a listing.
func WithoutWorkspaceChannels(chs []ChannelDescriptor) []ChannelDescriptor {
	out := chs[:0:0]
	for _, c := range chs {
		if c.Source != ChannelSourceWorkspace {
			out = append(out, c)
		}
	}
	return out
}

// ChannelSourceDocument tags a document's change feed in a channel listing.
// Agents (MCP) and n8n (gRPC) are never shown these; the Web UI hides them
// unless asked.
const ChannelSourceDocument = "document"

// WithoutDocumentFeeds drops the document change feeds from a listing.
func WithoutDocumentFeeds(chs []ChannelDescriptor) []ChannelDescriptor {
	out := chs[:0:0]
	for _, c := range chs {
		if c.Source != ChannelSourceDocument {
			out = append(out, c)
		}
	}
	return out
}

// ListChannelsResponse is the response shape for Connector.ListChannels.
type ListChannelsResponse struct {
	Channels []ChannelDescriptor `json:"channels"`
}

// --- Channel CRUD types (v0.9.x admin + per-user surface) ---

// ChannelPublishRequest is the input to Connector.PublishChannel. Scope
// + ScopeID determine the cursor namespace: scope="global" + ScopeID=""
// addresses the admin surface; scope="user" + ScopeID=<user_id>
// addresses a per-user channel cursor. DeliverAt is RFC3339Nano; empty
// means publish immediately.
type ChannelPublishRequest struct {
	Channel   string          `json:"channel"`
	Scope     string          `json:"scope"`
	ScopeID   string          `json:"scope_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
	DeliverAt string          `json:"deliver_at,omitempty"`
}

// ChannelPublishResult mirrors the in-band Channel tool's publish
// response. MsgID is the server-assigned id; CreatedAt is the
// PublishedAt time; VisibleAt is set only when the publish was
// deferred (deliver_at > created_at).
type ChannelPublishResult struct {
	MsgID     string `json:"msg_id"`
	Channel   string `json:"channel"`
	CreatedAt string `json:"created_at"`           // RFC3339Nano
	VisibleAt string `json:"visible_at,omitempty"` // RFC3339Nano; omitted when not deferred
	// Held reports that the channel is declared hold: — the message is
	// stored but was NOT delivered and woke no subscriber. Said out loud
	// because a msg_id with no further word reads as "delivered".
	Held bool `json:"held,omitempty"`
	// AwaitingHooks reports that the channel carries hooks: the message is
	// stored and reaches readers only if they release it.
	AwaitingHooks bool `json:"awaiting_hooks,omitempty"`
	// DroppedOldest is how many of the channel's oldest messages the write
	// trimmed to stay within max_messages.
	DroppedOldest int `json:"dropped_oldest,omitempty"`
	// SubjectKnown is false when the message was addressed to a user the
	// tenant has no user record for: it is stored all the same, for an
	// application may use user ids of its own. Absent otherwise.
	SubjectKnown *bool `json:"subject_known,omitempty"`
}

// ChannelSubscribeRequest is the input to Connector.SubscribeChannel.
// FromCursor empty means "from the committed cursor"; FromCursor "cur_0"
// means "from the beginning" (replay). MaxMessages clamped to [1, 100],
// default 10. WaitMS is the long-poll timeout; 0 = poll-and-return.
type ChannelSubscribeRequest struct {
	Channel     string `json:"channel"`
	Scope       string `json:"scope"`
	ScopeID     string `json:"scope_id,omitempty"`
	FromCursor  string `json:"from_cursor,omitempty"`
	MaxMessages int    `json:"max_messages,omitempty"`
	WaitMS      int    `json:"wait_ms,omitempty"`
}

// ChannelSubscribeResult is the synchronous batch result. Auto-commits
// the cursor when Messages is non-empty (mirror of the in-band tool's
// at-most-once shape). NextCursor is the cursor to pass on the next
// call to continue forward.
type ChannelSubscribeResult struct {
	Channel    string           `json:"channel"`
	Messages   []ChannelMessage `json:"messages"`
	NextCursor string           `json:"next_cursor"`
}

// ChannelMessage is one delivered message. The wire shape is stable
// from v0.8.4+: id, value (the JSON payload), published_at RFC3339Nano.
type ChannelMessage struct {
	ID          string          `json:"id"`
	Value       json.RawMessage `json:"value"`
	PublishedAt string          `json:"published_at"`
}

// ChannelPeekRequest is the input to Connector.PeekChannel. Non-
// destructive read (does NOT advance the committed cursor).
type ChannelPeekRequest struct {
	Channel     string `json:"channel"`
	Scope       string `json:"scope"`
	ScopeID     string `json:"scope_id,omitempty"`
	FromCursor  string `json:"from_cursor,omitempty"`
	MaxMessages int    `json:"max_messages,omitempty"`
}

// ChannelPeekResult mirrors ChannelSubscribeResult. NextCursor is where the
// next peek reads on from (never empty; the cursor asked with when nothing is
// new). It is only handed back: a peek commits nothing.
type ChannelPeekResult struct {
	Channel    string           `json:"channel"`
	Messages   []ChannelMessage `json:"messages"`
	NextCursor string           `json:"next_cursor"`
}

// ChannelAckRequest advances the committed cursor for a subscriber.
// Returns ErrChannelCursorRegression if Cursor is older than the
// committed value (monotonic-cursor contract).
type ChannelAckRequest struct {
	Channel string `json:"channel"`
	Scope   string `json:"scope"`
	ScopeID string `json:"scope_id,omitempty"`
	Cursor  string `json:"cursor"`
}

// ChannelAckResult is `{"ok": true}` on success. Failure modes propagate
// as Go errors (cursor regression, store error).
type ChannelAckResult struct {
	OK bool `json:"ok"`
}

// --- Channel fan-in / fan-out (RFC S client twins) ---
//
// AwaitChannels is the client-facing twin of the in-band Channel.await
// op; BroadcastChannels the twin of Channel.broadcast. They let an
// external orchestrator (n8n, an app server) fan-in / fan-out over the
// SAME bus + store agents use. Scope + ScopeID apply to EVERY channel in
// the set (a fan operates within one scope).

// ChannelAwaitRequest fans IN across Channels: wait until the Mode
// predicate is met (any / all / at_least N), or WaitMS elapses. Reads are
// NON-committing (detection only) — the caller subscribe/acks what it
// processes. Channels capped at 32.
type ChannelAwaitRequest struct {
	Channels    []string `json:"channels"`
	Scope       string   `json:"scope"`
	ScopeID     string   `json:"scope_id,omitempty"`
	Mode        string   `json:"mode,omitempty"` // any | all | at_least; default any
	N           int      `json:"n,omitempty"`    // threshold for at_least (>0)
	FromCursor  string   `json:"from_cursor,omitempty"`
	MaxMessages int      `json:"max_messages,omitempty"`
	WaitMS      int      `json:"wait_ms,omitempty"`
}

// ChannelAwaitEntry is one fired channel's accumulated messages + the
// cursor to continue from (NON-committing — the cursor is not advanced).
type ChannelAwaitEntry struct {
	Messages   []ChannelMessage `json:"messages"`
	NextCursor string           `json:"next_cursor"`
}

// ChannelAwaitResult mirrors the in-band Channel.await response. TimedOut
// is true only when the predicate was unmet within WaitMS (never an
// error). Results is keyed by channel name.
type ChannelAwaitResult struct {
	Satisfied     bool                         `json:"satisfied"`
	TimedOut      bool                         `json:"timed_out"`
	Mode          string                       `json:"mode"`
	Fired         []string                     `json:"fired"`
	TotalMessages int                          `json:"total_messages"`
	Results       map[string]ChannelAwaitEntry `json:"results"`
}

// ChannelBroadcastRequest fans OUT: publish Payload to every channel in
// Channels (same payload, same scope). DeliverAt is RFC3339Nano; empty =
// immediate. Channels capped at 32. ATOMIC at the ACL pre-flight — one
// undeclared/invalid channel refuses the whole op (no partial broadcast).
type ChannelBroadcastRequest struct {
	Channels  []string        `json:"channels"`
	Scope     string          `json:"scope"`
	ScopeID   string          `json:"scope_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
	DeliverAt string          `json:"deliver_at,omitempty"`
}

// ChannelBroadcastEntry is one channel's publish outcome. Error is set
// (and MsgID empty) when that channel's write failed after the pre-flight
// passed — the successful publishes still stand.
type ChannelBroadcastEntry struct {
	Channel   string `json:"channel"`
	MsgID     string `json:"msg_id,omitempty"`
	CreatedAt string `json:"created_at,omitempty"` // RFC3339Nano
	VisibleAt string `json:"visible_at,omitempty"` // RFC3339Nano; set when deferred
	Error     string `json:"error,omitempty"`
	// Held and AwaitingHooks: as on a single publish.
	Held          bool `json:"held,omitempty"`
	AwaitingHooks bool `json:"awaiting_hooks,omitempty"`
}

// ChannelBroadcastResult reports how many channels received the payload.
// Published + Failed = the deduped channel count.
type ChannelBroadcastResult struct {
	Published int                     `json:"published"`
	Failed    int                     `json:"failed"`
	Results   []ChannelBroadcastEntry `json:"results"`
	// SubjectKnown: as on a single publish; one broadcast addresses one user.
	SubjectKnown *bool `json:"subject_known,omitempty"`
}

// --- Channel admin CRUD (v0.11.5) ---

// ChannelCreateRequest is the input to Connector.CreateChannel — the
// substrate-persisted equivalent of the operator-yaml `channels:` block.
// Name uniqueness is checked across both yaml and runtime sources (the
// yaml side is the floor; a runtime create on a yaml name is refused).
type ChannelCreateRequest struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Scope       string `json:"scope,omitempty"`        // "global" | "agent" | "user"; default "global"
	Semantic    string `json:"semantic,omitempty"`     // "queue" | "topic"; default "queue"
	DefaultTTL  int    `json:"default_ttl,omitempty"`  // seconds; 0 = no TTL
	MaxMessages int    `json:"max_messages,omitempty"` // bounded queue; 0 = unbounded
	Publisher   string `json:"publisher,omitempty"`    // free-form attribution; not enforced
	Period      string `json:"period,omitempty"`       // free-form retention hint; not enforced
	Hold        bool   `json:"hold,omitempty"`         // store publishes without delivering until released
	// Hooks decide on each message published to the channel before any
	// reader sees it: {"channel_publish": [HookDef name | inline webhook]}.
	Hooks hooks.EventHooks `json:"hooks,omitempty"`
	// Webhooks are the outbound webhooks each message published to the
	// channel is delivered to (RFC HX §5A). Written outside a run only; a
	// tenant-, user- or global-scope channel only (on a user-scope channel
	// each user's messages go to that user's webhook, else the tenant's).
	Webhooks []config.ChannelWebhook `json:"webhooks,omitempty"`
}

// ChannelUpdateRequest is the input to Connector.UpdateChannel. Nil
// pointers leave the corresponding field unchanged. Name is in the
// path, not the body (channel name is the primary key — not editable).
type ChannelUpdateRequest struct {
	Description *string `json:"description,omitempty"`
	DefaultTTL  *int    `json:"default_ttl,omitempty"`
	MaxMessages *int    `json:"max_messages,omitempty"`
	Semantic    *string `json:"semantic,omitempty"`
	Hold        *bool   `json:"hold,omitempty"`
	// Hooks replaces the channel's hooks; {} removes them. Absent (or null)
	// leaves them as they are.
	Hooks *hooks.EventHooks `json:"hooks,omitempty"`
	// Webhooks replaces the channel's webhooks; [] removes them. Absent (or
	// null) leaves them as they are. Written outside a run only.
	Webhooks *[]config.ChannelWebhook `json:"webhooks,omitempty"`
}

// ChannelReleaseRequest is the input to Connector.ReleaseChannel — hand the
// oldest Count held messages on a hold: channel to its subscribers. Count 0
// means 1: a release is a single step unless the caller says otherwise.
type ChannelReleaseRequest struct {
	Channel string `json:"channel"`
	Scope   string `json:"scope,omitempty"`
	ScopeID string `json:"scope_id,omitempty"`
	Count   int    `json:"count,omitempty"`
}

// ChannelReleaseResult reports what a release handed over and what is left.
// Released is [] (never null) so a consumer can index it unconditionally.
type ChannelReleaseResult struct {
	Channel       string   `json:"channel"`
	Released      []string `json:"released"`
	ReleasedCount int      `json:"released_count"`
	StillHeld     int      `json:"still_held"`
}

// ChannelPurgeResult is the output of Connector.PurgeChannel — the
// channel name and the count of buffered messages cleared.
type ChannelPurgeResult struct {
	Name   string `json:"name"`
	Purged int    `json:"purged"`
}

// StreamUserRunStatesRequest is the input to Connector.StreamUserRunStates.
// UserID is required; Statuses and Agent are optional filters that match
// the SSE handler's ?status=...&agent=... query params.
type StreamUserRunStatesRequest struct {
	UserID   string   `json:"user_id"`
	Statuses []string `json:"statuses,omitempty"`
	Agent    string   `json:"agent,omitempty"`
	// WalkID narrows the stream to the runs ONE team walk spawned, matched
	// against each event's parent_context.walk_id.
	//
	// The walk's own run id IS that walk id, so a caller that started a team
	// with mode=detach filters by exactly the handle it already holds — no
	// second identifier, and no mapping to look up. This is what makes a live
	// canvas view of a running workflow a filter rather than a feature.
	WalkID string `json:"walk_id,omitempty"`
	// ParentRunID narrows the stream to ONE run's direct children, matched
	// against each event's parent_run_id. The run's own transitions are not
	// in it, nor its grandchildren's: it is the live twin of the listing by
	// parent run. With WalkID, an event must pass both.
	ParentRunID string `json:"parent_run_id,omitempty"`
	// Labels narrows the stream to the runs of walks that carry every one of
	// these labels.
	Labels map[string]string `json:"labels,omitempty"`
	// TenantID + TenantScoped enforce RFC L/N tenant isolation on the stream.
	// When TenantScoped is true, only events whose run TenantID == TenantID are
	// yielded (a tenant principal must not see another tenant's run
	// transitions). Set by every transport (HTTP, gRPC, MCP) from the request
	// principal; false only for open mode, the legacy operator and an admin.
	// An empty TenantID with TenantScoped=true matches only the shared/default
	// ("") tenant — never "all".
	TenantID     string `json:"-"`
	TenantScoped bool   `json:"-"`
}

// RunStateEvent is the payload yielded by RunStateVisitor for each
// state transition. Mirrors runstate.RunStateEvent exactly; defined
// here so the Connector interface doesn't depend on internal/runstate
// (mcp / grpc adapters use only the connector package).
type RunStateEvent struct {
	RunID         string `json:"run_id"`
	AgentID       string `json:"agent_id"`
	Agent         string `json:"agent"`
	UserID        string `json:"user_id"`
	ParentAgentID string `json:"parent_agent_id,omitempty"`
	ParentRunID   string `json:"parent_run_id,omitempty"` // the run that spawned this one; empty for a top-level run
	Status        string `json:"status"`
	StopReason    string `json:"stop_reason,omitempty"`
	Error         string `json:"error,omitempty"`
	TS            string `json:"ts"` // RFC3339
	// ParentContext echoes the run's opaque tracking lineage (v0.12.x).
	// Nil when the run carried no context.
	ParentContext *store.ParentContext `json:"parent_context,omitempty"`
	// AwaitedState / AwaitedOn / HoldExpiresAt: what a "running" run has
	// started waiting on, as runstate.RunStateEvent documents. The end of a
	// wait is a "running" event with AwaitedState empty.
	AwaitedState  string `json:"awaited_state,omitempty"`
	AwaitedOn     string `json:"awaited_on,omitempty"`
	HoldExpiresAt string `json:"hold_expires_at,omitempty"`
	// NeedsPerson, on StreamWalks only: which runs in this walk wait for a
	// person now. Sent on the walk's own row when it changes, with a count of 0
	// when nobody is needed any more. Nil says nothing about it.
	NeedsPerson *awaited.PersonNeeded `json:"needs_person,omitempty"`
	// Content, on StreamWalks only, is "withheld" on a run another person
	// started, shown because a rule grants reading its walk; see Withhold.
	Content string `json:"content,omitempty"`
}

// Withhold leaves out what was said in the run: here, its error text and a
// typed cancel reason.
func (e *RunStateEvent) Withhold() {
	e.Error, e.StopReason = "", store.WithheldStopReason(store.RunStatus(e.Status), e.StopReason)
	e.Content = walkaccess.Withheld
}

// RunOverrides is the per-run override set carried by a RETUNE — the shared
// shape for POST /v1/runs/{run_id}/retune, the RetuneRun RPC, and the overrides
// that ride a steer.
//
// It mirrors the same twelve fields SpawnRunRequest carries, and for the same
// reasons: routing selects WITHIN what the definition declares, the budget knobs
// are raisable except MaxConcurrentChildren (lower-only — the only bound on
// fan-out there is), and the tuning row is pointers because each has a
// meaningful zero that "unset" must stay distinguishable from.
type RunOverrides struct {
	Model    string `json:"model,omitempty"`
	Provider string `json:"provider,omitempty"`
	Tier     string `json:"tier,omitempty"`
	Effort   string `json:"effort,omitempty"`

	MaxTokens             int   `json:"max_tokens,omitempty"`
	MaxIterations         int   `json:"max_iterations,omitempty"`
	UnboundedIterations   *bool `json:"unbounded_iterations,omitempty"`
	MaxConcurrentChildren int   `json:"max_concurrent_children,omitempty"`

	RetryAttempts         *int  `json:"retry_attempts,omitempty"`
	MemoryInjectMaxTokens *int  `json:"memory_inject_max_tokens,omitempty"`
	MemoryIndexMaxBytes   *int  `json:"memory_index_max_bytes,omitempty"`
	InjectToolGuide       *bool `json:"inject_tool_guide,omitempty"`

	// Interactive parks the run at its turn boundaries instead of finishing, so
	// an operator can take hold of one that is already going. Interruption
	// narrows whether and how it may ask a human a question. Both nil = leave
	// what the run has.
	Interactive  *bool                        `json:"interactive,omitempty"`
	Interruption *config.AgentInterruptionACL `json:"interruption,omitempty"`
	// InteractiveTTLSeconds ends a team walk member's park that gets no
	// message within it: the member finishes on its last answer. From its next
	// park; 0 removes it. Refused on any other run.
	InteractiveTTLSeconds *int `json:"interactive_ttl_seconds,omitempty"`
	// WakeOnChildEnd arms (true) or disarms (false) the wake of a parked
	// interactive run when a notify child ends (RFC IA), from its next park.
	// nil = leave what the run has.
	WakeOnChildEnd *bool `json:"wake_on_child_end,omitempty"`
	// Review arms or disarms the hold for an operator's verdict; disarming a
	// held run releases it as approved. nil = leave what the run has.
	Review *bool `json:"review,omitempty"`
	// ToolChoice and OutputFormat each REPLACE the run's own whole; the run
	// adopts them at its next operator turn. nil = leave what the run has.
	ToolChoice   *config.ToolChoice   `json:"tool_choice,omitempty"`
	OutputFormat *config.OutputFormat `json:"output_format,omitempty"`
	// Routing REPLACES the run's own `routing:` block whole (queue_aware,
	// switch_after_ms), as at run start; {} turns queue-aware routing off. It
	// governs the move after a preempted lease from the next call boundary.
	// nil = leave what the run has.
	Routing *config.AgentRouting `json:"routing,omitempty"`
}

// IsZero reports whether the caller supplied no override at all. Transports
// refuse that rather than absorbing it: an empty set means the field names were
// misspelled or mis-nested, and reporting success for a call that changed
// nothing is how that mistake stays invisible.
// Hand-written rather than `o == (RunOverrides{})`: the struct now holds a
// pointer to a slice-bearing type, so the comparison no longer compiles, and a
// quiet switch to reflect.DeepEqual would read a zero-valued pointer as
// "supplied" — the opposite of what this answers.
func (o RunOverrides) IsZero() bool {
	return o.Model == "" && o.Provider == "" && o.Tier == "" && o.Effort == "" &&
		o.MaxTokens == 0 && o.MaxIterations == 0 && o.UnboundedIterations == nil &&
		o.MaxConcurrentChildren == 0 && o.RetryAttempts == nil &&
		o.MemoryInjectMaxTokens == nil && o.MemoryIndexMaxBytes == nil &&
		o.InjectToolGuide == nil && o.Interactive == nil && o.Interruption == nil &&
		o.Review == nil && o.ToolChoice == nil && o.OutputFormat == nil && o.Routing == nil &&
		o.WakeOnChildEnd == nil && o.InteractiveTTLSeconds == nil
}

// ConfiguredRunRequest is a run to create without starting it: a spawn request
// plus the one POST /v1/runs field a spawn request lacks.
type ConfiguredRunRequest struct {
	SpawnRunRequest
	RunTimeoutSeconds int `json:"run_timeout_seconds,omitempty"`
	// Suggestions is POST /v1/runs' per-run `suggestions:` choice (RFC IS),
	// kept on a draft so its start makes the run the request asked for.
	Suggestions *config.Suggestions `json:"suggestions,omitempty"`
}

// ConfiguredRun is a draft as the operations return it. Draft is the stored
// request in the wire's snake_case keys; it never holds a secret.
type ConfiguredRun struct {
	RunID     string          `json:"run_id"`
	AgentID   string          `json:"agent_id,omitempty"`
	SessionID string          `json:"session_id,omitempty"`
	Status    string          `json:"status"`
	Draft     json.RawMessage `json:"draft,omitempty"`
}

// RunSecrets are what a configured run is given at start and never stores.
type RunSecrets struct {
	UserBearer      string            `json:"user_bearer,omitempty"`
	UserCredentials map[string]string `json:"user_credentials,omitempty"`
}

// DecisionModelList is the decision models a caller may ask: the operator's
// names, what each resolves to, and its limits. Nothing here is secret: no
// endpoint and no key name.
type DecisionModelList struct {
	// Default is the name used when a call names no model.
	Default string               `json:"default"`
	Models  []decision.ModelInfo `json:"models"`
}

// --- A team's own channels, for the person who runs the team ---
//
// A team's own channel is stored under a reserved name nothing outside the
// team may address, so the channel operations above refuse it. These address
// it the only way an outside caller may: by team and by the name the team
// gave it. They read; nothing here publishes, acks or purges.

// Where a team's own channel is declared, among the team's stored versions.
const (
	TeamChannelDeclaredActive   = "active"   // by the version a run by name starts
	TeamChannelDeclaredInactive = "inactive" // by a stored version that is not active and not retired
	TeamChannelDeclaredRetired  = "retired"  // only by a retired version
)

// TeamChannelsRequest is the input to Connector.ListTeamChannels.
type TeamChannelsRequest struct {
	Team string `json:"team"`
	// Tenant names the tenant that holds the team, for a caller who sees
	// every tenant. Anyone else reads their own tenant's team and may leave
	// it empty; naming another tenant finds nothing.
	Tenant string `json:"tenant,omitempty"`
}

// TeamChannelDescriptor is one of a team's own channels: its definition, the
// version that declares it, and how much is on it.
type TeamChannelDescriptor struct {
	Name        string `json:"name"`
	Scope       string `json:"scope"`
	Semantic    string `json:"semantic,omitempty"`
	Hold        bool   `json:"hold,omitempty"`
	DefaultTTL  int    `json:"default_ttl,omitempty"`
	MaxMessages int    `json:"max_messages,omitempty"`
	// DeclaredIn says which of the team's versions the definition above was
	// read from (TeamChannelDeclared*), DefID and Version which one exactly.
	// A channel's messages belong to the team, not to a version, so a channel
	// only a retired version declares is still listed.
	DeclaredIn string `json:"declared_in"`
	DefID      string `json:"def_id"`
	Version    int    `json:"version"`
	// The counts are the channel's in the team's tenant. For a user-scoped
	// channel they are summed over every user: there is no per-user figure.
	MessageCount       int64  `json:"message_count"`
	HeldCount          int64  `json:"held_count,omitempty"`
	AwaitingHooksCount int64  `json:"awaiting_hooks_count,omitempty"`
	OldestVisibleAt    string `json:"oldest_visible_at,omitempty"` // RFC3339; empty when nothing is deliverable
	NewestVisibleAt    string `json:"newest_visible_at,omitempty"`
}

// TeamChannelsResponse is the result of Connector.ListTeamChannels. Channels
// is never nil: a team that declares none has an empty list.
type TeamChannelsResponse struct {
	Team     string                  `json:"team"`
	Channels []TeamChannelDescriptor `json:"channels"`
}

// TeamChannelPeekRequest is the input to Connector.PeekTeamChannel.
type TeamChannelPeekRequest struct {
	Team   string `json:"team"`
	Name   string `json:"name"` // the name the team gave the channel, without "./"
	Tenant string `json:"tenant,omitempty"`
	// UserID names whose messages to read on a user-scoped channel. Empty =
	// the caller's own. Another user's is read only by a caller who may read
	// any user's channel; for anyone else the channel is not found.
	UserID      string `json:"user_id,omitempty"`
	FromCursor  string `json:"from_cursor,omitempty"`
	MaxMessages int    `json:"max_messages,omitempty"`
}

// TeamChannelPeekResult is the result of Connector.PeekTeamChannel. Like
// ChannelPeekResult it says where to read on from and commits nothing.
type TeamChannelPeekResult struct {
	Team       string           `json:"team"`
	Name       string           `json:"name"`
	Scope      string           `json:"scope"`
	DeclaredIn string           `json:"declared_in"`
	Messages   []ChannelMessage `json:"messages"`
	NextCursor string           `json:"next_cursor"`
}

// TeamChannelReleaseRequest is the input to Connector.ReleaseTeamChannel: the
// operator's half of a hold on a team's own channel.
type TeamChannelReleaseRequest struct {
	Team   string `json:"team"`
	Name   string `json:"name"`
	Tenant string `json:"tenant,omitempty"`
	// UserID names whose held messages to release on a user-scoped channel,
	// as TeamChannelPeekRequest.UserID names whose to read.
	UserID string `json:"user_id,omitempty"`
	// Count is how many held messages to hand over, oldest first. 0 = 1.
	Count int `json:"count,omitempty"`
}

// TeamChannelReleaseResult reports what a release handed over and what is
// left. Released is [] (never null), like ChannelReleaseResult.Released.
type TeamChannelReleaseResult struct {
	Team          string   `json:"team"`
	Name          string   `json:"name"`
	Released      []string `json:"released"`
	ReleasedCount int      `json:"released_count"`
	StillHeld     int      `json:"still_held"`
}

// RetentionOverrideRequest is one call on the timed override of an agent's
// no-trace mode. Op is "list", "set" or "clear".
//
// Tenant is whose runs the override applies to. Only an admin may name one;
// for a tenant operator, and for an admin that names none, it is the caller's
// own tenant. On op "list" an admin that names none sees every tenant's.
type RetentionOverrideRequest struct {
	Op     string `json:"op"`
	Tenant string `json:"tenant,omitempty"`
	// Agent is the agent whose runs are to be stored (set, clear).
	Agent string `json:"agent,omitempty"`
	// Until is when the override stops applying (set): at most 24 hours ahead.
	Until time.Time `json:"until,omitempty"`
}

// RetentionOverride is one override in force: until Until, runs of Agent in
// Tenant are stored like any other.
type RetentionOverride struct {
	Tenant    string `json:"tenant"`
	Agent     string `json:"agent"`
	Until     string `json:"until"` // RFC 3339
	SetBy     string `json:"set_by,omitempty"`
	CreatedAt string `json:"created_at,omitempty"`
}

// RetentionOverrideResult answers a RetentionOverrideRequest: the overrides
// in force the caller may see (list), the one just set (set), or none
// (clear). Cleared reports whether a clear found one to end.
type RetentionOverrideResult struct {
	Overrides []RetentionOverride `json:"overrides"`
	Cleared   bool                `json:"cleared,omitempty"`
}

// QueueReasonWalkLimit is why a team walk waits: its walk group runs as many as
// it may.
const QueueReasonWalkLimit = "walk_limit"

// WalkGroupRequest is one call on a tenant's walk groups (RFC JR). Op is
// "list", "set" or "delete".
//
// Tenant is whose groups: only an admin may name one, and one that names none
// lists every tenant's and writes to its own. For anyone else it is the
// caller's own tenant, and a write that names another is refused.
type WalkGroupRequest struct {
	Op     string `json:"op"`
	Tenant string `json:"tenant,omitempty"`
	// Name is the group (set, delete).
	Name string `json:"name,omitempty"`
	// MaxRunning is how many of its walks run at once (set): 1 to 1000.
	MaxRunning int `json:"max_running,omitempty"`
}

// WalkGroup is one group and how many of its walks run and wait now. The
// counts include walks the caller may not open.
type WalkGroup struct {
	Tenant     string `json:"tenant"`
	Name       string `json:"name"`
	MaxRunning int    `json:"max_running"`
	Running    int    `json:"running"`
	Queued     int    `json:"queued"`
	UpdatedAt  string `json:"updated_at,omitempty"` // RFC 3339
	UpdatedBy  string `json:"updated_by,omitempty"`
}

// WalkGroupResult answers a WalkGroupRequest: the groups the caller may see
// (list), the one just written (set), or none (delete).
type WalkGroupResult struct {
	Groups []WalkGroup `json:"groups"`
}

// TenantTelemetryRequest is one call of Connector.TenantTelemetry. Tenant is
// whose export it is: only an admin may name one; for anyone else it is the
// caller's own tenant, and naming another is refused.
type TenantTelemetryRequest struct {
	Op     string `json:"op"`
	Tenant string `json:"tenant,omitempty"`
	// Policy is the policy to store (set).
	Policy *TenantTelemetryPolicyInput `json:"policy,omitempty"`
}

// TenantTelemetryPolicyInput is a policy as written.
type TenantTelemetryPolicyInput struct {
	// Endpoint is the OTLP base URL of the tenant's collector (https).
	Endpoint string `json:"endpoint"`
	// Protocol is http/protobuf (default) or grpc.
	Protocol string `json:"protocol,omitempty"`
	// HeadersCredential names a tenant credential, restricted to the
	// endpoint, whose value is the header block (name=value,name=value).
	HeadersCredential string `json:"headers_credential,omitempty"`
	// Signals is what is exported: traces, metrics (the tenant's own series,
	// pushed every minute) or both; empty is traces.
	Signals []string `json:"signals,omitempty"`
	// SamplerRatio is the share of the tenant's traces sent (0..1, at most
	// the operator's cap); nil is 1, or the cap below it.
	SamplerRatio *float64 `json:"sampler_ratio,omitempty"`
	// ContentCapture is "off" (or empty) or "on": the tenant's runs' prompts,
	// answers and tool calls recorded, redacted and cut, on the spans its
	// collector receives. "on" only where the operator allows it.
	ContentCapture string `json:"content_capture,omitempty"`
	// ContentMaxChars is the length each captured field is cut to (256..65536);
	// nil or 0 is 4096.
	ContentMaxChars *int `json:"content_max_chars,omitempty"`
}

// TenantTelemetryPolicy is a stored policy.
type TenantTelemetryPolicy struct {
	Endpoint          string   `json:"endpoint"`
	Protocol          string   `json:"protocol"`
	HeadersCredential string   `json:"headers_credential,omitempty"`
	Signals           []string `json:"signals"`
	SamplerRatio      float64  `json:"sampler_ratio"`
	UpdatedAt         string   `json:"updated_at,omitempty"` // RFC 3339
	UpdatedBy         string   `json:"updated_by,omitempty"`

	// ContentCapture is "off" or "on"; ContentMaxChars the cut of each field.
	ContentCapture  string `json:"content_capture"`
	ContentMaxChars int    `json:"content_max_chars"`
}

// TenantTelemetryStatus is the tenant's export on the replica that answered,
// since it started. Never a header value: LastError is scrubbed of them.
type TenantTelemetryStatus struct {
	Replica string `json:"replica,omitempty"`
	// Exporting: this replica is sending the tenant's spans.
	Exporting      bool   `json:"exporting"`
	ExportedSpans  uint64 `json:"exported_spans"`
	DroppedSpans   uint64 `json:"dropped_spans"`
	ExportFailures uint64 `json:"export_failures"`
	LastSuccessAt  string `json:"last_success_at,omitempty"`
	// LastError is the last export failure, or why the stored policy is not
	// being exported (an expired header credential).
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt string `json:"last_error_at,omitempty"`
}

// TenantTelemetryTest is the answer of one test export.
type TenantTelemetryTest struct {
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	DurationMS int64  `json:"duration_ms"`
}

// TenantTelemetryResult answers a TenantTelemetryRequest: the tenant's policy
// (nil when it has none) and its status, plus whether a delete found one and
// what a test found.
type TenantTelemetryResult struct {
	Tenant  string                 `json:"tenant"`
	Policy  *TenantTelemetryPolicy `json:"policy"`
	Status  *TenantTelemetryStatus `json:"status,omitempty"`
	Deleted bool                   `json:"deleted,omitempty"`
	Test    *TenantTelemetryTest   `json:"test,omitempty"`
}

// MergeSubjectsRequest names two subjects of the tenant ontology, each by its
// document id or its natural key (person:ada-lovelace). Both must be subjects
// of the same scope: the tenant's, where subjects are adopted.
//
// Tenant is whose ontology it is. Only an admin may name one; for anyone else
// it is the caller's own tenant.
type MergeSubjectsRequest struct {
	Tenant    string `json:"tenant,omitempty"`
	Duplicate string `json:"duplicate"`
	Survivor  string `json:"survivor"`
}

// SubjectRef identifies one subject: its document, the document's root chunk
// (the subject node) and its natural key.
type SubjectRef struct {
	DocumentID  string `json:"document_id"`
	RootChunkID string `json:"root_chunk_id"`
	NaturalKey  string `json:"natural_key"`
}

// MergeSubjectsResult reports one merge.
//
// FactsMoved counts the chunks that moved from the duplicate's document under
// the survivor. StatementsRepointed counts the statements copied onto the
// survivor (each original expired, judge_reason "merged");
// StatementsRetired those only expired, because the copy would join the
// survivor to itself or the survivor already holds the same statement;
// StatementsLeft those left on the duplicate untouched, because the caller may
// not link their other end or the survivor's matching statement was retired —
// the links agent's pass on the `merged` event re-points what remains.
type MergeSubjectsResult struct {
	Tenant              string     `json:"tenant"`
	Duplicate           SubjectRef `json:"duplicate"`
	Survivor            SubjectRef `json:"survivor"`
	FactsMoved          int        `json:"facts_moved"`
	StatementsRepointed int        `json:"statements_repointed"`
	StatementsRetired   int        `json:"statements_retired"`
	StatementsLeft      int        `json:"statements_left"`
	// NotAnnounced says why the merge was not published on memory/subjects;
	// "" when it was.
	NotAnnounced string `json:"not_announced,omitempty"`
}

// BindSubjectPrincipalRequest names one subject of the tenant ontology — by its
// document id, its root chunk id or its natural key — and the user to bind it
// to: a subject id of the tenant's users. Principal "" clears the binding.
//
// Tenant is whose ontology it is. Only an admin may name one; for anyone else
// it is the caller's own tenant.
type BindSubjectPrincipalRequest struct {
	Tenant    string `json:"tenant,omitempty"`
	Subject   string `json:"subject"`
	Principal string `json:"principal"`
}

// BindSubjectPrincipalResult reports one bind or clear: the subject, its first
// Path-tree name, the binding after the call (Principal, "" when cleared) and
// before it (Previous). Changed is false when the binding was already as asked.
type BindSubjectPrincipalResult struct {
	Tenant      string `json:"tenant"`
	DocumentID  string `json:"document_id"`
	RootChunkID string `json:"root_chunk_id"`
	NaturalKey  string `json:"natural_key"`
	Path        string `json:"path,omitempty"`
	Principal   string `json:"principal"`
	Previous    string `json:"previous,omitempty"`
	Changed     bool   `json:"changed"`
}

// Ontology plan ops (OntologyChange.Op).
const (
	OntologyPlanRetire = "retire"
	OntologyPlanRename = "rename"
	OntologyPlanMove   = "move"
	OntologyPlanEdit   = "edit"
	OntologyPlanDelete = "delete"
	// OntologyPlanProposal plans an open proposal of the ontology by its chunk
	// id (OntologyChange.ID): a change or retire proposal as the direct changes
	// accepting it makes, an add proposal as OntologyPlanAdd.
	OntologyPlanProposal = "proposal"
	// OntologyPlanAdd is the op a plan reports for an add proposal: accepting
	// it puts a new entry in force, which nothing stored rests on (risk none).
	// Asked directly, with Seq and Entry, it plans adding back an entry of
	// release Seq that the ontology no longer holds (RFC GQ P5.7).
	OntologyPlanAdd = "add"
	// OntologyPlanUnretire plans clearing a retired entry's status: it is
	// offered for new writes again (risk none).
	OntologyPlanUnretire = "unretire"
	// OntologyPlanRelease plans rolling the ontology back to release Seq: the
	// direct changes that make the ontology in force declare what the release
	// declared, each carrying Release (RFC GQ P5.7, D8), plus an OntologyPlanUnmerge
	// per concept merge recorded since the release (RFC HU P3). It is the
	// request's only change.
	OntologyPlanRelease = "release"
	// OntologyPlanMerge plans merging the class Entry into the class Into (RFC GQ
	// P7.10): the class_merge job moves Entry's rows to Into's name, then Entry's
	// entry goes, or stays retired when Into already records a former name. Two
	// concepts of one scheme merge too (RFC HU P3): the concept_merge job moves
	// Entry's narrower concepts under Into, re-points Entry's placements and tags to
	// Into, and Entry stays retired with @merged_into.
	OntologyPlanMerge = "merge"
	// OntologyPlanUnmerge is a fixed change a rollback plan carries (never asked
	// for): undoing a concept merge recorded since the release, its placements
	// and tenant-scope tags included (RFC HU P3).
	OntologyPlanUnmerge = "unmerge"
	// OntologyPlanMoveScheme plans moving a scheme's concepts, in place and
	// keeping every chunk id, into a scheme document or back into the ontology
	// document (RFC GM P1.5 PR7). Entry is the scheme entry's chunk id. The
	// direction is the scheme's own: one whose entry names a scheme document
	// (@document) moves inline, any other moves into a document. Parent, for a
	// move into a document only, names an existing empty tenant document;
	// omitted, applying the move creates one. It is the request's only change.
	OntologyPlanMoveScheme = "move_scheme"
)

// OntologyPlanMaxRequestBytes bounds one plan request on every transport, measured
// on its JSON (the HTTP body, the MCP arguments, and for gRPC the changes encoded
// as HTTP would carry them), so none accepts a larger plan than another beyond a
// few bytes of framing. The Document's own caps (50 changes, a 32 KiB edit body)
// fit inside it.
const OntologyPlanMaxRequestBytes = 64 << 10

// Risk classes of a planned change (OntologyPlannedChange.Risk).
const (
	// OntologyRiskDestroys: applying the change would lose stored rows — the
	// rows keyed by a chunk id of the entry's subtree are deleted with it, and
	// those keyed by its name are left naming nothing.
	OntologyRiskDestroys = "destroys"
	// OntologyRiskStales: stored rows would need rework (a rename, a move, a
	// retirement, an edit of identity or a characteristic, with dependents).
	OntologyRiskStales = "stales"
	// OntologyRiskNone: nothing stored rests on what the change touches.
	OntologyRiskNone = "none"
)

// What a change does to one kind of dependent (OntologyPlanCount.Effect).
const (
	OntologyEffectDestroyed = "destroyed" // deleted with the entry
	OntologyEffectOrphaned  = "orphaned"  // kept, naming an entry that is gone
	OntologyEffectStale     = "stale"     // kept, needs rework
	OntologyEffectKept      = "kept"      // not affected; shown for reference
)

// OntologyChange is one change a plan is asked about. Entry is an in-force entry
// of the tenant ontology by its chunk id. Name is a rename's new name, Parent a
// move's new parent (an entry of the same section, or the section itself), Body
// an edit's new body. ID is, for op proposal only, an open proposal's chunk id;
// such a change carries no other field. Seq is a release's sequence number:
// for op release (its only field) and op add (with Entry, a chunk id of that
// release).
type OntologyChange struct {
	Op     string `json:"op"`
	Entry  string `json:"entry"`
	Name   string `json:"name,omitempty"`
	Parent string `json:"parent,omitempty"`
	Body   string `json:"body,omitempty"`
	ID     string `json:"id,omitempty"`
	Seq    int64  `json:"seq,omitempty"`
	// Into is, for op merge only, the survivor's chunk id: a class (RFC GQ P7.10) or
	// a concept of the same scheme (RFC HU P3).
	Into string `json:"into,omitempty"`
}

// PlanOntologyRequest asks what a set of changes would do to the tenant
// ontology's dependents. Tenant is whose ontology it is: only an admin may
// name one; for anyone else it is the caller's own tenant.
type PlanOntologyRequest struct {
	Tenant  string           `json:"tenant,omitempty"`
	Changes []OntologyChange `json:"changes"`
	// RunQuestions runs the ontology's competency questions against the tenant
	// scope as it is now, and says which of them rest on what Changes would
	// retire or delete (RFC GQ P7.4). With it, Changes may be empty: the plan is
	// then of the ontology as it stands.
	RunQuestions bool `json:"run_questions,omitempty"`
}

// OntologyPlanEntry names an entry of the ontology: its chunk, its name, the
// section it is in (classes, relations, schemes, instances) and what it is
// there (class, relation, scheme, concept, instance).
type OntologyPlanEntry struct {
	ChunkID string `json:"chunk_id"`
	Name    string `json:"name"`
	Section string `json:"section"`
	Kind    string `json:"kind"`
}

// OntologyPlanCount is one kind of dependent of a change. N is the whole
// tenant: TenantScope is the part in the tenant scope and OtherScopes the part
// in user and agent scopes, which are counted and never listed. Sample is up
// to five ids from the tenant scope only.
type OntologyPlanCount struct {
	N           int            `json:"n"`
	Effect      string         `json:"effect"`
	TenantScope int            `json:"tenant_scope"`
	OtherScopes int            `json:"other_scopes,omitempty"`
	ByStatus    map[string]int `json:"by_status,omitempty"`
	Sample      []string       `json:"sample,omitempty"`
}

// OntologyPlannedChange is the plan of one change: the entry, its risk class,
// each dependent's count, and the entries of its subtree that go with it.
type OntologyPlannedChange struct {
	Op      string                       `json:"op"`
	Entry   OntologyPlanEntry            `json:"entry"`
	Risk    string                       `json:"risk"`
	Counts  map[string]OntologyPlanCount `json:"counts"`
	Subtree []OntologyPlanEntry          `json:"subtree,omitempty"`
	// Notes say what the counts cannot: a rename the runtime cannot yet
	// carry through, a body edit that changes only the meaning.
	Notes []string `json:"notes,omitempty"`
	// Proposal is the proposal's chunk id when the change is one accepting it
	// makes (op proposal); absent for a direct change.
	Proposal string `json:"proposal,omitempty"`
	// Release is the release a rollback plans toward (op release): every change
	// it expands to carries it. Absent for any other change.
	Release int64 `json:"release,omitempty"`
	// Job is what the ontology job the change would start would do (RFC GQ P5):
	// the class-rename job for a rename of a class something rests on, the
	// concept re-tag job for a change that moves a concept's or scheme's tag
	// (Job.Kind says which); absent for every other change.
	Job *OntologyRenameJobPlan `json:"job,omitempty"`
}

// OntologyRenameJobPlan is the ontology job a change would start: the rows
// each step rewrites, whether it can run now, and — for a class rename — the
// stored keys that would collide under the new name. Blocked says why the
// rename is refused (rename_job_pending); Collisions refuse it too
// (rename_identity_collision). Kind is class_rename or concept_retag; a
// concept_retag block carries TagMoves and never collisions.
type OntologyRenameJobPlan struct {
	Steps      []OntologyRenameJobStep   `json:"steps"`
	Runnable   bool                      `json:"runnable"`
	Blocked    []string                  `json:"blocked,omitempty"`
	Collisions []OntologyRenameCollision `json:"collisions,omitempty"`
	// CollisionsTotal counts every collision; Collisions lists the first five, of
	// the tenant scope only. CollisionsOtherScopes is the part of the total in
	// user and agent scopes, counted and never listed.
	CollisionsTotal       int `json:"collisions_total"`
	CollisionsOtherScopes int `json:"collisions_other_scopes,omitempty"`
	// ScopesNotCounted is the user and agent scopes the plan could not count.
	ScopesNotCounted int `json:"scopes_not_counted"`
	// Running is the unfinished rename job of the tenant, when one exists: a
	// second rename waits for it.
	Running *OntologyJobStatus `json:"running,omitempty"`
	Notes   []string           `json:"notes,omitempty"`
	// Kind is the job's kind: class_rename or concept_retag.
	Kind string `json:"kind,omitempty"`
	// TagMoves (concept_retag) are the tags the change moves, the topmost only:
	// every tag equal to From, or under it, becomes To with the same rest.
	TagMoves []OntologyTagMove `json:"tag_moves,omitempty"`
}

// OntologyTagMove is one tag a concept re-tag job moves.
type OntologyTagMove struct {
	From string `json:"from"`
	To   string `json:"to"`
}

// OntologyRenameJobStep is one step of the rename job: the stored rows under
// the old name, in the tenant scope and in user and agent scopes.
type OntologyRenameJobStep struct {
	Name        string `json:"name"`
	TenantScope int    `json:"tenant_scope"`
	OtherScopes int    `json:"other_scopes,omitempty"`
}

// OntologyRenameCollision is a stored key that the rename would turn into a
// key another row already holds: Column is identity_key or natural_key, Key
// the key as stored, Into the key it would become, Holder the row holding it.
type OntologyRenameCollision struct {
	Column string `json:"column"`
	Key    string `json:"key"`
	Into   string `json:"into"`
	Holder string `json:"holder"`
}

// OntologyJobStatus is a job carrying an ontology change through stored rows:
// its state (running, done, blocked, abandoned), the step it is at, and the
// rows each step has rewritten.
type OntologyJobStatus struct {
	ID    string         `json:"id"`
	Kind  string         `json:"kind"`
	Entry string         `json:"entry"`
	From  []string       `json:"from"`
	To    string         `json:"to"`
	State string         `json:"state"`
	Step  string         `json:"step,omitempty"`
	Done  map[string]int `json:"done,omitempty"`
	Error string         `json:"error,omitempty"`
	// Remain is the rows still under an old name in the scope the job is at.
	Remain int `json:"remaining"`
	// Scope is the kind of scope the job is at (tenant, user, agent); ScopesDone
	// the scopes it has finished, the tenant scope first.
	Scope      string `json:"scope,omitempty"`
	ScopesDone int    `json:"scopes_done,omitempty"`
	// ToTags is a concept re-tag's new tags, index-aligned with From (the old
	// ones); To then joins them for reading.
	ToTags []string `json:"to_tags,omitempty"`
	// ScopesTotal is the scopes the job walks (the tenant scope and every user and
	// agent scope of the tenant), and CreatedAt / UpdatedAt the job row's times (unix
	// nanoseconds). Set by the status read and the resume (GetOntologyJob,
	// ResumeOntologyJob); absent from the job an ontology write answers with.
	ScopesTotal int   `json:"scopes_total,omitempty"`
	CreatedAt   int64 `json:"created_at,omitempty"`
	UpdatedAt   int64 `json:"updated_at,omitempty"`
	// Alias is how a finished class merge (RFC GQ P7.10) ended: written (the
	// merged class's entry went and the survivor records it as @renamed_from) or
	// not_written (the survivor already records a former name, so the merged
	// class stays retired as a tombstone). Absent for every other job.
	Alias string `json:"alias,omitempty"`
}

// GetOntologyJobRequest reads a tenant's ontology job. Tenant: only an admin may
// name one; for anyone else it is the caller's own tenant.
type GetOntologyJobRequest struct {
	Tenant string `json:"tenant,omitempty"`
}

// ResumeOntologyJobRequest gives the tenant's unfinished ontology job one slice of
// work. ID is required and must be that job's id: a resume aimed at a job that has
// since finished is refused rather than carrying on another one. An empty ID is
// ErrOntologyJobIDRequired.
type ResumeOntologyJobRequest struct {
	Tenant string `json:"tenant,omitempty"`
	ID     string `json:"id,omitempty"`
}

// OntologyJobResult is a tenant's ontology job: the unfinished one when there is
// one, else the one updated last. Job is nil when the tenant never had one (a status
// read only; a resume without an unfinished job is refused).
type OntologyJobResult struct {
	Tenant string             `json:"tenant"`
	Job    *OntologyJobStatus `json:"job"`
}

// RefitLensMapRequest refits one lens's map of the tenant's documents now (RFC HU
// P6), rather than waiting for the projection sweeper. Lens is required: a lens of
// the ontology's Lenses section in force, or the built-in raw lens "raw". Tenant:
// only an admin may name one; for anyone else it is the caller's own tenant.
type RefitLensMapRequest struct {
	Tenant string `json:"tenant,omitempty"`
	Lens   string `json:"lens"`
}

// RefitLensMapResult is what a refit did to the lens's map. Status is fitted (a new
// map version was saved and the documents placed on it), raced (another pass saved
// that version first; nothing was placed) or skipped (nothing was fitted: Note says
// why — the 3D map is off, no embedder or vector store, too few documents with a
// vector in the lens). Version is the map's version and LensVersion the lens basis
// it was fitted in (0 for a raw lens). Documents is the corpus the map places: the
// tenant's documents every member may read, with a document-level annotation.
// Placed and Removed count the places written and the places of documents that left
// the corpus. More: the call's place limit stopped it with documents still to place;
// the sweeper places them.
type RefitLensMapResult struct {
	Tenant      string `json:"tenant"`
	Lens        string `json:"lens"`
	Status      string `json:"status"`
	Note        string `json:"note,omitempty"`
	Model       string `json:"model,omitempty"`
	Version     int    `json:"version,omitempty"`
	LensVersion int    `json:"lens_version,omitempty"`
	Documents   int    `json:"documents"`
	Placed      int    `json:"placed"`
	Removed     int    `json:"removed"`
	More        bool   `json:"more,omitempty"`
}

// ApplyOntologyRollbackRequest applies the plan of rolling the tenant ontology back
// to release Seq (RFC GQ P5.7): PlanFingerprint is the fingerprint of the plan of
// {op: release, seq}, which the rollback computes again and refuses unless it is
// the same. Tenant: only an admin may name one.
type ApplyOntologyRollbackRequest struct {
	Tenant          string `json:"tenant,omitempty"`
	Seq             int64  `json:"seq"`
	PlanFingerprint string `json:"plan_fingerprint"`
	// RunQuestions runs the competency questions immediately before the
	// rollback writes and again once it applied, and answers both
	// (ApplyOntologyRollbackResult.QuestionsRun, RFC GQ P7.4b). A refused
	// rollback answers no run.
	RunQuestions bool `json:"run_questions,omitempty"`
}

// OntologyRollbackStep is one write a rollback made: the op, the entry's chunk id
// and name.
type OntologyRollbackStep struct {
	Op    string `json:"op"`
	Entry string `json:"entry"`
	Name  string `json:"name"`
	// NewID is the chunk an entry added back was written as (ruling Q6).
	NewID string `json:"new_id,omitempty"`
}

// OntologyRollbackReport says what rolling the ontology back to a release did.
type OntologyRollbackReport struct {
	Release int64 `json:"release"`
	// ReleaseContentVersion is what the release declared; ContentVersion what the
	// ontology in force declares after the rollback. Matches is their equality.
	ReleaseContentVersion string                 `json:"release_content_version"`
	ContentVersion        string                 `json:"content_version"`
	Matches               bool                   `json:"matches"`
	Risk                  string                 `json:"risk"`
	Applied               []OntologyRollbackStep `json:"applied"`
	// RenameJobs are the ontology jobs the rollback started: the class-rename jobs
	// of its renames, and the concept_unmerge job of each merge it undid.
	RenameJobs []OntologyJobStatus `json:"rename_jobs,omitempty"`
	// RollbackRelease is the release taken of the ontology the rollback left.
	RollbackRelease int64    `json:"rollback_release,omitempty"`
	Notes           []string `json:"notes,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
}

// Where a scheme move takes the scheme's concepts (MoveOntologySchemeRequest.To).
const (
	SchemeMoveToDocument = "document"
	SchemeMoveToInline   = "inline"
)

// MoveOntologySchemeRequest moves a scheme's concepts into a scheme document, or
// back into the ontology document, in place: every concept keeps its chunk id
// (RFC GM P1.5 PR7). Scheme is the scheme entry's chunk id or its name. To is
// SchemeMoveToDocument or SchemeMoveToInline. DocumentID, for To document only,
// names an existing empty tenant document; omitted, the move creates one.
// PlanFingerprint is the fingerprint of the plan of {op: move_scheme}, which the
// move computes again and refuses unless it is the same. Tenant: only an admin
// may name one.
type MoveOntologySchemeRequest struct {
	Tenant          string `json:"tenant,omitempty"`
	Scheme          string `json:"scheme"`
	To              string `json:"to"`
	DocumentID      string `json:"document_id,omitempty"`
	PlanFingerprint string `json:"fingerprint,omitempty"`
}

// OntologySchemeMoveReport says what a scheme move did.
type OntologySchemeMoveReport struct {
	Scheme OntologyPlanEntry `json:"scheme"`
	To     string            `json:"to"`
	// FromDocument and ToDocument are the documents the concepts left and went
	// to; DocumentCreated says the move created ToDocument.
	FromDocument    string `json:"from_document"`
	ToDocument      string `json:"to_document"`
	DocumentCreated bool   `json:"document_created,omitempty"`
	// Concepts counts the scheme's concepts in force; Chunks every chunk moved,
	// proposals and retired concepts included.
	Concepts int `json:"concepts"`
	Chunks   int `json:"chunks"`
	// ContentVersionBefore and ContentVersion are the content versions in force
	// before and after the move.
	ContentVersionBefore string `json:"content_version_before"`
	ContentVersion       string `json:"content_version"`
	// Release is the release taken of the ontology the move left (0: none).
	Release  int64    `json:"release,omitempty"`
	Notes    []string `json:"notes,omitempty"`
	Warnings []string `json:"warnings,omitempty"`
}

// MoveOntologySchemeResult is an applied scheme move.
type MoveOntologySchemeResult struct {
	Tenant string                   `json:"tenant"`
	Move   OntologySchemeMoveReport `json:"move"`
}

// CreateOntologySchemeDocumentRequest asks for a scheme document for an empty
// scheme (RFC GM P1.5, plan question 3). Scheme is the name of an in-force
// scheme. Title defaults to "<scheme> concepts"; Path to the ontology
// document's Path name plus "-schemes/<scheme>". PlanFingerprint is passed to
// the entry write, for a scheme something rests on. Tenant: only an admin may
// name one.
type CreateOntologySchemeDocumentRequest struct {
	Tenant          string `json:"tenant,omitempty"`
	Scheme          string `json:"scheme"`
	Title           string `json:"title,omitempty"`
	Path            string `json:"path,omitempty"`
	PlanFingerprint string `json:"fingerprint,omitempty"`
}

// CreateOntologySchemeDocumentResult is the scheme document made: its id and
// Path name, and the ontology's content version after the reference was
// written. Tenant is whose ontology it is.
type CreateOntologySchemeDocumentResult struct {
	Tenant         string `json:"tenant"`
	Scheme         string `json:"scheme"`
	DocumentID     string `json:"document_id"`
	Path           string `json:"path"`
	ContentVersion string `json:"content_version,omitempty"`
}

// ApplyOntologyRollbackResult is an applied rollback.
type ApplyOntologyRollbackResult struct {
	Tenant   string                 `json:"tenant"`
	Rollback OntologyRollbackReport `json:"rollback"`
	// QuestionsRun is present only when the request asked for it.
	QuestionsRun *OntologyQuestionsCompare `json:"questions_run,omitempty"`
}

// AcceptOntologyChangeRequest accepts an open change or retire proposal of the
// tenant ontology (RFC GQ P4.2): the change it carries is applied to the entry it
// names. A scheme proposal is accepted with its concepts (RFC HU P6). PlanFingerprint is the fingerprint of a plan of the proposal, needed when
// that plan classes the change destroys or stales. Tenant: only an admin may name
// one.
type AcceptOntologyChangeRequest struct {
	Tenant          string `json:"tenant,omitempty"`
	ChunkID         string `json:"chunk_id"`
	PlanFingerprint string `json:"plan_fingerprint,omitempty"`
	// RunQuestions runs the competency questions immediately before the accept
	// writes and again once it applied, and answers both
	// (AcceptOntologyChangeResult.QuestionsRun, RFC GQ P7.4b). A refused accept
	// answers no run.
	RunQuestions bool `json:"run_questions,omitempty"`
	// Margins is, for a generated scheme drawn from a draft (RFC HU P6), the margin
	// its placements job needs per level, keyed by the level ("1", "2", ...) as
	// node_stats assign takes it: at most 1, a negative one turns the level off.
	// Absent means level 1 at 0 and level 2 at 0.03. Ignored for any
	// other proposal.
	Margins map[string]float64 `json:"margins,omitempty"`
}

// OntologyChangeAcceptReport says what accepting a change or retire proposal did.
type OntologyChangeAcceptReport struct {
	Proposal   string `json:"proposal"`
	Target     string `json:"target"`
	TargetName string `json:"target_name"`
	Kind       string `json:"kind"`
	Op         string `json:"op"`
	// Applied lists what was written to the target: retire, rename, move, edit.
	Applied []string `json:"applied"`
	// Risk is the plan's highest risk over the changes; Counts what it found resting
	// on them (by kind of dependent, summed); Complete whether every scope was counted.
	Risk     string         `json:"risk"`
	Counts   map[string]int `json:"counts,omitempty"`
	Complete bool           `json:"complete"`
	// Superseded are the other open proposals of the same target and op, rejected.
	Superseded []string `json:"superseded,omitempty"`
	Warnings   []string `json:"warnings,omitempty"`
	// Job is the class_merge job a retire with merge_into started (RFC GQ P7.10), as
	// its first slice left it; absent for every other change.
	Job *OntologyJobStatus `json:"job,omitempty"`
}

// OntologySchemeAcceptReport says what accepting a scheme proposal put in force: a
// whole scheme (Scheme set) with its concepts, a lone concept, or an import.
type OntologySchemeAcceptReport struct {
	Scheme         string   `json:"scheme,omitempty"`
	Concepts       int      `json:"concepts"`
	SectionCreated bool     `json:"section_created,omitempty"`
	Warnings       []string `json:"warnings,omitempty"`
	// Job is the placements job a generated scheme drawn from a draft started (RFC
	// HU P6): it files the draft's placement proposals in the background, and the
	// ontology job status reads it. Empty when no job was started.
	Job string `json:"job,omitempty"`
}

// AcceptOntologyChangeResult is an applied accept. ChangeAccepted (a change or retire
// proposal) and SchemeAccepted (a scheme proposal, RFC HU P6) are the fields HTTP's
// accept answers beside the ontology's state; exactly one is set.
type AcceptOntologyChangeResult struct {
	Tenant         string                      `json:"tenant"`
	ChangeAccepted *OntologyChangeAcceptReport `json:"change_accepted,omitempty"`
	SchemeAccepted *OntologySchemeAcceptReport `json:"scheme_accepted,omitempty"`
	// QuestionsRun is present only when the request asked for it.
	QuestionsRun *OntologyQuestionsCompare `json:"questions_run,omitempty"`
}

// PlanOntologyResult is a plan. It wrote nothing. Fingerprint identifies the
// ontology it was computed against (a later change that destroys or stales
// will be asked for it). Issues are the advisories of the ontology as it would
// read after every change; NewIssues those it does not report now.
// ScopesCounted / ScopesSkipped are the user and agent scopes counted and
// those left out (a fault, or the plan's time budget), in which case Complete
// is false and the other-scope counts are a floor.
type PlanOntologyResult struct {
	Tenant        string                  `json:"tenant"`
	Fingerprint   string                  `json:"fingerprint"`
	Changes       []OntologyPlannedChange `json:"changes"`
	Issues        []string                `json:"issues"`
	NewIssues     []string                `json:"new_issues"`
	ScopesCounted int                     `json:"scopes_counted"`
	ScopesSkipped int                     `json:"scopes_skipped"`
	Complete      bool                    `json:"complete"`

	// ContentVersion names what the ontology in force declares now, before the
	// changes. Unlike Fingerprint it moves only when an in-force entry does (not on a
	// proposal, a review rule or a reorder). "" when the ontology could not be read
	// whole.
	ContentVersion string `json:"content_version"`

	// Questions is the run of the competency questions, present only when the
	// request asked for it (RunQuestions).
	Questions *OntologyQuestionsRun `json:"questions,omitempty"`
}

// The result of one competency question (OntologyQuestionResult.Result).
const (
	// OntologyQuestionPass: a resolved source is among the first TopDocuments
	// documents a search for the question returns.
	OntologyQuestionPass = "pass"
	// OntologyQuestionFail: some source resolved and none is among them.
	OntologyQuestionFail = "fail"
	// OntologyQuestionUnresolved: no source of the question resolved.
	OntologyQuestionUnresolved = "unresolved"
	// OntologyQuestionNotRun: no embedder, or the run's time budget ran out.
	OntologyQuestionNotRun = "not_run"
)

// OntologyQuestionsRun is a run of the tenant ontology's competency questions
// (RFC GQ P7.4): each question's title searched in the tenant scope with the
// ontology's own documents left out, and its expected sources looked for among
// the first TopDocuments documents. Nothing is stored, and no document title is
// returned.
//
// Ran counts the questions that got a verdict (pass, fail or unresolved);
// NotRun those that did not. Complete is false when any question was not run.
// Unavailable says why questions were not run when the reason is the server's
// (no embedder, a failed search), "" otherwise. Backend names the search that
// ran. Issues are the Questions section's own advisories and each question's,
// prefixed with the question. Note is set when a retire or delete was counted
// against the sources: a retired or deleted entry's documents stay searchable,
// so OutOfForce and WouldFail are a dependency verdict, not a search result.
type OntologyQuestionsRun struct {
	Ran          int                      `json:"ran"`
	Pass         int                      `json:"pass"`
	Fail         int                      `json:"fail"`
	Unresolved   int                      `json:"unresolved"`
	NotRun       int                      `json:"not_run"`
	Complete     bool                     `json:"complete"`
	TopDocuments int                      `json:"top_documents"`
	Backend      string                   `json:"backend"`
	Unavailable  string                   `json:"unavailable,omitempty"`
	Issues       []string                 `json:"issues"`
	Note         string                   `json:"note,omitempty"`
	Questions    []OntologyQuestionResult `json:"questions"`
}

// OntologyQuestionResult is one question's run, in document order. OutOfForce:
// a resolved source's document is of a class the plan's changes retire or
// delete (subclasses and former names included), or is the subject of an
// instance they retire or delete. WouldFail: the question passes now and every
// source that put it among the first documents is out of force.
type OntologyQuestionResult struct {
	ChunkID    string                   `json:"chunk_id"`
	Question   string                   `json:"question"`
	Groups     []string                 `json:"groups,omitempty"`
	Result     string                   `json:"result"`
	Sources    []OntologyQuestionSource `json:"sources"`
	OutOfForce bool                     `json:"out_of_force"`
	WouldFail  bool                     `json:"would_fail"`
}

// OntologyQuestionSource is one @expect line of a question. DocumentID is the
// document it resolved to ("" with Issue when it did not); Rank its place among
// the documents the search returned, 1 first (0 when it was not returned or the
// question was not run); OutOfForce as on the question, for this source alone.
type OntologyQuestionSource struct {
	Form       string `json:"form"`
	Value      string `json:"value"`
	DocumentID string `json:"document_id,omitempty"`
	Rank       int    `json:"rank,omitempty"`
	Issue      string `json:"issue,omitempty"`
	OutOfForce bool   `json:"out_of_force,omitempty"`
}

// OntologyQuestionAbsent is OntologyQuestionChange.Result for a question that
// passed before a write and is not in the run after it.
const OntologyQuestionAbsent = "absent"

// OntologyQuestionsCompare is the competency questions run before and after an
// ontology write: accepting a proposal, or rolling back to a release, asked with
// run_questions (RFC GQ P7.4b). Before is the run against the ontology as it
// stood immediately before the write; After the run once the write returned.
// Neither counts a change as out of force: each is a run of the ontology as it
// stands. StoppedPassing lists the questions that passed before and do not
// pass after, each with its result after. Nothing is stored.
//
// After is nil, with Unavailable saying why, when the run after the write
// failed; the write stands either way. Note is set when the write started a
// job (a class rename or a class merge): After is the state right after the
// call returned, before the job carried the change through stored rows.
type OntologyQuestionsCompare struct {
	Before         OntologyQuestionsRun     `json:"before"`
	After          *OntologyQuestionsRun    `json:"after,omitempty"`
	StoppedPassing []OntologyQuestionChange `json:"stopped_passing"`
	Unavailable    string                   `json:"unavailable,omitempty"`
	Note           string                   `json:"note,omitempty"`
}

// OntologyQuestionChange is a question that stopped passing: its chunk, its
// text, and its result after the write (fail, unresolved, not_run, or absent
// when it is no longer in the run).
type OntologyQuestionChange struct {
	ChunkID  string `json:"chunk_id"`
	Question string `json:"question"`
	Result   string `json:"result"`
}

// OntologyRelease is the header of one complete release of the tenant
// ontology (RFC GQ P3): a copy taken when it was confirmed (confirm), when an
// accepted change was applied (apply) or rolled back (rollback), or before
// either when the ontology had moved without one (catch_up).
type OntologyRelease struct {
	Seq int64 `json:"seq"`
	// ContentVersion is what the ontology declared then, as stamped on the rows
	// written under it; Fingerprint the plan fingerprint it had.
	ContentVersion string `json:"content_version"`
	Fingerprint    string `json:"fingerprint"`
	Reason         string `json:"reason"`
	// Actor is the user who took it, "" when none was known.
	Actor     string `json:"actor,omitempty"`
	CreatedAt int64  `json:"created_at"` // unix nanoseconds
	// Entries is how many chunks of the ontology document it copied.
	Entries int `json:"entries"`
	// Redacted: a subject erasure changed the release (an entry or its plan
	// summary). ContentVersion stays as recorded, so the copy no longer hashes to it.
	Redacted bool `json:"redacted,omitempty"`
}

// ListOntologyReleasesRequest lists a tenant's releases. Tenant: only an admin
// may name one; for anyone else it is the caller's own tenant.
type ListOntologyReleasesRequest struct {
	Tenant string `json:"tenant,omitempty"`
}

// ListOntologyReleasesResult is every complete release kept (the newest 50),
// newest first.
type ListOntologyReleasesResult struct {
	Tenant   string            `json:"tenant"`
	Releases []OntologyRelease `json:"releases"`
}

// GetOntologyReleaseRequest reads one release by its sequence number.
type GetOntologyReleaseRequest struct {
	Tenant string `json:"tenant,omitempty"`
	Seq    int64  `json:"seq"`
}

// GetOntologyReleaseResult is one release: its header, the plan summary of the
// change it applied (an apply release; absent otherwise) and the ontology it
// copied, rendered as Markdown.
type GetOntologyReleaseResult struct {
	Tenant      string          `json:"tenant"`
	Release     OntologyRelease `json:"release"`
	PlanSummary json.RawMessage `json:"plan_summary,omitempty"`
	ExportMD    string          `json:"export_md"`
}

// DiffOntologyReleasesRequest compares two releases, or a release with the
// ontology in force: From is a release's sequence number, To another's, or 0
// for the ontology as it stands now.
type DiffOntologyReleasesRequest struct {
	Tenant string `json:"tenant,omitempty"`
	From   int64  `json:"from"`
	To     int64  `json:"to,omitempty"`
}

// One entry's change in a diff (OntologyEntryDiff.Change).
const (
	OntologyDiffAdded   = "added"
	OntologyDiffRemoved = "removed"
	OntologyDiffChanged = "changed"
	// OntologyDiffErased: a subject erasure redacted the entry from a release on
	// either side, so it carries no state and is not compared.
	OntologyDiffErased = "erased"
)

// What changed about an entry present on both sides (OntologyEntryDiff.Changed).
const (
	OntologyDiffRenamed    = "renamed"
	OntologyDiffMoved      = "moved"
	OntologyDiffKind       = "kind"
	OntologyDiffStatus     = "status"
	OntologyDiffMeaning    = "meaning"
	OntologyDiffDirectives = "directives"
)

// OntologyDiffSide names one side of a diff: a release, or the ontology in
// force (Current).
type OntologyDiffSide struct {
	Seq            int64  `json:"seq,omitempty"`
	Current        bool   `json:"current,omitempty"`
	ContentVersion string `json:"content_version"`
	// Redacted: the release on this side was changed by a subject erasure.
	Redacted bool `json:"redacted,omitempty"`
}

// OntologyEntryState is an entry as one side declares it. Parent is the chunk
// of the entry it sits under (its superclass, parent kind, broader concept or
// scheme, parent instance; a grammar's class), "" at the top of its section;
// ParentName that entry's name. Directives is the entry's parsed declaration
// without its name, status, meaning and parent, as JSON.
type OntologyEntryState struct {
	Name       string          `json:"name"`
	Parent     string          `json:"parent,omitempty"`
	ParentName string          `json:"parent_name,omitempty"`
	Status     string          `json:"status,omitempty"`
	Meaning    string          `json:"meaning,omitempty"`
	Directives json.RawMessage `json:"directives"`
}

// OntologyEntryDiff is one entry that differs between the two sides, by its
// chunk id: a rename keeps the chunk, so it is one changed entry, never an add
// and a remove. Kind is class, relation, scheme, concept, instance or grammar
// (on the To side when present). Before is absent for an added entry, After for
// a removed one; Changed lists what differs on a changed one.
type OntologyEntryDiff struct {
	ChunkID string              `json:"chunk_id"`
	Kind    string              `json:"kind"`
	Change  string              `json:"change"`
	Changed []string            `json:"changed,omitempty"`
	Before  *OntologyEntryState `json:"before,omitempty"`
	After   *OntologyEntryState `json:"after,omitempty"`
}

// DiffOntologyReleasesResult is every in-force entry that differs between From
// and To, ordered by kind, then name, then chunk id. Proposals, the Review
// section, section headers and sibling order are not compared, as the content
// version does not count them. Issues notes what a side could not read.
type DiffOntologyReleasesResult struct {
	Tenant  string              `json:"tenant"`
	From    OntologyDiffSide    `json:"from"`
	To      OntologyDiffSide    `json:"to"`
	Changes []OntologyEntryDiff `json:"changes"`
	Issues  []string            `json:"issues"`
}

// ReviewQueueFilter narrows the review queue (ListReviewQueue) and selects
// what a bulk ruling rules (RuleStatementsRequest.Filter). Every field is
// optional and they combine with AND; the zero value is every proposal of the
// scope. A filter never shows more than the caller may read.
type ReviewQueueFilter struct {
	// Status is the statement status to list; "" = proposed.
	Status string `json:"status,omitempty"`
	// Kind / Kinds: the relation kinds (their union).
	Kind  string   `json:"kind,omitempty"`
	Kinds []string `json:"kinds,omitempty"`
	// Method is an exact, case-sensitive prefix of the statement's method
	// (rule: or rule:citation).
	Method string `json:"method,omitempty"`
	// Actor is the writer recorded on the statement: the agent's name for a
	// run's write, else the user id.
	Actor string `json:"actor,omitempty"`
	// DocumentID / UnderPath: either end in the document, or in a document
	// named at or under the Path.
	DocumentID string `json:"document_id,omitempty"`
	UnderPath  string `json:"under_path,omitempty"`
	// The same per end.
	FromDocumentID string `json:"from_document_id,omitempty"`
	ToDocumentID   string `json:"to_document_id,omitempty"`
	FromUnderPath  string `json:"from_under_path,omitempty"`
	ToUnderPath    string `json:"to_under_path,omitempty"`
	// MinConfidence keeps statements whose writer's confidence is at least
	// this (0..1); one with none is left out.
	MinConfidence *float64 `json:"min_confidence,omitempty"`
	// CreatedBefore / CreatedAfter bound created_at, in unix nanoseconds.
	CreatedBefore *int64 `json:"created_before,omitempty"`
	CreatedAfter  *int64 `json:"created_after,omitempty"`
	// HasJudgeVerdict / JudgeVerdict select on attributes.judge.verdict, a
	// judge's recorded verdict (accept, reject, unsure).
	HasJudgeVerdict *bool  `json:"has_judge_verdict,omitempty"`
	JudgeVerdict    string `json:"judge_verdict,omitempty"`
	// MethodExact / KindExact: the method / the kind exactly as stored — no
	// prefix match, and no widening to a kind's declared sub-kinds.
	MethodExact string `json:"method_exact,omitempty"`
	KindExact   string `json:"kind_exact,omitempty"`
	// FromPathPrefix: the from-document's path prefix exactly, computed as the
	// summary computes it (the first two segments of the document's first
	// Path name in sort order). FromUnfiled: the from-document is filed under
	// no Path name, or is gone (the summary's empty prefix). A summary group's
	// Filter uses them, so it selects exactly the group.
	FromPathPrefix string `json:"from_path_prefix,omitempty"`
	FromUnfiled    bool   `json:"from_unfiled,omitempty"`
	// ReviewRoute "judge": the proposals the review policy left for the judge
	// agent (attributes.review_route).
	ReviewRoute string `json:"review_route,omitempty"`
	// JudgeAudit: a judge's acceptances in this audit state
	// (attributes.judge.audited: pending, confirmed or overturned). A pending
	// or confirmed one is asserted and an overturned one rejected, so pair it
	// with Status.
	JudgeAudit string `json:"judge_audit,omitempty"`
}

// ListReviewQueueRequest asks for one page of the review queue, or its
// grouped counts.
//
// Scope is the document scope: tenant (the default) or user (the caller's
// own). Tenant is whose: only an admin may name one; for anyone else it is the
// caller's own.
type ListReviewQueueRequest struct {
	Tenant string `json:"tenant,omitempty"`
	Scope  string `json:"scope,omitempty"`
	// ScopeID names whose user scope (scope user only): an admin, or a
	// tenant operator within its own tenant, may name another subject; a
	// member only itself. "" is the caller's own.
	ScopeID   string            `json:"scope_id,omitempty"`
	Filter    ReviewQueueFilter `json:"filter"`
	Summarize bool              `json:"summarize,omitempty"`
	// Limit (default 500, at most 5000), After (a NextCursor) and Order
	// (created, the default, newest first; or verified) page the rows.
	Limit int    `json:"limit,omitempty"`
	After string `json:"after,omitempty"`
	Order string `json:"order,omitempty"`
}

// ReviewQueueGroup is one row of the queue's summary.
type ReviewQueueGroup struct {
	Kind   string `json:"kind"`
	Method string `json:"method"`
	// FromPathPrefix is the first two segments of the from-document's Path
	// name (/board/regulatory-external); "" for a document filed nowhere.
	FromPathPrefix string `json:"from_path_prefix"`
	// JudgeVerdict is attributes.judge.verdict; "" when none was recorded.
	JudgeVerdict string `json:"judge_verdict"`
	Count        int    `json:"count"`
	// Filter selects exactly this group's statements: the queue's filter the
	// summary was asked with, narrowed by the group's kind_exact, method_exact,
	// from_path_prefix (or from_unfiled) and judge verdict (or
	// has_judge_verdict false). Pass it to a bulk ruling as it is.
	Filter *ReviewQueueFilter `json:"filter,omitempty"`
}

// ListReviewQueueResult is one page of the queue: each statement as
// list_statements renders it (its envelope, both ends' titles and documents,
// up to three evidence rows). With Summarize, Statements is empty and Summary
// and Total carry the counts.
type ListReviewQueueResult struct {
	Tenant     string             `json:"tenant"`
	Scope      string             `json:"scope"`
	Statements []json.RawMessage  `json:"statements"`
	Truncated  bool               `json:"truncated,omitempty"`
	NextCursor string             `json:"next_cursor,omitempty"`
	Summary    []ReviewQueueGroup `json:"summary,omitempty"`
	Total      int                `json:"total,omitempty"`
}

// MarshalJSON writes summary and total whenever the page is a summary (Summary
// non-nil), zeros included: an empty queue's summary is {summary: [], total: 0},
// not a page with neither, which reads as rows that were not summarized.
func (r ListReviewQueueResult) MarshalJSON() ([]byte, error) {
	type plain ListReviewQueueResult
	if r.Summary == nil {
		return json.Marshal(plain(r))
	}
	return json.Marshal(struct {
		plain
		Summary []ReviewQueueGroup `json:"summary"`
		Total   int                `json:"total"`
	}{plain(r), r.Summary, r.Total})
}

// RuleStatementsRequest is one bulk ruling. Name the statements by IDs or by
// Filter (the queue's), not both.
//
// DryRun defaults to true: nil is a dry run. A real call needs ExpectCount,
// the Matched count of the dry run it follows. Max bounds how many one call
// rules (default and ceiling 1000); a match larger than Max rules the first
// Max in the queue's order (newest first), and the rest stay for the next call.
// Reason is required for reject and demote. Action is accept, reject or
// demote: a demote selects live asserted statements (a filter's status may
// only be asserted, "" reads as it) and takes them back to proposed.
type RuleStatementsRequest struct {
	Tenant      string             `json:"tenant,omitempty"`
	Scope       string             `json:"scope,omitempty"`
	ScopeID     string             `json:"scope_id,omitempty"` // as ListReviewQueueRequest.ScopeID
	Action      string             `json:"action"`
	IDs         []string           `json:"ids,omitempty"`
	Filter      *ReviewQueueFilter `json:"filter,omitempty"`
	Reason      string             `json:"reason,omitempty"`
	DryRun      *bool              `json:"dry_run,omitempty"`
	ExpectCount *int               `json:"expect_count,omitempty"`
	Max         int                `json:"max,omitempty"`
}

// RulingBreakdown counts what a ruling rules by kind and method.
type RulingBreakdown struct {
	Kind   string `json:"kind"`
	Method string `json:"method"`
	Count  int    `json:"count"`
}

// RulingItem is one statement's outcome: the status it was ruled to, or the
// refusal's code (not_found, not_a_proposal, statement_changed,
// characteristic_violation, failed; for a demote not_asserted,
// statement_manual, statement_operator_ruled) and message. Statements the caller may not rule on never appear.
type RulingItem struct {
	ID      string `json:"id"`
	Status  string `json:"status,omitempty"`
	Error   string `json:"error,omitempty"`
	Message string `json:"message,omitempty"`
}

// RuleStatementsResult reports a bulk ruling, dry or real.
//
// Matched is every statement the ids or the filter select that the caller may
// read: the number ExpectCount must repeat. Selected is the part of it this
// call considers (at most Max), Skipped those of it the caller may not rule on
// (counted, never named), ToRule the rest. A dry run carries a Sample (up to
// 20 statements, as the queue renders them) and the Breakdown of ToRule; a
// real call carries RulingID, Ruled, Failed, Items and the Breakdown of what
// it ruled.
type RuleStatementsResult struct {
	Tenant    string            `json:"tenant"`
	Scope     string            `json:"scope"`
	Action    string            `json:"action"`
	DryRun    bool              `json:"dry_run"`
	RulingID  string            `json:"ruling_id,omitempty"`
	Matched   int               `json:"matched"`
	Selected  int               `json:"selected"`
	Skipped   int               `json:"skipped"`
	ToRule    int               `json:"to_rule"`
	Ruled     int               `json:"ruled"`
	Failed    int               `json:"failed"`
	Sample    []json.RawMessage `json:"sample,omitempty"`
	Breakdown []RulingBreakdown `json:"breakdown"`
	Items     []RulingItem      `json:"items,omitempty"`
}

// RevertRulingRequest undoes one bulk ruling, named by the RulingID its
// RuleStatements call returned.
type RevertRulingRequest struct {
	Tenant   string `json:"tenant,omitempty"`
	Scope    string `json:"scope,omitempty"`
	ScopeID  string `json:"scope_id,omitempty"` // as ListReviewQueueRequest.ScopeID
	RulingID string `json:"ruling_id"`
}

// ListRulingsRequest asks for one page of a document scope's bulk rulings,
// newest first. Limit is the page size (default 20, at most 100); After is the
// NextCursor of the previous page. ScopeID names whose user scope (scope user)
// as ListReviewQueueRequest.ScopeID does.
type ListRulingsRequest struct {
	Tenant  string `json:"tenant,omitempty"`
	Scope   string `json:"scope,omitempty"`
	ScopeID string `json:"scope_id,omitempty"`
	Limit   int    `json:"limit,omitempty"`
	After   string `json:"after,omitempty"`
}

// RulingSelector is what a ruling selected: the queue filter, or how many
// statement ids it named (never the ids: a ruling's statements are not listed
// here). Max is the ruling's max, when one was passed. Reverts, on a revert,
// is the ruling it undid.
type RulingSelector struct {
	Filter   *ReviewQueueFilter `json:"filter,omitempty"`
	IDsCount int                `json:"ids_count,omitempty"`
	Max      int                `json:"max,omitempty"`
	Reverts  string             `json:"reverts,omitempty"`
	// Policy is a review policy's ruling: as its proposals were filed (one
	// per run, with RunID) or applied over the queue (action policy).
	Policy *RulingPolicy `json:"policy,omitempty"`
	// Judge is a judge run's ruling (action judge): every verdict of that run
	// that ruled.
	Judge *RulingJudge `json:"judge,omitempty"`
}

// RulingJudge names the judge run a ruling holds the rulings of, and the
// agent that ran it.
type RulingJudge struct {
	RunID string `json:"run_id"`
	Agent string `json:"agent,omitempty"`
}

// RulingPolicy names the review policy a ruling applied: the ontology
// version it was read at, where it came from (review: the ontology's Review
// section; auto_assert: the policy @auto_assert implies; empty for a ruling
// made as proposals were filed, which only a Review section does) and, for a
// ruling made as a run filed its proposals, that run.
type RulingPolicy struct {
	Version int    `json:"version"`
	Source  string `json:"source,omitempty"`
	RunID   string `json:"run_id,omitempty"`
}

// RulingRecord is one bulk ruling, or one revert of one, as the scope
// recorded it.
//
// Action is accept or reject for a ruling, policy for a review policy's
// application, judge for a judge run's rulings, revert for a revert. RuledBy
// is who ruled (operator:<subject>, judge:<run>), Actor the subject that made
// the call.
// Matched, Ruled, Failed and Skipped are the ruling's counts; on a revert,
// Ruled counts the statements it reverted, Failed those changed since and
// left. Reverted marks a ruling undone since: RevertedAt when and RevertedBy
// the id of the (latest) revert, itself a record of this listing.
type RulingRecord struct {
	ID         string         `json:"id"`
	Action     string         `json:"action"`
	RuledBy    string         `json:"ruled_by"`
	Actor      string         `json:"actor,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	Selector   RulingSelector `json:"selector"`
	Matched    int            `json:"matched"`
	Ruled      int            `json:"ruled"`
	Failed     int            `json:"failed"`
	Skipped    int            `json:"skipped"`
	CreatedAt  int64          `json:"created_at"`
	Reverted   bool           `json:"reverted"`
	RevertedAt int64          `json:"reverted_at,omitempty"`
	RevertedBy string         `json:"reverted_by,omitempty"`
}

// ListRulingsResult is one page of a scope's rulings, newest first. An
// operator sees every ruling of the scope; a member only the ones it made.
type ListRulingsResult struct {
	Tenant     string         `json:"tenant"`
	Scope      string         `json:"scope"`
	Rulings    []RulingRecord `json:"rulings"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

// JudgeAgreementRequest asks how often a person agreed with the judge agent's
// acceptances (RFC FS P4). ScopeID names whose user scope (scope user) as
// ListReviewQueueRequest.ScopeID does.
type JudgeAgreementRequest struct {
	Tenant  string `json:"tenant,omitempty"`
	Scope   string `json:"scope,omitempty"`
	ScopeID string `json:"scope_id,omitempty"`
}

// JudgeAgreementCounts is the judge's acceptances of one kind, or of all
// (Kind ""). Accepted counts every acceptance, still the judge's or settled by
// a person; Sampled those marked for audit, of which Pending await a person,
// Confirmed a person accepted and Overturned a person rejected. Only the
// sample counts toward Agreement (Confirmed / (Confirmed + Overturned), absent
// until one is settled): an acceptance a person settled unprompted was picked
// because someone doubted it, so it would skew the rate.
type JudgeAgreementCounts struct {
	Kind       string   `json:"kind"`
	Accepted   int      `json:"accepted"`
	Sampled    int      `json:"sampled"`
	Pending    int      `json:"pending"`
	Confirmed  int      `json:"confirmed"`
	Overturned int      `json:"overturned"`
	Agreement  *float64 `json:"agreement,omitempty"`
}

// JudgeAgreementResult is the agreement report: per kind, and Total over all.
type JudgeAgreementResult struct {
	Tenant string                 `json:"tenant"`
	Scope  string                 `json:"scope"`
	Kinds  []JudgeAgreementCounts `json:"kinds"`
	Total  JudgeAgreementCounts   `json:"total"`
}

// RevertRulingResult reports a revert. Reverted statements went back to the
// status they had before the ruling; Changed ones were left because something
// changed them since (each in Items with error "changed"); Skipped ones the
// caller may not rule on (counted, never named).
type RevertRulingResult struct {
	Tenant   string       `json:"tenant"`
	Scope    string       `json:"scope"`
	RulingID string       `json:"ruling_id"`
	Action   string       `json:"action"`
	Reverted int          `json:"reverted"`
	Changed  int          `json:"changed"`
	Skipped  int          `json:"skipped"`
	Items    []RulingItem `json:"items"`
	// RevertID is the revert's own record (ListRulings, action revert); ""
	// when it could not be recorded.
	RevertID string `json:"revert_id,omitempty"`
}

// ApplyReviewPolicyRequest runs the tenant's review policy over the queue.
// Filter narrows the proposals it considers (nil = every proposal of the
// scope; its status, if any, must be proposed). DryRun defaults to true; a
// real call needs ExpectCount, the dry run's Matched. Max bounds how many
// statements one call rules (default and ceiling 1000): the first Max the
// policy accepts or rejects, in the queue's order (newest first).
type ApplyReviewPolicyRequest struct {
	Tenant      string             `json:"tenant,omitempty"`
	Scope       string             `json:"scope,omitempty"`
	ScopeID     string             `json:"scope_id,omitempty"` // as ListReviewQueueRequest.ScopeID
	Filter      *ReviewQueueFilter `json:"filter,omitempty"`
	DryRun      *bool              `json:"dry_run,omitempty"`
	ExpectCount *int               `json:"expect_count,omitempty"`
	Max         int                `json:"max,omitempty"`
}

// PolicyRuleCount is how many proposals one rule of the policy decided. Rule
// 0 is no rule: the proposals none matched (and corrections, which the
// policy never rules), which wait for a person.
type PolicyRuleCount struct {
	Rule   int    `json:"rule"`
	Action string `json:"action"`
	Text   string `json:"text,omitempty"`
	Count  int    `json:"count"`
}

// ApplyReviewPolicyResult reports a policy application, dry or real.
//
// Source says where the policy comes from (review: the ontology's Review
// section; auto_assert: the one @auto_assert implies) and Version the
// ontology version it was read at. Matched is every proposal the filter
// selects that the caller may read (what ExpectCount repeats); Skipped those
// of it the caller may not rule on. Accept, Reject, Judge and Human count
// what the policy decides for the rest; ToRule is the accepts and rejects this
// call rules (at most Max) and Deferred the ones left for the next call. A
// dry run carries a Sample (up to 20 of ToRule, each with review_rule and
// review_action); a real call carries RulingID, Ruled, Failed, Items and
// Marked (proposals whose judge routing it changed).
type ApplyReviewPolicyResult struct {
	Tenant   string            `json:"tenant"`
	Scope    string            `json:"scope"`
	DryRun   bool              `json:"dry_run"`
	Source   string            `json:"source"`
	Version  int               `json:"version"`
	RulingID string            `json:"ruling_id,omitempty"`
	Matched  int               `json:"matched"`
	Skipped  int               `json:"skipped"`
	Accept   int               `json:"accept"`
	Reject   int               `json:"reject"`
	Judge    int               `json:"judge"`
	Human    int               `json:"human"`
	ToRule   int               `json:"to_rule"`
	Deferred int               `json:"deferred"`
	Ruled    int               `json:"ruled"`
	Failed   int               `json:"failed"`
	Marked   int               `json:"marked"`
	Rules    []PolicyRuleCount `json:"rules"`
	Sample   []json.RawMessage `json:"sample,omitempty"`
	Items    []RulingItem      `json:"items,omitempty"`
}

// ParseReviewInstant reads a review queue time bound given as text: unix
// nanoseconds (what a statement's created_at reads) or an RFC 3339 timestamp.
// The text transports (the HTTP query, the MCP tool) share it, so both take the
// same forms.
func ParseReviewInstant(v string) (int64, error) {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		return n, nil
	}
	t, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return 0, errors.New("want unix nanoseconds or an RFC 3339 timestamp")
	}
	return t.UnixNano(), nil
}

// RFC HU P1 — one level of a taxonomy as a document tree (Connector.OntologySchemeTree,
// GET /v1/_ontology/schemes/tree).

// OntologySchemeTreeRequest asks for one level of a scheme of the tenant's confirmed
// ontology. Node is a concept's chunk id or tag, "(unplaced)", or "" for the scheme's
// top; After is the previous page's NextCursor; Limit is 1 to 500, 0 for 100.
// IncludeProposed also lists documents placed on the node by a proposal (never counted).
// Tenant: only an admin may name one.
type OntologySchemeTreeRequest struct {
	Tenant          string `json:"tenant,omitempty"`
	Scheme          string `json:"scheme"`
	Node            string `json:"node,omitempty"`
	After           string `json:"after,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	IncludeProposed bool   `json:"include_proposed,omitempty"`
}

// OntologySchemeTreeResult is the level, for the tenant it was read in.
type OntologySchemeTreeResult struct {
	Tenant string `json:"tenant"`
	OntologySchemeTree
}

// OntologySchemeTree is one level of a scheme.
type OntologySchemeTree struct {
	Scheme OntologySchemeTreeScheme `json:"scheme"`
	// Node is the level listed; absent at the scheme's top.
	Node *OntologySchemeTreeNode `json:"node,omitempty"`
	// Children are the node's narrower concepts (the top concepts at the top), in the
	// scheme's order. Empty for the unplaced node.
	Children []OntologySchemeTreeNode `json:"children"`
	// Documents are the node's direct members, by document id. Empty at the top.
	Documents  []OntologySchemeTreeDocument `json:"documents"`
	NextCursor string                       `json:"next_cursor,omitempty"`
}

// OntologySchemeTreeScheme is the scheme's header and totals.
type OntologySchemeTreeScheme struct {
	Name    string `json:"name"`
	ChunkID string `json:"chunk_id,omitempty"`
	Domain  string `json:"domain,omitempty"`
	Origin  string `json:"origin,omitempty"`
	Retired bool   `json:"retired,omitempty"`
	// Members is the documents under any concept of the scheme, each once.
	Members int `json:"members"`
	// Unplaced is the documents of the classes the scheme arranges under none of its
	// concepts, as describe_ontology with_counts counts them.
	Unplaced int `json:"unplaced"`
}

// OntologySchemeTreeNode is a concept (or the unplaced node) with its counts.
type OntologySchemeTreeNode struct {
	ChunkID string `json:"chunk_id,omitempty"`
	Tag     string `json:"tag"`
	Name    string `json:"name"`
	// Members is the documents at the node or under it, each once.
	Members int `json:"members"`
	// DirectMembers is the documents placed on the node itself.
	DirectMembers int  `json:"direct_members"`
	HasChildren   bool `json:"has_children,omitempty"`
	Retired       bool `json:"retired,omitempty"`
}

// OntologySchemeTreeDocument is one document of a node.
type OntologySchemeTreeDocument struct {
	DocumentID string `json:"document_id"`
	Title      string `json:"title"`
	Type       string `json:"type,omitempty"`
	// Path is the document's first Path-tree name, "" when it has none.
	Path  string `json:"path,omitempty"`
	Brief string `json:"brief,omitempty"`
	// Placement is how the document is placed on the node: the statement that does it
	// (asserted before proposed, then the most confident). Absent on the unplaced node.
	Placement *OntologySchemeTreePlacement `json:"placement,omitempty"`
	// Also is the tags of the scheme's other concepts the document is placed on.
	Also []string `json:"also,omitempty"`
}

// OntologySchemeTreePlacement is the statement placing a document on a node.
type OntologySchemeTreePlacement struct {
	Status     string   `json:"status"`
	Method     string   `json:"method"`
	Confidence *float64 `json:"confidence,omitempty"`
}

// RFC HU P3 — place documents under a scheme's concepts in bulk
// (Connector.OntologyPlacements, POST /v1/_ontology/placements).

// OntologyPlacementsMaxChanges bounds one call.
const OntologyPlacementsMaxChanges = 500

// The outcome of one placement change (OntologyPlacementOutcome.Outcome).
const (
	PlacementAdded    = "added"
	PlacementAccepted = "accepted"
	PlacementProposed = "proposed"
	PlacementMoved    = "moved"
	PlacementRemoved  = "removed"
	PlacementRejected = "rejected"
	PlacementExists   = "exists"
	PlacementAbsent   = "absent"
	PlacementRefused  = "refused"
)

// Why a placement change was refused (OntologyPlacementOutcome.Reason).
const (
	PlacementReasonInvalid      = "invalid"
	PlacementReasonNotFound     = "not_found"
	PlacementReasonForbidden    = "forbidden"
	PlacementReasonNotProjected = "not_projected"
	PlacementReasonRetired      = "retired"
	PlacementReasonRunPlane     = "run_plane"
	// PlacementReasonRejected — a run proposing a placement an operator rejected.
	PlacementReasonRejected = "statement_rejected"
	// PlacementReasonWriteRefused — the statement write refused it for a reason none of
	// the above names; Detail says which.
	PlacementReasonWriteRefused = "write_refused"
)

// OntologyPlacementChange is one change to a document's placements in the scheme: Add,
// Remove, or both (a move). A concept is named by its chunk id or its tag.
type OntologyPlacementChange struct {
	DocumentID string `json:"document_id"`
	Add        string `json:"add,omitempty"`
	Remove     string `json:"remove,omitempty"`
}

// OntologyPlacementsRequest asks for up to 500 changes to the placements of one scheme
// of the tenant's confirmed ontology. DryRun reports the outcomes and writes nothing.
// Tenant: only an admin may name one.
type OntologyPlacementsRequest struct {
	Tenant  string                    `json:"tenant,omitempty"`
	Scheme  string                    `json:"scheme"`
	Changes []OntologyPlacementChange `json:"changes"`
	DryRun  bool                      `json:"dry_run,omitempty"`
}

// OntologyPlacementsResult is the answer, for the tenant it was made in.
type OntologyPlacementsResult struct {
	Tenant string `json:"tenant"`
	OntologyPlacements
}

// OntologyPlacements is each change's outcome, in the request's order, and the counts by
// outcome. Ids, tags and outcomes only, never a title or a body.
type OntologyPlacements struct {
	Scheme  string                     `json:"scheme"`
	DryRun  bool                       `json:"dry_run"`
	Results []OntologyPlacementOutcome `json:"results"`
	Counts  map[string]int             `json:"counts"`
}

// Wrote reports whether any change wrote (never on a dry run).
func (p OntologyPlacements) Wrote() bool {
	if p.DryRun {
		return false
	}
	for _, o := range []string{PlacementAdded, PlacementAccepted, PlacementProposed, PlacementMoved, PlacementRemoved, PlacementRejected} {
		if p.Counts[o] > 0 {
			return true
		}
	}
	return false
}

// OntologyPlacementOutcome is what came of one change.
type OntologyPlacementOutcome struct {
	Index      int    `json:"index"`
	DocumentID string `json:"document_id"`
	// Add and Remove are the concepts as the change named them.
	Add     string `json:"add,omitempty"`
	Remove  string `json:"remove,omitempty"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
	// Detail says why a write refused it (reason write_refused only).
	Detail string `json:"detail,omitempty"`
	// AddOutcome and RemoveOutcome are a move's two halves.
	AddOutcome    string `json:"add_outcome,omitempty"`
	RemoveOutcome string `json:"remove_outcome,omitempty"`
	// StatementID is the placement the add made, accepted, filed or found.
	StatementID string `json:"statement_id,omitempty"`
}

// SteerSuggestion is what an operator turn says about the suggested next
// message shown at the run's park (RFC IS). Used: the operator sent the
// suggestion (the throttle resets). Skip: the next park makes no suggestion
// call. The zero value says neither.
type SteerSuggestion struct {
	Used bool
	Skip bool
}
