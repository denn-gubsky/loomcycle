package config

// The operator's memory: blocks — embedder, classifier, reranker, consolidation
// bands and unit generator — and the per-agent memory_rerank.

import (
	"reflect"
	"testing"
)

const embedderYAML = yamlDefaults + "memory:\n  embedder:\n"

// A block with its own base_url, key and width loads as written, so the
// composition root can thread them into providers.EmbedderOptions; one that
// names none leaves all three zero, which is what keeps the per-provider
// defaults in force. provider: ollama also holds the registry name to the value
// the docs tell an operator to write.
func TestEmbedderConfig_LoadsWithAndWithoutTheSelfHostedFields(t *testing.T) {
	got := mustLoadOn(t, embedderYAML, `
    provider: ollama
    model: nomic-embed-text
    base_url: http://ollama.internal:11434
    api_key_env: MY_OLLAMA_PROXY_TOKEN
    dimensions: 1024
`).Memory.Embedder
	want := EmbedderConfig{Provider: "ollama", Model: "nomic-embed-text", BaseURL: "http://ollama.internal:11434", APIKeyEnv: "MY_OLLAMA_PROXY_TOKEN", Dimensions: 1024}
	if got != want {
		t.Errorf("embedder = %+v, want %+v", got, want)
	}
	got = mustLoadOn(t, embedderYAML, "    provider: openai\n    model: text-embedding-3-large\n").Memory.Embedder
	if want := (EmbedderConfig{Provider: "openai", Model: "text-embedding-3-large"}); got != want {
		t.Errorf("embedder = %+v, want %+v", got, want)
	}
}

// A base_url must be an absolute http(s) URL with a host. The bare "host:port"
// form is the one operators actually typo (url.Parse reads "localhost" as the
// scheme), and it would otherwise surface as a dial error on the first
// Memory.search rather than at boot. The shapes operators do use load.
func TestEmbedderConfig_BaseURLMustBeAnAbsoluteHTTPURL(t *testing.T) {
	const head = embedderYAML + "    provider: ollama\n    model: nomic-embed-text\n"
	refuseTexts(t, head, [][2]string{
		{`    base_url: "localhost:11434"`, "memory.embedder.base_url"},
		{`    base_url: "ollama.internal"`, "memory.embedder.base_url"},
		{`    base_url: "file:///etc/passwd"`, "memory.embedder.base_url"},
		{`    base_url: "ftp://ollama.internal:11434"`, "memory.embedder.base_url"},
		{`    base_url: "http://"`, "memory.embedder.base_url"},
		{"    dimensions: -1", "memory.embedder.dimensions must be >= 0"},
	})
	for _, ok := range []string{"http://localhost:11434", "http://127.0.0.1:11434", "http://ollama", "https://ollama.example.com", "https://gw.example.com/ollama"} {
		mustLoadOn(t, head, "    base_url: "+ok+"\n")
	}
	// A knob with no provider is refused rather than ignored: the block would
	// look configured while vector ops kept refusing embedder_not_configured.
	refuseTexts(t, embedderYAML, [][2]string{
		{"    base_url: http://localhost:11434", "memory.embedder: provider is required"},
		{"    api_key_env: MY_EMBED_KEY", "memory.embedder: provider is required"},
		{"    dimensions: 1024", "memory.embedder: provider is required"},
	})
}

// A service block naming a models: alias gets the concrete model, and the
// alias's provider when it names none. An explicit provider still wins, exactly
// as for an agent.
func TestExpandServiceModel_ResolvesAModelsAlias(t *testing.T) {
	c := &Config{Models: map[string]ModelRef{
		"local-embedding": {Provider: "ollama-local", Model: "bge-m3:latest"},
		"newest-qwen":     {Provider: "ollama-local", ModelPattern: "qwen3*"},
	}}
	for _, tc := range []struct{ provider, model, wantP, wantM string }{
		{"", "local-embedding", "ollama-local", "bge-m3:latest"},
		{"ollama", "local-embedding", "ollama", "bge-m3:latest"}, // explicit provider wins
		{"ollama-local", "nomic-embed-text", "ollama-local", "nomic-embed-text"},
	} {
		p, m, err := c.ExpandServiceModel("memory.embedder", tc.provider, tc.model)
		if err != nil || p != tc.wantP || m != tc.wantM {
			t.Errorf("(%q,%q) = (%q,%q,%v), want (%q,%q)", tc.provider, tc.model, p, m, err, tc.wantP, tc.wantM)
		}
	}
	_, _, err := c.ExpandServiceModel("memory.embedder", "", "newest-qwen")
	wantError(t, err, "memory.embedder.model", "model_pattern")
}

