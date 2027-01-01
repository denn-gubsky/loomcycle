package teamrun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// Debug breakpoints on a Starter (RFC CY, Decision 4 amended), and the pause
// before an agent or a parallel state, which is the same question asked once for
// the whole state (pauseBeforeState).
//
// WHY THE BREAKPOINT IS HERE AND NOT ON THE CHANNEL. A breakpoint decides when
// work starts, and a node kind is the thing that runs — so it belongs on the
// dispatcher. Two consequences fall out that a channel-level gate could not
// give: a paused Starter needs no storage mechanism at all (the messages simply
// stay on the channel, unread, which is what a cursor is for), and it pauses
// ONE dispatcher rather than stalling a wire for every reader in the tenant.
//
// It is also the only place the interesting data exists. The composed prompt
// for each agent never touches a channel, so no amount of channel inspection
// would ever show what an agent was actually asked — which is the first thing
// anyone wants when a fan-out misbehaves.

// BreakpointPhase is where in a wave the walk paused.
type BreakpointPhase string

// RemovedAfterCollection is the phase a wave used to pause at once its results
// were in, before any reached the sink. It was removed (RFC DJ): holding a
// wave's RESULTS is what a per-run review hold does better — a held run can be
// sent back with feedback and revise, where a paused wave could only publish or
// withhold, and the Starter no longer holds agent outputs at all. Arming it is
// refused with a reason that names the replacement.
const RemovedAfterCollection = "after_collection"

const (
	// BeforeDispatch — the source has been read, binds applied and every prompt
	// composed, and NOTHING has been spawned. Step into.
	BeforeDispatch BreakpointPhase = "before_dispatch"
	// Review — not a pause of the walk. A state armed here holds each of its
	// member runs for an operator's verdict when the run finishes its answer
	// (the run's own review hold), so a person can approve it, send it back
	// with feedback, or reject it before it reaches the sink.
	Review BreakpointPhase = "review"
)

// PromptPreview is one pending run, as the operator sees it at BeforeDispatch:
// the agent that will run and the exact text it will receive.
//
// System and Input are the node's RAW templates — placeholders and ${...}
// included — because that is what the definition says, and resolving them here
// would mean resolving them twice. Message is the payload that will fill the
// data slot, which is the part an operator is usually looking for.
type PromptPreview struct {
	Index   int
	Agent   string
	System  string
	Input   string
	Message string
}

// Breakpoint is what the walk hands the operator when it pauses.
type Breakpoint struct {
	State string
	// StateVisit is the walk's ordinal of this visit (Task.StateVisit).
	StateVisit int
	Phase      BreakpointPhase
	Wave       string
	// WaveSize is the whole wave's width, which stays fixed while a staged
	// release works through it — so "3 of 8" means the same thing at every
	// pause.
	WaveSize int
	// Pending is how many of the wave are still waiting to dispatch.
	Pending int
	// Whole is set at an agent or a parallel state: its members are one unit of
	// work, dispatched together or not at all, so there is no wave and
	// BreakRelease is no answer.
	Whole bool
	// Prompts are the pending runs, in wave order.
	Prompts []PromptPreview
}

// BreakAction is what the operator decided.
type BreakAction int

const (
	// BreakAbort terminates the walk. The zero value, so a nil or incomplete
	// decision fails safe rather than releasing a wave nobody approved.
	BreakAbort BreakAction = iota
	// BreakContinue releases everything still pending at this pause.
	BreakContinue
	// BreakRelease releases N and pauses again with the rest.
	BreakRelease
)

// BreakDecision is the operator's answer.
type BreakDecision struct {
	Action BreakAction
	// N applies to BreakRelease. Below 1 is treated as 1 — "release some" with
	// no number is a step, not a no-op that would park forever.
	N int
}

// BreakpointFunc is asked at each pause. An error aborts the walk: a debugger
// whose operator cannot be reached must not silently release the wave.
type BreakpointFunc func(ctx context.Context, bp Breakpoint) (BreakDecision, error)

// BreakpointSource is what the walk asks whether a state is armed. It is
// CONSULTED AT EVERY PAUSE POINT, never captured at dispatch — that is the
// whole interface.
//
// Breakpoints began as an argument fixed when the run started, which serves the
// case where you already know the workflow is broken. It does not serve the
// common one: you start a run expecting it to work, watch a wave go wrong, and
// want to stop before the next one. There is nothing to pass at that moment, so
// "is this armed" has to be a question the walk keeps asking rather than an
// answer it wrote down.
//
// An implementation may therefore change its answers concurrently with the
// walk, and must be safe for concurrent use.
type BreakpointSource interface {
	Armed(state string, phase BreakpointPhase) bool
}

