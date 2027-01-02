package config

import (
	"reflect"
	"testing"
)

const scalingBaseYAML = `
models:
  local-medium: {provider: ollama-local, model: "qwen3.6:latest"}
agents:
  a:
    provider: anthropic
    model: claude-haiku-4-5
`

func TestTimeoutScaling_DefaultsToMeasureWithTheReferenceMachine(t *testing.T) {
	cfg := mustLoadYAML(t, scalingBaseYAML)
	got := cfg.TimeoutScaling
	want := TimeoutScaling{Mode: "measure", Reference: TimeoutScalingReference{DecodeTPS: 100, PrefillTPS: 2000, TTFTMs: 1000},
		MaxMultiplier: 8, MinSamples: 5, LocalPrior: 4}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("timeout_scaling = %+v, want %+v", got, want)
	}
}

// The block is the only source: the three variables that used to override it
// are not read, and each is reported.
func TestTimeoutScaling_TheYAMLIsTheOnlySource(t *testing.T) {
	cfg := mustLoadYAML(t, scalingBaseYAML+"timeout_scaling: {mode: off, reference: {decode_tps: 50}, max_multiplier: 6}\n")
	if ts := cfg.TimeoutScaling; ts.Mode != "off" || ts.Reference.DecodeTPS != 50 || ts.MaxMultiplier != 6 {
		t.Fatalf("timeout_scaling = %+v, want mode off, decode 50, max 6", ts)
	}

	t.Setenv("LOOMCYCLE_TIMEOUT_SCALING", "off")
	t.Setenv("LOOMCYCLE_TIMEOUT_SCALING_REFERENCE_TPS", "50")
	t.Setenv("LOOMCYCLE_TIMEOUT_SCALING_MAX_MULTIPLIER", "3")
	// The yaml names each key, so the variables are only reported.
	cfg = mustLoadYAML(t, scalingBaseYAML+"timeout_scaling: {mode: measure, reference: {decode_tps: 100}, max_multiplier: 6}\n")
	if ts := cfg.TimeoutScaling; ts.Mode != "measure" || ts.Reference.DecodeTPS != 100 || ts.MaxMultiplier != 6 {
		t.Fatalf("timeout_scaling = %+v, want the yaml's (measure, 100, 6): the variables are retired", ts)
	}
	for _, name := range []string{"LOOMCYCLE_TIMEOUT_SCALING", "LOOMCYCLE_TIMEOUT_SCALING_REFERENCE_TPS", "LOOMCYCLE_TIMEOUT_SCALING_MAX_MULTIPLIER"} {
		requireRetiredAdvisory(t, cfg, name)
	}
}

func TestTimeoutScaling_RefusesWhatItCannotMean(t *testing.T) {
	refuseTexts(t, scalingBaseYAML+"timeout_scaling: ", [][2]string{
		{"{mode: on}", `timeout_scaling.mode: "on" is not available in this version`},
		{"{mode: sometimes}", `timeout_scaling.mode: unknown mode "sometimes"`},
		{"{max_multiplier: 0.5}", "timeout_scaling.max_multiplier 0.5 out of range"},
		{"{max_multiplier: 3, local_prior: 4}", "timeout_scaling.local_prior 4 out of range [1, max_multiplier 3]"},
		{"{models: {just-a-name: {multiplier: 2}}}", `timeout_scaling.models.just-a-name: want "provider/model"`},
		{`{models: {"ollama-local/qwen3.6": {multiplier: 2, decode_tps: 20}}}`, "set at most one of decode_tps or multiplier"},
		{`{models: {"ollama-local/qwen3.6": {}}}`, "set decode_tps or multiplier, and/or max_multiplier"},
		{`{models: {"ollama-local/qwen3.6": {multiplier: 9}}}`, "multiplier 9 out of range [1, max_multiplier 8]"},
		{`{models: {"ollama-local/qwen3.6": {max_multiplier: 0.5}}}`, "max_multiplier 0.5 out of range [1,100]"},
		{`{models: {"ollama-local/qwen3.6": {max_multiplier: 101}}}`, "max_multiplier 101 out of range [1,100]"},
		{`{models: {"ollama-local/qwen3.6": {multiplier: 30, max_multiplier: 24}}}`, "multiplier 30 out of range [1, max_multiplier 24]"},
	})
}

