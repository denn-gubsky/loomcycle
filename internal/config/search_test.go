package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/denn-gubsky/loomcycle/internal/search"
)

// TestValidate_SearchProviders covers the RFC BB config surface: the enabled
// set is checked against the known drivers, SearXNG needs a base_url, and both
// the global search_priority and each agent's search_providers must reference
// only enabled providers.
func TestValidate_SearchProviders(t *testing.T) {
	base := func(sp map[string]SearchProviderConfig, prio []string, agents map[string]AgentDef) *Config {
		return &Config{
			Defaults:        Defaults{Provider: "anthropic", Model: "x"},
			Concurrency:     Concurrency{MaxConcurrentRuns: 1},
			SearchProviders: sp,
			SearchPriority:  prio,
			Agents:          agents,
		}
	}

	if err := validate(base(
		map[string]SearchProviderConfig{"brave": {}, "serper": {}, "searxng": {BaseURL: "http://sx:8080"}},
		[]string{"serper", "brave", "searxng"}, nil)); err != nil {
		t.Errorf("valid search config rejected: %v", err)
	}

	cases := []struct {
		name    string
		cfg     *Config
		wantSub string
	}{
		{"unknown provider",
			base(map[string]SearchProviderConfig{"bing": {}}, nil, nil), "unknown provider"},
		{"searxng missing base_url",
			base(map[string]SearchProviderConfig{"searxng": {}}, nil, nil), "base_url is required"},
		{"priority references unconfigured",
			base(map[string]SearchProviderConfig{"brave": {}}, []string{"serper"}, nil), "not an enabled"},
		{"agent references unconfigured",
			base(map[string]SearchProviderConfig{"brave": {}}, nil,
				map[string]AgentDef{"r": {Tier: "middle", Tools: []string{"WebSearch"}, SearchProviders: []string{"exa"}}}),
			"not an enabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validate(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("got %v, want error containing %q", err, tc.wantSub)
			}
		})
	}

	// An agent that lists only enabled providers passes.
	ok := base(map[string]SearchProviderConfig{"brave": {}, "exa": {}}, []string{"brave"},
		map[string]AgentDef{"r": {Tier: "middle", Tools: []string{"WebSearch"}, SearchProviders: []string{"exa", "brave"}}})
	if err := validate(ok); err != nil {
		t.Errorf("agent with configured providers rejected: %v", err)
	}
}

// TestSearchHostKey maps each provider id to its env-derived operator key;
// keyless/unknown → "".
func TestSearchHostKey(t *testing.T) {
	c := &Config{Env: Env{BraveAPIKey: "b", SerperAPIKey: "s", ExaAPIKey: "e", TavilyAPIKey: "t"}}
	want := map[string]string{"brave": "b", "serper": "s", "exa": "e", "tavily": "t", "searxng": "", "nope": ""}
	for id, w := range want {
		if got := c.SearchHostKey(id); got != w {
			t.Errorf("SearchHostKey(%q) = %q, want %q", id, got, w)
		}
	}
}

// TestValidate_SearchProviderDefaults: search_providers.<id>.defaults decode
// from yaml, and a default the provider cannot apply, or an option outside its
// allowlist, fails config load (RFC HK §3.7).
func TestValidate_SearchProviderDefaults(t *testing.T) {
	var sp map[string]SearchProviderConfig
	if err := yaml.Unmarshal([]byte(`
searxng:
  base_url: "http://searxng:8080"
  defaults: { language: uk, provider_options: { engines: ["google news", "bing news"] } }
brave:
  defaults: { country: ALL, language: uk, ui_language: de-DE, safesearch: "off" }
`), &sp); err != nil {
		t.Fatal(err)
	}
	cfg := &Config{
		Defaults:        Defaults{Provider: "anthropic", Model: "x"},
		Concurrency:     Concurrency{MaxConcurrentRuns: 1},
		SearchProviders: sp,
	}
	if err := validate(cfg); err != nil {
		t.Fatalf("valid defaults rejected: %v", err)
	}
	if d := sp["searxng"].Defaults; d == nil || d.Language != "uk" || d.ProviderOptions["engines"] == nil {
		t.Fatalf("searxng defaults = %+v", d)
	}

	for name, tc := range map[string]struct {
		spc  SearchProviderConfig
		id   string
		want string
	}{
		"brave cannot apply UA": {SearchProviderConfig{Defaults: &search.Defaults{Country: "UA"}}, "brave", "brave cannot apply country"},
		"unknown option":        {SearchProviderConfig{Defaults: &search.Defaults{ProviderOptions: map[string]any{"goggle": "x"}}}, "brave", "goggle"},
		"bad common value":      {SearchProviderConfig{Defaults: &search.Defaults{Freshness: "hour"}}, "exa", "freshness"},
	} {
		c := &Config{
			Defaults:        Defaults{Provider: "anthropic", Model: "x"},
			Concurrency:     Concurrency{MaxConcurrentRuns: 1},
			SearchProviders: map[string]SearchProviderConfig{tc.id: tc.spc},
		}
		err := validate(c)
		if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "search_providers."+tc.id+".defaults") {
			t.Errorf("%s: err = %v, want one naming search_providers.%s.defaults and %q", name, err, tc.id, tc.want)
		}
	}
}
