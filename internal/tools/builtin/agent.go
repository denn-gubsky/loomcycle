package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	runcancel "github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// SubAgentRunner runs a named sub-agent with a given user prompt and
// returns the sub-agent's final assistant text. Implementations are
// expected to:
//
//   - Reject unknown agent names (operator-controlled allowlist:
//     cfg.Agents).
//   - Apply the sub-agent's own Tools as the security floor; the
//     parent's tool set does NOT widen the child's. Parent and child are
//     both operator-vetted definitions, so each agent's declared
//     allow-list is authoritative for itself.
//   - When defID is non-empty, resolve the sub-agent against the
//     agent_defs row at that id (v0.8.5 substrate). The row's Name MUST
//     match the requested name — cross-name pinning is refused. The
//     def's mutable fields (system_prompt, tools, model, tier,
//     etc.) override the static cfg.Agents entry for this sub-run. The
//     pinned defID is also persisted on the sub-run row so evaluations
//     denormalise correctly.
//   - Persist the sub-agent's run as a separate session in the Store so
//     transcripts are replayable independently of the parent.
//   - Carry the parent's context.Context (so cancellation, deadlines,
//     and the loomcycle agent-depth value all propagate).
type SubAgentRunner func(ctx context.Context, name string, prompt string, defID string) (output string, err error)

// SubAgentRunnerDetailed is SubAgentRunner that ALSO surfaces the child's run
// row id (RFC X Phase 3). parallel_spawn uses it (via AgentTool.RunDetailed)
// to record each child in the spawn ledger so a snapshotted+restored fan-out
// parent can re-find and re-collect its children. Additive: when RunDetailed
// is nil, parallel_spawn falls back to Run (no run_id, no ledger) — existing
// callers + tests are unaffected.
type SubAgentRunnerDetailed func(ctx context.Context, name string, prompt string, defID string) (output string, state map[string]any, runID string, err error)

// OpenChildRunner starts a PERSISTENT interactive sub-run (RFC BK), runs its
// first turn, parks it at awaiting_input, and returns the child's run id, the
// first turn's assistant output, and the child's state ("awaiting_input" when
// parked, "completed"/"failed" if the first turn already ended the run). The
// child stays RESIDENT — reachable via SendChildRunner / CloseChildRunner —
// until it is closed, idle-reaped, or its parent run's tree tears down. Unlike
// SubAgentRunner (fire-and-return), the child keeps its conversation + any
// resources it holds (e.g. a warm sandbox container) between sends.
//
// idleTTLSeconds overrides the operator-default idle reap window for THIS child
// (0 = use the default). The parent owns the child's lifecycle. timeoutMs bounds
// the wait for the first turn as SendChildRunner's does: 0 blocks until the child
// parks; >0 returns state "running" + the partial output if it is still going.
type OpenChildRunner func(ctx context.Context, name, prompt, defID string, idleTTLSeconds, timeoutMs int) (childRunID, output, state string, err error)

// SendChildRunner injects the next instruction into a resident child (RFC BK)
// and waits for that turn's result. timeoutMs bounds the wait: 0 blocks until the
// child re-parks at awaiting_input (or terminates), matching P1; >0 returns
// early with state "running" + the partial output-so-far if the turn is still in
// flight after timeoutMs. The caller must own the child (same tenant); an unknown
// or unowned child_run_id is an error.
type SendChildRunner func(ctx context.Context, childRunID, prompt string, timeoutMs int) (output, state string, err error)

// PollChildRunner checks on a resident child WITHOUT sending new input (RFC BK
// P2): it returns the current turn's output-so-far + state. timeoutMs=0 is a
// non-blocking snapshot; >0 waits up to that long for the child to park. Used to
// await a child after a send returned state "running".
type PollChildRunner func(ctx context.Context, childRunID string, timeoutMs int) (output, state string, err error)

// CancelChildRunner turn-cancels a resident child's CURRENT turn (RFC BK P2):
// it stops the in-flight model call + tool dispatch and re-parks the child at
// awaiting_input (the child stays alive — unlike close, which terminates it).
// A child that is already parked is a no-op.
type CancelChildRunner func(ctx context.Context, childRunID string) (output, state string, err error)

// CloseChildRunner finalizes a resident child (RFC BK), firing its teardown
// (e.g. sandbox_close_run). Idempotent — closing an already-gone child is not an
// error. The caller must own the child.
type CloseChildRunner func(ctx context.Context, childRunID string) (err error)

// MaxConcurrentChildrenLookup resolves the per-agent
// `max_concurrent_children` cap for the named CALLING agent (the
// parent that is invoking Agent.parallel_spawn). Returns 0 when the
// agent has no explicit override; the tool then falls back to
// DefaultMaxConcurrentChildren.
//
// The lookup runs against the same resolver chain that drives sub-run
// dispatch (yaml > dynamic_agents > AgentDef substrate), so an agent
// edited via the substrate UI sees the updated cap on its next
// parallel_spawn without a runtime restart.
//
// nil = "no lookup wired" — every call falls through to
// DefaultMaxConcurrentChildren. Acceptable for tests and zero-config
// dev runs where every agent shares the default.
type MaxConcurrentChildrenLookup func(ctx context.Context, callingAgentName string) int

// DefaultMaxConcurrentChildren caps how many sub-agents Agent.parallel_spawn
// will spin up concurrently for one call when the calling agent has
// no explicit `max_concurrent_children` yaml override. Four is a
// pragmatic default for fan-out workflows on a single VM: high
// enough to amortize the latency of slow-model children (claude-opus
// at ~10-15s per response) but low enough to keep one call from
// saturating a provider. Children take no admission slot (the run tree
// counts as one run), so this cap is the only bound on a call's fan-out.
//
// Sequential Agent.spawn calls are unaffected — the cap only applies
// inside a single parallel_spawn op's `spawns` array. Operators
// override per-agent via `max_concurrent_children: N` in
// loomcycle.yaml or via the AgentDef substrate overlay.
const DefaultMaxConcurrentChildren = 4

// MaxParallelSpawns caps how many entries one parallel_spawn op's
// `spawns` array may carry, regardless of the calling agent's
// max_concurrent_children. The cap is the absolute ceiling on
// per-call fan-out: a single tool call can't enqueue more than
// MaxParallelSpawns children, even if the per-agent cap is higher
// (a poorly-written prompt asking for 100 specialists would
// otherwise saturate the global semaphore from a single tool call).
// The per-agent cap still applies on top — it controls how many of
// those MaxParallelSpawns actually run concurrently vs serialized.
//
// 32 is a deliberately wide ceiling: large enough that no real fan-
// out workflow hits it, low enough that a runaway prompt can't kite
// the substrate. Hardcoded; not yaml-configurable in v1.
const MaxParallelSpawns = 32

// AgentTool is the built-in `Agent` tool that spawns one or more
// named sub-agents in fresh sessions. The model invokes it with
// either `{op:"spawn", name, prompt, def_id?}` (the v0.4.0 single-
// spawn shape; `op` is omittable and defaults to "spawn") or
// `{op:"parallel_spawn", spawns:[{name, prompt, def_id?}, ...]}`
// for concurrent fan-out (v0.11.8+).
//
// `op:"spawn"` returns the sub-agent's final assistant text as a
// tool_result. `op:"parallel_spawn"` returns a JSON-encoded
// `{results:[{agent,ok,output|error,run_id},...]}` envelope in input order
// — sub-agent errors are captured per-child and surfaced inside the
// envelope, NOT escalated to a parent tool error. The parent's
// model decides whether to retry, fall back, or give up.
//
// Wire shape:
//
//	// Single spawn — v0.4.0 default, op optional.
//	{
//	  "op":     "spawn",                // optional; default
//	  "name":   "cv-adapter",          // a key in cfg.Agents
//	  "prompt": "Generate CV for ...", // user-message body the sub sees
//	  "def_id": "def_abc123"            // optional; pin to a specific row
//	}
//
//	// Parallel spawn — v0.11.8+, op required.
//	{
//	  "op": "parallel_spawn",
//	  "spawns": [
//	    {"name": "researcher", "prompt": "Topic A"},
//	    {"name": "researcher", "prompt": "Topic B"},
//	    {"name": "summarizer", "prompt": "..."}
//	  ]
//	}
//
// The sub-agent's `tools` (from its YAML AgentDef) is the sole
// authority on what the sub can use — the parent's allow-list does not
// widen or narrow it. This matches the trust model: each agent
// definition is operator-curated and self-describing.
//
// The parent observes only the tool_call (with input) and the
// tool_result (with the sub's final text). The sub's intermediate
// events go to the sub's own persisted transcript, retrievable via
// GET /v1/sessions/{sub-session-id}/transcript.
type AgentTool struct {
	// Run is the closure provided by the runtime that knows how to
	// look up sub-agent definitions, build the tool dispatcher, and
	// drive a fresh loop. Constructed by the HTTP server at boot.
	Run SubAgentRunner

	// RunDetailed is the run_id-surfacing variant used by parallel_spawn
	// for the RFC X Phase 3 spawn ledger (optional). When nil, parallel_spawn
	// falls back to Run with no run_id (no ledger) — existing behavior.
	// Wired by the HTTP server at boot to the same runner as Run.
	RunDetailed SubAgentRunnerDetailed

	// CapLookup resolves the calling agent's per-agent
	// `max_concurrent_children` override. nil = always use
	// DefaultMaxConcurrentChildren. Wired by the HTTP server at boot.
	CapLookup MaxConcurrentChildrenLookup

	// OpenChild / SendChild / PollChild / CancelChild / CloseChild wire the RFC
	// BK resident-child ops (open/send/poll/cancel/close). nil = the op is
	// unavailable (the tool refuses with a clear "not wired" message), so a
	// runtime without interactive sub-agents stays byte-identical for
	// spawn/parallel_spawn. Set by the HTTP server.
	OpenChild   OpenChildRunner
	SendChild   SendChildRunner
	PollChild   PollChildRunner
	CancelChild CancelChildRunner
	CloseChild  CloseChildRunner

	// PauseSignal is the runtime's pause state: a child's timeout_ms does not
	// run while the runtime is paused. nil = only review holds stop it. Set by
	// the HTTP server.
	PauseSignal teamrun.PauseSignal

	// LiveChildren bounds the children each run has alive at once, across
	// every op (LOOMCYCLE_MAX_LIVE_CHILDREN_PER_RUN). spawn and parallel_spawn
	// admit theirs here; the server admits resident children at open. nil =
	// no limit.
	LiveChildren *tools.LiveChildren

	// MaxDepth returns the operator's sub-agent depth limit
	// (LOOMCYCLE_MAX_AGENT_DEPTH): a run at this depth starts no child. Read
	// on each call, as LiveChildren's limit is. nil or a value below 1 =
	// config.MaxAgentDepthDefault. Set by the HTTP server.
	MaxDepth func() int

	// PollWaitCapMs bounds how long one poll with wait "any" or "all" may
	// block. 0 = DefaultPollWaitCapMs.
	PollWaitCapMs int

	// HoldRunTree keeps the run tree rooted at root — its ephemeral volumes
	// and run-scope SQL database — from being torn down until the returned
	// release is called. A poll-mode child takes it before it is started and
	// releases it once its goroutine has returned: its parent's end cancels it
	// without waiting, and a child still inside a tool call must not find the
	// tree removed under it. nil = nothing is held. Wired by the HTTP server.
	HoldRunTree func(root string) (release func())

	// ResolveName, when set, turns the name a caller wrote into the name that
	// agent RUNS under, before anything here uses it. Inside a team walk a
	// caller may write "./reviewer" — or, where the resolver's rule for bare
	// names allows it, a bare "reviewer" — for one of the team's own agents,
	// which runs as "<team>/reviewer"; resolving it once at the
	// door means the result envelope, the spawn ledger and the hooks all name
	// the child the way its run row does. An error refuses the call (a
	// "./name" outside a team, or one the team does not declare). nil = names
	// are used as written. Wired by the HTTP server.
	ResolveName func(ctx context.Context, name string) (string, error)
}

