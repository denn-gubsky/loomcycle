package config

import (
	"fmt"
	"reflect"

	"gopkg.in/yaml.v3"
)

// suggestions.go — the per-agent `suggestions:` block (RFC IS §4.1).

// The bounds and default of Suggestions.MaxWords.
const (
	SuggestionsMaxWordsMin     = 2
	SuggestionsMaxWordsMax     = 30
	SuggestionsMaxWordsDefault = 12
)

// Suggestions is an agent's `suggestions:` block: whether a parked interactive
// run predicts the operator's next message and offers it in the chat input.
// Each prediction is one extra model call, so it is off unless the block turns
// it on. Like prompt_cache it changes what a run costs and shows, never what
// the model answers, so it is not content-identifying.
//
// A run may carry its own block too (RFC IS Q2): it may turn suggestions off,
// and on only for an agent that has the block, so a caller cannot add paid
// calls to an agent whose owner did not choose them.
type Suggestions struct {
	// Enabled turns suggestions on. A pointer so a run's block that sets only
	// max_words does not turn them off: nil is unset, which is off.
	Enabled *bool `json:"enabled,omitempty" yaml:"enabled,omitempty"`
	// MaxWords is the longest suggestion kept, in words: 2..30, 0 = 12.
	MaxWords int `json:"max_words,omitempty" yaml:"max_words,omitempty"`
}

// IsZero reports whether nothing is set.
func (s *Suggestions) IsZero() bool {
	return s == nil || (s.Enabled == nil && s.MaxWords == 0)
}

// Clone copies the block.
func (s *Suggestions) Clone() *Suggestions {
	if s == nil {
		return nil
	}
	out := *s
	if s.Enabled != nil {
		on := *s.Enabled
		out.Enabled = &on
	}
	return &out
}

// On reports whether the block turns suggestions on.
func (s *Suggestions) On() bool {
	return s != nil && s.Enabled != nil && *s.Enabled
}

// Words is MaxWords with its default applied.
func (s *Suggestions) Words() int {
	if s == nil || s.MaxWords == 0 {
		return SuggestionsMaxWordsDefault
	}
	return s.MaxWords
}

// MergeSuggestions overlays over onto base per field: a set field in over
// wins, an unset one keeps base. nil when both are empty; never aliases.
func MergeSuggestions(base, over *Suggestions) *Suggestions {
	if base.IsZero() && over.IsZero() {
		return nil
	}
	out := base.Clone()
	if out == nil {
		out = &Suggestions{}
	}
	if over == nil {
		return out
	}
	if over.Enabled != nil {
		on := *over.Enabled
		out.Enabled = &on
	}
	if over.MaxWords != 0 {
		out.MaxWords = over.MaxWords
	}
	return out
}

// Validate checks the block's own values.
func (s *Suggestions) Validate() error {
	if s == nil || s.MaxWords == 0 {
		return nil
	}
	if s.MaxWords < SuggestionsMaxWordsMin || s.MaxWords > SuggestionsMaxWordsMax {
		return fmt.Errorf("suggestions.max_words must be %d..%d, got %d",
			SuggestionsMaxWordsMin, SuggestionsMaxWordsMax, s.MaxWords)
	}
	return nil
}

// UnmarshalYAML refuses a key the block does not have, so a misspelt one is
// an error, not a silent no-op.
func (s *Suggestions) UnmarshalYAML(n *yaml.Node) error {
	if err := strictKeys(n, "suggestions", nil, reflect.TypeOf(*s)); err != nil {
		return err
	}
	type plain Suggestions
	return n.Decode((*plain)(s))
}