func TestTimeoutScaling_OverrideKeysAcceptAModelsAlias(t *testing.T) {
	cfg := mustLoadYAML(t, scalingBaseYAML+`timeout_scaling:
  models:
    local-medium: {decode_tps: 20}
    "ollama-local/hf.co/org/model:q4": {multiplier: 6}
`)
	for key, want := range map[string][2]string{
		"local-medium":                    {"ollama-local", "qwen3.6:latest"},
		"ollama-local/hf.co/org/model:q4": {"ollama-local", "hf.co/org/model:q4"},
	} {
		p, m, ok := cfg.ResolveModelKey(key)
		if !ok || p != want[0] || m != want[1] {
			t.Errorf("ResolveModelKey(%q) = %q, %q, %v; want %v", key, p, m, ok, want)
		}
	}
}

// A per-model cap may stand alone (a bound, not a prior), lifts that model's
// override ceiling past the global cap, and is keyed like any override.
func TestTimeoutScaling_AModelsOwnCapAcceptedAloneAndLiftsItsOverrideCeiling(t *testing.T) {
	cfg := mustLoadYAML(t, scalingBaseYAML+`timeout_scaling:
  models:
    local-medium: {max_multiplier: 24}
    "ollama-local/qwen3.8:latest": {multiplier: 20, max_multiplier: 24}
`)
	ts := cfg.TimeoutScaling
	if got := ts.CapFor(ts.Models["local-medium"]); got != 24 {
		t.Errorf("cap for local-medium = %v, want its own 24", got)
	}
	if got := ts.CapFor(TimeoutScalingModel{DecodeTPS: 20}); got != 8 {
		t.Errorf("cap for an entry with no max_multiplier = %v, want the global 8", got)
	}
}

func TestConfig_ConcreteModelResolvesThisProvidersAliasOnly(t *testing.T) {
	cfg := &Config{Models: map[string]ModelRef{
		"deepseek-flash": {Provider: "deepseek", Model: "deepseek-v4-flash"},
		"any-fast":       {Model: "fast-1"},
		"haiku":          {Provider: "anthropic", ModelPattern: "claude-haiku-*"},
	}}
	for _, c := range []struct{ provider, model, want string }{
		{"deepseek", "deepseek-flash", "deepseek-v4-flash"}, // this provider's alias
		{"deepseek", "deepseek-v4-flash", "deepseek-v4-flash"},
		{"ollama", "deepseek-flash", "deepseek-flash"}, // another provider's alias: not its model
		{"ollama", "any-fast", "fast-1"},               // an alias naming no provider
		{"anthropic", "haiku", "haiku"},                // a pattern: needs the live catalog
		{"openai", "gpt-4o", "gpt-4o"},
	} {
		if got := cfg.ConcreteModel(c.provider, c.model); got != c.want {
			t.Errorf("ConcreteModel(%q, %q) = %q, want %q", c.provider, c.model, got, c.want)
		}
	}
}

// TestTimeoutScaling_MeasureModeLeavesEveryOtherSettingUnchanged pins the
// promise of this version: the block measures and reports, and NO timeout — or
// anything else the config resolves — differs because it is there.
func TestTimeoutScaling_MeasureModeLeavesEveryOtherSettingUnchanged(t *testing.T) {
	without := mustLoadOn(t, scalingBaseYAML, "")
	with := mustLoadOn(t, scalingBaseYAML, `timeout_scaling:
  mode: measure
  reference: {decode_tps: 20, prefill_tps: 300, ttft_ms: 5000}
  max_multiplier: 8
  local_prior: 6
  models:
    local-medium: {decode_tps: 10}
`)
	if with.TimeoutScaling.Reference.DecodeTPS != 20 {
		t.Fatalf("the block did not load: %+v", with.TimeoutScaling)
	}
	with.TimeoutScaling, without.TimeoutScaling = TimeoutScaling{}, TimeoutScaling{}
	// The record of which keys the yaml names differs by the block's own keys.
	with.yamlKeys, without.yamlKeys = nil, nil
	if !reflect.DeepEqual(with.Env, without.Env) {
		t.Fatal("a timeout_scaling block changed the env-derived settings (every operator timeout lives there)")
	}
	if !reflect.DeepEqual(with, without) {
		t.Fatal("a timeout_scaling block changed a setting outside its own block")
	}
}