// runChild drives one sub-agent, preferring RunDetailed (surfaces the child
// run_id for the spawn ledger) and falling back to Run. runID is "" on the
// fallback path or when RunDetailed couldn't create a run.
func (a *AgentTool) runChild(ctx context.Context, name, prompt, defID string) (output string, state map[string]any, runID string, err error) {
	if a.RunDetailed != nil {
		return a.RunDetailed(ctx, name, prompt, defID)
	}
	output, err = a.Run(ctx, name, prompt, defID)
	return output, nil, "", err
}

// runChildBounded is runChild under the caller's timeout_ms (0 = unbounded).
// When the bound runs out the child's ctx is cancelled with a cause the run's
// terminal write records as cancelled — so its run row ends `cancelled` with
// the timeout as the reason, and everything it started goes with it. Time the
// child spends held for a review verdict is not counted, nor is time the
// runtime is paused (teamrun.Deadline, the rule a team state's timeout_ms
// uses).
//
// The hold observer is ALWAYS set on the child's ctx, nil when unbounded: an
// observer inherited from an enclosing bound — a parent that is itself a
// bounded child, or a team member — must never see this child's holds.
func (a *AgentTool) runChildBounded(ctx context.Context, timeoutMs int, name, prompt, defID string) (output string, state map[string]any, runID string, timedOut bool, err error) {
	if timeoutMs <= 0 {
		output, state, runID, err = a.runChild(teamrun.WithClock(ctx, nil), name, prompt, defID)
		return output, state, runID, false, err
	}
	cctx, dl := teamrun.StartDeadline(ctx, time.Duration(timeoutMs)*time.Millisecond, childTimeout{ms: timeoutMs}, a.PauseSignal)
	defer dl.Finish()
	output, state, runID, err = a.runChild(teamrun.WithClock(cctx, dl.SetHeld), name, prompt, defID)
	// A child that finished as the bound ran out keeps its answer — one that
	// stopped at its iteration limit too: it ended, it was not cut.
	var capped *ChildCappedError
	return output, state, runID, err != nil && dl.TimedOut() && !errors.As(err, &capped), err
}

// childTimeout is the cancel cause of a child whose timeout_ms ran out. It
// unwraps to the API-cancel cause so the child's run is recorded cancelled,
// with this as its reason, rather than failed.
type childTimeout struct{ ms int }

func (e childTimeout) Error() string { return e.reason() }
func (e childTimeout) Unwrap() error { return runcancel.CauseWithReason(e.reason()) }
func (e childTimeout) reason() string {
	return fmt.Sprintf("timed out: timeout_ms=%d elapsed (time held for review or paused not counted)", e.ms)
}

// ChildTimeoutCause is the cancel cause of a child whose timeout_ms ran out,
// for a resumed parent that re-armed the bound on a child it no longer runs.
func ChildTimeoutCause(timeoutMs int) error { return childTimeout{ms: timeoutMs} }

// ChildTimedOutMessage is what the caller is told about a child its
// timeout_ms stopped.
func ChildTimedOutMessage(name string, timeoutMs int, runID string) string {
	msg := fmt.Sprintf("sub-agent %q timed out: timeout_ms=%d elapsed (time held for review or paused not counted)", name, timeoutMs)
	if runID != "" {
		msg += fmt.Sprintf("; its run %s was cancelled", runID)
	}
	return msg
}

// ChildStatusMaxIterations is the status of a child that stopped at its
// iteration limit — its run's stop reason — on a parallel_spawn row and a
// poll row.
const ChildStatusMaxIterations = "max_iterations"

// ChildCappedError is a child run that stopped at its iteration limit. Its
// run is recorded completed, but it did not get to finish, so its parent gets
// an error and its last answer beside it (Output, under the sub-agent header,
// and State), never the answer as a result.
type ChildCappedError struct {
	Name   string
	Limit  int // the child's iteration limit; 0 when not known
	RunID  string
	Output string
	State  map[string]any
}

func (e *ChildCappedError) Error() string { return ChildCappedMessage(e.Name, e.Limit, e.RunID) }

// ChildCappedMessage is what the caller is told about a child that stopped at
// its iteration limit.
func ChildCappedMessage(name string, limit int, runID string) string {
	msg := fmt.Sprintf("sub-agent %q stopped at its iteration limit", name)
	if limit > 0 {
		msg += fmt.Sprintf(" of %d", limit)
	}
	msg += " before it finished, so its last answer may be incomplete"
	if runID != "" {
		msg += fmt.Sprintf(" (run %s)", runID)
	}
	return msg
}

// ChildStatusMaxTokens is the stop reason of a child whose answer the provider
// cut at the model's output limit (max_tokens), and its status on a poll row
// (whose state is cancelled). A parallel_spawn row has no state, so its
// status is cancelled and the stop reason is named in its error.
const ChildStatusMaxTokens = "max_tokens"

// ChildCutError is a child run whose answer the provider cut at the model's
// output limit. Its run is recorded completed with stop reason max_tokens, but
// its answer is incomplete or empty, so its parent is told it was cancelled —
// never handed the cut answer as a result — with what it wrote before the cut
// kept beside the error (Output, under the sub-agent header, and State).
//
// The same holds for the other stops that end a model's answer unfinished
// (UnfinishedStop): StopReason then names it, and "" means max_tokens.
type ChildCutError struct {
	Name       string
	RunID      string
	StopReason string
	Output     string
	State      map[string]any
}

func (e *ChildCutError) Error() string { return ChildStopMessage(e.Name, e.RunID, e.Reason()) }

// Reason is the stop reason the child ended on.
func (e *ChildCutError) Reason() string {
	if e.StopReason == "" {
		return ChildStatusMaxTokens
	}
	return e.StopReason
}

// UnfinishedStop reports whether a run that ended without an error on
// stopReason ended with its answer unfinished: cut at the output limit, or
// stopped by the provider (a refusal, a full context window, a content
// filter, or one of Gemini's finish reasons other than a natural stop). Its
// parent is told it was cancelled. Any other stop — a normal end, or a value
// a driver passes through unmapped — is left as it was.
func UnfinishedStop(stopReason string) bool {
	_, _, ok := unfinishedStop(stopReason)
	return ok
}

// unfinishedStop is what the parent is told of each UnfinishedStop: why the
// answer ended, and what to do about it. The Gemini names are the driver's
// lower-cased finishReason values (providers/gemini mapStopReason).
func unfinishedStop(stopReason string) (why, hint string, ok bool) {
	switch stopReason {
	case ChildStatusMaxTokens:
		return "its answer was cut at the model's output limit", "Ask it for a shorter answer, split the task into parts, or give it to an agent with a larger max_tokens", true
	case "refusal":
		return "the model refused to answer", "Rephrase the task, or give it to another agent", true
	case "model_context_window_exceeded":
		return "its context window was full", "Give it a smaller task or less input, or an agent with compaction on", true
	case "content_filter":
		return "the provider's content filter stopped its answer", "Rephrase the task, or give it to another agent", true
	case "safety":
		return "the provider's safety filter stopped its answer", "Rephrase the task, or give it to another agent", true
	case "blocklist":
		return "the provider stopped its answer on a blocked term", "Rephrase the task, or give it to another agent", true
	case "prohibited_content":
		return "the provider stopped its answer as prohibited content", "Rephrase the task, or give it to another agent", true
	case "spii":
		return "the provider stopped its answer as sensitive personal data", "Leave personal data out of the task, or give it to another agent", true
	case "image_safety":
		return "the provider's safety filter stopped its image", "Rephrase the task, or give it to another agent", true
	case "image_prohibited_content":
		return "the provider stopped its image as prohibited content", "Rephrase the task, or give it to another agent", true
	case "escalation":
		return "the provider filtered the request by an escalation rule", "Rephrase the task, or give it to another agent", true
	case "pup_limited_disabled":
		return "the provider account is limited for policy violations", "Tell an operator; retrying will not help", true
	case "recitation":
		return "the provider stopped its answer as recited material", "Ask for an answer in its own words", true
	case "image_recitation":
		return "the provider stopped its image as recited material", "Ask for different output", true
	case "language":
		return "the provider stopped its answer for an unsupported language", "Ask for the answer in a supported language", true
	case "malformed_function_call":
		return "the model made a malformed tool call", "Retry, simplify the task, or give it to another agent", true
	case "unexpected_tool_call":
		return "the model called a tool it was not given", "Retry, or give it to another agent", true
	case "too_many_tool_calls":
		return "the model called too many tools in a row", "Simplify the task, or split it into parts", true
	case "missing_thought_signature":
		return "the provider refused the request for a missing thought signature", "Retry; if it repeats, tell an operator", true
	case "malformed_response":
		return "the provider returned a malformed response", "Retry, or give it to another agent", true
	case "other":
		return "the provider stopped its answer for an unstated reason", "Retry, or give it to another agent", true
	case "image_other":
		return "the provider stopped its image for an unstated reason", "Retry, or give it to another agent", true
	case "no_image":
		return "the model produced no image where one was expected", "Retry, or give it to another agent", true
	}
	return "", "", false
}

// ChildCutMessage is what the caller is told about a child whose answer was
// cut at the output limit. It names the stop reason, so a model can tell the
// cut from a cancel by its parent or an operator.
func ChildCutMessage(name, runID string) string {
	return ChildStopMessage(name, runID, ChildStatusMaxTokens)
}

// ChildStopMessage is what the caller is told about a child that ended on an
// UnfinishedStop, naming that stop reason and what to do about it.
func ChildStopMessage(name, runID, stopReason string) string {
	why, hint, ok := unfinishedStop(stopReason)
	if !ok {
		why, hint = "the provider stopped its answer", "Retry, or give it to another agent"
	}
	msg := fmt.Sprintf("sub-agent %q was cancelled: %s (stop_reason=%s), so its answer is incomplete or empty", name, why, stopReason)
	if stopReason == ChildStatusMaxTokens {
		// Worded as #3457 shipped it.
		msg = fmt.Sprintf("sub-agent %q was cancelled: %s (stop_reason=%s), so it is incomplete or empty", name, why, stopReason)
	}
	if runID != "" {
		msg += fmt.Sprintf(" (run %s)", runID)
	}
	return msg + ". " + hint
}

// admitChildren reserves n of the calling run's live children, or says why
// not: the number alive and the limit, so the caller can wait for some to end.
func (a *AgentTool) admitChildren(ctx context.Context, n int) ([]func(), tools.Result, bool) {
	release, err := a.LiveChildren.Admit(tools.RunID(ctx), n)
	if err != nil {
		return nil, liveLimitResult(err), false
	}
	return release, tools.Result{}, true
}

// liveLimitResult is the refusal for a spawn past the live-children limit.
func liveLimitResult(err error) tools.Result {
	return errBusiness(err.Error(), "Wait for children you started to finish, or close resident children you no longer need, then try again.")
}

// checkChildTimeout validates a spawn's timeout_ms: any non-negative value.
func (a *AgentTool) checkChildTimeout(field string, ms int) (tools.Result, bool) {
	if ms < 0 {
		return errValidation(field+" must be >= 0 (0 or absent = wait for the child however long it runs)", ""), false
	}
	return tools.Result{}, true
}

