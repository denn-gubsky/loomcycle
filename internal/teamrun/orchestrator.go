// Package teamrun is the runtime orchestrator for RFC AP agent teams: it walks a
// TeamDef's state graph for one unit of work, running each non-terminal state's
// handler and following the transition the handler selects, until it reaches a
// terminal state (done) or a state's per-state cycle cap (ErrIterationCap).
//
// The engine is a pure graph-walker. It does NOT spawn agents, read the store,
// or touch a Document chunk — a Runner does the execution and a Task carries the
// mutable walk position. This keeps the state-machine logic deterministic and
// unit-testable with a fake runner; the production wiring (spawning agents via
// the connector, persisting the position onto a Document chunk, firing an
// Interruption on the cap, and a trigger surface) is layered on top (a
// follow-up), not baked into the walk.
//
// The engine is handler-kind-agnostic beyond stopping at `terminal`: which state
// runs, how, and which edge it picks are all the Runner's concern. So
// `parallel`/`consolidator` fan-out and consolidator-driven edge selection live
// entirely in the Runner (see internal/teamrun/spawn.go) — this walk is
// unchanged by them.
package teamrun

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// Runner executes one non-terminal state's handler and reports the outcome. The
// production runner spawns the state's AgentDef(s) via the connector; a test
// runner returns canned outcomes. A returned error aborts the walk.
// The Task rather than a bare input string: a handler needs to READ the walk's
// variables (to expand its prompts) and WRITE them (a `vars` state's assignments,
// any state's captures), and Task is already documented as the mutable walk
// position. Passing it keeps that data flow explicit — the alternative, threading
// variables through ctx, hides it.
type Runner interface {
	RunHandler(ctx context.Context, state teamgraph.State, task *Task) (Outcome, error)
}

// Outcome is what a handler produced: the text output (which becomes the next
// state's input) and the transition label it selected. An empty Edge defaults to
// teamgraph.OnSuccess, so a linear handler needn't name its single edge.
type Outcome struct {
	Output string
	Edge   string
	// Fallback is the edge to take when the definition has no transition for
	// Edge. A decision state sets it to success: an answer with no edge of its
	// own takes the state's "everything else" edge. Empty means a missing
	// transition for Edge fails the walk, as it always has.
	Fallback string
	// Answer is what a decision state's model answered, as JSON. It is kept
	// apart from Output, which stays what the state hands on: a decision
	// routes work, it does not replace it.
	Answer string
}

// Task is the mutable walk position for one unit of work (a Document chunk, or an
// ephemeral run). The caller persists it between steps — State + IterationCounts
// ride the chunk's status + fields in production; Input threads handler output to
// the next state. A zero State starts the walk at the definition's entry.
type Task struct {
	State           string
	Input           string
	IterationCounts map[string]int
	// Takes counts how often each transition with a max_takes was taken.
	Takes map[TransitionKey]int
	// Rounds is what the state being run may tell its members about the limits
	// it works under. Walk sets it for each visit.
	Rounds Rounds
	// WalkID identifies this traversal, so the runs a walk spawns can be
	// grouped back together afterwards. Minted by Walk when empty; a caller
	// that already has an id (a resumed board-bound walk) supplies its own.
	//
	// It is a correlation key and nothing more: nothing branches on it, and an
	// empty one only means the runs cannot be grouped, never that the walk
	// behaves differently.
	WalkID string
	// StateVisit is the walk's ordinal of state visits: Walk bumps it each
	// time it dispatches a state's handler, so while a handler runs it names
	// THAT visit (1 for the first, never reused). Every run the handler starts
	// is stamped with it.
	//
	// It is not IterationCounts: a cap `continue` resets a state's count to 1
	// and a reroute to 0, so the count cannot tell two visits of one state
	// apart. A rerouted entry dispatches nothing and consumes no visit.
	StateVisit int
	// leavesOnCancel is whether the state being run has a `cancelled`
	// transition. Walk sets it before each handler: a fan-out ends at its first
	// cancelled member only when the walk has somewhere to go.
	leavesOnCancel bool
	// Vars carries the workflow's ${var.*} values across states. A flat string
	// map on purpose — see Expand for why this is not a typed variable bus.
	// Nil until a state assigns or captures one; use SetVar rather than writing
	// it directly so the lazy init lives in one place.
	Vars map[string]string
}

