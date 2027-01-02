package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func writeYAML(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	return p
}

// The one recursive merge rule of config layers (RFC AN §3): mappings merge by
// key, anything else is replaced by the later layer. Only a value that was
// replaced by a different one is an override, which a strict load refuses.
func TestMergeConfigFiles_MergesMappingsAndReplacesTheRest(t *testing.T) {
	list := func(s ...any) []any { return s }
	for _, c := range []struct {
		name, base, over string
		want             map[string]any
		overrides        []string // the keys replaced, in any order
	}{
		{"a scalar is replaced", "listen_addr: a", "listen_addr: b",
			map[string]any{"listen_addr": "b"}, []string{"listen_addr"}},
		{"the same value again is no override", "listen_addr: a", "listen_addr: a",
			map[string]any{"listen_addr": "a"}, nil},
		{"a mapping merges by key", "defaults: { model: base, effort: low }", "defaults: { model: over }",
			map[string]any{"defaults": map[string]any{"model": "over", "effort": "low"}}, []string{"defaults.model"}},
		{"an entry merges field by field, and a new one is added",
			"agents: { doc: { system_prompt: base, tier: middle } }", "agents: { doc: { system_prompt: over }, guru: { tier: high } }",
			map[string]any{"agents": map[string]any{
				"doc":  map[string]any{"system_prompt": "over", "tier": "middle"},
				"guru": map[string]any{"tier": "high"},
			}}, []string{"agents.doc.system_prompt"}},
		{"a sequence is replaced whole", "provider_priority: [deepseek, openai]", "provider_priority: [anthropic]",
			map[string]any{"provider_priority": list("anthropic")}, []string{"provider_priority"}},
		// RFC AQ §3: a tagged sequence composes, on purpose, so it is no override.
		{"!prepend puts its items in front", "provider_priority: [deepseek, openai]", "provider_priority: !prepend [anthropic]",
			map[string]any{"provider_priority": list("anthropic", "deepseek", "openai")}, nil},
		{"!prepend moves an item up, keeping the first of two", "provider_priority: [deepseek, anthropic]", "provider_priority: !prepend [anthropic]",
			map[string]any{"provider_priority": list("anthropic", "deepseek")}, nil},
		{"!append puts them behind, keeping the first of two", "provider_priority: [deepseek, openai]", "provider_priority: !append [openai, ollama]",
			map[string]any{"provider_priority": list("deepseek", "openai", "ollama")}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			got, overrides, err := mergeConfigFiles([]string{writeYAML(t, dir, "base.yaml", c.base+"\n"), writeYAML(t, dir, "over.yaml", c.over+"\n")})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("merged = %v, want %v", got, c.want)
			}
			if len(overrides) != len(c.overrides) {
				t.Errorf("overrides = %q, want %q", overrides, c.overrides)
			}
			for _, key := range c.overrides {
				if !strings.Contains(strings.Join(overrides, "\n"), key) {
					t.Errorf("overrides = %q, want one for %s", overrides, key)
				}
			}
		})
	}
}

// The headline of RFC AN: a bundle brings its agent, and the operator's file,
// which comes last, decides the routing it runs on.
func TestLoad_ABundleRunsOnTheOperatorsRouting(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(
		writeYAML(t, dir, "bundle.yaml", "agents: { doc-manager: { system_prompt: manage documents, tier: middle } }\n"),
		writeYAML(t, dir, "operator.yaml", `defaults: { model: op-model }
provider_priority: [mock]
tiers: { middle: [{ provider: mock, model: mock-model }] }
agents: { code-guru: { system_prompt: review code } }
`))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"doc-manager", "code-guru"} {
		if _, ok := cfg.Agents[name]; !ok {
			t.Errorf("no agent %s in the merged config", name)
		}
	}
	if cfg.Defaults.Model != "op-model" || !reflect.DeepEqual(cfg.ProviderPriority, []string{"mock"}) {
		t.Errorf("defaults.model %q, provider_priority %v; want the operator's", cfg.Defaults.Model, cfg.ProviderPriority)
	}
}