// The operator's own shape: every model name kept in one models: map, and the
// memory blocks naming the aliases alone. It must LOAD (the provider comes from
// the alias), and each block counts as declared.
func TestServiceBlocks_LoadWithAnAliasAndNoProvider(t *testing.T) {
	const models = yamlDefaults + "models:\n  local-medium: { provider: ollama, model: qwen3.6:latest }\n  local-embedding: { provider: ollama, model: bge-m3:latest }\n  newest: { provider: ollama, model_pattern: \"qwen3*\" }\nmemory:\n"
	m := mustLoadOn(t, models, "  embedder: { model: local-embedding }\n  reranker: { model: local-medium }\n  unit_generator: { model: local-medium, effort: low }\n").Memory
	if !m.Reranker.Configured() || !m.UnitGenerator.Configured() {
		t.Errorf("blocks naming only an alias: reranker declared %v, unit generator %v", m.Reranker.Configured(), m.UnitGenerator.Configured())
	}
	refuseOn(t, models, "  reranker: { model: newest }\n", "memory.reranker.model", "model_pattern")
}

const classifierYAML = yamlDefaults + "memory:\n  classifier:\n"

// The block loads as written, and an unset threshold takes its default. The
// concept ranking fallback is off unless its own block is there.
func TestClassifierConfig_LoadsBothModelsAndTheThresholds(t *testing.T) {
	const models = `
    decision: { provider: ollama-local, model: nimble, timeout_ms: 5000 }
    chat: { provider: ollama-local, model: qwen3.6:latest, effort: low, context_tokens: 16384 }
    min_probability: 0.7
`
	cc := mustLoadOn(t, classifierYAML, models).Memory.Classifier
	if !cc.Configured() || cc.Decision.Model != "nimble" || cc.Decision.TimeoutMs != 5000 || cc.Chat.Effort != "low" || cc.Chat.ContextTokens != 16384 {
		t.Errorf("classifier = %+v", cc)
	}
	if cc.EffectiveMinProbability() != 0.7 || cc.EffectiveMinMargin() != DefaultClassifierMinMargin {
		t.Errorf("thresholds = %v / %v", cc.EffectiveMinProbability(), cc.EffectiveMinMargin())
	}
	if cc.ConceptFallback.Enabled() {
		t.Errorf("no concept_fallback block, yet the fallback is on: %+v", cc.ConceptFallback)
	}
	cf := mustLoadOn(t, classifierYAML, models+"    concept_fallback: { min_probability: 0.3, min_margin: 0.1 }\n").Memory.Classifier.ConceptFallback
	if !cf.Enabled() || cf.MinProbability != 0.3 || cf.MinMargin != 0.1 {
		t.Errorf("concept_fallback = %+v", cf)
	}
}

// Without the blocks nothing runs: there is no default model to fall back to.
func TestMemoryModelBlocks_AbsentMeanNoModel(t *testing.T) {
	m := mustLoadYAML(t, yamlDefaults).Memory
	if m.Classifier.Configured() || m.Reranker.Configured() || m.UnitGenerator.Configured() {
		t.Errorf("no blocks, yet configured: %+v", m)
	}
}