// SetVar records a variable on the task, allocating the map on first use.
func (t *Task) SetVar(name, value string) {
	if t.Vars == nil {
		t.Vars = map[string]string{}
	}
	t.Vars[name] = value
}

// SeedVars gives the task each of defaults it does not already carry. A name
// the task has — supplied when the walk was started, or carried by a task that
// came from somewhere else — keeps its value, including an empty one: present
// is the test, not non-empty, so a caller can blank a default.
func (t *Task) SeedVars(defaults map[string]string) {
	for name, value := range defaults {
		if _, has := t.Vars[name]; !has {
			t.SetVar(name, value)
		}
	}
}

// Rounds are the limits one visit of a state works under.
type Rounds struct {
	// Limit is how often the walk may enter the state.
	Limit int
	// TakesLeft is how many more rounds the limited transitions allow, as text;
	// "" when no limited transition touches the state.
	TakesLeft string
}

// TransitionKey names one transition: a state's outbound labels are unique.
type TransitionKey struct{ From, On string }

// StepRecord is one executed state, for the caller's trace/audit.
type StepRecord struct {
	State   string // the state that ran
	Handler string // its handler kind
	Agent   string // the handler's agent (for kind=agent/consolidator)
	Edge    string // the transition label taken
	Next    string // the destination state
	Output  string // the handler's output
	Answer  string // a decision state's answer, as JSON; "" for every other kind
	// Limit says a used-up limit sent the walk to Next: LimitTransition when
	// the selected Edge was used up, LimitState when the state itself was, and
	// its handler did not run. Next is "" when the walk ended there.
	Limit string
	// CancelledRun is the run whose cancel took the `cancelled` transition; ""
	// for every other.
	CancelledRun string
}

// What a used-up limit belongs to (StepRecord.Limit).
const (
	LimitState      = "state"
	LimitTransition = "transition"
)

// How a step ended (Step.Outcome).
const (
	// StepDone: the handler ran and the walk took a transition, a `cancelled`
	// one included.
	StepDone = "done"
	// StepFailed: the handler failed, or chose an edge the state does not have.
	StepFailed = "failed"
	// StepCancelled: the walk was cancelled while the handler ran.
	StepCancelled = "cancelled"
	// StepSkipped: the state's own limit was used up, so its handler did not
	// run.
	StepSkipped = "skipped"
)

// Step is one state the walk is over with. Unlike the returned trace it covers
// the steps that ended badly, and a used-up state a person ruled on.
type Step struct {
	StepRecord
	Visit              int // Task.StateVisit; 0 for StepSkipped
	Outcome            string
	Err                error // why, for StepFailed and StepCancelled
	StartedAt, EndedAt time.Time
}

// ErrIterationCap is returned when a state is entered more than the definition's
// per-state cap allows — the caller raises an Interruption. It is a distinct type
// (not a sentinel) so the caller can read which state and the counts.
type ErrIterationCap struct {
	State string
	Count int
	Max   int
	// On and To are set when the limit is a transition's max_takes and not the
	// state's: the label and the destination of the transition out of State.
	On, To string
}

// IsTransition reports a used-up transition, as against a used-up state.
func (e *ErrIterationCap) IsTransition() bool { return e.On != "" }

func (e *ErrIterationCap) Error() string {
	if e.IsTransition() {
		return fmt.Sprintf("teamrun: transition %q from state %q to %q exceeded max_takes (%d > %d)", e.On, e.State, e.To, e.Count, e.Max)
	}
	return fmt.Sprintf("teamrun: state %q exceeded max_iterations (%d > %d)", e.State, e.Count, e.Max)
}