// LOOMCYCLE_CONFIG_STRICT=1 makes an override fatal; without it the last layer
// wins and the load warns. A composed sequence is no override in either.
func TestLoad_StrictRefusesAnOverride(t *testing.T) {
	dir := t.TempDir()
	m1 := writeYAML(t, dir, "m1.yaml", "defaults: { model: m1 }\nprovider_priority: [deepseek]\n")
	m2 := writeYAML(t, dir, "m2.yaml", "defaults: { model: m2 }\n")
	prepend := writeYAML(t, dir, "prepend.yaml", "provider_priority: !prepend [anthropic]\n")

	cfg, err := Load(m1, m2)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Defaults.Model != "m2" || !warned(cfg, "defaults.model") {
		t.Errorf("model %q, warnings %q; want m2 and a warning for defaults.model", cfg.Defaults.Model, cfg.Warnings)
	}

	t.Setenv("LOOMCYCLE_CONFIG_STRICT", "1")
	_, err = Load(m1, m2)
	wantError(t, err, "STRICT", "defaults.model")
	cfg, err = Load(m1, prepend)
	if err != nil {
		t.Fatalf("a strict load of a composed sequence: %v", err)
	}
	if want := []string{"anthropic", "deepseek"}; !reflect.DeepEqual(cfg.ProviderPriority, want) {
		t.Errorf("provider_priority = %v, want %v", cfg.ProviderPriority, want)
	}
}

// Each layer's ${ENV} expands in its own text, before the merge.
func TestLoad_ExpandsEnvInEachLayer(t *testing.T) {
	t.Setenv("LOOMCYCLE_TEST_PROVIDER", "mock")
	dir := t.TempDir()
	cfg, err := Load(
		writeYAML(t, dir, "f1.yaml", "defaults: { model: m }\n"),
		writeYAML(t, dir, "f2.yaml", "provider_priority: [\"${LOOMCYCLE_TEST_PROVIDER}\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(cfg.ProviderPriority, []string{"mock"}) {
		t.Errorf("provider_priority = %v, want the variable's value", cfg.ProviderPriority)
	}
}

// The tag reaches the decoded config on a nested sequence too.
func TestLoad_PrependOnATiersCandidates(t *testing.T) {
	dir := t.TempDir()
	cfg, err := Load(
		writeYAML(t, dir, "base.yaml", `models:
  deepseek-pro: { provider: deepseek, model: deepseek-v4-pro }
  oauth-sonnet: { provider: anthropic-oauth-dev, model: claude-sonnet-4-6 }
tiers: { middle: [deepseek-pro] }
`),
		writeYAML(t, dir, "over.yaml", "tiers: { middle: !prepend [oauth-sonnet] }\n"))
	if err != nil {
		t.Fatal(err)
	}
	// A bare alias is a candidate with a model and no provider yet.
	if want := []TierCandidate{{Model: "oauth-sonnet"}, {Model: "deepseek-pro"}}; !reflect.DeepEqual(cfg.Tiers["middle"], want) {
		t.Errorf("tiers.middle = %+v, want %+v", cfg.Tiers["middle"], want)
	}
}

// A layer is a file or bytes in memory (an embedded preset, RFC AQ), and the
// two mix. Relative paths resolve against the file's directory; with no file
// there is none.
func TestLoadLayers_TakesFilesAndBytes(t *testing.T) {
	dir := filepath.Clean(t.TempDir()) // as the load reports it
	file := writeYAML(t, dir, "operator.yaml", "provider_priority: [deepseek]\n")
	preset := Layer{Name: "base", Data: []byte("provider_priority: [anthropic, openai]\nmodels: { m: { provider: anthropic, model: claude-sonnet-4-6 } }\n")}
	for _, c := range []struct {
		name      string
		load      func() (*Config, error)
		priority  []string
		models    int
		configDir string
	}{
		{"a preset alone", func() (*Config, error) { return LoadLayers(preset) }, []string{"anthropic", "openai"}, 1, ""},
		{"a file over a preset", func() (*Config, error) { return LoadLayers(preset, Layer{Name: file}) }, []string{"deepseek"}, 1, dir},
		{"a file alone", func() (*Config, error) { return LoadLayers(Layer{Name: file}) }, []string{"deepseek"}, 0, dir},
		{"the same file through Load", func() (*Config, error) { return Load(file) }, []string{"deepseek"}, 0, dir},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := c.load()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.ProviderPriority, c.priority) || len(cfg.Models) != c.models {
				t.Errorf("provider_priority %v and %d models, want %v and %d", cfg.ProviderPriority, len(cfg.Models), c.priority, c.models)
			}
			if cfg.configDir != c.configDir {
				t.Errorf("configDir = %q, want %q", cfg.configDir, c.configDir)
			}
		})
	}
}

