package http

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A walk that pauses for a person is a run waiting on an Interruption, and is
// reported as one.
//
// A model's ask is seen waiting because the loop records its tool_call: the
// run-state stream announces the hold from the live event (holdAfter), and
// every run read derives awaited_state from the persisted row (awaited.ForRun).
// A walk asks without a model — a breakpoint, or an iteration cap escalated to
// a person, calls the Interruption tool directly — so neither ever saw it, and
// a paused walk read as a walk that was simply slow.
//
// The walk's ask is therefore recorded the way a model's is: a tool_call of
// Interruption `ask` on the walk's transcript when it starts and its tool_result
// when it ends, with a stream frame at each. Unlike a model's, whose tool_call
// is recorded as it is streamed, it is recorded once the question can be read.
// Reads derive the wait from those rows with no special case, on any replica,
// and the stream says what the reads say.

// walkAskInput is the recorded call's input: the op and kind the awaited
// derivation reads. The question stays on the interrupt row — a breakpoint's
// carries every pending prompt, and the transcript needs none of it to say what
// the walk is waiting on.
var walkAskInput = json.RawMessage(`{"op":"ask","kind":"question"}`)

// walkAwareAsk wraps the TeamDef tool's human ask: an ask made under a walk's
// run is recorded and announced as that run's wait for as long as it blocks.
// Any other caller is passed straight through.
func (s *Server) walkAwareAsk(ask func(context.Context, string) (string, error)) func(context.Context, string) (string, error) {
	return func(ctx context.Context, question string) (answer string, err error) {
		// The ask is filed under the ctx's run id, so that is the run waiting.
		w, ok := s.walks.get(tools.RunID(ctx))
		if !ok {
			return ask(ctx, question)
		}
		// The wait starts when the ask's interrupt row exists, which is when
		// the tool emits interruption_pending. Announced any earlier, a client
		// that reads the pending interrupts on hearing the walk is waiting
		// finds none. An ask refused before its row never was a wait, and is
		// not announced as one.
		var end func(string, error)
		emit := tools.EventEmitter(ctx)
		askCtx := tools.WithEventEmitter(ctx, func(ev providers.Event) {
			if ev.Type == providers.EventInterruptionPending && end == nil {
				end = s.holdWalk(ctx, w.meta)
			}
			emit(ev)
		})
		// Deferred: every way out of the ask — answered, timed out, declined,
		// cancelled with the walk — ends the wait.
		defer func() {
			if end != nil {
				end(answer, err)
			}
		}()
		return ask(askCtx, question)
	}
}

// holdWalk records and announces the walk's wait on an Interruption, and
// returns what ends it.
func (s *Server) holdWalk(ctx context.Context, meta runStateMeta) (end func(answer string, err error)) {
	// Written on a ctx that survives the walk's cancel: a cancelled walk's ask
	// returns because the ctx ended, and its end must still be recorded, or the
	// row would say the run was waiting on it after all.
	bg := context.WithoutCancel(ctx)
	// Unique per ask: the derivation pairs a result with its call by id.
	id := "walk_ask_" + strings.TrimPrefix(store.MintInterruptID(time.Now()), "intr_")
	s.recordWalkEvent(bg, meta.RunID, providers.Event{Type: providers.EventToolCall,
		ToolUse: &providers.ToolUse{ID: id, Name: "Interruption", Input: walkAskInput}})
	state, on := awaited.FromToolUse("Interruption", walkAskInput)
	s.publishHold(meta, runHold{state: state, on: on})
	return func(answer string, err error) {
		res := providers.Event{Type: providers.EventToolResult,
			ToolUse: &providers.ToolUse{ID: id, Name: "Interruption"}, Text: answer}
		if err != nil {
			res.Text, res.IsError = err.Error(), true
		}
		res.Text = s.redactor.String(res.Text)
		s.recordWalkEvent(bg, meta.RunID, res)
		s.publishHold(meta, runHold{})
	}
}

// recordWalkEvent appends one event to the walk's transcript. A failed write
// is logged, not returned: the pause itself does not depend on it.
func (s *Server) recordWalkEvent(ctx context.Context, runID string, ev providers.Event) {
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	if err := s.store.AppendEvent(ctx, runID, string(ev.Type), payload); err != nil {
		slog.Warn("teamdef: record event on walk run failed", "run_id", runID, "type", ev.Type, "err", err)
	}
}

// recordWalkDecision puts one visit to a decision state on the walk's
// transcript. Wired into the TeamDef tool by SetTeamDefTool.
//
// It is the walk's record of that state: a decision starts no member run, and
// a walk started detached returns no steps, so a caller holding only the
// walk's run id reads the answer here, from the run's event stream while the
// walk runs and from the same stream or the transcript once it has ended.
//
// Written on a ctx that survives the walk's cancel, like a pause's end: the
// decision was made, and a cancel landing just after it must not lose it.
// Masked like every persisted event.
func (s *Server) recordWalkDecision(ctx context.Context, walkRunID string, d teamrun.DecisionVisit) {
	if s.store == nil || walkRunID == "" {
		return
	}
	s.recordWalkEvent(context.WithoutCancel(ctx), walkRunID, providers.Event{Type: providers.EventTeamDecision,
		TeamDecision: &providers.TeamDecisionInfo{State: d.State, Visit: d.Visit, Edge: d.Edge, Next: d.Next,
			Answer: s.redactor.Bytes(json.RawMessage(d.Answer))}})
}
