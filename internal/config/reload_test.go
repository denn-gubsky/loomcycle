package config

import (
	"slices"
	"testing"
)

// RFC CK: a reload reports the top-level sections that differ, sorted.
func TestChangedSections_NamesTheSectionsThatDiffer(t *testing.T) {
	cfg := func(baseURL string, priority ...string) *Config {
		return &Config{
			Providers:        map[string]ProviderConfig{"ollama-local": {Driver: "ollama", BaseURL: baseURL}},
			ProviderPriority: priority,
			Tiers:            map[string][]TierCandidate{"low": {{Provider: "ollama-local", Model: "m1"}}},
		}
	}
	before := cfg("http://a:11434", "ollama-local")
	for _, c := range []struct {
		name  string
		after *Config
		want  []string
	}{
		{"nothing", cfg("http://a:11434", "ollama-local"), nil},
		{"one key of one section", cfg("http://b:11434", "ollama-local"), []string{"providers"}},
		{"two sections", cfg("http://b:11434", "ollama-local", "openai"), []string{"provider_priority", "providers"}},
	} {
		got, err := ChangedSections(before, c.after)
		if err != nil || !slices.Equal(got, c.want) {
			t.Errorf("%s: %v (%v), want %v", c.name, got, err, c.want)
		}
	}
}
