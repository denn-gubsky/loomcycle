package connector

import (
	"fmt"
	"slices"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// InterruptAction is a typed answer to a team walk's pause (the interrupt's
// walk_pause), in place of a text one. The zero value is none.
type InterruptAction struct {
	Action string `json:"action,omitempty"` // one of walk_pause.answers
	Count  int    `json:"count,omitempty"`  // release: how many pending runs, from 1
	State  string `json:"state,omitempty"`  // reroute: one of walk_pause.reroute_to
}

// AnswerForInterrupt is the text to resolve row with: answer as given, or the
// typed action spelled the way the walk reads it.
//
// A typed answer that is incomplete or not offered is refused, and the walk
// stays paused. A text one keeps its rule, that anything unrecognised aborts,
// except a release where the pause offers none.
// A refusal wraps ErrInterruptInvalidAnswer, as CheckInterruptAnswer's does.
func AnswerForInterrupt(row store.InterruptRow, answer string, act InterruptAction) (string, error) {
	refuse := func(format string, a ...any) (string, error) {
		return "", WithMessage(ErrInterruptInvalidAnswer, fmt.Sprintf(format, a...))
	}
	p := row.WalkPause
	if act == (InterruptAction{}) {
		// Not left to the rule that anything unrecognised aborts: a person who
		// asked for part of the work did not ask for the walk to end.
		if p != nil && p.Type == store.WalkPauseBreakpoint && !slices.Contains(p.Answers, store.WalkAnswerRelease) &&
			strings.HasPrefix(strings.ToLower(strings.TrimSpace(answer)), "release") {
			return refuse("this state's runs start together, so release is not an answer; reply one of: %s", strings.Join(p.Answers, ", "))
		}
		return answer, nil
	}
	switch {
	case answer != "":
		return refuse("send answer or action, not both")
	case act.Action == "":
		return refuse("count and state belong to an action; send action too")
	case p == nil:
		return refuse("action answers a team walk's pause, and this question is not one; send answer")
	case !slices.Contains(p.Answers, act.Action):
		return refuse("action %q is not one of the answers this pause takes: %s", act.Action, strings.Join(p.Answers, ", "))
	case act.Count != 0 && act.Action != store.WalkAnswerRelease:
		return refuse("count applies to release only")
	case act.State != "" && act.Action != store.WalkAnswerReroute:
		return refuse("state applies to reroute only")
	}
	switch act.Action {
	case store.WalkAnswerRelease:
		if act.Count < 1 || act.Count > p.Pending {
			return refuse("release needs a count from 1 to %d, the runs still pending", p.Pending)
		}
		return fmt.Sprintf("release:%d", act.Count), nil
	case store.WalkAnswerReroute:
		if !slices.Contains(p.RerouteTo, act.State) {
			return refuse("reroute needs a state, one of: %s", strings.Join(p.RerouteTo, ", "))
		}
		return "reroute:" + act.State, nil
	}
	return act.Action, nil
}
