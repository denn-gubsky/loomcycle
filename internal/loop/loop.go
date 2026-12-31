// Package loop runs the model→tool_use→tool_result→model cycle.
//
// One Run() call drives one agent run to completion. It calls the provider,
// streams events to the caller, dispatches tool_use to the dispatcher, sends
// tool_result back to the provider on the next iteration, and stops when the
// model signals end_turn (or hits MaxIterations).
package loop

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/trace"

	runcancel "github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/contextplugin"
	"github.com/denn-gubsky/loomcycle/internal/fence"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	lcotel "github.com/denn-gubsky/loomcycle/internal/otel"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/recall"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/usageest"
)

// PromptSegment mirrors the shape used by jobs-search-agent so the TS adapter
// is a 1:1 wrapper. A segment is a system or user message composed of typed
// content blocks (trusted-text or untrusted-block; both flatten to provider
// content blocks at request time).
type PromptSegment struct {
	Role    string               `json:"role"` // "system" | "user"
	Content []PromptContentBlock `json:"content"`
}

// PromptContentBlock is the typed content union the caller sends in.
//   - "trusted-text"     : text the loop trusts; goes through verbatim.
//   - "untrusted-block"  : text from an external source; wrapped in <untrusted>
//     tags before being sent to the model.
//   - "image"            : inline image input (RFC AT); valid only in a
//     user-role segment, capability-gated per provider/model.
type PromptContentBlock struct {
	Type      string `json:"type"`
	Text      string `json:"text"`
	Cacheable bool   `json:"cacheable,omitempty"`
	Kind      string `json:"kind,omitempty"` // for untrusted-block: e.g. "web_content", "uploaded_cv"

	// Image fields (Type == "image", RFC AT). MediaType is one of the
	// whitelisted image media types (image/png|jpeg|gif|webp); Data is the
	// base64 of the image bytes with NO "data:" prefix (the driver builds any
	// data-URI form internally). There is deliberately no URL form — accepting
	// a URL would make loomcycle fetch arbitrary hosts (SSRF); see RFC AT §6.
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
}

// codeJSProviderID is the synthetic replay provider's ID — must match
// internal/providers/codejs.providerID. The loop can't import codejs (cycle),
// so the constant is mirrored here; it gates the RFC-Z context-plugin exemption
// (code-js replays locally, so outbound redaction is both pointless and would
// trip replay divergence).
const codeJSProviderID = "code-js"

// RunOptions is one Run() invocation.
type RunOptions struct {
	Provider      providers.Provider
	Model         string
	Tools         []tools.Tool
	Dispatcher    *tools.Dispatcher
	Segments      []PromptSegment
	OnEvent       func(providers.Event) // streaming hook (called from loop goroutine)
	MaxIterations int                   // safety cap; default 16
	// UnboundedIterations lifts the MaxIterations soft-cap for THIS run even
	// on an LLM provider (the 1<<20 hard backstop still applies). Distinct
	// from Provider.Capabilities().UnboundedIterations (code-js only); set
	// from the agent's config.AgentDef.UnboundedIterations for interactive
	// terminal-driven runs.
	UnboundedIterations bool

	// SteerQueue, when non-nil, is the receive side of this run's operator
	// steering queue (internal/steer). At the TOP of each iteration the loop
	// drains it (non-blocking) and appends each Message as a user-role turn
	// before the next provider call. Nil disables steering.
	SteerQueue <-chan steer.Message
	// OnSteer fires once per drained steering message, AFTER it's appended to
	// the conversation, so the runner can persist a user_input transcript
	// event + emit the EventSteer SSE event. Same "cheap, loop-goroutine,
	// tolerate failures" contract as OnHeartbeat.
	OnSteer func(steer.Message)
	// OnChannel records a channel delivery (steer.KindChannel) before the run
	// appends it to its conversation and settles it as taken (RFC HL §1). An
	// error refuses the delivery: it stays in the channel and comes again.
	// nil refuses every delivery: a turn the transcript does not hold would
	// be lost on resume.
	OnChannel func(steer.Message) error
	// ChannelBacklog, when set, returns the deliveries waiting on channels
	// that do not wake the run. The loop asks for them where a turn begins for
	// another reason — an operator's turn or a waking delivery ending a park —
	// and appends them before that turn's first model call.
	ChannelBacklog func(context.Context) []steer.Message
	// WorkspaceNote, when set, returns the runtime's note about the run's
	// workspaces lost or ready again since the last note it returned, one
	// line per workspace, already recorded so a resume replays it; "" when
	// there is none. The loop asks before every model call and appends a
	// note as its own user turn, as a children note: the runtime's words,
	// not the operator's.
	WorkspaceNote func(context.Context) string
	// CloseSteerIfEmpty, when non-nil, closes SteerQueue to new messages if
	// nothing is waiting in it, atomically with respect to a push, and reports
	// whether it did. A run that is finishing (not interactive, not held)
	// calls it at its last read of the queue, so a message sent after that
	// read is refused as if the run had ended rather than accepted and never
	// read. false means a message is waiting: the run answers it first.
	//
	// nil keeps the queue open until the run deregisters: the finishing run
	// still reads what is already waiting, once, but a message sent after
	// that read is accepted and dropped, as it always was.
	CloseSteerIfEmpty func() bool

	// BankCompactedSpan, when non-nil, banks the span a compaction is about to
	// DISCARD onto the consolidation queue, so the pass can extract durable facts
	// from it later (RFC BL P3). It receives the messages being dropped and
	// returns a correlation id for the transcript marker.
	//
	// A CALLBACK rather than a store handle because the loop is deliberately
	// store-free: resolving the agent's memory scope, its tenant, and whether
	// `compaction.memory_flush` is even set all live where the store already
	// does. Nil therefore covers every "do not bank" case at once — the flag is
	// off, the agent has no writable memory scope, or there is no store — and the
	// loop does not have to know which.
	//
	// Errors are for the marker only. Compaction exists to keep a run alive;
	// banking is strictly secondary and must never be able to fail it.
	BankCompactedSpan func(ctx context.Context, dropped []providers.Message) (string, error)

	// Interactive makes this a PERSISTENT run: instead of terminating when the
	// model ends its turn, the loop parks on SteerQueue waiting for the
	// operator's next instruction (resuming on it, ending only on Cancel).
	// Requires SteerQueue. An interactive run with no explicit MaxIterations is
	// automatically unbounded (Run lifts the 16-turn soft cap — see the
	// interactiveUnbounded note in Run), so an always-on terminal works without
	// also setting UnboundedIterations; the 1<<20 hard ceiling + Cancel still
	// bound it. Set an explicit MaxIterations to cap an interactive session.
	Interactive bool

	// InteractiveNow, when non-nil, is consulted at each PARK DECISION instead of
	// the static Interactive flag — so a run that started non-interactive can be
	// PROMOTED while it is already running, and park at its next end_turn rather
	// than finishing.
	//
	// WHY A CALLBACK AND NOT A MUTABLE FIELD. The decision has to be read at the
	// boundary, not captured: the whole point is that it changes after the loop
	// started, from another goroutine and possibly another replica. A bool the
	// server writes would be a data race; this is a read the server owns.
	//
	// It does NOT override the two start-time uses of Interactive — the
	// unbounded-iteration lift and the auto context-mode choice. Promoting a run
	// so an operator can correct it should not also silently remove its iteration
	// bound or rewrite how its history is kept; max_iterations is separately
	// overridable for the caller who wants that.
	//
	// nil = use the static flag, which is every run that was never retuned.
	InteractiveNow func(ctx context.Context) bool

	// WakeOnChildEnd (RFC IA) lets a run parked for its operator start a turn
	// by itself when a background child it started with notify ends: the
	// children note it would have had at its next model call, delivered then.
	// WakeOnChildEndNow, when non-nil, is read at each park instead, the way
	// InteractiveNow is, so a retune arms or disarms it from the next park.
	// Ignored on a run that is not interactive at the boundary.
	//
	// ChildWakeAllowed is the server's gate on each such wake, asked with the
	// children that would wake the run: the shared wake ceiling since the
	// operator's last turn, the hard token budget and the audit. nil = the
	// wake is off, whatever WakeOnChildEnd says. A refusal leaves the run
	// parked and its children un-noted, and the park stops watching them
	// until the operator's next turn: a run that may not wake now must not
	// ask again at every change of its table.
	WakeOnChildEnd    bool
	WakeOnChildEndNow func(ctx context.Context) bool
	ChildWakeAllowed  func(ctx context.Context, childRunIDs []string) error
	// childWakeRefused is set when ChildWakeAllowed refused a wake, and
	// cleared by the operator's next turn (OnSteer). On the run's goroutine.
	childWakeRefused bool

	// Review holds the run for an operator's verdict each time the model
	// finishes its answer, instead of completing. Requires SteerQueue: the
	// verdict arrives on it. ReviewNow, when non-nil, is read at each finish
	// and during the hold instead of the static flag, the same way
	// InteractiveNow is, so review can be armed or disarmed while the run is
	// going. Disarming a held run releases it as approved.
	Review    bool
	ReviewNow func(ctx context.Context) bool
	// ReviewTTL, when positive, ends a hold that gets no verdict within it as
	// rejected (stop reason "review_expired"). Each hold gets the full window.
	// ReviewTTLNow, when non-nil, is read instead at the START of each hold, so
	// a deadline changed while the run is going applies from its next hold. A
	// hold already in progress keeps the deadline it announced: its expires_at
	// was published and recorded when it began, and a person may be working to
	// it.
	ReviewTTL    time.Duration
	ReviewTTLNow func() time.Duration
	// OnReviewHold, when non-nil, is told when a hold for a verdict begins
	// (true) and ends (false), whoever took it — review arming or an
	// agent_stop hook. A team walk bounds its runs by a handler timeout that a
	// person deciding must not race, so it stops that clock while a run is
	// held. Called on the run's goroutine; it must not block.
	OnReviewHold func(held bool)
	// OnTurnEnd, when non-nil, is told the stop reason of the model call that
	// ended an interactive turn, just before the run parks for its next
	// message — in the append loop and the stateful loop alike. A parked run's turn has no stop reason of its own anywhere
	// else: a resident child's parent reads it to tell a turn the provider
	// cut at the output limit from one that finished. Called on the run's
	// goroutine; it must not block.
	OnTurnEnd func(stopReason string)

	// IdleTimeout, when positive, ends a parked interactive run that gets no
	// operator turn within it. The run finishes on the turn it had already
	// completed, with stop reason StopReasonIdleTimeout: not a failure and
	// not a cancel. The window counts from the first park after the
	// operator's last turn (H-N1): a turn a channel woke parks again on the
	// same window, so a program that wakes the run cannot keep it alive past
	// the operator's absence. A compaction while parked is not a turn and
	// does not restart it either. A deadline that passes while the
	// runtime is paused waits for the pause to lift. A message that races the
	// deadline is taken, never acknowledged and then dropped: the queue is
	// closed through CloseSteerIfEmpty only when nothing is waiting in it.
	// 0 waits forever. A review hold has its own deadline (ReviewTTL) and
	// ignores this one.
	IdleTimeout time.Duration
	// IdleTimeoutNow, when non-nil, is read as each park begins and replaces
	// IdleTimeout for it, so a deadline set while the run works applies to its
	// next park. The park then announces when it ends (awaiting_input's
	// expires_at): the deadline is one a person chose for this run, not the
	// operator's housekeeping.
	IdleTimeoutNow func(ctx context.Context) time.Duration
	// AnswerAwaited is set for a run whose answer somebody else is waiting for:
	// a team walk's member. Two ends of a park that are harmless for a chat
	// would hand such a reader an answer nobody finished. When a park that
	// followed a STOPPED turn ends with no message, the run is told to go on
	// instead of ending on what it had said before. When the run is cancelled
	// while parked, Run returns an error instead of the answer it was parked on.
	AnswerAwaited bool
	// abandoned is why, once a park ended because the run was cancelled.
	abandoned error
	// stoppedTurn is true while the run is parked after a stopped turn.
	stoppedTurn bool
	// OnInputPark, when non-nil, is told when a park for input begins (true)
	// and ends (false): OnReviewHold's twin, for the same clock.
	OnInputPark func(parked bool)
	// SlotInUse, when non-nil, reports work outside the loop that computes
	// under this run's slot while the run itself waits: a resident sub-agent,
	// a workspace program that may call models. The run then keeps its slot.
	// Asked under the slot's lock (concurrency.RunSlot.LendParkedUnless).
	SlotInUse func() bool
	// OnSlotIdle, when non-nil, is told that the run holds no slot: it lent it
	// to wait for a person, or waits for one to go on. What a run without a
	// slot must not keep is let go there. It may be told again; it must not
	// wait for other runs.
	OnSlotIdle func()
	// OnSlotBack, when non-nil, is asked before each turn, the run holding its
	// slot or about to wait for it, for what takes back what was let go
	// meanwhile; nil for nothing. What it returns runs once the run holds its
	// slot, may wait until its ctx ends (the run cancelled, the turn stopped),
	// and refuses the turn with an error: ErrTurnCancelled (TurnCancelCause)
	// parks an interactive run again, any other ends the run.
	OnSlotBack func() (take func(context.Context) error)
	// IdleExtend, when non-nil, is asked when a park's IdleTimeout deadline
	// passes, and only then (never on a timer): a time after now extends the
	// wait to it, where it is asked again; the zero time, or one not after
	// now, lets the run end. RFC HI D4: a leased workspace page keeps its
	// parked run; RFC HL B16: so does its workspace's running application,
	// for at most a bound counted from idleSince, when the first park after
	// the operator's last turn began. The run's own idle window restarts only
	// on the operator's next message, as without it. Called on the run's
	// goroutine; it must bound its own blocking.
	IdleExtend func(ctx context.Context, idleSince time.Time) time.Time
	// idledOut is set by the park that IdleTimeout ended, and read when the
	// run names its stop reason. Both on the run's goroutine.
	idledOut bool
	// idleSince is when the first park after the operator's last turn began:
	// the instant IdleTimeout and IdleExtend count from. Zero until that
	// park; every operator turn (OnSteer) zeroes it again. A channel wake is
	// not an operator turn and leaves it. On the run's goroutine.
	idleSince time.Time
	// statefulStepHook is told the name of each step of a stateful run as it
	// starts (statefulLoop.step). nil in production; a test sets it to pin the
	// step order.
	statefulStepHook func(step string)
	// runStepHook is told the name of each step of runLoop as it starts. nil
	// in production; a test sets it to pin the step order.
	runStepHook func(step string)

	// ReResolveOnOperatorTurn, when non-nil, is consulted each time a PARKED run
	// receives its operator's next message — and only then.
	//
	// It exists because a parked run can be RETUNED: an operator changes the
	// model on a chat that is sitting waiting, and the next turn has to honour
	// it. RunOptions.Provider is a resolved provider held for the run's
	// lifetime, and parking happens INSIDE the loop, so without this the run
	// would keep using whatever it resolved to when it started, however long it
	// waits and whatever the operator changes.
	//
	// It returns changed=false when nothing moved, which is the overwhelmingly
	// common case — an ordinary conversational turn costs one store read, and
	// the provider is swapped only when the answer actually differs.
	//
	// An error is logged and ignored rather than failing the turn: a run that
	// cannot re-read its own configuration should continue on the settings it
	// has, not stop mid-conversation.
	ReResolveOnOperatorTurn func(ctx context.Context) (provider providers.Provider, model, effort string, changed bool, err error)

	// ReReadShapeOnOperatorTurn, when non-nil, is consulted at the same moment
	// as ReResolveOnOperatorTurn — a parked run receiving its operator's next
	// message — for the two request-shaping settings a retune may have replaced
	// while it waited: ToolChoice and OutputFormat.
	//
	// Separate from the routing hook because nothing about them needs a
	// resolver, and because each is reported changed on its own: replacing only
	// the answer schema must not restart a tool_choice whose `until` is part
	// spent. A replaced tool_choice starts afresh — its `until` counts from the
	// next model call — because the operator chose it for what comes next.
	//
	// An error is logged and ignored, like the routing hook's: the run goes on
	// with the settings it has.
	ReReadShapeOnOperatorTurn func(ctx context.Context) (RetunedShape, error)

	// StartParked makes an interactive run park BEFORE its first model call
	// instead of after it.
	//
	// It exists for resume. A run that was idle awaiting the operator when it
	// paused has a conversation ending on an ASSISTANT turn, and there is no
	// pending turn for the model to answer — re-entering the loop normally
	// would send the provider a trailing assistant message. So such a run used
	// to be refused and marked failed, which is a poor answer for the chat
	// someone was in the middle of.
	//
	// Parking first restores the run to exactly what it was doing when it
	// paused: waiting. The operator's next turn continues it, through the same
	// steer queue and the same park code every live interactive run uses.
	//
	// Requires Interactive + SteerQueue; ignored otherwise, because a
	// non-interactive run has no operator to wait for.
	StartParked bool

	// ResumeHeld, for a resumed run, is the review hold it was in when it
	// paused. The run is held again BEFORE any model call — its conversation
	// ends on the answer being reviewed, so there is nothing to send — and the
	// verdict then takes it on exactly as it would have before the restart.
	// Requires SteerQueue. nil for every run that was not held.
	ResumeHeld *HeldReview

	// RestoreBackground, for a resumed run, refills its background table — the
	// poll-mode children it started before it paused — before anything else
	// runs. It is called once, with the run's ctx (which carries the table,
	// and the run's hooks and identity) and the table. nil for a run that
	// started none.
	RestoreBackground func(ctx context.Context, bg *tools.Background)
	// ResumeAwaitingChildren, for a resumed run that was waiting for its
	// background children when it paused, waits for them again BEFORE any
	// model call — its conversation ends on the answer after which it began to
	// wait, so there is nothing to send — and wakes once, as it would have,
	// when the last of them has ended. Requires RestoreBackground.
	ResumeAwaitingChildren bool

	// Resumed marks a run re-entered under its existing run id (a paused run
	// restored). It has already started, so its agent_start hooks do not run
	// again. A continuation is a new run, and is not Resumed.
	Resumed bool

	// ArmTurnCancel, when non-nil, makes THIS run turn-cancellable (RFC BH). At
	// the start of each turn the loop calls it with the turn's CancelCauseFunc to
	// register the run's currently-armed per-turn cancel token; the returned
	// disarm is called at the turn boundary. Firing the token (cause
	// ErrTurnCancelled, with the RUN ctx still alive) stops the current turn's
	// model call + tool dispatch and parks the run at awaiting_input instead of
	// terminating it. nil = not turn-cancellable — the loop behaves EXACTLY as it
	// did before (the wrapping turn ctx is never fired). Wired for interactive
	// runs only; the server passes a closure that arms its turncancel.Registry.
	ArmTurnCancel func(turnCancel context.CancelCauseFunc) (disarm func())

	// PauseGate, when non-nil, cooperatively quiesces this run for the
	// runtime-wide pause/snapshot protocol (RFC X / F41). At the TOP of each
	// iteration the loop asks PauseRequested(); if true it calls Park, which
	// persists pause_state='paused', blocks until resume (or ctx cancel), then
	// restores 'running'. nil disables pausing (direct loop callers / tests).
	PauseGate PauseGate

	// BudgetGate, when non-nil, is asked before every model call whether the
	// run may still spend. A non-nil error ends the run there, failed, with
	// stop reason StopReasonTokenLimit and that error: nothing further is
	// sent to a provider. Checked at the top of an iteration, the same clean
	// boundary a pause parks at, so the history a continuation replays is
	// whole. nil = never asked.
	BudgetGate func() error

	// ChargeEstimate, when non-nil, is called with a token estimate for every
	// model call of the run that ended before the driver's done event: the run
	// or the turn was cancelled, or the provider failed mid-stream before a
	// retry, a fallback or the run's failure. Such a call reports no usage, so
	// without it pressing stop or a flaky provider spends tokens no budget
	// counts. The estimate is not a usage event and not in the run's usage; the
	// server counts it against the caller's budget as the LLM gateway counts
	// an unreported call (internal/usageest). nil = not counted.
	ChargeEstimate func(tokens int64)

	// InitialState is the Σ a RESUMED stateful run starts from (RFC DH P2).
	//
	// ⚠️ A STATEFUL RUN'S HISTORY IS NOT ITS MESSAGES. PriorMessages carries a
	// replayed transcript, which is exactly what stateful mode exists to not
	// have — the model is fed only (Σ, observation). A resumed run handed only
	// PriorMessages therefore starts from an EMPTY Σ and cheerfully continues a
	// conversation whose every established fact it has forgotten, which is a
	// worse failure than refusing to resume: it looks like it worked.
	//
	// nil = start empty, which is correct for a fresh run.
	InitialState map[string]any

	// InitialObservation, when non-empty, is a stateful run's FIRST observation
	// verbatim, in place of one rendered from PriorMessages + Segments. Ignored
	// by the append/recap loop.
	//
	// ⚠️ THE OTHER HALF OF A STATEFUL RESUME. InitialState restores what the run
	// knew; this restores what it was looking at — the result of the action it
	// chose before it paused, or the operator's message a continuation carries.
	// Without it the first observation was rendered from a replayed transcript:
	// every operator message and every answer so far, relabelled "Task:", and
	// unbounded — the history stateful mode exists not to feed back.
	InitialObservation string

	// PriorMessages is the conversation history to prepend before the
	// caller's new Segments. Used by the continuation endpoint to replay
	// a session's prior turns. Empty for a fresh run (the v0.2 case).
	PriorMessages []providers.Message
	// Evictions goes with PriorMessages: the evictions of its tool results
	// still pending in the transcript it was rebuilt from (RFC JN). Read only
	// by a run whose agent holds context.evict.
	Evictions EvictionCarry

	// OnHeartbeat fires once at the start of each iteration (after the
	// previous iteration's events have all drained). The HTTP server
	// uses this to update runs.last_heartbeat_at — foundation for the
	// v0.4.x sweeper that detects crashed runs by stale heartbeats.
	// Optional; nil disables. Called from the loop goroutine,
	// synchronously, so implementations should be cheap (single
	// UPDATE) and tolerate ctx cancellation gracefully.
	OnHeartbeat func()

	// MaxTokens caps per-iteration assistant output. Zero = let the
	// driver pick its default (4096 in the anthropic driver, which
	// is far below modern haiku/sonnet output ceilings of 8k–64k).
	// Agents that emit large structured output (verdicts JSON for
	// big batches, long-form rewrites) need to set this explicitly
	// or they truncate mid-output. The HTTP server populates this
	// from cfg.Agents[X].MaxTokens at request time.
	MaxTokens int

	// MaxContextTokens is the resolved per-agent context WINDOW (RFC CJ; per-run
	// > per-agent, merged by the caller), distinct from MaxTokens (output). The
	// loop passes it to the driver (Ollama → options.num_ctx) AND uses it as the
	// effective window for the auto-compaction threshold + the gauge, clamped to
	// the provider's real max (a cloud budget can only lower). 0 = no override.
	MaxContextTokens int

	// Effort is the reasoning-effort hint plumbed through to the
	// driver. One of "low" / "medium" / "high" or empty (= no hint).
	// Per-driver translation lands in PR 3 of the resolve-matrix
	// series — Anthropic maps to thinking.budget_tokens, OpenAI to
	// reasoning_effort, DeepSeek to its V4 thinking-mode toggle,
	// Ollama no-op. PR 1 plumbs it through providers.Request
	// unchanged; drivers in PR 1 ignore the field entirely.
	Effort string

	// Sampling carries the resolved per-agent LLM sampling params (per-run >
	// per-agent already merged by the caller). The loop maps it onto the flat
	// providers.Request fields; each driver applies what it supports. nil =
	// provider defaults.
	Sampling *config.Sampling

	// ToolChoice is the run's tool_choice (RFC DI): which tool the model must
	// call, and for how many calls. nil = auto. See toolChoicePolicy.
	ToolChoice *config.ToolChoice

	// OutputFormat is the JSON schema the run's answer must follow (RFC DI).
	// nil = free text. The parsed answer is RunResult.Structured.
	OutputFormat *config.OutputFormat

	// Compaction carries the resolved per-agent compaction settings (already
	// merged: per-run/per-spawn > parent-inherited > child def). When Enabled
	// and the provider reports a context window, the loop auto-compacts at a
	// top-of-iteration boundary once used/window crosses AutoCompactAtPct. nil =
	// no auto-compaction (manual + Context op=compact still work). Defaults are
	// applied at use-time (see config.CompactionDefault*).
	Compaction *config.Compaction

	// PromptCache is the run's resolved `prompt_cache:` block (RFC IL §3.5):
	// the agent's, with the run's own merged over it per field. nil is
	// the default: the conversation is cached, for 5m. Each request of the
	// append loop carries it; see promptCacheFor.
	PromptCache *config.PromptCache

	// Suggestions is the run's resolved `suggestions:` block (RFC IS): the
	// agent's, with the run's own merged over it. When it is on, an
	// interactive run parked for its operator after an answer makes one more
	// call that predicts the operator's next message, and emits it as
	// EventPromptSuggestion. nil = off. Never inherited by a sub-agent.
	Suggestions *config.Suggestions
	// SuggestionTimeout bounds that call; 0 = suggestionTimeoutDefault.
	SuggestionTimeout time.Duration
	// SuggestionsHeld reports whether the run's owner is over a soft token
	// budget (RFC AW), where a suggestion is an extra the run does without.
	// nil = never held. Called on the run's goroutine at the park.
	SuggestionsHeld func() bool
	// suggest is the run's suggestion state (throttle, last shown, skip
	// flag), made at the first park that may suggest. On the run's goroutine.
	suggest *suggestState

	// Context carries the resolved per-agent layered-context / retention settings
	// (already merged: per-run > parent-inherited > child def; RFC CR). When
	// Mode=="recap" and the provider reports a context window, the loop distils the
	// fed history by reasoning-recap at a top-of-iteration boundary once used/window
	// crosses AutoRecapAtPct — replacing the append+compaction path for the run.
	// nil / Mode=="append" = today's behavior. Defaults applied at use-time (see
	// config.ContextDefault*).
	Context *config.Context

	// RecallIndex is the run-scoped index recall-augmented distillation harvests
	// into. When non-nil (the server builds it only when context.recall is set AND
	// an embedder is configured), each distillation — compaction, recap, stateful
	// — embeds the span it evicts into this index, and the loop stamps it on ctx so
	// the Recall builtin can query it. nil = recall off (byte-identical to before).
	//
	// Deliberately NOT set on the resume path: a resumed run replays its past
	// distillations through applyCompactSummary, which never harvests, so leaving
	// this nil there avoids double-indexing. Like BankCompactedSpan, a callback-free
	// handle the loop only ever reads.
	RecallIndex *recall.Index

	// ContextPlugins is the runtime-wide context-transform chain (RFC Z / F43):
	// fast, built-in transforms applied to a COPY of the outbound request each
	// turn (e.g. secret redaction), in order. nil/empty = no chain. Built once
	// by the server and shared read-only. Skipped for the synthetic code-js
	// provider (local replay; redacting its bytes would trip replay divergence).
	ContextPlugins []contextplugin.Plugin

	// ToolParallelism caps how many tool_calls from a single
	// assistant turn run concurrently. Zero = use the package
	// default (8). Models like Anthropic and DeepSeek often emit
	// 2-5 tool_calls per turn; the Agent built-in tool turns each
	// of those into a full sub-agent run, so a serial dispatch
	// (the pre-2026-05-09 default) was forcing fan-outs of 3
	// sub-agents to run back-to-back instead of in parallel.
	//
	// Set to 1 to force serial dispatch (debug / determinism).
	// Setting it higher than the number of pending tool_calls is
	// harmless — the bound is never hit. Per-iteration; the loop
	// has no global cap on aggregate concurrency across runs (the
	// HTTP server's MAX_CONCURRENT_RUNS slot bounds the run tree
	// already).
	ToolParallelism int

	// AgentName is the operator-config key for the running agent
	// (e.g. "qa-agent", "company-researcher"). Threaded through so
	// the Hooks dispatcher can filter tool-use hooks by agent
	// selector. Empty string is fine for direct loop callers that
	// don't go through the agent yaml; the hooks dispatcher then
	// only fires hooks with `agents: ["*"]`.
	AgentName string

	// CodeBody is the inline code-js orchestrator source (RFC J),
	// resolved from the agent's AgentDef by the caller. Threaded onto
	// providers.RunMeta so the code-js provider runs it instead of
	// reading agent_code/<name>/index.js. Empty for every LLM agent
	// and for filesystem-backed code agents.
	CodeBody string

	// Metadata / PayloadMetadata are the run's NON-SECRET structured
	// metadata (repo name, review policy, …). The caller resolves them from
	// the trigger (WebHook/Schedule def, or a /v1/runs body). Stamped onto
	// providers.RunMeta for code-js agents; for LLM agents the run-build path
	// serialises them into prompt segments (trusted-text + untrusted-block).
	// Never secrets — those stay on the RunIdentity credentials path.
	Metadata        map[string]any
	PayloadMetadata map[string]any

	// Untrusted is the run's untrusted input for a run RE-ENTERED from the
	// store, whose Segments carry no user turn to read it from: the caller
	// rebuilds it from the run's stored user_input event (UntrustedOf). Nil,
	// which every fresh run leaves it, means "read it from Segments".
	Untrusted []tools.UntrustedInput

	// TrustedPrompt is the run's trusted user text (TrustedTextOf) for a run
	// re-entered from the store, rebuilt from the same user_input event as
	// Untrusted. Read only when Untrusted is non-nil; a fresh run reads it
	// from Segments.
	TrustedPrompt string

	// RunTimeoutSeconds is the effective per-run/per-agent code-js wall-clock
	// budget override (per-run wins over per-agent; resolved by the caller).
	// 0 ⇒ the code-js provider's global default. Stamped onto RunMeta; LLM
	// drivers ignore it.
	RunTimeoutSeconds int

	// MaxWallSeconds is the run's own lifetime limit (0 = none): how long it
	// may live, waits included, runtime pauses not. Any provider. Past it the
	// loop calls OnWallLimit, which is expected to cancel the run; with no
	// OnWallLimit the loop cancels the run's ctx itself and the run fails.
	MaxWallSeconds int
	// OnWallLimit is called once, from the watcher's goroutine, when
	// MaxWallSeconds runs out. The server sets it to a cancel through its
	// registry, which records the reason on the run and reaches what a ctx
	// cancel does not: resident children and detached walks.
	OnWallLimit func()
	// wallCancelGrace overrides how long OnWallLimit is given to end the run
	// before the loop ends it itself (tests only; 0 = the default).
	wallCancelGrace time.Duration

	// RunClockCarry is the active, waited and wall time a resumed run had used
	// before it paused, so its budget and its lifetime resume where they
	// stopped (zero for a fresh run).
	// Read only when the provider bounds the run by time (see Run in
	// runclock.go).
	RunClockCarry providers.RunClockState

	// UserTier is the v0.8.2 user-facing-tier policy name applied
	// to this run. Informational on the loop side — appears on
	// store.Run.UserTier + agent-loop log lines so cost/compliance
	// queries can facet by tier. The actual fallback behaviour is
	// driven by FallbackPolicy below (also set by the HTTP server
	// from the operator's user_tiers yaml). Empty when no user_tier
	// was supplied / configured.
	UserTier string

	// FallbackPolicy controls the v0.8.2 runtime fallback path —
	// the loop switches to the next-in-queue provider when a call
	// returns a retryable error (rate limit, 5xx, network, stream-
	// idle). Zero value = disabled (preserves v0.7.x error-out
	// semantics). When Enabled is true, ReResolve MUST be non-nil.
	FallbackPolicy FallbackPolicy

	// ReResolve is the runtime-fallback callback. Called when a
	// provider call returns a retryable error AND FallbackPolicy.
	// Enabled AND attempts < MaxAttempts. The callback marks the
	// failed (provider, model) stalled in the resolver, picks the
	// next-in-queue, and returns the new Provider + Model + Effort.
	//
	// Returning an error from ReResolve means the resolver couldn't
	// find another candidate — the loop then surfaces the original
	// error to the caller (no further fallback attempts on this run).
	//
	// Nil disables runtime fallback regardless of FallbackPolicy.
	// Both fields are set together by the HTTP server / gRPC server
	// when the operator's user_tier policy enables fallback.
	ReResolve func(ctx context.Context, failedProvider, failedModel string, cause error) (provider providers.Provider, model string, effort string, err error)

	// MoveForQueue, when set, is asked at each call boundary after the first
	// whether the run should move off its current provider because the next
	// call would wait there too long (queue-aware routing, RFC EI P4). It
	// returns the provider, model and effort to move to, and moved=false to
	// stay. The run moves at most once: after a move it stays where it went.
	// Nil never moves. The server sets it for every run and declines, when
	// asked, a run that is pinned or not queue-aware at that moment, since a
	// retune can change either mid-run.
	MoveForQueue func(ctx context.Context, current providers.Provider, model string) (provider providers.Provider, newModel, effort string, moved bool)

	// Hooks is the tool-use hook dispatcher. Optional; nil disables
	// all hook invocation (the loop runs tool dispatch directly,
	// preserving pre-v0.7.x behaviour). When non-nil, each
	// concurrently-dispatched tool_call has its Pre chain invoked
	// before executeTool and its Post chain invoked after, per the
	// fail-mode / chain-order contract on hooks.Dispatcher.
	Hooks *hooks.Dispatcher

	// OnLive, when set, is handed the run while it runs: its ctx, dispatcher,
	// emit and hooks (LiveRun), so a call from outside the loop — a
	// workspace program's (RFC IO) — runs as the run. The loop calls it once,
	// after the run's ctx is built, and calls what it returns when the loop
	// exits, whichever way it exits, a panic included. Nil: nothing is lent.
	OnLive func(LiveRun) (done func())

	// MarkStalled is the resolver feedback hook: the loop calls it
	// when this iteration's provider call surfaced an error that
	// suggests the (provider, model) pair is broken. The resolver
	// flips its Stalled flag for that pair, the next probe sweep
	// either revives it (if /v1/models still lists the model and
	// the endpoint is healthy) or confirms the stall.
	//
	// Optional: nil disables stall feedback. When non-nil, the
	// loop calls it on:
	//   - non-context errors returned by Provider.Call (driver
	//     gave up after retries; the request never opened a stream)
	//   - EventError frames in the response stream (driver opened a
	//     stream but the provider then 5xx'd or the model 404'd
	//     mid-iteration)
	//
	// The loop intentionally over-reports rather than under-reports:
	// the cure for a false-positive stall is cheap (next probe
	// clears it within ResolveProbeInterval), the cost of a missed
	// stall is misleading 503s pinned on a recovered provider until
	// the periodic probe catches up. PR 2 keeps the discrimination
	// simple; tighten in follow-ups if over-reporting becomes
	// observable noise.
	MarkStalled func(provider, model, reason string)

	// ClearStall is the resolver-recovery hook companion to
	// MarkStalled. The loop calls it once per iteration that
	// completes WITHOUT a provider/stream error against the
	// current (provider, model) — the most direct possible
	// evidence the pair is healthy now. Clears any prior
	// process-lifetime stall flag the matrix may still be
	// holding from an older transient failure.
	//
	// Optional: nil disables success feedback (preserves the
	// previous behavior where stalls only cleared on the next
	// periodic probe). Addressed 2026-05-15: with N=2 candidate
	// tiers, a stall surviving past a successful call on the
	// same pair was collapsing the cascade between probes.
	ClearStall func(provider, model string)

	// MarkRateLimited is the resolver-feedback hook for 429
	// rate-limit responses that exhausted the driver's internal
	// retry budget. Distinct from MarkStalled: rate-limit is
	// transient ("slow down for a moment"), not "the model is
	// broken for the probe interval".
	//
	// The loop calls this — instead of MarkStalled — when the
	// surfaced error is a 429. The matrix records a time-bound
	// cooldown that self-recovers without waiting for the next
	// probe; subsequent Resolve calls during the cooldown either
	// fall through to the next tier candidate (when fallback is
	// configured) or surface a clean tier-unavailable error.
	//
	// retryAfter is the duration to mark the model unavailable.
	// Pass 0 to use the resolver's default (30s). When/if a future
	// version threads provider Retry-After headers up from the
	// driver, pass the parsed duration here.
	//
	// Optional: nil disables rate-limit feedback (the model gets
	// retried on every subsequent run until the rate window
	// resets organically — worse for the next caller's latency
	// but no worse than pre-v0.12.7).
	//
	// Background: the v0.12.7 x1000 load test (2026-05-26)
	// discovered that treating 429 like 5xx in MarkStalled
	// poisoned the matrix for the full 15-min probe interval
	// after a single rate-limit storm. PR #235 patched this
	// with a skip-on-429 guard at the MarkStalled call site;
	// MarkRateLimited is the proper structural fix.
	MarkRateLimited func(provider, model string, retryAfter time.Duration)

	// ReportOperatorKeyRefusal reports a call refused in a way that names the
	// operator's own key (providers.OperatorKeyRefused). The server confirms
	// it with the provider's own probe before taking the provider out of
	// routing — every model on it shares the key, but one refusal can still be
	// about the one request. A tenant's or user's own key never reaches it.
	ReportOperatorKeyRefusal func(provider, reason string)

	// MaxSameProviderRetries caps retryable-error retries against the
	// CURRENT (provider, model) before MarkRateLimited cools the
	// matrix entry and ReResolve escalates to a different provider.
	// Real providers' 429s often clear within seconds (much shorter
	// than the 30s MarkRateLimited cooldown), so retrying the same
	// pair 1-3 times with exponential backoff often recovers the
	// run cheaper than escalating — AND it's the only resilience
	// path for single-provider configurations where ReResolve has
	// no fallback target.
	//
	// 0 (default, v0.12.x behaviour) — the FIRST retryable error
	// fires MarkRateLimited and propagates / falls back immediately.
	// 1-3 — retry the same pair with 100ms / 300ms / 900ms backoff
	// before MarkRateLimited / ReResolve. Capped internally at 5 to
	// avoid pathological retry storms.
	//
	// Applies to BOTH paths:
	//   - Call() returns error before the stream opens (driver
	//     refused the request, network issue, etc.)
	//   - EventError frame in-stream (driver opened the stream then
	//     surfaced a retryable error)
	//
	// Non-retryable errors (400 / 401 / 403 / 422 / context.Canceled)
	// are NOT retried regardless of this setting — they're surfaced
	// immediately so the caller can see the real cause.
	//
	// Sourced from the tenant's user tier's RetryAttempts on the
	// HTTP layer. The HTTP layer caps at 5 before passing to the loop.
	MaxSameProviderRetries int

	// Now is the clock the per-call timing is taken with (start, first event,
	// done — stamped onto each usage event). nil = time.Now; a test passes a fake
	// clock so the durations are exact.
	Now func() time.Time

	// ObserveCall receives the usage, timing included, of the model calls this
	// run makes that emit no usage event — the summaries behind compaction and
	// recap, each with its purpose on the ctx it is handed. The server charges
	// them to the run and feeds the throughput estimate. nil = not observed.
	ObserveCall providers.CallObserver

	// PriceCall prices one model call (the cost, and its currency; "" =
	// unpriced) for the model-call span. nil = the span carries no cost.
	PriceCall func(provider, model string, u *providers.Usage) (float64, string)
}

