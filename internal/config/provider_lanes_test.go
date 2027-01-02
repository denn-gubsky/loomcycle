package config

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// lanesBlock is the documented shape, every lane key set. Its two capped models,
// one named by an alias, run one request at a time beside others that run four.
const lanesBlock = `
providers:
  ollama-local:
    driver: ollama
    max_concurrent: 4
    max_models_in_flight: 1
    models_in_flight_exempt_kinds: [embedder]
    model_switch_max_wait_ms: 30000
    lanes:
      chat:     { max_concurrent: 4, quantum_calls: 4, affinity_hold_ms: 5000, model_caps: { qwen3.6:latest: 1, ornith: 1 } }
      decision: { max_concurrent: 2 }
      embedder: { max_concurrent: 2, background_share: 0.25 }
models:
  ornith: { provider: ollama-local, model: "ornith-1.5:35b" }
`

func wantLanesBlock() ProviderConfig {
	return ProviderConfig{
		Driver:                    "ollama",
		MaxConcurrent:             4,
		MaxModelsInFlight:         1,
		ModelSwitchMaxWaitMS:      30000,
		ModelsInFlightExemptKinds: []string{ModelKindEmbedder},
		Lanes: map[string]ProviderLane{
			ModelKindChat:     {MaxConcurrent: 4, QuantumCalls: 4, AffinityHoldMS: 5000, ModelCaps: map[string]int{"qwen3.6:latest": 1, "ornith": 1}},
			ModelKindDecision: {MaxConcurrent: 2},
			ModelKindEmbedder: {MaxConcurrent: 2, BackgroundShare: 0.25},
		},
	}
}

// laneCfg is the smallest config validate() accepts around one provider entry.
func laneCfg(pc ProviderConfig) *Config {
	if pc.Driver == "" {
		pc.Driver = "ollama"
	}
	return providersCfg(map[string]ProviderConfig{"ollama-local": pc})
}

// The documented block loads through the real loader (so it also validates),
// keeps an alias key as written, and survives a marshal back to yaml and to json — the two encodings the
// reload diff and an admin surface use.
func TestProviderLanes_RoundTripKeepsEveryKey(t *testing.T) {
	cfg := mustLoadOn(t, lanesBlock, "")
	want := wantLanesBlock()
	got := cfg.Providers["ollama-local"]
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loaded = %+v\nwant     %+v", got, want)
	}

	y, err := yaml.Marshal(got)
	if err != nil {
		t.Fatalf("yaml marshal: %v", err)
	}
	var fromYAML ProviderConfig
	if err := yaml.Unmarshal(y, &fromYAML); err != nil {
		t.Fatalf("yaml unmarshal: %v", err)
	}
	if !reflect.DeepEqual(fromYAML, want) {
		t.Errorf("yaml round trip = %+v\nwant              %+v\nyaml:\n%s", fromYAML, want, y)
	}

	j, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json marshal: %v", err)
	}
	for _, key := range []string{`"max_models_in_flight":1`, `"model_switch_max_wait_ms":30000`, `"models_in_flight_exempt_kinds":["embedder"]`, `"lanes":{`,
		`"quantum_calls":4`, `"affinity_hold_ms":5000`, `"background_share":0.25`,
		`"model_caps":{"ornith":1,"qwen3.6:latest":1}`} {
		if !strings.Contains(string(j), key) {
			t.Errorf("json %s is missing %s", j, key)
		}
	}
	var fromJSON ProviderConfig
	if err := json.Unmarshal(j, &fromJSON); err != nil {
		t.Fatalf("json unmarshal: %v", err)
	}
	if !reflect.DeepEqual(fromJSON, want) {
		t.Errorf("json round trip = %+v\nwant              %+v", fromJSON, want)
	}
}

