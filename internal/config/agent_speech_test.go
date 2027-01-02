package config

import (
	"reflect"
	"testing"
)

const agentSpeechOperator = `
speech:
  engine: openai-speech
  default_language: en
  voices: { en: { model: phonon, voice: Hadley } }
  max_chars_per_run: 20000
agents:
`

// TestAgentSpeech_LoadsFromYAML — the block is read as written, and an
// explicit `enabled: false` is kept apart from an absent one.
func TestAgentSpeech_LoadsFromYAML(t *testing.T) {
	cfg := mustLoadOn(t, speechBase, agentSpeechOperator+`
  quiet:
    speech: { enabled: false }
  talker:
    speech: { enabled: true, max_chars_per_run: 5000 }
  plain: {}
`)
	if got, want := cfg.Agents["quiet"].Speech, (&AgentSpeech{Enabled: boolPtr(false)}); !reflect.DeepEqual(got, want) {
		t.Errorf("quiet speech = %+v, want enabled=false", got)
	}
	if got, want := cfg.Agents["talker"].Speech, (&AgentSpeech{Enabled: boolPtr(true), MaxCharsPerRun: 5000}); !reflect.DeepEqual(got, want) {
		t.Errorf("talker speech = %+v, want %+v", got, want)
	}
	if got := cfg.Agents["plain"].Speech; got != nil {
		t.Errorf("an agent without the block has speech %+v, want nil", got)
	}
}

// TestAgentSpeech_Refusals — the lower-only rule is a REFUSAL at load: an agent
// asking for more than the operator allows is named with both values, and with
// no cap written it is judged against the default one.
func TestAgentSpeech_Refusals(t *testing.T) {
	refuseEach(t, speechBase, []refusal{
		{"a cap above the operator's", agentSpeechOperator + "  greedy:\n    speech: { max_chars_per_run: 20001 }\n",
			says{`agent "greedy"`, "speech.max_chars_per_run (20001) is above the operator's speech.max_chars_per_run (20000)"}},
		{"a cap above the default", "speech: { engine: openai-speech, default_language: en, voices: { en: { model: phonon, voice: Hadley } } }\n" +
			"agents:\n  greedy:\n    speech: { max_chars_per_run: 100001 }\n", says{"(100000)"}},
		{"negative cap", "agents:\n  a:\n    speech: { max_chars_per_run: -1 }\n", says{"speech.max_chars_per_run must be >= 0"}},
		{"unknown key", "agents:\n  a:\n    speech: { enabled: true, voice: Hadley }\n", says{`speech: unknown key "voice"`}},
		{"enabled not a bool", "agents:\n  a:\n    speech: { enabled: sometimes }\n", says{"`sometimes` into bool"}},
	})
}

// TestAgentSpeech_CapsAccepted — a cap equal to the operator's lowers nothing
// and raises nothing. With no engine there is no cap to exceed, so any number
// is accepted; it binds once the operator configures one, through the
// runtime's minimum.
func TestAgentSpeech_CapsAccepted(t *testing.T) {
	for _, src := range []string{
		agentSpeechOperator + "  even:\n    speech: { max_chars_per_run: 20000 }\n",
		"agents:\n  early:\n    speech: { max_chars_per_run: 9000000 }\n",
		"speech: { engine: off, max_chars_per_run: 10 }\nagents:\n  early:\n    speech: { max_chars_per_run: 9000000 }\n",
	} {
		mustLoadOn(t, speechBase, src)
	}
}

// TestCheckAgentSpeech_JudgesAgainstTheLoadedOperator — the same check the
// AgentDef overlay path calls, on a loaded config.
func TestCheckAgentSpeech_JudgesAgainstTheLoadedOperator(t *testing.T) {
	cfg := mustLoadOn(t, speechBase, agentSpeechOperator)
	for _, ok := range []*AgentSpeech{nil, {Enabled: boolPtr(false)}, {MaxCharsPerRun: 20000}} {
		if err := cfg.CheckAgentSpeech(ok); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	wantError(t, cfg.CheckAgentSpeech(&AgentSpeech{MaxCharsPerRun: 20001}), "(20001) is above the operator's")
	wantError(t, cfg.CheckAgentSpeech(&AgentSpeech{MaxCharsPerRun: -5}), "must be >= 0")
}

// TestMergeAgentSpeech_PerField — a set field in the overlay wins (an explicit
// false included), an unset one keeps the base, and neither input is aliased.
func TestMergeAgentSpeech_PerField(t *testing.T) {
	base := &AgentSpeech{Enabled: boolPtr(true), MaxCharsPerRun: 10}
	over := &AgentSpeech{Enabled: boolPtr(false)}
	got := MergeAgentSpeech(base, over)
	want := &AgentSpeech{Enabled: boolPtr(false), MaxCharsPerRun: 10}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merge = %+v, want %+v", got, want)
	}
	// A yaml override on an MD-discovered agent merges the same way.
	if out := mergeAgentDef(AgentDef{Speech: base}, AgentDef{Speech: over}); !reflect.DeepEqual(out.Speech, want) {
		t.Errorf("mergeAgentDef = %+v, want %+v", out.Speech, want)
	}
	*got.Enabled = true
	if *base.Enabled != true || *over.Enabled != false {
		t.Error("merge aliased an input's Enabled pointer")
	}
	got = MergeAgentSpeech(base, &AgentSpeech{MaxCharsPerRun: 5})
	if !reflect.DeepEqual(got, &AgentSpeech{Enabled: boolPtr(true), MaxCharsPerRun: 5}) {
		t.Errorf("merge cap only = %+v, want the base's enabled kept", got)
	}
	if MergeAgentSpeech(nil, &AgentSpeech{}) != nil {
		t.Error("merging two empty blocks must give nil (hash byte-stability)")
	}
}

// TestAgentSpeech_CloneIsDeep — a clone shares no pointer with its source.
func TestAgentSpeech_CloneIsDeep(t *testing.T) {
	in := &AgentSpeech{Enabled: boolPtr(true), MaxCharsPerRun: 3}
	out := in.Clone()
	if !reflect.DeepEqual(in, out) || out.Enabled == in.Enabled {
		t.Errorf("clone = %+v, want an equal value with its own Enabled pointer", out)
	}
	if (*AgentSpeech)(nil).Clone() != nil {
		t.Error("Clone of nil must be nil")
	}
	if !(&AgentSpeech{}).IsZero() || (&AgentSpeech{Enabled: boolPtr(false)}).IsZero() {
		t.Error("IsZero must treat only the empty block as zero; enabled=false is set")
	}
}