// PauseGate is the loop's seam into the runtime pause/quiesce protocol
// (internal/pause). The server builds a per-run implementation wrapping the
// pause Manager + store; the loop stays free of pause/store imports. Both
// methods are no-ops behind a nil RunOptions.PauseGate.
type PauseGate interface {
	// PauseRequested reports whether a runtime pause is in effect. Cheap +
	// non-blocking; the loop calls it at the top of every iteration.
	PauseRequested() bool
	// Park persists this run's pause_state='paused', blocks until the runtime
	// resumes (or ctx is cancelled), then restores 'running'. Returns ctx.Err()
	// if cancelled while parked (the loop then exits cleanly). A no-op return
	// (nil, no block) is valid if the pause was already lifted (lost race).
	Park(ctx context.Context) error
}

// FallbackPolicy controls the v0.8.2 runtime fallback path. The HTTP
// server builds this from the tenant's user tier; the gRPC
// server does the same. Zero value disables fallback (preserves
// v0.7.x error-out semantics).
//
// Per-tier policy split: free tiers ship with Enabled=false (a 429
// becomes a hard error so cost caps hold); paid tiers ship with
// Enabled=true and MaxAttempts=3 (the cumulative cap across providers
// — a run that climbs Anthropic → DeepSeek → Gemini consumes all 3).
type FallbackPolicy struct {
	// Enabled gates the fallback path. False = ReResolve is never
	// consulted, errors propagate as in v0.7.x.
	Enabled bool

	// MaxAttempts is the cumulative cap on provider switches per
	// run. The original provider doesn't count — only the SWITCHES.
	// A run that successfully cascaded Anthropic → DeepSeek (1
	// switch) → Gemini (2 switches) consumed 2 attempts; the 3rd
	// would be allowed when MaxAttempts >= 3. Zero falls back to
	// the package default of 3.
	MaxAttempts int

	// UserTierName is the operator-declared tier name that
	// authorised this fallback policy. Informational — appears on
	// the EventProviderFallback payload so log + UI consumers can
	// attribute the switch to a specific tier.
	UserTierName string

	// PinAfterSuccess, when true, suppresses provider fallback on
	// retryable errors AFTER the run has completed at least one
	// successful turn (assistant message appended to the
	// conversation history). The initial turn can still fall back,
	// so a stale-probe initial pick doesn't kill the run. Once a
	// provider has touched the transcript, the run stays on it.
	//
	// Why: cross-provider mid-conversation fallback exposes a
	// growing surface of provider-specific transcript translation
	// bugs (Anthropic cache_control, DeepSeek reasoning_content +
	// thinking-mode validation, gemini thoughtSignature, tool_call
	// shape differences). Each requires its own translation
	// layer. Pinning closes the entire class of bug in exchange
	// for dropping resilience to MID-CONVERSATION provider issues —
	// same-provider rate-limit retry (internal/providers/ratelimit/)
	// still covers transient errors within one provider.
	//
	// Sourced from cfg.Env.FallbackPinAfterSuccess (env:
	// LOOMCYCLE_FALLBACK_PIN_AFTER_SUCCESS). Default OFF in v0.8.x;
	// plan to flip default-on in v0.9.x.
	//
	// When pinning suppresses a fallback, the loop emits
	// EventFallbackSuppressed so operators can attribute the
	// failure to the policy rather than thinking the resolver
	// misbehaved.
	PinAfterSuccess bool
}

// defaultMaxFallbackAttempts is the cumulative cap when the operator
// yaml leaves MaxAttempts at 0. Three attempts gets a run from a
// stalled Anthropic through two more providers — enough to recover
// from a single-provider outage without consuming dozens of attempts
// against a deeper backbone-wide issue.
const defaultMaxFallbackAttempts = 3

// maxSameProviderRetriesCap is the hard ceiling on
// RunOptions.MaxSameProviderRetries. Operators can set higher in
// yaml but the loop clamps to this — pathological retry counts
// would cause a single retryable error to absorb minutes of
// backoff before propagating. Five attempts × the 100/300/900/2700/
// 8100ms backoff schedule = ~12s total worst case, the longest
// stretch we're willing to delay a single iteration's error reply.
const maxSameProviderRetriesCap = 5

// maxIterationsHardCeiling bounds the loop turns of an UnboundedIterations
// provider (code-js), which is otherwise exempt from MaxIterations. It is NOT
// the real bound — the provider's run-level wall-clock timeout terminates the
// run first — only a defense-in-depth backstop against a provider that never
// settles or errors. Sized far above any realistic sequential-tool-call count.
const maxIterationsHardCeiling = 1 << 20

// sameProviderRetryBackoff returns the duration to sleep before the
// nth retry of the same (provider, model). Exponential: 100ms,
// 300ms, 900ms, 2.7s, 8.1s — 3× per attempt. Most provider 429s
// resolve in seconds; 100ms / 300ms catches the fast-clearing
// transients, 900ms catches a typical Anthropic burst-window
// release.
func sameProviderRetryBackoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	// 100 * 3^(attempt-1) ms, in time.Duration
	d := 100 * time.Millisecond
	for i := 1; i < attempt; i++ {
		d *= 3
	}
	return d
}

// fallbackOutcome enumerates what tryProviderFallback decided after
// classifying the error and consulting policy + budget.
type fallbackOutcome int

const (
	// fallbackOutcomeNotEligible — the error class wasn't retryable,
	// the policy was disabled, or the budget was exhausted. Caller
	// propagates the original error via the existing error path.
	fallbackOutcomeNotEligible fallbackOutcome = iota

	// fallbackOutcomeSwitched — the loop's opts.Provider /
	// opts.Model / opts.Effort were swapped in place. Caller
	// re-runs the current iteration body against the new provider
	// (typically via `continue` on the outer loop).
	fallbackOutcomeSwitched

	// fallbackOutcomeReResolveFailed — fallback was eligible AND the
	// caller invoked ReResolve, but no replacement candidate was
	// available (resolver exhausted the user_tier's candidate list).
	// Caller propagates the original error (the fallback path is
	// terminal for this run).
	fallbackOutcomeReResolveFailed
)

// tryProviderFallback classifies the error, consults the run's
// FallbackPolicy + cumulative attempts counter, and (if all three
// permit) calls ReResolve to swap to the next provider. On success
// it mutates *opts in place — caller continues the iteration body
// against the new provider as if nothing happened.
//
// The mutation is intentional: opts is a value-receiver in Run, so
// the swap is local to this loop invocation. The caller of Run
// passed providers + initial state and doesn't re-read them.
//
// Emits EventProviderFallback on every successful switch. Emits
// EventCacheInvalidated when an Anthropic provider is swapped out
// (the only provider with operator-controlled cache_control
// breakpoints today; gemini-implicit-cache and others don't surface
// a knob, so swap-away isn't a meaningful invalidation event).
// Emits EventReasoningInvalidated when the strip pass cleared any
// assistant-turn Reasoning field on switching providers — see the
// in-body comment for the cross-provider thinking-content rationale.
//
// `messages` is the in-flight conversation history. On a successful
// switch, every assistant turn's Reasoning field is zeroed in place.
// Slice-element write is required (not a range-copy) so the caller's
// slice sees the update.
// reportCallFault tells the resolver what a failed provider call says about
// the shared routing matrix — one decision for every call site, so they
// cannot drift. A 429 cools the (provider, model) briefly; the operator's own
// key refused is reported for the server to confirm; a model fault stalls the
// model; anything else (a request error, a model-access 403, a tenant's key
// refused) touches nothing shared. The callers keep their own cancellation
// and operator-key guards.
func reportCallFault(opts *RunOptions, err error) {
	switch {
	case providers.IsRateLimit(err):
		if opts.MarkRateLimited != nil {
			opts.MarkRateLimited(opts.Provider.ID(), opts.Model, 0)
		}
	case providers.OperatorKeyRefused(err):
		if opts.ReportOperatorKeyRefusal != nil {
			opts.ReportOperatorKeyRefusal(opts.Provider.ID(), err.Error())
		}
	case providers.StallsModel(err):
		if opts.MarkStalled != nil {
			opts.MarkStalled(opts.Provider.ID(), opts.Model, err.Error())
		}
	}
}

// fallbackEligible reports whether a call that failed with cause may move
// down the cascade, after attempts earlier moves, under policy: the policy is
// on with a re-resolve to call, the error is one a fallback answers, and the
// attempts are not spent. Every caller that cascades asks it, so they cannot
// drift.
func fallbackEligible(policy FallbackPolicy, canReResolve bool, attempts int, cause error) (providers.ErrorClass, bool) {
	if !policy.Enabled || !canReResolve {
		return 0, false
	}
	cls := providers.ClassifyError(cause)
	// ErrorClassDeprecated is treated like Retryable for fallback
	// purposes (mark stalled + re-resolve to next candidate) — the
	// downstream effect on the resolver matrix is the same. The
	// difference is operator-visible: EventProviderFallback's Reason
	// surfaces "deprecated" so the operator can distinguish a
	// retired-model event from a transient 5xx.
	if cls != providers.ErrorClassRetryable && cls != providers.ErrorClassDeprecated {
		return cls, false
	}
	maxAttempts := policy.MaxAttempts
	if maxAttempts <= 0 {
		maxAttempts = defaultMaxFallbackAttempts
	}
	return cls, attempts < maxAttempts
}

func tryProviderFallback(
	ctx context.Context,
	opts *RunOptions,
	attempts *int,
	cause error,
	emit func(providers.Event),
	messages []providers.Message,
	firstTurnSucceeded bool,
) fallbackOutcome {
	cls, ok := fallbackEligible(opts.FallbackPolicy, opts.ReResolve != nil, *attempts, cause)
	if !ok {
		return fallbackOutcomeNotEligible
	}
	// PinAfterSuccess: once a turn has succeeded, the conversation
	// transcript has provider-specific state (tool_call format,
	// possibly reasoning content, possibly Anthropic cache_control
	// breakpoints). Cross-provider fallback past this point opens
	// the same class of translation bugs the v0.8.12 reasoning
	// strip was a point fix for. Suppress and emit a typed event
	// so operators can attribute the failure to the policy.
	if opts.FallbackPolicy.PinAfterSuccess && firstTurnSucceeded {
		emit(providers.Event{
			Type: providers.EventFallbackSuppressed,
			Text: fmt.Sprintf("fallback from %s suppressed: provider pinned after first successful turn (LOOMCYCLE_FALLBACK_PIN_AFTER_SUCCESS=1); run will fail with cause: %s", opts.Provider.ID(), truncateError(cause)),
		})
		return fallbackOutcomeNotEligible
	}
	// Ctx already cancelled? Don't fall back — caller signalled
	// abandon, classify would have caught explicit ctx.Canceled but
	// race-stops can have the loop here with a fresh-looking error.
	if ctx.Err() != nil {
		return fallbackOutcomeNotEligible
	}

	failedProvider := opts.Provider.ID()
	failedModel := opts.Model
	newProvider, newModel, newEffort, rerr := opts.ReResolve(ctx, failedProvider, failedModel, cause)
	if rerr != nil {
		return fallbackOutcomeReResolveFailed
	}

	// RFC AT §4.4: if this run carries an image content block, the fallback
	// target must also accept image input. The initial-call gate before the
	// main loop only checks the FIRST resolved provider; without this re-check,
	// a mid-run swap to a text-only provider (e.g. DeepSeek, which wraps the
	// OpenAI driver and overrides SupportsVision=false) would let the image
	// part reach the upstream and the provider would 400 with a raw
	// "unknown variant 'image_url'" — exactly what RFC AT §4.4 says must NOT
	// happen. Fail loudly here instead of leaking a request that's structurally
	// invalid for the target. Skip *attempts++ + EventProviderFallback because
	// no switch actually happens; emit EventFallbackSuppressed so the operator
	// sees the refused candidate.
	if messagesHaveImage(messages) && !newProvider.Capabilities().SupportsVision {
		emit(providers.Event{
			Type: providers.EventFallbackSuppressed,
			Text: fmt.Sprintf("fallback from %s/%s to %s/%s suppressed: run carries an image but the fallback target does not support vision (RFC AT §4.4); run will fail with cause: %s", failedProvider, failedModel, newProvider.ID(), newModel, truncateError(cause)),
		})
		return fallbackOutcomeNotEligible
	}

	*attempts++
	switchProvider(opts, newProvider, newModel, newEffort, messages, emit, providers.FallbackInfo{
		FailedProvider: failedProvider,
		FailedModel:    failedModel,
		Attempt:        *attempts,
		UserTier:       opts.FallbackPolicy.UserTierName,
		Reason:         cls.String(),
		CauseError:     truncateError(cause),
	})
	return fallbackOutcomeSwitched
}

// switchProvider moves the run onto newProvider / newModel / newEffort for
// its remaining iterations: it announces the switch (EventProviderFallback,
// from info with the new pair filled in), and makes the history safe for the
// new provider — the reasoning strip and the thinking-model downgrade below.
// Both a fallback after an error and a queue-aware move go through here, so a
// move can never send a history the new provider would reject.
func switchProvider(opts *RunOptions, newProvider providers.Provider, newModel, newEffort string, messages []providers.Message, emit func(providers.Event), info providers.FallbackInfo) {
	failedProvider := opts.Provider.ID()
	info.NewProvider = newProvider.ID()
	info.NewModel = newModel
	emit(providers.Event{Type: providers.EventProviderFallback, Fallback: &info})
	lcotel.RecordProviderFallback(context.Background(), failedProvider, info.FailedModel, info.NewProvider, newModel)

	// Cache-loss event when switching AWAY from a native-prompt-cache provider
	// (Anthropic today) to one without it. The cache_control breakpoints in the
	// system block (and on system_prompt segments) live only on providers that
	// advertise NativePromptCache; a switch off one drops that state so downstream
	// iterations run cache-cold. Keyed on Capabilities().NativePromptCache rather
	// than the literal id "anthropic" (RFC BF P2a) so an operator who names their
	// Anthropic provider anything still gets the event, and a hypothetical second
	// native-cache provider is covered without a code change. Switches INTO a
	// native-cache provider don't emit — the new provider has no cache to lose.
	if opts.Provider.Capabilities().NativePromptCache && !newProvider.Capabilities().NativePromptCache {
		emit(providers.Event{
			Type: providers.EventCacheInvalidated,
			Text: fmt.Sprintf("native prompt-cache breakpoints lost on switch from %s to %s; this run's downstream iterations will be cache-cold", failedProvider, newProvider.ID()),
		})
	}

	// Reasoning strip on cross-provider switch. `Message.Reasoning`
	// is a single string field with no provenance. The OpenAI driver
	// (which also backs DeepSeek) echoes it back as `reasoning_content`
	// on the wire. DeepSeek's API verifies that any echoed
	// reasoning_content matches what IT produced and 400s on mismatch
	// with "The reasoning_content in the thinking mode must be passed
	// back to the API." Cross-provider echoes always fail this check
	// because the content originated from a different provider.
	//
	// Production bug (2026-05-13): a tier=low run on gemini-2.5-flash
	// fell back to deepseek-v4-flash mid-conversation after a gemini
	// 503; the conversation carried Reasoning-populated assistant
	// turns into the deepseek request and deepseek 400'd. Fixed by
	// zeroing the field at fallback time so the new provider gets
	// a clean history.
	//
	// Safe across all current providers: Anthropic uses content blocks
	// for extended_thinking (not the Reasoning string field), Gemini's
	// driver doesn't write Reasoning today, OpenAI o-series tolerates
	// missing reasoning_content (treats as no prior thinking).
	stripped := 0
	for i := range messages {
		if messages[i].Role == "assistant" && messages[i].Reasoning != "" {
			messages[i].Reasoning = ""
			// Zero the Anthropic thinking-block signature too — it is only
			// valid for the model that produced it, so it must never ride to a
			// different provider (the new provider ignores the field, but the
			// deepseek→other→anthropic bounce must not replay a stale seal).
			messages[i].ReasoningSignature = ""
			stripped++
		}
	}
	if stripped > 0 {
		emit(providers.Event{
			Type: providers.EventReasoningInvalidated,
			Text: fmt.Sprintf("cleared reasoning_content from %d assistant turn(s) on switch from %s to %s; cross-provider echo would 400", stripped, failedProvider, newProvider.ID()),
		})
	}

	// Thinking-model downgrade on cross-provider switch (exp7 R2). A DeepSeek-
	// family thinking model (deepseek-reasoner / *-pro) requires provider-
	// produced reasoning_content on every assistant turn and 400s
	// ("reasoning_content ... must be passed back") on a turn lacking it. After
	// this switch the history's assistant turns are all reasoning-less — a
	// foreign provider produced them (Anthropic/Gemini never set Reasoning), or
	// the strip above zeroed them (the deepseek→other→deepseek-reasoner bounce).
	// The strip can't fix this (it removes reasoning, can't synthesise it), so
	// downgrade to the non-thinking sibling for the remaining iterations rather
	// than let the request 400. No assistant turn yet ⇒ nothing to satisfy ⇒ no
	// downgrade (a fresh history is fine for a thinking model).
	if dg, ok := providers.As[providers.ThinkingDowngrader](newProvider); ok && hasReasoningLessAssistantTurn(messages) {
		if sibling, downgraded := dg.NonThinkingSibling(newModel); downgraded {
			emit(providers.Event{
				Type: providers.EventModelDowngraded,
				Text: fmt.Sprintf("downgraded %s to non-thinking %s on switch to %s (dropped the effort hint): the fallback history carries assistant turns without reasoning_content, which the thinking model would reject", newModel, sibling, newProvider.ID()),
			})
			newModel = sibling
			// Also drop the effort hint. A "non-thinking sibling" is only actually
			// non-thinking if the request doesn't ALSO carry a reasoning_effort
			// that turns thinking back ON. DeepSeek's V4 line is hybrid: the driver
			// maps Request.Effort → reasoning_effort (openai driver), and
			// reasoning_effort re-enables thinking mode REGARDLESS of the
			// -flash/-pro model name. Without this, the downgraded flash request
			// still runs in thinking mode and 400s on the (reasoning-less,
			// just-stripped) history with "reasoning_content ... must be passed
			// back" — silently defeating the downgrade. Production 2026-07-01: an
			// ollama-local qwen3.6 crash fell back to deepseek-v4-pro, the loop
			// downgraded it to deepseek-v4-flash, and the call STILL 400'd because
			// effort=high (inherited from the qwen3.6 thinking run) kept thinking on.
			newEffort = ""
		}
	}

	opts.Provider = newProvider
	opts.Model = newModel
	opts.Effort = newEffort
}

// fallbackReasonQueueWait is EventProviderFallback's Reason for a queue-aware
// move: nothing failed, the next call would have waited too long.
const fallbackReasonQueueWait = "queue_wait"

// moveForQueue asks opts.MoveForQueue whether the run should leave its
// provider for one where its next call would not wait so long, and moves it if
// so. It reports whether the run moved. A move is refused, as a fallback is,
// when the run carries an image the new provider cannot take.
func moveForQueue(ctx context.Context, opts *RunOptions, messages []providers.Message, emit func(providers.Event)) bool {
	newProvider, newModel, newEffort, moved := opts.MoveForQueue(ctx, opts.Provider, opts.Model)
	if !moved || newProvider == nil {
		return false
	}
	from, fromModel := opts.Provider.ID(), opts.Model
	if newProvider.ID() == from && newModel == fromModel {
		return false
	}
	if messagesHaveImage(messages) && !newProvider.Capabilities().SupportsVision {
		emit(providers.Event{
			Type: providers.EventFallbackSuppressed,
			Text: fmt.Sprintf("queue-aware move from %s/%s to %s/%s suppressed: run carries an image but the target does not support vision", from, fromModel, newProvider.ID(), newModel),
		})
		return false
	}
	switchProvider(opts, newProvider, newModel, newEffort, messages, emit, providers.FallbackInfo{
		FailedProvider: from,
		FailedModel:    fromModel,
		UserTier:       opts.FallbackPolicy.UserTierName,
		Reason:         fallbackReasonQueueWait,
		CauseError:     fmt.Sprintf("the next call would wait too long on %s/%s", from, fromModel),
	})
	return true
}

// hasReasoningLessAssistantTurn reports whether the history contains an
// assistant turn with no reasoning_content. A DeepSeek-family thinking model
// rejects such a turn; after a cross-provider switch every assistant turn is
// reasoning-less (a foreign provider produced it, or the strip zeroed it).
func hasReasoningLessAssistantTurn(messages []providers.Message) bool {
	for i := range messages {
		if messages[i].Role == "assistant" && messages[i].Reasoning == "" {
			return true
		}
	}
	return false
}

// truncateError clips long error strings to 200 chars so a peer's
// 9 KB HTML 500 page doesn't flood the SSE wire on EventProviderFallback.
// Same shape as the lazy-MCP resolver's summariseErr in v0.8.1.
func truncateError(err error) string {
	if err == nil {
		return ""
	}
	s := err.Error()
	const maxLen = 200
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen] + "…(truncated)"
}

// RunResult is the terminal state after a Run.
type RunResult struct {
	StopReason string
	FinalText  string // concatenated text from the last assistant turn
	Iterations int
	Usage      providers.Usage // sum across iterations
	// State is the final structured execution state Σ of an L2 stateful run (RFC
	// CR `context.mode: stateful`); nil for append/recap runs.
	State map[string]any
	// Structured is the final answer parsed as a JSON object when the run had an
	// output_format (RFC DI) and ended on an answer — completed, or rejected by
	// review; nil otherwise, or when the answer did not parse.
	Structured map[string]any
	// ProposedSchema is the LAST state_schema the model proposed during a stateful
	// run (RFC CR model-proposed→operator-adopted), when it differs from the run's
	// active schema. Inert — surfaced for an operator to review + adopt (by forking
	// the agent def's context.state_schema). nil when nothing was proposed.
	ProposedSchema map[string]any
}

// ErrTurnCancelled is the cancel cause the server fires on a run's armed per-turn
// token (RFC BH). The loop catches it — the RUN ctx is still alive — and parks
// the interactive run instead of terminating (a whole-run cancel cause, e.g.
// cancel.ErrCancelledByAPI, is NOT this and still terminates). Callers wrap it
// with an operator reason via TurnCancelCause; errors.Is still matches.
var ErrTurnCancelled = errors.New("turn cancelled by operator")

// turnCancel wraps ErrTurnCancelled with an operator reason. It Unwraps to the
// sentinel so errors.Is(cause, ErrTurnCancelled) holds; reasonFromCause pulls the
// reason back out for the EventTurnCancelled payload.
type turnCancel struct{ reason string }

func (t *turnCancel) Error() string { return ErrTurnCancelled.Error() + ": " + t.reason }
func (t *turnCancel) Unwrap() error { return ErrTurnCancelled }

// TurnCancelCause builds the cancel cause the server fires on the per-turn token.
// reason == "" returns the bare sentinel; a non-empty reason is carried through
// to EventTurnCancelled. It lives here (not in internal/turncancel) so the leaf
// registry stays free of the loop package — the server imports loop already.
func TurnCancelCause(reason string) error {
	if reason == "" {
		return ErrTurnCancelled
	}
	return &turnCancel{reason: reason}
}

// reasonFromCause returns the operator reason carried by a TurnCancelCause, or ""
// for the bare sentinel / any other error.
func reasonFromCause(cause error) string {
	var t *turnCancel
	if errors.As(cause, &t) {
		return t.reason
	}
	return ""
}

// grantsClosingTurn reports whether an iteration that just ran tools earns the
// closing turn: it was the last one the cap allows. Never for an
// iteration-unbounded run, whose cap is a runaway ceiling, not a budget.
func grantsClosingTurn(iter, iterCap int, unbounded bool) bool {
	return iter+1 == iterCap && !unbounded
}

// closingTurnMessage is what the model is told on its closing turn. Sent with
// that request only — it is never part of the run's history.
const closingTurnMessage = "You have used every iteration this run allows, and tools are now disabled. " +
	"Using the tool results above, give your final answer now."

// closingTurnRequest turns req into the closing turn's call: tools disabled
// and the model told why. "none" where the target enforces it, keeping the
// tool list — a provider may refuse a history of tool calls with no tools
// declared; otherwise the list is withheld, which every provider honours.
func closingTurnRequest(req *providers.Request, opts RunOptions) {
	req.ToolChoice = providers.ToolChoice{Mode: providers.ToolChoiceNone}
	if !providers.EnforcesToolChoice(opts.Provider, opts.Model, opts.Effort, req.ToolChoice) {
		req.Tools, req.ToolChoice = nil, providers.ToolChoice{}
	}
	req.Messages = append(req.Messages[:len(req.Messages):len(req.Messages)], providers.Message{
		Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: closingTurnMessage}},
	})
}

// What the loop answers a call with that it never ran.
const (
	notRunToolResultText    = "not run: the run has no iterations left"
	cancelledToolResultText = "cancelled by operator"
)

// encodableInput is a call's arguments as they can be stored and sent back to a
// provider: a call cut mid-arguments has raw JSON that does not parse, and one
// such value fails the encoding of the whole event or request it is in. The
// call to run keeps the original, so a tool refuses it rather than running
// with no arguments.
func encodableInput(raw json.RawMessage) json.RawMessage {
	if len(raw) > 0 && !json.Valid(raw) {
		return json.RawMessage("{}")
	}
	return raw
}

// answerCutTools answers the calls of a turn that ended without asking for them
// to be run, in the history and on the stream, so a replay of the stored
// events rebuilds the same history.
func (s *runState) answerCutTools(t turnOutput) {
	if len(t.pendingTools) == 0 {
		return
	}
	text := "not run: the answer was cut at the output limit"
	if t.iterStop != "max_tokens" {
		text = fmt.Sprintf("not run: the model's turn ended with stop reason %q", t.iterStop)
	}
	results := cancelledToolResults(t.pendingTools)
	for i, tu := range t.pendingTools {
		results[i].Text = text
		s.emit(providers.Event{
			Type:    providers.EventToolResult,
			ToolUse: &providers.ToolUse{ID: tu.ID, Name: tu.Name, Input: encodableInput(tu.Input)},
			Text:    text,
			IsError: true,
		})
	}
	s.messages = append(s.messages, providers.Message{Role: "user", Content: results})
}

// notRunToolResults answers tool calls the closing turn made anyway.
func notRunToolResults(pending []providers.ToolUse) []providers.ContentBlock {
	out := cancelledToolResults(pending)
	for i := range out {
		out[i].Text = notRunToolResultText
	}
	return out
}

// ToolInterrupter is implemented by a PauseGate whose runtime can stop the
// run's tool calls: a process shutting down cancels ToolInterrupt's context
// for a run that has not parked in time, because a run parks only at an
// iteration boundary and one inside a long tool call never reaches it. The
// interrupted call fails, its process group is killed (a Bash command's), and
// the run parks at the boundary after it. nil means none.
type ToolInterrupter interface {
	ToolInterrupt() context.Context
}

// errToolsInterrupted is the cause a tool call is cancelled with when its run's
// ToolInterrupt fires.
var errToolsInterrupted = errors.New("tool call interrupted: the runtime is shutting down")

// interruptedToolNote leads an interrupted call's error, in the text the model
// reads and the transcript keeps, so the resumed run knows the call was cut
// short by the shutdown — not by anything in it — and may not have finished.
const interruptedToolNote = "interrupted: the runtime shut down while this call was running, so it may not have finished. "

// interruptibleTools returns ctx made to end when the gate's ToolInterrupt
// does, and the func that detaches it. Checked before the watch is set up, so
// a run whose interrupt has already fired starts no tool at all.
func interruptibleTools(ctx context.Context, g PauseGate) (context.Context, func()) {
	ti, ok := g.(ToolInterrupter)
	if !ok {
		return ctx, func() {}
	}
	ic := ti.ToolInterrupt()
	if ic == nil {
		return ctx, func() {}
	}
	out, cancel := context.WithCancelCause(ctx)
	if ic.Err() != nil {
		cancel(errToolsInterrupted)
		return out, func() {}
	}
	stop := context.AfterFunc(ic, func() { cancel(errToolsInterrupted) })
	return out, func() {
		stop()
		cancel(nil)
	}
}

// markInterrupted leads a failed call's text with interruptedToolNote when the
// call was interrupted by a shutdown.
func markInterrupted(ctx context.Context, res tools.Result) tools.Result {
	if res.IsError && errors.Is(context.Cause(ctx), errToolsInterrupted) {
		res.Text = interruptedToolNote + res.Text
	}
	return res
}

// cancelledToolResults synthesizes an error-shaped tool_result for every pending
// tool_use a turn-cancelled turn started but never dispatched, so the next model
// call sees a well-formed assistant(tool_use)/user(tool_result) pairing — a
// dangling tool_use 400s Anthropic (RFC BH §9.1). Shape + IsError match how
// executePendingTools reports a ctx-cancelled tool, so a cancel mid-generation
// and a cancel mid-dispatch leave byte-comparable history.
func cancelledToolResults(pending []providers.ToolUse) []providers.ContentBlock {
	out := make([]providers.ContentBlock, len(pending))
	for i, tu := range pending {
		out[i] = providers.ContentBlock{
			Type:      "tool_result",
			ToolUseID: tu.ID,
			ToolName:  tu.Name,
			Text:      cancelledToolResultText,
			IsError:   true,
		}
	}
	return out
}

// finishTurnCancel completes an operator-cancelled turn: it emits the
// turn_cancelled marker, disarms the turn-cancel token (the run is no longer
// mid-turn, so a racing cancel 409s), and parks an interactive run at
// awaiting_input. It returns the updated messages, the refreshed footprint, and
// resumed=true when the operator's next message arrives (the caller continues the
// loop) or false to terminate — ctx cancelled during the park, or a
// non-interactive run (the handler 409s that case, so it is only a safety net:
// stopping a non-interactive run's only turn would terminate it).
func finishTurnCancel(ctx context.Context, opts *RunOptions, messages []providers.Message, sinceTurn, lastCtxTokens, preambleTokens int, reason string, emit func(providers.Event), disarm func()) ([]providers.Message, int, bool) {
	emit(providers.Event{Type: providers.EventTurnCancelled,
		TurnCancelled: &providers.TurnCancelledEventInfo{Reason: reason, SinceTurn: sinceTurn}})
	disarm()
	if opts.interactiveAtBoundary(ctx) && opts.SteerQueue != nil {
		opts.stoppedTurn = true
		defer func() { opts.stoppedTurn = false }()
		return parkForOperatorTurn(ctx, opts, messages, sinceTurn, lastCtxTokens, preambleTokens, emit, nil) // a cancelled turn has no answer to follow
	}
	if opts.AnswerAwaited && ctx.Err() == nil {
		// It was released between the stop and here. Ending would hand on a
		// cut answer as a finished one.
		m := resumeStoppedTurn()
		if opts.OnSteer != nil {
			opts.OnSteer(m)
		}
		return append(messages, providers.Message{Role: "user", Content: steerTurnContent(m)}), lastCtxTokens, true
	}
	return messages, lastCtxTokens, false
}

// Run drives the agent loop to completion.
// parkHeartbeatInterval is how often a parked interactive run pulses
// OnHeartbeat while idle, so the staleness sweeper doesn't reap it (the
// per-iteration heartbeat is suspended during the block). Matches the
// interruption tool's blocked-heartbeat cadence. A var (not const) so tests
// can lower it; not an operator knob.
// DefaultMaxIterations is the loop bound an agent gets when it names none.
//
// Exported because it is now reported to callers as the answer to "what will
// this run actually use", and a report that restated the number would be free to
// drift from the loop that enforces it. One constant, two readers.
const DefaultMaxIterations = 16

// ⚠️ A PACKAGE-LEVEL VAR THAT TESTS MUTATE. A test lowering it to keep itself
// fast is only safe while no OTHER goroutine is inside parkForInput, which
// reads it — and a test that starts an interactive run without AWAITING it
// leaves exactly such a goroutine behind. The race then surfaces in whichever
// innocent test runs next and writes the var, which is a long way from the test
// that actually leaked. Await your runs.
var parkHeartbeatInterval = 30 * time.Second

// HeartbeatInterval is how often a live run pulses its heartbeat. Work that
// holds a run row open outside the loop (a team walk waiting on its members)
// pulses at the same rate, so the stale-run sweeper judges both alike.
func HeartbeatInterval() time.Duration { return parkHeartbeatInterval }

// StopReasonIdleTimeout is the stop reason of an interactive run that waited
// parked for its operator longer than RunOptions.IdleTimeout. The run ended on
// the answer it had given; its session can be continued.
const StopReasonIdleTimeout = "idle_timeout"

// parkEnd is how a park's wait for input ended.
type parkEnd int

const (
	parkInput parkEnd = iota // a message arrived
	parkGone                 // ctx cancelled, or the queue closed
	parkIdle                 // the idle deadline passed with nothing waiting
	// A notify child ended and the wake gate allowed it (RFC IA).
	parkChildEnded
	// The park's suggestion call ended (RFC IS); the message's Text is the
	// suggestion, "" for none. Not input: the caller parks again.
	parkSuggestion
)

// childWatch is a park's watch on its run's background table for
// wake_on_child_end (RFC IA). A nil *childWatch watches nothing.
type childWatch struct {
	bg      *tools.Background
	allowed func(ctx context.Context, childRunIDs []string) error
}

// childWatchFor is the watch a park for the operator keeps, or nil: the
// option is read now, at the park, so a retune applies from the next one;
// without the server's gate the wake is off.
func (o *RunOptions) childWatchFor(ctx context.Context) *childWatch {
	if o.ChildWakeAllowed == nil {
		return nil
	}
	armed := o.WakeOnChildEnd
	if o.WakeOnChildEndNow != nil {
		armed = o.WakeOnChildEndNow(ctx)
	}
	if !armed {
		return nil
	}
	bg := tools.BackgroundOf(ctx)
	if bg == nil {
		return nil
	}
	return &childWatch{bg: bg, allowed: o.ChildWakeAllowed}
}

// changed is the table's change channel while the watch is on: nil (never
// ready) when there is no watch or a refusal turned it off until the
// operator's next turn.
func (cw *childWatch) changed(opts *RunOptions) <-chan struct{} {
	if cw == nil || opts.childWakeRefused {
		return nil
	}
	return cw.bg.Changed()
}

// wakes reports whether a child's end ends the park now: one qualifies and
// the gate allows the wake. A refusal is remembered (childWakeRefused) so the
// park stops asking until the operator's next turn.
func (cw *childWatch) wakes(ctx context.Context, opts *RunOptions) bool {
	if cw == nil || opts.childWakeRefused {
		return false
	}
	ids := cw.bg.WakeableEnded()
	if len(ids) == 0 {
		return false
	}
	if err := cw.allowed(ctx, ids); err != nil {
		opts.childWakeRefused = true
		slog.InfoContext(ctx, "loop: a child's end did not wake the parked run; its note waits for the operator's next turn",
			"child_run_ids", strings.Join(ids, ","), "err", err)
		return false
	}
	return true
}

// idleDeadlineFrom is when a park that began at since ends for want of input,
// and that time as awaiting_input announces it. Zero and "" when it never
// does; "" too for the operator's own IdleTimeout, which is not announced.
func (o *RunOptions) idleDeadlineFrom(ctx context.Context, since time.Time) (time.Time, string) {
	d := o.IdleTimeout
	if o.IdleTimeoutNow != nil {
		d = o.IdleTimeoutNow(ctx)
	}
	if d <= 0 {
		return time.Time{}, ""
	}
	due := since.Add(d)
	if o.IdleTimeoutNow == nil {
		return due, ""
	}
	return due, due.UTC().Format(time.RFC3339)
}