// An entry that sets none of the lane keys, and a lane that sets no model_caps,
// serialise without them, so the reload diff does not see a change in configs
// that never mention them.
func TestProviderLanes_UnsetKeysAreNotSerialised(t *testing.T) {
	for _, c := range []struct {
		pc  ProviderConfig
		not []string
	}{
		{ProviderConfig{Driver: "ollama", MaxConcurrent: 4}, []string{"lanes", "max_models_in_flight", "model_switch_max_wait_ms", "models_in_flight_exempt_kinds"}},
		{ProviderConfig{Driver: "ollama", Lanes: map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 4}}}, []string{"model_caps"}},
	} {
		y, err := yaml.Marshal(c.pc)
		if err != nil {
			t.Fatal(err)
		}
		j, err := json.Marshal(c.pc)
		if err != nil {
			t.Fatal(err)
		}
		for _, key := range c.not {
			if strings.Contains(string(y), key) || strings.Contains(string(j), key) {
				t.Errorf("%s serialised on an entry that does not set it:\nyaml: %sjson: %s", key, y, j)
			}
		}
	}
}

func TestProviderConfig_EffectiveLanesAppliesMaxConcurrentShorthand(t *testing.T) {
	cases := []struct {
		name string
		pc   ProviderConfig
		want map[string]ProviderLane
	}{
		{"no cap and no lanes is ungated",
			ProviderConfig{}, map[string]ProviderLane{}},
		{"max_concurrent alone is the chat lane",
			ProviderConfig{MaxConcurrent: 4},
			map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 4}}},
		{"max_concurrent equal to the chat lane's cap",
			ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 4, QuantumCalls: 2}}},
			map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 4, QuantumCalls: 2}}},
		{"max_concurrent fills a chat lane that sets only tuning",
			ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindChat: {QuantumCalls: 2, AffinityHoldMS: 100}}},
			map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 4, QuantumCalls: 2, AffinityHoldMS: 100}}},
		{"max_concurrent does not reach the other lanes",
			ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindEmbedder: {MaxConcurrent: 2}}},
			map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 4}, ModelKindEmbedder: {MaxConcurrent: 2}}},
		{"a lane with no cap is left out",
			ProviderConfig{Lanes: map[string]ProviderLane{ModelKindChat: {}, ModelKindDecision: {MaxConcurrent: 0}, ModelKindEmbedder: {MaxConcurrent: 3}}},
			map[string]ProviderLane{ModelKindEmbedder: {MaxConcurrent: 3}}},
		{"the documented block",
			wantLanesBlock(), wantLanesBlock().Lanes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.pc.EffectiveLanes(); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("EffectiveLanes() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// The shorthand must not write through to the configured entry: the reload diff
// marshals the config, and a helper that mutated it would show a change.
func TestProviderConfig_EffectiveLanesLeavesTheConfigUntouched(t *testing.T) {
	pc := ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindChat: {QuantumCalls: 2}}}
	pc.EffectiveLanes()[ModelKindDecision] = ProviderLane{MaxConcurrent: 9}
	want := map[string]ProviderLane{ModelKindChat: {QuantumCalls: 2}}
	if !reflect.DeepEqual(pc.Lanes, want) {
		t.Errorf("Lanes after EffectiveLanes = %+v, want %+v", pc.Lanes, want)
	}
}

func TestProviderConfig_ModelSwitchMaxWaitDefaultsOnlyWhenModelsAreCapped(t *testing.T) {
	cases := []struct {
		name string
		pc   ProviderConfig
		want int
	}{
		{"uncapped, unset", ProviderConfig{}, 0},
		{"uncapped, set: nothing waits for a switch", ProviderConfig{ModelSwitchMaxWaitMS: 5000}, 0},
		{"capped, unset: the default", ProviderConfig{MaxModelsInFlight: 1}, 30000},
		{"capped, set", ProviderConfig{MaxModelsInFlight: 2, ModelSwitchMaxWaitMS: 5000}, 5000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.pc.ModelSwitchMaxWaitMSOrDefault(); got != tc.want {
				t.Errorf("ModelSwitchMaxWaitMSOrDefault() = %d, want %d", got, tc.want)
			}
		})
	}
}

var laneModels = map[string]ModelRef{
	"ornith":  {Provider: "ollama-local", Model: "ornith-1.5:35b"},
	"newest":  {Provider: "ollama-local", ModelPattern: "qwen*"},
	"cloud-q": {Provider: "anthropic", Model: "claude-x"},
}