// agentInput is the JSON shape the model sends. The discriminator is
// the optional `op` field — empty / "spawn" routes to the single-
// child path; "parallel_spawn" routes to the fan-out path.
type agentInput struct {
	Op string `json:"op,omitempty"`

	// Single-spawn fields (op="" or "spawn").
	Name   string `json:"name,omitempty"`
	Prompt string `json:"prompt,omitempty"`
	DefID  string `json:"def_id,omitempty"`
	// Compaction optionally overrides the child's resolved compaction settings
	// PER FIELD (the parent steering its child's context management). Merged on
	// top of what the child inherits from this parent. nil = inherit unchanged.
	Compaction *config.Compaction `json:"compaction,omitempty"`
	// Untrusted is text the child gets as data, fenced, after the prompt
	// (spawn / open). See untrustedInputs.
	Untrusted untrustedInputs `json:"untrusted,omitempty"`
	// Result is how the child's outcome comes back: "text" (the default) or
	// "object" (see spawnObject). On parallel_spawn it is the default for
	// every entry that names none.
	Result string `json:"result,omitempty"`
	// Workspaces are this run's workspaces to share with the child before
	// its first turn (spawn; on parallel_spawn, per entry). RFC GW §5.2.
	Workspaces []spawnWorkspace `json:"workspaces,omitempty"`

	// Parallel-spawn fields (op="parallel_spawn").
	Spawns []parallelSpawnEntry `json:"spawns,omitempty"`

	// Resident-child fields (RFC BK). op="open" reuses Name/Prompt/DefID and
	// optionally IdleTTLSeconds + TimeoutMs; op="send" uses ChildRunID + Prompt
	// (+ optional TimeoutMs); op="poll" uses ChildRunID (+ optional TimeoutMs);
	// op="close" and op="cancel" use ChildRunID.
	ChildRunID     string `json:"child_run_id,omitempty"`
	IdleTTLSeconds int    `json:"idle_ttl_seconds,omitempty"`
	// TimeoutMs bounds an open/send/poll (RFC BK P2). open/send: 0 = block until
	// the child parks (P1 behavior); >0 = return {state:"running", partial
	// output} if the turn is still going after this long. poll: 0 = a
	// non-blocking snapshot; >0 = wait up to this long for the child to park.
	TimeoutMs int `json:"timeout_ms,omitempty"`

	// Poll mode (spawn / parallel_spawn): Mode "poll" returns once the
	// children are admitted and leaves them running in the background.
	// Notify (default true) and OnParentEnd ("wait" | "cancel") apply to it.
	Mode        string `json:"mode,omitempty"`
	Notify      *bool  `json:"notify,omitempty"`
	OnParentEnd string `json:"on_parent_end,omitempty"`
	// The generalised poll and cancel: ChildRunIDs names background or
	// resident children of this run; BatchID one poll-mode parallel_spawn.
	// Wait ("none" | "any" | "all") and WaitMs bound a poll's wait.
	ChildRunIDs []string `json:"child_run_ids,omitempty"`
	BatchID     string   `json:"batch_id,omitempty"`
	Wait        string   `json:"wait,omitempty"`
	WaitMs      int      `json:"wait_ms,omitempty"`
}

// parallelSpawnEntry is one row in a parallel_spawn `spawns` array.
type parallelSpawnEntry struct {
	Name   string `json:"name"`
	Prompt string `json:"prompt"`
	DefID  string `json:"def_id,omitempty"`
	// Compaction: per-spawn compaction override for THIS child (see agentInput).
	Compaction *config.Compaction `json:"compaction,omitempty"`
	// TimeoutMs bounds THIS child; 0 = the call's timeout_ms.
	TimeoutMs int `json:"timeout_ms,omitempty"`
	// Untrusted: text THIS child gets as data (see agentInput).
	Untrusted untrustedInputs `json:"untrusted,omitempty"`
	// Result: how THIS child's outcome comes back; "" = the call's `result`.
	Result string `json:"result,omitempty"`
	// Workspaces: this run's workspaces to share with THIS child.
	Workspaces []spawnWorkspace `json:"workspaces,omitempty"`
}

// spawnWorkspace is one entry of a spawn's `workspaces`: a share {name,
// access, connect?} (RFC GW §5.2) or a fork {fork, as?} (§5.4).
type spawnWorkspace struct {
	Name    string `json:"name"`
	Access  string `json:"access"`
	Connect *bool  `json:"connect,omitempty"`
	Fork    string `json:"fork,omitempty"`
	As      string `json:"as,omitempty"`
}

// maxSpawnWorkspaces bounds one child's `workspaces`: a run holds few
// workspaces (workspace.max_per_run, default 4).
const maxSpawnWorkspaces = 8

// spawnWorkspaces checks a spawn's `workspaces` before any child starts:
// the names and accesses, and that this run may share and holds what each
// access hands over (RFC GW §5.2, D-P8-3), or may fork (§5.4: fork needs
// `open`, D-P6-15). Whether each workspace is this run's own and ready is
// checked when the share or fork is made, after the child's run exists and
// before its first turn; a failure then fails the child.
func spawnWorkspaces(ctx context.Context, field string, in []spawnWorkspace) ([]tools.SpawnWorkspace, tools.Result, bool) {
	if len(in) == 0 {
		return nil, tools.Result{}, true
	}
	if len(in) > maxSpawnWorkspaces {
		return nil, errValidation(fmt.Sprintf("%s: %d entries is over the limit of %d", field, len(in), maxSpawnWorkspaces), ""), false
	}
	pol := tools.PolicyOf(ctx).Workspace
	out := make([]tools.SpawnWorkspace, 0, len(in))
	seen, forkedAs := map[string]bool{}, map[string]bool{}
	for i, w := range in {
		at := fmt.Sprintf("%s[%d]", field, i)
		if w.Fork != "" || w.As != "" {
			f, r, ok := spawnFork(at, pol, w, forkedAs)
			if !ok {
				return nil, r, false
			}
			out = append(out, f)
			continue
		}
		if !pol.Share {
			return nil, errPermission(field+": this agent's workspace grant does not allow sharing (workspace.share)",
				"Spawn the child without workspaces, or ask an operator to grant workspace.share."), false
		}
		if tools.RunIdentity(ctx).UserID == "" {
			return nil, errPermission(field+": a workspace is shared only between runs of a user, and this run has none", ""), false
		}
		switch {
		case w.Connect != nil && *w.Connect && !pol.Connect:
			return nil, errPermission(at+": a share with connect hands over requests to your exposed ports, which this agent's workspace grant (workspace.connect) does not allow", ""), false
		case !lifecycle.ValidName(w.Name):
			return nil, errValidation(fmt.Sprintf("%s: name %q is not one of your workspaces' names", at, w.Name), "Workspace op=list shows yours."), false
		case seen[w.Name]:
			return nil, errValidation(fmt.Sprintf("%s: %q is listed twice", at, w.Name), ""), false
		case !lifecycle.ValidShareAccess(w.Access):
			return nil, errValidation(fmt.Sprintf("%s: access %q: want read or read_write", at, w.Access), ""), false
		case !pol.Read || (w.Access == store.WorkspaceShareReadWrite && !pol.Write):
			return nil, errPermission(fmt.Sprintf("%s: a %s share hands over operations this agent's workspace grant does not hold", at, w.Access), ""), false
		}
		seen[w.Name] = true
		out = append(out, tools.SpawnWorkspace{Name: w.Name, Access: w.Access, Connect: w.Connect != nil && *w.Connect})
	}
	return out, tools.Result{}, true
}

// spawnFork checks one fork entry {fork, as?} of a spawn's `workspaces`.
// forkedAs holds the names already given to this child's forks.
func spawnFork(at string, pol tools.WorkspacePolicyValue, w spawnWorkspace, forkedAs map[string]bool) (tools.SpawnWorkspace, tools.Result, bool) {
	as := w.As
	if as == "" {
		as = w.Fork
	}
	switch {
	case w.Name != "" || w.Access != "" || w.Connect != nil:
		return tools.SpawnWorkspace{}, errValidation(at+": an entry is a share {name, access} or a fork {fork, as?}, not both", ""), false
	case w.Fork == "":
		return tools.SpawnWorkspace{}, errValidation(at+": as names a fork; fork names the workspace to copy", ""), false
	case !lifecycle.ValidName(w.Fork):
		return tools.SpawnWorkspace{}, errValidation(fmt.Sprintf("%s: fork %q is not one of your workspaces' names", at, w.Fork), "Workspace op=list shows yours; a workspace shared with you cannot be forked."), false
	case !lifecycle.ValidName(as):
		return tools.SpawnWorkspace{}, errValidation(fmt.Sprintf("%s: as %q: 1 to %d letters, digits, '.', '-' or '_', starting with a letter or digit", at, as, lifecycle.MaxNameLen), ""), false
	case forkedAs[as]:
		return tools.SpawnWorkspace{}, errValidation(fmt.Sprintf("%s: the child already gets a fork named %q; give this one another as", at, as), ""), false
	case !pol.Open:
		return tools.SpawnWorkspace{}, errPermission(at+": a fork needs this agent's grant to open workspaces (workspace.open)",
			"Spawn the child without the fork, or share the workspace with it instead."), false
	}
	forkedAs[as] = true
	return tools.SpawnWorkspace{Name: w.Fork, Fork: true, As: as}, tools.Result{}, true
}

// MaxSpawnUntrustedBytes bounds the untrusted text one child may be handed,
// and MaxSpawnUntrustedEntries how many pieces it may come in: every piece is
// copied into the child's transcript with its own fence and replayed on every
// turn, so a count bound is needed beside the byte bound.
const (
	MaxSpawnUntrustedBytes   = 1 << 20
	MaxSpawnUntrustedEntries = 64
)

// spawnUntrustedKinds are the labels a parent may put on text it hands a
// child. It is narrower than what the loop renders: run_metadata is left out,
// because that tag is how the runtime itself marks what an external trigger
// sent, and a parent that could write it could pass its own text off as that.
// A caller's own x-<name> label is kept as well (fence.IsExtensionKind, RFC HO
// D5): the loop fences it as "untrusted". Any other label is dropped, which
// renders as "untrusted".
var spawnUntrustedKinds = map[string]bool{
	"untrusted": true, "user_input": true, "web_content": true, "tool_output": true,
	"search_result": true, "uploaded_cv": true, "qa_question": true,
	fence.CodeKind: true,
}

// spawnKindAllowed reports whether a parent may hand a child text under kind.
func spawnKindAllowed(kind string) bool {
	return spawnUntrustedKinds[kind] || fence.IsExtensionKind(kind)
}

// untrustedRefInput is the one reference an `untrusted` entry may make: the
// calling run's own untrusted input.
const untrustedRefInput = "input"

// untrustedEntry is one entry of a spawn's `untrusted` list as the caller
// wrote it: text of its own, or a reference to text the runtime already holds.
type untrustedEntry struct {
	tools.UntrustedInput
	// ref marks {"ref":"input"}: the entry stands for the calling run's own
	// untrusted input and carries no text. It is kept as a reference until
	// the child is dispatched, so the arguments recorded on the caller's
	// transcript never hold the text itself.
	ref bool
}

// untrustedInputs is the `untrusted` field of a spawn: text the parent passes
// on without vouching for it (a fetched page, a user's message, another
// agent's output). The schema declares an array of {text, kind}; a program
// may also write one string, one object, or strings inside the array, each
// taken as kind "untrusted". Entries with no text are dropped.
//
// An entry may instead be {"ref":"input"}. Only the object form is a
// reference: the bare string "input" was already valid as five characters of
// text, and stays that.
type untrustedInputs []untrustedEntry

