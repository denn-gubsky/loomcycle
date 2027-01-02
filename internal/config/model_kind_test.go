package config

import (
	"strings"
	"testing"
)

// kindCfg is a config whose models: map holds one alias of each tagging, plus
// body. The providers are the registered Ollama embedder ids, so the embedder
// block validates without a providers: block.
func kindCfg(body string) string {
	return `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
models:
  plain:     { provider: ollama, model: qwen3.6:latest }
  talker:    { provider: ollama, model: qwen3.6:latest, kind: chat }
  decider:   { provider: ollama, model: nimble, kind: decision }
  embedding: { provider: ollama, model: bge-m3:latest, kind: embedder }
` + body
}

// TestModelKind_RefusedOutsideItsPlace — every place a models: alias may be
// written refuses one tagged for another kind, and the error names the alias,
// its kind and the place.
func TestModelKind_RefusedOutsideItsPlace(t *testing.T) {
	refuseEach(t, kindCfg(""), []refusal{
		{"decision alias as an agent's model", "agents:\n  a: { model: decider, max_tokens: 100 }\n", says{`agent "a": model`, "models.decider is kind: decision", "kind: chat is needed"}},
		{"embedder alias as an agent's model", "agents:\n  a: { model: embedding, max_tokens: 100 }\n", says{`agent "a": model`, "models.embedding is kind: embedder", "kind: chat is needed"}},
		{"decision alias as a tier candidate", "tiers:\n  low: [decider]\n", says{"tiers.low[0]", "models.decider is kind: decision", "kind: chat is needed"}},
		{"decision alias as a user tier's candidate", "user_tiers:\n  default:\n    tiers:\n      low: [decider]\n", says{"user_tiers.default.tiers.low[0]", "models.decider is kind: decision"}},
		{"decision alias as an agent's tier candidate", "agents:\n  a:\n    tier: low\n    max_tokens: 100\n    models:\n      low: [decider]\n", says{`agent "a": models.low[0]`, "models.decider is kind: decision"}},
		{"chat alias as the embedder", "memory:\n  embedder: { model: talker }\n", says{"memory.embedder.model", "models.talker is kind: chat", "kind: embedder is needed"}},
		{"decision alias as the embedder", "memory:\n  embedder: { model: decider }\n", says{"memory.embedder.model", "models.decider is kind: decision", "kind: embedder is needed"}},
		{"decision alias as a listwise reranker", "memory:\n  reranker: { model: decider }\n", says{"memory.reranker.model", "models.decider is kind: decision", "kind: chat is needed"}},
		{"chat alias as a decision reranker", "memory:\n  reranker: { kind: decision, model: talker }\n", says{"memory.reranker.model", "models.talker is kind: chat", "kind: decision is needed"}},
		{"embedder alias as the unit generator", "memory:\n  unit_generator: { model: embedding }\n", says{"memory.unit_generator.model", "models.embedding is kind: embedder", "kind: chat is needed"}},
	})
	refuseEach(t, speechBase, []refusal{
		{"transcriber alias as an agent's model", "agents:\n  a: { model: whisper }\n", says{`agent "a": model: models.whisper is kind: transcriber`}},
		{"synthesizer alias as an agent's model", "agents:\n  a: { model: phonon }\n", says{`agent "a": model: models.phonon is kind: synthesizer`}},
		{"transcriber alias as a tier candidate", "tiers:\n  middle: [{ model: whisper }]\n", says{"models.whisper is kind: transcriber"}},
		{"synthesizer alias as a tier candidate", "tiers:\n  middle: [{ model: phonon }]\n", says{"models.phonon is kind: synthesizer"}},
		{"transcriber alias as the embedder", "memory:\n  embedder: { model: whisper }\n", says{"memory.embedder.model: models.whisper is kind: transcriber"}},
		{"synthesizer alias as the embedder", "memory:\n  embedder: { model: phonon }\n", says{"memory.embedder.model: models.phonon is kind: synthesizer"}},
		{"synthesizer alias as the ocr model", "transcription:\n  ocr: { engine: vision, model: phonon }\n", says{"transcription.ocr.model: models.phonon is kind: synthesizer"}},
		{"synthesizer alias as the stt model", "transcription:\n  stt: { engine: openai-audio, provider: speech-local, model: phonon }\n", says{"transcription.stt.model: models.phonon is kind: synthesizer"}},
		// A typo'd kind must not load as "chat".
		{"an unknown kind", "  odd: { provider: anthropic, model: m, kind: decison }\n", says{`models.odd: kind "decison"`, "decision", "transcriber", "synthesizer"}},
	})
	for _, kind := range []string{ModelKindTranscriber, ModelKindSynthesizer} {
		wantError(t, checkModelKind(map[string]ModelRef{"m": {Kind: kind}}, "m", ModelKindDecision), "kind: "+kind, "kind: decision is needed")
	}
}

