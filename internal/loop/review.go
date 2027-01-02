package loop

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/attempts"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
)

// HeldReview describes a hold a run was in when it paused: the turn it was held
// at and its round. A resumed run given one is held again before any model call.
type HeldReview struct {
	SinceTurn int
	Round     int
	// HeldAt is when the hold began. A review deadline runs from it, so a
	// restart does not hand an unreviewed hold a fresh window.
	HeldAt time.Time
	// HeldBy names the agent_stop hook that took the hold; empty for a hold
	// review arming took.
	HeldBy string
}

// lastAssistantText is the text of the conversation's last assistant turn —
// the answer a restored hold was holding.
func lastAssistantText(messages []providers.Message) string {
	for i := len(messages) - 1; i >= 0; i-- {
		if messages[i].Role != "assistant" {
			continue
		}
		var b strings.Builder
		for _, c := range messages[i].Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		return b.String()
	}
	return ""
}

// StopReasonRejected is the stop reason of a run a reviewer rejected without
// feedback. The server maps it to the rejected run status.
const StopReasonRejected = "rejected"

// StopReasonReviewExpired is the stop reason of a run whose hold outlived its
// review deadline (RunOptions.ReviewTTL) with no verdict. The server maps it
// to the rejected run status: an answer nobody looked at is never approved.
const StopReasonReviewExpired = "review_expired"

// EndsRejected reports whether a run that stopped for stopReason ended
// rejected: its answer was turned down, or nobody ruled on it in time. Every
// surface that reports a run's status derives it from this, so a blocking
// spawn cannot call completed a run whose row says rejected.
func EndsRejected(stopReason string) bool {
	return stopReason == StopReasonRejected || stopReason == StopReasonReviewExpired
}

// AnswerText collects a run's answer from its streamed events. A run held for
// review and sent back answers again; the revision replaces the answer it
// revises, so only the text streamed since the last hold is the answer. An
// answer an agent_stop hook blocked is replaced the same way, and what a model
// call streamed before it broke is left out (attempts.Text).
type AnswerText struct {
	text attempts.Text
	held bool
}

// Observe folds one event into the answer.
func (a *AnswerText) Observe(ev providers.Event) {
	switch ev.Type {
	case providers.EventAwaitingReview:
		a.held = true
	case providers.EventHookDecision:
		if d := ev.HookDecision; d != nil && d.Phase == "agent_stop" && d.Decision == "block" {
			a.held = true
		}
	case providers.EventText:
		if a.held {
			a.text.Reset()
			a.held = false
		}
	}
	a.text.Observe(ev)
}

// String is the answer so far.
func (a *AnswerText) String() string { return a.text.String() }

// StopReasonDeniedByHook is the stop reason of a run an agent_start hook
// denied before any model call.
const StopReasonDeniedByHook = "denied_by_hook"

// StopReasonRepeatedFailedCall ends a run that kept re-sending a failed tool
// call after the dispatcher refused it as unable to succeed (see
// tools/repeat.go). Its own reason so a client can tell it from a crash.
const StopReasonRepeatedFailedCall = "repeated_failed_call"

// StopReasonTokenLimit is the stop reason of a run RunOptions.BudgetGate
// stopped: its (tenant, user) went over a hard token budget while it ran.
// The run is recorded failed.
const StopReasonTokenLimit = "token_limit"

// StopReasonMaxIterations is the stop reason of a run that used every
// iteration it was allowed — its closing turn's answer included — before it
// finished. The run is recorded completed; a parent is told it was capped.
const StopReasonMaxIterations = "max_iterations"

// StopReasonStopBlocked is the stop reason of a run whose answer agent_stop
// hooks blocked more than MaxStopBlocks times in a row.
const StopReasonStopBlocked = "stop_blocked"

// MaxStopBlocks is how many times in a row agent_stop hooks may block an
// answer and send the model back. One block past it fails the run: a
// validator that can never be satisfied must not loop a run forever.
const MaxStopBlocks = 3

// blockTurn is the user turn an agent_stop block sends back to the model.
func blockTurn(reason string) providers.Message {
	return providers.Message{Role: "user", Content: []providers.ContentBlock{{Type: "text", Text: reason}}}
}

// appendStartContext adds agent_start hooks' context to the prompt: into the
// last user turn, as text of its own, so the prompt still ends on the user and
// a transcript replay can put it back in the same place.
func appendStartContext(messages []providers.Message, extra []string) []providers.Message {
	if len(extra) == 0 {
		return messages
	}
	blocks := make([]providers.ContentBlock, 0, len(extra))
	for _, t := range extra {
		blocks = append(blocks, providers.ContentBlock{Type: "text", Text: t})
	}
	if n := len(messages); n > 0 && messages[n-1].Role == "user" {
		last := messages[n-1]
		last.Content = append(append([]providers.ContentBlock(nil), last.Content...), blocks...)
		out := append([]providers.Message(nil), messages[:n-1]...)
		return append(out, last)
	}
	return append(messages, providers.Message{Role: "user", Content: blocks})
}