// ReviewDeadlineSource is a BreakpointSource that also carries the walk's
// review deadline, which can change while the walk runs. It is asked when each
// member's hold begins, never during one: a hold keeps the deadline it
// announced. 0 is no deadline.
type ReviewDeadlineSource interface {
	BreakpointSource
	ReviewTTL() time.Duration
}

// ChangingBreakpointSource is a BreakpointSource that says when its armed set
// was replaced. With one, disarming a state's pause releases a walk already
// parked there; without one, the walk notices only at its next pause point.
type ChangingBreakpointSource interface {
	BreakpointSource
	// Changed returns a channel closed at the next change of the armed set.
	Changed() <-chan struct{}
}

// ErrDisarmed is the cause a pause's ctx is cancelled with when the pause is
// disarmed while the walk is parked at it. A BreakpointFunc whose ask ended for
// this reason answers BreakContinue: turning the pause off means "let it run",
// where any other end of an unanswered ask aborts the walk.
var ErrDisarmed = errors.New("the breakpoint was disarmed")

// StaticBreakpoints is a fixed armed set — the dispatch-time argument, and the
// behaviour of a walk nobody is watching live.
type StaticBreakpoints map[string]map[BreakpointPhase]bool

// Armed implements BreakpointSource.
func (s StaticBreakpoints) Armed(state string, phase BreakpointPhase) bool {
	return s[state][phase]
}

// NewStaticBreakpoints builds a fixed source from breakpoint specs, refusing
// the whole list if any entry is malformed.
func NewStaticBreakpoints(specs []string) (StaticBreakpoints, error) {
	if err := ValidateBreakpoints(specs); err != nil {
		return nil, err
	}
	out := StaticBreakpoints{}
	for _, spec := range specs {
		id, phase, _ := ParseBreakpoint(spec)
		if out[id] == nil {
			out[id] = map[BreakpointPhase]bool{}
		}
		if phase == "" {
			out[id][BeforeDispatch] = true
			continue
		}
		out[id][phase] = true
	}
	return out, nil
}