// A half-written block fails LOAD, naming the field, rather than as a model
// step that silently never runs.
func TestClassifierConfig_RejectsAnIncompleteOrInvalidBlock(t *testing.T) {
	refuseTexts(t, classifierYAML+"    ", [][2]string{
		{"min_probability: 0.5", "memory.classifier: name a decision model, a chat model, or both"},
		{"decision: { model: nimble }", "memory.classifier.decision: provider is required"},
		{"chat: { provider: ollama-local }", "memory.classifier.chat: model is required"},
		{"chat: { provider: p, model: m, timeout_ms: -1 }", "memory.classifier.chat.timeout_ms must be >= 0"},
		{"chat: { provider: p, model: m, effort: max }", `memory.classifier.chat.effort: "max"`},
		{"chat: { provider: p, model: m, base_url: gpu:11434 }", "memory.classifier.chat.base_url"},
		{"decision: { provider: p, model: m, effort: low }", "memory.classifier.decision.effort does not apply to a decision model"},
		{"decision: { provider: p, model: m, context_tokens: 8192 }", "memory.classifier.decision.context_tokens does not apply"},
		{"chat: { provider: p, model: m }\n    min_probability: 1.5", "memory.classifier.min_probability must be"},
		{"chat: { provider: p, model: m }\n    min_margin: -0.1", "memory.classifier.min_margin must be"},
		{"decision: { provider: p, model: m }\n    concept_fallback: { min_margin: 0.1 }", "memory.classifier.concept_fallback.min_probability must be above 0"},
		{"decision: { provider: p, model: m }\n    concept_fallback: { min_probability: 0.7, min_margin: 0.1 }", "memory.classifier.concept_fallback.min_probability must not exceed memory.classifier.min_probability"},
		{"decision: { provider: p, model: m }\n    min_probability: 0.5\n    concept_fallback: { min_probability: 0.55 }", "memory.classifier.concept_fallback.min_probability must not exceed"},
		{"decision: { provider: p, model: m }\n    concept_fallback: { min_probability: 0.3, min_margin: -0.1 }", "memory.classifier.concept_fallback.min_margin"},
		{"chat: { provider: p, model: m }\n    concept_fallback: { min_probability: 0.3 }", "memory.classifier.concept_fallback applies to the decision model"},
	})
}

const rerankerYAML = yamlDefaults + "memory:\n  reranker:\n    "

// TestRerankerConfig_LoadsFromYaml — every field of the memory.reranker block
// round-trips off the yaml.
func TestRerankerConfig_LoadsFromYaml(t *testing.T) {
	cfg := mustLoadOn(t, rerankerYAML, `provider: ollama-local
    model: qwen3.6:latest
    base_url: http://gpu.internal:11434
    api_key_env: MY_RERANK_TOKEN
    timeout_ms: 20000
    effort: low
    context_tokens: 32768
`)
	want := RerankerConfig{
		Provider: "ollama-local", Model: "qwen3.6:latest",
		BaseURL: "http://gpu.internal:11434", APIKeyEnv: "MY_RERANK_TOKEN",
		TimeoutMs: 20000, Effort: "low", ContextTokens: 32768,
	}
	if !reflect.DeepEqual(cfg.Memory.Reranker, want) {
		t.Errorf("reranker = %+v, want %+v", cfg.Memory.Reranker, want)
	}
	if !cfg.Memory.Reranker.Configured() {
		t.Error("a declared reranker must report Configured")
	}
}

// A half-written block fails LOAD, naming the field, rather than surfacing as a
// rerank that silently never happens.
func TestRerankerConfig_RejectsAnIncompleteOrInvalidBlock(t *testing.T) {
	refuseTexts(t, rerankerYAML, [][2]string{
		{"model: m", "memory.reranker: provider is required"},
		{"provider: ollama-local", "memory.reranker: model is required"},
		{"provider: p\n    model: m\n    timeout_ms: -1", "memory.reranker.timeout_ms"},
		{"provider: p\n    model: m\n    context_tokens: -5", "memory.reranker.context_tokens"},
		{"provider: p\n    model: m\n    effort: max", "memory.reranker.effort"},
		{"provider: p\n    model: m\n    base_url: gpu.internal:11434", "memory.reranker.base_url"},
		{"provider: p\n    model: m\n    kind: pointwise", "memory.reranker.kind"},
		{"provider: p\n    model: m\n    sources: [documents, memories]", "memory.reranker.sources"},
		// A decision call has no reasoning to switch off and no window to request: a
		// copied listwise block must fail, not look configured while ignored.
		{"kind: decision\n    provider: p\n    model: m\n    effort: low", "memory.reranker.effort does not apply to kind: decision"},
		{"kind: decision\n    provider: p\n    model: m\n    context_tokens: 16384", "memory.reranker.context_tokens does not apply to kind: decision"},
	})
}

