package config

import (
	"reflect"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestProviders_UnmarshalYAML locks the RFC BF `providers:` block round-trip:
// every field (driver/dialect/base_url/api_key_env/max_concurrent/options/
// capabilities) parses into ProviderConfig, and the pointer capability fields
// distinguish an explicit false from an unset field.
func TestProviders_UnmarshalYAML(t *testing.T) {
	var doc struct {
		Providers map[string]ProviderConfig `yaml:"providers"`
	}
	src := "providers:\n" +
		"  ollama-local:\n" +
		"    driver: ollama\n" +
		"    dialect: ollama-chat\n" +
		"    base_url: http://localhost:11434\n" +
		"    max_concurrent: 4\n" +
		"    options:\n" +
		"      num_ctx: 131072\n" +
		"      num_gpu: 99\n" +
		"    capabilities:\n" +
		"      supports_vision: false\n" +
		"      max_context_tokens: 131072\n" +
		"  anthropic:\n" +
		"    driver: anthropic\n" +
		"    api_key_env: ANTHROPIC_API_KEY\n"
	if err := yaml.Unmarshal([]byte(src), &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	// An explicit false is a non-nil pointer, distinct from unset: the reason the
	// capability overrides are pointers.
	want := map[string]ProviderConfig{
		"ollama-local": {Driver: "ollama", Dialect: "ollama-chat", BaseURL: "http://localhost:11434", MaxConcurrent: 4,
			Options:      map[string]any{"num_ctx": 131072, "num_gpu": 99},
			Capabilities: &CapabilityOverride{SupportsVision: boolPtr(false), MaxContextTokens: intPtr(131072)}},
		"anthropic": {Driver: "anthropic", APIKeyEnv: "ANTHROPIC_API_KEY"},
	}
	if !reflect.DeepEqual(doc.Providers, want) {
		t.Errorf("providers = %+v, want %+v", doc.Providers, want)
	}
}

// providersCfg is the smallest config validate() accepts around a providers map.
func providersCfg(p map[string]ProviderConfig) *Config {
	return &Config{
		Defaults:    Defaults{Provider: "anthropic", Model: "x"},
		Concurrency: Concurrency{MaxConcurrentRuns: 1},
		Providers:   p,
	}
}

// Each entry needs a registered driver (drivers_registry_test.go registers the
// real ones), a dialect that driver speaks when one is written, and no negative
// cap. No block at all stays valid.
func TestValidate_Providers(t *testing.T) {
	for _, c := range []struct {
		name string
		p    map[string]ProviderConfig
		want string // "" = accepted
	}{
		{"absent", nil, ""},
		{"two drivers", map[string]ProviderConfig{"anthropic": {Driver: "anthropic"}, "ol": {Driver: "ollama", MaxConcurrent: 8, Options: map[string]any{"num_ctx": 131072}}}, ""},
		{"the driver's canonical dialect", map[string]ProviderConfig{"anthropic": {Driver: "anthropic", Dialect: "anthropic-messages"}}, ""},
		{"empty driver", map[string]ProviderConfig{"bad": {}}, "driver is required"},
		{"negative max_concurrent", map[string]ProviderConfig{"bad": {Driver: "openai", MaxConcurrent: -1}}, "max_concurrent must be >= 0"},
		{"unknown driver", map[string]ProviderConfig{"bad": {Driver: "not-a-driver"}}, "unknown driver"},
		{"another driver's dialect", map[string]ProviderConfig{"bad": {Driver: "anthropic", Dialect: "openai-chat"}}, "does not speak dialect"},
	} {
		t.Run(c.name, func(t *testing.T) { checkRefusal(t, validate(providersCfg(c.p)), c.want) })
	}
}

// A provider the operator declares under its own id is a valid reference
// wherever a built-in one is (RFC BF P2a); an undeclared id is refused: the
// built-in floor plus the declared set is the ceiling. An alias with no
// provider is left to the pin or tier that names it.
func TestValidate_AProviderReferenceMustBeBuiltInOrDeclared(t *testing.T) {
	const unknown = `unknown provider "ghost"`
	alias := func(provider string) func(*Config) {
		return func(c *Config) { c.Models = map[string]ModelRef{"a": {Provider: provider, Model: "qwen"}} }
	}
	for _, c := range []struct {
		name string
		set  func(*Config)
		want string
	}{
		{"declared, everywhere", func(c *Config) {
			c.ProviderPriority = []string{"my-vllm", "anthropic"}
			c.Tiers = map[string][]TierCandidate{"middle": {{Provider: "my-vllm", Model: "qwen"}}}
			c.Agents = map[string]AgentDef{"a": {Provider: "my-vllm", Model: "qwen"}}
		}, ""},
		{"undeclared, in provider_priority", func(c *Config) { c.ProviderPriority = []string{"ghost"} }, unknown},
		{"built in, on an alias", alias("anthropic"), ""},
		{"declared, on an alias", alias("my-vllm"), ""},
		{"none, on an alias", alias(""), ""},
		{"undeclared, on an alias", alias("ghost"), unknown},
	} {
		t.Run(c.name, func(t *testing.T) {
			cfg := providersCfg(map[string]ProviderConfig{"my-vllm": {Driver: "openai", BaseURL: "http://vllm.local", APIKeyEnv: "MY_VLLM_KEY"}})
			c.set(cfg)
			checkRefusal(t, validate(cfg), c.want)
		})
	}
}