// CapAction is what a cap observer (OnCap) decides when a state trips its
// per-state iteration cap. The zero value is CapAbort so a nil/incomplete
// decision fails safe — the termination guarantee holds no matter what the
// observer returns.
type CapAction int

const (
	// CapAbort terminates the walk with *ErrIterationCap (the same outcome as
	// having no observer). It is the zero value — an unanswered / timed-out /
	// declined human interruption maps here, so the walk always terminates.
	CapAbort CapAction = iota
	// CapContinue grants the capped state one more full max-iteration window
	// (the tripping entry becomes #1 of the new window) and runs its handler.
	// A used-up transition is taken this once, and trips again the next time.
	CapContinue
	// CapReroute abandons the capped state's handler this cycle and jumps the
	// walk to Reroute instead, clearing the capped state's counter so a later
	// revisit gets a fresh window. An empty/unknown Reroute target degrades to
	// CapAbort at the next state lookup (fail safe).
	CapReroute
)

// CapDecision is an OnCap observer's ruling.
type CapDecision struct {
	Action  CapAction
	Reroute string // target state id when Action == CapReroute
}

// Option customizes a Walk. Zero options → the walk behaves exactly as the
// bare four-argument form always has (nothing observed; a cap returns
// *ErrIterationCap), so existing callers and the default op=run path are
// byte-identical.
type Option func(*walkConfig)

type walkConfig struct {
	// onEnterState fires once for each state the walk enters (including the
	// terminal state), with that state's id. A board-bound run persists the
	// position here (chunk.status = state). A returned error aborts the walk.
	onEnterState func(ctx context.Context, state string) error
	// onCap fires when a state trips its iteration cap. Its CapDecision steers
	// the walk (abort / continue / reroute). A returned error aborts the walk
	// with that error. nil = a cap returns *ErrIterationCap as before.
	onCap func(ctx context.Context, cap *ErrIterationCap) (CapDecision, error)
	// onDecision fires after each visit to a decision state, once the
	// transition out of it is known.
	onDecision func(ctx context.Context, d DecisionVisit)
	// onProgress fires at each state the walk is about to work, and at the end
	// state it reaches.
	onProgress func(ctx context.Context, p Progress)
	// onStep fires when the walk is over with a state.
	onStep func(ctx context.Context, s Step)
}

// OnStep registers an observer of each step as it ends, however it ends. It
// cannot fail the walk. An end state is no step.
func OnStep(f func(ctx context.Context, s Step)) Option {
	return func(c *walkConfig) { c.onStep = f }
}

// Progress is where a walk is and how far through its loop limits.
type Progress struct {
	State string
	// Visit, Iteration and IterationLimit are 0 at an end state, which nothing
	// works.
	Visit, Iteration, IterationLimit int
	// Limit is the LimitState or LimitTransition that sent the walk here in
	// place of where the graph leads; "" for an ordinary step.
	Limit string
	Takes []Take
}

// Take is one limited transition: how often the walk took it, and its limit.
type Take struct {
	From, On, To    string
	Taken, MaxTakes int
}

// OnProgress registers an observer of the walk's position and counts. It
// cannot fail the walk.
func OnProgress(f func(ctx context.Context, p Progress)) Option {
	return func(c *walkConfig) { c.onProgress = f }
}

// DecisionVisit is one visit of a walk to a decision state.
type DecisionVisit struct {
	State  string // the decision state
	Visit  int    // the walk's ordinal of state visits (Task.StateVisit)
	Edge   string // the transition taken
	Next   string // where it leads
	Answer string // what the model answered, as JSON
}

// OnDecision registers an observer of the walk's decision states: the seam a
// caller uses to put each answer on the walk's record as it is made. It cannot
// fail the walk; a decision whose record could not be written was still made.
func OnDecision(f func(ctx context.Context, d DecisionVisit)) Option {
	return func(c *walkConfig) { c.onDecision = f }
}