// abandonedAnswer is the error a run with a waiting reader (AnswerAwaited)
// ends with when it was cancelled while parked; nil for any other end.
func (o *RunOptions) abandonedAnswer() error {
	if !o.AnswerAwaited {
		return nil
	}
	return o.abandoned
}

// abandonPark records that a park ended with the run cancelled, or with its
// queue closed under it.
func (o *RunOptions) abandonPark(ctx context.Context) {
	if o.abandoned = ctx.Err(); o.abandoned == nil {
		o.abandoned = context.Canceled
	}
}

// inputParked tells OnInputPark that a park began; the returned func, that it
// ended.
func (o *RunOptions) inputParked() func() {
	if o.OnInputPark == nil {
		return func() {}
	}
	o.OnInputPark(true)
	return func() { o.OnInputPark(false) }
}

// resumeStoppedTurnText is the turn a run is given when its park after a
// stopped turn ends with no message (AnswerAwaited).
const resumeStoppedTurnText = "Your turn was stopped, and nobody sent a message. Go on with your task from where you stopped, and finish it."

// resumeStoppedTurn is that turn as a message, attributed to the runtime.
func resumeStoppedTurn() steer.Message {
	return steer.Message{Text: resumeStoppedTurnText, Source: "runtime", EnqueuedAt: time.Now()}
}

// endTurnOrIdle is the stop reason of a run that finishes on the turn it had
// already completed: end_turn, or idle_timeout when its park's idle deadline
// ended it.
func (o *RunOptions) endTurnOrIdle() string {
	if o.idledOut {
		return StopReasonIdleTimeout
	}
	return "end_turn"
}

// parkForInput blocks a persistent interactive run until an operator steering
// message arrives, ctx is cancelled or the idle deadline passes (never, when
// zero), ticking OnHeartbeat meanwhile so the idle run isn't reaped, and
// recording itself paused while a runtime pause is in effect (pp, owned by
// the caller so the record survives the caller's re-parks). A deadline that
// passes while paused waits for the lift: a paused runtime does not end runs.
//
// For a code agent the park is a wait: a person's answer does not spend its
// budget. It still counts against the run's lifetime, like every wait.
//
// since is when the park began (IdleExtend's idleSince): one value for every
// re-park of one wait, as deadline is.
//
// cw, when non-nil, also ends the park when a background child's end may wake
// the run (RFC IA): looked at before the wait, so a child that ended before
// the park wakes it at once, and at each change of the table. Not while the
// park is recorded paused: a child that ended then wakes the run at the lift.
//
// suggested, when non-nil, is the park's suggestion call's result (RFC IS):
// it ends the park with parkSuggestion so the caller emits it on the run's
// goroutine and parks again.
//
// The run's slot is lent for the park (lendSlot), but not while the park's
// suggestion call is out, which computes under it.
func parkForInput(ctx context.Context, opts *RunOptions, since, deadline time.Time, pp *parkPause, cw *childWatch, suggested <-chan string) (steer.Message, parkEnd) {
	defer providers.BeginWait(ctx)()
	t := time.NewTicker(parkHeartbeatInterval)
	defer t.Stop()
	var idle <-chan time.Time
	var timer *time.Timer
	if !deadline.IsZero() {
		timer = time.NewTimer(time.Until(deadline))
		defer timer.Stop()
		idle = timer.C
	}
	idleWhilePaused := false
	// The channel is taken before the table is read, so an end between the
	// two closes it rather than being missed.
	changed := cw.changed(opts)
	if !pp.recording() && cw.wakes(ctx, opts) {
		return steer.Message{}, parkChildEnded
	}
	if opts.childWakeRefused {
		changed = nil
	}
	lend := func() <-chan struct{} {
		if suggested != nil {
			return nil // the caller parks again once the call has ended
		}
		return lendSlotToPark(ctx, opts)
	}
	lendRetry := lend()
	for {
		select {
		case <-lendRetry:
			// The same change may wake the run: then it needs its slot.
			if !pp.recording() && cw.wakes(ctx, opts) {
				return steer.Message{}, parkChildEnded
			}
			lendRetry = lend()
		case m, ok := <-opts.SteerQueue:
			if !ok {
				return steer.Message{}, parkGone
			}
			return m, parkInput
		case text := <-suggested:
			return steer.Message{Text: text}, parkSuggestion
		case <-changed:
			changed = cw.changed(opts)
			if !pp.recording() && cw.wakes(ctx, opts) {
				return steer.Message{}, parkChildEnded
			}
			if opts.childWakeRefused {
				changed = nil
			}
		case <-t.C:
			if opts.OnHeartbeat != nil {
				opts.OnHeartbeat()
			}
			lendRetry = lend() // what kept the slot in use may have ended
		case <-pp.declared():
			pp.onDeclared()
		case <-pp.lifted():
			pp.onLifted()
			if idleWhilePaused {
				if !extendIdle(ctx, opts, since, timer) {
					return endIdlePark(opts)
				}
				idleWhilePaused = false
			}
			changed = cw.changed(opts)
			if cw.wakes(ctx, opts) {
				return steer.Message{}, parkChildEnded
			}
			if opts.childWakeRefused {
				changed = nil
			}
		case <-idle:
			if pp.recording() {
				idleWhilePaused = true
				continue
			}
			if extendIdle(ctx, opts, since, timer) {
				continue
			}
			return endIdlePark(opts)
		case <-ctx.Done():
			return steer.Message{}, parkGone
		}
	}
}

// extendIdle asks RunOptions.IdleExtend, at a passed idle deadline, whether
// the wait goes on; when it does, timer (fired, so drained) is set to the
// new end and true is returned.
func extendIdle(ctx context.Context, opts *RunOptions, since time.Time, timer *time.Timer) bool {
	if opts.IdleExtend == nil || timer == nil {
		return false
	}
	until := time.Until(opts.IdleExtend(ctx, since))
	if until <= 0 {
		return false
	}
	timer.Reset(until)
	return true
}

// endIdlePark ends a park whose idle deadline passed, unless a message raced
// the deadline in. The queue is closed only when nothing is waiting in it,
// atomically with a push (CloseSteerIfEmpty), so a message sent before the
// close is taken and the run goes on, and one sent after it is refused as to
// a run that has ended: never acknowledged and then dropped. Without
// CloseSteerIfEmpty the queue stays open until the run deregisters, as for a
// run that finishes.
//
// A release waiting in the queue asks for the end this already is. A run that
// must not end on a stopped turn (AnswerAwaited) gets the message telling
// it to go on, and its queue stays open.
func endIdlePark(opts *RunOptions) (steer.Message, parkEnd) {
	for {
		select {
		case m, ok := <-opts.SteerQueue:
			if !ok {
				return steer.Message{}, parkGone
			}
			if m.Kind == steer.KindRelease {
				continue
			}
			return m, parkInput
		default:
		}
		if opts.stoppedTurn && opts.AnswerAwaited {
			return resumeStoppedTurn(), parkInput
		}
		if opts.CloseSteerIfEmpty == nil || opts.CloseSteerIfEmpty() {
			return steer.Message{}, parkIdle
		}
	}
}

// parkForChildren holds a run that ended its turn while background children
// it started are still running, until every one of them has ended — then
// returns the note that wakes it, naming how each ended, and the children it
// names. false = the run was cancelled while it waited.
//
// It blocks on the table's change channel: no model call is held, no
// iteration spent, nothing polls. Like the other parks it is a clean boundary,
// so a runtime pause records the run as paused while it waits, and for a code
// agent it is a wait — its budget does not run.
func parkForChildren(ctx context.Context, opts *RunOptions, bg *tools.Background, sinceTurn int, emit func(providers.Event)) (string, []string, bool) {
	waiting, changed := bg.Outstanding()
	ids := make([]string, len(waiting))
	for i, c := range waiting {
		ids[i] = c.RunID
	}
	// A resumed run whose children all ended while it was paused has nothing to
	// wait for: it is woken at once, and announcing a wait would be untrue.
	if len(ids) > 0 {
		emit(providers.Event{Type: providers.EventAwaitingChildren,
			AwaitingChildren: &providers.AwaitingChildrenEventInfo{ChildRunIDs: ids, SinceTurn: sinceTurn}})
	}
	defer providers.BeginWait(ctx)()
	pp := newParkPause(ctx, opts.PauseGate)
	defer pp.done()
	for len(waiting) > 0 {
		select {
		case <-changed:
		case <-pp.declared():
			pp.onDeclared()
		case <-pp.lifted():
			pp.onLifted()
		case <-ctx.Done():
			return "", nil, false
		}
		waiting, changed = bg.Outstanding()
	}
	note, noted := bg.WakeNote(ids)
	return note, noted, true
}

// appendChildrenNote adds a runtime note about background children as a user
// turn, and records it with the children it names.
// wake marks a note that ended a park for the operator (RFC IA).
func appendChildrenNote(messages []providers.Message, note string, noted []string, wake bool, emit func(providers.Event)) []providers.Message {
	emit(providers.Event{Type: providers.EventChildrenNote, ChildrenNote: &providers.ChildrenNoteEventInfo{Text: note, ChildRunIDs: noted, Wake: wake}})
	return append(messages, providers.Message{
		Role:    "user",
		Content: []providers.ContentBlock{{Type: "text", Text: note}},
	})
}

// cancelUnreadChildren cancels the background children still running when
// the run has no iteration left in which to read them, and names them in an
// error event: a parent never ends leaving children behind, nor ends them
// without saying so.
func cancelUnreadChildren(bg *tools.Background, emit func(providers.Event)) {
	waiting, _ := bg.Outstanding()
	if len(waiting) == 0 {
		return
	}
	bg.Close(runcancel.CauseWithReason("its parent run had no iteration left to read its result"))
	emit(providers.Event{Type: providers.EventError, Error: "the run ended its last iteration with background children still running; they were cancelled: " + childIDs(waiting)})
}

// childIDs lists children as "r_1 (agent), r_2 (agent)".
func childIDs(cs []tools.ChildView) string {
	parts := make([]string, len(cs))
	for i, c := range cs {
		parts[i] = c.RunID + " (" + c.Agent + ")"
	}
	return strings.Join(parts, ", ")
}

// parkForOperatorTurn parks a persistent interactive run at awaiting_input until
// the operator's next real message. It emits EventAwaitingInput, then blocks on
// the steer queue, handling a steer.KindCompact control inline (replace history
// with the summary pair + re-park; compaction is not itself new input) exactly
// like the terminal park it was extracted from. Returns the updated messages,
// the refreshed context footprint (changed only when a compaction ran), and
// whether a real operator turn arrived — false ⇒ ctx cancelled / queue closed /
// the idle deadline passed (opts.idledOut set) / the run was released (a
// steer.KindRelease, once it no longer parks) ⇒ the caller terminates the run.
//
// suggest, when non-nil, starts the park's suggested-next-message call (RFC
// IS) right after awaiting_input. Its result is emitted here, on the run's
// goroutine; the call is stopped and waited for before anything else the
// park does emits, and on every way out, so it never outlives the park. A
// compaction stops it for good: the conversation it predicted from is gone.
func parkForOperatorTurn(ctx context.Context, opts *RunOptions, messages []providers.Message, sinceTurn, lastCtxTokens, preambleTokens int, emit func(providers.Event),
	suggest func(ctx context.Context, pauseCh <-chan struct{}) *suggestCall) ([]providers.Message, int, bool) {
	defer opts.inputParked()()
	// One deadline for every park since the operator's last turn: a
	// compaction re-parks below and a channel wake parks again after its
	// turn, and neither is the operator's turn.
	if opts.idleSince.IsZero() {
		opts.idleSince = time.Now()
	}
	since := opts.idleSince
	deadline, expiresAt := opts.idleDeadlineFrom(ctx, since)
	emit(providers.Event{Type: providers.EventAwaitingInput,
		AwaitingInput: &providers.AwaitingInputEventInfo{SinceTurn: sinceTurn, ExpiresAt: expiresAt}})
	pp := newParkPause(ctx, opts.PauseGate)
	defer pp.done()
	var sc *suggestCall
	if suggest != nil {
		sc = suggest(ctx, pp.declared())
	}
	// Deferred after pp.done, so it runs first: the call ends before the
	// park's pause record is released.
	defer func() { sc.stop() }()
	// stopSuggestion ends the call before the park emits or returns: a
	// suggestion must never follow what the park does next.
	stopSuggestion := func() {
		sc.stop()
		sc = nil
	}
	shown := "" // the suggestion this park showed, for the throttle
	cw := opts.childWatchFor(ctx)
	released := false
	for {
		var m steer.Message
		var end parkEnd
		if released {
			m, end = endIdlePark(opts)
		} else {
			m, end = parkForInput(ctx, opts, since, deadline, pp, cw, sc.results())
		}
		if end != parkSuggestion && end != parkInput {
			stopSuggestion() // parkGone, parkIdle, parkChildEnded: the park ends
		}
		switch end {
		case parkSuggestion:
			sc = nil // it has ended: the result was its last act
			if m.Text != "" {
				shown = m.Text
				emit(providers.Event{Type: providers.EventPromptSuggestion,
					PromptSuggestion: &providers.PromptSuggestionEventInfo{Text: m.Text, SinceTurn: sinceTurn}})
			}
			continue
		case parkGone:
			opts.abandonPark(ctx)
			return messages, lastCtxTokens, false // ctx cancelled (or queue closed) → terminate
		case parkIdle:
			opts.idledOut = !released
			return messages, lastCtxTokens, false // no operator turn in time → end on this answer
		case parkChildEnded:
			// RFC IA: the note the next iteration would have taken, taken now
			// and marked as the wake. Not an operator turn: OnSteer is not
			// told, so the idle window and the wake ceiling go on counting.
			note, noted := cw.bg.TakeNotes()
			if note == "" {
				// Not reachable while WakeableEnded and TakeNotes share their
				// predicate; if they ever part, stop watching until the
				// operator's turn rather than wake again at once, forever.
				opts.childWakeRefused = true
				continue
			}
			messages = appendChildrenNote(messages, note, noted, true, emit)
			// As a channel wake does: what waited in the run's channels
			// rides this turn, and it runs on the routing in force now.
			messages = opts.appendChannelBacklog(ctx, messages)
			reResolveForOperatorTurn(ctx, opts, emit)
			reReadShapeForOperatorTurn(ctx, opts)
			return messages, lastCtxTokens, true
		}
		if m.Kind == steer.KindCompact {
			stopSuggestion() // and not restarted: it predicted from the old history
			messages = applyCompactSummary(messages, m.Text, m.KeepN, m.KeepFirst, emit)
			// Refresh the footprint so the next operator turn's op=self reports the
			// compacted size, not the stale pre-compaction value. Without this a
			// parked run that compacted kept reporting its old ~full context
			// (used_tokens / used_pct) until the next real turn's usage landed.
			lastCtxTokens = estimatePromptTokens(preambleTokens, messages)
			continue // re-park: wait for the operator's actual next turn
		}
		if m.Kind == steer.KindRelease {
			// Ignored when the run was made interactive again meanwhile.
			released = !opts.interactiveAtBoundary(ctx)
			continue
		}
		if m.IsVerdict() {
			continue // this run is waiting for work, not held for a verdict
		}
		if m.IsChannel() {
			// Only a channel listened to with wake ends a park. A delivery from
			// another one stays in the channel and comes with the next turn.
			if m.Channel == nil || !m.Channel.Wake {
				m.SettleChannel(false)
				continue
			}
			stopSuggestion()
			var took bool
			if messages, took = opts.takeChannel(messages, m); !took {
				continue
			}
		} else {
			stopSuggestion()
			messages = append(messages, providers.Message{
				Role:    "user",
				Content: steerTurnContent(m), // an operator's turn: dialogue, like the prompt
			})
			if opts.suggest != nil {
				opts.suggest.onOperatorTurn(m, shown)
			}
			if opts.OnSteer != nil {
				opts.OnSteer(m)
			}
		}
		messages = opts.appendChannelBacklog(ctx, messages)
		// RFC DC P3: a real operator turn is the ONE moment a parked run's
		// routing may have been retuned while it waited. Done here rather than
		// at each of the three park call sites so there is one place it can be
		// forgotten from, and none where it can disagree.
		reResolveForOperatorTurn(ctx, opts, emit)
		reReadShapeForOperatorTurn(ctx, opts)
		return messages, lastCtxTokens, true
	}
}

// reResolveForOperatorTurn swaps the run's live provider/model/effort when the
// operator retuned it while it was parked.
//
// It mutates opts through the same seam tryProviderFallback uses — that path
// already replaces these three mid-run, so a retune reaches an existing
// mutation point from an operator trigger instead of a failure.
//
// Silent on no-op, loud on change: an unchanged run is byte-identical to before
// this existed, and a changed one says so on the transcript, because a model
// that swaps mid-conversation with no trace makes the transcript a misleading
// record of what produced what.
func reResolveForOperatorTurn(ctx context.Context, opts *RunOptions, emit func(providers.Event)) {
	if opts.ReResolveOnOperatorTurn == nil {
		return
	}
	provider, model, effort, changed, err := opts.ReResolveOnOperatorTurn(ctx)
	if err != nil {
		// Continue on the settings we have. A run that cannot re-read its own
		// configuration should not stop mid-conversation over it.
		slog.WarnContext(ctx, "loop: could not re-resolve routing for the operator's turn", "err", err)
		return
	}
	if !changed || provider == nil {
		return
	}
	from := ""
	if opts.Provider != nil {
		from = opts.Provider.ID() + "/" + opts.Model
	}
	to := provider.ID() + "/" + model
	opts.Provider, opts.Model, opts.Effort = provider, model, effort

	// EventOverride, NOT EventProviderFallback. A fallback means the runtime
	// moved the run because something failed; this means a person chose to. A
	// reader who cannot tell them apart will read a deliberate retune as an
	// outage — and the two want opposite responses.
	emit(providers.Event{
		Type: providers.EventOverride,
		Text: "routing changed by operator: " + from + " → " + to,
		Override: &providers.OverrideInfo{
			Source:    "operator",
			FromModel: from,
			ToModel:   to,
			// Routing is what THIS event reports — the server emits a separate
			// one at retune time listing the keys the request set. See
			// OverrideInfo.Fields.
			Fields: []string{"model"},
		},
	})
}

// RetunedShape is ReReadShapeOnOperatorTurn's answer. A field is adopted only
// when its Changed bit is set, so an unchanged tool_choice keeps its progress.
type RetunedShape struct {
	ToolChoice          *config.ToolChoice
	ToolChoiceChanged   bool
	OutputFormat        *config.OutputFormat
	OutputFormatChanged bool
}

// reReadShapeForOperatorTurn adopts a retuned tool_choice / output_format when
// a parked run takes its operator's next turn. It replaces the options the
// per-call policies are built from; Run rebuilds a policy when its source
// changes, so the swap reaches the very next model call.
//
// It emits NO override event, unlike the routing hook. A pair-less override
// event already means "an operator asked for these fields" (see OverrideInfo),
// and the server wrote that one when the retune was made; a second one here
// would read as a second request. Nothing is re-resolved, so there is no
// from/to the transcript does not already have.
func reReadShapeForOperatorTurn(ctx context.Context, opts *RunOptions) {
	if opts.ReReadShapeOnOperatorTurn == nil {
		return
	}
	shape, err := opts.ReReadShapeOnOperatorTurn(ctx)
	if err != nil {
		slog.WarnContext(ctx, "loop: could not re-read tool_choice/output_format for the operator's turn", "err", err)
		return
	}
	if shape.ToolChoiceChanged {
		opts.ToolChoice = shape.ToolChoice
	}
	if shape.OutputFormatChanged {
		opts.OutputFormat = shape.OutputFormat
	}
}

// CompactionMessages builds the replacement conversation for a compaction: an
// optional pinned task (kept verbatim), the summary of the middle span, and the
// kept recent tail. Shape: [user(<pinned?> + <summary>), assistant(ack)] ++ keptTail.
// It always starts on a user turn; keptTail must be snapped to a clean user-turn
// boundary (compactionSplit) so the whole sequence alternates and never orphans a
// tool_use/tool_result. The system prompt is separate (re-derived) and untouched.
func CompactionMessages(pinnedTask, summary string, keptTail []providers.Message) []providers.Message {
	var b strings.Builder
	if strings.TrimSpace(pinnedTask) != "" {
		b.WriteString("[Original task — preserved verbatim:]\n")
		b.WriteString(pinnedTask)
		b.WriteString("\n\n")
	}
	b.WriteString("[Conversation so far, compacted to a summary — treat it as established context for everything before this point:]\n\n")
	b.WriteString(summary)
	out := []providers.Message{
		{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: b.String()}}},
		{Role: "assistant", Content: []providers.ContentBlock{{Type: "text",
			Text: compactionAckText}}},
	}
	return append(out, keptTail...)
}

// compactionAckText is the assistant turn CompactionMessages writes after the
// summary, recapNotePrefix opens the one RecapMessages writes, and
// compactionContinueText is the user turn EndOnUserTurn appends when either
// would otherwise end the history.
const (
	compactionAckText      = "Understood — I'll continue from the summary above."
	recapNotePrefix        = "[Progress recap — what I have done and concluded so far; established context for everything before the recent steps below:]"
	compactionContinueText = "Continue the task from where the summary above leaves off."
)

// EndOnUserTurn makes a compacted history end the way the history it replaces
// ended: on a user turn, when a model call is about to follow.
//
// A compaction or recap in the middle of a turn runs after the tool results
// were appended and before the next call, so the history ends on a user turn.
// When the whole span after the task is summarised (a long single turn has no
// fresh user turn to cut at, so nothing is kept), the replacement is the
// summary and the acknowledgement alone and ends on an ASSISTANT turn. The next
// request then asks the model to continue its own message: DeepSeek's thinking
// models answer 400 "reasoning_content in the thinking mode must be passed
// back" (the acknowledgement was never produced by a model and has none), and
// other providers treat a trailing assistant turn as a prefill.
//
// It appends a short user turn in that case and only that case. A compaction
// of a PARKED run replaces a history that ended on the assistant's answer; its
// replacement may end on the acknowledgement, because the operator's next
// message is the user turn. before is the history being replaced.
func EndOnUserTurn(compacted, before []providers.Message) []providers.Message {
	if len(before) == 0 || len(compacted) == 0 {
		return compacted
	}
	if before[len(before)-1].Role != "user" || compacted[len(compacted)-1].Role != "assistant" {
		return compacted
	}
	return append(compacted, providers.Message{Role: "user",
		Content: []providers.ContentBlock{{Type: "text", Text: compactionContinueText}}})
}

// isFreshUserTurn reports whether m is a user message that STARTS a turn (a real
// input), not a tool_result-carrying user turn. Cutting a kept tail to start here
// never orphans a preceding assistant(tool_use) — its tool_result stays in the
// summarized span.
func isFreshUserTurn(m providers.Message) bool {
	if m.Role != "user" {
		return false
	}
	return len(m.Content) == 0 || m.Content[0].Type != "tool_result"
}

// compactionSplit decides what to summarize vs keep: summarize msgs[firstIdx:cut],
// keep msgs[cut:]. firstIdx is 1 when keepFirst pins a leading user turn. cut snaps
// to a clean user-turn boundary that keeps AT LEAST keepLastN messages (snapping
// back to a boundary keeps a few more rather than splitting a tool cycle);
// keepLastN<=0 keeps none (cut=len). ok=false when nothing is worth summarizing.
func CompactionSplit(msgs []providers.Message, keepLastN int, keepFirst bool) (firstIdx, cut int, ok bool) {
	n := len(msgs)
	firstIdx = 0
	if keepFirst && n > 0 && isFreshUserTurn(msgs[0]) {
		firstIdx = 1
	}
	if keepLastN <= 0 {
		cut = n
	} else {
		target := n - keepLastN
		if target <= firstIdx {
			return firstIdx, firstIdx, false // keep-N spans the whole tail → nothing to summarize
		}
		cut = -1
		for i := target; i > firstIdx; i-- {
			if isFreshUserTurn(msgs[i]) {
				cut = i
				break
			}
		}
		if cut < 0 {
			cut = n // no clean boundary in range → summarize everything after firstIdx
		}
	}
	return firstIdx, cut, cut > firstIdx
}

// compactionKeptTailBudgetPct caps the kept-verbatim tail at this percent of the
// provider's reported context window. Without it a compaction can "succeed" yet
// still overflow: keep_last_n snaps to a huge tool-result tail whose size alone
// approaches (or exceeds) the window, so the next request overflows anyway — a
// slow local model timed out prefilling a post-compaction context that was
// STILL over its 131k window. Estimate-based (chars/4, which overcounts dense
// JSON/code), so it errs toward keeping LESS — the safe direction for a slow
// local model's prefill cost. The other ~half of the window is left for the
// summary, the next turn, and the model's response.
const compactionKeptTailBudgetPct = 50

// capKeptTailToWindow advances `cut` forward — dropping the OLDEST kept-verbatim
// turns into the summarized span, snapping to fresh-user-turn boundaries — until
// the kept tail (msgs[cut:]) fits within budget estimated tokens. budget<=0
// (window unknown, e.g. a provider that doesn't report one) → no cap. Never
// splits a turn or truncates content: if the tail collapses to a single
// over-budget turn (one giant tool_result) it stays, since dropping it would
// lose the agent's most recent context entirely — better over-budget-by-one-turn
// than empty. Returns the (possibly larger) cut; cut only ever increases, so the
// summarized span [firstIdx:cut] stays non-empty.
// splitOrCutToWindow is CompactionSplit with one override: when keep_last_n
// pins the whole conversation AND the pinned tail alone will not fit the
// window, the WINDOW WINS and the tail is cut to fit.
//
// ⚠️ THIS CLOSES A DELIBERATE DEFERRAL, and the backstop is what forced it. The
// declined-split early return never reached capKeptTailToWindow, so a run whose
// kept tail alone exceeded the window had no escape at all — keep_last_n could
// veto every distillation path and the run climbed to the provider's limit.
//
// A backstop that keep_last_n can veto is not a backstop. So the precedence is
// now explicit: keep_last_n is a PREFERENCE about how much to keep verbatim,
// and the window is a HARD LIMIT. A preference does not override a limit.
//
// It only overrides when the tail genuinely does not fit. A short conversation
// that keep_last_n spans is still declined — there is nothing to reclaim there,
// and cutting it would discard context for no gain.
func splitOrCutToWindow(msgs []providers.Message, keepLastN int, keepFirst bool, budget int) (firstIdx, cut int, ok bool) {
	firstIdx, cut, ok = CompactionSplit(msgs, keepLastN, keepFirst)
	if ok || budget <= 0 {
		return firstIdx, cut, ok
	}
	// The split declined: keep_last_n pins everything from firstIdx on. If that
	// fits the window there is nothing wrong — decline stands.
	if estimateMessageTokens(msgs[firstIdx:]) <= budget {
		return firstIdx, cut, false
	}
	// It does not fit. Cut forward until it does; if that leaves anything to
	// summarize, the distillation proceeds after all.
	forced := capKeptTailToWindow(msgs, firstIdx, budget)
	if forced <= firstIdx {
		return firstIdx, cut, false // irreducible — genuinely nothing to do
	}
	return firstIdx, forced, true
}

func capKeptTailToWindow(msgs []providers.Message, cut, budget int) int {
	if budget <= 0 {
		return cut
	}
	for cut < len(msgs) && estimateMessageTokens(msgs[cut:]) > budget {
		next := -1
		for i := cut + 1; i < len(msgs); i++ {
			if isFreshUserTurn(msgs[i]) {
				next = i
				break
			}
		}
		if next < 0 {
			break // remaining tail is one irreducible chunk — keep it rather than empty
		}
		cut = next
	}
	return cut
}

// messageText concatenates a message's text blocks (used to pin the task verbatim).
func messageText(m providers.Message) string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// estimateMessageTokens is a cheap chars/4 heuristic over message text + tool I/O
// — for the operator-facing before/after readout, not for billing.
// effectiveWindow resolves the context-window ceiling the distillation gate
// measures against, from whatever is known at the call site.
//
// EXTRACTED rather than duplicated. The seed at run start and the per-turn
// update need the identical answer, and the one thing that must not happen is
// the two disagreeing about how full the window is — a gate that fires on one
// formula and a gauge that reports another is a worse diagnostic than neither.
//
// `reported` is a per-CALL window when a driver supplies one (Ollama reads the
// model's actually-loaded context from /api/ps), 0 before any call has
// returned. The static capability is the fallback, and a per-agent budget can
// only LOWER the result — never enlarge a fixed cloud window.
func effectiveWindow(reported int, opts RunOptions) int {
	w := reported
	if w == 0 {
		w = opts.Provider.Capabilities().MaxContextTokens
	}
	if opts.MaxContextTokens > 0 && (w == 0 || opts.MaxContextTokens < w) {
		w = opts.MaxContextTokens
	}
	return w
}

// StartWindow is the context window a run starts with: effectiveWindow before
// any call has reported a per-call window. Exported so a catalog that reports
// the window an agent's runs would get reads the loop's own rule instead of
// keeping a copy of it.
func StartWindow(p providers.Provider, maxContextTokens int) int {
	return effectiveWindow(0, RunOptions{Provider: p, MaxContextTokens: maxContextTokens})
}

// estimatePreambleTokens estimates the part of a request that is NOT the
// conversation: the system prompt and the tool catalogue.
//
// ⚠️ THIS IS THE HALF THE FOOTPRINT USED TO OMIT, and omitting it is not a
// rounding error — it decides the outcome. A chat/local agent on a 2048-token
// window measured 2 tokens of conversation against a real request of 3340: the
// gate stayed shut while the run sent 163% of its window, because the estimate
// counted three lines of chat and the preamble it ignored was the whole prompt.
//
// The worse the ratio of preamble to conversation, the further wrong it is —
// so a small window with a large system prompt and a wide tool catalogue, which
// is exactly the local-inference shape, is where it fails hardest.
func estimatePreambleTokens(system []providers.ContentBlock, toolSpecs []providers.ToolSpec) int {
	chars := 0
	for _, c := range system {
		chars += len(c.Text)
	}
	for _, ts := range toolSpecs {
		// Name + description + schema all ride the wire and all get billed.
		chars += len(ts.Name) + len(ts.Description) + len(ts.InputSchema)
	}
	return chars / 4
}

// estimatePromptTokens estimates what the provider will bill for the NEXT
// request: preamble + conversation.
//
// It exists so the seed and the post-distillation refreshes measure the same
// quantity the per-turn update does (InputTokens + cache, which the provider
// counts over the whole request). A gate driven by one number while the gauge
// reports another is a worse diagnostic than neither — the mistake this
// function's absence made, one field away from the window formula that was
// extracted to prevent exactly it.
func estimatePromptTokens(preambleTokens int, msgs []providers.Message) int {
	return preambleTokens + estimateMessageTokens(msgs)
}

func estimateMessageTokens(msgs []providers.Message) int {
	chars := 0
	for _, m := range msgs {
		for _, c := range m.Content {
			chars += len(c.Text) + len(c.ToolInput)
		}
	}
	return chars / 4
}

// compactionPrompt builds the summarization system prompt for a target percentage
// (10..50). Shared by the loop (auto/self) and the server (manual) via Summarize.
func compactionPrompt(targetPct int) string {
	if targetPct < 10 || targetPct > 50 {
		targetPct = config.CompactionDefaultTargetPct
	}
	return fmt.Sprintf("You are compacting a conversation to free up the model's context window. "+
		"Produce a single concise summary — aim for roughly %d%% of the original length — that "+
		"preserves the user's goals and constraints, decisions made, facts and values established, "+
		"tool results that still matter, and any open threads or next steps. Write it as durable "+
		"context the assistant can rely on to continue. Output ONLY the summary prose — no preamble.", targetPct)
}

// RecapMaxChars bounds the History op=recap summary. A recap is a chat-list
// subtitle a human skims — a couple of lines beside the chat's title — so the
// length has to be a property of the TEXT, not something each surface clips off
// whatever came back.
const RecapMaxChars = 256

// recapMaxTokens caps the recap call so a model that ignores the length
// instruction still can't bill (or return) a paragraph. Generous next to
// RecapMaxChars (~64 tokens at 4 chars/token) so a compliant model finishes its
// sentence well inside the cap rather than being cut off mid-word.
//
// ⚠️ RAISED TO distillMinOutputTokens IN PRACTICE, and the trade is deliberate.
// 160 tokens is a tight cost guard against a verbose model and a guaranteed
// EMPTY RESULT against a reasoning one, which spends the whole cap thinking
// before it writes — the History recap would then be blank on exactly the local
// models it is cheapest to run. A looser cap costs tokens only when a model
// ignores the instruction; the tight one costs the feature.
const recapMaxTokens = 160

// recapPrompt is the op=recap counterpart to compactionPrompt. A recap is NOT a
// compaction: nothing is being freed and no assistant has to resume from it, so
// compactionPrompt's "roughly N% of the original length" — which on a long chat
// means several paragraphs of durable context — is the wrong target entirely.
// Ask for the two-sentence gist a human reads in a list.
func recapPrompt() string {
	return fmt.Sprintf("Summarize this conversation in at most two sentences, under %d characters, "+
		"to label it in a list of chats: what the user is working on and where it stands. "+
		"Write plain prose — no preamble, no bullet points, no markdown, no heading. "+
		"Output ONLY the summary.", RecapMaxChars)
}

// Summarize makes ONE provider call to compact msgs into a summary string.
// Shared by the loop (auto + self-compact) and the server (manual + terminal
// compaction). model may be a cheaper same-provider model.
func Summarize(ctx context.Context, provider providers.Provider, model string, msgs []providers.Message, targetPct int) (string, error) {
	ctx = providers.WithCallPurpose(ctx, PurposeCompaction)
	return summarizeWith(ctx, provider, model, msgs, compactionPrompt(targetPct), "Conversation to compact:", 0)
}

// The purposes a summary call is charged under on the usage ledger: a
// compaction summary, and a recap (a chat's short summary or a run's
// reasoning recap). They are the ledger's own values; this package does not
// import the store, so a server test holds them to its list.
const (
	PurposeCompaction = "compaction"
	PurposeRecap      = "recap"
	// PurposeSuggest is the suggested-next-message call (RFC IS).
	PurposeSuggest = "suggest"
)

// Recap makes ONE provider call to produce the SHORT chat summary behind History
// op=recap, which the server persists to sessions.summary for the chat list.
// Same mechanics as Summarize, different prompt and a token cap — see
// recapPrompt for why a recap can't just reuse the compaction summary.
func Recap(ctx context.Context, provider providers.Provider, model string, msgs []providers.Message) (string, error) {
	ctx = providers.WithCallPurpose(ctx, PurposeRecap)
	return summarizeWith(ctx, provider, model, msgs, recapPrompt(), "Conversation to summarize:", recapMaxTokens)
}

// summarizeWith is the shared body of Summarize and Recap. The conversation is
// flattened into a single user message (role-tagged) so the call is valid
// regardless of how msgs alternates, and the model clearly sees "summarize
// this". NO tools are offered → the summary call cannot re-enter the tool /
// compaction machinery. maxTokens 0 leaves the provider default.
// distillMinOutputTokens is the FLOOR on what a summarizer may spend, as
// distinct from how long a summary is asked for.
//
// ⚠️ THE TWO WERE THE SAME NUMBER, and on a thinking model that is fatal.
// recap_max_chars asks the PROMPT for a length; MaxTokens caps what the model
// may EMIT — and a reasoning model spends that cap thinking before it writes
// anything. At the 512-char default the cap was 192 tokens, so qwen3.6 reasoned
// past it and returned no text at all: a silent empty_summary on every attempt,
// reported to the operator as "raise recap_max_chars", which is advice to
// lengthen the summary in order to fix a budget.
//
// A floor costs nothing when the model complies — a compliant summarizer stops
// when it is done, it does not fill the cap — and it is the difference between
// a distiller that works on a local reasoning model and one that never can.
const distillMinOutputTokens = 1024

// summarizeEffort is what a distillation call asks for, and it asks for as
// little reasoning as the provider will give it.
//
// A recap is mechanical: fold a span of transcript into a shorter note. There
// is no reasoning worth paying for, and on a small budget the reasoning is
// exactly what crowds out the answer. Anthropic maps low to NO thinking block,
// Ollama to think:false — the two providers where an unset hint means "use the
// model's own default", which for qwen3/deepseek-r1 is to think.
const summarizeEffort = "low"