// Each rule of the lane keys is checked per provider entry, and its refusal
// names the entry, the lane and the key.
func TestValidate_ProviderLanes(t *testing.T) {
	lanes := func(kind string, l ProviderLane) ProviderConfig {
		return ProviderConfig{Lanes: map[string]ProviderLane{kind: l}}
	}
	for _, tc := range []struct {
		name string
		pc   ProviderConfig
		want []string // every phrase must appear; nil = accepted
	}{
		{"the documented block", wantLanesBlock(), nil},
		{"max_concurrent equal to lanes.chat.max_concurrent", ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 4}}}, nil},
		{"chat tuning capped by the max_concurrent shorthand", ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindChat: {QuantumCalls: 4, AffinityHoldMS: 5000, BackgroundShare: 0.5}}}, nil},
		{"an empty lane", ProviderConfig{Lanes: map[string]ProviderLane{ModelKindDecision: {}}}, nil},
		{"model_switch_max_wait_ms without max_models_in_flight", ProviderConfig{ModelSwitchMaxWaitMS: 1000}, nil},
		{"every kind exempt from max_models_in_flight", ProviderConfig{MaxModelsInFlight: 1, ModelsInFlightExemptKinds: []string{ModelKindChat, ModelKindDecision, ModelKindEmbedder}}, nil},
		{"plain names on a capped lane", lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{"qwen3.6:latest": 1, "gpt-oss:20b": 4}}), nil},
		{"the chat lane capped by the max_concurrent shorthand", ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindChat: {ModelCaps: map[string]int{"qwen3.6:latest": 1}}}}, nil},
		{"an alias of this provider", lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{"ornith": 1}}), nil},
		{"a decision lane", ProviderConfig{Lanes: map[string]ProviderLane{ModelKindDecision: {MaxConcurrent: 2, ModelCaps: map[string]int{"nimble": 1}}}}, nil},

		{"unknown lane key",
			lanes("rerank", ProviderLane{MaxConcurrent: 1}),
			[]string{"providers.ollama-local", `unknown lane "rerank"`, "[chat decision embedder image_generator audio_generator]"}},
		{"negative max_models_in_flight",
			ProviderConfig{MaxModelsInFlight: -1},
			[]string{"providers.ollama-local: max_models_in_flight must be >= 0"}},
		{"negative model_switch_max_wait_ms",
			ProviderConfig{MaxModelsInFlight: 1, ModelSwitchMaxWaitMS: -1},
			[]string{"providers.ollama-local: model_switch_max_wait_ms must be >= 0"}},
		{"models_in_flight_exempt_kinds without max_models_in_flight",
			ProviderConfig{ModelsInFlightExemptKinds: []string{ModelKindEmbedder}},
			[]string{"providers.ollama-local: models_in_flight_exempt_kinds is set but max_models_in_flight is not"}},
		{"unknown kind in models_in_flight_exempt_kinds",
			ProviderConfig{MaxModelsInFlight: 1, ModelsInFlightExemptKinds: []string{"rerank"}},
			[]string{"providers.ollama-local: models_in_flight_exempt_kinds: unknown kind \"rerank\"", "[chat decision embedder image_generator audio_generator]"}},
		{"negative lane max_concurrent",
			lanes(ModelKindDecision, ProviderLane{MaxConcurrent: -1}),
			[]string{"providers.ollama-local.lanes.decision: max_concurrent must be >= 0"}},
		{"negative quantum_calls",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 1, QuantumCalls: -1}),
			[]string{"providers.ollama-local.lanes.chat: quantum_calls must be >= 0"}},
		{"negative affinity_hold_ms",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 1, AffinityHoldMS: -1}),
			[]string{"providers.ollama-local.lanes.chat: affinity_hold_ms must be >= 0"}},
		{"negative background_share",
			lanes(ModelKindEmbedder, ProviderLane{MaxConcurrent: 1, BackgroundShare: -0.1}),
			[]string{"providers.ollama-local.lanes.embedder: background_share must be >= 0 and < 1"}},
		{"background_share of 1",
			lanes(ModelKindEmbedder, ProviderLane{MaxConcurrent: 1, BackgroundShare: 1}),
			[]string{"providers.ollama-local.lanes.embedder: background_share must be >= 0 and < 1"}},
		{"quantum_calls on an uncapped lane",
			lanes(ModelKindDecision, ProviderLane{QuantumCalls: 4}),
			[]string{"providers.ollama-local.lanes.decision: quantum_calls is set", "no max_concurrent"}},
		{"affinity_hold_ms on an uncapped lane",
			lanes(ModelKindDecision, ProviderLane{AffinityHoldMS: 5000}),
			[]string{"providers.ollama-local.lanes.decision: affinity_hold_ms is set", "no max_concurrent"}},
		{"background_share on an uncapped lane",
			lanes(ModelKindEmbedder, ProviderLane{BackgroundShare: 0.25}),
			[]string{"providers.ollama-local.lanes.embedder: background_share is set", "no max_concurrent"}},
		{"chat tuning with neither cap",
			lanes(ModelKindChat, ProviderLane{QuantumCalls: 4}),
			[]string{"providers.ollama-local.lanes.chat: quantum_calls is set", "no max_concurrent"}},
		// The shorthand caps the chat lane only: it does not gate the others.
		{"max_concurrent does not cap a decision lane's tuning",
			ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindDecision: {QuantumCalls: 4}}},
			[]string{"providers.ollama-local.lanes.decision: quantum_calls is set"}},
		{"max_concurrent and lanes.chat.max_concurrent differ",
			ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindChat: {MaxConcurrent: 2}}},
			[]string{"providers.ollama-local: max_concurrent (4)", "lanes.chat.max_concurrent (2)", "differ"}},
		{"a cap of 0",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{"m": 0}}),
			[]string{"providers.ollama-local.lanes.chat: model_caps.m must be >= 1"}},
		{"a negative cap",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{"m": -1}}),
			[]string{"model_caps.m must be >= 1"}},
		{"a cap above the lane's",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 2, ModelCaps: map[string]int{"m": 3}}),
			[]string{"model_caps.m (3) is above the lane's max_concurrent (2)"}},
		{"a cap above the shorthand's",
			ProviderConfig{MaxConcurrent: 2, Lanes: map[string]ProviderLane{ModelKindChat: {ModelCaps: map[string]int{"m": 3}}}},
			[]string{"model_caps.m (3) is above the lane's max_concurrent (2)"}},
		{"model_caps on an uncapped lane",
			lanes(ModelKindChat, ProviderLane{ModelCaps: map[string]int{"m": 1}}),
			[]string{"providers.ollama-local.lanes.chat: model_caps is set but the lane has no max_concurrent"}},
		{"model_caps on a lane the shorthand does not reach",
			ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindDecision: {ModelCaps: map[string]int{"m": 1}}}},
			[]string{"providers.ollama-local.lanes.decision: model_caps is set but the lane has no max_concurrent"}},
		{"an empty key",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{" ": 1}}),
			[]string{"model_caps: a key is empty"}},
		{"a model_pattern alias",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{"newest": 1}}),
			[]string{"model_caps.newest is a model_pattern alias"}},
		{"an alias of another provider",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{"cloud-q": 1}}),
			[]string{`model_caps.cloud-q is an alias of provider "anthropic", not "ollama-local"`}},
		{"an alias and its model both capped",
			lanes(ModelKindChat, ProviderLane{MaxConcurrent: 4, ModelCaps: map[string]int{"ornith": 1, "ornith-1.5:35b": 1}}),
			[]string{"model_caps.ornith and model_caps.ornith-1.5:35b both name model \"ornith-1.5:35b\""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := laneCfg(tc.pc)
			cfg.Models = laneModels
			checkRefusal(t, validate(cfg), tc.want...)
		})
	}
}