const includeTestBase = "defaults: {provider: mock}\nmodels:\n  m: {provider: mock, model: mock-1}\n"

// include: in an embedded preset and presets: in the primary file select
// layers. The layer assembly has read them, and the merge drops them: they are
// not settings, so they neither warn as an override nor stop a strict load.
func TestLoadLayers_DropsTheKeysThatSelectLayers(t *testing.T) {
	t.Setenv("LOOMCYCLE_CONFIG_STRICT", "1")
	cfg, err := LoadLayers(
		Layer{Name: "base", Data: []byte(includeTestBase), Embedded: true},
		Layer{Name: "top", Data: []byte("include: [base]\nmodels:\n  n: {provider: mock, model: mock-2}\n"), Embedded: true},
		Layer{Name: "top2", Data: []byte("include: [top, base]\n"), Embedded: true},
		Layer{Name: "operator.yaml", Data: []byte("presets: [top2]\nmodels:\n  o: {provider: mock, model: mock-3}\n"), Primary: true,
			Warnings: []string{"said by the assembler"}},
	)
	if err != nil {
		t.Fatalf("LoadLayers: %v", err)
	}
	if cfg.Models["m"].Model != "mock-1" || cfg.Models["n"].Model != "mock-2" || cfg.Models["o"].Model != "mock-3" {
		t.Errorf("models = %+v, want every layer's alias", cfg.Models)
	}
	if warned(cfg, "include") || warned(cfg, "presets") {
		t.Errorf("a key that selects layers leaked into a warning: %q", cfg.Warnings)
	}
	if !warned(cfg, "said by the assembler") {
		t.Errorf("warnings %q lack the one the assembler attached to the layer", cfg.Warnings)
	}
}

// Anywhere else the two keys are refused. The schema drops an unknown top-level
// key, so without this `include: [base]` would load nothing and say nothing.
func TestLoadLayers_RefusesALayerSelectingKeyOutOfPlace(t *testing.T) {
	dir := t.TempDir()
	base := Layer{Name: "base", Data: []byte(includeTestBase), Embedded: true}
	plain := Layer{Name: writeYAML(t, dir, "plain.yaml", includeTestBase)}
	including := Layer{Name: writeYAML(t, dir, "including.yaml", "include: [base]\n"+includeTestBase)}
	presets := []byte("presets: [base]\n" + includeTestBase)
	for _, c := range []struct {
		name   string
		layers []Layer
		wants  []string
	}{
		{"include: in a file alone", []Layer{including}, []string{"include:", "LOOMCYCLE_PRESETS"}},
		{"include: in a file over a preset", []Layer{base, including}, []string{"include:", "LOOMCYCLE_PRESETS"}},
		{"include: in a file under another", []Layer{including, plain}, []string{"include:", "LOOMCYCLE_PRESETS"}},
		{"include: in an operator's bytes", []Layer{base, {Name: "operator", Data: []byte("include: [base]\n")}}, []string{"include:", "LOOMCYCLE_PRESETS"}},
		{"presets: in an embedded unit", []Layer{{Name: "unit", Data: presets, Embedded: true}}, []string{"presets:"}},
		{"presets: in another operator layer", []Layer{base, {Name: "extra.yaml", Data: presets}}, []string{"presets:"}},
		{"presets: in the primary file and another", []Layer{{Name: "extra.yaml", Data: presets}, {Name: "operator.yaml", Data: []byte("presets: [base]\n"), Primary: true}}, []string{"presets:"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadLayers(c.layers...)
			wantError(t, err, c.wants...)
		})
	}
}