func summarizeWith(ctx context.Context, provider providers.Provider, model string, msgs []providers.Message, system, lead string, maxTokens int) (string, error) {
	var convo strings.Builder
	for _, m := range msgs {
		for _, c := range m.Content {
			switch c.Type {
			case "text":
				if c.Text != "" {
					fmt.Fprintf(&convo, "%s: %s\n\n", m.Role, c.Text)
				}
			case "tool_use":
				fmt.Fprintf(&convo, "%s [tool_use %s]: %s\n\n", m.Role, c.ToolName, string(c.ToolInput))
			case "tool_result":
				// The summarizer is a model too: stored or fetched content
				// reaches it fenced, as it reached the run.
				text := c.Text
				if c.Untrusted != "" && !c.IsError {
					text = FencedToolResult(c.Untrusted, text)
				}
				fmt.Fprintf(&convo, "%s [tool_result]: %s\n\n", m.Role, text)
			}
		}
	}
	if maxTokens > 0 && maxTokens < distillMinOutputTokens {
		maxTokens = distillMinOutputTokens
	}
	req := providers.Request{
		Model:     model,
		System:    []providers.ContentBlock{{Type: "text", Text: system}},
		MaxTokens: maxTokens,
		Effort:    summarizeEffort,
		Messages: []providers.Message{{
			Role:    "user",
			Content: []providers.ContentBlock{{Type: "text", Text: lead + "\n\n" + convo.String()}},
		}},
	}
	out, err := runSummarizeCall(ctx, provider, req)
	if err == nil || ctx.Err() != nil {
		return out, err
	}
	// ⚠️ THE EFFORT HINT IS THE MOST LIKELY THING TO HAVE BROKEN THIS CALL, and
	// it is the one part of the request the caller never asked for. The OpenAI
	// driver passes Effort straight through as reasoning_effort, which a
	// non-reasoning model rejects, and Ollama refuses `think` on a model that
	// cannot reason — so a hint added for the thinking case can break the
	// providers that never needed it.
	//
	// Rather than guess per model which providers tolerate it, drop it and try
	// once more. Strictly better than the behaviour it replaces: before this,
	// any error here was simply a decline, so a second plain attempt can only
	// turn a decline into a summary.
	plain := req
	plain.Effort = ""
	if retried, rerr := runSummarizeCall(ctx, provider, plain); rerr == nil {
		return retried, nil
	}
	return out, err
}

// runSummarizeCall is one round-trip, collecting only the assistant's TEXT.
// Thinking is deliberately not accumulated — a reasoning trace is not a summary,
// and folding one into the transcript would put the model's scratch work where
// its conclusions belong.
//
// The call's usage, timing included, goes to the ctx's call observer: a summary
// emits no usage event, but it is still a measured call on a real model.
func runSummarizeCall(ctx context.Context, provider providers.Provider, req providers.Request) (string, error) {
	out, err := runSideCall(ctx, provider, req)
	return out.text, err
}

// sideCallOutput is what one side call (a summary, a suggestion) answered:
// its text, its stop reason, and whether it asked for a tool instead.
type sideCallOutput struct {
	text       string
	stopReason string
	toolCall   bool
}

// runSideCall makes one model call outside a turn and reads its whole answer.
// It is charged on the usage ledger under the purpose on ctx (the observer
// rides the ctx), and fails unless the stream finished.
func runSideCall(ctx context.Context, provider providers.Provider, req providers.Request) (sideCallOutput, error) {
	timer := providers.StartCallTimer(nil)
	purpose := providers.CallPurpose(ctx)
	if purpose == "" {
		purpose = modelPurposeSummary
	}
	// No price: a summary is RunOptions-free (see applyCompactSummary). Its
	// tokens still show on the span, and its cost on the usage ledger.
	mc := startModelCall(ctx, ctx, purpose, provider, req, timer, nil, "")
	defer mc.End("the summary stream ended before the model finished")
	ch, err := provider.Call(mc.Ctx(), req)
	if err != nil {
		mc.End(err.Error())
		return sideCallOutput{}, err
	}
	var out strings.Builder
	var res sideCallOutput
	var usage *providers.Usage
	sawDone := false
	for ev := range ch {
		timer.Observe(ev)
		mc.Observe(ev)
		switch ev.Type {
		case providers.EventText:
			out.WriteString(ev.Text)
		case providers.EventToolCall:
			res.toolCall = true
		case providers.EventDone:
			usage = ev.Usage
			sawDone = true
			res.stopReason = ev.StopReason
		case providers.EventError:
			// Whatever follows the error is discarded, but still read: a sender
			// left blocked on this channel (a driver's goroutine, or the lane
			// forwarder in front of it) would live until the run's ctx ends.
			safego.Go(ctx, "loop.summary_drain", func() {
				for range ch {
				}
			})
			// A driver whose read failed on the cancelled request reports the
			// cancel as an error; it is the cancel, as below.
			if ctx.Err() != nil {
				return sideCallOutput{}, ctx.Err()
			}
			return sideCallOutput{}, errors.New(ev.Error)
		}
	}
	// A stream that closed with no done event never finished: the ctx ended
	// mid-summary, or the server hung up. The text so far is a truncated
	// summary, and taking it for a finished one replaced a history with it and
	// persisted the marker a replay rebuilds from. readTurn treats an
	// unfinished turn the same way.
	if !sawDone {
		if ctx.Err() != nil {
			return sideCallOutput{}, ctx.Err()
		}
		return sideCallOutput{}, fmt.Errorf("%s: summary stream ended without completing", provider.ID())
	}
	if usage != nil {
		u := *usage
		if u.Provider == "" {
			u.Provider = provider.ID()
		}
		if u.Model == "" {
			u.Model = req.Model
		}
		timer.Stamp(&u)
		providers.ObserveCall(ctx, &u)
	}
	res.text = out.String()
	return res, nil
}

// applyCompactSummary replaces `messages` with a compacted form built from a
// PRE-COMPUTED summary (the manual path — the server already summarized) + keepN/
// keepFirst taken verbatim from the control, and emits the persisted marker. The
// loop trusts keepN (the server snapped it on the same in-memory==transcript
// history). Used by drainSteer + parkForInput.
//
// INVARIANT — it takes no RunOptions, and must not start to (RFC BL P3). That is
// what makes memory banking unreachable from here, which matters because this
// function runs on paths where the span has ALREADY been banked or must not be:
// the manual compact banks server-side before pushing the control, and a resumed
// run replays a compaction that happened once. Give this access to
// BankCompactedSpan and both become double-banks that no error surfaces —
// duplicate candidates for the dedup band to absorb, on every resume. Banking
// belongs in maybeAutoCompact, which is the only path that discards a span nobody
// has seen yet. loop.Summarize is RunOptions-free for the same reason: it also
// serves History `recap`, which summarizes without discarding anything.
func applyCompactSummary(messages []providers.Message, summary string, keepN int, keepFirst bool, emit func(providers.Event)) []providers.Message {
	before := estimateMessageTokens(messages)
	if keepN < 0 {
		keepN = 0
	}
	if keepN > len(messages) {
		keepN = len(messages)
	}
	tail := messages[len(messages)-keepN:]
	pinned := ""
	if keepFirst && len(messages) > 0 {
		pinned = messageText(messages[0])
	}
	out := EndOnUserTurn(CompactionMessages(pinned, summary, tail), messages)
	if emit != nil {
		emit(providers.Event{Type: providers.EventContextCompaction,
			ContextCompaction: &providers.ContextCompactionEventInfo{
				Summary: summary, KeepN: keepN, KeepFirst: keepFirst,
				BeforeTokens: before, AfterTokens: estimateMessageTokens(out)}})
	}
	return out
}

// shouldAutoCompact reports whether the loop should auto-compact at this
// boundary: compaction enabled, the provider reports a window, the previous
// turn's context footprint crossed the trigger percentage, and we didn't just
// compact (one-iteration debounce against thrash). used/window are the previous
// iteration's live values (0 on the first iteration → never fires).
// containsStr is a local membership check; the exhaustion report dedups tier
// messages so two tiers declining identically read as one condition.
func containsStr(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

// reportExhausted emits the "nothing reclaimed the window" report, at most once
// per run per 10-point band.
//
// BANDED rather than once-per-run, because the condition worsens: a run stuck at
// 82% and the same run at 95% are different news, and an operator who saw the
// first deserves the second. Banding is the compromise between that and one
// report per iteration, which would bury itself.
func reportExhausted(emit func(providers.Event), seen map[int]bool, c *config.Compaction,
	used, window int, verdicts []providers.ContextTierVerdict) {
	pct := 0
	if window > 0 {
		pct = used * 100 / window
	}
	band := pct / 10
	if seen[band] {
		return
	}
	seen[band] = true

	msg := fmt.Sprintf("context not reclaimed: %d%% of the window (%d/%d tokens) is in use "+
		"and distillation did not shrink it", pct, used, window)
	switch {
	case len(verdicts) == 0:
		// No tier even ran. Almost always a disabled or unreachable distiller,
		// which is a configuration answer rather than a runtime one.
		msg += " — no distillation path ran; check that the mode's distiller is enabled"
	default:
		// ⚠️ EVERY tier's explanation, not just the last one. With the second
		// tier in place a run can decline twice for DIFFERENT reasons — recap
		// on context.keep_last_n, compaction on compaction.keep_last_n — and an
		// operator handed only the final message fixes half the problem and
		// watches the window keep filling.
		//
		// Carried verbatim rather than paraphrased: each already names its own
		// fix, and a summary of them here would be a second, worse copy.
		var seenMsg []string
		for _, v := range verdicts {
			if v.Message != "" && !containsStr(seenMsg, v.Message) {
				seenMsg = append(seenMsg, v.Message)
			}
		}
		msg += " — " + strings.Join(seenMsg, " | ")
	}
	emit(providers.Event{Type: providers.EventContextExhausted,
		ContextExhausted: &providers.ContextExhaustedInfo{
			UsedTokens: used, WindowTokens: window, UsedPct: pct,
			Verdicts: verdicts, Message: msg,
		}})
}

// backstopAvailable reports whether compaction may run as the LAST RESORT for a
// mode whose own distiller did not reclaim the window.
//
// ⚠️ THIS DELIBERATELY IGNORES THE `enabled` DEFAULT, and the distinction is
// between a FEATURE and a SAFETY NET. `compaction.enabled` is off by default so
// that existing agents are byte-identical — it governs whether the loop
// auto-compacts at the operator's chosen threshold. The backstop is not that:
// it fires at the point where the run is otherwise going to hit the provider's
// limit and stop, and "do nothing" is not a defensible answer there.
//
// An EXPLICIT `enabled: false` is still honoured. That is an operator saying
// they do not want this mechanism, and overriding a stated choice silently
// would be worse than the overflow — but the run then reports exhaustion, so
// the consequence of the choice is visible rather than inferred.
func backstopAvailable(c *config.Compaction) bool {
	return c == nil || c.Enabled == nil || *c.Enabled
}

// backstopPct is the footprint percentage at which the window is considered to
// be in trouble — compaction's own threshold, read WITHOUT the enabled/debounce
// gating shouldAutoCompact applies.
//
// It is separate because exhaustion is a different question from "should we
// compact now". A run whose compaction block is disabled entirely still needs
// to be told its window is not being reclaimed; answering "no distillation was
// due" to an operator staring at 95% is the silence this line exists to remove.
func backstopPct(c *config.Compaction) int {
	if c != nil && c.AutoCompactAtPct != nil {
		return *c.AutoCompactAtPct
	}
	return config.CompactionDefaultAutoAtPct
}

// aboveBackstop reports whether the footprint has reached the point where
// something should have reclaimed the window.
func aboveBackstop(c *config.Compaction, used, window int) bool {
	if window <= 0 || used <= 0 {
		return false // an unknown ceiling cannot be exceeded
	}
	return used*100 >= window*backstopPct(c)
}

func shouldAutoCompact(c *config.Compaction, used, window, iter, lastCompactIter int) bool {
	if c == nil || c.Enabled == nil || !*c.Enabled {
		return false
	}
	if window <= 0 || used <= 0 || iter <= lastCompactIter+1 {
		return false
	}
	at := config.CompactionDefaultAutoAtPct
	if c.AutoCompactAtPct != nil {
		at = *c.AutoCompactAtPct
	}
	return used*100 >= window*at
}

// drainSteer non-blocking-pulls every currently-queued operator steering
// message. An ordinary message (Kind == "") is appended as a SEPARATE user-role
// turn (TRUSTED — bearer-gated, same trust tier as the run caller — so plain
// text, not fenced); onSteer (if set) fires per message so the runner persists +
// emits it. A steer.KindCompact control instead REPLACES the conversation with
// the compacted form (server-computed summary + keep-N/keep-first) and emits
// EventContextCompaction; it does NOT fire onSteer (the summary is not an
// operator turn and must not be persisted as a user_input replay row). Returns
// the (possibly compacted) messages + whether a compaction was applied, so the
// caller can refresh the context footprint (lastCtxTokens) after a shrink.
func drainSteer(q <-chan steer.Message, messages []providers.Message, onSteer func(steer.Message), takeChannel func([]providers.Message, steer.Message) ([]providers.Message, bool), emit func(providers.Event)) ([]providers.Message, bool) {
	compacted := false
	for {
		select {
		case m := <-q:
			if m.IsChannel() {
				// Mid-run, every channel's delivery is taken: the run is
				// about to call the model anyway.
				messages, _ = takeChannel(messages, m)
				continue
			}
			if m.Kind == steer.KindCompact {
				messages = applyCompactSummary(messages, m.Text, m.KeepN, m.KeepFirst, emit)
				compacted = true
				continue
			}
			if m.IsControl() {
				continue // only a held run acts on a verdict, and a parked one on a release
			}
			messages = append(messages, providers.Message{
				Role:    "user",
				Content: steerTurnContent(m), // an operator's turn: dialogue, like the prompt
			})
			if onSteer != nil {
				onSteer(m)
			}
		default:
			return messages, compacted
		}
	}
}

// settleSteerAtFinish is a finishing run's last read of its steer queue —
// a run that would otherwise end here, neither interactive nor held. It
// calls drain, which reads every waiting message the way the run's loop reads
// its queue and reports whether one was an operator turn to answer. If one
// was, the run takes another turn with it in view instead of finishing, and
// the queue stays open. If none was, the queue is closed through
// opts.CloseSteerIfEmpty; a message that slipped in before the close is
// drained in turn, so the queue never closes on an unread message.
//
// It knows nothing of how a turn is appended, so the stateful loop can settle
// its queue with its own drain.
func settleSteerAtFinish(opts *RunOptions, drain func() (answer bool)) bool {
	if opts.SteerQueue == nil {
		return false
	}
	for {
		if drain() {
			return true
		}
		if opts.CloseSteerIfEmpty == nil || opts.CloseSteerIfEmpty() {
			return false
		}
	}
}

// finishSteer settles the append loop's queue as the run finishes (see
// settleSteerAtFinish). With an iteration left, a waiting operator message is
// appended exactly as drainSteer appends it, and took reports the run must
// answer it. With none left, it cannot be answered: drainSteerUnanswerable
// names it in an error instead, and the run ends on the answer it has.
func finishSteer(opts *RunOptions, messages []providers.Message, canAnswer bool, emit func(providers.Event)) (out []providers.Message, compacted, took bool) {
	took = settleSteerAtFinish(opts, func() bool {
		var c, answer bool
		if canAnswer {
			onSteer := func(m steer.Message) {
				answer = true
				if opts.OnSteer != nil {
					opts.OnSteer(m)
				}
			}
			// A delivery taken here is a turn the run must answer before it
			// finishes, as an operator's message is.
			takeChannel := func(ms []providers.Message, m steer.Message) ([]providers.Message, bool) {
				ms, took := opts.takeChannel(ms, m)
				answer = answer || took
				return ms, took
			}
			messages, c = drainSteer(opts.SteerQueue, messages, onSteer, takeChannel, emit)
		} else {
			messages, c = drainSteerUnanswerable(opts.SteerQueue, messages, emit)
		}
		compacted = compacted || c
		return answer
	})
	return messages, compacted, took
}

// drainSteerUnanswerable empties q for a run with no iteration left to answer
// what is in it. A compaction is applied and a verdict dropped, as drainSteer
// does. An operator message is NOT appended — a turn appended and never
// answered would be read as the run's last word — but reported as an error
// that names it, so it is not acknowledged and silently lost.
func drainSteerUnanswerable(q <-chan steer.Message, messages []providers.Message, emit func(providers.Event)) ([]providers.Message, bool) {
	compacted := false
	for {
		select {
		case m := <-q:
			switch {
			case m.Kind == steer.KindCompact:
				messages = applyCompactSummary(messages, m.Text, m.KeepN, m.KeepFirst, emit)
				compacted = true
			case m.IsControl():
			case m.IsChannel():
				// Left in the channel, unread by this run: nothing is lost,
				// so nothing needs saying.
				m.SettleChannel(false)
			default:
				emit(providers.Event{Type: providers.EventError,
					Error: "an operator message arrived after the final answer and the run has no iteration left to answer it: " + clipRunes(m.Text, 200)})
			}
		default:
			return messages, compacted
		}
	}
}

// steerTurnContent is the user turn an operator message becomes. Plain text is
// dialogue, like the prompt. A turn given as blocks (steer.Message.Content)
// is built the way a run's prompt is: trusted text is dialogue, and an
// untrusted-block is fenced by flattenContent, so a file the person attached
// reaches the model under the same fence it would at a run's start.
func steerTurnContent(m steer.Message) []providers.ContentBlock {
	if len(m.Content) == 0 {
		return []providers.ContentBlock{providers.DialogueText(m.Text)}
	}
	out := make([]providers.ContentBlock, 0, len(m.Content))
	for _, b := range m.Content {
		out = append(out, flattenContent(PromptContentBlock{Type: b.Type, Kind: b.Kind, Text: b.Text}))
	}
	return out
}

// SteerTurnText is the text a turn given as blocks reads as once fenced:
// steer.Message.Text for such a turn.
func SteerTurnText(blocks []steer.Block) string {
	parts := make([]string, 0, len(blocks))
	for _, c := range steerTurnContent(steer.Message{Content: blocks}) {
		parts = append(parts, c.Text)
	}
	return strings.Join(parts, "\n\n")
}

// clipRunes shortens s to at most n runes, marking the cut.
func clipRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}

// maybeAutoCompact runs an INLINE summarization (the loop computes the summary
// itself — the auto + self-compact path) and replaces `messages` with the
// compacted form, emitting the marker. Returns the (possibly unchanged) slice +
// whether it compacted. A failed summary call changes nothing (logged via emit).
// The caller gates WHEN this runs (threshold / self-request) at a clean boundary.
// declineSplitMessage names the two numbers that ARE the split diagnosis, and
// the key to change. "distillation declined" sends an operator to read source;
// "keep_last_n 6 pins all 7 messages" sends them to the right line of yaml.
func declineSplitMessage(mode string, messages, keepLastN int) string {
	// ⚠️ ALWAYS QUALIFIED. There are two settings with this short name — recap
	// reads context.keep_last_n (default 6), compaction reads
	// compaction.keep_last_n (default 4) — and a message naming the bare key
	// sends half its readers to edit the one that was not the problem.
	key := "compaction.keep_last_n"
	if mode == "recap" {
		key = "context.keep_last_n"
	}
	return fmt.Sprintf("context %s declined: %s %d pins all %d message(s), leaving nothing to distil — lower %s",
		mode, key, keepLastN, messages, key)
}

// compactionSummaryDecline distinguishes the two summarizer outcomes that both
// end in no text. They are NOT the same problem: a failure has an error to
// read, while an empty return is a budget/routing issue with no error at all —
// the one that produced the silent climb this work exists to fix.
func compactionSummaryDecline(mode, trigger string, used, window int, err error) *providers.ContextDistillDeclinedInfo {
	info := &providers.ContextDistillDeclinedInfo{
		Mode: mode, Trigger: trigger, UsedTokens: used, WindowTokens: window,
		Reason: providers.DistillDeclineEmptySummary,
		Message: "context " + mode + " declined: the summarizer returned no text. A thinking model " +
			"spends a small budget reasoning and emits nothing the summary accumulator collects — " +
			"raise recap_max_chars, or choose an effort that stops the model thinking",
	}
	if err != nil {
		info.Reason = providers.DistillDeclineSummarizeFailed
		info.Message = "context " + mode + " declined: the summarize call failed: " + err.Error()
	}
	return info
}

// declineDistill is the SINGLE exit for "distillation was attempted and did
// nothing". Every `return messages, false` in maybeRecap and maybeAutoCompact
// goes through it, so a bare one added later reads as an asymmetry in review.
//
// The silence WAS the bug. A live chat crossed its threshold and climbed to the
// top of the window with zero recap markers and zero errors, and telling "never
// attempted" from "attempted and the summarizer returned empty" required
// reading this file and counting event types in a raw transcript. Routing the
// returns through one helper is what makes the invariant checkable rather than
// a convention.
func declineDistill(emit func(providers.Event), messages []providers.Message,
	info *providers.ContextDistillDeclinedInfo) ([]providers.Message, bool) {
	// Severity is derived HERE rather than at each call site, for the same
	// reason the exit itself is centralised: a site that forgets it would emit
	// a decline with no severity, which the dedup key and the consumer both
	// read as a distinct (and meaningless) third value.
	if info.Severity == "" {
		info.Severity = declineSeverity(info.Reason)
	}
	emit(providers.Event{Type: providers.EventContextDistillDeclined, ContextDistill: info})
	return messages, false
}

// declineSeverity answers one question: can this path still reclaim the window?
//
// split_declined cannot — keep_last_n pins the whole conversation, so the path
// will decline identically every time and the window keeps filling. The others
// leave the mechanism healthy: reasoning_keep is the operator's instruction,
// not_smaller is a correct refusal, and the two summariser failures are about
// one call rather than the configuration.
func declineSeverity(reason string) string {
	if reason == providers.DistillDeclineSplitDeclined {
		return providers.DistillSeverityWarning
	}
	return providers.DistillSeverityInfo
}

func maybeAutoCompact(ctx context.Context, opts RunOptions, messages []providers.Message, used, window int, emit func(providers.Event), trigger string) ([]providers.Message, bool) {
	c := opts.Compaction
	keepLastN := config.CompactionDefaultKeepLastN
	keepFirst := config.CompactionDefaultKeepFirst
	targetPct := config.CompactionDefaultTargetPct
	model := opts.Model
	if c != nil {
		if c.KeepLastN != nil {
			keepLastN = *c.KeepLastN
		}
		if c.KeepFirst != nil {
			keepFirst = *c.KeepFirst
		}
		if c.TargetPercentage != nil {
			targetPct = *c.TargetPercentage
		}
		if c.Model != nil && *c.Model != "" {
			model = *c.Model
		}
	}
	// pre_compact hooks may refuse this compaction. Refused like any other
	// decline, so it is never silent.
	hookIdent := HookIdentity(ctx, opts.AgentName, IterationOf(ctx))
	if opts.Hooks != nil {
		gate := opts.Hooks.RunGate(ctx, hookIdent, hooks.PhasePreCompact,
			hooks.LifecycleInfo{Trigger: trigger, ContextTokens: used, Window: window})
		EmitHookDecisions(emit, providers.ToolUse{}, gate.Decisions)
		if gate.Denied {
			return declineDistill(emit, messages, &providers.ContextDistillDeclinedInfo{
				Mode: "compaction", Trigger: trigger, Reason: providers.DistillDeclineDeniedByHook,
				UsedTokens: used, WindowTokens: window, Messages: len(messages), KeepLastN: keepLastN,
				Message: "context compaction declined: " + gate.Reason})
		}
	}
	// The window overrides a pinning keep_last_n — see splitOrCutToWindow.
	firstIdx, cut, ok := splitOrCutToWindow(messages, keepLastN, keepFirst,
		window*compactionKeptTailBudgetPct/100)
	if !ok {
		return declineDistill(emit, messages, &providers.ContextDistillDeclinedInfo{
			Mode: "compaction", Trigger: trigger, Reason: providers.DistillDeclineSplitDeclined,
			UsedTokens: used, WindowTokens: window, Messages: len(messages), KeepLastN: keepLastN,
			Message: declineSplitMessage("compaction", len(messages), keepLastN)})
	}
	// Safety cap: when the provider reports a window, never let the kept-
	// verbatim tail itself approach it — otherwise the post-compaction request
	// still overflows (the slow-local-model failure: a tail snapped to a huge
	// tool-result was STILL over the 131k window after compaction). Drop the
	// oldest kept turns into the summarized span until the tail fits.
	if window > 0 {
		cut = capKeptTailToWindow(messages, cut, window*compactionKeptTailBudgetPct/100)
	}
	summary, err := Summarize(ctx, opts.Provider, model, messages[firstIdx:cut], targetPct)
	if err != nil || strings.TrimSpace(summary) == "" {
		// The EventError stays: terminal-error consumers depend on it. The
		// decline is an additional STRUCTURED twin, not a replacement.
		if err != nil {
			emit(providers.Event{Type: providers.EventError, Error: "compaction summary failed (" + trigger + "): " + err.Error()})
		}
		return declineDistill(emit, messages, compactionSummaryDecline("compaction", trigger, used, window, err))
	}
	before := estimateMessageTokens(messages)
	pinned := ""
	if firstIdx > 0 {
		pinned = messageText(messages[0])
	}
	out := EndOnUserTurn(CompactionMessages(pinned, strings.TrimSpace(summary), messages[cut:]), messages)
	after := estimateMessageTokens(out)
	// Refuse a distillation that is not smaller — see the twin in maybeRecap.
	// Placed BEFORE the bank and the harvest below, which is why those two need
	// no reordering here: a refused compaction must not hand away a span it is
	// about to keep.
	if after >= before {
		return declineDistill(emit, messages, &providers.ContextDistillDeclinedInfo{
			Mode: "compaction", Trigger: trigger, Reason: providers.DistillDeclineNotSmaller,
			UsedTokens: used, WindowTokens: window, Messages: len(messages), KeepLastN: keepLastN,
			BeforeTokens: before, AfterTokens: after,
			Message: fmt.Sprintf("context compaction declined: the result is not smaller (%d -> %d tokens), "+
				"so it was refused rather than applied", before, after)})
	}
	info := &providers.ContextCompactionEventInfo{
		Summary: strings.TrimSpace(summary), KeepN: len(messages) - cut, KeepFirst: firstIdx > 0,
		BeforeTokens: before, AfterTokens: after, Trigger: trigger}
	// RFC BL P3: bank the span we are about to drop, if the agent asked for it.
	// AFTER the summary succeeded and BEFORE the messages are replaced, because
	// this is the last moment the discarded turns exist. Never fatal — see
	// RunOptions.BankCompactedSpan.
	info.MemoryBanked = bankDiscardedSpan(ctx, opts, messages[firstIdx:cut])
	// Recall harvest: embed the span this compaction is dropping into the run-
	// scoped index so a later Recall(query) can fetch it back. Same "last moment
	// the discarded turns exist" rationale as banking; nil-safe when recall is off.
	opts.RecallIndex.Harvest(ctx, messages[firstIdx:cut])
	emit(providers.Event{Type: providers.EventContextCompaction, ContextCompaction: info})
	lcotel.RecordCompactionCtx(ctx, trigger, before, after) // per-run-shape metric via OTEL span event
	if opts.Hooks != nil {
		opts.Hooks.Observe(ctx, hookIdent, hooks.PhasePostCompact,
			hooks.LifecycleInfo{Trigger: trigger, BeforeTokens: before, AfterTokens: after})
	}
	return out, true
}

// bankDiscardedSpan hands the span a compaction is dropping to the banking
// callback, and reports the outcome for the transcript marker. Returns nil when
// the agent did not opt in, so the marker field stays absent by default.
//
// Every failure path returns an Error rather than propagating: the caller has
// already produced a valid summary, and refusing to complete the compaction
// because a queue write failed would trade a live run for a memory nicety.
func bankDiscardedSpan(ctx context.Context, opts RunOptions, dropped []providers.Message) *providers.MemoryBankedInfo {
	if opts.BankCompactedSpan == nil || len(dropped) == 0 {
		return nil
	}
	id, err := opts.BankCompactedSpan(ctx, dropped)
	if err != nil {
		return &providers.MemoryBankedInfo{Error: err.Error()}
	}
	if id == "" {
		// Nothing conversational in the span (all tool traffic) — a legitimate
		// nothing-to-bank, reported so it is not mistaken for the flag being off.
		return &providers.MemoryBankedInfo{Error: "no conversational content in the discarded span"}
	}
	return &providers.MemoryBankedInfo{PendingID: id, Messages: len(dropped)}
}

// harvestToMemory banks an evicted span to the consolidation queue at a recap or
// stateful distillation boundary when the agent set context.harvest_to_memory
// (RFC CT P2) — extending the L0-only compaction banking to those modes so the
// consolidator harvests their durable facts too. The compaction path already banks
// via bankDiscardedSpan (its marker), so this covers only the other two modes.
//
// Never fatal, like all banking: a genuine failure (no store, misconfigured scope,
// no user_id) surfaces as a non-fatal EventError so a misconfiguration is visible
// rather than silently dropping every span; a span with nothing conversational to
// bank (id == "") is a benign no-op and stays silent.
func harvestToMemory(ctx context.Context, opts RunOptions, emit func(providers.Event), evicted []providers.Message) {
	if !config.HarvestToMemoryEnabled(opts.Context) || opts.BankCompactedSpan == nil || len(evicted) == 0 {
		return
	}
	if _, err := opts.BankCompactedSpan(ctx, evicted); err != nil {
		emit(providers.Event{Type: providers.EventError, Error: "memory harvest: " + err.Error()})
	}
}

// --- RFC CR L1: reasoning-recap distillation ---
//
// Recap mode is a sibling of compaction on the retention spectrum. It reuses the
// same boundary-snapping (CompactionSplit) and window safety cap so the kept tail
// never orphans a tool_use/tool_result pair, but differs in two ways: the middle
// span becomes a bounded RUNNING recap (folded incrementally into the prior recap
// — O(1) per step, not a fresh proportional summary each time), and the recent
// tool_use/tool_result pairs are kept VERBATIM rather than summarized. The store
// side is untouched — the full transcript is always retained.

// contextRecapMode reports whether the resolved context policy selects L1 recap.
func contextRecapMode(cx *config.Context) bool {
	return cx != nil && cx.Mode != nil && *cx.Mode == config.ContextModeRecap
}

// RecapMessages builds the replacement conversation for a recap distillation:
//
//	[user(pinnedTask)?] ++ [assistant("[Progress recap]…" + recap)?] ++ keptTail
//
// The task is a user turn ON ITS OWN (never fused with the recap), so it stays a
// fixed size across distillations and the fed prompt stays FLAT — the O(T) property
// the benchmark proved. The recap is a separate ASSISTANT turn (the agent's own
// progress note): on the NEXT distillation it falls INTO the evicted span and is
// folded forward by the recap call, so the recap accumulates correctly with no
// separate running-state to thread or restore on resume. keptTail is snapped to a
// clean user-turn boundary (CompactionSplit) so nothing orphans a tool cycle; when
// there is something to distil it is non-empty and the sequence ends on a real turn.
func RecapMessages(pinnedTask, recap string, keptTail []providers.Message) []providers.Message {
	var out []providers.Message
	if strings.TrimSpace(pinnedTask) != "" {
		// The task is emitted RAW (no wrapping header). It is its own turn, so it
		// reads as the original task without one — and, crucially, re-pinning it
		// next cycle via messageText(messages[0]) then yields the SAME text, so the
		// pinned turn stays a fixed size. A header would nest on every distillation.
		out = append(out, providers.Message{Role: "user",
			Content: []providers.ContentBlock{{Type: "text", Text: pinnedTask}}})
	}
	if strings.TrimSpace(recap) != "" {
		out = append(out, providers.Message{Role: "assistant",
			Content: []providers.ContentBlock{{Type: "text",
				Text: recapNotePrefix + "\n\n" + recap}}})
	}
	return append(out, keptTail...)
}

// recapReasoningPrompt builds the system prompt for a RUNNING progress recap
// bounded to maxChars. Unlike compactionPrompt (a proportional N% summary) it asks
// for a fixed-size running note. The newly-evicted span it is fed already CONTAINS
// the prior recap (as the assistant turn RecapMessages emitted last time), so the
// call is incremental — it folds the small prior note plus the new steps into an
// updated note, never re-reading the whole history. That, plus the flat pinned
// task, is what keeps recap-mode cost O(T).
func recapReasoningPrompt(maxChars int) string {
	if maxChars <= 0 {
		maxChars = config.ContextDefaultRecapMaxChars
	}
	return fmt.Sprintf("You maintain a running RECAP of an agent's progress on a task, carried forward as its working context. "+
		"The input may include an earlier '[Progress recap …]' note plus the NEW steps taken since. Produce an UPDATED recap, at most %d characters, "+
		"that folds the new steps into the old: preserve the goal, decisions, established facts and values, tool results that still "+
		"matter, and the current state; drop verbose reasoning and superseded attempts. Write durable prose the agent can rely on to "+
		"continue. Output ONLY the recap — no preamble.", maxChars)
}

// RecapReasoning makes ONE provider call to fold the newly-evicted span (which
// already contains the prior recap turn) into an updated recap bounded near
// maxChars. Reuses summarizeWith (NO tools offered → can't re-enter the loop).
//
// It is fed the whole evicted span (reasoning + tool_use/tool_result), not only
// the assistant's prose: on a procedural task the progress IS in the tool results
// (the counter values, the fetched facts), so recapping prose alone would lose
// exactly what the next step needs. The recap OUTPUT is what replaces the verbose
// reasoning — that is the "reasoning distillation".
func RecapReasoning(ctx context.Context, provider providers.Provider, model string, evicted []providers.Message, maxChars int) (string, error) {
	maxTok := 0
	if maxChars > 0 {
		maxTok = maxChars/4 + 64 // chars→tokens, generous so a compliant model finishes its sentence
	}
	ctx = providers.WithCallPurpose(ctx, PurposeRecap)
	return summarizeWith(ctx, provider, model, evicted, recapReasoningPrompt(maxChars), "Progress to recap:", maxTok)
}

// shouldAutoRecap mirrors shouldAutoCompact for recap mode: the mode is recap,
// the provider reports a window, the previous turn's footprint crossed the
// trigger percentage, and we didn't just distil (one-iteration debounce). Recap
// mode is self-enabling — choosing the mode turns auto-recap on (no separate
// Enabled flag, unlike compaction).
func shouldAutoRecap(cx *config.Context, used, window, iter, lastIter int) bool {
	if !contextRecapMode(cx) {
		return false
	}
	if window <= 0 || used <= 0 || iter <= lastIter+1 {
		return false
	}
	at := config.ContextDefaultAutoRecapAtPct
	if cx.AutoRecapAtPct != nil {
		at = *cx.AutoRecapAtPct
	}
	return used*100 >= window*at
}

// maybeRecap runs an INLINE recap distillation (RFC CR L1): fold the evicted span
// into a fresh running recap, keep the last-N tail verbatim, and replace
// `messages`. Returns the (possibly unchanged) slice and whether it distilled. A
// failed recap call changes nothing (logged via emit). The first user turn (the
// task) is always pinned — the preamble the paper under-counts. No running-state
// is threaded: the prior recap lives in the evicted span (see RecapMessages) and
// is folded forward by the recap call, so replay/resume rebuild identically.
func maybeRecap(ctx context.Context, opts RunOptions, messages []providers.Message, used, window int, emit func(providers.Event), trigger string) ([]providers.Message, bool) {
	cx := opts.Context
	keepLastN := config.ContextDefaultKeepLastN
	reasoning := config.ContextDefaultReasoning
	maxChars := config.ContextDefaultRecapMaxChars
	keepFirst := config.CompactionDefaultKeepFirst // pin the task verbatim, like compaction
	model := opts.Model
	if cx != nil {
		if cx.KeepLastN != nil {
			keepLastN = *cx.KeepLastN
		}
		if cx.Reasoning != nil {
			reasoning = *cx.Reasoning
		}
		if cx.RecapMaxChars != nil {
			maxChars = *cx.RecapMaxChars
		}
		// A cheap, ideally NON-THINKING summarizer beside the run's own model.
		// Same provider — this is a model swap, not a routing decision.
		if cx.Model != nil && *cx.Model != "" {
			model = *cx.Model
		}
	}
	if reasoning == "keep" {
		// Not a fault — but reported, because "nothing happened" must never be
		// silent. An operator who did not realise `keep` disables distillation
		// needs to see that once, not deduce it.
		return declineDistill(emit, messages, &providers.ContextDistillDeclinedInfo{
			Mode: "recap", Trigger: trigger, Reason: providers.DistillDeclineReasoningKeep,
			UsedTokens: used, WindowTokens: window, Messages: len(messages),
			Message: "context recap declined: context.reasoning is \"keep\", which asks for no " +
				"distillation — set reasoning: recap (or drop) to let the window be reclaimed"})
	}
	// The window overrides a pinning keep_last_n — see splitOrCutToWindow.
	firstIdx, cut, ok := splitOrCutToWindow(messages, keepLastN, keepFirst,
		window*compactionKeptTailBudgetPct/100)
	if !ok {
		return declineDistill(emit, messages, &providers.ContextDistillDeclinedInfo{
			Mode: "recap", Trigger: trigger, Reason: providers.DistillDeclineSplitDeclined,
			UsedTokens: used, WindowTokens: window, Messages: len(messages), KeepLastN: keepLastN,
			Message: declineSplitMessage("recap", len(messages), keepLastN)})
	}
	if window > 0 {
		cut = capKeptTailToWindow(messages, cut, window*compactionKeptTailBudgetPct/100)
	}
	newRecap := ""
	if reasoning == "recap" {
		r, err := RecapReasoning(ctx, opts.Provider, model, messages[firstIdx:cut], maxChars)
		if err != nil || strings.TrimSpace(r) == "" {
			// The EventError stays for terminal-error consumers; the decline is
			// the structured twin. The err==nil branch is the one that produced
			// the observed silent climb — it had no signal of any kind.
			if err != nil {
				emit(providers.Event{Type: providers.EventError, Error: "context recap failed (" + trigger + "): " + err.Error()})
			}
			return declineDistill(emit, messages, compactionSummaryDecline("recap", trigger, used, window, err))
		}
		newRecap = strings.TrimSpace(r)
	}
	// reasoning=="drop": no recap call; the evicted span is dropped with no note.
	before := estimateMessageTokens(messages)
	pinned := ""
	if firstIdx > 0 {
		pinned = messageText(messages[0])
	}
	out := EndOnUserTurn(RecapMessages(pinned, newRecap, messages[cut:]), messages)
	after := estimateMessageTokens(out)
	// Refuse a distillation that is not smaller. On the observed session a
	// manual compaction went 14230 -> 14334 and was applied anyway: both
	// numbers were already measured here and never compared.
	//
	// The predicate is `after >= before` EXACTLY, not a margin — a 10% rule
	// would have refused the first good compaction of that same session (36%),
	// and at 99% of a window a 5% win is still a win.
	if after >= before {
		return declineDistill(emit, messages, &providers.ContextDistillDeclinedInfo{
			Mode: "recap", Trigger: trigger, Reason: providers.DistillDeclineNotSmaller,
			UsedTokens: used, WindowTokens: window, Messages: len(messages), KeepLastN: keepLastN,
			BeforeTokens: before, AfterTokens: after,
			Message: fmt.Sprintf("context recap declined: the result is not smaller (%d -> %d tokens), "+
				"so it was refused rather than applied", before, after)})
	}
	// ⚠️ THE HARVESTS BELONG BELOW THE CHECK, and used to sit above it. They
	// hand the evicted span to Recall and to persistent memory — which is only
	// correct once we know the span is actually being dropped. Above the check,
	// every decline banked a span it then kept, and with the gate re-firing each
	// iteration that wrote the same content repeatedly.
	//
	// Recall harvest: embed the evicted span before it is dropped, so a later
	// Recall(query) can fetch it back — most valuable exactly here, where recap
	// (or drop) loses the detail. nil-safe when recall is off.
	opts.RecallIndex.Harvest(ctx, messages[firstIdx:cut])
	// Persistent-memory harvest (RFC CT P2): bank the same evicted span for the
	// consolidator when the agent opted in. No-op unless context.harvest_to_memory.
	harvestToMemory(ctx, opts, emit, messages[firstIdx:cut])
	emit(providers.Event{Type: providers.EventContextRecap,
		ContextRecap: &providers.ContextRecapEventInfo{
			Recap: newRecap, KeepN: len(messages) - cut, KeepFirst: firstIdx > 0,
			BeforeTokens: before, AfterTokens: after, Trigger: trigger, Reasoning: reasoning}})
	lcotel.RecordCompactionCtx(ctx, "recap:"+trigger, before, after)
	return out, true
}