// ResolveModelCaps keys each cap by the concrete model: an alias of this
// provider becomes its model, a plain name stays.
func TestResolveModelCaps_ResolvesThisProvidersAliases(t *testing.T) {
	models := map[string]ModelRef{
		"ornith":  {Provider: "ollama-local", Model: "ornith-1.5:35b"},
		"bare":    {Model: "gemma4:latest"},
		"cloud-q": {Provider: "ollama", Model: "qwen3.6:cloud"},
	}
	got := ResolveModelCaps(models, "ollama-local", map[string]int{"ornith": 1, "bare": 2, "qwen3.6:latest": 1})
	want := map[string]int{"ornith-1.5:35b": 1, "gemma4:latest": 2, "qwen3.6:latest": 1}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("ResolveModelCaps = %v, want %v", got, want)
	}
	if got := ResolveModelCaps(models, "ollama-local", nil); got != nil {
		t.Errorf("ResolveModelCaps(nil) = %v, want nil", got)
	}
	// Two keys naming one model (refused at load) resolve to the lower cap, in
	// whichever order the map gives them.
	for range 50 {
		if got := ResolveModelCaps(models, "ollama-local", map[string]int{"ornith": 3, "ornith-1.5:35b": 2}); got["ornith-1.5:35b"] != 2 {
			t.Fatalf("colliding keys = %v, want the lower cap 2", got)
		}
	}
}

