package builtin

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
)

// Bounds on the prompts a pause stores: one, and all of them together.
const (
	maxWalkPausePrompt  = 8 << 10
	maxWalkPausePrompts = 256 << 10
)

type walkPauseKey struct{}

// withWalkPause attaches what a walk's question is about, for the ask that
// stores it. It travels on the ctx and not in the tool's input, so an agent's
// own ask cannot claim to be a walk's pause.
func withWalkPause(ctx context.Context, p *store.WalkPause) context.Context {
	return context.WithValue(ctx, walkPauseKey{}, p)
}

func walkPauseFrom(ctx context.Context) *store.WalkPause {
	p, _ := ctx.Value(walkPauseKey{}).(*store.WalkPause)
	return p
}

// breakpointPause is a breakpoint as the data its interrupt carries.
func breakpointPause(team string, bp teamrun.Breakpoint) *store.WalkPause {
	p := &store.WalkPause{
		Type: store.WalkPauseBreakpoint, Team: team, State: bp.State, StateVisit: bp.StateVisit,
		WaveID: bp.Wave, WaveSize: bp.WaveSize, Pending: bp.Pending,
		Answers: []string{store.WalkAnswerContinue, store.WalkAnswerRelease, store.WalkAnswerAbort},
	}
	if bp.Whole {
		p.Answers = []string{store.WalkAnswerContinue, store.WalkAnswerAbort}
	}
	left := maxWalkPausePrompts
	for _, pv := range bp.Prompts {
		msg := cutText(pv.Message, min(maxWalkPausePrompt, left))
		left -= len(msg)
		p.Prompts = append(p.Prompts, store.WalkPausePrompt{Index: pv.Index, Agent: pv.Agent,
			Message: msg, Truncated: len(msg) < len(pv.Message)})
	}
	return p
}

// capPause is a used-up limit, a state's or a transition's, as the data its interrupt carries.
func capPause(team string, def teamgraph.Definition, c *teamrun.ErrIterationCap) *store.WalkPause {
	p := &store.WalkPause{
		Type: store.WalkPauseIterationCap, Team: team, State: c.State, Count: c.Count, MaxIterations: c.Max,
		Answers: []string{store.WalkAnswerContinue, store.WalkAnswerReroute, store.WalkAnswerAbort},
	}
	if c.IsTransition() {
		p.Type, p.MaxIterations = store.WalkPauseTransitionCap, 0
		p.Transition, p.To, p.MaxTakes = c.On, c.To, c.Max
	}
	for _, st := range def.States {
		// A starter that reads the walk's input cannot be entered again.
		if !teamgraph.IsInputStarter(st) {
			p.RerouteTo = append(p.RerouteTo, st.ID)
		}
	}
	return p
}

// cutText is s cut to at most n bytes, never inside a character. Text that is
// not UTF-8 is made so first: JSON would change it on the way.
func cutText(s string, n int) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