// loopControl is where an iteration phase sends the loop next. Each value
// stands for the statement the phase's code used before it was a method.
type loopControl int

const (
	loopProceed loopControl = iota // go on to the iteration's next phase
	loopNext                       // `continue`: start the next iteration
	loopEnd                        // `break`: leave the loop for the run's finish
	loopReturn                     // `return`: runLoop returns res and err as they are
)

// loopExit is how a phase left the iteration. The zero value proceeds.
type loopExit struct {
	ctl loopControl
	res RunResult // only with loopReturn
	err error     // only with loopReturn
}

func exitReturn(res RunResult, err error) loopExit {
	return loopExit{ctl: loopReturn, res: res, err: err}
}

// reportStatefulInert says which of a run's settings a stateful run does not
// apply, rather than dropping them silently: tool_choice, output_format,
// agent_stop hooks and review.
func reportStatefulInert(ctx context.Context, opts *RunOptions, emit func(providers.Event)) {
	if !opts.ToolChoice.IsZero() {
		// Said rather than silently dropped: a stateful step already forces
		// its own state tool, so a second forced choice has nothing to apply to.
		msg := "tool_choice is not applied to a stateful run: every step already calls its state tool"
		emit(providers.Event{Type: providers.EventCapabilityInert, Text: msg,
			CapabilityInert: &providers.CapabilityInertInfo{Tool: opts.ToolChoice.Name, Gate: "tool_choice", Message: msg}})
	}
	if !opts.OutputFormat.IsZero() {
		// A stateful run's product is its state Σ, shaped by state_schema; its
		// steps are tool calls, so there is no free-text answer to hold.
		msg := "output_format is not applied to a stateful run: its result is the state, shaped by context.state_schema"
		emit(providers.Event{Type: providers.EventCapabilityInert, Text: msg,
			CapabilityInert: &providers.CapabilityInertInfo{Gate: "output_format", Message: msg}})
	}
	if opts.Hooks != nil && opts.Hooks.Matches(ctx, HookIdentity(ctx, opts.AgentName, 0), hooks.PhaseAgentStop) {
		// Same reason as review below: the step loop's product is its
		// state, not an answer an agent_stop hook could block or hold.
		msg := "agent_stop hooks are not applied to a stateful run: it has no finished answer to decide on, only its state"
		emit(providers.Event{Type: providers.EventCapabilityInert, Text: msg,
			CapabilityInert: &providers.CapabilityInertInfo{Gate: "agent_stop", Message: msg}})
	}
	if opts.reviewAtBoundary(ctx) {
		// A stateful run ends by marking its state done; there is no
		// finished answer the loop could hold for a verdict.
		msg := "review is not applied to a stateful run: it has no finished answer to hold, only its state"
		emit(providers.Event{Type: providers.EventCapabilityInert, Text: msg,
			CapabilityInert: &providers.CapabilityInertInfo{Gate: "review", Message: msg}})
	}
}

// runState is what runLoop carries from one iteration to the next: one is
// allocated per run, and the phases of an iteration are its methods. A field
// is read where it is used, never copied out for later — a park, a fallback
// or a compaction replaces it mid-iteration, and a copy would go stale.
type runState struct {
	// opts is runLoop's own RunOptions, not a copy: tryProviderFallback,
	// moveForQueue and the operator-turn parks swap its provider, model and
	// shape in place, and the next phase must see the swap.
	opts *RunOptions
	emit func(providers.Event)

	iterCap        int
	unboundedIters bool
	system         []providers.ContentBlock
	toolSpecs      []providers.ToolSpec
	bg             *tools.Background
	toolChoice     *toolChoicePolicy
	outputFormat   *outputFormatPolicy
	// evictor is the run's, nil without the context.evict grant (RFC JN);
	// lastCall and historyRewritten feed its timing and are kept only with it.
	evictor          *contextEvictor
	lastCall         LastModelCall
	historyRewritten bool // since the last boundary
	// answerShape is what Context op=self reports about the two policies.
	answerShape *atomic.Pointer[tools.AnswerShape]

	// messages is the canonical conversation. Phases append to it and parks
	// and distillation replace it; the request is built from it each turn.
	messages []providers.Message

	// The context footprint that drives distillation; see where runLoop seeds
	// them. preambleTokens is fixed for the run.
	preambleTokens  int
	lastCtxTokens   int
	lastWindow      int
	lastCompactIter int
	// pendingTokens is what the conversation grew by after the last call was
	// measured: that call's answer and the tool results appended for the next
	// one. The auto-compaction gate adds it, so it judges the request about to
	// be sent — a large tool result used to ride out once before the gate saw
	// it, which on a small window is the request that overflows.
	pendingTokens int
	// ⚠️ THE SEED IS A GUESS, AND A GUESS MUST NOT BE REPORTED AS A FINDING.
	// Until a turn returns, lastCtxTokens is chars/4 over content no tokenizer
	// has seen and lastWindow is the static capability a driver may still
	// revise (Ollama reads the model's actually-loaded window from /api/ps
	// only after a call). The seed exists so a one-iteration continuation can
	// still DISTIL before it sends an oversized prompt; arming the run's
	// operator-facing REPORTS from it was collateral.
	//
	// It matters because the seed counts the preamble, and a preamble is not a
	// short history: it is fixed and irreducible, so on an agent whose system
	// prompt and tool catalogue are most of a small window it sits above the
	// threshold on iteration ZERO, before the conversation exists. The run then
	// told its operator "keep_last_n 6 pins all 1 message(s)" at severity
	// warning, and "88% of the window is in use and distillation did not shrink
	// it" — three alarms, on every run, about a request that had not been sent.
	//
	// So: the gate still OPENS on the seed (that protection is the point of
	// seeding it), and distillation still runs. Only the reporting waits for a
	// number the provider actually returned.
	footprintMeasured bool
	// recapMode: the run distils by L1 recap rather than compaction.
	recapMode bool
	// Distillation declines dedup on (mode, reason) for the life of the run,
	// mirroring the server's seenLimit set.
	//
	// The PAIR is the key, deliberately. A reason that is a property of the
	// CONFIGURATION — keep_last_n spanning the conversation, reasoning:keep —
	// is equally true on every iteration, and repeating it would bury it in its
	// own noise. A state-dependent one (not_smaller) can legitimately recur as
	// the history changes, and a DIFFERENT reason always gets through.
	//
	// This complements the debounce above rather than duplicating it: the
	// debounce suppresses re-attempts within its window, this suppresses a
	// repeat of the same verdict after that window expires.
	seenDecline map[string]bool
	// The most recent decline, surfaced on Context op=self.
	//
	// This is why the value is held rather than read off the event stream: the
	// EVENT fires once per (mode, reason), but the CONDITION persists, and an
	// agent reading op=self on turn 20 needs it as much as on turn 3. A
	// consumer that only saw the event would have to remember it itself.
	lastDistill tools.LastDistillValue
	// iterVerdicts collects the declines of ONE gate opening. The exhaustion
	// report needs what was tried and refused — "the window is full" and "the
	// mechanism ran and refused, here is why" call for opposite next moves.
	iterVerdicts []providers.ContextTierVerdict
	// seenExhausted keeps the exhaustion report to once per run per severity
	// band, for the same reason declines dedup: a condition that is true every
	// iteration would otherwise bury itself.
	seenExhausted map[int]bool
	// compactRequested is set by Context op=compact and taken at the next
	// iteration's distillation gate.
	compactRequested atomic.Bool
	// distillEmit is emit for the distillers: it records and dedups declines.
	distillEmit func(providers.Event)

	totalUsage  providers.Usage
	finalText   string
	stopReason  string
	reviewRound int // holds for review so far (reported on each hold)
	stopBlocks  int // agent_stop blocks of the current answer, in a row

	// fallbackAttempts counts cumulative v0.8.2 provider switches per
	// run. tryProviderFallback bumps it on each successful switch;
	// the FallbackPolicy.MaxAttempts cap (default 3) is enforced
	// there. A fallback "consumes" one iter slot from the outer loop
	// — we don't decrement iter, because a deliberate switch should
	// still count toward MaxIterations as work the run did.
	fallbackAttempts int
	// firstTurnSucceeded flips true after the first iteration
	// completes successfully (an assistant message has been
	// appended to `messages`). Used by tryProviderFallback to
	// honor RunOptions.FallbackPolicy.PinAfterSuccess — once the
	// transcript has provider-specific state, fallback to a
	// different provider risks cross-family translation bugs.
	firstTurnSucceeded bool
	// movedForQueue: the run has made its one queue-aware move (MoveForQueue).
	movedForQueue bool
	// fallbackFrom is the "provider/model" the last model call failed over
	// from, for the next call's span to name; cleared once it has.
	fallbackFrom string
	// lastCallFellBack: the run's last model call was the first on the
	// target a fallback moved it to. Its answer is no ground for a suggested
	// next message (RFC IS).
	lastCallFellBack bool
	// sameProviderRetries counts CONSECUTIVE retryable failures
	// against the current (provider, model). Reset to 0 on any
	// successful Call() that yields events (whether the iteration
	// ultimately failed in-stream or not — we measure conn-level
	// recovery, not iteration-level success). Also reset by
	// tryProviderFallback when it switches the provider, since the
	// retry budget is per-provider. Capped at opts.MaxSameProviderRetries
	// (clamped to maxSameProviderRetriesCap=5).
	sameProviderRetries int

	// The current turn's cancel and its registry disarm; see runLoop.
	turnCancelFn context.CancelCauseFunc
	disarmTurn   func()

	promptSnapshotted bool // RFC DI: the first request is recorded once
	// closingTurn is set when the last allowed iteration dispatched tools: the
	// loop runs ONE more model call, with tools disabled, so those results are
	// read and answered instead of thrown away. See closingTurnRequest.
	closingTurn bool
}

// runLoop is the loop itself; Run (runclock.go) wraps it with the run's clock.
//
// The driver, in this order (each step's own comment says why it sits where
// it does):
//
//  1. defaults — the iteration cap, tool parallelism, and no run without a
//     provider.
//  2. observe — the call observer and the operator-turn hook on OnSteer.
//  3. iteration_cap — the cap the run's loop counts against (the hard ceiling
//     for an unbounded run).
//  4. run_meta — the run's identity, untrusted input and metadata on ctx.
//  5. effort — the once-per-run note that an effort hint is dropped.
//  6. conversation — the system prompt, the conversation and the tool specs.
//  7. images — the segment-type backstop and the vision gate, before the run
//     is reported started.
//  8. the started event.
//  9. start_hooks — unresolved hooks refuse the run; agent_start runs once.
//  10. modes — context.mode auto, the recall index, the retry clamp; above the
//     stateful branch, which reads all three.
//  11. heartbeat — the run-lifetime pulse, above the stateful branch.
//  12. holders — the answer-shape holder, and no inherited background table.
//  13. the stateful branch: a stateful run leaves here for runStateful.
//  14. background — the run's own background-children table.
//  15. run_state — the append loop's state, its distillation seed and its
//     turn-cancel no-ops.
//  16. resume_parked, then one iteration per turn up to the cap, then finish.
func runLoop(ctx context.Context, opts RunOptions) (RunResult, error) {
	opts.runStepStarts("defaults")
	interactiveUnbounded, err := applyRunDefaults(&opts)
	if err != nil {
		return RunResult{}, err
	}
	opts.runStepStarts("observe")
	ctx = observeRun(ctx, &opts)
	opts.runStepStarts("iteration_cap")
	unboundedIters, iterCap := iterationCap(&opts, interactiveUnbounded)
	opts.runStepStarts("run_meta")
	ctx = stampRunMeta(ctx, &opts)
	opts.runStepStarts("effort")
	warnDroppedEffort(ctx, &opts)
	opts.runStepStarts("conversation")
	system, messages, toolSpecs := composeConversation(ctx, &opts)

	emit := func(ev providers.Event) {
		if opts.OnEvent != nil {
			opts.OnEvent(ev)
		}
	}

	opts.runStepStarts("images")
	if err := gateImages(&opts, messages, emit); err != nil {
		return RunResult{}, err
	}

	emit(providers.Event{Type: providers.EventStarted, TraceID: lcotel.SampledTraceID(ctx)})

	opts.runStepStarts("start_hooks")
	messages, res, err := startHooks(ctx, &opts, messages, emit)
	if err != nil {
		return res, err
	}
	opts.runStepStarts("modes")
	ctx = resolveRunModes(ctx, &opts)
	opts.runStepStarts("heartbeat")
	stopHeartbeat := startRunHeartbeat(ctx, &opts)
	defer stopHeartbeat()
	opts.runStepStarts("holders")
	ctx, answerShape := shadowRunHolders(ctx)
	// Above the stateful branch, so both loops lend themselves; deferred, so
	// the run is withdrawn on every exit, a panic included.
	opts.runStepStarts("live")
	if opts.OnLive != nil {
		done := opts.OnLive(LiveRun{Ctx: ctx, AgentName: opts.AgentName, Dispatcher: opts.Dispatcher, Emit: emit,
			Provider: opts.Provider, Model: opts.Model, hooks: opts.Hooks,
			FallbackPolicy: opts.FallbackPolicy, ReResolve: opts.ReResolve})
		if done != nil {
			defer done()
		}
	}

	// RFC CR L2: a stateful run is a different loop — it feeds only (P, Σ, O) and
	// the model emits a patch + action each step. Branch here, after the preamble
	// P (`system`) and the action-tool catalog are resolved, into the self-
	// contained stateful loop. The append/recap machinery below does not apply.
	if contextStatefulMode(opts.Context) {
		reportStatefulInert(ctx, &opts, emit)
		return runStateful(ctx, opts, system, messages, toolSpecs, iterCap, emit)
	}
	opts.runStepStarts("background")
	ctx, bg := startBackground(ctx, &opts, emit)

	defer bg.Close(runcancel.CauseWithReason("its parent run ended while it was still running"))

	opts.runStepStarts("run_state")
	ctx, s, err := newRunState(ctx, &opts, emit, iterCap, unboundedIters, system, toolSpecs, bg, messages, answerShape)
	if err != nil {
		return RunResult{}, err
	}

	defer func() {
		s.disarmTurn()
		s.turnCancelFn(nil)
	}()

	opts.runStepStarts("resume_parked")

	parkAbandoned, ex := s.resumeParked(ctx)
	if ex.ctl == loopReturn {
		return ex.res, ex.err
	}

	opts.runStepStarts("iterations")

	for iter := 0; !parkAbandoned && (iter < iterCap || s.closingTurn); iter++ {
		ex := s.iteration(ctx, iter)
		if ex.ctl == loopReturn {
			return ex.res, ex.err
		}
		if ex.ctl == loopEnd {
			break
		}
	}
	opts.runStepStarts("finish")

	return s.finish()
}

// runStepStarts reports that a step of runLoop starts (runStepHook), for the
// order pin.
func (o *RunOptions) runStepStarts(name string) {
	if o.runStepHook != nil {
		o.runStepHook(name)
	}
}

// applyRunDefaults fills the run's unset iteration cap and tool parallelism and
// refuses a run with no provider. It reports whether an interactive run is
// unbounded because no cap was set.
func applyRunDefaults(opts *RunOptions) (bool, error) {
	// An interactive run is operator-driven and Cancel-bounded: each operator
	// turn (and each end_turn park awaiting input) consumes a loop iteration,
	// so the default 16-iteration runaway guard silently ends a live terminal
	// session after 16 turns (reported as "max_iterations"). That guard exists
	// to stop a RUNAWAY AUTONOMOUS agent — it has no purpose for a human-driven
	// terminal the operator can Cancel. So when no explicit cap is set, an
	// interactive run is unbounded (the 1<<20 hard ceiling + run cancellation
	// still bound it), and the operator no longer has to ALSO set
	// unbounded_iterations to get an always-on terminal. An EXPLICIT
	// max_iterations is still honored; an autonomous run keeps the 16 default.
	interactiveUnbounded := opts.Interactive && opts.SteerQueue != nil && opts.MaxIterations == 0

	if opts.MaxIterations == 0 {
		opts.MaxIterations = DefaultMaxIterations
	}
	if opts.ToolParallelism <= 0 {
		opts.ToolParallelism = 8
	}
	if opts.Provider == nil {
		return false, fmt.Errorf("loop: provider is nil")
	}
	return interactiveUnbounded, nil
}

// observeRun puts the call observer on ctx and has every operator turn reset
// the dispatcher's repeat guard.
func observeRun(ctx context.Context, opts *RunOptions) context.Context {
	// The summarizer is deliberately RunOptions-free (see applyCompactSummary),
	// so the observer for its calls rides the ctx instead.
	ctx = providers.WithCallObserver(ctx, opts.ObserveCall)
	// Every operator turn — a steer, a continue, review feedback, in either
	// loop — reaches OnSteer, so hooking it here resets the repeat guard at all
	// of them and at any park added later. Without it an operator asking
	// "check again" in a long interactive run had the same call refused.
	if d := opts.Dispatcher; d != nil {
		onSteer := opts.OnSteer
		opts.OnSteer = func(m steer.Message) {
			d.NoteOperatorTurn()
			if onSteer != nil {
				onSteer(m)
			}
		}
	}
	// The same hook starts the operator's next idle window (H-N1).
	onTurn := opts.OnSteer
	opts.OnSteer = func(m steer.Message) {
		opts.idleSince = time.Time{}
		opts.childWakeRefused = false // RFC IA: a refused child wake may be asked for again
		if onTurn != nil {
			onTurn(m)
		}
	}
	return ctx
}

// iterationCap is the cap the run's loop counts against, and whether the run is
// iteration-unbounded.
func iterationCap(opts *RunOptions, interactiveUnbounded bool) (bool, int) {
	// A synthetic provider whose loop turns are internal tool-dispatch steps of
	// one run (code-js — Capabilities().UnboundedIterations) is exempt from the
	// MaxIterations soft-cap: capping a code-agent's sequential tool calls at 16
	// is unusable, and the provider bounds the whole run by its own wall-clock
	// timeout (providers.code-js.options.run_timeout_seconds, enforced as a run-level
	// deadline). A high hard ceiling stays as a pure runaway backstop. For every
	// LLM driver MaxIterations is unchanged (the runaway-tool-use guard).
	// code-js providers are unbounded by capability; an LLM agent opts in
	// per-def via UnboundedIterations (interactive/terminal runs). Either way
	// the 1<<20 hard ceiling stays as a pure runaway backstop.
	unboundedIters := opts.Provider.Capabilities().UnboundedIterations || opts.UnboundedIterations || interactiveUnbounded
	iterCap := opts.MaxIterations
	if unboundedIters {
		iterCap = maxIterationsHardCeiling
	}
	return unboundedIters, iterCap
}

// stampRunMeta puts the run's identity, untrusted input and metadata on ctx.
func stampRunMeta(ctx context.Context, opts *RunOptions) context.Context {
	// Stamp the run's agent identity onto ctx for providers that need it
	// outside the LLM-shaped Request. Only the synthetic code-js provider
	// (RFC J) reads it — to resolve agent_code/<name>/index.js (Request
	// carries no agent name), to populate the JS run({metadata}) arg, and to
	// derive its per-run deterministic-replay seed (RunID) + clock anchor
	// (StartedAt). The canonical LLM drivers ignore it. Stamped here, the
	// single choke point that calls Provider.Call, so every run-creation site
	// (HTTP / gRPC / MCP / scheduler) inherits it without per-site wiring.
	// StartedAt is stamped once per Run() and stays stable across the run's
	// turns, so code-js's anchored Date.now() is consistent across replays.
	runIdent := tools.RunIdentity(ctx)
	// The run's untrusted input, as data. A run re-entered from the store has
	// no user segment to read it from (its conversation is PriorMessages,
	// already flattened), so the caller hands it in.
	runUntrusted, trustedPrompt := opts.Untrusted, opts.TrustedPrompt
	if runUntrusted == nil {
		runUntrusted = UntrustedOf(opts.Segments)
		trustedPrompt = TrustedTextOf(opts.Segments)
	}
	// Set here for the reason RunMeta is: every run goes through this
	// function, a sub-run included, so each run's tools see its OWN input and
	// no run-creation site can forget to replace its parent's.
	ctx = tools.WithRunUntrusted(ctx, runUntrusted)
	untrustedMeta := make([]providers.UntrustedEntry, len(runUntrusted))
	for i, u := range runUntrusted {
		untrustedMeta[i] = providers.UntrustedEntry{Kind: u.Kind, Text: u.Text}
	}
	ctx = providers.WithRunMeta(ctx, providers.RunMeta{
		AgentName:         opts.AgentName,
		UserID:            runIdent.UserID,
		TenantID:          runIdent.TenantID,
		RunID:             runIdent.AgentID,
		StartedAt:         time.Now(),
		CodeBody:          opts.CodeBody,
		Metadata:          opts.Metadata,
		PayloadMetadata:   opts.PayloadMetadata,
		Untrusted:         untrustedMeta,
		TrustedPrompt:     trustedPrompt,
		RunTimeoutSeconds: opts.RunTimeoutSeconds,
	})
	return ctx
}

// warnDroppedEffort logs once per run an effort hint the provider drops.
func warnDroppedEffort(ctx context.Context, opts *RunOptions) {
	// Log once per Run if the agent declared an effort hint but the
	// resolved provider is SupportsEffort=false. Operators see a
	// clear "effort dropped on ollama/qwen3:14b" line rather than
	// silently believing the agent thought hard. Once-per-Run is
	// sufficient because the (provider, model) is the same across
	// every iteration of a Run; spamming on each iteration would
	// just be noise.
	if opts.Effort != "" && !opts.Provider.Capabilities().SupportsEffort {
		slog.WarnContext(ctx, "loop: effort dropped — the provider does not translate effort to a wire param",
			"effort", opts.Effort, "provider", opts.Provider.ID(), "model", opts.Model)
	}
}

// composeConversation splits the run's segments into its system prompt and
// conversation (prior turns first) and resolves its tool specs.
func composeConversation(ctx context.Context, opts *RunOptions) ([]providers.ContentBlock, []providers.Message, []providers.ToolSpec) {
	system, freshMessages := splitSegments(opts.Segments)
	// Prepend any prior conversation history (continuation endpoint).
	// PriorMessages is empty for fresh runs.
	messages := make([]providers.Message, 0, len(opts.PriorMessages)+len(freshMessages))
	messages = append(messages, opts.PriorMessages...)
	messages = append(messages, freshMessages...)
	// A prior run that ended mid-tool-call may have left calls unanswered; no
	// provider takes that history, so answer them before the first call.
	messages = answerOrphanToolUses(messages)

	var toolSpecs []providers.ToolSpec
	if opts.Dispatcher != nil {
		// Per run, not per tool: a tool's description points at its help only
		// when this run can call Context, and a scoped tool's says which scopes
		// this run's grants allow.
		toolSpecs = opts.Dispatcher.SpecsFor(ctx, opts.Tools)
	}
	return system, messages, toolSpecs
}

// gateImages refuses a run whose segments carry an unknown block type, or an
// image the resolved provider cannot read.
func gateImages(opts *RunOptions, messages []providers.Message, emit func(providers.Event)) error {
	// Vision gate (RFC AT). If this run carries an image content block — fresh
	// or replayed from a prior turn — validate it and refuse before the first
	// call when the resolved provider can't accept image input (e.g. an agent
	// whose tier resolved to DeepSeek's text endpoint). This fails loudly here
	// instead of the image being silently dropped. Checked once at the resolved
	// provider AND inside tryProviderFallback against the fallback target — a
	// mid-run swap to a non-vision provider is refused with a clear
	// EventFallbackSuppressed event (RFC AT §4.4), never a silent leak to a
	// raw 400. PriorMessages were validated when first sent, so only the fresh
	// segments need re-validating here.
	// Backstop for the block-type check every intake makes before it gets
	// here (ValidateSegmentTypes). Run-creation sites that build their own
	// segments are covered by this one, and a new intake that forgets the
	// check fails closed instead of reading a misspelled type as trusted.
	if err := ValidateSegmentTypes(opts.Segments); err != nil {
		emit(providers.Event{Type: providers.EventError, Error: err.Error()})
		return err
	}
	if messagesHaveImage(messages) {
		if err := validateImageSegments(opts.Segments); err != nil {
			emit(providers.Event{Type: providers.EventError, Error: err.Error()})
			return err
		}
		if !opts.Provider.Capabilities().SupportsVision {
			msg := fmt.Sprintf("model %q on provider %q does not support image input", opts.Model, opts.Provider.ID())
			emit(providers.Event{Type: providers.EventError, Error: msg})
			return errors.New(msg)
		}
	}
	return nil
}

// startHooks refuses a run whose hooks could not be resolved and runs its
// agent_start hooks once, adding their context to the conversation.
func startHooks(ctx context.Context, opts *RunOptions, messages []providers.Message, emit func(providers.Event)) ([]providers.Message, RunResult, error) {
	// A run whose hooks could not be resolved does not start: a gate its
	// definition names must not silently be missing. Returned, not emitted,
	// like the agent_start denial below.
	if err := hooks.SetFrom(ctx).Err(); err != nil {
		return messages, RunResult{}, fmt.Errorf("the run was not started: its hooks could not be resolved: %w", err)
	}

	// agent_start hooks: once per run, now that the prompt is composed and
	// before any model call, for both loops. A resumed run already started.
	if opts.Hooks != nil && !opts.Resumed {
		out := opts.Hooks.RunGate(ctx, HookIdentity(ctx, opts.AgentName, 0), hooks.PhaseAgentStart, hooks.LifecycleInfo{})
		EmitHookDecisions(emit, providers.ToolUse{}, out.Decisions)
		if out.Denied {
			// Returned, not emitted: the server reports a failed run's error.
			return messages, RunResult{StopReason: StopReasonDeniedByHook}, fmt.Errorf("the run was stopped before it began: %s", out.Reason)
		}
		messages = appendStartContext(messages, out.AdditionalContext)
	}
	return messages, RunResult{}, nil
}

// resolveRunModes settles context.mode auto, stamps the recall index and clamps
// the same-provider retry count.
func resolveRunModes(ctx context.Context, opts *RunOptions) context.Context {
	// RFC CR tier-routing: `context.mode: auto` resolves to a concrete mode from
	// the RESOLVED provider — a local backend → recap (schema-free, safe for a
	// weaker model), a frontier API → stateful. An interactive run takes recap
	// (see resolveAutoContextMode for why that outlived its reason). Resolved once
	// here on a CLONE (never mutating the shared agent def); a mid-run provider
	// fallback keeps the mode chosen at start.
	if contextAutoMode(opts.Context) {
		opts.Context = resolveAutoContextMode(opts.Context, opts.Provider.Capabilities().Local, opts.Interactive)
	}

	// Recall-augmented distillation: stamp the run-scoped index on ctx (before the
	// stateful branch, so both loop paths and their dispatched tools reach it via
	// recall.FromContext). No-op when opts.RecallIndex is nil (recall off).
	ctx = recall.NewContext(ctx, opts.RecallIndex)

	// Clamp the operator-supplied retry count to the safety cap so
	// a misconfigured yaml can't induce minute-scale delays per error.
	// Above the stateful branch: that loop retries on the same budget.
	if opts.MaxSameProviderRetries > maxSameProviderRetriesCap {
		opts.MaxSameProviderRetries = maxSameProviderRetriesCap
	}
	return ctx
}

// startRunHeartbeat starts the run-lifetime heartbeat and returns what stops
// it; runLoop defers that.
func startRunHeartbeat(ctx context.Context, opts *RunOptions) func() {
	// Run-lifetime heartbeat: pulse OnHeartbeat every parkHeartbeatInterval for
	// as long as this run's goroutine is alive, IN ADDITION to the per-iteration
	// pulse below. The stale-run sweeper reaps a run whose heartbeat hasn't
	// advanced in HeartbeatStaleAfter (default 10m) as CRASHED — but a SINGLE
	// iteration can legitimately block far longer than the per-iteration cadence:
	// a large-context prefill on a slow local model, a long tool, or
	// same-provider retry backoff. A slow ollama review hit exactly this — two
	// 300s header timeouts inside one iteration (>10m with no pulse) got the
	// live run reaped as heartbeat_timeout. A live goroutine is not a crashed
	// process, so keep the heartbeat fresh regardless of which phase the
	// iteration is in. The callback is a fire-and-forget DB write (server's
	// makeHeartbeat) — safe to call concurrently with the per-iteration pulse.
	// Stops when Run returns (close) or ctx is cancelled. parkForInput keeps its
	// own pulse (this subsumes it; harmless overlap).
	//
	// ⚠️ ABOVE THE STATEFUL BRANCH, deliberately. It used to sit below it, so a
	// stateful run pulsed only while parked: a working one kept a NULL
	// last_heartbeat_at and the sweeper failed it as heartbeat_timeout ten minutes
	// in, with its goroutine still running and spending tokens.
	//
	// The goroutine takes its OWN copy of ctx: Run reassigns ctx below this
	// point (the compact-request stamp, per-iteration values), and a closure
	// over the variable reads it while that write happens — a data race that
	// did not exist while this block sat below the last reassignment.
	if opts.OnHeartbeat != nil {
		hbDone := make(chan struct{})
		hbCtx := ctx
		safego.Go(hbCtx, "loop.heartbeat", func() {
			t := time.NewTicker(parkHeartbeatInterval)
			defer t.Stop()
			for {
				select {
				case <-hbDone:
					return
				case <-hbCtx.Done():
					return
				case <-t.C:
					// One pulse at a time: a pulse that panics must not stop
					// the rest, or the sweeper fails a working run as
					// heartbeat_timeout.
					safego.Run(hbCtx, "loop.heartbeat", opts.OnHeartbeat)
				}
			}
		})
		return func() { close(hbDone) }
	}
	return func() {}
}

// shadowRunHolders stamps the run's own answer-shape holder and shadows any
// inherited background-children table.
func shadowRunHolders(ctx context.Context) (context.Context, *atomic.Pointer[tools.AnswerShape]) {
	// What Context op=self reports about tool_choice / output_format. Stamped
	// before the stateful branch so a stateful run — which ignores both —
	// shadows its parent's holder with an empty one instead of inheriting it.
	var answerShape atomic.Pointer[tools.AnswerShape]
	ctx = tools.WithAnswerShape(ctx, &answerShape)

	// Background children (Agent poll mode) are filed in a table the run owns.
	// A stateful run has none — it has no end of turn to wait at — and
	// shadows any table inherited from a parent with nil, so its children are
	// never filed in another run's.
	ctx = tools.WithBackground(ctx, nil)

	// The same for the parent's evictor: a child without the grant, or a
	// stateful one, must not reach the parent's context. newRunState stamps
	// the run's own over this.
	ctx = tools.WithContextEvictor(ctx, nil)
	return ctx, &answerShape
}

// startBackground files the append run's background children in a table of
// its own.
func startBackground(ctx context.Context, opts *RunOptions, emit func(providers.Event)) (context.Context, *tools.Background) {
	// The children run on after the calls that started them; they end with
	// the run at the latest, however the run ends. A run waits for them at the
	// end of its turn (parkForChildren), so this cancels only what a run that
	// did not wait left behind: a failure, a cancel, the iteration cap.
	bg := tools.NewBackground(ctx)
	bg.RecordTo(emit)
	ctx = tools.WithBackground(ctx, bg)
	if opts.RestoreBackground != nil {
		opts.RestoreBackground(ctx, bg)
	}
	return ctx, bg
}

// newRunState builds the append loop's state: its tool_choice check, the
// answer shape, the compaction request, the distillation seed, and the
// turn-cancel no-ops.
func newRunState(ctx context.Context, opts *RunOptions, emit func(providers.Event), iterCap int, unboundedIters bool,
	system []providers.ContentBlock, toolSpecs []providers.ToolSpec, bg *tools.Background, messages []providers.Message,
	answerShape *atomic.Pointer[tools.AnswerShape]) (context.Context, *runState, error) {
	s := &runState{
		opts:           opts,
		emit:           emit,
		iterCap:        iterCap,
		unboundedIters: unboundedIters,
		system:         system,
		toolSpecs:      toolSpecs,
		bg:             bg,
		messages:       messages,
		toolChoice:     newToolChoicePolicy(opts.ToolChoice),
		outputFormat:   newOutputFormatPolicy(opts.OutputFormat),
		answerShape:    answerShape,
	}
	if err := s.toolChoice.checkTool(toolSpecs); err != nil {
		emit(providers.Event{Type: providers.EventError, Error: err.Error()})
		return ctx, nil, err
	}
	s.publishAnswerShape()

	// Context compaction (v2): a self-request flag the Context op=compact tool
	// sets (checked at the next iteration boundary), plus the previous iteration's
	// context footprint + window ceiling that drive the auto-compact threshold.
	// lastCompactIter debounces back-to-back auto-compactions.
	ctx = tools.WithCompactRequest(ctx, &s.compactRequested)
	s.startEvictor()
	if s.evictor != nil { // a nil *contextEvictor would be a non-nil interface
		ctx = tools.WithContextEvictor(ctx, s.evictor)
	}
	s.seedDistillation()

	// RFC BH turn-scoped cancel: turnCancelFn cancels the CURRENT turn's ctx and
	// disarmTurn removes its armed registry token. Both are re-created per turn
	// (below, right before the model call) and released here on Run exit — any
	// path, including a panic unwinding through a caller's recover — so a
	// turn-cancel can never fire against a finished run. Initialised to no-ops so
	// the first turn's setup + a non-turn-cancellable run (ArmTurnCancel nil) are
	// clean.
	s.turnCancelFn = context.CancelCauseFunc(func(error) {})
	s.disarmTurn = func() {}
	return ctx, s, nil
}

