package store

import (
	"encoding/json"
	"fmt"
)

// WalkPause types.
const (
	WalkPauseBreakpoint    = "breakpoint"     // stopped before a state dispatches
	WalkPauseIterationCap  = "iteration_cap"  // a state ran out of iterations
	WalkPauseTransitionCap = "transition_cap" // a transition ran out of takes
)

// Answers a walk pause offers (WalkPause.Answers).
const (
	WalkAnswerContinue = "continue"
	WalkAnswerRelease  = "release"
	WalkAnswerReroute  = "reroute"
	WalkAnswerAbort    = "abort"
)

// WalkPause is what a team walk's question is about, as data: the question's
// text says the same to a person. Only the runtime sets it, on questions a walk
// asks; an agent's ask cannot carry one.
type WalkPause struct {
	Type  string `json:"type"`
	Team  string `json:"team"`
	State string `json:"state"`
	// StateVisit is the walk's ordinal of this visit to the state, the one the
	// visit's runs carry. 0 for an iteration cap: the refused entry is no visit.
	StateVisit int `json:"state_visit,omitempty"`

	// A breakpoint: the wave being held, and what each pending run will be
	// asked. No WaveID before an agent or a parallel state, whose members start
	// together: WaveSize and Pending then both count those.
	WaveID   string            `json:"wave_id,omitempty"`
	WaveSize int               `json:"wave_size,omitempty"`
	Pending  int               `json:"pending,omitempty"`
	Prompts  []WalkPausePrompt `json:"prompts,omitempty"`

	// An iteration cap: how often the state was entered, its limit, and the
	// states a reroute may name.
	Count         int      `json:"count,omitempty"`
	MaxIterations int      `json:"max_iterations,omitempty"`
	RerouteTo     []string `json:"reroute_to,omitempty"`

	// A transition cap: Transition is the used-up transition's label, out of
	// State and into To. Count is the take that was refused, and RerouteTo is
	// as above.
	Transition string `json:"transition,omitempty"`
	To         string `json:"to,omitempty"`
	MaxTakes   int    `json:"max_takes,omitempty"`

	// Answers are the actions a typed answer may name.
	Answers []string `json:"answers"`
}

// WalkPausePrompt is one pending run of a paused wave. Message is untrusted
// text (a channel message, another agent's answer): show it as plain text.
type WalkPausePrompt struct {
	Index     int    `json:"index"` // its place in the wave
	Agent     string `json:"agent"`
	Message   string `json:"message,omitempty"`
	Truncated bool   `json:"truncated,omitempty"` // Message was cut, or left out
}

// WithoutPrompts is a copy for an announcement: who reads it fetches the
// interrupt for the text.
func (p *WalkPause) WithoutPrompts() *WalkPause {
	if p == nil {
		return nil
	}
	c := *p
	c.Prompts = nil
	return &c
}

// WalkPauseJSON is WalkPause as both stores keep it: a JSON object, or "" (a
// NULL column) for a question no walk asked.
func (r InterruptRow) WalkPauseJSON() (string, error) {
	if r.WalkPause == nil {
		return "", nil
	}
	b, err := json.Marshal(r.WalkPause)
	if err != nil {
		return "", fmt.Errorf("interrupt %s: walk_pause: %w", r.InterruptID, err)
	}
	return string(b), nil
}

// SetWalkPauseJSON reads WalkPause back from its column; empty is none.
func (r *InterruptRow) SetWalkPauseJSON(s string) error {
	if s == "" {
		return nil
	}
	if err := json.Unmarshal([]byte(s), &r.WalkPause); err != nil {
		return fmt.Errorf("interrupt %s: walk_pause: %w", r.InterruptID, err)
	}
	return nil
}
