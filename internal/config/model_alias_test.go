package config

import (
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestTierCandidate_UnmarshalYAML_BareStringIsModel locks the bare-string
// authoring form: `- local-qwen` parses to {Provider:"", Model:"local-qwen"}
// (the alias supplies the provider downstream via ExpandModelAlias), while the
// mapping form still works. Fail-before: without the custom UnmarshalYAML, a
// bare scalar fails with "cannot unmarshal !!str into config.TierCandidate".
func TestTierCandidate_UnmarshalYAML_BareStringIsModel(t *testing.T) {
	var doc struct {
		Tiers map[string][]TierCandidate `yaml:"tiers"`
	}
	src := "tiers:\n" +
		"  middle:\n" +
		"    - local-qwen\n" +
		"    - { provider: deepseek, model: deepseek-v4-pro }\n"
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	want := []TierCandidate{{Model: "local-qwen"}, {Provider: "deepseek", Model: "deepseek-v4-pro"}}
	if got := doc.Tiers["middle"]; !reflect.DeepEqual(got, want) {
		t.Errorf("candidates = %+v, want %+v", got, want)
	}
}

// A bare alias (no provider, the model a defined models: alias) passes: the
// alias supplies the provider at resolve time. Without that carve-out an
// all-aliases tier list does not load.
func TestValidateTierCandidate_AliasAware(t *testing.T) {
	models := map[string]ModelRef{"local-qwen": {Provider: "ollama-local", Model: "qwen3.6:max"}}
	for _, c := range []struct {
		cand TierCandidate
		want string // "" = accepted
	}{
		{TierCandidate{Model: "local-qwen"}, ""},
		{TierCandidate{Provider: "deepseek", Model: "deepseek-v4-pro"}, ""},
		{TierCandidate{Model: "not-an-alias"}, `empty provider and "not-an-alias" is not a model alias`},
		{TierCandidate{Provider: "bogus", Model: "x"}, `unknown provider "bogus"`},
		{TierCandidate{Provider: "deepseek"}, "model is required"},
	} {
		checkRefusal(t, validateTierCandidate(c.cand, models, validProviderIDs), c.want)
	}
}

// The single source of truth for alias expansion, shared by the pin path
// (ResolveAgentDefModel) and the tier path. The regression it guards is the
// tier path NOT honouring aliases, which gave a 503 "no provider available for
// requested tier".
func TestExpandModelAlias_FillsOnlyWhatTheReferenceLeavesOut(t *testing.T) {
	models := map[string]ModelRef{"local-gemma": {Provider: "ollama-local", Model: "gemma4:max"}}
	for _, c := range []struct {
		name            string
		models          map[string]ModelRef
		provider, model string
		wantP, wantM    string
	}{
		{"an alias gives its model and provider", models, "", "local-gemma", "ollama-local", "gemma4:max"},
		{"an explicit provider wins over the alias's", models, "openai", "local-gemma", "openai", "gemma4:max"},
		{"a name that is no alias is literal", models, "anthropic", "claude-sonnet-4-6", "anthropic", "claude-sonnet-4-6"},
		{"no models: map", nil, "ollama-local", "local-gemma", "ollama-local", "local-gemma"},
	} {
		if p, m, pattern := ExpandModelAlias(c.models, c.provider, c.model); p != c.wantP || m != c.wantM || pattern != "" {
			t.Errorf("%s: got (%q, %q, %q), want (%q, %q, \"\")", c.name, p, m, pattern, c.wantP, c.wantM)
		}
	}
}

// RFC BG: a models: entry sets EXACTLY one of model / model_pattern; a pattern
// alias needs an explicit provider (a pattern is scoped to one catalog) and a
// legal path.Match glob. A concrete alias needs neither: an empty provider is
// left to the candidate that names it.
func TestValidate_ModelPatternAliases(t *testing.T) {
	for _, c := range []struct {
		name string
		ref  ModelRef
		want string // "" = accepted
	}{
		{"a pattern with its provider", ModelRef{Provider: "anthropic", ModelPattern: "claude-haiku-*"}, ""},
		{"a concrete model", ModelRef{Provider: "anthropic", Model: "claude-sonnet-4-6"}, ""},
		{"a concrete model, no provider", ModelRef{Model: "claude-haiku-4-5"}, ""},
		{"both", ModelRef{Provider: "anthropic", Model: "claude-haiku-4-5", ModelPattern: "claude-haiku-*"}, "exactly one of model or model_pattern"},
		{"neither", ModelRef{Provider: "anthropic"}, "exactly one of model or model_pattern"},
		{"a pattern with no provider", ModelRef{ModelPattern: "claude-haiku-*"}, "model_pattern requires an explicit provider"},
		{"an unterminated character class", ModelRef{Provider: "anthropic", ModelPattern: "claude-[haiku"}, "invalid model_pattern"},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := validate(&Config{
				Defaults:    Defaults{Provider: "anthropic", Model: "x"},
				Concurrency: Concurrency{MaxConcurrentRuns: 1},
				Models:      map[string]ModelRef{"alias": c.ref},
			})
			checkRefusal(t, err, c.want)
		})
	}
}

// A later layer's model replaces an earlier layer's model_pattern on the same
// alias, and the other way round: a preset ships one, the operator writes the
// other. Before the sibling was dropped the merged mapping carried BOTH keys
// and load failed "exactly one of model or model_pattern is required", naming
// neither layer. The other aliases of the map are left alone: removing a key
// from one alias's mapping must not shift or drop another's.
func TestModelAlias_ALaterLayersModelOrPatternWins(t *testing.T) {
	const base = yamlDefaults + `
models:
  local-small:  { provider: ollama-local, model_pattern: "gemma4*" }
  globbed:      { provider: ollama-local, model_pattern: "qwen3.6*" }
  pinned:       { provider: ollama-local, model: "qwen3.6:27b" }
  local-coder:  { provider: ollama-local, model_pattern: "qwen3-coder*" }
`
	cfg, err := LoadLayers(Layer{Name: "base.yaml", Data: []byte(base)}, Layer{Name: "overlay.yaml", Data: []byte(`
models:
  globbed: { provider: ollama-local, model: "qwen3.6:latest" }
  pinned:  { provider: ollama-local, model_pattern: "qwen3.6*" }
`)})
	if err != nil {
		t.Fatalf("a later layer must win, not conflict: %v", err)
	}
	want := map[string]ModelRef{
		"local-small": {Provider: "ollama-local", ModelPattern: "gemma4*"},
		"globbed":     {Provider: "ollama-local", Model: "qwen3.6:latest"},
		"pinned":      {Provider: "ollama-local", ModelPattern: "qwen3.6*"},
		"local-coder": {Provider: "ollama-local", ModelPattern: "qwen3-coder*"},
	}
	if !reflect.DeepEqual(cfg.Models, want) {
		t.Errorf("models = %+v, want %+v", cfg.Models, want)
	}
	// One layer naming both halves is a mistake in one file, not an override.
	refuseOn(t, yamlDefaults, "models:\n  m: { provider: ollama-local, model: qwen3.6:27b, model_pattern: \"qwen3.6*\" }\n", "exactly one of model or model_pattern")
}