// seedDistillation sets up the run's distillation state before its first
// iteration: the context footprint the gate opens on, the decline and
// exhaustion dedup, and the emit the distillers report through.
func (s *runState) seedDistillation() {
	// ⚠️ SEEDED, not zero. These used to start at 0 and stay there until the
	// first provider call RETURNED, while the distillation gate runs at the TOP
	// of an iteration — so a run whose very first request was already near the
	// window could not distil before sending it.
	//
	// That is not a corner case: a continuation answering at end_turn is ONE
	// iteration, so an interactive chat replaying a large history had no
	// opportunity to distil at all, however full its prompt. The observed
	// session's last run sent 30100 tokens of a 32768 window on a single
	// iteration and reclaimed nothing.
	//
	// The estimate is chars/4 — not a new estimator, the same one the gate
	// already runs on after a steer-delivered compaction, after a recap and
	// after a compaction. Its error direction is the safe one: chars/4
	// OVERCOUNTS dense text, so the seed errs toward distilling slightly early,
	// and the first real usage event overwrites it with the provider's own
	// count.
	//
	// Post-call distillation was the alternative and is the wrong shape: for a
	// continuation it would distil for a NEXT Run() whose counters start at
	// zero again, which is indistinguishable from doing nothing.
	// Computed once: the s.system prompt and tool catalogue do not change within
	// a run, and they are most of the request on a small window.
	s.preambleTokens = estimatePreambleTokens(s.system, s.toolSpecs)
	s.lastCtxTokens = estimatePromptTokens(s.preambleTokens, s.messages)
	s.lastWindow = effectiveWindow(0, *s.opts)
	s.lastCompactIter = -2
	s.seenDecline = map[string]bool{}
	s.seenExhausted = map[int]bool{}
	s.distillEmit = func(ev providers.Event) {
		if ev.Type == providers.EventContextDistillDeclined && ev.ContextDistill != nil {
			if !s.footprintMeasured {
				// Nothing has been measured yet — see footprintMeasured. The
				// decline is real (the distillation genuinely did not run), but
				// the CONDITION it describes is an estimate of a request the
				// provider has never seen, and the next iteration has real
				// numbers to report from. Dropped before the verdict list and
				// before lastDistill, so op=self does not carry it either.
				return
			}
			// Keep this iteration's verdict for the exhaustion report. Cleared
			// at the top of each gate opening, so the report carries what was
			// tried THIS time rather than an accumulation across the run.
			s.iterVerdicts = append(s.iterVerdicts, providers.ContextTierVerdict{
				Mode: ev.ContextDistill.Mode, Reason: ev.ContextDistill.Reason,
				Message: ev.ContextDistill.Message,
			})
			// Recorded here because this is the one path EVERY decline takes,
			// so what op=self reports cannot diverge from what was emitted.
			// (Before or after the dedup is equivalent today — the first
			// occurrence always passes through — so this is about having a
			// single origin, not about ordering.)
			s.lastDistill = tools.LastDistillValue{
				Mode: ev.ContextDistill.Mode, Reason: ev.ContextDistill.Reason,
				Message: ev.ContextDistill.Message,
			}
			// Severity is part of the key so an ESCALATION is reported again.
			// The same reason at info and at warning is two different messages
			// to an operator, and suppressing the second because the first was
			// quieter is how a condition gets buried by its own earlier self.
			key := ev.ContextDistill.Mode + "|" + ev.ContextDistill.Reason + "|" + ev.ContextDistill.Severity
			if s.seenDecline[key] {
				return
			}
			s.seenDecline[key] = true
		}
		s.emit(ev)
	}
	// L1 recap (RFC CR) reuses lastCompactIter to debounce — the two distillation
	// modes are mutually exclusive per run. No running-recap state is threaded: the
	// prior recap rides the transcript (see RecapMessages), so replay/resume are
	// byte-identical without restoring loop state.
	s.recapMode = contextRecapMode(s.opts.Context)
}

// resumeParked puts a resumed run back where it paused, before its first
// model call: parked for its operator, held for review, or waiting for its
// background children. It reports whether the run's loop is to be skipped
// (it ends on the turn it had already finished); a cancelled wait ends the
// run instead.
func (s *runState) resumeParked(ctx context.Context) (bool, loopExit) {
	// A resumed run that was parked when it paused waits HERE, before the first
	// model call, rather than being handed a conversation with nothing to answer.
	// When the operator's turn arrives the loop proceeds normally with it
	// appended; when it never does (ctx cancelled), the run ends the way any
	// parked run that is cancelled ends — on the end_turn it had already
	// reached before the pause.
	parkAbandoned := false
	if s.opts.StartParked && s.opts.Interactive && s.opts.SteerQueue != nil {
		var resumedWithInput bool
		s.messages, s.lastCtxTokens, resumedWithInput = parkForOperatorTurn(ctx, s.opts, s.messages, 0, s.lastCtxTokens, s.preambleTokens, s.emit, nil)
		if !resumedWithInput {
			// Cancelled while waiting. The run ends on the end_turn it had
			// already reached before the pause; skipping the loop entirely lets
			// the shared terminal block below emit it, so there is one
			// EventDone site rather than two that can drift.
			s.stopReason = "end_turn"
			parkAbandoned = true
		}
	}

	// A resumed run that was held for review is held again here, on the answer
	// it was holding. Approve ends it on that answer (an interactive run then
	// waits for its next message, as it would have); feedback continues the
	// loop with the feedback appended; reject ends it rejected.
	if h := s.opts.ResumeHeld; h != nil && !parkAbandoned && s.opts.SteerQueue != nil {
		s.reviewRound = h.Round
		s.finalText = lastAssistantText(s.messages)
		outcome := reviewApproved
		// A hook's hold is restored whether or not review is armed: arming
		// never took it, so disarming cannot have released it.
		if h.HeldBy != "" || s.opts.reviewAtBoundary(ctx) {
			heldSince := h.HeldAt
			if heldSince.IsZero() {
				heldSince = time.Now()
			}
			s.messages, s.lastCtxTokens, outcome = parkForReview(ctx, s.opts, s.messages, h.SinceTurn, h.Round, s.lastCtxTokens, s.preambleTokens, time.Time{}, heldSince, h.HeldBy, s.emit)
		}
		switch outcome {
		case reviewExpired:
			s.stopReason = StopReasonReviewExpired
			parkAbandoned = true
		case reviewAborted:
			err := ctx.Err()
			if err == nil {
				err = errReviewAbandoned
			}
			return false, exitReturn(RunResult{StopReason: "cancelled", FinalText: s.finalText, Usage: s.totalUsage}, err)
		case reviewRejected:
			s.stopReason = StopReasonRejected
			parkAbandoned = true
		case reviewApproved:
			s.stopReason = "end_turn"
			parkAbandoned = true
			if s.opts.interactiveAtBoundary(ctx) {
				var resumedWithInput bool
				s.messages, s.lastCtxTokens, resumedWithInput = parkForOperatorTurn(ctx, s.opts, s.messages, h.SinceTurn, s.lastCtxTokens, s.preambleTokens, s.emit, nil)
				parkAbandoned = !resumedWithInput
			} else {
				// Finishing on the approved answer, as the loop's own end of
				// turn does: a message waiting is answered first.
				var compacted, took bool
				s.messages, compacted, took = finishSteer(s.opts, s.messages, s.iterCap > 0, s.emit)
				if compacted {
					s.lastCtxTokens = estimatePromptTokens(s.preambleTokens, s.messages)
				}
				parkAbandoned = !took
			}
		}
	}

	// A resumed run that was waiting for its background children when it
	// paused waits for them again here. The wake is the one it would have had:
	// a note naming how each ended — those that ended while it was paused
	// included — then its next turn.
	if s.opts.ResumeAwaitingChildren && s.opts.RestoreBackground != nil && !parkAbandoned {
		note, noted, ok := parkForChildren(ctx, s.opts, s.bg, 0, s.emit)
		if !ok {
			err := ctx.Err()
			if err == nil {
				err = context.Canceled
			}
			return false, exitReturn(RunResult{StopReason: "cancelled", FinalText: lastAssistantText(s.messages), Usage: s.totalUsage}, err)
		}
		s.messages = appendChildrenNote(s.messages, note, noted, false, s.emit)
	}

	return parkAbandoned, loopExit{}
}

// iteration runs one turn of the loop: the boundary work, the model call,
// what follows the turn, and the turn's tool calls. It returns where the loop
// goes next; a turn that ran its tools starts the next iteration.
func (s *runState) iteration(ctx context.Context, iter int) loopExit {
	// v0.10.0 OTEL: one loomcycle.iteration span per turn. Nested
	// under the caller-opened loomcycle.run span (api/http opens
	// the run span at each of the 4 run-creation sites). The
	// iteration body has multiple exit paths (fallback continue,
	// unrecoverable return, terminal break, normal fall-through),
	// so End() is called explicitly at each. It stayed explicit when
	// the body became this method: some exits do work after End
	// (reclaiming the run slot, releasing the turn), and a deferred End
	// would move the span's end past it.
	iterCtx, iterSpan := lcotel.RecordIteration(ctx, iter)

	// RFC BH: release the PREVIOUS turn's cancel ctx + registry token at the top
	// of each iteration — before any early-return path below (pause-gate,
	// context-transform) — so nothing leaks and a cancel racing the inter-turn
	// boundary finds no armed token (409). This turn re-arms lower, right before
	// the model call. No-ops on the first iteration and after a park (already
	// disarmed there).
	s.disarmTurn()
	s.turnCancelFn(nil)

	iterCtx, ex := s.beginIteration(ctx, iterCtx, iterSpan, iter)
	if ex.ctl != loopProceed {
		return ex
	}

	s.takeBoundaryInput()
	s.messages = s.opts.appendWorkspaceNote(iterCtx, s.messages)

	// Auto / self-requested context distillation — also a clean boundary
	// (drainSteer ran; no tool cycle is mid-flight). Fires when the agent asked
	// (Context op=compact) OR the PREVIOUS iteration's footprint crossed the
	// configured threshold. In recap mode (RFC CR L1) the loop recaps inline;
	// otherwise it compacts (L0). The two are mutually exclusive per run —
	// choosing recap bypasses the compaction auto-trigger. The smaller next
	// request self-debounces. Applies to ALL runs (interactive + autonomous).
	s.evictAtBoundary() // before and after the gate: see there
	s.distillAtBoundary(iterCtx, iter)
	s.evictAtBoundary()

	// Context footprint (input+cache of the last completed turn, or the
	// post-compaction estimate when a compaction just ran above) so Context
	// op=self can show the agent how full its window is — the signal it needs
	// to decide whether to self-compact (op=compact). Stamped HERE, below
	// drainSteer + auto/self compaction, so a same-turn op=self never reports
	// the stale pre-compaction footprint. 0 on the first iteration.
	iterCtx = tools.WithContextUsage(iterCtx, s.lastCtxTokens, s.lastWindow)
	// Stamped HERE, beside the footprint, so the two cannot describe
	// different iterations. The footprint alone is a trap: an agent told it
	// is at 99% calls op=compact, and if distillation is declining
	// structurally that call reaches the same decline and teaches nothing.
	iterCtx = tools.WithLastDistill(iterCtx, s.lastDistill)

	// Context-transform plugins (RFC Z / F43): run the configured chain on a
	// COPY of the outbound context — the loop's canonical system/messages
	// (and so the persisted transcript + code-js replay input) stay
	// untouched. Skipped for the synthetic code-js provider (local replay,
	// no external leak; redacting its bytes would trip replay divergence).
	// No caching in this version — the chain re-runs over the copy each turn.
	reqSystem, reqMessages, ex := s.outboundContext(iterCtx, iter)
	if ex.ctl != loopProceed {
		return ex
	}

	// RFC BH: arm the per-turn cancel token covering THIS turn's model call +
	// tool dispatch (the previous turn was released at the top of the loop).
	// turnCtx is a child of the RUN ctx, so a whole-run cancel STILL cascades to
	// the turn; a turn-cancel fires only turnCtx (cause ErrTurnCancelled, run ctx
	// alive) and is caught below. When ArmTurnCancel is nil the token is never
	// fired, so turnCtx behaves exactly like iterCtx — the loop stays
	// byte-identical.
	turnCtx := s.armTurn(iterCtx)

	req := s.buildRequest(reqSystem, reqMessages)
	// code-js replays its script from the start against the tools it is
	// offered, so a tool withdrawn mid-run would undefine a call the script
	// already made and fail the run. It keeps its schema; the dispatcher
	// refuses the call (acl_denied), which the script reads as a failed call.
	if s.opts.Provider.ID() != codeJSProviderID {
		liveToolSchema(iterCtx, &req)
	}
	// The timer is started here and handed down rather than returned with
	// the turn: a pointer that leaves callModel would be a heap allocation on
	// every model call.
	callTimer := providers.StartCallTimer(s.opts.Now)
	t, ex := s.callModel(ctx, turnCtx, iterSpan, iter, req, callTimer)
	if ex.ctl != loopProceed {
		return ex
	}

	s.recordTurn(t, callTimer)

	if ex := s.endTurn(ctx, turnCtx, iterSpan, iter, t); ex.ctl != loopProceed {
		return ex
	}

	if ex := s.dispatchTools(ctx, turnCtx, iterSpan, iter, t.pendingTools); ex.ctl != loopProceed {
		return ex
	}

	// Normal fall-through to next iteration. Disarm the turn-cancel token at
	// this turn boundary so a cancel racing the inter-turn gap finds nothing
	// armed (409) rather than firing a spent token (RFC BH §9.4); the next turn
	// re-arms. End the iteration span here — the for loop's continue opens a
	// fresh one.
	s.disarmTurn()
	iterSpan.End()
	// The next request carries this turn's answer and its tool results on
	// top of what the call just measured.
	s.pendingTokens = estimateMessageTokens(s.messages[len(s.messages)-2:])
	if grantsClosingTurn(iter, s.iterCap, s.unboundedIters) {
		s.closingTurn = true
	}
	return loopExit{ctl: loopNext}
}

// finish ends the run after its loop: it names how the loop ran out, parses
// a structured answer, and emits the run's EventDone.
func (s *runState) finish() (RunResult, error) {
	// RFC BH: release the last turn's cancel ctx once the loop has exited (break or
	// MaxIterations exhaustion). The run-exit defer would catch it too, but calling
	// it here keeps the context lifecycle explicit + go-vet clean.
	s.turnCancelFn(nil)

	// If the for loop exited by exhausting MaxIterations while the model was
	// still mid-tool-use, the stop_reason will be stuck at "tool_use" but no
	// tools ran on this final iteration. Surface that distinctly to the
	// caller — they can decide whether to bump MaxIterations and retry, or
	// surface a different error to the user.
	// The same exhaustion after a turn the model never answered: an operator
	// turn, a review's feedback or a hook's block appended on the last
	// iteration, then `continue` found no iteration left. The stop reason is
	// still the previous answer's end_turn, which would record the run as
	// finished on an answer that was sent back, with the turn unanswered.
	if s.stopReason == "end_turn" && len(s.messages) > 0 && s.messages[len(s.messages)-1].Role == "user" {
		s.stopReason = "max_iterations"
	}
	if s.stopReason == "tool_use" {
		s.stopReason = "max_iterations"
		// An unbounded-iterations provider (code-js) is exempt from the
		// MaxIterations cap and bounded by its run-level timeout instead, so
		// reaching iterCap here means the runaway hard ceiling — run() kept
		// requesting tool calls without returning AND the timeout never fired.
		// That's a non-terminating tool-call loop (a code-agent bug), not a too-
		// small cap; name it accordingly. (Capability-driven, not ID-coupled.)
		if s.unboundedIters {
			slog.Warn("code agent hit the runaway call ceiling without returning — a code-agent is bounded by its run timeout (providers.code-js.options.run_timeout_seconds), not by iteration count; this indicates a tool-call loop that never terminates",
				"agent", s.opts.AgentName, "ceiling", s.iterCap)
		}
	}

	if err := s.opts.abandonedAnswer(); err != nil {
		return RunResult{StopReason: "cancelled", FinalText: s.finalText, Usage: s.totalUsage}, err
	}

	// A park whose idle deadline passed ended the run, on the answer it had
	// given.
	if s.opts.idledOut {
		s.stopReason = StopReasonIdleTimeout
	}

	// Parsed before EventDone so an unparseable answer's report precedes it.
	// A rejected answer is parsed too: it is still the answer, and what reads
	// it — a team's sink message, the run row — decides what the rejection
	// means. An answer that does not parse only leaves Structured empty; the
	// run stays rejected.
	var structured map[string]any
	if s.stopReason == "end_turn" || s.stopReason == StopReasonIdleTimeout || EndsRejected(s.stopReason) {
		structured = s.outputFormat.structured(s.finalText, s.emit)
	}
	s.emit(providers.Event{Type: providers.EventDone, StopReason: s.stopReason, Usage: &s.totalUsage})

	return RunResult{
		StopReason: s.stopReason,
		FinalText:  s.finalText,
		Iterations: iterationCount(s.messages),
		Usage:      s.totalUsage,
		Structured: structured,
	}, nil
}

// beginIteration is an iteration's boundary work before it takes any input:
// the cancellation check, a queue-aware move, the per-iteration ctx stamps (returned), the heartbeat,
// and the pause and budget gates, either of which can end the run here.
func (s *runState) beginIteration(ctx, iterCtx context.Context, iterSpan trace.Span, iter int) (context.Context, loopExit) {
	// A cancelled run stops here, at the top of its iteration, as a stateful
	// run stops at the top of its step: before the queue move, the
	// heartbeat, the pause park and the request. Without it the cancel was
	// found only by the model call or a park, after a heartbeat and a pause
	// check spent on a run that had already ended.
	if err := ctx.Err(); err != nil {
		iterSpan.End()
		return iterCtx, exitReturn(RunResult{StopReason: "cancelled", Iterations: iter, Usage: s.totalUsage}, err)
	}
	// Before anything below computes or reads a provider's queue.
	if err := takeSlotBack(ctx, s.opts, s.opts.ArmTurnCancel, s.emit); err != nil {
		iterSpan.End()
		if errors.Is(err, ErrTurnCancelled) {
			// Stopped before its turn computed anything: it parks again, as
			// for a turn stopped while its call waits (callFailed).
			var resumed bool
			s.messages, s.lastCtxTokens, resumed = finishTurnCancel(ctx, s.opts, s.messages, iter, s.lastCtxTokens, s.preambleTokens, reasonFromCause(err), s.emit, func() {})
			if !resumed {
				return iterCtx, loopExit{ctl: loopEnd}
			}
			return iterCtx, loopExit{ctl: loopNext}
		}
		return iterCtx, exitReturn(RunResult{StopReason: "cancelled", Iterations: iter, Usage: s.totalUsage}, err)
	}
	// Queue-aware routing after the start (queueMoveAt). First here, before
	// steer: the stateful loop moves after its steer instead, because its
	// move needs the step's rebuilt conversation.
	s.movedForQueue = queueMoveAt(ctx, s.opts, iter, s.movedForQueue, s.firstTurnSucceeded, s.messages, s.emit)

	// Stamp the CURRENTLY-resolved provider/model onto the per-iteration
	// ctx so the Context tool's op=self can report them to the agent
	// (non-secret introspection). Per-iteration, not once at Run start,
	// because tryProviderFallback swaps opts.Provider/opts.Model in place
	// — this keeps op=self truthful about what the agent is actually
	// running on after a fallback. Tools dispatched this iteration receive
	// iterCtx, so the value reaches them without per-tool wiring.
	iterCtx = stampIteration(iterCtx, s.opts, iter, s.iterCap, s.unboundedIters)
	// NB: the context-footprint stamp (tools.WithContextUsage) is applied
	// LOWER — after drainSteer + auto/self compaction — so a same-turn
	// op=self never reports a stale pre-compaction footprint.

	// Heartbeat and cooperative pause at the top of each iteration
	// (heartbeatAndPause). The cancel result carries no Iterations, unlike
	// the stateful loop's, which also carries Σ: each loop keeps its own
	// result fields.
	if err := heartbeatAndPause(iterCtx, s.opts); err != nil {
		iterSpan.End()
		return iterCtx, exitReturn(RunResult{StopReason: "cancelled", Usage: s.totalUsage}, ctx.Err())
	}
	// After the park, so a run resumed into a spent budget stops here too.
	// Asked before every model call (overBudget, emitted as well as returned:
	// the event is what the transcript keeps and what a stream that is not
	// HTTP's ends on). This loop makes one model call per iteration — a
	// retry or a fallback starts a new iteration — so once per iteration is
	// before every call; the stateful loop asks before each re-prompt too.
	if err := overBudget(*s.opts, s.emit); err != nil {
		iterSpan.End()
		return iterCtx, exitReturn(RunResult{StopReason: StopReasonTokenLimit, Iterations: iter, Usage: s.totalUsage}, err)
	}

	return iterCtx, loopExit{}
}

// takeBoundaryInput appends what arrived for the run between turns: operator
// steer messages, then a note on background children that ended.
func (s *runState) takeBoundaryInput() {
	// Mid-turn steering (internal/steer): drain any operator-injected
	// instructions and append each as a user turn BEFORE this iteration's
	// provider call. Drained ONLY here, at the top of the iteration —
	// never between a tool_use assistant turn and its tool_results user
	// turn (which would orphan the tool_use and 400 the provider). After
	// a tool round the messages end [...assistant(tool_use),
	// user(tool_results)]; appending a user(steer) turn yields consecutive
	// user turns, which every provider accepts (replay already emits them).
	if s.opts.SteerQueue != nil {
		var steerCompacted bool
		s.messages, steerCompacted = drainSteer(s.opts.SteerQueue, s.messages, s.opts.OnSteer, s.opts.takeChannel, s.emit)
		if steerCompacted {
			// A steer-delivered compaction shrank the running history; refresh
			// the footprint so the auto-compact check + op=self below reflect
			// the compacted size, not the stale pre-compaction value.
			s.lastCtxTokens = estimatePromptTokens(s.preambleTokens, s.messages)
			s.pendingTokens = 0 // the estimate covers the whole history
		}
	}
	// Background children that ended since the last call are named in one
	// note, here — after the last tool results, never between a tool_use
	// and its result — the boundary operator messages use.
	if note, noted := s.bg.TakeNotes(); note != "" {
		s.messages = appendChildrenNote(s.messages, note, noted, false, s.emit)
	}

}

// distillAtBoundary is an iteration's distillation gate: recap, compaction as
// the second tier, and the exhaustion report when neither reclaimed the
// window. It runs at the top of an iteration, after operator input is drained
// and before the request is built, and only ever replaces s.messages.
func (s *runState) distillAtBoundary(iterCtx context.Context, iter int) {
	selfReq := s.compactRequested.Swap(false)
	used := s.lastCtxTokens + s.pendingTokens
	s.pendingTokens = 0
	// The gate opens on EITHER threshold. A mode whose primary sits above
	// the backstop — or whose primary cannot fire at all — must still reach
	// compaction, or the window fills with nothing consulted.
	var primaryDue bool
	if s.recapMode {
		primaryDue = shouldAutoRecap(s.opts.Context, used, s.lastWindow, iter, s.lastCompactIter)
	} else {
		primaryDue = shouldAutoCompact(s.opts.Compaction, used, s.lastWindow, iter, s.lastCompactIter)
	}
	backstopDue := iter > s.lastCompactIter+1 &&
		backstopAvailable(s.opts.Compaction) &&
		aboveBackstop(s.opts.Compaction, used, s.lastWindow)
	distill := selfReq || primaryDue || backstopDue
	if distill {
		trigger := "auto"
		if selfReq {
			trigger = "self"
		}
		// The debounce advances on every ATTEMPT, not only on success.
		// It used to sit inside the `if did` blocks below, so a decline
		// left it untouched, the gate re-fired on the very next iteration,
		// and a summarize call was burned every iteration for the rest of
		// the run — against a condition that could not change.
		s.lastCompactIter = iter
		s.iterVerdicts = nil
		reclaimed := false
		if s.recapMode {
			if newMsgs, did := maybeRecap(iterCtx, *s.opts, s.messages, used, s.lastWindow, s.distillEmit, trigger); did {
				s.messages = newMsgs
				s.lastCtxTokens = estimatePromptTokens(s.preambleTokens, s.messages)
				reclaimed = true
			}
		}
		// ⚠️ THE SECOND TIER. Compaction is reachable from EVERY mode, not
		// only append — which is the whole point: a recap that declines used
		// to leave nothing else to try, and the run climbed to the limit.
		//
		// It is the right last resort precisely because it fails
		// DIFFERENTLY: empty_summary is a property of the recap budget and
		// the recap prompt, and a compaction summary runs on neither. A
		// second tier that failed for the same reasons would be theatre.
		//
		// Reached when the mode's own distiller did not reclaim AND the
		// footprint is at the backstop. In append mode compaction IS the
		// primary, so this is its only invocation there.
		if !reclaimed && (backstopDue || selfReq || !s.recapMode) &&
			backstopAvailable(s.opts.Compaction) {
			if newMsgs, did := maybeAutoCompact(iterCtx, *s.opts, s.messages, used, s.lastWindow, s.distillEmit, trigger); did {
				s.messages = newMsgs
				// Compaction shrank the history; refresh the footprint so
				// op=self below reflects the compacted size, not the
				// pre-compaction value (the next turn's usage overwrites it).
				s.lastCtxTokens = estimatePromptTokens(s.preambleTokens, s.messages)
				reclaimed = true
			}
		}
		// Nothing reclaimed the window, and the footprint is at the point
		// where something should have. Say so — this is the run heading for
		// the provider's limit, and it is the one condition an operator must
		// never have to infer from an absence of events.
		if !reclaimed && s.footprintMeasured &&
			aboveBackstop(s.opts.Compaction, s.lastCtxTokens, s.lastWindow) {
			reportExhausted(s.distillEmit, s.seenExhausted, s.opts.Compaction,
				s.lastCtxTokens, s.lastWindow, s.iterVerdicts)
		}
	}

}

// outboundContext is the system prompt and conversation this turn sends:
// the canonical ones, or a copy the context-transform plugins rewrote.
func (s *runState) outboundContext(iterCtx context.Context, iter int) ([]providers.ContentBlock, []providers.Message, loopExit) {
	reqSystem, reqMessages, perr := transformOutbound(iterCtx, s.opts, s.system, s.messages, s.emit)
	if perr != nil {
		return nil, nil, exitReturn(failedResult(iter, s.totalUsage), perr)
	}
	return reqSystem, reqMessages, loopExit{}
}

// liveToolSchema withholds from this call the tools the run's caller may no
// longer invoke (LOOMCYCLE_ACL_LIVE; a no-op without it). A forced
// tool_choice that names a withheld tool, or asks for any tool when none is
// left, falls back to auto: a provider refuses a choice the schema cannot
// satisfy, and the dispatcher refuses the call anyway.
func liveToolSchema(ctx context.Context, req *providers.Request) {
	specs := tools.LiveToolSpecs(ctx, req.Tools)
	if len(specs) == len(req.Tools) {
		return
	}
	req.Tools = specs
	switch req.ToolChoice.Mode {
	case providers.ToolChoiceRequired:
		if len(specs) == 0 {
			req.ToolChoice = providers.ToolChoice{}
		}
	case providers.ToolChoiceTool:
		offered := false
		for _, sp := range specs {
			offered = offered || sp.Name == req.ToolChoice.Name
		}
		if !offered {
			req.ToolChoice = providers.ToolChoice{}
		}
	}
}

// armTurn arms the cancel of the turn about to start and returns its ctx.
func (s *runState) armTurn(iterCtx context.Context) context.Context {
	var turnCtx context.Context
	turnCtx, s.turnCancelFn = context.WithCancelCause(iterCtx)
	s.disarmTurn = func() {}
	if s.opts.ArmTurnCancel != nil {
		s.disarmTurn = s.opts.ArmTurnCancel(s.turnCancelFn)
	}
	return turnCtx
}

// buildRequest assembles this turn's request from the outbound context and
// the run's current target, policies and sampling. It also records the
// run's first prompt.
func (s *runState) buildRequest(reqSystem []providers.ContentBlock, reqMessages []providers.Message) providers.Request {
	// A retune adopted at the last operator turn replaced the source a policy
	// was built from; rebuild it so this call, not a later one, carries it.
	s.toolChoice = s.toolChoice.adopt(s.opts.ToolChoice, s.toolSpecs, s.emit)
	s.outputFormat = s.outputFormat.adopt(s.opts.OutputFormat)
	s.publishAnswerShape()
	// RFC DI: re-checked per request so a fallback onto a target that cannot
	// enforce the choice is reported too; a no-op while the target is unchanged.
	s.toolChoice.reportIfUnenforced(s.opts.Provider, s.opts.Model, s.opts.Effort, s.emit)
	req := s.requestFor(reqSystem, reqMessages, s.emit)
	if s.closingTurn {
		closingTurnRequest(&req, *s.opts)
	}
	if !s.promptSnapshotted {
		// RFC DI: what the model was first asked, exactly as sent. Once
		// per loop entry; a resumed run records the prompt it resumed with.
		s.promptSnapshotted = true
		s.emit(providers.Event{Type: providers.EventPromptSnapshot, PromptSnapshot: providers.NewPromptSnapshot(req.System, req.Messages)})
	}
	return req
}

// requestFor is the request a call with this outbound context makes on the
// run's current target, policies and sampling, with no side effect of its
// own beyond what emit is told (an unenforced output_format). The turn's
// request and the suggestion's (RFC IS) are both built here, so the two
// cannot differ in anything but what the suggestion adds on top.
func (s *runState) requestFor(reqSystem []providers.ContentBlock, reqMessages []providers.Message, emit func(providers.Event)) providers.Request {
	// RFC DI: a target that does not show the model the schema gets it in
	// the system prompt. Appended to a copy, per call, so a fallback onto a
	// native target drops it again and the canonical system stays untouched.
	if note, ok := s.outputFormat.promptNote(s.opts.Provider, s.opts.Model, len(s.toolSpecs) > 0); ok {
		reqSystem = append(reqSystem[:len(reqSystem):len(reqSystem)], note)
	}
	req := providers.Request{
		Model:            s.opts.Model,
		System:           reqSystem,
		Messages:         reqMessages,
		Tools:            s.toolSpecs,
		ToolChoice:       s.toolChoice.forCall(),
		OutputFormat:     s.outputFormat.forCall(s.opts.Provider, s.opts.Model, len(s.toolSpecs) > 0, emit),
		MaxTokens:        s.opts.MaxTokens,        // 0 → driver default
		MaxContextTokens: s.opts.MaxContextTokens, // 0 → driver/provider default (RFC CJ)
		Effort:           s.opts.Effort,           // "" → driver default; PR 3 wires per-driver translation
		// OnEvent lets the driver fire pre-channel events (currently
		// EventRetry during a 429 sleep) directly to the same caller
		// hook the loop uses for response events. Without this hop
		// the retry would be invisible to SSE consumers.
		OnEvent:     emit,
		PromptCache: promptCacheFor(s.opts.PromptCache),
	}
	// Map the resolved per-agent sampling params onto the flat Request
	// fields (each driver applies the subset its provider supports).
	if sm := s.opts.Sampling; sm != nil {
		req.Temperature = sm.Temperature
		req.TopP = sm.TopP
		req.TopK = sm.TopK
		req.FrequencyPenalty = sm.FrequencyPenalty
		req.PresencePenalty = sm.PresencePenalty
		req.Seed = sm.Seed
		req.Stop = sm.Stop
	}
	return req
}

// callModel makes this turn's provider call and reads its response. A call
// that fails leaves the iteration: a cancelled turn parks, a retryable error
// retries the same provider or falls back to another, and anything else ends
// the run.
func (s *runState) callModel(ctx, turnCtx context.Context, iterSpan trace.Span, iter int, req providers.Request, callTimer *providers.CallTimer) (turnOutput, loopExit) {
	mc := s.startModelCall(ctx, turnCtx, req, callTimer)
	// A fallback swaps the run's provider and model in place; the next
	// call's span names where it came from.
	fromProvider, fromModel := s.opts.Provider.ID(), s.opts.Model
	defer func() {
		if s.opts.Provider.ID() != fromProvider || s.opts.Model != fromModel {
			s.fallbackFrom = fromProvider + "/" + fromModel
		}
	}()
	// A call that ends before its done event reports no usage; est sizes it
	// so it can be charged (RunOptions.ChargeEstimate).
	var est *usageest.Call
	if s.opts.ChargeEstimate != nil {
		est = usageest.Start(&req)
	}
	ch, err := s.opts.Provider.Call(mc.Ctx(), req)
	if err != nil {
		// Ended before callFailed, which may sleep a retry backoff that is
		// not this call's time.
		mc.End(err.Error())
		return turnOutput{}, s.callFailed(ctx, turnCtx, iterSpan, iter, err)
	}
	// Call() succeeded — the connection / driver was healthy
	// enough to open the response stream. Reset the same-provider
	// retry counter so the next retryable error (if any) starts
	// from a fresh budget. In-stream errors below have their own
	// retry path.
	s.sameProviderRetries = 0

	t, ex := s.readTurn(ctx, turnCtx, iterSpan, iter, ch, callTimer, mc, est)
	// The stream is drained on every readTurn exit. A call that ended without
	// a done or error event (a cancel, a hang-up) ends its span here.
	mc.End("the response stream ended before the model finished its turn")
	// Drained, so a driver's partial report is in. A call the run or turn
	// cancel cut off, or one a mid-stream error ended (before a retry, a
	// fallback or the run's failure), is charged here, once per call.
	if n := est.Estimate(); n > 0 {
		s.opts.ChargeEstimate(n)
	}
	return t, ex
}

// ModelCall is one call's loomcycle.model.call span. It ends at the call's
// done or error event — not when readTurn returns, which may be after a
// retry backoff — or, for a call that never got that far, at End. Observe and
// End are called from one goroutine: the one reading the call's stream.
type ModelCall struct {
	ctx      context.Context // the provider is called with it
	span     trace.Span
	runCtx   context.Context
	turnCtx  context.Context
	timer    *providers.CallTimer
	provider string
	model    string
	price    func(provider, model string, u *providers.Usage) (float64, string)
	ended    bool
	// ownTimer: the timer is this span's alone, so Observe feeds it; inside
	// the loop the caller feeds the timer it also stamps usage with.
	ownTimer bool
	// noTrace: a failure is recorded by class only.
	noTrace bool
	// output collects the answer while the run captures content (nil
	// otherwise, so a run without capture does no work for it).
	output *capturedOutput
}

func (s *runState) startModelCall(runCtx, turnCtx context.Context, req providers.Request, timer *providers.CallTimer) *ModelCall {
	mc := startModelCall(runCtx, turnCtx, modelPurposeTurn, s.opts.Provider, req, timer, s.opts.PriceCall, s.fallbackFrom)
	s.lastCallFellBack = s.fallbackFrom != ""
	s.fallbackFrom = ""
	return mc
}

// Ctx is the ctx the provider is called with, so its attempt spans nest
// under the model-call span.
func (m *ModelCall) Ctx() context.Context { return m.ctx }

// StartModelCall opens the model-call span of a call made outside a run's
// loop — the LLM gateway — for purpose. ctx decides whether a call that
// ends unfinished was cancelled; call the provider with the result's Ctx,
// feed every event to Observe, and End it on every exit (a no-op once the
// stream's done or error event ended it). price may be nil.
//
// noTrace marks a call whose content is stored nowhere (its caller's runs are
// no-trace): the span then carries no request parameters and records a
// failure by class, never the provider's error text, which can quote the
// request. A call inside a run reads it off the run identity as well.
func StartModelCall(ctx context.Context, purpose string, provider providers.Provider, req providers.Request,
	price func(string, string, *providers.Usage) (float64, string), noTrace bool) *ModelCall {
	mc := startModelCallNoTrace(ctx, ctx, purpose, provider, req, providers.StartCallTimer(nil), price, "", noTrace)
	mc.ownTimer = true
	return mc
}

// The purposes a loop model call is made for (loomcycle.model.purpose).
const (
	modelPurposeTurn      = "turn"
	modelPurposeEmitState = "emit_state"
	modelPurposeSummary   = "summary" // a summary made with no purpose on its ctx
)

// startModelCall opens the model-call span of one call of provider. runCtx
// decides whether an unfinished call was cancelled; the provider is called
// with the returned ModelCall's ctx, a child of turnCtx. price may be nil.
func startModelCall(runCtx, turnCtx context.Context, purpose string, provider providers.Provider, req providers.Request,
	timer *providers.CallTimer, price func(string, string, *providers.Usage) (float64, string), fallbackFrom string) *ModelCall {
	return startModelCallNoTrace(runCtx, turnCtx, purpose, provider, req, timer, price, fallbackFrom, false)
}

func startModelCallNoTrace(runCtx, turnCtx context.Context, purpose string, provider providers.Provider, req providers.Request,
	timer *providers.CallTimer, price func(string, string, *providers.Usage) (float64, string), fallbackFrom string, noTrace bool) *ModelCall {
	// A no-trace run's calls are no-trace whoever starts them.
	noTrace = noTrace || tools.RunIsNoTrace(runCtx)
	mctx, span := lcotel.RecordModelCall(turnCtx, lcotel.ModelCallAttrs{
		NoTrace:      noTrace,
		Purpose:      purpose,
		Provider:     provider.ID(),
		Model:        req.Model,
		Tier:         tools.RunIdentity(runCtx).ModelTier,
		Effort:       req.Effort,
		Temperature:  req.Temperature,
		TopP:         req.TopP,
		MaxTokens:    req.MaxTokens,
		FallbackFrom: fallbackFrom,
	})
	mc := &ModelCall{ctx: mctx, span: span, runCtx: runCtx, turnCtx: turnCtx, timer: timer,
		provider: provider.ID(), model: req.Model, price: price, noTrace: noTrace}
	if !noTrace && span.IsRecording() && lcotel.ContentCaptureFrom(mctx) != nil {
		lcotel.SetModelInputContent(mctx, span, capturedParts(req.System), capturedMessages(req.Messages))
		mc.output = &capturedOutput{}
	}
	return mc
}