// OnEnterState registers a hook fired as the walk enters each state (terminal
// included) — the seam a durable board-bound run uses to persist chunk.status.
func OnEnterState(f func(ctx context.Context, state string) error) Option {
	return func(c *walkConfig) { c.onEnterState = f }
}

// OnCap registers a hook that decides what happens when a state trips its
// iteration cap — the seam for human-in-the-loop escalation (Interruption).
// Without it a cap terminates the walk with *ErrIterationCap.
func OnCap(f func(ctx context.Context, cap *ErrIterationCap) (CapDecision, error)) Option {
	return func(c *walkConfig) { c.onCap = f }
}

// Walk drives task from its current state (or the definition's entry when
// task.State is empty) to a terminal state, mutating task in place as it goes:
// each non-terminal state's handler runs via r, its selected edge picks the next
// state, and its output becomes the next input. It returns the ordered trace of
// executed states.
//
// A nil error means the walk entered a terminal state, and task.State is that
// state's id — the end the walk reached. It is read from the task, not the
// trace: a walk that starts AT a terminal (a board resumed at its end state)
// returns an empty trace.
//
// Termination is guaranteed: every non-terminal state increments its own entry
// count, and exceeding the per-state cap returns *ErrIterationCap — unless the
// state declares where to go instead (on_exhausted), or an
// OnCap observer rules CapContinue/CapReroute, in which case the loop is bounded
// instead by how long a human keeps answering (an unanswered/aborted decision
// still returns *ErrIterationCap). So a pushback loop that never converges is
// always bounded, never infinite.
func Walk(ctx context.Context, d teamgraph.Definition, task *Task, r Runner, opts ...Option) ([]StepRecord, error) {
	if task == nil {
		return nil, fmt.Errorf("teamrun: nil task")
	}
	var cfg walkConfig
	for _, o := range opts {
		o(&cfg)
	}
	if task.State == "" {
		task.State = d.Entry
	}
	if task.IterationCounts == nil {
		task.IterationCounts = map[string]int{}
	}
	if task.WalkID == "" {
		task.WalkID = mintWalkID()
	}
	// The team's declared defaults, before any state runs. Here rather than at
	// the caller so every way a walk is started gets them, and only for names
	// the task does not carry: a walk's variables are not persisted, so a task
	// arrives with exactly what its start supplied, and a default must not win
	// over that. A board-bound walk resumed mid-graph is seeded too — what its
	// earlier `vars` states bound is gone with the walk that bound it, and the
	// declared default is the value its later states were written against.
	task.SeedVars(d.Vars)
	if task.Takes == nil {
		task.Takes = map[TransitionKey]int{}
	}

	var trace []StepRecord
	// The used-up states passed over since a handler last ran. A walk that
	// comes back to one is going round a ring of on_exhausted routes in which
	// nothing runs and so nothing is counted: it ends there instead.
	passed := map[string]bool{}
	sentBy := "" // the limit that sent the walk to the state it is entering
	progress := func(p Progress) {
		if cfg.onProgress == nil {
			return
		}
		p.Limit = sentBy
		for _, t := range d.Transitions {
			if t.MaxTakes > 0 {
				p.Takes = append(p.Takes, Take{From: t.From, On: t.On, To: t.To, MaxTakes: t.MaxTakes,
					Taken: task.Takes[TransitionKey{From: t.From, On: t.On}]})
			}
		}
		cfg.onProgress(ctx, p)
	}
	ended := func(s Step) {
		if cfg.onStep != nil {
			cfg.onStep(ctx, s)
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return trace, err
		}
		st, ok := teamgraph.StateByID(d, task.State)
		if !ok {
			return trace, fmt.Errorf("teamrun: current state %q is not in the team definition", task.State)
		}
		// Observe the entered (validated) state before dispatch, so a board-bound
		// run persists the position it is ABOUT to work — a crash resumes at this
		// state (at-least-once for its handler). Fires for the terminal state too,
		// so a completed board lands on the end state.
		if cfg.onEnterState != nil {
			if err := cfg.onEnterState(ctx, st.ID); err != nil {
				return trace, err
			}
		}
		if st.Handler.Kind == teamgraph.HandlerTerminal {
			progress(Progress{State: st.ID})
			return trace, nil // reached an end state — done
		}

		// Count this entry before running, and refuse to run past the cap so a
		// non-converging loop can't spend an extra handler run on overflow.
		task.IterationCounts[st.ID]++
		max := teamgraph.EffectiveMaxIterations(d, st)
		if n := task.IterationCounts[st.ID]; n > max {
			reached := time.Now()
			// next is "" when the walk ends at the used-up state.
			skipped := func(next string) StepRecord {
				rec := StepRecord{State: st.ID, Handler: st.Handler.Kind, Agent: st.Handler.Agent, Next: next, Limit: LimitState}
				ended(Step{StepRecord: rec, Outcome: StepSkipped, StartedAt: reached, EndedAt: time.Now()})
				return rec
			}
			if st.OnExhausted != "" && !passed[st.ID] {
				passed[st.ID] = true
				trace = append(trace, skipped(st.OnExhausted))
				task.State, sentBy = st.OnExhausted, LimitState
				continue
			}
			capErr := &ErrIterationCap{State: st.ID, Count: n, Max: max}
			if cfg.onCap == nil {
				skipped("")
				return trace, capErr
			}
			dec, err := cfg.onCap(ctx, capErr)
			if err != nil {
				skipped("")
				return trace, err
			}
			switch dec.Action {
			case CapContinue:
				// Fresh window; this tripping entry becomes iteration #1.
				task.IterationCounts[st.ID] = 1
			case CapReroute:
				if err := refuseInputReentry(d, st.ID, dec.Reroute); err != nil {
					skipped("")
					return trace, err
				}
				// Not on the returned trace, whose form callers rely on.
				skipped(dec.Reroute)
				// Unstick the capped state (fresh window on a future revisit) and
				// jump. An unknown target is caught by StateByID next iteration.
				task.IterationCounts[st.ID] = 0
				task.State, sentBy = dec.Reroute, LimitState
				continue
			default: // CapAbort (and the zero value) — terminate, fail safe.
				skipped("")
				return trace, capErr
			}
		}

		task.StateVisit++
		clear(passed)
		progress(Progress{State: st.ID, Visit: task.StateVisit, Iteration: task.IterationCounts[st.ID], IterationLimit: max})
		task.Rounds = Rounds{Limit: max, TakesLeft: takesLeft(d, st.ID, task.Takes)}
		_, task.leavesOnCancel = teamgraph.TransitionOn(d, st.ID, teamgraph.OnCancelled)
		step := Step{StepRecord: StepRecord{State: st.ID, Handler: st.Handler.Kind, Agent: st.Handler.Agent},
			Visit: task.StateVisit, StartedAt: time.Now()}
		out, err := r.RunHandler(ctx, st, task)
		step.EndedAt = time.Now()
		failed := func(err error) error {
			step.Outcome, step.Err = StepFailed, err
			if ctx.Err() != nil {
				step.Outcome = StepCancelled
			}
			ended(step)
			return err
		}
		var cancelled *MemberCancelledError
		if task.leavesOnCancel && ctx.Err() == nil && errors.As(err, &cancelled) {
			// The next state gets what this one was handed: the cancelled run's
			// answer, if it had one, is unfinished work.
			out, err = Outcome{Output: task.Input, Edge: teamgraph.OnCancelled}, nil
		} else {
			cancelled = nil
		}
		if err != nil {
			return trace, failed(fmt.Errorf("teamrun: state %q handler: %w", st.ID, err))
		}
		edge := out.Edge
		if edge == "" {
			edge = teamgraph.OnSuccess
		}
		via, ok := teamgraph.TransitionOn(d, st.ID, edge)
		if !ok && out.Fallback != "" {
			if via, ok = teamgraph.TransitionOn(d, st.ID, out.Fallback); ok {
				edge = out.Fallback
			}
		}
		if edge == teamgraph.OnCancelled && cancelled == nil {
			ok = false // an agent named it; only a cancel takes it
		}
		if !ok {
			return trace, failed(fmt.Errorf("teamrun: state %q handler selected edge %q with no matching transition", st.ID, edge))
		}
		next, limit, limitErr := takeTransition(ctx, d, via, task, cfg.onCap)

		if cfg.onDecision != nil && st.Handler.Kind == teamgraph.HandlerDecision {
			cfg.onDecision(ctx, DecisionVisit{State: st.ID, Visit: task.StateVisit, Edge: edge, Next: next, Answer: out.Answer})
		}
		if cancelled != nil {
			step.CancelledRun = cancelled.RunID
		}
		step.Edge, step.Next, step.Limit = edge, next, limit
		step.Output, step.Answer = out.Output, out.Answer
		step.Outcome = StepDone
		trace = append(trace, step.StepRecord)
		ended(step)
		// After the step is on the trace: its handler ran, and its output is
		// what a person or a caller wants when the loop did not converge.
		if limitErr != nil {
			return trace, limitErr
		}
		task.Input = out.Output
		task.State, sentBy = next, limit
	}
}