// errReviewAbandoned ends a run whose hold stopped without a verdict for a
// reason other than its context (the steer queue closed).
var errReviewAbandoned = errors.New("the review hold ended without a verdict")

// reviewOutcome is how a hold for review ended.
type reviewOutcome int

const (
	// reviewApproved: the run completes (or, if interactive, parks for more
	// input) with the answer it was held on.
	reviewApproved reviewOutcome = iota
	// reviewRevise: feedback was appended as a user turn; the loop runs
	// another turn and, still armed, is held again.
	reviewRevise
	// reviewRejected: rejected with no feedback; the run ends rejected.
	reviewRejected
	// reviewAborted: ctx cancelled or the queue closed while held.
	reviewAborted
	// reviewExpired: the review deadline passed with no verdict; the run
	// ends rejected.
	reviewExpired
)

// emitVerdict records how a hold ended. m is the message that ended it, or the
// zero Message when none did. The time is cut to what every store keeps.
func emitVerdict(emit func(providers.Event), verdict string, round int, m steer.Message) {
	emit(providers.Event{Type: providers.EventReviewVerdict, ReviewVerdict: &providers.ReviewVerdictInfo{
		Verdict: verdict, Round: round, At: time.Now().UTC().Truncate(time.Microsecond),
		RuledBy: m.SentBy, RuledByTenant: m.SentByTenant,
	}})
}

