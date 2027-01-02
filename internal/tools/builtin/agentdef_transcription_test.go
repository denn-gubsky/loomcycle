package builtin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// The per-agent `transcription:` block round-trips through AgentDef
// create/fork and the lookup read path, merges per field on a fork, is
// content-identifying, and may only lower the operator's caps.

// TestAgentOverlay_TranscriptionCapsOnlyLower — an authored cap above the
// operator's is refused at create and fork, and nothing is stored.
func TestAgentOverlay_TranscriptionCapsOnlyLower(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	tool.Cfg.Transcription = config.TranscriptionConfig{
		OCR: &config.OCRConfig{Engine: config.OCREngineVision, MaxPagesPerRun: 100},
	}.Resolved()

	for _, call := range []string{
		`{"op":"create","name":"greedy","overlay":{"tier":"middle","system_prompt":"s","transcription":{"ocr":"always","max_pages_per_run":101}}}`,
		`{"op":"fork","name":"researcher","overlay":{"transcription":{"max_pages_per_run":500}}}`,
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(call))
		if !res.IsError || !strings.Contains(res.Text, "transcription.max_pages_per_run") || !strings.Contains(res.Text, "only lower") {
			t.Errorf("%s: got %s, want a refusal naming the cap", call, res.Text)
		}
	}
	if _, err := tool.Store.AgentDefGetActive(ctx, "", "greedy"); err == nil {
		t.Error("a refused create still stored a row")
	}
	got := storedRouting(t, tool, ctx, `{"op":"create","name":"modest","overlay":{"tier":"middle","system_prompt":"s","transcription":{"max_pages_per_run":100}}}`)
	if got.Transcription == nil || got.Transcription.MaxPagesPerRun != 100 {
		t.Errorf("a cap equal to the operator's = %+v, want stored", got.Transcription)
	}
}

// TestSignFromMergedDef_NoTranscriptionIsByteStable — an agent without the
// block, or with an empty one, hashes as it did before the field existed.
func TestSignFromMergedDef_NoTranscriptionIsByteStable(t *testing.T) {
	def := staticToMergedDef(config.AgentDef{Tier: "middle", SystemPrompt: "s", Tools: []string{"Read"}})
	before := signFromMergedDef("a", def)
	def.Transcription = &config.AgentTranscription{}
	if got := signFromMergedDef("a", def); got != before {
		t.Errorf("empty transcription hashed %s, want %s", got, before)
	}
	def.Transcription = &config.AgentTranscription{OCR: "never"}
	if signFromMergedDef("a", def) == before {
		t.Error("a set transcription field did not change the hash")
	}
}

// TestAgentDef_OCRModelRoundTripsAndUnknownAliasIsRefused — RFC GV D9's
// ocr_model rides the overlay like the block's other keys: it is stored, read
// back through lookup, kept by a fork that does not name it, and a create that
// changes only it is a new version. An alias the operator's models: does not
// declare is refused at create and fork, and nothing is stored.
func TestAgentDef_OCRModelRoundTripsAndUnknownAliasIsRefused(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	tool.Cfg.Models = map[string]config.ModelRef{
		"local-vision":  {Provider: "ollama-local", Model: "qwen2.5vl:7b"},
		"local-vision2": {Provider: "ollama-local", Model: "gemma3:12b", Kind: config.ModelKindChat},
		"embed":         {Provider: "openai", Model: "text-embedding-3-small", Kind: config.ModelKindEmbedder},
	}

	got := storedRouting(t, tool, ctx, `{"op":"create","name":"cataloguer","overlay":{"tier":"middle","system_prompt":"s","transcription":{"ocr":"auto","ocr_model":"local-vision"}}}`)
	want := &config.AgentTranscription{OCR: "auto", OCRModel: "local-vision"}
	if !reflect.DeepEqual(got.Transcription, want) {
		t.Fatalf("stored transcription = %+v, want %+v", got.Transcription, want)
	}
	got = storedRouting(t, tool, ctx, `{"op":"fork","name":"cataloguer","overlay":{"transcription":{"ocr":"always"}}}`)
	want = &config.AgentTranscription{OCR: "always", OCRModel: "local-vision"}
	if !reflect.DeepEqual(got.Transcription, want) {
		t.Errorf("a fork not naming ocr_model = %+v, want %+v", got.Transcription, want)
	}
	again := mustDef(t, tool, ctx, createInput("cataloguer", `{"tier":"middle","system_prompt":"s","transcription":{"ocr":"auto","ocr_model":"local-vision2"}}`))
	if again["deduplicated"] == true {
		t.Errorf("a create that changes only ocr_model came back as the version before it: %v", again)
	}

	for _, call := range []string{
		`{"op":"create","name":"stray","overlay":{"tier":"middle","system_prompt":"s","transcription":{"ocr":"auto","ocr_model":"gpt-x"}}}`,
		`{"op":"fork","name":"cataloguer","overlay":{"transcription":{"ocr_model":"gpt-x"}}}`,
		`{"op":"fork","name":"cataloguer","overlay":{"transcription":{"ocr_model":"embed"}}}`,
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(call))
		if !res.IsError || !strings.Contains(res.Text, "transcription.ocr_model") {
			t.Errorf("%s: got %s, want a refusal naming transcription.ocr_model", call, res.Text)
		}
	}
	if _, err := tool.Store.AgentDefGetActive(ctx, "", "stray"); err == nil {
		t.Error("a refused create still stored a row")
	}
}

// TestSignFromMergedDef_OCRModelIsContentIdentifying — two agents that differ
// only in the OCR model read their files with different models, so they hash
// apart; an agent without it keeps the hash it had.
func TestSignFromMergedDef_OCRModelIsContentIdentifying(t *testing.T) {
	def := staticToMergedDef(config.AgentDef{Tier: "middle", SystemPrompt: "s", Transcription: &config.AgentTranscription{OCR: "auto"}})
	without := signFromMergedDef("a", def)
	def.Transcription = &config.AgentTranscription{OCR: "auto", OCRModel: "local-vision"}
	with := signFromMergedDef("a", def)
	def.Transcription = &config.AgentTranscription{OCR: "auto", OCRModel: "other"}
	if with == without || signFromMergedDef("a", def) == with {
		t.Error("ocr_model did not change the hash")
	}
}
