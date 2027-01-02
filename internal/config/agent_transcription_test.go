package config

import (
	"reflect"
	"testing"
)

const agentTranscriptionOperator = `
transcription:
  ocr: { engine: vision, max_pages_per_run: 100 }
  stt: { engine: openai-audio, provider: whisper-local, model: whisper, max_minutes_per_run: 60 }
agents:
`

// TestAgentTranscription_LoadsFromYAML — the block is read as written.
func TestAgentTranscription_LoadsFromYAML(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, agentTranscriptionOperator+`
  reader:
    transcription: { ocr: auto, stt: off, ocr_model: talker, max_pages_per_run: 40, max_minutes_per_run: 30 }
  untagged:
    transcription: { ocr_model: plain }
`)
	want := &AgentTranscription{OCR: "auto", STT: "off", OCRModel: "talker", MaxPagesPerRun: 40, MaxMinutesPerRun: 30}
	if got := cfg.Agents["reader"].Transcription; !reflect.DeepEqual(got, want) {
		t.Errorf("transcription = %+v, want %+v", got, want)
	}
}

// TestAgentTranscription_Refusals — the lower-only rule is a REFUSAL at load:
// an agent asking for more than the operator allows is named with both values.
// Its OCR model (RFC GV D9) is held to the operator's own rule: an alias of
// this config's models:, for chat.
func TestAgentTranscription_Refusals(t *testing.T) {
	refuseEach(t, transcriptionBase+agentTranscriptionOperator+"  greedy:\n    transcription: ", []refusal{
		{"pages above", "{ ocr: auto, max_pages_per_run: 101 }", says{`agent "greedy"`, "transcription.max_pages_per_run (101) is above the operator's transcription.ocr.max_pages_per_run (100)"}},
		{"minutes above", "{ max_minutes_per_run: 61 }", says{`agent "greedy"`, "transcription.max_minutes_per_run (61) is above the operator's transcription.stt.max_minutes_per_run (60)"}},
		{"ocr mode", "{ ocr: sometimes }", says{`transcription.ocr: "sometimes" is not one of auto, always, never`}},
		{"stt mode", "{ stt: maybe }", says{`transcription.stt: "maybe" is not one of on, off`}},
		{"negative pages", "{ max_pages_per_run: -1 }", says{"transcription.max_pages_per_run must be >= 0"}},
		{"negative minutes", "{ max_minutes_per_run: -1 }", says{"transcription.max_minutes_per_run must be >= 0"}},
		{"unknown key", "{ ocr: auto, language: uk }", says{`transcription: unknown key "language"`}},
		{"ocr model not an alias", "{ ocr: auto, ocr_model: gpt-x }", says{`agent "greedy"`, "transcription.ocr_model", `"gpt-x" is not a models: alias`}},
		{"ocr model an embedder", "{ ocr: auto, ocr_model: embed }", says{`agent "greedy"`, "transcription.ocr_model", "kind: embedder"}},
		{"ocr model a transcriber", "{ ocr_model: whisper }", says{`agent "greedy"`, "transcription.ocr_model", "kind: transcriber"}},
	})
}

// TestAgentTranscription_CapsAccepted — caps equal to the operator's lower
// nothing and raise nothing; with no engine there is no cap to exceed, so the
// agent's number is accepted (it binds once the operator configures one).
func TestAgentTranscription_CapsAccepted(t *testing.T) {
	mustLoadOn(t, transcriptionBase, agentTranscriptionOperator+"  even:\n    transcription: { max_pages_per_run: 100, max_minutes_per_run: 60 }\n")
	mustLoadOn(t, transcriptionBase, "agents:\n  early:\n    transcription: { ocr: always, max_pages_per_run: 5000 }\n")
}

// TestCheckAgentTranscription_JudgesAgainstTheLoadedOperator — the same check
// the AgentDef overlay path calls, on the live config: judging a block must not
// write to the config it judges.
func TestCheckAgentTranscription_JudgesAgainstTheLoadedOperator(t *testing.T) {
	cfg := mustLoadOn(t, transcriptionBase, agentTranscriptionOperator)
	before := len(cfg.Warnings)
	for _, ok := range []*AgentTranscription{nil, {MaxPagesPerRun: 100}, {OCRModel: "talker"}} {
		if err := cfg.CheckAgentTranscription(ok); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	wantError(t, cfg.CheckAgentTranscription(&AgentTranscription{MaxPagesPerRun: 101}), "(101) is above the operator's")
	wantError(t, cfg.CheckAgentTranscription(&AgentTranscription{OCRModel: "missing"}), `"missing" is not a models: alias`)
	if n := len(cfg.Warnings) - before; n != 0 {
		t.Errorf("checking added %d warnings: %v", n, cfg.Warnings[before:])
	}
}

// TestMergeAgentTranscription_PerField — a set field in the overlay wins, an
// unset one keeps the base, and neither input is aliased.
func TestMergeAgentTranscription_PerField(t *testing.T) {
	base := &AgentTranscription{OCR: "auto", OCRModel: "talker", MaxPagesPerRun: 10, MaxMinutesPerRun: 9}
	over := &AgentTranscription{STT: "off", MaxPagesPerRun: 5}
	got := MergeAgentTranscription(base, over)
	want := &AgentTranscription{OCR: "auto", STT: "off", OCRModel: "talker", MaxPagesPerRun: 5, MaxMinutesPerRun: 9}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("merge = %+v, want %+v", got, want)
	}
	got.OCR = "never"
	if base.OCR != "auto" {
		t.Error("merge aliased its base")
	}
	if MergeAgentTranscription(nil, &AgentTranscription{}) != nil {
		t.Error("merging two empty blocks must give nil (hash byte-stability)")
	}
	// A yaml override on an MD-discovered agent merges the same way.
	out := mergeAgentDef(AgentDef{Transcription: base}, AgentDef{Transcription: &AgentTranscription{OCR: "always", STT: "off", MaxPagesPerRun: 5}})
	want.OCR = "always"
	if !reflect.DeepEqual(out.Transcription, want) {
		t.Errorf("mergeAgentDef = %+v, want %+v", out.Transcription, want)
	}
}