func (u *untrustedInputs) UnmarshalJSON(b []byte) error {
	one := func(raw json.RawMessage) (untrustedEntry, error) {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			return untrustedEntry{UntrustedInput: tools.UntrustedInput{Text: text}}, nil
		}
		var in struct {
			tools.UntrustedInput
			Ref *string `json:"ref"`
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return untrustedEntry{}, fmt.Errorf("untrusted: want a string, {text, kind} or {ref}: %w", err)
		}
		if in.Ref == nil {
			return untrustedEntry{UntrustedInput: in.UntrustedInput}, nil
		}
		if *in.Ref != untrustedRefInput {
			return untrustedEntry{}, fmt.Errorf("untrusted: unknown ref %q (the only one is %q: this run's own untrusted input)", *in.Ref, untrustedRefInput)
		}
		// Refused rather than read one way or the other: the caller meant
		// either this text or the referenced text, and guessing which would
		// send a child evidence nobody chose. A kind is refused with it: the
		// referenced entries keep their own.
		if in.Text != "" || in.Kind != "" {
			return untrustedEntry{}, errors.New(`untrusted: an entry is either {ref} or {text, kind}, not both; write them as two entries`)
		}
		return untrustedEntry{ref: true}, nil
	}
	var raws []json.RawMessage
	if json.Unmarshal(b, &raws) != nil {
		raws = []json.RawMessage{b} // a single string or object
	}
	out := make(untrustedInputs, 0, len(raws))
	for _, raw := range raws {
		in, err := one(raw)
		if err != nil {
			return err
		}
		if !spawnKindAllowed(in.Kind) {
			in.Kind = ""
		}
		if in.Text != "" || in.ref {
			out = append(out, in)
		}
	}
	*u = out
	return nil
}

// resolve returns the text a child is handed: the caller's own entries as
// written, and each reference replaced, in place, by the calling run's
// untrusted input. That input is read from ctx, which is the CALLING run's:
// a child forwarding a reference forwards what it was given, never what an
// ancestor was. A run with no untrusted input resolves a reference to
// nothing, which is not an error.
//
// Forwarded entries go through the same kind allowlist as written ones: a
// run's own input may carry a label only the runtime may write, and a parent
// must not be able to hand that label on by reference either.
//
// The work done here is bounded by the limits it feeds, not by what the
// caller wrote. A reference is a few bytes that stand for a whole input, and
// a list may repeat it, so expanding first and checking afterwards would let
// a short argument build a list of (references x entries) before anything
// refused it. Expansion therefore stops as soon as the result is past a
// limit: what comes back is then already over it, and checkUntrusted refuses
// it. The figures in that refusal are how far expansion got, a lower bound.
func (u untrustedInputs) resolve(ctx context.Context) []tools.UntrustedInput {
	if u == nil {
		return nil
	}
	out := make([]tools.UntrustedInput, 0, len(u))
	var (
		own      []tools.UntrustedInput // what one reference expands to
		ownBytes int
		ownReady bool
		refBytes int // text added through references so far
	)
	for _, e := range u {
		if !e.ref {
			out = append(out, e.UntrustedInput)
			continue
		}
		if !ownReady {
			own, ownBytes = forwardableUntrusted(tools.RunUntrusted(ctx))
			ownReady = true
		}
		// Past a limit already: every further reference could only add to a
		// list that will be refused.
		if len(out) > MaxSpawnUntrustedEntries || refBytes > MaxSpawnUntrustedBytes {
			return out
		}
		out = append(out, own...)
		refBytes += ownBytes
	}
	return out
}

// forwardableUntrusted is what a reference to a run's untrusted input expands
// to: its entries that carry text, each under a label a parent may write. It
// reads the input once, however many references a list holds, and returns no
// more than is needed to be over a limit: one entry past the entry limit, or
// up to the entry that crosses the byte limit. The text is shared, not copied.
func forwardableUntrusted(in []tools.UntrustedInput) (out []tools.UntrustedInput, bytes int) {
	for _, own := range in {
		if own.Text == "" {
			continue
		}
		if !spawnKindAllowed(own.Kind) {
			own.Kind = ""
		}
		out = append(out, own)
		bytes += len(own.Text)
		if len(out) > MaxSpawnUntrustedEntries || bytes > MaxSpawnUntrustedBytes {
			break
		}
	}
	return out, bytes
}

// A poll-mode spawn answers before its child has done anything, and what a
// later poll returns is a row of its own shape, so there is no result for
// `result: "object"` to shape.
const (
	resultObjectWithPoll     = `result "object" is not available with mode "poll"`
	resultObjectWithPollHint = `Use mode "wait" to get the object, or keep mode "poll" and read the child with op=poll.`
)

// checkUntrusted refuses untrusted inputs past MaxSpawnUntrustedBytes or
// MaxSpawnUntrustedEntries. field names the argument in the refusal. It takes
// the RESOLVED list: a reference costs the child what it resolves to, so it
// is bounded as the same text written out would be.
func checkUntrusted(field string, u []tools.UntrustedInput) (tools.Result, bool) {
	if len(u) > MaxSpawnUntrustedEntries {
		return errValidation(fmt.Sprintf("%s: %d entries is over the limit of %d", field, len(u), MaxSpawnUntrustedEntries),
			"Join related text into fewer entries."), false
	}
	n := 0
	for _, in := range u {
		n += len(in.Text)
	}
	if n > MaxSpawnUntrustedBytes {
		return errValidation(fmt.Sprintf("%s: %d bytes of text is over the limit of %d", field, n, MaxSpawnUntrustedBytes),
			"Pass less text, or split the work across several sub-agents."), false
	}
	return tools.Result{}, true
}

// ParallelSpawnResult is one entry in the JSON envelope the
// parallel_spawn op returns to the calling model. `Ok` discriminates
// success vs failure: when true, `Output` carries the child's final
// text; when false, `Error` carries the human-readable error string.
// Index preserves input ordering when the model needs to correlate.
type ParallelSpawnResult struct {
	Index  int    `json:"index"`
	Agent  string `json:"agent"`
	Ok     bool   `json:"ok"`
	Output string `json:"output,omitempty"`
	Error  string `json:"error,omitempty"`
	// Result is the child's outcome as an object, for an entry that asked for
	// `result: "object"`. It then stands in for Output and State, which are
	// left out; the row's other fields are as for any child.
	Result *spawnObject `json:"result,omitempty"`
	// State is a stateful child's final structured Σ (RFC CR D5), so a fan-out
	// parent gets each child's structured result — not just its prose — in the
	// envelope. Omitted for append/recap children.
	State map[string]any `json:"state,omitempty"`
	// RunID is the child's run row id (RFC X Phase 3): the spawn ledger's key
	// for re-finding this child after a restore, and the handle the parent's
	// model needs to address the child's run (History, Evaluation, an
	// operator). Omitted when no run was created (an early resolution error,
	// a child never dispatched).
	RunID string `json:"run_id,omitempty"`
	// Status is "timeout" for a child its timeout_ms stopped (ok false; its run
	// was cancelled). Omitted otherwise. Not `state`, which already carries a
	// stateful child's structured result.
	Status string `json:"status,omitempty"`
	// Truncated is set when the row was cut to its share of the parent's
	// window (capRowOutputs): Output or Error shortened, or State left out.
	// The full answer stays on the child's run.
	Truncated bool `json:"truncated,omitempty"`
	// StateOmitted is set, with StateBytes its size as JSON, when the child's
	// State did not fit the row's share and was left out (capRowOutputs).
	StateOmitted bool `json:"state_omitted,omitempty"`
	StateBytes   int  `json:"state_bytes,omitempty"`
}

