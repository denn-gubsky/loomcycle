package builtin

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// The per-agent `speech:` block round-trips through AgentDef create/fork and
// the lookup read path, merges per field on a fork, is content-identifying,
// and may only lower the operator's per-run cap.

func speechBool(b bool) *bool { return &b }

// TestAgentOverlay_SpeechCapsOnlyLower — an authored cap above the operator's
// is refused at create and fork, naming both values, and nothing is stored.
func TestAgentOverlay_SpeechCapsOnlyLower(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	tool.Cfg.Speech = (&config.SpeechConfig{
		Engine: config.SpeechEngineOpenAISpeech, DefaultLanguage: "en",
		Voices:         map[string]config.SpeechVoice{"en": {Model: "phonon", Voice: "Hadley"}},
		MaxCharsPerRun: 10000,
	}).Resolved()

	for _, call := range []string{
		`{"op":"create","name":"greedy","overlay":{"tier":"middle","system_prompt":"s","speech":{"max_chars_per_run":10001}}}`,
		`{"op":"fork","name":"researcher","overlay":{"speech":{"max_chars_per_run":500000}}}`,
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(call))
		if !res.IsError || !strings.Contains(res.Text, "speech.max_chars_per_run") || !strings.Contains(res.Text, "(10000)") || !strings.Contains(res.Text, "only lower") {
			t.Errorf("%s: got %s, want a refusal naming the cap and the operator's 10000", call, res.Text)
		}
	}
	if _, err := tool.Store.AgentDefGetActive(ctx, "", "greedy"); err == nil {
		t.Error("a refused create still stored a row")
	}
	got := storedRouting(t, tool, ctx, `{"op":"create","name":"modest","overlay":{"tier":"middle","system_prompt":"s","speech":{"max_chars_per_run":10000}}}`)
	if got.Speech == nil || got.Speech.MaxCharsPerRun != 10000 {
		t.Errorf("a cap equal to the operator's = %+v, want stored", got.Speech)
	}
}

// TestAgentOverlay_SpeechCapAcceptedWithoutEngine — with no speech engine
// configured there is nothing to exceed, so any cap is stored.
func TestAgentOverlay_SpeechCapAcceptedWithoutEngine(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	got := storedRouting(t, tool, ctx, `{"op":"create","name":"early","overlay":{"tier":"middle","system_prompt":"s","speech":{"max_chars_per_run":9000000}}}`)
	if got.Speech == nil || got.Speech.MaxCharsPerRun != 9000000 {
		t.Errorf("speech = %+v, want the cap stored", got.Speech)
	}
}

// TestSignFromMergedDef_NoSpeechIsByteStable — an agent without the block, or
// with an empty one, hashes as it did before the field existed.
func TestSignFromMergedDef_NoSpeechIsByteStable(t *testing.T) {
	def := staticToMergedDef(config.AgentDef{Tier: "middle", SystemPrompt: "s", Tools: []string{"Read"}})
	before := signFromMergedDef("a", def)
	def.Speech = &config.AgentSpeech{}
	if got := signFromMergedDef("a", def); got != before {
		t.Errorf("empty speech hashed %s, want %s", got, before)
	}
	def.Speech = &config.AgentSpeech{Enabled: speechBool(false)}
	off := signFromMergedDef("a", def)
	if off == before {
		t.Error("speech.enabled=false did not change the hash")
	}
	def.Speech = &config.AgentSpeech{Enabled: speechBool(true)}
	if signFromMergedDef("a", def) == off {
		t.Error("speech.enabled true and false hash the same")
	}
}