// Operator entries merge over the embedded default-providers layer key by key,
// before the typed decode: a lane, or one field of a lane, the operator writes
// leaves what the built-in layer said beside it.
func TestLoadLayers_OperatorLanesMergeOverTheBuiltinEntry(t *testing.T) {
	const builtin = `
providers:
  ollama-local:
    driver: ollama
    max_models_in_flight: 1
    lanes:
      chat: { max_concurrent: 4, quantum_calls: 4 }
`
	cfg, err := LoadLayers(Layer{Name: "builtin", Data: []byte(builtin)}, Layer{Name: "op", Data: []byte(`
providers:
  ollama-local:
    model_switch_max_wait_ms: 10000
    lanes:
      chat: { quantum_calls: 8 }
      embedder: { max_concurrent: 2 }
`)})
	if err != nil {
		t.Fatalf("LoadLayers: %v", err)
	}
	want := ProviderConfig{Driver: "ollama", MaxModelsInFlight: 1, ModelSwitchMaxWaitMS: 10000, Lanes: map[string]ProviderLane{
		ModelKindChat:     {MaxConcurrent: 4, QuantumCalls: 8},
		ModelKindEmbedder: {MaxConcurrent: 2},
	}}
	if got := cfg.Providers["ollama-local"]; !reflect.DeepEqual(got, want) {
		t.Errorf("merged entry = %+v, want %+v", got, want)
	}
}

// The shorthand and the lane cap are checked on the MERGED entry: a built-in
// max_concurrent and an operator lanes.chat.max_concurrent that disagree are
// refused at load, not resolved silently in favour of one layer.
func TestLoadLayers_ShorthandAndChatLaneCapAcrossLayersMustAgree(t *testing.T) {
	builtin := "providers:\n  ollama-local:\n    driver: ollama\n    max_concurrent: 4\n"
	op := "providers:\n  ollama-local:\n    lanes:\n      chat: { max_concurrent: 2 }\n"
	_, err := LoadLayers(Layer{Name: "builtin", Data: []byte(builtin)}, Layer{Name: "op", Data: []byte(op)})
	wantError(t, err, "max_concurrent (4)", "lanes.chat.max_concurrent (2)")
}

// A hot reload decides what to apply from the section diff, so a lanes-only
// edit has to show up as a changed providers section.
func TestChangedSections_ProviderLaneEditFlagsProviders(t *testing.T) {
	oldCfg := laneCfg(ProviderConfig{MaxConcurrent: 4})
	newCfg := laneCfg(ProviderConfig{MaxConcurrent: 4, Lanes: map[string]ProviderLane{ModelKindEmbedder: {MaxConcurrent: 2}}})
	changed, err := ChangedSections(oldCfg, newCfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(changed) != 1 || changed[0] != "providers" {
		t.Errorf("changed = %v, want [providers]", changed)
	}
}