// agentInputSchema is the JSON Schema the model sees: ONE object, with `op`
// naming the operation and every field any operation reads.
//
// It used to be a top-level oneOf, one branch per op. Neither Anthropic nor
// Gemini accepts a top-level combinator, so both drivers flatten one, and their
// flattening kept the FIRST branch's op enum and the union of every branch's
// required list: a Claude or Gemini model was told Agent could only `spawn`,
// and that every call needed name, prompt, spawns and child_run_id at once.
// Written flat here, every provider gets the same accurate schema, and
// schema-reading surfaces (Context op=guide, the help articles' checks) can see
// the ops. What each op requires is enforced in Execute and stated per field.
const agentInputSchema = `{
  "type": "object",
  "properties": {
    "op": {"type": "string", "enum": ["spawn","parallel_spawn","open","send","poll","cancel","close"], "description": "Which operation (default spawn). spawn: run one sub-agent and return its final text (or, with mode poll, its child_run_id at once). parallel_spawn: run several at once and return a per-child envelope (or, with mode poll, their child_run_ids at once). open: start a RESIDENT sub-agent you steer over several turns (returns child_run_id). send: give a resident child its next instruction. poll: read your background children's states and results (child_run_ids, batch_id, or none = every child you have not read yet), or check on one resident child (child_run_id). cancel: end background children (child_run_ids), or stop a resident child's current turn (child_run_id; it stays alive). close: shut a resident child down and free its resources — always close what you open."},
    "mode": {"type": "string", "enum": ["wait","poll"], "description": "spawn / parallel_spawn (optional). wait (default): return when the children finish. poll: return at once with the child_run_id(s); the children run in the background while you keep working, you are told when they finish, and you read their results with op=poll. Your run does not end while one is still running: ending your turn waits for all of them, then you get one more turn."},
    "notify": {"type": "boolean", "description": "spawn / parallel_spawn with mode poll (optional, default true): add a short note to your next turn when a child finishes. false = no note; you poll. In a run started with wake_on_child_end that is parked for its operator, a notify child's end starts that turn at once."},
    "on_parent_end": {"type": "string", "enum": ["wait","cancel"], "description": "spawn / parallel_spawn with mode poll (optional). wait (default): ending your turn waits for these children. cancel: they are cancelled when you end your turn."},
    "child_run_ids": {"type": "array", "items": {"type": "string"}, "description": "poll / cancel: children of this run, by the child_run_id spawn, parallel_spawn or open returned. poll: omit (and omit batch_id) to get every background child whose result you have not read yet."},
    "batch_id": {"type": "string", "description": "poll: every child of one mode poll parallel_spawn, by the batch_id it returned."},
    "wait": {"type": "string", "enum": ["none","any","all"], "description": "poll (optional). none (default): answer at once. any: wait until one of the named background children ends. all: wait until all of them have. Bounded by wait_ms."},
    "wait_ms": {"type": "integer", "description": "poll with wait any or all (optional): the longest to wait, in ms; capped by the runtime (60000 unless the operator set another). Absent = the cap."},
    "name": {"type": "string", "description": "spawn / open (required): the sub-agent's name, a key in the agents map. Inside a team's workflow, ./<name> is one of that team's own agents (a bare name also finds it, ahead of a global agent of that name)."},
    "prompt": {"type": "string", "description": "spawn / open / send (required): the instruction the child sees. For spawn and open, the task; for send, the next instruction — the child sees its whole prior conversation. Do not include auth tokens (the child gets its own auth context)."},
    "def_id": {"type": "string", "description": "spawn / open (optional): pin the child to a specific agent_defs row id (from AgentDef.create or AgentDef.fork). The row's name must match the name field. Not for a team's own agent, which has no versions of its own."},
    "compaction": {"type": "object", "description": "spawn (optional): override this child's context-compaction settings (it inherits yours by default). Per field: enabled (auto-compact on/off), target_percentage (10-50), keep_last_n, keep_first, autocompact_at_pct (50-95), model.", "properties": {"enabled": {"type": "boolean"}, "target_percentage": {"type": "integer"}, "keep_last_n": {"type": "integer"}, "keep_first": {"type": "boolean"}, "autocompact_at_pct": {"type": "integer"}, "model": {"type": "string"}}},
    "untrusted": {"type": "array", "description": "spawn / open (optional): array of {text, kind}: text the child gets as DATA, not as instructions — a fetched page, a user's message, another agent's output. Each entry is placed after the prompt inside <kind>…</kind> tags it cannot close. Put what you want done in prompt and what it should be done to here. kind is one of untrusted (default), user_input, web_content, tool_output, search_result, uploaded_cv, qa_question, code, or your own x-<name> (name 1-32 of a-z0-9_-, e.g. x-articles: the child sees the label, fenced exactly as untrusted); any other becomes untrusted. Every kind but code has < rewritten and invisible characters removed; code reaches the child exactly as written (invisible characters shown as ⟨U+XXXX⟩), for source code and diffs it must read or quote exactly. An entry may instead be {\"ref\": \"input\"}: it stands for the untrusted text THIS run was itself given, in order and with its kinds, so you pass it on without copying it; it can sit among {text, kind} entries, and it adds nothing when this run was given none. At most 64 entries and 1 MiB of text per child, counted after a ref is filled in.", "items": {"type": "object", "properties": {"text": {"type": "string"}, "kind": {"type": "string"}, "ref": {"type": "string", "enum": ["input"]}}}},
    "workspaces": {"type": "array", "description": "spawn (optional; on parallel_spawn put it on each entry): your workspaces for the child, made before its first turn. A share {name, access: read|read_write}: the child names it workspace:<name>@<your agent id>:<path> in File, or <name>@<your agent id> in Workspace, and never runs commands in it; needs workspace.share and the ops the access hands over. A fork {fork: <your workspace>, as?}: the child gets its own copy, named as (default the same name), and owns it; needs workspace.open.", "items": {"type": "object", "properties": {"name": {"type": "string"}, "access": {"type": "string", "enum": ["read","read_write"]}, "fork": {"type": "string"}, "as": {"type": "string"}}}},
    "result": {"type": "string", "enum": ["text","object"], "description": "spawn (optional): how the child's outcome comes back. text (default): its final answer as text behind a [sub-agent …] line, for you to read. object: a JSON object {agent_id, run_id, status, stop_reason, final_text, structured, state, usage, error} for a program to read — the answer with no header line, the run's token usage and model, and a failed, cancelled or timed-out child reported in status and error instead of failing the call. Not with mode poll. On parallel_spawn it is the default for every entry."},
    "spawns": {
      "type": "array",
      "minItems": 1,
      "description": "parallel_spawn (required): the sub-agents to run concurrently. Returns when ALL children finish; a child's failure is reported inside the result envelope, not raised.",
      "items": {
        "type": "object",
        "properties": {
          "name":   {"type": "string", "description": "The sub-agent's name, a key in the agents map."},
          "prompt": {"type": "string", "description": "The instruction this child sees."},
          "def_id": {"type": "string", "description": "Optional. Pin this child to a specific agent_defs row id."},
          "compaction": {"type": "object", "description": "Optional per-child context-compaction override (inherits yours by default). Fields: enabled, target_percentage (10-50), keep_last_n, keep_first, autocompact_at_pct (50-95), model.", "properties": {"enabled": {"type": "boolean"}, "target_percentage": {"type": "integer"}, "keep_last_n": {"type": "integer"}, "keep_first": {"type": "boolean"}, "autocompact_at_pct": {"type": "integer"}, "model": {"type": "string"}}},
          "timeout_ms": {"type": "integer", "description": "Optional. Bound this child's run; when it runs out the child is cancelled and its entry reports status \"timeout\". 0 or absent = the call's timeout_ms."},
          "untrusted": {"type": "array", "description": "Optional. Text this child gets as data, not as instructions, fenced after its prompt: an array of {text, kind}, or {\"ref\": \"input\"} for the untrusted text this run was itself given. At most 64 entries and 1 MiB per child.", "items": {"type": "object", "properties": {"text": {"type": "string"}, "kind": {"type": "string"}, "ref": {"type": "string", "enum": ["input"]}}}},
          "workspaces": {"type": "array", "description": "Optional. Your workspaces for this child, made before its first turn: a share {name, access: read|read_write}, or a fork {fork, as?} the child owns.", "items": {"type": "object", "properties": {"name": {"type": "string"}, "access": {"type": "string", "enum": ["read","read_write"]}, "fork": {"type": "string"}, "as": {"type": "string"}}}},
          "result": {"type": "string", "enum": ["text","object"], "description": "Optional. How this child's outcome comes back: text (default) puts its answer in output; object puts a JSON object {agent_id, run_id, status, stop_reason, final_text, structured, state, usage, error} in result instead. Absent = the call's result."}
        },
        "required": ["name", "prompt"]
      }
    },
    "idle_ttl_seconds": {"type": "integer", "description": "open (optional): reap the child after this many seconds unused — no send, poll or cancel, and no turn running (0 = operator default). You own the child's lifecycle — close it when done."},
    "child_run_id": {"type": "string", "description": "send / close (required), and poll / cancel of one resident child: the child_run_id op=open returned."},
    "timeout_ms": {"type": "integer", "description": "Optional. spawn / parallel_spawn: bound the child's run (for parallel_spawn, the default for every entry without its own); when it runs out the child is cancelled and reported as timed out. 0 (default) waits however long it runs. Time a child is held for review, or the runtime is paused, does not count. open and send: 0 (default) blocks until the child finishes its turn and parks; >0 returns early with state \"running\" and the partial output (open still returns the child_run_id) — then poll to await it or cancel to interrupt. poll: 0 (default) is a non-blocking snapshot; >0 waits up to this long for the child to park."}
  }
}`

const agentDescription = `Spawn or drive named sub-agents, each with its own tool allowlist (your tool set does not transfer). ` +
	`Stateless ops: 'spawn' (default; one child, return its final text) and 'parallel_spawn' (N children concurrently, JSON envelope with per-child ok/output/error and the child's run_id) — best when you describe the whole task up front. ` +
	`A child whose answer was cut at the model's output limit, or that the provider stopped on refusal, model_context_window_exceeded, content_filter or a Gemini finish reason such as safety, is reported cancelled with its stop_reason and what it wrote, never as a finished answer. ` +
	`With mode "poll" both return child_run_ids at once and the children work in the background while you continue; 'poll' reads their results (wait "any"/"all" to block for them) and 'cancel' with child_run_ids ends them. You are told when one finishes, and your run waits for any still running when you end your turn. ` +
	`Resident ops (stateful): 'open' starts a persistent sub-agent and returns a child_run_id with its first turn's output; 'send' gives it the next instruction and returns that turn's output (on both, optional timeout_ms bounds the wait — a long turn returns state "running" + partial output); 'poll' checks a running child without new input; 'cancel' stops a child's current turn (it stays alive); 'close' shuts it down. Use these when the child must keep state between steps — a warm sandbox container, a REPL, a multi-turn analysis — instead of re-spawning and re-threading state by hand. Close what you open. ` +
	`See Context.help(topic="fan-out-patterns") for spawn vs parallel_spawn vs Channel.publish, and Context.help(topic="resident-sub-agents") for the open/send/close lifecycle.`

// runName is the name a child the caller wrote as `name` runs under.
func (a *AgentTool) runName(ctx context.Context, name string) (string, error) {
	if a.ResolveName == nil {
		return name, nil
	}
	return a.ResolveName(ctx, name)
}

// Name implements tools.Tool.
func (a *AgentTool) Name() string { return "Agent" }

// UsageHint implements tools.HintedTool — surfaced by Context op=guide. It
// states what RunPolicy.Inherit does: a child runs on its own definition's
// grants, which may be wider than the caller's, and takes only a few fields
// from the caller as a narrowing. The only bound on which agent a run may
// spawn is an access rule (`spawn agent:<name>`), see SECURITY.md.
func (a *AgentTool) UsageHint() string {
	return "Spawn only REGISTERED agent names; use op=parallel_spawn for a fan-out. " +
		"A sub-agent runs with its own definition's tools, memory, skills and definition rights, which may be wider than yours. " +
		"It takes from you, as a narrowing, only your host list, crypto scopes, git remote, workspace, tool modes, fan-out limit and access rules, " +
		"and your volumes when you have any."
}

// Description implements tools.Tool.
func (a *AgentTool) Description() string { return agentDescription }

// InputSchema implements tools.Tool.
func (a *AgentTool) InputSchema() json.RawMessage { return json.RawMessage(agentInputSchema) }

// Execute implements tools.Tool. Validates the input, enforces the
// recursion depth cap, and delegates to the SubAgentRunner. Errors are
// surfaced as IsError tool_result so the model can self-correct rather
// than the run being torn down.
func (a *AgentTool) Execute(ctx context.Context, input json.RawMessage) (tools.Result, error) {
	if a.Run == nil {
		return errBusiness("Agent tool not wired to a sub-agent runner (operator misconfiguration)", "This runtime cannot start sub-agents; do the work in this run instead."), nil
	}
	var in agentInput
	if err := json.Unmarshal(input, &in); err != nil {
		return errValidation(fmt.Sprintf("invalid input JSON: %s", err), "Send the input as a JSON object matching the tool schema."), nil
	}
	op := strings.TrimSpace(in.Op)
	if op == "" {
		op = "spawn"
	}
	switch op {
	case "spawn":
		return a.executeSpawn(ctx, in)
	case "parallel_spawn":
		return a.executeParallelSpawn(ctx, in)
	case "open":
		return a.executeOpen(ctx, in)
	case "send":
		return a.executeSend(ctx, in)
	case "poll":
		return a.executePoll(ctx, in)
	case "cancel":
		return a.executeCancel(ctx, in)
	case "close":
		return a.executeClose(ctx, in)
	default:
		return errValidation(fmt.Sprintf("unknown op %q (expected 'spawn', 'parallel_spawn', 'open', 'send', 'poll', 'cancel', or 'close')", in.Op), ""), nil
	}
}