// takesLeft is the fewest takes left among the limited transitions out of a
// state, which its members choose between; for a state with none, among those
// into it, which brought the work back. "" when neither has one.
func takesLeft(d teamgraph.Definition, state string, takes map[TransitionKey]int) string {
	out, in := -1, -1
	fewer := func(have, left int) int {
		if have < 0 {
			return left
		}
		return min(have, left)
	}
	for _, t := range d.Transitions {
		// Nobody chooses a cancel, so it is no round a member has left.
		if t.MaxTakes == 0 || t.On == teamgraph.OnCancelled {
			continue
		}
		left := t.MaxTakes - takes[TransitionKey{From: t.From, On: t.On}]
		if t.From == state {
			out = fewer(out, left)
		} else if t.To == state {
			in = fewer(in, left)
		}
	}
	switch {
	case out >= 0:
		return strconv.Itoa(out)
	case in >= 0:
		return strconv.Itoa(in)
	}
	return ""
}

// takeTransition counts one take of a selected transition and returns where the
// walk goes: its destination, or, when its max_takes is used up, the route it
// declares, else what onCap rules. limit is LimitTransition when the walk did
// not go where the transition leads. An error ends the walk.
func takeTransition(ctx context.Context, d teamgraph.Definition, t teamgraph.Transition, task *Task,
	onCap func(context.Context, *ErrIterationCap) (CapDecision, error)) (next, limit string, err error) {
	if t.MaxTakes == 0 {
		return t.To, "", nil
	}
	key := TransitionKey{From: t.From, On: t.On}
	if task.Takes[key] < t.MaxTakes {
		task.Takes[key]++
		return t.To, "", nil
	}
	if t.OnExhausted != "" {
		return t.OnExhausted, LimitTransition, nil
	}
	capErr := &ErrIterationCap{State: t.From, Count: task.Takes[key] + 1, Max: t.MaxTakes, On: t.On, To: t.To}
	if onCap == nil {
		return "", LimitTransition, capErr
	}
	dec, err := onCap(ctx, capErr)
	if err != nil {
		return "", LimitTransition, err
	}
	switch dec.Action {
	case CapContinue:
		// Taken once more; the count stays at the limit, so the next one asks.
		return t.To, "", nil
	case CapReroute:
		if err := refuseInputReentry(d, t.From, dec.Reroute); err != nil {
			return "", LimitTransition, err
		}
		return dec.Reroute, LimitTransition, nil
	}
	return "", LimitTransition, capErr
}