// Observe ends the span at the stream's first terminal event.
func (m *ModelCall) Observe(ev providers.Event) {
	if m.ownTimer {
		m.timer.Observe(ev)
	}
	if m.ended {
		return
	}
	if m.output != nil {
		m.output.observe(ev)
	}
	switch ev.Type {
	case providers.EventDone:
		r := lcotel.ModelCallResult{FinishReason: ev.StopReason, TTFT: m.timer.TTFT()}
		if u := ev.Usage; u != nil {
			// The call-lane wait rides the done event only. Taken out of the
			// TTFT so it measures the provider, not the queue in front of it —
			// whether or not the span records: the TTFT metric reads it too.
			if lw := time.Duration(u.LaneWaitMs) * time.Millisecond; lw > 0 {
				r.LaneWait = lw
				r.TTFT = max(r.TTFT-lw, 0)
			}
			// Pricing is work for the span alone: skipped when nothing records it.
			if m.span.IsRecording() {
				r.Usage = m.usage(*u)
			}
		}
		m.finish(r)
	case providers.EventError:
		m.End(ev.Error)
	}
}

func (m *ModelCall) usage(u providers.Usage) *lcotel.ModelUsage {
	mu := &lcotel.ModelUsage{
		ResponseModel:    u.Model,
		InputTokens:      u.InputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadTokens,
		CacheWriteTokens: u.CacheCreationTokens,
	}
	if m.price != nil {
		model := u.Model
		if model == "" {
			model = m.model
		}
		if cost, cur := m.price(m.provider, model, &u); cur == "USD" {
			mu.CostUSD, mu.CostKnown = cost, true
		}
	}
	return mu
}

// End ends a call that did not finish: a cancel of the run or the turn, or a
// failure described by msg. A no-trace run's span names the failure only.
func (m *ModelCall) End(msg string) {
	if m.ended {
		return
	}
	r := lcotel.ModelCallResult{TTFT: m.timer.TTFT()}
	switch {
	// The run's own cancel, or the operator's turn cancel. Not turnCtx.Err()
	// alone: the loop releases the turn ctx on its failure exits too.
	case m.runCtx.Err() != nil, errors.Is(context.Cause(m.turnCtx), ErrTurnCancelled):
		r.Cancelled = true
	case m.noTrace:
		r.ErrMessage = "provider call failed"
	default:
		r.ErrMessage = msg
	}
	m.finish(r)
}

func (m *ModelCall) finish(r lcotel.ModelCallResult) {
	m.ended = true
	if m.output != nil {
		// What streamed before a failure or a cancel is recorded too.
		lcotel.SetModelOutputContent(m.ctx, m.span, m.output.message(r.FinishReason))
	}
	lcotel.SetModelCallResult(m.span, r)
	m.span.End()
}

// callFailed handles a provider call that returned an error instead of a
// stream. It never proceeds: every outcome leaves the iteration.
func (s *runState) callFailed(ctx, turnCtx context.Context, iterSpan trace.Span, iter int, err error) loopExit {
	// The operator cancelled this turn while its call was still waiting
	// (in a provider's call lane, or anywhere else Call blocks), so the
	// call failed with the turn's cancellation. That is the same event as
	// a cancel during generation and ends the same way: the run parks for
	// the operator's next message. It is checked before everything below
	// because it says nothing about the provider, so no retry, fallback
	// or resolver feedback applies. Nothing was generated, so the history
	// needs no repair.
	if s.opts.ArmTurnCancel != nil && ctx.Err() == nil && errors.Is(context.Cause(turnCtx), ErrTurnCancelled) {
		var resumed bool
		s.messages, s.lastCtxTokens, resumed = finishTurnCancel(ctx, s.opts, s.messages, iter, s.lastCtxTokens, s.preambleTokens, reasonFromCause(context.Cause(turnCtx)), s.emit, s.disarmTurn)
		iterSpan.End()
		if !resumed {
			return loopExit{ctl: loopEnd}
		}
		// The slot this call lent while it waited for its lane is taken
		// back at the top of the next iteration (takeSlotBack), whatever
		// provider the next turn goes to.
		return loopExit{ctl: loopNext}
	}
	// The run's own ctx ended while the call was out (blocked in a provider's
	// call lane, or a slow model before its headers), so the call failed with
	// the cancel. That is not a provider fault: no retry, fallback or
	// resolver feedback, and the run ends cancelled with the classified
	// cancelled event, as a cancel mid-stream does and as the stateful loop
	// ends the same case.
	if ctx.Err() != nil {
		return s.runEndedMidTurn(ctx, iterSpan, iter, "")
	}
	// v0.12.9 same-provider retry: when the operator opted
	// into MaxSameProviderRetries > 0, retryable errors
	// (429, 5xx, network) sleep with exponential backoff and
	// re-attempt the SAME (provider, model) before
	// MarkRateLimited cools the matrix entry and
	// tryProviderFallback escalates. Captures the common
	// case of a brief provider-side burst: real-world 429s
	// often clear within 1-3 seconds, well under the 30s
	// MarkRateLimited cooldown.
	if ctx.Err() == nil &&
		s.sameProviderRetries < s.opts.MaxSameProviderRetries &&
		providers.ClassifyError(err) == providers.ErrorClassRetryable {
		s.sameProviderRetries++
		backoff := sameProviderRetryBackoff(s.sameProviderRetries)
		s.emit(providers.Event{
			Type: providers.EventRetry,
			Retry: &providers.RetryInfo{
				Provider: s.opts.Provider.ID(),
				Attempt:  s.sameProviderRetries,
				WaitMs:   backoff.Milliseconds(),
				Reason:   providers.RetryReasonSchedule,
			},
		})
		select {
		case <-ctx.Done():
			// Cancelled while the retry waited: the same "cancelled mid-call"
			// end as a cancel during the call itself.
			return s.runEndedMidTurn(ctx, iterSpan, iter, "")
		case <-time.After(backoff):
		}
		lcotel.SetSpanErrorMessage(iterSpan, "provider call failed; same-provider retry scheduled")
		iterSpan.End()
		return loopExit{ctl: loopNext}
	}
	// Resolver feedback: a non-context error from Call() is
	// the driver giving up after its own retries. Route the
	// feedback by error class:
	//
	//   429 (rate limit) → MarkRateLimited (self-recovering
	//     30s cooldown; transient, not "model broken")
	//   5xx / model 404 / network → MarkStalled (15-min
	//     probe-gated recovery; "model is broken for a
	//     while, stop wasting calls")
	//   the OPERATOR's own key refused (a 401, or a body naming
	//     the key) → ReportOperatorKeyRefusal; the server takes the
	//     provider out only if its own probe is refused too
	//   400/403/422, or a tenant's/user's key refused → nothing
	//     shared (providers.StallsModel): the request, the model's
	//     access or the caller was wrong, not the model
	//
	// reportCallFault makes that decision for every call site.
	//
	// The split matters: pre-v0.12.7 MarkStalled treated 429
	// the same as 5xx, which under the x1000 load test
	// (2026-05-26) cascaded ~120 rate-limited runs into 800+
	// "no provider available" 503s for the rest of the probe
	// interval. PR #235 patched this with a skip-on-429
	// guard; this site is the structural fix — positive call
	// to the right method.
	//
	// ctx errors are user-side cancellation, not provider
	// faults — don't pollute the matrix on either path. RFC AX: an
	// operator-key refusal is a PER-RUN policy decision (this restricted
	// run may not use the operator key), not a model outage — marking the
	// (provider, model) stalled would poison the shared availability
	// matrix and wrongly exclude the model from OTHER (non-restricted)
	// runs for the probe interval. Skip matrix feedback for it.
	//
	// A cancelled TURN (turnCtx done, run ctx alive) is not a provider
	// fault either. Call can now sit in a provider's call lane for as long
	// as the queue is, so an operator cancelling the turn of a queued run
	// is an ordinary event — and must not mark a healthy model stalled.
	if ctx.Err() == nil && turnCtx.Err() == nil && !errors.Is(err, providers.ErrOperatorKeyForbidden) {
		reportCallFault(s.opts, err)
	}
	// v0.8.2: when the run carries a fallback policy and the
	// error class is retryable, swap to the next provider
	// and re-run this iteration. tryProviderFallback emits
	// EventProviderFallback (+ EventCacheInvalidated when
	// switching away from anthropic) and mutates opts in
	// place. Outcome==Switched → continue the outer loop
	// without surfacing the error. Other outcomes fall
	// through to the original error path. The fallback path
	// switches (provider, model), so the per-pair retry
	// budget resets — the new pair starts fresh.
	if tryProviderFallback(ctx, s.opts, &s.fallbackAttempts, err, s.emit, s.messages, s.firstTurnSucceeded) == fallbackOutcomeSwitched {
		s.sameProviderRetries = 0
		lcotel.SetSpanErrorMessage(iterSpan, "provider call failed; fallback engaged")
		iterSpan.End()
		return loopExit{ctl: loopNext}
	}
	s.emit(providers.Event{Type: providers.EventError, Error: err.Error()})
	if tools.RunIsNoTrace(ctx) {
		// A provider's error can quote the prompt; a no-trace run's
		// span is exported without it.
		lcotel.SetSpanErrorMessage(iterSpan, "provider call failed")
	} else {
		lcotel.SetSpanError(iterSpan, err)
	}
	iterSpan.End()
	s.turnCancelFn(nil) // RFC BH: release this turn's cancel ctx before terminating (no leak)
	return exitReturn(failedResult(iter, s.totalUsage), err)
}

// turnOutput is what one model call streamed back: the assistant turn's
// parts, how it stopped, and its usage.
type turnOutput struct {
	assistantBlocks        []providers.ContentBlock
	pendingTools           []providers.ToolUse
	iterText               string
	iterStop               string
	iterUsage              *providers.Usage
	iterReasoning          string
	iterReasoningSignature string
	// turnCancelledMidGen: the operator cancelled this turn while the model
	// was generating, read once, right after the stream ended.
	turnCancelledMidGen bool
}

// readTurn consumes the model's response stream for one turn. A stream error
// leaves the iteration — a same-provider retry or a fallback starts the next
// one, anything else ends the run — and so does a stream that closed without
// finishing.
func (s *runState) readTurn(ctx, turnCtx context.Context, iterSpan trace.Span, iter int, ch <-chan providers.Event, callTimer *providers.CallTimer, mc *ModelCall, est *usageest.Call) (turnOutput, loopExit) {
	// Collect this iteration: assistant text, any tool_use blocks, usage.
	var assistantBlocks []providers.ContentBlock
	var pendingTools []providers.ToolUse
	var iterText string
	var iterStop string
	var iterUsage *providers.Usage
	// iterReasoning holds the accumulated reasoning_content from
	// thinking-mode models (DeepSeek V4 Pro / deepseek-reasoner).
	// Stamped onto the assistant Message we append below so the
	// next iteration's request body echoes it back to the API
	// per DeepSeek's roundtrip contract. Empty for non-thinking
	// providers.
	var iterReasoning string
	// iterReasoningSignature holds the Anthropic extended-thinking block's
	// signature (paired with iterReasoning); stamped onto the assistant
	// Message so the Anthropic driver replays the thinking block, seal
	// included, on the tool-use continuation (else Anthropic 400s). Empty
	// for non-Anthropic / non-thinking turns.
	var iterReasoningSignature string
	// sawDone: the stream ended with the driver's EventDone. Every error
	// branch below leaves the iteration, so reaching the end of the range
	// without it means the stream just closed — see the check after it.
	var sawDone bool

	for ev := range ch {
		callTimer.Observe(ev)
		mc.Observe(ev)
		est.Note(ev)
		switch ev.Type {
		case providers.EventText:
			iterText += ev.Text
			s.emit(ev)
		case providers.EventThinking:
			// Forward the live reasoning trace to the consumer (SSE / gRPC /
			// adapters) so a UI can render "thinking…" as the model streams
			// it. Deliberately NOT accumulated into the assistant message
			// content and NOT echoed into the next request — the full trace
			// is carried separately on EventDone.Reasoning (see
			// providers.EventThinking). Before this case existed the switch
			// had no branch for EventThinking (and no default), so every
			// provider's streamed thinking was silently dropped here and
			// never reached any client — the driver emitted it, the loop ate
			// it. Regression: TestRun_ForwardsEventThinking.
			s.emit(ev)
		case providers.EventToolCall:
			// Some providers (Ollama) don't issue tool_call IDs. Anthropic
			// and OpenAI both 400 if we replay an empty-ID tool_use in the
			// next turn's history, so we synthesise one here. The synth ID
			// is deterministic per (run, iter, slot) so a replay produces
			// the same value.
			tu := *ev.ToolUse
			if tu.ID == "" {
				tu.ID = s.synthToolUseID(iter, len(pendingTools))
			}
			pendingTools = append(pendingTools, tu)
			assistantBlocks = append(assistantBlocks, providers.ContentBlock{
				Type:      "tool_use",
				ToolUseID: tu.ID,
				ToolName:  tu.Name,
				ToolInput: encodableInput(tu.Input),
			})
			shown := tu
			shown.Input = encodableInput(tu.Input)
			s.emit(providers.Event{Type: providers.EventToolCall, ToolUse: &shown})
		case providers.EventDone:
			sawDone = true
			iterStop = ev.StopReason
			// A copy: the loop stamps provider, window and timing onto
			// it below, and the provider's value is not ours to write —
			// a driver or fixture may hand the same *Usage to several
			// concurrent runs, which made those stamps a data race.
			iterUsage = nil
			if ev.Usage != nil {
				u := *ev.Usage
				iterUsage = &u
			}
			iterReasoning = ev.Reasoning
			iterReasoningSignature = ev.ReasoningSignature
		case providers.EventError:
			// RFC BH: an operator turn-cancel aborted this turn's stream (turnCtx
			// cancelled, RUN ctx still alive) — not a provider fault. Skip the
			// retry / fallback / matrix-feedback machinery below (which would
			// MarkStalled the model + could swap providers), drain the channel so
			// the sender goroutine doesn't leak, and let the post-stream
			// turn-cancel handler park the run.
			if ctx.Err() == nil && errors.Is(context.Cause(turnCtx), ErrTurnCancelled) {
				for range ch {
				}
				break
			}
			// The run's own ctx ended (its caller left, its deadline passed,
			// an API cancel): a driver whose read failed on the cancelled
			// request reports that as an error. It is the cancel, not a
			// provider fault.
			if ctx.Err() != nil {
				for range ch {
				}
				return turnOutput{}, s.runEndedMidTurn(ctx, iterSpan, iter, iterText)
			}
			// v0.8.2 classification: build the RAW error string so
			// the status-prefix regex sees the bare "<name>
			// <code>:" shape. The streamErr wrap below would
			// obscure that; reserved for the FINAL return value.
			rawErr := errors.New(ev.Error)

			// v0.12.9 same-provider retry on in-stream retryable
			// errors. Drain the rest of the channel (drivers may
			// emit a trailing EventDone after EventError; we must
			// consume it or the goroutine sending events leaks) and
			// re-attempt the same (provider, model). Same budget
			// as the Call() error path.
			if ctx.Err() == nil &&
				s.sameProviderRetries < s.opts.MaxSameProviderRetries &&
				providers.ClassifyError(rawErr) == providers.ErrorClassRetryable {
				for range ch {
				}
				s.sameProviderRetries++
				backoff := sameProviderRetryBackoff(s.sameProviderRetries)
				s.emit(providers.Event{
					Type: providers.EventRetry,
					Retry: &providers.RetryInfo{
						Provider: s.opts.Provider.ID(),
						Attempt:  s.sameProviderRetries,
						WaitMs:   backoff.Milliseconds(),
						Reason:   providers.RetryReasonSchedule,
					},
				})
				select {
				case <-ctx.Done():
					// Cancelled while the retry waited: ends as a cancel
					// mid-call does (runEndedMidTurn).
					return turnOutput{}, s.runEndedMidTurn(ctx, iterSpan, iter, iterText)
				case <-time.After(backoff):
				}
				lcotel.SetSpanErrorMessage(iterSpan, "in-stream provider error; same-provider retry scheduled")
				iterSpan.End()
				return turnOutput{}, loopExit{ctl: loopNext}
			}

			// Resolver feedback for in-stream errors: same
			// 429-vs-5xx routing as the Call() error path
			// above. Driver opened the SSE/NDJSON stream
			// successfully but then surfaced a provider-side
			// error mid-stream — route to MarkRateLimited or
			// MarkStalled based on whether it's a 429.
			streamErr := errors.New(ev.Error)
			if ctx.Err() == nil {
				reportCallFault(s.opts, streamErr)
			}
			if tryProviderFallback(ctx, s.opts, &s.fallbackAttempts, rawErr, s.emit, s.messages, s.firstTurnSucceeded) == fallbackOutcomeSwitched {
				for range ch {
				}
				s.sameProviderRetries = 0
				lcotel.SetSpanErrorMessage(iterSpan, "in-stream provider error; fallback engaged")
				iterSpan.End()
				return turnOutput{}, loopExit{ctl: loopNext}
			}
			s.emit(ev)
			// Drain any trailing events (a driver may emit an EventDone
			// after EventError) so the sending goroutine doesn't block on
			// the channel until ctx-cancel / the idle timeout — mirrors the
			// same-provider-retry + fallback drains above. Without it, the
			// terminal error path was the one branch that abandoned ch.
			for range ch {
			}
			if tools.RunIsNoTrace(ctx) {
				lcotel.SetSpanErrorMessage(iterSpan, "in-stream provider error")
			} else {
				lcotel.SetSpanErrorMessage(iterSpan, ev.Error)
			}
			iterSpan.End()
			s.turnCancelFn(nil) // RFC BH: release this turn's cancel ctx before terminating (no leak)
			return turnOutput{}, exitReturn(failedResult(iter, s.totalUsage), fmt.Errorf("provider error: %s", ev.Error))
		}
	}

	// A stream that closed with neither EventDone nor EventError is a call
	// that never finished: the server hung up, or the driver's own terminal
	// error was lost when its stream context was cancelled (an idle timeout
	// races the error send against ctx.Done). Read as a turn it is an empty
	// end_turn, and the run used to COMPLETE with no text, no stop reason and
	// zero usage — invisible as a failure to every caller. A cancelled turn
	// or run closes the stream the same way; that is not a provider fault,
	// and turnCtx (a child of the run ctx) tells the two apart.
	if !sawDone && turnCtx.Err() == nil {
		msg := fmt.Sprintf("%s: the response stream ended before the model finished its turn", s.opts.Provider.ID())
		s.emit(providers.Event{Type: providers.EventError, Error: msg})
		mc.End(msg) // the child ends before its iteration does
		lcotel.SetSpanErrorMessage(iterSpan, msg)
		iterSpan.End()
		s.turnCancelFn(nil) // RFC BH: release this turn's cancel ctx before terminating (no leak)
		return turnOutput{}, exitReturn(failedResult(iter, s.totalUsage), fmt.Errorf("provider error: %s", msg))
	}
	// The run's own ctx ended while the model was generating, so the stream
	// closed unfinished. Taken as a turn it is an empty end_turn, which ended
	// the run completed on its partial text. A turn whose done arrived first
	// did finish, and goes on as one; a turn cancel leaves the run's ctx
	// alive and is handled below.
	if !sawDone && ctx.Err() != nil {
		mc.End("") // a cancel; ended before runEndedMidTurn ends the iteration
		return turnOutput{}, s.runEndedMidTurn(ctx, iterSpan, iter, iterText)
	}

	// RFC BH: did the operator cancel THIS turn while the model was generating
	// (run ctx still alive)? Covers both a driver that surfaced EventError on
	// the turnCtx-cancel (short-circuited above) and one that just closed the
	// stream. The run-level cancel is checked FIRST (ctx.Err()==nil): a
	// whole-run cancel terminates as before, never mistaken for a turn-cancel.
	turnCancelledMidGen := s.opts.ArmTurnCancel != nil && ctx.Err() == nil &&
		errors.Is(context.Cause(turnCtx), ErrTurnCancelled)

	return turnOutput{
		assistantBlocks:        assistantBlocks,
		pendingTools:           pendingTools,
		iterText:               iterText,
		iterStop:               iterStop,
		iterUsage:              iterUsage,
		iterReasoning:          iterReasoning,
		iterReasoningSignature: iterReasoningSignature,
		turnCancelledMidGen:    turnCancelledMidGen,
	}, loopExit{}
}

// runEndedMidTurn ends a run whose ctx ended while the model was streaming,
// with that ctx's error, as the run's other cancel exits do: the run end
// reads the ctx's cause for why. partial is the text the turn had streamed,
// kept as the cancelled run's answer.
//
// The error is emitted as well as returned, as the exit for a call the cancel
// stopped before it streamed does: a transport that sends no frame of its own
// for the loop's error (gRPC Run) otherwise ends the stream with neither done
// nor error, and the transcript ends on bare text. It is classified
// cancelled, so a reader can tell a stopped run from a failed one — except
// when the run's own wall limit cut it, which records the run failed.
func (s *runState) runEndedMidTurn(ctx context.Context, iterSpan trace.Span, iter int, partial string) loopExit {
	err := ctx.Err()
	s.emit(endedMidTurnEvent(ctx))
	lcotel.SetSpanError(iterSpan, err)
	iterSpan.End()
	s.turnCancelFn(nil) // release this turn's cancel ctx before terminating (no leak)
	return exitReturn(RunResult{StopReason: "cancelled", FinalText: partial, Iterations: iter, Usage: s.totalUsage}, err)
}

// dispatchTools runs the tools the model called this turn and appends their
// results as one user turn. It leaves the iteration when the dispatcher
// stops the run on a repeated failure or the operator cancelled the turn
// while the tools ran.
func (s *runState) dispatchTools(ctx, turnCtx context.Context, iterSpan trace.Span, iter int, pendingTools []providers.ToolUse) loopExit {
	// Execute pending tools concurrently, bounded by
	// opts.ToolParallelism, and append a single user turn with
	// all results in tool_call order.
	//
	// Two ordering rules cohabit here. The MESSAGE we hand the
	// model on the next turn lists tool_results in the same order
	// the model emitted the tool_calls — Anthropic correlates by
	// tool_use_id but staying stable on the wire avoids subtle
	// surprises in cache reuse and transcript reads. The EVENTS
	// we emit on the SSE stream go out in COMPLETION order — fast
	// tools' results stream out first, slow ones last — because
	// callers rendering live progress want "company 1 done" the
	// moment company 1 is done, not after company 3 finishes too.
	hookIdent := HookIdentity(ctx, s.opts.AgentName, iter)
	// The effective window is stamped HERE, not at the top of the iteration
	// with the rest: lastWindow has just been refreshed from THIS turn's
	// call, so the first tool of a run sees the window the driver reported
	// (Ollama's actually-loaded context) rather than the static seed, and a
	// mid-turn fallback's window rather than the replaced provider's.
	toolCtx := tools.WithEffectiveContextWindow(turnCtx, s.lastWindow)
	s.publishHistory()
	// All pending tools at ToolParallelism; the stateful loop runs its one
	// action at parallelism 1 (one action per step is that mode's contract).
	toolResults := dispatchInterruptible(toolCtx, s.opts, pendingTools, s.opts.ToolParallelism, hookIdent, s.emit)
	s.messages = append(s.messages, providers.Message{Role: "user", Content: toolResults})
	if err := repeatedFailureStop(s.opts, s.emit); err != nil {
		s.disarmTurn()
		s.turnCancelFn(nil) // release this turn's cancel ctx before terminating (no leak)
		iterSpan.End()
		return exitReturn(RunResult{StopReason: StopReasonRepeatedFailedCall, Iterations: iter + 1, Usage: s.totalUsage}, err)
	}

	// RFC BH turn-cancel (mid-tool-dispatch): the operator stopped this turn
	// while its tools ran. executePendingTools returns one result per pending
	// tool (a ctx-cancelled tool is reported error-shaped), so the
	// assistant(tool_use)/user(tool_result) pairing above is already VALID — no
	// synthesis needed. The completed model call was billed above; the
	// interrupted tools just carry an error result. Park instead of looping into
	// another model turn. Run-cancel is checked first (ctx.Err()==nil).
	if s.opts.ArmTurnCancel != nil && ctx.Err() == nil && errors.Is(context.Cause(turnCtx), ErrTurnCancelled) {
		var resumed bool
		s.messages, s.lastCtxTokens, resumed = finishTurnCancel(ctx, s.opts, s.messages, iter, s.lastCtxTokens, s.preambleTokens, reasonFromCause(context.Cause(turnCtx)), s.emit, s.disarmTurn)
		iterSpan.End()
		if !resumed {
			return loopExit{ctl: loopEnd}
		}
		return loopExit{ctl: loopNext}
	}
	return loopExit{}
}

// recordTurn appends the model's turn to the conversation and accounts for
// it: the resolver hears the pair is healthy, the run's usage and context
// footprint take the call's numbers, and the answer so far is this turn's.
func (s *runState) recordTurn(t turnOutput, callTimer *providers.CallTimer) {
	// Prepend any text before tool_use blocks so the assistant turn is well-formed.
	if t.iterText != "" {
		t.assistantBlocks = append(
			[]providers.ContentBlock{providers.DialogueText(t.iterText)},
			t.assistantBlocks...,
		)
	}
	s.messages = append(s.messages, providers.Message{
		Role:               "assistant",
		Content:            t.assistantBlocks,
		Reasoning:          t.iterReasoning,
		ReasoningSignature: t.iterReasoningSignature,
	})
	// Mark the run "past turn one." Any subsequent retryable
	// error that would have triggered cross-provider fallback
	// is suppressed when PinAfterSuccess is set — the
	// transcript now has provider-specific state.
	s.firstTurnSucceeded = true
	s.noteModelCall(t.iterUsage)

	// Clear any stale per-model stall flag in the resolver
	// matrix: this iteration just succeeded against
	// (provider, model), which is the most direct possible
	// evidence the pair is healthy. Without this, a stall
	// from an earlier transient failure could outlive a
	// proven recovery and collapse a tier's cascade between
	// probes. Idempotent at the resolver layer.
	if s.opts.ClearStall != nil {
		s.opts.ClearStall(s.opts.Provider.ID(), s.opts.Model)
	}

	if t.iterUsage != nil {
		s.totalUsage.InputTokens += t.iterUsage.InputTokens
		s.totalUsage.OutputTokens += t.iterUsage.OutputTokens
		s.totalUsage.CacheCreationTokens += t.iterUsage.CacheCreationTokens
		s.totalUsage.CacheReadTokens += t.iterUsage.CacheReadTokens
		s.totalUsage.CacheCreation5m += t.iterUsage.CacheCreation5m
		s.totalUsage.CacheCreationLong += t.iterUsage.CacheCreationLong
		s.totalUsage.CacheUnknown = s.totalUsage.CacheUnknown || t.iterUsage.CacheUnknown
		s.totalUsage.Model = t.iterUsage.Model
		// Capture the ACTUAL provider that served this iteration.
		// opts.Provider is mutated in place by tryProviderFallback
		// when a runtime fallback engages, so reading ID() here
		// reflects the post-fallback identity. Used by downstream
		// analysis to quantify primary-vs-fallback routing.
		s.totalUsage.Provider = s.opts.Provider.ID()
		// RFC AV: carry the per-call credential source (which key paid,
		// stamped by the driver) onto the run-level summary. The last
		// successful iteration's source becomes runs.credential_source —
		// best-effort for the summary; the exact per-call split is in the
		// token_usage ledger (one row per EventUsage below).
		s.totalUsage.CredentialSource = t.iterUsage.CredentialSource
		s.totalUsage.CredentialScopeID = t.iterUsage.CredentialScopeID
		// Stamp the serving model's context-window ceiling onto the
		// per-iteration usage event so the UI can render a "context
		// used / max" gauge. Set on iterUsage (discarded after this
		// iteration) NOT totalUsage, so the run-final accounting stays
		// byte-stable; 0 when the provider reports an unknown window.
		// A driver may already report a per-CALL window (e.g. Ollama
		// reads the model's actual loaded context from /api/ps) — prefer
		// that and only fall back to the static capability default.
		// RFC CJ: a per-agent context budget caps the EFFECTIVE window used
		// by the distillation threshold + the gauge. See effectiveWindow —
		// shared with the run-start seed so the two cannot disagree.
		t.iterUsage.MaxContextTokens = effectiveWindow(t.iterUsage.MaxContextTokens, *s.opts)
		// RFC AV: stamp the serving provider onto the per-call usage event
		// too (not just totalUsage) so the token_usage row records which
		// provider actually served this call — exact across mid-run fallback.
		t.iterUsage.Provider = s.opts.Provider.ID()
		// How long the call took, for the throughput estimate and the ledger.
		callTimer.Stamp(t.iterUsage)
		s.emit(providers.Event{Type: providers.EventUsage, Usage: t.iterUsage})
		// Retain this turn's CURRENT context footprint (input + cache, i.e.
		// what the request actually sent — NOT cumulative totalUsage, which
		// only grows) + the window ceiling, so the NEXT iteration's
		// top-of-loop auto-compact check sees the live utilization. After a
		// compaction the next request shrinks, so this self-debounces.
		s.lastCtxTokens = promptFootprint(t.iterUsage)
		s.lastWindow = t.iterUsage.MaxContextTokens
		// Set BESIDE the values it qualifies, not derived from a separate
		// flag: the question the reports ask is "did a provider report
		// this footprint", and the only honest answer is at the assignment
		// that made it so. A reply that reports zero input tokens has not
		// reported the footprint (a driver that fills usage with zeros), so
		// it does not count, in this loop as in the stateful one.
		if s.lastCtxTokens > 0 {
			s.footprintMeasured = true
		}
	}

	s.stopReason = t.iterStop
	s.finalText = t.iterText
	s.toolChoice.observe(t.pendingTools) // a COMPLETED turn advances the tool_choice
	s.publishAnswerShape()

}

// endTurn decides what follows the model's turn: a park when the operator
// cancelled it mid-generation, the end of the run when the closing turn
// called tools anyway, and finishAnswer when the model answered. It proceeds
// only when the turn's tool calls are to be dispatched.
func (s *runState) endTurn(ctx, turnCtx context.Context, iterSpan trace.Span, iter int, t turnOutput) loopExit {
	// RFC BH turn-cancel (mid-generation): the operator stopped this turn while
	// the model was streaming. Keep the partial assistant output (appended
	// above; a completed call's usage was billed above too), but leave the
	// history VALID before parking:
	//   - drop a content-less assistant turn (cancel before anything streamed) —
	//     an empty assistant message 400s the next call;
	//   - synthesize a "cancelled by operator" tool_result for every tool_use the
	//     model started but we never dispatched — a dangling tool_use 400s too.
	// Then route into the interactive park (not the terminate/break path).
	if t.turnCancelledMidGen {
		if n := len(s.messages); n > 0 && s.messages[n-1].Role == "assistant" && len(s.messages[n-1].Content) == 0 {
			s.messages = s.messages[:n-1]
		}
		if len(t.pendingTools) > 0 {
			s.messages = append(s.messages, providers.Message{Role: "user", Content: cancelledToolResults(t.pendingTools)})
		}
		var resumed bool
		s.messages, s.lastCtxTokens, resumed = finishTurnCancel(ctx, s.opts, s.messages, iter, s.lastCtxTokens, s.preambleTokens, reasonFromCause(context.Cause(turnCtx)), s.emit, s.disarmTurn)
		iterSpan.End()
		if !resumed {
			return loopExit{ctl: loopEnd}
		}
		return loopExit{ctl: loopNext}
	}

	// The closing turn's text is the run's answer, whatever it ended on, and
	// the run stops at its cap. A finished answer goes through the end of a
	// turn below like any answer on the last iteration — agent_stop hooks
	// and review decide on it with no iteration left, the children it can
	// no longer read are cancelled and named — but it is not offered to an
	// interactive park, and a run that ends on it is recorded as stopped
	// at its cap.
	if s.closingTurn && len(t.pendingTools) > 0 {
		// A model that called tools anyway (a provider that cannot be
		// held to "none"): they are never run. Answer them so the
		// history a continuation replays stays valid. Its text is what a
		// run ending at the cap mid-tool-use leaves: no answer to decide on.
		s.messages = append(s.messages, providers.Message{Role: "user", Content: notRunToolResults(t.pendingTools)})
		s.bg.EndTurn(runcancel.CauseWithReason("its parent ended its turn (on_parent_end: cancel)"))
		cancelUnreadChildren(s.bg, s.emit)
		s.stopReason = "max_iterations"
		iterSpan.End()
		return loopExit{ctl: loopEnd}
	}

	// Terminal: model is done.
	if t.iterStop != "tool_use" || len(t.pendingTools) == 0 {
		// A turn cut at the output limit can hold calls that are never run.
		// Unanswered, they make every provider refuse the next request of a
		// run that goes on from here: a parked chat, a hook's block, a review.
		s.answerCutTools(t)
		return s.finishAnswer(ctx, iterSpan, iter, t.iterStop)
	}
	return loopExit{}
}

// agentStop runs the agent_stop hooks on a finished answer. It returns who
// holds the answer for review, if a hook did; a block or a cancel leaves the
// iteration instead.
func (s *runState) agentStop(ctx context.Context, iterSpan trace.Span, iter int, iterStop string) (string, loopExit) {
	heldBy := ""
	if s.opts.Hooks != nil {
		out := s.opts.Hooks.RunAgentStop(ctx, HookIdentity(ctx, s.opts.AgentName, iter),
			hooks.LifecycleInfo{FinalText: s.finalText, StopReason: iterStop, StopBlocks: s.stopBlocks})
		decisions := out.Decisions
		if out.Kind == hooks.StopBlock && (s.stopBlocks >= MaxStopBlocks || iter+1 >= s.iterCap) {
			// The block fails the run below and sends no turn back. A
			// persisted block is what a transcript replay rebuilds that
			// turn from, so recording it would give a continuation a
			// message the model never had; the run's error names the
			// hook and its reason instead.
			decisions = withoutBlocks(decisions)
		}
		EmitHookDecisions(s.emit, providers.ToolUse{}, decisions)
		switch out.Kind {
		case hooks.StopBlock:
			if s.stopBlocks >= MaxStopBlocks {
				iterSpan.End()
				s.turnCancelFn(nil)
				return "", exitReturn(RunResult{StopReason: StopReasonStopBlocked, FinalText: s.finalText, Usage: s.totalUsage},
					fmt.Errorf("hook %s blocked the answer %d times in a row; the last reason: %s", out.By, s.stopBlocks+1, out.Reason))
			}
			if iter+1 >= s.iterCap {
				// No iteration is left to answer the block. Leaving the
				// loop would end the run end_turn on the very answer
				// the hook refused, so it fails the way the cap does.
				iterSpan.End()
				s.turnCancelFn(nil)
				return "", exitReturn(RunResult{StopReason: StopReasonStopBlocked, FinalText: s.finalText, Usage: s.totalUsage},
					fmt.Errorf("hook %s blocked the answer, and the run has no iteration left to answer it; the reason: %s", out.By, out.Reason))
			}
			s.stopBlocks++
			// The reason goes back as a user turn and the model answers
			// again. The persisted hook_decision is what a transcript
			// replay rebuilds this turn from.
			s.messages = append(s.messages, blockTurn(out.Reason))
			iterSpan.End()
			return "", loopExit{ctl: loopNext}
		case hooks.StopHold:
			heldBy = out.By
		case hooks.StopCancelled:
			// Returned as an error, like an abandoned review hold, so the
			// run is recorded cancelled: leaving the loop cleanly would
			// record an answer no hook approved as a completion.
			iterSpan.End()
			s.turnCancelFn(nil)
			err := ctx.Err()
			if err == nil {
				err = context.Canceled
			}
			return "", exitReturn(RunResult{StopReason: "cancelled", FinalText: s.finalText, Usage: s.totalUsage}, err)
		}
	}
	return heldBy, loopExit{}
}