// An unset kind is the listwise rerank every existing deployment runs, and
// unset sources reorder documents only (the rule it shipped with). A decision
// block without the listwise-only fields loads.
func TestRerankerConfig_KindAndSourcesDefaults(t *testing.T) {
	for _, c := range []struct {
		body, kind string
		sources    []string
	}{
		{"", RerankerKindListwise, []string{"documents"}},
		{"kind: listwise\n    sources: [traces]", RerankerKindListwise, []string{"traces"}},
		{"kind: decision\n    timeout_ms: 30000\n    sources: [documents, facts, notes]", RerankerKindDecision, []string{"documents", "facts", "notes"}},
	} {
		r := mustLoadOn(t, rerankerYAML, "provider: ollama-local\n    model: m\n    "+c.body+"\n").Memory.Reranker
		if r.EffectiveKind() != c.kind || !reflect.DeepEqual(r.EffectiveSources(), c.sources) {
			t.Errorf("%q: kind %q, sources %v; want %q, %v", c.body, r.EffectiveKind(), r.EffectiveSources(), c.kind, c.sources)
		}
	}
}

// The per-agent block loads from yaml; a value outside the documented ranges
// [2,50] and [200,20000] fails LOAD naming the agent and field, and the ranges'
// own ends load.
func TestMemoryRerank_LoadsOnAnAgentAndIsBounded(t *testing.T) {
	const head = yamlDefaults + "agents:\n  reader:\n    memory_rerank: "
	mr := mustLoadOn(t, head, "{ enabled: true, candidates: 30 }\n").Agents["reader"].MemoryRerank
	if !mr.On() || mr.Candidates != 30 || mr.MaxChars != 0 {
		t.Errorf("memory_rerank = %+v", mr)
	}
	refuseTexts(t, head, [][2]string{
		{"{ candidates: 1 }", `agent "reader": memory_rerank.candidates 1 out of range [2,50]`},
		{"{ candidates: 51 }", `agent "reader": memory_rerank.candidates 51 out of range`},
		{"{ max_chars: 199 }", `agent "reader": memory_rerank.max_chars 199 out of range [200,20000]`},
		{"{ max_chars: 20001 }", `agent "reader": memory_rerank.max_chars 20001 out of range`},
	})
	for _, m := range []MemoryRerank{{Candidates: 2}, {Candidates: 50}, {MaxChars: 200}, {MaxChars: 20000}} {
		if err := m.Validate(); err != nil {
			t.Errorf("%+v: %v", m, err)
		}
	}
}

// TestMergeMemoryRerank_PerField — a set field wins, an unset one keeps the base;
// an explicit enabled:false switches a parent's rerank off.
func TestMergeMemoryRerank_PerField(t *testing.T) {
	on, off := true, false
	base := &MemoryRerank{Enabled: &on, Candidates: 20, MaxChars: 900}
	got := MergeMemoryRerank(base, &MemoryRerank{Candidates: 30})
	if !got.On() || got.Candidates != 30 || got.MaxChars != 900 {
		t.Errorf("merge = %+v", got)
	}
	if MergeMemoryRerank(base, &MemoryRerank{Enabled: &off}).On() {
		t.Error("enabled:false in the overlay must switch the rerank off")
	}
	if MergeMemoryRerank(nil, nil) != nil || MergeMemoryRerank(&MemoryRerank{}, nil) != nil {
		t.Error("nothing set must merge to nil (byte-stable hash)")
	}
	got.Candidates = 99
	if base.Candidates != 20 {
		t.Error("the merge aliased its base")
	}
}

// An unset block keeps the exact bands the pass used before they were
// configurable; an operator's calibrated pair loads, up to a merge band of 1.0
// (only an exact match merges).
func TestConsolidationBands_DefaultsAndConfiguredPairs(t *testing.T) {
	for _, c := range []struct {
		yaml           string
		merge, related float64
	}{
		{"", 0.95, 0.85},
		{"memory: { consolidation: { merge_threshold: 0.75, related_threshold: 0.5 } }", 0.75, 0.5},
		{"memory: { consolidation: { merge_threshold: 1.0, related_threshold: 0.9 } }", 1, 0.9},
	} {
		got := mustLoadOn(t, yamlDefaults, c.yaml).Memory.Consolidation
		if got.EffectiveMergeThreshold() != c.merge || got.EffectiveRelatedThreshold() != c.related {
			t.Errorf("%q: bands %v/%v, want %v/%v", c.yaml, got.EffectiveMergeThreshold(), got.EffectiveRelatedThreshold(), c.merge, c.related)
		}
	}
}