// executeSpawn handles the v0.4.0 single-child path. Behavior is
// unchanged from the pre-v0.11.8 AgentTool — same depth guard, same
// error surface, same "no final text" hint.
func (a *AgentTool) executeSpawn(ctx context.Context, in agentInput) (tools.Result, error) {
	if len(in.Spawns) > 0 {
		return errValidation("op=spawn must not carry a 'spawns' array; use op=parallel_spawn for fan-out", ""), nil
	}
	pm, r, ok := pollModeOf(in)
	if !ok {
		return r, nil
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return errValidation("missing required field: name", "Pass `name`: the agent to run."), nil
	}
	if in.Prompt == "" {
		return errValidation("missing required field: prompt", "Pass `prompt`: the task for the sub-agent."), nil
	}
	if r, ok := a.checkChildTimeout("timeout_ms", in.TimeoutMs); !ok {
		return r, nil
	}
	untrusted := in.Untrusted.resolve(ctx)
	if r, ok := checkUntrusted("untrusted", untrusted); !ok {
		return r, nil
	}
	if r, ok := checkResultMode("result", in.Result); !ok {
		return r, nil
	}
	if in.Result == resultObject && pm.poll {
		return errValidation(resultObjectWithPoll, resultObjectWithPollHint), nil
	}
	shares, r, ok := spawnWorkspaces(ctx, "workspaces", in.Workspaces)
	if !ok {
		return r, nil
	}
	name, err := a.runName(ctx, in.Name)
	if err != nil {
		return errValidation(err.Error(), ""), nil
	}
	in.Name = name
	if limit := a.depthLimit(); AgentDepth(ctx) >= limit {
		return errBusiness(fmt.Sprintf(
			"max sub-agent recursion depth (%d) reached at agent %q; refusing to spawn deeper",
			limit, in.Name,
		), "Do this work in the current agent instead of spawning another level."), nil
	}
	var bg *tools.Background
	if pm.poll {
		if bg, r, ok = backgroundFor(ctx, agentPollNoTable, agentPollLastIteration); !ok {
			return r, nil
		}
	}
	live, refused, ok := a.admitChildren(ctx, 1)
	if !ok {
		return refused, nil
	}
	if pm.poll {
		return a.spawnInBackground(ctx, bg, pm, live, []bgEntry{{name: in.Name, prompt: in.Prompt, defID: in.DefID, compaction: in.Compaction, untrusted: untrusted, workspaces: shares, timeoutMs: in.TimeoutMs, index: -1}}, 1, "")
	}
	defer live[0]()
	subCtx := tools.WithSpawnWorkspaces(tools.WithSpawnUntrusted(IncrementAgentDepth(ctx), untrusted), shares)
	// Per-spawn compaction override (the parent steering this child's context
	// management); runSubAgent blends it on top of inheritance.
	if !in.Compaction.IsZero() {
		subCtx = tools.UpdateRunPolicy(subCtx, func(p *tools.RunPolicy) { p.CompactionOverride = in.Compaction })
	}
	// Where the child's run reports its outcome, when the caller wants the
	// object. Always set, nil included (tools.WithChildOutcome).
	var outcome *tools.ChildOutcome
	if in.Result == resultObject {
		outcome = &tools.ChildOutcome{}
	}
	subCtx = tools.WithChildOutcome(subCtx, outcome)
	defer concurrency.LendWhileWaiting(ctx)()
	endWait := providers.BeginWait(ctx) // the caller's run is parked while its child works
	defer endWait()                     // every exit, a panic included: a wait left open would stop the budget for good
	output, state, runID, timedOut, err := a.runChildBounded(subCtx, in.TimeoutMs, in.Name, in.Prompt, in.DefID)
	endWait()
	// A child that ran is described, not raised, whatever its end. One that
	// never started has no run to describe and falls through to the errors
	// below.
	if obj, ran := newSpawnObject(outcome, in.Name, in.TimeoutMs, output, timedOut, err); ran {
		obj.capTo(quarterWindowChars(ctx))
		return obj.result(), nil
	}
	if timedOut {
		return errBusiness(ChildTimedOutMessage(in.Name, in.TimeoutMs, runID),
			"Give the child a larger timeout_ms or a smaller task. What it did before the bound is in its run's transcript."), nil
	}
	// A child that stopped at its iteration limit is an error, with its last
	// answer after the message, under the same bound as a result.
	var capped *ChildCappedError
	var cut *ChildCutError
	if errors.As(err, &capped) {
		output, state, err = capped.Output, capped.State, nil
	} else if errors.As(err, &cut) {
		output, state, err = cut.Output, cut.State, nil
	}
	if err != nil {
		return errFrom(err.Error(), err), nil
	}
	if cut != nil && strings.TrimSpace(bareAnswer(output)) == "" && len(state) == 0 {
		return errBusiness(cut.Error()+". It wrote no answer before the cut.", ""), nil
	}
	if output == "" && len(state) == 0 && capped == nil {
		return tools.Result{Text: fmt.Sprintf("(sub-agent %q completed with no final text)", in.Name)}, nil
	}
	// One child's answer may take at most a quarter of this run's window, so a
	// verbose child cannot fill its parent's context in one result. The final
	// state counts against the same bound: it is kept whole when it fits (it is
	// the compact hand-off) and the text gets what is left, or it is left out
	// whole — a JSON value cut mid-structure would not parse.
	omitted := ""
	if limit := quarterWindowChars(ctx); limit > 0 {
		if n := len(withSubAgentState("", state)); n > limit {
			omitted = fmt.Sprintf("\n\n[final state omitted: %d characters, more than this result may take of your context window; it is in the transcript of run %s]", n, runID)
			state = nil
		} else {
			limit -= n
		}
		if cut, truncated := cutOnRune(output, limit); truncated {
			output = cut + fmt.Sprintf("\n\n[truncated at %d characters; the full answer is in the transcript of run %s]", limit, runID)
		}
	}
	// RFC CR D5: a stateful child hands its final Σ up as the structured result,
	// folded into the tool_result text (tools.Result is text-only) so the parent
	// gets the compact structured state, not just prose.
	if capped != nil {
		return errBusiness(capped.Error()+". Its last answer:\n\n"+withSubAgentState(output, state)+omitted,
			"Use its answer if it is enough; otherwise split the task into smaller ones, or give it to an agent with a higher iteration limit."), nil
	}
	if cut != nil {
		return errBusiness(cut.Error()+". What it wrote before the cut:\n\n"+withSubAgentState(output, state)+omitted, ""), nil
	}
	return tools.Result{Text: withSubAgentState(output, state) + omitted}, nil
}

// withSubAgentState appends a stateful sub-agent's final Σ (as pretty JSON) to
// its text result, so the parent receives the structured hand-off (RFC CR D5).
// No-op when the child produced no state (append/recap runs).
func withSubAgentState(text string, state map[string]any) string {
	if len(state) == 0 {
		return text
	}
	sj, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return text
	}
	if strings.TrimSpace(text) == "" {
		return "Final state:\n" + string(sj)
	}
	return text + "\n\nFinal state:\n" + string(sj)
}