// stage walks a shrinking set of pending items in operator-sized steps.
//
// It is the loop behind the before_dispatch pause: "release one, look, release
// three, look, release the rest".
//
// pending is RE-READ each round rather than tracked as a range, so act only has
// to retire what it released; the loop asks again about whatever is left.
func stage(ctx context.Context, pending func() []int, ask func([]int) (BreakDecision, error), act func([]int) error) error {
	for last := -1; ; {
		p := pending()
		if len(p) == 0 {
			return nil
		}
		// act must shrink the pending set; if it ever does not, this would spin
		// forever asking a human the same question. Fail loudly instead — a
		// wedged walk is far harder to diagnose than an error naming the bug.
		if last >= 0 && len(p) >= last {
			return fmt.Errorf("breakpoint staging made no progress at %d pending — releasing did not retire anything", len(p))
		}
		last = len(p)

		dec, err := ask(p)
		if err != nil {
			return err
		}
		var release []int
		switch dec.Action {
		case BreakContinue:
			release = p
		case BreakRelease:
			n := dec.N
			if n < 1 {
				// "release some" with no number is a step, not a no-op that
				// would park forever.
				n = 1
			}
			if n > len(p) {
				n = len(p)
			}
			release = p[:n]
		default:
			return fmt.Errorf("aborted at the breakpoint")
		}
		if err := act(release); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
}

// ParseBreakpoint splits one breakpoint argument into a state id and the phase
// it arms:
//
//	"wave"                  the before_dispatch pause of state `wave`
//	"wave:before_dispatch"  the same, spelled out
//	"wave:review"           hold the state's member runs for review
//
// The bare form is the pause; review is named explicitly because it is not a
// debugging mode but a decision about each member's answer.
//
// It reports ok=false for an empty id or an unknown phase, so a typo is REFUSED
// at the run boundary rather than arming nothing and leaving the operator
// watching a walk that never pauses.
func ParseBreakpoint(s string) (id string, phase BreakpointPhase, ok bool) {
	id = s
	if i := strings.LastIndex(s, ":"); i >= 0 {
		id, phase = s[:i], BreakpointPhase(s[i+1:])
		if phase != BeforeDispatch && phase != Review {
			return "", "", false
		}
	}
	if strings.TrimSpace(id) == "" {
		return "", "", false
	}
	return id, phase, true
}

// ValidateBreakpoints reports the first argument that does not parse, for the
// run boundary to refuse.
func ValidateBreakpoints(bps []string) error {
	for _, b := range bps {
		if _, _, ok := ParseBreakpoint(b); !ok {
			if state, ok := strings.CutSuffix(b, ":"+RemovedAfterCollection); ok {
				return fmt.Errorf("breakpoint %q: the after_collection pause was removed — to hold a wave's results "+
					"before they reach the sink, arm \"%s:%s\" instead: each member run is held for a verdict, and can "+
					"be approved, sent back with feedback, or rejected", b, state, Review)
			}
			return fmt.Errorf("breakpoint %q: expected \"<state>\" or \"<state>:%s\"|\"<state>:%s\"",
				b, BeforeDispatch, Review)
		}
	}
	return nil
}

// CheckBreakpointTargets reports the first spec whose state is not in def, or is
// not a kind that phase can arm. specs must already parse (ValidateBreakpoints).
//
// A breakpoint on a state that does not exist — or on one that dispatches
// nothing — would arm nothing, and the operator would sit watching a walk that
// runs to completion without ever pausing. It is shared by the run boundary and
// the live re-arm, so a typo is refused the same way whichever door it came in.
//
// A pause and a review reach the same states: those whose members do work the
// walk hands on — a starter, an agent, a parallel fan-out. Not a consolidator: its answer is the walk's own verdict on that work, the thing a
// review of the work would be second-guessing.
func CheckBreakpointTargets(def teamgraph.Definition, team string, specs []string) error {
	for _, bp := range specs {
		id, phase, _ := ParseBreakpoint(bp)
		st, known := teamgraph.StateByID(def, id)
		if !known {
			return fmt.Errorf("breakpoint %q: team %q has no state %q", bp, team, id)
		}
		if phase == Review {
			switch st.Handler.Kind {
			case teamgraph.HandlerStarter, teamgraph.HandlerAgent, teamgraph.HandlerParallel:
				continue
			case teamgraph.HandlerConsolidator:
				return fmt.Errorf("breakpoint %q: state %q is a consolidator, and its answer is the walk's verdict on "+
					"the work before it, not work to review — arm review on the states it judges instead", bp, id)
			}
			return fmt.Errorf("breakpoint %q: state %q is a %q, which runs no member to hold for review",
				bp, id, st.Handler.Kind)
		}
		switch st.Handler.Kind {
		case teamgraph.HandlerStarter, teamgraph.HandlerAgent, teamgraph.HandlerParallel:
			continue
		case teamgraph.HandlerConsolidator:
			return fmt.Errorf("breakpoint %q: state %q is a consolidator, which judges the work before it and starts none — "+
				"pause a state that does the work instead", bp, id)
		}
		return fmt.Errorf("breakpoint %q: state %q is a %q, which dispatches no member to pause before",
			bp, id, st.Handler.Kind)
	}
	return nil
}

// armed asks the SOURCE, every time — never a value captured when the walk
// started. That is what lets an operator arm a state while the walk is running.
//
// A walk with no breakpoints answers false on the first term and never reaches
// the source, so it takes the same path it took before any of this existed.
func (r *agentRunner) armed(st teamgraph.State, phase BreakpointPhase) bool {
	return r.onBreak != nil && r.breakAt != nil && r.breakAt.Armed(st.ID, phase)
}

// pauseAt asks the operator about bp, and stops asking when the state's pause is
// disarmed meanwhile: the ask's ctx is then cancelled with ErrDisarmed.
//
// The answer stays the BreakpointFunc's to give, so a person's abort that lands
// as the pause is disarmed still aborts.
func (r *agentRunner) pauseAt(ctx context.Context, st teamgraph.State, bp Breakpoint) (BreakDecision, error) {
	src, ok := r.breakAt.(ChangingBreakpointSource)
	if !ok {
		return r.onBreak(ctx, bp)
	}
	askCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	safego.Go(askCtx, "teamrun.breakpoint_disarm", func() {
		for {
			changed := src.Changed()
			if !src.Armed(st.ID, bp.Phase) {
				cancel(ErrDisarmed)
				return
			}
			select {
			case <-changed:
			case <-askCtx.Done():
				return
			}
		}
	})
	return r.onBreak(askCtx, bp)
}

// pauseBeforeState stops the walk before an agent or a parallel state starts
// its members, when its before_dispatch is armed. It is called before the
// state's timeout_ms starts, so the time a person takes is not the state's.
func (r *agentRunner) pauseBeforeState(ctx context.Context, st teamgraph.State, task *Task) error {
	agents := st.Handler.Agents
	switch st.Handler.Kind {
	case teamgraph.HandlerAgent:
		agents = []string{st.Handler.Agent}
	case teamgraph.HandlerParallel:
	default:
		return nil
	}
	if !r.armed(st, BeforeDispatch) {
		return nil
	}
	env := r.envFor(st, task)
	p := r.nodePrompt(st.Handler, task.Input, env)
	// What the members will be asked. Expanded before the hand-off is put in, as
	// their prompt is, so nothing in the hand-off is expanded.
	msg, _ := Expand(p.Input, env)
	msg = strings.ReplaceAll(msg, ThreadedOutputSlot, task.Input)
	if p.Untrusted != "" {
		// Shown where the member gets it: after the prompt, named as what it is.
		msg = strings.TrimLeft(msg+"\n\n[untrusted input]\n"+p.Untrusted, "\n")
	}
	bp := Breakpoint{State: st.ID, StateVisit: task.StateVisit, Phase: BeforeDispatch, Whole: true,
		WaveSize: len(agents), Pending: len(agents)}
	for i, a := range agents {
		bp.Prompts = append(bp.Prompts, PromptPreview{Index: i, Agent: a, System: p.System, Input: p.Input, Message: msg})
	}
	dec, err := r.pauseAt(ctx, st, bp)
	switch {
	case err != nil:
		return err
	case ctx.Err() != nil:
		return ctx.Err()
	case dec.Action == BreakContinue:
		return nil
	case dec.Action == BreakRelease:
		return fmt.Errorf("state %q: aborted at the breakpoint: its members start together, so it cannot release some of them", st.ID)
	}
	return fmt.Errorf("aborted at the breakpoint")
}

// reviewArmed reports whether st's member runs are held for review. Asked live,
// like armed: at a member's finish (through its run's review arming) and when
// a wave or a parallel fan-out decides whether to short-circuit.
func (r *agentRunner) reviewArmed(st teamgraph.State) bool {
	return r.reviewAt != nil && r.reviewAt.Armed(st.ID, Review)
}

// withMemberReview attaches st's review arming and the walk's review deadline
// to the ctx a member run is spawned from. The arming is read live, when the
// member finishes an answer, so a state armed part-way through its work holds
// the members that have not finished yet. A walk with no review source hands
// its members nothing, the path a walk took before review existed.
func (r *agentRunner) withMemberReview(ctx context.Context, st teamgraph.State) context.Context {
	if r.reviewAt == nil {
		return ctx
	}
	ctx = WithReviewArming(ctx, func(context.Context) bool { return r.reviewArmed(st) })
	return WithReviewTTL(ctx, r.reviewTTL)
}

// withoutReview takes any review arming and deadline off the ctx a consolidator
// is spawned from. Its answer is the verdict on its state's work, not work to
// review, so it is never held — even in a walk nested inside a member, whose
// ctx carries the enclosing walk's arming.
func withoutReview(ctx context.Context) context.Context {
	return WithReviewTTL(WithReviewArming(ctx, nil), nil)
}

// previewPrompts renders the pending runs for the BeforeDispatch pause, in wave
// order. It takes the indices rather than a range because the pending set is
// not always a suffix.
func previewPrompts(h teamgraph.Handler, msgs []ChannelMessage, agentFor func(int) string, idx []int) []PromptPreview {
	out := make([]PromptPreview, 0, len(idx))
	for _, i := range idx {
		p := PromptPreview{Index: i, Agent: agentFor(i)}
		if h.Prompt != nil {
			p.System, p.Input = h.Prompt.System, h.Prompt.Input
		}
		slots := waveSlots(h, msgs, i)
		if m, ok := slots[StarterMessageSlot]; ok {
			p.Message = m
		} else {
			p.Message = slots[StarterMessagesSlot]
		}
		out = append(out, p)
	}
	return out
}
