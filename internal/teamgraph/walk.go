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

// StatusOnBoard is the chunk status that stands for the state on a board.
func (s State) StatusOnBoard() string {
	if s.BoardStatus != "" {
		return s.BoardStatus
	}
	return s.ID
}

// StateOnBoard returns the state a walk resumes at from a board chunk's status:
// the first state, in the definition's order, that the status stands for. Where
// states share a status that is the earliest of them, so work is done again
// rather than skipped. A status that stands for none is then read as a state
// id, which is what a walk wrote before the state was given a board_status.
func StateOnBoard(d Definition, status string) (State, bool) {
	if status == "" {
		return State{}, false
	}
	for _, s := range d.States {
		if s.StatusOnBoard() == status {
			return s, true
		}
	}
	return StateByID(d, status)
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