// TestLoadLayers_EnvRefusalsReportInLoadOrder pins which bad environment value
// LoadLayers reports when several are wrong at once: the first one in the
// order the env blocks are read. An operator fixes them one boot at a time, so
// the order is what they see, and a reshuffle of the env blocks would change
// it silently. Each step clears the value just reported and expects the next.
func TestLoadLayers_EnvRefusalsReportInLoadOrder(t *testing.T) {
	bad := []struct {
		env, value, want string
		fixed            string // the value that clears it; "" unsets it
	}{
		{env: "LOOMCYCLE_AGENTS_ROOT", value: filepath.Join(t.TempDir(), "absent"), want: "agents discovery:"},
		{env: "LOOMCYCLE_PG_AUTOMIGRATE", value: "false", want: "LOOMCYCLE_PG_AUTOMIGRATE:"},
		{env: "LOOMCYCLE_AUDIT_STORE", value: "yes", want: "LOOMCYCLE_AUDIT_STORE:"},
		{env: "LOOMCYCLE_AUDIT_RETENTION_DAYS", value: "-1", want: "LOOMCYCLE_AUDIT_RETENTION_DAYS:"},
		{env: "LOOMCYCLE_ACL_LIVE", value: "yes", want: "LOOMCYCLE_ACL_LIVE:"},
		{env: "LOOMCYCLE_FILE_MAX_BYTES", value: "0", want: "LOOMCYCLE_FILE_MAX_BYTES:"},
		{env: "LOOMCYCLE_MCP_MAX_FRAME_BYTES", value: "-3", want: "LOOMCYCLE_MCP_MAX_FRAME_BYTES:"},
		{env: "LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES", value: "1e6", want: "LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES:"},
		{env: "LOOMCYCLE_EXTRACT_CONCURRENCY", value: "many", want: "LOOMCYCLE_EXTRACT_CONCURRENCY:"},
		{env: "LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT", value: "60", want: "LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT:"},
		{env: "LOOMCYCLE_BATCH_JOIN_TIMEOUT", value: "60", want: "LOOMCYCLE_BATCH_JOIN_TIMEOUT:"},
		{env: "LOOMCYCLE_A2A_TENANCY_ROUTING", value: "query", want: "LOOMCYCLE_A2A_TENANCY_ROUTING:"},
		{env: "LOOMCYCLE_REPLICA_ID", value: "bad id!", want: "LOOMCYCLE_REPLICA_ID:"},
		{env: "LOOMCYCLE_TRACE_URL_TEMPLATE", value: "https://trace.example/", want: "LOOMCYCLE_TRACE_URL_TEMPLATE:"},
	}
	// The A2A routing mode is only read when a server card turns A2A on.
	t.Setenv("LOOMCYCLE_A2A_SERVER_CARD", "card")
	for _, b := range bad {
		t.Setenv(b.env, b.value)
	}
	for _, b := range bad {
		_, err := LoadLayers(Layer{Name: "pin", Data: []byte("{}\n")})
		if err == nil || !strings.Contains(err.Error(), b.want) {
			t.Fatalf("with %s and every later bad value set: err = %v, want it to name %q", b.env, err, b.want)
		}
		t.Setenv(b.env, b.fixed)
	}
	if _, err := LoadLayers(Layer{Name: "pin", Data: []byte("{}\n")}); err != nil {
		t.Fatalf("every bad value cleared: err = %v, want nil", err)
	}
}