func TestConsolidationBands_RejectsInvertedAndOutOfRange(t *testing.T) {
	const mergeRange, relatedRange = "merge_threshold must be > 0 and <= 1", "related_threshold must be > 0 and <= 1"
	refuseTexts(t, yamlDefaults+"memory:\n  consolidation: ", [][2]string{
		{"{ merge_threshold: 0.5, related_threshold: 0.9 }", "related_threshold (0.9) must be < merge_threshold (0.5)"},
		{"{ merge_threshold: 0.9, related_threshold: 0.9 }", "must be < merge_threshold"},
		// Lowering merge alone below the DEFAULT related band inverts the two, the
		// realistic mistake (they calibrate the number they measured and leave the
		// other), so the message has to show the default it was compared against.
		{"{ merge_threshold: 0.80 }", "related_threshold (0.85) must be < merge_threshold (0.8)"},
		{"{ merge_threshold: 1.5, related_threshold: 0.5 }", mergeRange},
		{"{ merge_threshold: -0.5, related_threshold: 0.2 }", mergeRange},
		{"{ merge_threshold: 0.9, related_threshold: -0.2 }", relatedRange},
		{"{ merge_threshold: 0.9, related_threshold: 1.2 }", relatedRange},
		// yaml.v3 reads .nan as a float64 NaN, and every comparison against NaN is
		// false, so a naive range check (`merge <= 0 || merge > 1`) waves it
		// through and the consolidator's system prompt reads "similarity >= NaN".
		{"{ merge_threshold: .nan, related_threshold: 0.5 }", mergeRange},
		{"{ merge_threshold: 0.9, related_threshold: .nan }", relatedRange},
	})
}

const unitGeneratorYAML = yamlDefaults + "memory:\n  unit_generator:\n    provider: ollama\n    model: m\n    "

func TestUnitGeneratorConfig_TheDeepestSubtreeNamesTheKinds(t *testing.T) {
	g := mustLoadOn(t, unitGeneratorYAML, "subtrees: [{ path: /docs/policies }, { path: /docs/policies/faq, kinds: [questions] }]\n").Memory.UnitGenerator
	for path, want := range map[string][]string{
		"/docs/policies":            UnitKinds,
		"/docs/policies/leave":      UnitKinds,
		"/docs/policies/faq/hr":     {"questions"}, // the deepest subtree wins
		"/docs/policiesx/unrelated": nil,
	} {
		got, ok := g.SubtreeKinds(path)
		if ok != (want != nil) || !reflect.DeepEqual(got, want) {
			t.Errorf("SubtreeKinds(%q) = %v,%v, want %v", path, got, ok, want)
		}
	}
}

// /facts and /memory hold memory's own derived data; marking them would feed
// memory's output back into its input, so it fails LOAD rather than being
// silently skipped.
func TestUnitGeneratorConfig_NeverCoversTheMemoryTrees(t *testing.T) {
	refuseTexts(t, unitGeneratorYAML, [][2]string{
		{"subtrees: [{ path: /facts }]", `memory.unit_generator.subtrees[0].path "/facts" covers the memory trees`},
		{"subtrees: [{ path: /memory/ontology }]", "covers the memory trees"},
		{"subtrees: [{ path: / }]", "memory.unit_generator.subtrees[0].path"},
		{"subtrees: [{ path: docs }]", "must be an absolute Path-tree path"},
		{"subtrees: [{ path: /docs, kinds: [summaries] }]", "memory.unit_generator.subtrees[0].kinds"},
		{"effort: max", `memory.unit_generator.effort: "max" is not one of`},
	})
	for p, excluded := range map[string]bool{
		"/facts": true, "/facts/ada": true, "/memory": true, "/memory/tenant-root": true,
		"/factsheet": false, "/docs/memory": false, "/documents/facts": false,
	} {
		if UnitsExcludedPath(p) != excluded {
			t.Errorf("UnitsExcludedPath(%s) = %v, want %v", p, !excluded, excluded)
		}
	}
}
