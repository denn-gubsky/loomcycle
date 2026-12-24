package teamgraph

import "fmt"

// validateLimits checks the loop limits: a state's own max_iterations, a
// transition's max_takes, and where either goes when it is used up.
func validateLimits(out *issues, d Definition, states map[string]State, badID map[int]bool) {
	for i, s := range d.States {
		p := statePath(i)
		add := func(field, format string, args ...any) {
			out.add(&Issue{Path: p + "." + field, State: s.ID,
				Msg: fmt.Sprintf("team definition: state %q ", s.ID) + fmt.Sprintf(format, args...)})
		}
		if s.MaxIterations < 0 || s.MaxIterations > MaxAllowedIterations {
			add("max_iterations", "max_iterations %d is outside 0 to %d (0 = the team's)", s.MaxIterations, MaxAllowedIterations)
		}
		if s.Handler.Kind == HandlerTerminal && (s.MaxIterations != 0 || s.OnExhausted != "") {
			add("handler.kind", "is terminal: a walk ends there, so max_iterations and on_exhausted have nothing to limit")
			continue
		}
		if s.OnExhausted == "" || badID[i] {
			continue
		}
		if s.OnExhausted == s.ID {
			add("on_exhausted", "names itself in on_exhausted: the state it leaves is the one that is used up")
			continue
		}
		if why := badRoute(states, s.OnExhausted); why != "" {
			add("on_exhausted", "on_exhausted %q %s", s.OnExhausted, why)
		}
	}
	for i, t := range d.Transitions {
		tp := fmt.Sprintf("transitions[%d]", i)
		if t.MaxTakes < 0 || t.MaxTakes > MaxAllowedIterations {
			out.top(tp+".max_takes", "team definition: transition[%d] max_takes %d is outside 0 to %d (0 = no limit)", i, t.MaxTakes, MaxAllowedIterations)
		}
		if t.OnExhausted == "" {
			continue
		}
		if t.MaxTakes == 0 {
			out.top(tp+".on_exhausted", "team definition: transition[%d] sets on_exhausted without max_takes, so it is never used up", i)
		}
		if t.OnExhausted == t.To {
			out.top(tp+".on_exhausted", "team definition: transition[%d] on_exhausted %q is where the transition already goes, so max_takes would limit nothing", i, t.OnExhausted)
			continue
		}
		if why := badRoute(states, t.OnExhausted); why != "" {
			out.top(tp+".on_exhausted", "team definition: transition[%d] on_exhausted %q %s", i, t.OnExhausted, why)
		}
	}
}

// badRoute says why a used-up limit cannot lead to a state; "" when it can.
func badRoute(states map[string]State, id string) string {
	to, ok := states[id]
	switch {
	case !ok:
		return "does not resolve to a state"
	case IsInputStarter(to):
		return "is a starter that reads the walk's input, which cannot be entered again"
	}
	return ""
}