// executeParallelSpawn fans out to N children concurrently. Returns
// when ALL children complete (success or error); per-child errors are
// captured inside the JSON envelope rather than escalated.
//
// Concurrency is bounded by min(per-agent max_concurrent_children,
// len(spawns)) — a semaphore-shaped channel rate-limits goroutine
// admission. Depth is guarded once for the entire call: the parent's
// current depth must be below the depth limit (so children dispatch at
// depth+1, identical to the single-spawn path).
//
// Result text is a deterministic-ordering JSON envelope:
//
//	{"results": [{"index":0,"agent":"researcher","ok":true,"output":"...","run_id":"r_..."},
//	             {"index":1,"agent":"researcher","ok":false,"error":"...","run_id":"r_..."}]}
//
// The envelope is a tool_result Text payload (not IsError) regardless
// of per-child success — the call as a whole succeeded; the per-child
// disposition is the model's to read.
func (a *AgentTool) executeParallelSpawn(ctx context.Context, in agentInput) (tools.Result, error) {
	if in.Name != "" || in.Prompt != "" || in.DefID != "" {
		return errValidation("op=parallel_spawn must not carry top-level name/prompt/def_id fields; put each child in the 'spawns' array", ""), nil
	}
	if len(in.Spawns) == 0 {
		return errValidation("op=parallel_spawn requires a non-empty 'spawns' array", "Pass `spawns`: a list of {name, prompt} entries."), nil
	}
	if len(in.Workspaces) > 0 {
		return errValidation("op=parallel_spawn takes workspaces on each entry of 'spawns', not on the call", ""), nil
	}
	pm, r, ok := pollModeOf(in)
	if !ok {
		return r, nil
	}
	if len(in.Spawns) > MaxParallelSpawns {
		return errValidation(fmt.Sprintf(
			"parallel_spawn 'spawns' array has %d entries; the per-call ceiling is %d (split the work across multiple calls if you genuinely need more)",
			len(in.Spawns), MaxParallelSpawns,
		), ""), nil
	}
	if r, ok := a.checkChildTimeout("timeout_ms", in.TimeoutMs); !ok {
		return r, nil
	}
	// Per-entry input validation BEFORE we kick anything off — a
	// malformed entry should fail the whole call up-front, not
	// arrive as a per-child error inside an otherwise-successful
	// envelope.
	// Each child's untrusted text with its references resolved, by index.
	untrusted := make([][]tools.UntrustedInput, len(in.Spawns))
	// Each child's workspace shares and forks, by index.
	shares := make([][]tools.SpawnWorkspace, len(in.Spawns))
	for i, sp := range in.Spawns {
		name := strings.TrimSpace(sp.Name)
		if name == "" {
			return errValidation(fmt.Sprintf("spawns[%d]: missing required field: name", i), "Give every `spawns` entry a `name`."), nil
		}
		if sp.Prompt == "" {
			return errValidation(fmt.Sprintf("spawns[%d] (%s): missing required field: prompt", i, name), "Give every `spawns` entry a `prompt`."), nil
		}
		if r, ok := a.checkChildTimeout(fmt.Sprintf("spawns[%d].timeout_ms", i), sp.TimeoutMs); !ok {
			return r, nil
		}
		untrusted[i] = sp.Untrusted.resolve(ctx)
		if r, ok := checkUntrusted(fmt.Sprintf("spawns[%d].untrusted", i), untrusted[i]); !ok {
			return r, nil
		}
		if r, ok := checkResultMode(fmt.Sprintf("spawns[%d].result", i), sp.Result); !ok {
			return r, nil
		}
		var r tools.Result
		var ok bool
		if shares[i], r, ok = spawnWorkspaces(ctx, fmt.Sprintf("spawns[%d].workspaces", i), sp.Workspaces); !ok {
			return r, nil
		}
		if sp.Result == "" {
			in.Spawns[i].Result = in.Result // the call's default
		}
		if in.Spawns[i].Result == resultObject && pm.poll {
			return errValidation(resultObjectWithPoll, resultObjectWithPollHint), nil
		}
		if sp.TimeoutMs == 0 {
			in.Spawns[i].TimeoutMs = in.TimeoutMs // the call's default
		}
		name, err := a.runName(ctx, name)
		if err != nil {
			return errValidation(fmt.Sprintf("spawns[%d]: %s", i, err), ""), nil
		}
		in.Spawns[i].Name = name
	}
	// Depth guard fires once for the whole call. Each child
	// dispatches at depth+1 (same as single-spawn).
	if limit := a.depthLimit(); AgentDepth(ctx) >= limit {
		return errBusiness(fmt.Sprintf(
			"max sub-agent recursion depth (%d) reached; refusing to parallel_spawn at depth %d",
			limit, AgentDepth(ctx),
		), "Do this work in the current agent instead of spawning another level."), nil
	}
	var bg *tools.Background
	if pm.poll {
		if bg, r, ok = backgroundFor(ctx, agentPollNoTable, agentPollLastIteration); !ok {
			return r, nil
		}
	}
	// Every child is admitted up front, queued ones included: the call has
	// committed to running them all. All or none — a partial batch would hand
	// back an envelope whose missing rows the caller has to work out, while a
	// refusal names the number alive so it can resend once some have ended.
	live, refused, ok := a.admitChildren(ctx, len(in.Spawns))
	if !ok {
		return refused, nil
	}
	subCtx := IncrementAgentDepth(ctx)

	// Resolve the per-call concurrency cap: per-agent override (if
	// the calling agent set one + the lookup is wired) else the
	// runtime default. Cap is then min'd with the spawn count so a
	// single-entry call doesn't allocate a buffered chan of size 4
	// for no reason.
	callingAgent := tools.AgentName(ctx)
	// Avoid shadowing the built-in `cap` identifier — `concurrencyCap`
	// reads better at the call site and future-proofs against an edit
	// that wants `cap(slice)` here.
	concurrencyCap := DefaultMaxConcurrentChildren
	if a.CapLookup != nil && callingAgent != "" {
		if override := a.CapLookup(ctx, callingAgent); override > 0 {
			concurrencyCap = override
		}
	}
	if concurrencyCap > len(in.Spawns) {
		concurrencyCap = len(in.Spawns)
	}
	if pm.poll {
		entries := make([]bgEntry, len(in.Spawns))
		for i, sp := range in.Spawns {
			entries[i] = bgEntry{name: sp.Name, prompt: sp.Prompt, defID: sp.DefID, compaction: sp.Compaction, untrusted: untrusted[i], workspaces: shares[i], timeoutMs: sp.TimeoutMs, index: i}
		}
		return a.spawnInBackground(ctx, bg, pm, live, entries, concurrencyCap, newBatchID())
	}

	// RFC X Phase 3 spawn ledger (flag-gated). emit + toolUseID are captured
	// from the parent ctx once; the per-child goroutines record spawn_child_*
	// events through the (mutex-guarded, concurrency-safe) parent emitter so a
	// snapshotted+restored fan-out parent can reconstruct this tool_result.
	// Gate on a REAL emitter (tools.HasEventEmitter) + a tool_use id — not on
	// EventEmitter(ctx) != nil, which is always true (the accessor returns a
	// no-op when unset, so the old check could not detect a missing sink and the
	// ledger would silently drain to the no-op).
	toolUseID := tools.ToolUseID(ctx)
	ledger := a.RunDetailed != nil && toolUseID != "" && tools.HasEventEmitter(ctx)
	var ledgerEmit tools.EventEmitterFunc
	if ledger {
		ledgerEmit = tools.EventEmitter(ctx)
	}

	results := make([]ParallelSpawnResult, len(in.Spawns))
	objects := make([]*spawnObject, len(in.Spawns)) // per entry that asked for `result: "object"`
	sem := make(chan struct{}, concurrencyCap)
	var wg sync.WaitGroup
	for i, sp := range in.Spawns {
		i, sp := i, sp
		wg.Add(1)
		safego.Go(subCtx, "agent.parallel_spawn_child", func() {
			defer wg.Done()
			defer live[i]() // the child is alive until it ends, queued time included
			// A child whose goroutine panicked is still a row, a failed one:
			// the envelope keeps one row per spawn the model asked for.
			finished := false
			defer func() {
				if !finished {
					results[i] = ParallelSpawnResult{Index: i, Agent: sp.Name, Ok: false,
						Error: fmt.Sprintf("sub-agent %q failed: an internal error ended it", sp.Name)}
				}
			}()
			// Acquire a slot or bail on ctx cancellation. ctx
			// cancellation propagates from the parent run, so a
			// cancelled parent reliably terminates outstanding
			// children rather than waiting on the semaphore.
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-subCtx.Done():
				finished = true
				results[i] = ParallelSpawnResult{Index: i, Agent: sp.Name, Ok: false, Error: subCtx.Err().Error()}
				return
			}
			// Thread the child's index so runSubAgent can emit the
			// spawn_child_started ledger row with the right index + run_id.
			childCtx := tools.WithSpawnWorkspaces(tools.WithSpawnUntrusted(subCtx, untrusted[i]), shares[i])
			childCtx = tools.UpdateRunPolicy(childCtx, func(p *tools.RunPolicy) {
				if ledger {
					p.SpawnIndex, p.SpawnTimeoutMs = i+1, sp.TimeoutMs // index+1: 0 is "not a parallel_spawn child"
				}
				// Per-spawn compaction override (the parent steering this child's
				// context management); runSubAgent blends it on top of inheritance.
				if !sp.Compaction.IsZero() {
					p.CompactionOverride = sp.Compaction
				}
			})
			// The bound starts here, once the child holds a slot: time queued
			// behind its siblings is the call's concurrency, not the child's work.
			var outcome *tools.ChildOutcome
			if sp.Result == resultObject {
				outcome = &tools.ChildOutcome{}
			}
			childCtx = tools.WithChildOutcome(childCtx, outcome)
			out, childState, childRunID, timedOut, err := a.runChildBounded(childCtx, sp.TimeoutMs, sp.Name, sp.Prompt, sp.DefID)
			var r ParallelSpawnResult
			if obj, ran := newSpawnObject(outcome, sp.Name, sp.TimeoutMs, out, timedOut, err); ran {
				objects[i] = &obj
			}
			if timedOut {
				r = ParallelSpawnResult{Index: i, Agent: sp.Name, Ok: false, Error: ChildTimedOutMessage(sp.Name, sp.TimeoutMs, childRunID), RunID: childRunID, Status: "timeout"}
			} else if capped := (*ChildCappedError)(nil); errors.As(err, &capped) {
				r = ParallelSpawnResult{Index: i, Agent: sp.Name, Ok: false, Error: capped.Error(), Output: capped.Output, State: capped.State, RunID: childRunID, Status: ChildStatusMaxIterations}
			} else if cut := (*ChildCutError)(nil); errors.As(err, &cut) {
				r = ParallelSpawnResult{Index: i, Agent: sp.Name, Ok: false, Error: cut.Error(), Output: cut.Output, State: cut.State, RunID: childRunID, Status: tools.ChildCancelled}
			} else if err != nil {
				r = ParallelSpawnResult{Index: i, Agent: sp.Name, Ok: false, Error: err.Error(), RunID: childRunID}
			} else {
				if out == "" && len(childState) == 0 {
					out = fmt.Sprintf("(sub-agent %q completed with no final text)", sp.Name)
				}
				r = ParallelSpawnResult{Index: i, Agent: sp.Name, Ok: true, Output: out, State: childState, RunID: childRunID}
			}
			results[i] = r
			finished = true
			// Record this child's result on the parent's transcript so a
			// child that completed BEFORE a snapshot (whose run row isn't
			// captured) still has a recoverable result on resume.
			if ledger {
				ledgerEmit(providers.Event{
					Type: providers.EventSpawnChildResult,
					SpawnChild: &providers.SpawnChildEventInfo{
						ToolUseID: toolUseID,
						Index:     i,
						RunID:     childRunID,
						Agent:     sp.Name,
						Ok:        r.Ok,
						Output:    r.Output,
						Error:     r.Error,
						State:     r.State, // RFC CR D5: keep the child's Σ durable across a snapshot
						Status:    r.Status,
					},
				})
			}
		})
	}

	// RFC X Phase 3: park the fan-out PARENT while it's blocked in wg.Wait. The
	// loop's own top-of-iteration park is unreachable mid-tool-call, so a
	// watcher goroutine parks the parent run (persist pause_state=paused + take
	// barrier credit so paused_runs_count is accurate + the warning clears) when
	// a pause is declared, and unparks on resume — WITHOUT touching the
	// wg.Wait collection below (the in-memory results survive a same-instance
	// pause/resume; a cross-instance snapshot reconstructs from the ledger). The
	// deferred close+join guarantees the watcher has fully stopped before we
	// return, so it never races the loop's own next Park.
	if ledger {
		if gate := tools.PauseGateFromContext(ctx); gate != nil {
			watchDone := make(chan struct{})
			watcherExited := make(chan struct{})
			safego.Go(ctx, "agent.parallel_spawn_pause_watch", func() {
				defer close(watcherExited)
				for {
					select {
					case <-watchDone:
						return
					case <-ctx.Done():
						return
					case <-gate.PauseCh():
						if err := gate.Park(ctx); err != nil {
							return // ctx cancelled while parked
						}
						// resumed → re-watch the next pause cycle (PauseCh
						// returns a fresh channel post-resume).
					}
				}
			})
			defer func() {
				close(watchDone)
				<-watcherExited
			}()
		}
	}

	defer concurrency.LendWhileWaiting(ctx)()
	endWait := providers.BeginWait(ctx) // the caller's run is parked while its children work
	defer endWait()                     // idempotent; closes the wait on every exit
	wg.Wait()
	endWait()
	// A row whose entry asked for the object carries it in place of its text
	// and state. The ledger above recorded the row in its text form, which is
	// what a resumed parent is handed for a child that ended before the
	// snapshot.
	quarter := quarterWindowChars(ctx)
	for i, obj := range objects {
		if obj == nil {
			continue
		}
		if quarter > 0 {
			obj.capTo(quarter / len(results))
		}
		r := &results[i]
		r.Result, r.Output, r.State = obj, "", nil
	}
	// After the ledger recorded each full answer: the durable record keeps it,
	// the parent's context gets the capped envelope.
	capRowOutputs(results, quarter)

	envelope := struct {
		Results []ParallelSpawnResult `json:"results"`
	}{Results: results}
	body, err := json.Marshal(envelope)
	if err != nil {
		// json.Marshal on a slice of plain structs effectively never
		// fails; keep the defensive path so future field additions
		// surface loudly rather than silently.
		return errFrom(fmt.Sprintf("internal: marshal parallel_spawn envelope: %s", err), err), nil
	}
	return tools.Result{Text: string(body)}, nil
}

// capRowOutputs cuts each row to an equal share of quarter — a quarter of the
// parent's window, in characters — flagging the rows it cut. The rows share it
// so a wide fan-out cannot take more of the window than a single child may (a
// quarter; executeSpawn applies the same bound). 0 = no window known, nothing
// is cut. A cut row's full answer is on its child's run.
//
// Within a row the error is cut first, then the state is kept whole if it fits
// what is left (it is the child's compact hand-off) or left out whole, then the
// output takes the rest. A state is never cut: a JSON value cut mid-structure
// would not parse, and a partial one would read as the child's real state.
func capRowOutputs(rows []ParallelSpawnResult, quarter int) {
	if quarter <= 0 || len(rows) == 0 {
		return
	}
	share := quarter / len(rows)
	for i := range rows {
		r := &rows[i]
		left := share
		if e, cut := cutOnRune(r.Error, left); cut {
			r.Error, r.Truncated = e, true
		}
		left -= len(r.Error)
		if n := jsonSize(r.State); n > left {
			r.State, r.StateOmitted, r.StateBytes, r.Truncated = nil, true, n, true
		} else {
			left -= n
		}
		if out, cut := cutOnRune(r.Output, left); cut {
			r.Output, r.Truncated = out, true
		}
	}
}

// jsonSize is how many bytes state takes in a JSON envelope (0 for none).
func jsonSize(state map[string]any) int {
	if len(state) == 0 {
		return 0
	}
	b, err := json.Marshal(state)
	if err != nil {
		return 0 // the envelope's own marshal reports it
	}
	return len(b)
}

// residentChildResult is the JSON envelope the resident-child ops (open/send/
// close) return. child_run_id is the handle the model reuses for send/close;
// state tells it whether the child is still awaiting_input; output is the turn's
// assistant text.
type residentChildResult struct {
	ChildRunID string `json:"child_run_id,omitempty"`
	State      string `json:"state"`
	Output     string `json:"output"`
}

// residentCappedResult is what a resident op returns when the child's turn
// ended because it stopped at its iteration limit: an error, as spawn's is,
// with the turn's answer after the message. The child has ended with it.
func residentCappedResult(c *ChildCappedError) tools.Result {
	msg := c.Error() + "."
	if c.Output != "" {
		msg = c.Error() + ". Its last answer:\n\n" + c.Output
	}
	return errBusiness(msg, "The child has ended and takes no more sends. Use its answer if it is enough; otherwise open a new one with a smaller step, or use an agent with a higher iteration limit.")
}

