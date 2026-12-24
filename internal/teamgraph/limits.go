package teamgraph

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
)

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

// Limits are loop limits given for one walk, in place of the definition's.
type Limits struct {
	MaxIterations int               `json:"max_iterations,omitempty"`
	States        map[string]int    `json:"states,omitempty"`
	Transitions   []TransitionLimit `json:"transitions,omitempty"`
}

// TransitionLimit is max_takes for one transition, named by where it leaves
// and its label.
type TransitionLimit struct {
	From     string `json:"from"`
	On       string `json:"on"`
	MaxTakes int    `json:"max_takes"`
}

// ParseLimits reads a start's limits. A key it does not know is refused: a
// misspelt one would run the walk under limits its caller thinks it changed.
func ParseLimits(raw json.RawMessage) (*Limits, error) {
	if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var l Limits
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&l); err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	return &l, nil
}

// WithLimits is d with l's numbers in place of its own. Where a used-up limit
// leads stays the definition's. d is not changed.
func WithLimits(d Definition, l *Limits) (Definition, error) {
	if l == nil {
		return d, nil
	}
	inRange := func(what string, n int) error {
		if n < 1 || n > MaxAllowedIterations {
			return fmt.Errorf("limits: %s: %d is outside 1 to %d", what, n, MaxAllowedIterations)
		}
		return nil
	}
	if l.MaxIterations != 0 {
		if err := inRange("max_iterations", l.MaxIterations); err != nil {
			return d, err
		}
		d.MaxIterations = l.MaxIterations
	}
	d.States, d.Transitions = slices.Clone(d.States), slices.Clone(d.Transitions)
	for _, id := range sortedNames(l.States) {
		if err := inRange(fmt.Sprintf("state %q", id), l.States[id]); err != nil {
			return d, err
		}
		i := slices.IndexFunc(d.States, func(s State) bool { return s.ID == id })
		switch {
		case i < 0:
			return d, fmt.Errorf("limits: the team has no state %q", id)
		case d.States[i].Handler.Kind == HandlerTerminal:
			return d, fmt.Errorf("limits: state %q is terminal: a walk ends there", id)
		}
		d.States[i].MaxIterations = l.States[id]
	}
	seen := map[[2]string]bool{}
	for _, t := range l.Transitions {
		what := fmt.Sprintf("transition %q from %q", t.On, t.From)
		if err := inRange(what, t.MaxTakes); err != nil {
			return d, err
		}
		if key := [2]string{t.From, t.On}; seen[key] {
			return d, fmt.Errorf("limits: %s is given twice", what)
		} else {
			seen[key] = true
		}
		i := slices.IndexFunc(d.Transitions, func(x Transition) bool { return x.From == t.From && x.On == t.On })
		if i < 0 {
			return d, fmt.Errorf("limits: the team has no %s", what)
		}
		d.Transitions[i].MaxTakes = t.MaxTakes
	}
	return d, nil
}

func sortedNames(m map[string]int) []string {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}
