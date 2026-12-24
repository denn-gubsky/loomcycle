package teamgraph

// Pure graph-walk helpers shared by the runtime orchestrator (internal/teamrun).
// They read the Definition; they never execute a handler — that's the runner's
// job. Kept here (stdlib-only) so the orchestrator depends only on the model.

// StateByID returns the state with the given id.
func StateByID(d Definition, id string) (State, bool) {
	for _, s := range d.States {
		if s.ID == id {
			return s, true
		}
	}
	return State{}, false
}

// TransitionOn is the outbound transition from `from` whose `on` label equals
// `on` (e.g. "success", "pushback:code-fix"). Validate guarantees a state's
// outbound labels are unique, so at most one transition matches.
func TransitionOn(d Definition, from, on string) (Transition, bool) {
	for _, t := range d.Transitions {
		if t.From == from && t.On == on {
			return t, true
		}
	}
	return Transition{}, false
}

// EffectiveMaxIterations is a state's cycle cap: its own, else the
// definition's, else DefaultMaxIterations. Validate rejects negatives.
func EffectiveMaxIterations(d Definition, st State) int {
	switch {
	case st.MaxIterations > 0:
		return st.MaxIterations
	case d.MaxIterations > 0:
		return d.MaxIterations
	}
	return DefaultMaxIterations
}