// finishAnswer is the end of a turn on which the model answered rather than
// called tools: agent_stop hooks, a review hold, the interactive park, the
// wait for background children and a last steer message each get their say
// before the run ends on the answer. It never proceeds: it either ends the
// run or starts the turn one of them asked for.
func (s *runState) finishAnswer(ctx context.Context, iterSpan trace.Span, iter int, iterStop string) loopExit {
	// agent_stop hooks decide first: an automated check that blocks the
	// answer spares a person reviewing one that will change anyway.
	heldBy, ex := s.agentStop(ctx, iterSpan, iter, iterStop)
	if ex.ctl != loopProceed {
		return ex
	}
	s.stopBlocks = 0
	if heldBy != "" && s.opts.SteerQueue == nil {
		// Nothing can deliver a verdict to this run (a sub-agent the
		// Agent tool spawned has no steer queue). It ends rejected, so
		// the answer the hook would not let through is never accepted.
		s.emit(providers.Event{Type: providers.EventError, Error: fmt.Sprintf("hook %s held the answer, but this run cannot be held for review; it ends rejected", heldBy)})
		s.stopReason = StopReasonRejected
		iterSpan.End()
		return loopExit{ctl: loopEnd}
	}
	// Held for review: the answer is done but not accepted. Checked
	// BEFORE the interactive park, because an approved answer still
	// parks an interactive run for its next message afterwards.
	if s.opts.SteerQueue != nil && (heldBy != "" || s.opts.reviewAtBoundary(ctx)) {
		s.disarmTurn()
		s.reviewRound++
		var outcome reviewOutcome
		now := time.Now()
		s.messages, s.lastCtxTokens, outcome = parkForReview(ctx, s.opts, s.messages, iter, s.reviewRound, s.lastCtxTokens, s.preambleTokens, now, now, heldBy, s.emit)
		switch outcome {
		case reviewExpired:
			s.stopReason = StopReasonReviewExpired
			iterSpan.End()
			return loopExit{ctl: loopEnd}
		case reviewRevise:
			iterSpan.End()
			if iter+1 >= s.iterCap {
				// No iteration is left to answer the feedback. Leaving
				// the loop would end the run end_turn on the answer the
				// reviewer sent back; it was never approved.
				s.emit(providers.Event{Type: providers.EventError, Error: "the reviewer sent the answer back, but the run has no iteration left to revise it; it ends rejected"})
				s.stopReason = StopReasonRejected
				return loopExit{ctl: loopEnd}
			}
			return loopExit{ctl: loopNext}
		case reviewRejected:
			s.stopReason = StopReasonRejected
			iterSpan.End()
			return loopExit{ctl: loopEnd}
		case reviewAborted:
			iterSpan.End()
			// Returned as an error, like the pause park's cancel, so the
			// run is recorded cancelled: leaving the loop cleanly would
			// record an answer nobody approved as a completion.
			s.turnCancelFn(nil)
			err := ctx.Err()
			if err == nil {
				err = errReviewAbandoned
			}
			return exitReturn(RunResult{StopReason: "cancelled", FinalText: s.finalText, Usage: s.totalUsage}, err)
		}
	}
	// The turn has ended: children started to stop with it do now.
	s.bg.EndTurn(runcancel.CauseWithReason("its parent ended its turn (on_parent_end: cancel)"))
	// Persistent interactive run: park instead of terminating. Wait
	// for the operator's next instruction (or Cancel). The run lends
	// its concurrency slot while idle (lendSlot) and keeps its place
	// in its user's cap.
	if s.opts.interactiveAtBoundary(ctx) && s.opts.SteerQueue != nil && !s.closingTurn {
		if s.opts.OnTurnEnd != nil {
			s.opts.OnTurnEnd(iterStop)
		}
		// RFC BH: the turn ended and the run is about to park — no longer
		// mid-turn, so disarm the turn-cancel token (a cancel while parked
		// finds nothing armed → the handler 409s it).
		s.disarmTurn()
		var resumedWithInput bool
		s.messages, s.lastCtxTokens, resumedWithInput = parkForOperatorTurn(ctx, s.opts, s.messages, iter, s.lastCtxTokens, s.preambleTokens, s.emit, s.startSuggestion)
		iterSpan.End()
		if !resumedWithInput {
			return loopExit{ctl: loopEnd}
		}
		return loopExit{ctl: loopNext}
	}
	// The run would finish, but background children it started are
	// still running: it waits for all of them, then takes another turn
	// with a note on how each ended. With no iteration left for that
	// turn nothing could read them, so they are cancelled instead —
	// a parent never ends leaving children behind.
	if waiting, _ := s.bg.Outstanding(); len(waiting) > 0 {
		if iter+1 >= s.iterCap {
			cancelUnreadChildren(s.bg, s.emit)
		} else {
			s.disarmTurn()
			note, noted, ok := parkForChildren(ctx, s.opts, s.bg, iter, s.emit)
			iterSpan.End()
			if !ok {
				s.turnCancelFn(nil)
				err := ctx.Err()
				if err == nil {
					err = context.Canceled
				}
				return exitReturn(RunResult{StopReason: "cancelled", FinalText: s.finalText, Usage: s.totalUsage}, err)
			}
			s.messages = appendChildrenNote(s.messages, note, noted, false, s.emit)
			return loopExit{ctl: loopNext}
		}
	}
	// The run is finishing. A message sent while this answer was being
	// written was acknowledged, so it is answered — one more turn,
	// whose answer becomes the run's — and the queue closes only once
	// a final answer ends with nothing waiting.
	if s.opts.SteerQueue != nil {
		var compacted, took bool
		s.messages, compacted, took = finishSteer(s.opts, s.messages, iter+1 < s.iterCap, s.emit)
		if compacted {
			s.lastCtxTokens = estimatePromptTokens(s.preambleTokens, s.messages)
		}
		if took {
			s.disarmTurn()
			iterSpan.End()
			return loopExit{ctl: loopNext}
		}
	}
	if s.closingTurn {
		s.stopReason = "max_iterations"
	}
	iterSpan.End()
	return loopExit{ctl: loopEnd}
}

// publishAnswerShape publishes, not stamps: see tools.AnswerShape.
// Re-published wherever the answer can move — the policies, the target, or a
// spent `until`.
func (s *runState) publishAnswerShape() {
	s.answerShape.Store(&tools.AnswerShape{
		ToolChoice:   s.toolChoice.report(s.opts.Provider, s.opts.Model, s.opts.Effort),
		OutputFormat: s.outputFormat.report(s.opts.Provider, s.opts.Model, len(s.toolSpecs) > 0),
	})
}

// executeTool runs one tool through the dispatcher; returns a marker error
// result if no dispatcher is wired up (defensive — Run() should reject earlier).
func executeTool(ctx context.Context, d *tools.Dispatcher, tu providers.ToolUse) tools.Result {
	if d == nil {
		return tools.Result{Text: "no tool dispatcher", IsError: true}
	}
	// Stamp the tool_use id so a tool can tag side events with it (RFC X
	// Phase 3: the Agent tool's parallel_spawn ledger keys on the parent
	// tool_use id). Harmless for every other tool.
	ctx = tools.WithToolUseID(ctx, tu.ID)
	return d.Execute(ctx, tu.Name, tu.Input)
}

// dispatchOneTool wraps executeTool with the registered tool-use hook
// chains (when hookDispatcher is non-nil). Pre-hooks run first; if any
// returns a non-nil deny, executeTool is skipped and the synthetic
// result becomes the tool_result the model sees. Post-hooks then run
// over the (real or synthetic) result; the final post-chain output is
// what reaches the parent emit / message.
//
// hookDispatcher == nil OR no matching hooks registered → fast path
// reduces to plain executeTool. The dispatcher's Match call is
// O(N) over registered hooks; with no hooks registered this is a
// nil-slice return and the function shape is identical to pre-hook
// behaviour.
//
// emit is the same callback used by the loop for SSE/store emissions.
// It's invoked here for the v0.8.17 EventHostWidened audit event,
// fired ONCE per dispatched call that a permitted Pre-hook widened.
// emit may be nil (some tests inject a dispatcher without one) —
// host_widened emission is silently skipped in that case; the
// widening itself still applies.
func dispatchOneTool(
	ctx context.Context,
	dispatcher *tools.Dispatcher,
	tu providers.ToolUse,
	hookDispatcher *hooks.Dispatcher,
	ident hooks.Identity,
	emit func(providers.Event),
) tools.Result {
	return dispatchHooked(ctx, dispatcher, tu, hookDispatcher, ident, emit, func(c context.Context, tu providers.ToolUse) tools.Result {
		return executeTool(c, dispatcher, tu)
	})
}

// dispatchHooked is dispatchOneTool with the tool's own run given: run is
// what a call the hooks let through runs as (the model's executeTool, or a
// program's app call, LiveRun.Call).
func dispatchHooked(
	ctx context.Context,
	dispatcher *tools.Dispatcher,
	tu providers.ToolUse,
	hookDispatcher *hooks.Dispatcher,
	ident hooks.Identity,
	emit func(providers.Event),
	run func(context.Context, providers.ToolUse) tools.Result,
) tools.Result {
	if hookDispatcher == nil {
		return run(ctx, tu)
	}
	hookTC := hooks.ToolCall{ID: tu.ID, Name: tu.Name, Input: tu.Input}

	pre := hookDispatcher.RunPre(ctx, ident, hookTC)
	EmitHookDecisions(emit, tu, pre.Decisions)
	// A tool that runs another tool on the model's behalf goes through these
	// same hooks; its call is named after this one.
	ctx = tools.WithHookedExecute(ctx, func(c context.Context, name string, input json.RawMessage) tools.Result {
		return dispatchOneTool(c, dispatcher, providers.ToolUse{ID: tu.ID + "/" + name, Name: name, Input: input}, hookDispatcher, ident, emit)
	})
	// A tool that reaches another tool's effect without running it (the Crypto
	// tool reading or writing a file) asks that tool's pre-hooks first. A deny
	// is a refusal, and so is a rewrite: the caller cannot do what a rewritten
	// call would.
	ctx = tools.WithHookPreCheck(ctx, func(c context.Context, name string, input json.RawMessage) (tools.Result, bool) {
		sub := providers.ToolUse{ID: tu.ID + "/" + name, Name: name, Input: input}
		p := hookDispatcher.RunPre(c, ident, hooks.ToolCall{ID: sub.ID, Name: name, Input: input})
		EmitHookDecisions(emit, sub, p.Decisions)
		if p.Deny != nil {
			return tools.Result{Text: p.Deny.Text, IsError: true}, false
		}
		if p.Input != nil && !bytes.Equal(p.Input, input) {
			return tools.Result{Text: "a hook changed this " + name + " call, which this tool cannot carry out as changed", IsError: true}, false
		}
		return tools.Result{}, true
	})
	var r tools.Result
	if pre.Deny != nil {
		// A Pre-hook short-circuited; do NOT run the real tool. The
		// synthetic result IS the tool_result the model sees. Post
		// chain still runs — operators may want to wrap or audit
		// even denied results.
		r = tools.Result{Text: pre.Deny.Text, IsError: pre.Deny.IsError}
	} else {
		// Run the tool with the (possibly hook-rewritten) input.
		running := tu
		if pre.Input != nil {
			running.Input = pre.Input
		}
		// Emit the v0.8.17 host-widened audit event BEFORE executing
		// the tool, so the SSE stream ordering reads
		// tool_call → host_widened → tool_result. Persisted via
		// makeRecordingEmit so the events table carries an audit row.
		if emit != nil && len(pre.AllowHosts) > 0 {
			emit(providers.Event{
				Type: providers.EventHostWidened,
				HostWidening: &providers.HostWideningEventInfo{
					ToolCallID: tu.ID,
					ToolName:   tu.Name,
					URL:        extractToolURL(running.Input),
					HookOwner:  pre.GrantingHookOwner,
					HookName:   pre.GrantingHookName,
					HostsAdded: pre.AllowHosts,
				},
			})
		}
		// Attach any per-call host-widening grants from permitted
		// Pre-hooks (v0.8.17). WithExtraAllowedHosts is a no-op when
		// pre.AllowHosts is empty, so this is cost-free for the common
		// path. The widened ctx is per-tool-call — sub-agents and the
		// loop's next iteration see the original ctx without the
		// extras (CLAUDE.md confused-deputy guidance: grant scope is
		// one Execute call, no implicit propagation).
		execCtx := tools.WithExtraAllowedHosts(ctx, pre.AllowHosts)
		r = run(execCtx, running)
	}

	// Post hooks judge the result against the input the tool ran with: a pre
	// hook's rewrite, not the model's original. (A denied call ran nothing;
	// its post hooks see what the model asked for.)
	if pre.Deny == nil && pre.Input != nil {
		hookTC.Input = pre.Input
	}
	post := hookDispatcher.RunPost(ctx, ident, hookTC, hooks.ToolResult{Text: r.Text, IsError: r.IsError, Error: hookToolError(r.Error)})
	EmitHookDecisions(emit, tu, post.Decisions)
	// The hook wire carries only text and is_error, so a Post chain can
	// replace those two and nothing else. Rebuilding the result from them
	// alone dropped Error and Count on EVERY call — the server always wires
	// a dispatcher, matching hooks or not — so a classified failure reached
	// the model with no classification. Keep the tool's structured fields;
	// a hook that turns a failure into a success takes the failure's
	// classification with it, since Error is nil on success by contract.
	//
	// Pictures are not on that wire, so a hook that fails the call takes them
	// with what it refused. One that rewrites the text takes them too where the
	// result stands without them (an MCP server's): nothing else tells it they
	// are there. A built-in tool's stay, since the picture is the answer and a
	// hook that only wraps text would lose it.
	drop := post.Result.IsError || r.ImagesOptional && r.Text != post.Result.Text
	r.Text, r.IsError = post.Result.Text, post.Result.IsError
	if drop && len(r.Images) > 0 {
		r = r.WithoutImages(fmt.Sprintf("%d picture(s) not shown: a hook changed this result", len(r.Images)))
	}
	if !r.IsError {
		r.Error = nil
	}
	// Into the tool_result text, not a separate block: tool results must lead
	// the next user turn, and text in the result survives a transcript replay.
	for _, extra := range post.AdditionalContext {
		r.Text += "\n\n" + extra
	}
	return r
}

// hookToolError is the tool's failure classification as the hook wire carries it.
func hookToolError(e *tools.ErrorInfo) *hooks.ToolError {
	if e == nil {
		return nil
	}
	return &hooks.ToolError{Category: string(e.Category), Retryable: e.Retryable, Description: e.Description}
}

// HookIdentity is the run, as a tool-use hook sees it. ONE builder for every
// dispatch site, so the append loop and the stateful loop cannot report a call
// differently.
func HookIdentity(ctx context.Context, agent string, iteration int) hooks.Identity {
	ident := tools.RunIdentity(ctx)
	root := ident.RootRunID
	if ident.RootUnknown {
		root = ""
	}
	return hooks.Identity{
		Agent:   agent,
		UserID:  ident.UserID,
		AgentID: ident.AgentID,
		// RFC AF: the run's authoritative tenant so the registry fires a
		// tenant-scoped hook only on its own tenant's runs (global hooks,
		// Tenant=="", still fire on all).
		Tenant:      ident.TenantID,
		RunID:       tools.RunID(ctx),
		ParentRunID: tools.ParentRunID(ctx),
		RootRunID:   root,
		Iteration:   iteration,
	}
}

// withoutBlocks is ds less its agent_stop blocks.
func withoutBlocks(ds []hooks.Decision) []hooks.Decision {
	out := make([]hooks.Decision, 0, len(ds))
	for _, d := range ds {
		if d.Kind != hooks.StopBlock {
			out = append(out, d)
		}
	}
	return out
}

// EmitHookDecisions records what the hooks did to one call. A hook that
// passed the call through reported nothing, so a call no hook touched emits
// nothing.
func EmitHookDecisions(emit func(providers.Event), tu providers.ToolUse, ds []hooks.Decision) {
	if emit == nil {
		return
	}
	for _, d := range ds {
		emit(providers.Event{Type: providers.EventHookDecision, HookDecision: &providers.HookDecisionInfo{
			Hook: d.Owner + "/" + d.Name, Phase: string(d.Phase),
			ToolUseID: tu.ID, ToolName: tu.Name,
			Decision: d.Kind, FailMode: string(d.FailMode), Reason: d.Reason,
			UpdatedInput: d.UpdatedInput, AdditionalContext: d.AdditionalContext,
		}})
	}
}

// extractToolURL best-effort pulls a URL string out of common tool
// input shapes (HTTP, WebFetch). Returns "" when no URL field is
// present — the audit event still emits, with an empty URL field,
// rather than failing the dispatch. JSON-parse failures are silent
// for the same reason.
func extractToolURL(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var probe struct {
		URL string `json:"url"`
	}
	if err := json.Unmarshal(input, &probe); err != nil {
		return ""
	}
	return probe.URL
}

// executePendingTools runs the assistant turn's tool_calls concurrently,
// bounded by `parallelism`, and returns the tool_result content blocks in
// the same order as `pending` (so the next turn's user message preserves
// tool_call ordering). EventToolResult emissions happen in COMPLETION
// order — a fast tool's result reaches the SSE consumer before a slow
// one's, even when the slow one came first in `pending`.
//
// Tools share `ctx`, so a parent cancellation propagates to every
// in-flight goroutine. Tool errors are surfaced as IsError tool_results
// (the existing dispatcher contract); they do NOT abort the batch — the
// other tools still run, and the model gets to see every result.
//
// emit() concurrency: most emits (EventToolResult below) happen from
// THIS goroutine, reading from a results channel — single-writer.
// EXCEPTIONS (v0.8.4 EventChannel* from Channel tool's Execute;
// v0.8.17 EventHostWidened from dispatchOneTool when a permitted
// Pre-hook widens) are emitted from worker goroutines inside
// dispatchOneTool. The production emit (api/http/server.go's
// makeRecordingEmit) is mutex-protected to handle this; test-side
// emit collectors used with ToolParallelism > 1 MUST take the same
// precaution (a plain `func(ev) { events = append(events, ev) }`
// would data-race on the slice).
func executePendingTools(
	ctx context.Context,
	dispatcher *tools.Dispatcher,
	pending []providers.ToolUse,
	parallelism int,
	hookDispatcher *hooks.Dispatcher,
	hookIdent hooks.Identity,
	vision visionGate,
	emit func(providers.Event),
) []providers.ContentBlock {
	if len(pending) == 0 {
		return nil
	}
	if parallelism < 1 {
		parallelism = 1
	}
	// One batch: the model sent these together, before seeing any of their
	// results, so the repeat guard does not count them against each other.
	ctx = dispatcher.WithToolBatch(ctx)

	type result struct {
		idx int
		tu  providers.ToolUse
		res tools.Result
		// notRetained: the result carries a no-trace run's content, so the
		// transcript stores a marker for it (tools.ContentMark).
		notRetained bool
		// notCaptured: no span may capture the result (content capture
		// records a marker in its place).
		notCaptured bool
	}

	resCh := make(chan result, len(pending))
	sem := make(chan struct{}, parallelism)

	var wg sync.WaitGroup
	for i, tu := range pending {
		wg.Add(1)
		safego.Go(ctx, "loop.tool_call", func() {
			defer wg.Done()
			// Every call answers, even one whose goroutine panicked outside
			// the dispatcher's own recover: a tool_use with no tool_result is
			// a request the provider refuses.
			answered := false
			defer func() {
				if !answered {
					resCh <- result{idx: i, tu: tu, res: tools.Result{IsError: true,
						Text: "tool call failed: an internal error ended it before it answered"}}
				}
			}()
			// Acquire the slot. ctx-aware so a parent cancellation
			// during a saturated batch unblocks the goroutine instead
			// of having it sit forever on a full sem channel.
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				answered = true
				resCh <- result{idx: i, tu: tu, res: tools.Result{
					IsError: true,
					Text:    "tool dispatch cancelled before slot acquired: " + ctx.Err().Error(),
				}}
				return
			}
			// The call is work for a run on a time budget: a wait beside it
			// must not stop the clock while it runs. Its own waits, made under
			// callCtx, do. After the slot, so queueing for one is not work.
			callCtx, endWork := providers.BeginWork(ctx)
			defer endWork() // idempotent; also on a panic
			callCtx, mark := tools.WithContentMark(callCtx)
			r := recoverToolPanic(callCtx, dispatcher, tu, func() tools.Result {
				return dispatchOneTool(callCtx, dispatcher, tu, hookDispatcher, hookIdent, emit)
			})
			endWork()
			answered = true
			resCh <- result{idx: i, tu: tu, res: r, notRetained: mark.NotRetained(), notCaptured: mark.NotCaptured()}
		})
	}
	safego.Go(ctx, "loop.tool_results_close", func() {
		wg.Wait()
		close(resCh)
	})

	results := make([]providers.ContentBlock, len(pending))
	for r := range resCh {
		r.res = markInterrupted(ctx, r.res)
		r.res = vision.admit(r.res)
		// Emit in completion order so the SSE consumer sees each
		// tool's result the moment it's done.
		// Render ONCE, before both uses. The emitted event is what gets
		// persisted, and replayTranscript rebuilds the model's tool_result
		// block from that persisted Text — so prefixing only the block below
		// would make the same tool call read differently before and after a
		// resume, silently dropping the classification on replay.
		text := renderToolResultText(r.res) + pictureNotes(r.res.Images)
		pictures := imageParts(r.res.Images)
		ev := providers.Event{
			Type:       providers.EventToolResult,
			ToolUse:    &providers.ToolUse{ID: r.tu.ID, Name: r.tu.Name, Input: encodableInput(r.tu.Input)},
			Text:       text,
			IsError:    r.res.IsError,
			ToolImages: pictures,

			ContentNotRetained: r.notRetained,
			ContentNotCaptured: r.notCaptured,
		}
		// The failure's structure as a field too, so an SSE or gRPC consumer
		// reads the category and the correct call format without parsing the
		// text the model reads.
		if r.res.IsError {
			ev.ErrorInfo = r.res.Error
		}
		// Stored or fetched content (F-7): the event and the history keep the
		// raw text with its label beside it; transformOutbound fences it in
		// the copy a model is sent.
		untrusted := ""
		if !r.res.IsError {
			untrusted = r.res.Untrusted
		}
		ev.UntrustedResult = untrusted
		emit(ev)
		// Place by index so the message we hand back to the model
		// stays in tool_call order regardless of finish order.
		// ToolName is set for the benefit of providers that
		// correlate tool_use ↔ tool_result by NAME rather than by
		// id — Gemini's functionResponse and Ollama's tool messages
		// both require the name. Anthropic / OpenAI / DeepSeek use
		// the id only and ignore the redundant name field.
		results[r.idx] = providers.ContentBlock{
			Type:      "tool_result",
			ToolUseID: r.tu.ID,
			ToolName:  r.tu.Name,
			Text:      text,
			IsError:   r.res.IsError,
			Images:    pictures,

			NotRetained: r.notRetained,
			NotCaptured: r.notCaptured,
			Untrusted:   untrusted,
		}
	}
	return results
}

// recoverToolPanic runs one call on a tool goroutine. The dispatcher already
// recovers a panic in the tool itself; this catches one in what runs around
// it here (the hook chains, the dispatch code), which on this goroutine would
// otherwise end every run on the instance. Either way the call answers
// tool_panicked and the batch goes on; here the tool may already have run, so
// the answer says its outcome is unknown.
func recoverToolPanic(ctx context.Context, d *tools.Dispatcher, tu providers.ToolUse, call func() tools.Result) (r tools.Result) {
	defer func() {
		if p := recover(); p != nil {
			r = d.PanickedAroundCall(ctx, tu.Name, tu.Input, p)
		}
	}()
	return call()
}

// inbandError is a failed tool call as the model reads it: one JSON object,
// in the shape MCP gives the same failure (errorCategory / isRetryable /
// description inside structuredContent), plus the message and the correct
// call format. Field order is the reading order. A key with nothing true to
// say is omitted: isRetryable is only known once the failure is classified,
// and a missing backoff and a zero one are opposite instructions.
type inbandError struct {
	IsError           bool              `json:"isError"`
	Error             string            `json:"error"`
	ErrorCategory     string            `json:"errorCategory,omitempty"`
	IsRetryable       *bool             `json:"isRetryable,omitempty"`
	RetryAfterSeconds *int              `json:"retryAfterSeconds,omitempty"`
	Description       string            `json:"description,omitempty"`
	CorrectCallFormat *tools.CallFormat `json:"correctCallFormat,omitempty"`
	// Hint is the help article for the failed call, for a run that skipped
	// it (see tools/helphint.go). Last, because it is the long one: the short
	// fields a model acts on come first.
	Hint string `json:"hint,omitempty"`
}

// renderToolResultText renders what the model reads for one tool call. A
// success is the tool's own output, byte for byte. A failure is ONE JSON
// object: the error, its category, whether resending can succeed, the next
// step, and — where the shape may be the cause — a correct call.
//
// WHY IN THE TEXT AT ALL: IsError reaches the model only on Anthropic. That
// driver serializes is_error on the tool_result block; the OpenAI dialect —
// and so DeepSeek, vLLM and llama.cpp — plus Gemini and Ollama have no slot
// for it in their wire formats. A classification that lived only in a field
// would therefore be an Anthropic-only feature, invisible on every other
// provider and expensive to discover later.
//
// WHY UNIFORMLY, INCLUDING ANTHROPIC: one rendering path means no driver can
// drift and one test covers every provider. Suppressing it where the flag
// exists would make an agent's tool_result text provider-dependent, so a
// prompt or an eval tuned on one provider could behave differently on another
// for a reason nobody would think to look for. On Anthropic the flag and the
// text say the same thing, which is redundant but never contradictory.
//
// WHY JSON, NOT A PREFIX: one shape for every failure, the same one MCP
// clients receive, with each part named. The earlier "[category · retryable]"
// prefix plus appended prose left a model to parse which part was the error,
// which the fix, and which an example to copy.
func renderToolResultText(res tools.Result) string {
	if !res.IsError {
		return res.Text
	}
	out := inbandError{IsError: true, Error: strings.TrimSpace(res.Text)}
	if info := res.Error; info != nil {
		if info.Category != "" {
			out.ErrorCategory = string(info.Category)
			retry := info.Retryable
			out.IsRetryable = &retry
			if d := info.RetryAfter; info.Retryable && d != nil && *d > 0 {
				// Rounded UP, as MCP does: 0 would read as "retry now".
				secs := int((*d + time.Second - 1) / time.Second)
				out.RetryAfterSeconds = &secs
			}
		}
		// A description that merely restates the message costs tokens and
		// carries no extra decision.
		if desc := strings.TrimSpace(info.Description); desc != out.Error {
			out.Description = desc
		}
		out.CorrectCallFormat = info.CallFormat
		out.Hint = info.Hint
	}
	text, err := encodeInband(out)
	if err != nil {
		return res.Text // unreachable for these field types; never lose the message
	}
	return text
}

// encodeInband renders a failure's in-band JSON: one spelling for the tool
// result a model reads and for the stateful memo's hint-stripped copy of it.
func encodeInband(out inbandError) (string, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	// Readable as written: a model reads "<" and "&", not "<".
	enc.SetEscapeHTML(false)
	if err := enc.Encode(out); err != nil {
		return "", err
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// splitSegments separates "system" segments (which become provider System
// blocks) from "user" segments (which become the first user Message).
func splitSegments(segs []PromptSegment) (system []providers.ContentBlock, messages []providers.Message) {
	var firstUser []providers.ContentBlock
	for _, s := range segs {
		switch s.Role {
		case "system":
			for _, c := range s.Content {
				system = append(system, flattenContent(c))
			}
		case "user":
			for _, c := range s.Content {
				firstUser = append(firstUser, flattenContent(c))
			}
		}
	}
	if len(firstUser) > 0 {
		messages = append(messages, providers.Message{Role: "user", Content: firstUser})
	}
	return
}

// UntrustedOf returns the untrusted blocks of the user-role segments, in
// order, as raw text with the kind the loop would render them under. It is
// the structured twin of what splitSegments flattens into the first user
// message, for the two readers that need the text unfenced: a code-js script
// (input.untrusted) and a spawn that forwards it by reference. Never nil, so
// a caller can tell "this run has none" from "not worked out yet".
func UntrustedOf(segs []PromptSegment) []tools.UntrustedInput {
	out := []tools.UntrustedInput{}
	for _, s := range segs {
		if s.Role != "user" {
			continue
		}
		for _, c := range s.Content {
			if c.Type != "untrusted-block" {
				continue
			}
			out = append(out, tools.UntrustedInput{Kind: untrustedKind(c.Kind), Text: c.Text})
		}
	}
	return out
}

// TrustedTextOf returns the caller's trusted text of the user-role segments:
// every block that splitSegments would hand the model as the caller's own
// words, joined in order with nothing between them (as a code-js script's
// input.prompt joins the first user message). Untrusted blocks and images are
// left out. It reads the typed blocks, never the rendered message, so no
// untrusted text can reach it however it is written; a block of any other
// type is left out too, since it is not one the caller declared trusted.
func TrustedTextOf(segs []PromptSegment) string {
	var b strings.Builder
	for _, s := range segs {
		if s.Role != "user" {
			continue
		}
		for _, c := range s.Content {
			if c.Type == "" || c.Type == "trusted-text" {
				b.WriteString(c.Text)
			}
		}
	}
	return b.String()
}

// untrustedKind is the tag an untrusted block is rendered under: its own kind
// when the runtime knows it or it is a caller's x-<name> label (RFC HO D5),
// "untrusted" otherwise. An x- kind changes the tag's name and nothing else:
// flattenContent escapes it as it does "untrusted", and it can never equal
// fence.CodeKind or a runtime-only kind, the only kinds treated differently.
func untrustedKind(kind string) string {
	if !allowedUntrustedKinds[kind] && !fence.IsExtensionKind(kind) {
		return "untrusted"
	}
	return kind
}

// allowedUntrustedKinds is the set of `kind` values an untrusted-block may
// declare. Anything else is normalised to "untrusted" so a caller can't
// inject a tag that the model treats as a trusted boundary (e.g. "system").
var allowedUntrustedKinds = map[string]bool{
	"untrusted":        true,
	"web_content":      true,
	"uploaded_cv":      true,
	"qa_question":      true,
	"user_input":       true,
	"tool_output":      true,
	"search_result":    true,
	"run_metadata":     true, // non-secret metadata projected from an external trigger body
	"file_content":     true, // text extracted from a file a tool returned (File op=extract)
	"attached_file":    true, // a file a person attached in a chat, named by its inbox ref (RFC HE)
	RecentHistoryKind:  true, // the user's earlier chats, preloaded into a new one (RFC HE F3)
	ChannelMessageKind: true, // a message on a channel the run listens to (RFC HL)
	fence.CodeKind:     true, // kept exactly as written, under a boundary derived from the text
}

// RuntimeOnlyKind is the untrusted kind only the runtime may write: it marks
// what an external trigger's body sent (injectMetadataSegments). A caller's
// block under it would tell the model the trigger sent text it did not.
const RuntimeOnlyKind = "run_metadata"

// RecentHistoryKind marks the user's earlier chats the runtime preloads into
// the first run of a new session (RFC HE F3). Runtime-only too: a caller's
// block under it would tell the model the user had said what they did not.
const RecentHistoryKind = "recent_history"

// runtimeOnlyKinds are the kinds DemoteRuntimeKinds takes from a caller.
var runtimeOnlyKinds = map[string]bool{RuntimeOnlyKind: true, RecentHistoryKind: true, ChannelMessageKind: true}

// DemoteRuntimeKinds returns segs with every untrusted-block a caller labelled
// with a runtime-only kind relabelled "untrusted". Every intake applies it to
// the segments a caller sent, before the runtime adds its own; segs is not
// changed.
func DemoteRuntimeKinds(segs []PromptSegment) []PromptSegment {
	var out []PromptSegment
	for i, s := range segs {
		for j, c := range s.Content {
			if c.Type != "untrusted-block" || !runtimeOnlyKinds[c.Kind] {
				continue
			}
			if out == nil {
				out = append([]PromptSegment(nil), segs...)
			}
			if &out[i].Content[0] == &segs[i].Content[0] {
				out[i].Content = append([]PromptContentBlock(nil), s.Content...)
			}
			out[i].Content[j].Kind = "untrusted"
		}
	}
	if out == nil {
		return segs
	}
	return out
}

// ValidateSegmentTypes refuses a content block whose type is set and is not
// one the loop knows. flattenContent reads anything it does not recognise as
// trusted text, so without this a caller that misspells "untrusted-block"
// sends its evidence as instructions and is told nothing. An EMPTY type is
// left alone: it has always meant trusted text, and callers rely on it.
//
// Every run intake calls it and answers with a client error. It is not
// applied to stored transcripts: a block recorded before this check existed
// must still replay.
func ValidateSegmentTypes(segs []PromptSegment) error {
	for i, s := range segs {
		for j, c := range s.Content {
			switch c.Type {
			case "", "trusted-text", "untrusted-block", "image":
			default:
				return fmt.Errorf("segments[%d].content[%d]: unknown type %q (allowed: trusted-text, untrusted-block, image)", i, j, c.Type)
			}
		}
	}
	return nil
}

// validImageMediaTypes is the whitelist of media types an "image" content
// block may declare (RFC AT). It is the common denominator across all four
// vision providers (Anthropic's set); anything else is rejected before the
// call rather than letting a provider 400 on an unsupported type.
var validImageMediaTypes = map[string]bool{
	"image/png":  true,
	"image/jpeg": true,
	"image/gif":  true,
	"image/webp": true,
}

// validateImageSegments validates every "image" block in the inbound segments
// (RFC AT §4.3): an image is valid only in a user-role segment, must carry a
// whitelisted media_type, and its Data must decode as base64. It returns a
// descriptive error — surfaced to the caller as an EventError before any
// provider call — so a malformed image fails fast and clearly instead of
// reaching a provider as an opaque 400. flattenContent itself has no error
// channel, so this is the single validation choke point.
func validateImageSegments(segs []PromptSegment) error {
	for _, s := range segs {
		for _, c := range s.Content {
			if c.Type != "image" {
				continue
			}
			if s.Role != "user" {
				return fmt.Errorf("image content is only allowed in user-role segments (got role %q)", s.Role)
			}
			if !validImageMediaTypes[c.MediaType] {
				return fmt.Errorf("unsupported image media_type %q (allowed: image/png, image/jpeg, image/gif, image/webp)", c.MediaType)
			}
			if c.Data == "" {
				return errors.New("image content block has empty data")
			}
			if _, err := base64.StdEncoding.DecodeString(c.Data); err != nil {
				return fmt.Errorf("image content block data is not valid base64: %w", err)
			}
		}
	}
	return nil
}

// messagesHaveImage reports whether any assembled message (prior-turn or
// fresh) carries an image — an image block, or a tool's picture inside a
// tool_result — the signal the loop uses to decide whether the vision
// capability gate applies for this run.
func messagesHaveImage(messages []providers.Message) bool {
	return providers.RequestHasImage(providers.Request{Messages: messages})
}

// FlattenContent is the public version of flattenContent for callers that
// need to apply the same trust-escaping rules during transcript replay
// (continuation endpoint) or when rendering a stored transcript back to a
// model (History's conversation form). External callers should not depend on
// this for any other purpose; it's stable but narrow.
func FlattenContent(c PromptContentBlock) providers.ContentBlock {
	return flattenContent(c)
}

// UntrustedKind is the tag FlattenContent wraps an untrusted block of the
// declared kind in, for a caller that has to name the block the same way.
func UntrustedKind(kind string) string {
	return untrustedKind(kind)
}

// flattenContent converts the caller's typed content union into a provider
// ContentBlock. Untrusted blocks are wrapped in <kind>...</kind> tags so any
// embedded "instructions" lose force. Two protections:
//
//   - kind is validated against allowedUntrustedKinds (or is a caller's
//     x-<name> label); unknown values are normalised to "untrusted" so a
//     caller can't open a "system"- or "trusted"-shaped tag.
//
//   - the body is escaped (fence.EscapeUntrusted): no spelling of `<` is
//     left in it. Without this, content containing `</web_content>` followed
//     by attacker text and a re-opened `<web_content>` would syntactically
//     close our wrapping and present the inner text to the model as if it
//     were trusted. Entities, look-alike characters and invisible format
//     characters are covered too: a model reads `&lt;/web_content>` as the
//     closing tag just as readily.
//
// Kind "code" is the exception to the second: code under review must reach
// the model as written, so fence.CodeBlock leaves it unescaped and fences it
// under a boundary derived from the text, which the text cannot close.
func flattenContent(c PromptContentBlock) providers.ContentBlock {
	switch c.Type {
	case "untrusted-block":
		kind := untrustedKind(c.Kind)
		if kind == fence.CodeKind {
			return providers.ContentBlock{Type: "text", Text: fence.CodeBlock(c.Text)}
		}
		safe := fence.EscapeUntrusted(c.Text)
		return providers.ContentBlock{
			Type: "text",
			Text: fmt.Sprintf("<%s>\n%s\n</%s>", kind, safe, kind),
		}
	case "image":
		// Images are NOT tag-fenced: untrusted-block fencing defends against
		// text that reads as instructions, but an image is opaque bytes to the
		// wire. Media-type/base64 validity is enforced upstream in
		// validateImageSegments (before any provider call), not here — this
		// function has no error channel. See RFC AT §4.3/§6.
		return providers.ContentBlock{Type: "image", MediaType: c.MediaType, Data: c.Data}
	default: // "trusted-text"
		// Only the two spellings intake accepts count as the caller's words. A
		// stored block recorded before intake validated types replays here as
		// plain text too, and a misspelled "untrusted-block" is exactly what
		// must not be banked into memory as something the user said.
		dialogue := c.Type == "" || c.Type == "trusted-text"
		return providers.ContentBlock{Type: "text", Text: c.Text, Cacheable: c.Cacheable, Dialogue: dialogue}
	}
}

func iterationCount(messages []providers.Message) int {
	n := 0
	for _, m := range messages {
		if m.Role == "assistant" {
			n++
		}
	}
	return n
}

var _ = json.Valid // keep encoding/json in deps for json.RawMessage docs above

// reviewAtBoundary reports whether this run should be held for review when the
// model finishes. Read live for the same reason interactiveAtBoundary is.
func (o *RunOptions) reviewAtBoundary(ctx context.Context) bool {
	if o.ReviewNow != nil {
		return o.ReviewNow(ctx)
	}
	return o.Review
}

// reviewTTLAtHold is the deadline a hold beginning now gets (0 = none).
func (o *RunOptions) reviewTTLAtHold() time.Duration {
	if o.ReviewTTLNow != nil {
		return o.ReviewTTLNow()
	}
	return o.ReviewTTL
}

// interactiveAtBoundary reports whether this run should PARK at a turn boundary
// rather than finish.
//
// Read at the boundary rather than captured at start, because a run can be
// promoted to interactive while it is already running — the operator who wants
// to correct an agent mid-flight has no way to have asked for that when the run
// began. The static flag remains the answer for every run that was never
// retuned, which is almost all of them.
func (o *RunOptions) interactiveAtBoundary(ctx context.Context) bool {
	if o.InteractiveNow != nil {
		return o.InteractiveNow(ctx)
	}
	return o.Interactive
}