// TestModelKind_AnUntaggedAliasInASpecialPlaceLoadsAndWarns — aliases written
// before the tag existed keep loading where an embedder or decision model is
// needed, and the operator is told which alias to tag and with what.
func TestModelKind_AnUntaggedAliasInASpecialPlaceLoadsAndWarns(t *testing.T) {
	for _, c := range []struct{ name, body, place, tag string }{
		{"embedder", "memory:\n  embedder: { model: plain }\n", "memory.embedder.model", "kind: embedder"},
		{"decision reranker", "memory:\n  reranker: { kind: decision, model: plain }\n", "memory.reranker.model", "kind: decision"},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := mustLoadYAML(t, kindCfg(c.body))
			got := warningsSaying(cfg, "declares no kind")
			if len(got) != 1 || !strings.Contains(got[0], c.place) || !strings.Contains(got[0], "models.plain") ||
				!strings.Contains(got[0], "`"+c.tag+"`") {
				t.Errorf("warnings = %q, want one naming %s, models.plain and %s", got, c.place, c.tag)
			}
		})
	}
}

// TestModelKind_NoWarningWhereNothingIsAmiss — an untagged alias is a chat
// model, so it says nothing in a chat place; a correctly tagged alias says
// nothing anywhere; and a literal model name is never looked at.
func TestModelKind_NoWarningWhereNothingIsAmiss(t *testing.T) {
	cfg := mustLoadYAML(t, kindCfg(`
tiers:
  low: [plain, talker]
agents:
  a: { model: plain, max_tokens: 100 }
  b: { model: talker, max_tokens: 100 }
  c: { provider: ollama, model: nimble, max_tokens: 100 }
memory:
  embedder: { model: embedding }
  reranker: { kind: decision, model: decider }
  unit_generator: { model: plain }
`))
	if got := warningsSaying(cfg, "declares no kind"); len(got) != 0 {
		t.Errorf("warnings = %q, want none", got)
	}
	// The listwise reranker is the one service block that takes a chat model.
	cfg = mustLoadYAML(t, kindCfg("memory:\n  reranker: { model: plain }\n"))
	if got := warningsSaying(cfg, "declares no kind"); len(got) != 0 {
		t.Errorf("listwise reranker on an untagged alias: warnings = %q, want none", got)
	}
}

// TestResolveAgentDefModel_RefusesANonChatAlias — a def authored at run time is
// never seen by config load, so the pin's kind is refused where it resolves.
func TestResolveAgentDefModel_RefusesANonChatAlias(t *testing.T) {
	c := &Config{Models: map[string]ModelRef{
		"decider": {Provider: "ollama", Model: "nimble", Kind: ModelKindDecision},
		"plain":   {Provider: "ollama", Model: "qwen3.6:latest"},
	}}
	_, _, _, err := c.ResolveAgentDefModel("dyn", AgentDef{Model: "decider"})
	if err == nil || !strings.Contains(err.Error(), `agent "dyn": model: models.decider is kind: decision`) {
		t.Errorf("err = %v, want a refusal naming the agent, the alias and its kind", err)
	}
	if p, m, _, err := c.ResolveAgentDefModel("dyn", AgentDef{Model: "plain"}); err != nil || p != "ollama" || m != "qwen3.6:latest" {
		t.Errorf("untagged alias = %s/%s, %v; want ollama/qwen3.6:latest", p, m, err)
	}
}
