package config

import (
	"reflect"
	"strings"
	"testing"
)

func TestSuggestions_LoadsFromYAML(t *testing.T) {
	cfg, err := loadPromptCache(t, `
  chatty:
    suggestions: { enabled: true, max_words: 8 }
  quiet:
    suggestions: { enabled: false }
  plain: {}
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := cfg.Agents["chatty"].Suggestions; !got.On() || got.Words() != 8 {
		t.Errorf("chatty suggestions = %+v, want on with 8 words", got)
	}
	if got := cfg.Agents["quiet"].Suggestions; got == nil || got.On() || got.Words() != SuggestionsMaxWordsDefault {
		t.Errorf("quiet suggestions = %+v, want a block that is off with the default words", got)
	}
	if got := cfg.Agents["plain"].Suggestions; got != nil || got.On() {
		t.Errorf("an agent without the block has suggestions %+v, want nil and off", got)
	}
}

func TestSuggestions_RefusesBadValues(t *testing.T) {
	for _, c := range []struct{ name, block, want string }{
		{"too few words", "{ max_words: 1 }", "suggestions.max_words must be 2..30, got 1"},
		{"too many words", "{ max_words: 31 }", "suggestions.max_words must be 2..30, got 31"},
		{"unknown key", "{ model: x }", `suggestions: unknown key "model"`},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadPromptCache(t, "  a:\n    suggestions: "+c.block+"\n")
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Errorf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestSuggestions_BoundsAreAccepted(t *testing.T) {
	for _, n := range []int{0, SuggestionsMaxWordsMin, SuggestionsMaxWordsMax} {
		if err := (&Suggestions{MaxWords: n}).Validate(); err != nil {
			t.Errorf("max_words %d: %v, want accepted", n, err)
		}
	}
}

func TestMergeSuggestions_PerField(t *testing.T) {
	base := &Suggestions{Enabled: boolPtr(true), MaxWords: 8}
	got := MergeSuggestions(base, &Suggestions{Enabled: boolPtr(false)})
	if want := (&Suggestions{Enabled: boolPtr(false), MaxWords: 8}); !reflect.DeepEqual(got, want) {
		t.Errorf("merged = %+v, want %+v", got, want)
	}
	if got == base || got.Enabled == base.Enabled {
		t.Error("the merge aliases its base")
	}
	// A block that sets only max_words leaves enabled as the base had it.
	if got := MergeSuggestions(base, &Suggestions{MaxWords: 5}); !got.On() || got.Words() != 5 {
		t.Errorf("merged = %+v, want on with 5 words", got)
	}
	if got := MergeSuggestions(nil, &Suggestions{}); got != nil {
		t.Errorf("merging two empty blocks = %+v, want nil", got)
	}
}

func TestMergeAgentDef_CarriesSuggestions(t *testing.T) {
	out := mergeAgentDef(
		AgentDef{Suggestions: &Suggestions{MaxWords: 6}},
		AgentDef{Suggestions: &Suggestions{Enabled: boolPtr(true)}},
	)
	if want := (&Suggestions{Enabled: boolPtr(true), MaxWords: 6}); !reflect.DeepEqual(out.Suggestions, want) {
		t.Errorf("merged = %+v, want %+v", out.Suggestions, want)
	}
}