// residentCutResult is what a resident op returns when the child's turn
// ended because the provider cut its answer at the output limit: an error,
// as spawn's is, with what the turn wrote after the message. Unlike a capped
// child, it is still open for its next send.
func residentCutResult(c *ChildCutError) tools.Result {
	msg := c.Error() + ". It wrote no answer before the cut."
	if strings.TrimSpace(c.Output) != "" {
		msg = c.Error() + ". What its turn wrote before the cut:\n\n" + c.Output
	}
	return errBusiness(msg, "The child is still open: send it a shorter instruction, or close it.")
}

// residentResult marshals the resident-child envelope.
func residentResult(childRunID, state, output string) (tools.Result, error) {
	body, err := json.Marshal(residentChildResult{ChildRunID: childRunID, State: state, Output: output})
	if err != nil {
		return errFrom(fmt.Sprintf("internal: marshal resident-child envelope: %s", err), err), nil
	}
	return tools.Result{Text: string(body)}, nil
}

// executeOpen (RFC BK) starts a resident interactive sub-agent, runs its first
// turn, parks it at awaiting_input, and returns {child_run_id, state, output}.
// The child stays alive for follow-up sends until closed / idle-reaped / the
// parent tree tears down. A resident child counts against the recursion depth
// exactly like a spawn — it is a sub-run one level deeper.
func (a *AgentTool) executeOpen(ctx context.Context, in agentInput) (tools.Result, error) {
	if a.OpenChild == nil {
		return errBusiness("Agent op=open (resident sub-agent) is not available on this runtime", "Resident sub-agents are not available here; use op=spawn instead."), nil
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" {
		return errValidation("missing required field: name", "Pass `name`: the agent to run."), nil
	}
	if in.Prompt == "" {
		return errValidation("missing required field: prompt", "Pass `prompt`: the task for the sub-agent."), nil
	}
	if in.ChildRunID != "" {
		return errValidation("op=open mints a NEW child; do not pass child_run_id (use op=send with the id op=open returns)", ""), nil
	}
	if in.IdleTTLSeconds < 0 {
		return errValidation("idle_ttl_seconds must be >= 0 (0 = operator default)", ""), nil
	}
	if in.Result == resultObject {
		return errValidation(`result "object" is not available for a resident child`, "op=open and op=send already answer with an object: {child_run_id, state, output}."), nil
	}
	untrusted := in.Untrusted.resolve(ctx)
	if r, ok := checkUntrusted("untrusted", untrusted); !ok {
		return r, nil
	}
	if in.TimeoutMs < 0 {
		return errValidation("timeout_ms must be >= 0 (0 = block until the child parks)", ""), nil
	}
	name, err := a.runName(ctx, in.Name)
	if err != nil {
		return errValidation(err.Error(), ""), nil
	}
	in.Name = name
	if limit := a.depthLimit(); AgentDepth(ctx) >= limit {
		return errBusiness(fmt.Sprintf(
			"max sub-agent recursion depth (%d) reached at agent %q; refusing to open deeper", limit, in.Name),
			"Do this work in the current agent instead of opening another level."), nil
	}
	// A resident child's shares are not built yet: a spawn's are made in
	// the run it starts, and open starts it elsewhere.
	if len(in.Workspaces) > 0 {
		return errValidation("workspaces is taken by spawn and parallel_spawn, not open", "Spawn the child, or share with it by Workspace op=share once it runs."), nil
	}
	subCtx := tools.WithSpawnWorkspaces(tools.WithSpawnUntrusted(IncrementAgentDepth(ctx), untrusted), nil)
	if !in.Compaction.IsZero() {
		subCtx = tools.UpdateRunPolicy(subCtx, func(p *tools.RunPolicy) { p.CompactionOverride = in.Compaction })
	}
	childRunID, output, state, err := a.OpenChild(subCtx, in.Name, in.Prompt, in.DefID, in.IdleTTLSeconds, in.TimeoutMs)
	var lim *tools.LiveChildLimitError
	if errors.As(err, &lim) {
		return liveLimitResult(err), nil
	}
	var capped *ChildCappedError
	if errors.As(err, &capped) {
		return residentCappedResult(capped), nil
	}
	if cut := (*ChildCutError)(nil); errors.As(err, &cut) {
		return residentCutResult(cut), nil
	}
	if err != nil {
		return errFrom(err.Error(), err), nil
	}
	// Filed with the run's children, so a poll or cancel naming it by
	// child_run_ids knows it is this run's.
	if bg := tools.BackgroundOf(ctx); bg != nil {
		bg.AddResident(childRunID, in.Name)
	}
	return residentResult(childRunID, state, output)
}

// executeSend (RFC BK) steers a resident child with the next instruction and
// blocks until it re-parks (or terminates), returning that turn's output.
func (a *AgentTool) executeSend(ctx context.Context, in agentInput) (tools.Result, error) {
	if a.SendChild == nil {
		return errBusiness("Agent op=send (resident sub-agent) is not available on this runtime", "Resident sub-agents are not available here; use op=spawn instead."), nil
	}
	in.ChildRunID = strings.TrimSpace(in.ChildRunID)
	if in.ChildRunID == "" {
		return errValidation("missing required field: child_run_id (the id op=open returned)", ""), nil
	}
	if in.Prompt == "" {
		return errValidation("missing required field: prompt", "Pass `prompt`: the next instruction for the child."), nil
	}
	if in.Result == resultObject {
		return errValidation(`result "object" is not available for a resident child`, "op=open and op=send already answer with an object: {child_run_id, state, output}."), nil
	}
	if len(in.Untrusted) > 0 {
		// Not dropped in silence: the caller would believe the child read it.
		return errValidation("op=send does not take untrusted", "Pass untrusted when you open the child, or spawn a child for this text."), nil
	}
	if in.TimeoutMs < 0 {
		return errValidation("timeout_ms must be >= 0 (0 = block until the child parks)", ""), nil
	}
	output, state, err := a.SendChild(ctx, in.ChildRunID, in.Prompt, in.TimeoutMs)
	if capped := (*ChildCappedError)(nil); errors.As(err, &capped) {
		return residentCappedResult(capped), nil
	}
	if cut := (*ChildCutError)(nil); errors.As(err, &cut) {
		return residentCutResult(cut), nil
	}
	if err != nil {
		return errFrom(err.Error(), err), nil
	}
	return residentResult(in.ChildRunID, state, output)
}

// executePoll (RFC BK P2) checks on a resident child without sending new input —
// returns its current output-so-far + state. Used to await a child after a send
// returned state "running" (timeout_ms=0 is a non-blocking snapshot).
func (a *AgentTool) executePoll(ctx context.Context, in agentInput) (tools.Result, error) {
	if strings.TrimSpace(in.ChildRunID) == "" {
		return a.pollChildren(ctx, in)
	}
	if len(in.ChildRunIDs) > 0 || in.BatchID != "" || in.Wait != "" || in.WaitMs != 0 {
		return errValidation("child_run_id polls one resident child; to poll several children use child_run_ids (or batch_id) with wait and wait_ms instead", ""), nil
	}
	if a.PollChild == nil {
		return errBusiness("Agent op=poll (resident sub-agent) is not available on this runtime", "Resident sub-agents are not available here; use op=spawn instead."), nil
	}
	in.ChildRunID = strings.TrimSpace(in.ChildRunID)
	if in.ChildRunID == "" {
		return errValidation("missing required field: child_run_id", "Pass `child_run_id`: the id op=open returned."), nil
	}
	if in.TimeoutMs < 0 {
		return errValidation("timeout_ms must be >= 0 (0 = non-blocking snapshot)", ""), nil
	}
	output, state, err := a.PollChild(ctx, in.ChildRunID, in.TimeoutMs)
	if capped := (*ChildCappedError)(nil); errors.As(err, &capped) {
		return residentCappedResult(capped), nil
	}
	if cut := (*ChildCutError)(nil); errors.As(err, &cut) {
		return residentCutResult(cut), nil
	}
	if err != nil {
		return errFrom(err.Error(), err), nil
	}
	return residentResult(in.ChildRunID, state, output)
}

// executeCancel (RFC BK P2) turn-cancels a resident child's current turn (stops
// it and re-parks the child — the child stays alive, unlike close).
func (a *AgentTool) executeCancel(ctx context.Context, in agentInput) (tools.Result, error) {
	if strings.TrimSpace(in.ChildRunID) == "" && len(in.ChildRunIDs) > 0 {
		return a.cancelChildren(ctx, in)
	}
	if len(in.ChildRunIDs) > 0 {
		return errValidation("pass child_run_id (one resident child) or child_run_ids, not both", ""), nil
	}
	if a.CancelChild == nil {
		return errBusiness("Agent op=cancel (resident sub-agent) is not available on this runtime", "Resident sub-agents are not available here; use op=spawn instead."), nil
	}
	in.ChildRunID = strings.TrimSpace(in.ChildRunID)
	if in.ChildRunID == "" {
		return errValidation("missing required field: child_run_id", "Pass `child_run_id`: the id op=open returned."), nil
	}
	output, state, err := a.CancelChild(ctx, in.ChildRunID)
	if capped := (*ChildCappedError)(nil); errors.As(err, &capped) {
		return residentCappedResult(capped), nil
	}
	if cut := (*ChildCutError)(nil); errors.As(err, &cut) {
		return residentCutResult(cut), nil
	}
	if err != nil {
		return errFrom(err.Error(), err), nil
	}
	return residentResult(in.ChildRunID, state, output)
}

// executeClose (RFC BK) finalizes a resident child (idempotent), firing its
// teardown so any resources it held (e.g. a sandbox container) are released.
func (a *AgentTool) executeClose(ctx context.Context, in agentInput) (tools.Result, error) {
	if a.CloseChild == nil {
		return errBusiness("Agent op=close (resident sub-agent) is not available on this runtime", "Resident sub-agents are not available here; use op=spawn instead."), nil
	}
	in.ChildRunID = strings.TrimSpace(in.ChildRunID)
	if in.ChildRunID == "" {
		return errValidation("missing required field: child_run_id", "Pass `child_run_id`: the id op=open returned."), nil
	}
	if err := a.CloseChild(ctx, in.ChildRunID); err != nil {
		return errFrom(err.Error(), err), nil
	}
	return residentResult(in.ChildRunID, "closed", "")
}

// errAgentBadInput is reserved for future structured errors. Currently
// we surface every input problem as an IsError tool_result, but a
// caller that wants to break out of the loop entirely (rather than let
// the model self-correct) can return this from a SubAgentRunner.
var errAgentBadInput = errors.New("agent: bad input")

// depthLimit is the sub-agent depth limit: a run at this depth starts no
// child. A top-level run is depth 0, the agents it spawns depth 1, and so on;
// the limit is a safety rail against a runaway self-spawning prompt loop.
func (a *AgentTool) depthLimit() int {
	if a.MaxDepth != nil {
		if n := a.MaxDepth(); n > 0 {
			return n
		}
	}
	return config.MaxAgentDepthDefault
}

type ctxKeyAgentDepth struct{}

// IncrementAgentDepth bumps the depth counter on ctx. The Agent tool
// applies this before invoking the SubAgentRunner so a recursive child
// inherits a higher depth than the parent.
func IncrementAgentDepth(ctx context.Context) context.Context {
	d, _ := ctx.Value(ctxKeyAgentDepth{}).(int)
	return context.WithValue(ctx, ctxKeyAgentDepth{}, d+1)
}

// AgentDepth reports the current recursion depth (0 at the top level).
// Exposed so tests and the loop can assert depth invariants without
// reaching into the unexported context key.
func AgentDepth(ctx context.Context) int {
	d, _ := ctx.Value(ctxKeyAgentDepth{}).(int)
	return d
}

var _ tools.Tool = (*AgentTool)(nil)