// parkForReview holds a run whose model has finished until an operator's
// verdict arrives on the steer queue.
//
// A verdict queued BEFORE the hold began is discarded. The server only accepts
// a verdict for a run whose latest event says it is held, so an old one can
// only be a duplicate of a verdict already acted on, and acting on it would
// approve (or reject) the revision nobody has read yet. So is a verdict naming
// another round: the server checks the round first, but the hold can change
// between its read and the push. An ordinary operator
// message is the exception: one that arrived after the last turn drained the
// queue is still the operator's intent, so it is read as feedback.
//
// A compaction is applied in place and the hold is announced again, so a live
// view that just rendered the compaction shows the run held. Disarming review
// while held releases the hold as approved: the retune pushes an approval, and
// the heartbeat re-reads the arming as a backstop for a disarm that lands just
// as the hold begins.
//
// acceptFrom is when verdicts start to count: the moment the hold began, or the
// zero time for a hold restored after a restart, whose steer queue is new to
// this process and so cannot hold a stale verdict — and may already hold a
// fresh one, sent before the restored hold got here.
//
// heldSince is when the hold began, which the review deadline runs from
// (opts.reviewTTLAtHold, read once here; none when zero). A deadline that passes while the runtime is
// paused waits for the pause to lift: a paused runtime does not end runs. For
// the same reason a verdict that arrives while paused waits for the lift too,
// and one that waited out the pause wins over a deadline that passed in it.
//
// heldBy names the agent_stop hook that took the hold, or is empty when review
// arming took it. A hook's hold is not released by disarming review: arming
// did not take it.
func parkForReview(ctx context.Context, opts *RunOptions, messages []providers.Message, sinceTurn, round, lastCtxTokens, preambleTokens int, acceptFrom, heldSince time.Time, heldBy string, emit func(providers.Event)) ([]providers.Message, int, reviewOutcome) {
	if opts.OnReviewHold != nil {
		opts.OnReviewHold(true)
		defer opts.OnReviewHold(false)
	}
	// For a code agent the hold is a wait: a reviewer's verdict does not spend
	// its budget, or a slow review would leave it none to revise with. It
	// still counts against the run's lifetime, like every wait.
	defer providers.BeginWait(ctx)()
	heldAt := acceptFrom
	var deadline <-chan time.Time
	expiresAt := ""
	if ttl := opts.reviewTTLAtHold(); ttl > 0 {
		due := heldSince.Add(ttl)
		expiresAt = due.UTC().Format(time.RFC3339)
		timer := time.NewTimer(time.Until(due))
		defer timer.Stop()
		deadline = timer.C
	}
	announce := func() {
		emit(providers.Event{Type: providers.EventAwaitingReview,
			AwaitingReview: &providers.AwaitingReviewEventInfo{SinceTurn: sinceTurn, Round: round, ExpiresAt: expiresAt, HeldBy: heldBy}})
	}
	announce()
	t := time.NewTicker(parkHeartbeatInterval)
	defer t.Stop()
	pp := newParkPause(ctx, opts.PauseGate)
	defer pp.done()
	expiredWhilePaused := false
	lendRetry := lendSlotToPark(ctx, opts) // a reviewer's time holds no run slot
	// handle acts on one message from the steer queue; the bool reports that
	// it ended the hold, with the outcome.
	handle := func(m steer.Message) (reviewOutcome, bool) {
		if m.IsVerdict() && (m.EnqueuedAt.Before(heldAt) || (m.Round != 0 && m.Round != round)) {
			return 0, false
		}
		switch {
		case m.IsChannel():
			// A run held for review takes no new input but a ruling; the
			// delivery stays in the channel for after the hold.
			m.SettleChannel(false)
			return 0, false
		case m.Kind == steer.KindCompact:
			messages = applyCompactSummary(messages, m.Text, m.KeepN, m.KeepFirst, emit)
			lastCtxTokens = estimatePromptTokens(preambleTokens, messages)
			announce()
			return 0, false
		case m.Kind == steer.KindApprove:
			verdict := providers.VerdictApproved
			if m.Source == steer.SourceRetune {
				verdict = providers.VerdictReleased
			}
			emitVerdict(emit, verdict, round, m)
			return reviewApproved, true
		case strings.TrimSpace(m.Text) == "":
			if m.Kind == steer.KindReject {
				emitVerdict(emit, providers.VerdictRejected, round, m)
				return reviewRejected, true
			}
			return 0, false // an empty operator message says nothing
		}
		// Feedback: a reject with text, or a plain operator message. The
		// verdict goes first: its feedback is the user turn after it.
		emitVerdict(emit, providers.VerdictSentBack, round, m)
		messages = append(messages, providers.Message{
			Role:    "user",
			Content: []providers.ContentBlock{{Type: "text", Text: m.Text}},
		})
		if opts.OnSteer != nil {
			opts.OnSteer(m)
		}
		reResolveForOperatorTurn(ctx, opts, messages, emit)
		return reviewRevise, true
	}
	for {
		// While the park records a pause, the queue is not read: a verdict
		// that arrives then waits in it, in order, and is acted on when the
		// pause lifts. A paused runtime does not end runs, and a verdict
		// would end this one (or start its next turn) under the pause.
		queue := opts.SteerQueue
		if pp.recording() {
			queue = nil
		}
		select {
		case <-lendRetry:
			lendRetry = lendSlotToPark(ctx, opts)
			continue
		case <-pp.declared():
			pp.onDeclared()
			continue
		case <-pp.lifted():
			pp.onLifted()
			if expiredWhilePaused {
				// A verdict that waited out the pause was given before anyone
				// could act on the deadline; it stands over the expiry.
				for {
					select {
					case m, ok := <-opts.SteerQueue:
						if !ok {
							return messages, lastCtxTokens, reviewAborted
						}
						if outcome, done := handle(m); done {
							return messages, lastCtxTokens, outcome
						}
					default:
						emitVerdict(emit, providers.VerdictExpired, round, steer.Message{})
						return messages, lastCtxTokens, reviewExpired
					}
				}
			}
			continue
		case <-deadline:
			if pp.recording() {
				expiredWhilePaused = true
				continue
			}
			emitVerdict(emit, providers.VerdictExpired, round, steer.Message{})
			return messages, lastCtxTokens, reviewExpired
		case m, ok := <-queue:
			if !ok {
				return messages, lastCtxTokens, reviewAborted
			}
			if outcome, done := handle(m); done {
				return messages, lastCtxTokens, outcome
			}
			continue
		case <-t.C:
			if opts.OnHeartbeat != nil {
				opts.OnHeartbeat()
			}
			lendRetry = lendSlotToPark(ctx, opts) // what kept the slot in use may have ended
			// A disarm is an approval, held back while paused like any other.
			if heldBy == "" && !pp.recording() && !opts.reviewAtBoundary(ctx) {
				emitVerdict(emit, providers.VerdictReleased, round, steer.Message{})
				return messages, lastCtxTokens, reviewApproved
			}
		case <-ctx.Done():
			return messages, lastCtxTokens, reviewAborted
		}
	}
}

type iterationKey struct{}

// withIteration records the loop iteration on its context, so a hook fired
// from inside the iteration without the counter at hand (a compaction) still
// reports which one it was.
func withIteration(ctx context.Context, iter int) context.Context {
	return context.WithValue(ctx, iterationKey{}, iter)
}

func IterationOf(ctx context.Context) int {
	n, _ := ctx.Value(iterationKey{}).(int)
	return n
}
