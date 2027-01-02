package config

import (
	"testing"
)

// RFC BB and RFC HK §3.7: the enabled providers are ones this binary has, the
// global order and each agent's list name only enabled ones, and a default a
// provider cannot apply is refused.
func TestValidate_SearchProviders(t *testing.T) {
	const agent = "agents: { r: { tier: middle, tools: [WebSearch], search_providers: "
	for _, c := range []struct {
		name, yaml string
		wants      []string
	}{
		{"ordered, and narrowed for an agent", "search_providers: { brave: {}, serper: {}, exa: {}, searxng: { base_url: \"http://sx:8080\" } }\nsearch_priority: [serper, brave, searxng]\n" + agent + "[exa, brave] } }\n", nil},
		{"defaults a provider can apply", `search_providers:
  searxng: { base_url: "http://searxng:8080", defaults: { language: uk, provider_options: { engines: [google news, bing news] } } }
  brave: { defaults: { country: ALL, language: uk, ui_language: de-DE, safesearch: "off" } }
`, nil},
		{"an unknown provider", "search_providers: { bing: {} }\n", []string{"unknown provider"}},
		{"searxng with no base_url", "search_providers: { searxng: {} }\n", []string{"base_url is required"}},
		{"an order naming one that is not enabled", "search_providers: { brave: {} }\nsearch_priority: [serper]\n", []string{"search_priority", "not an enabled"}},
		{"an agent naming one that is not enabled", "search_providers: { brave: {} }\n" + agent + "[exa] } }\n", []string{`"r"`, "not an enabled"}},
		{"a country brave cannot apply", "search_providers: { brave: { defaults: { country: UA } } }\n", []string{"search_providers.brave.defaults", "brave cannot apply country"}},
		{"an option off the provider's allowlist", "search_providers: { brave: { defaults: { provider_options: { goggle: x } } } }\n", []string{"search_providers.brave.defaults", "goggle"}},
		{"a freshness that is none", "search_providers: { exa: { defaults: { freshness: hour } } }\n", []string{"search_providers.exa.defaults", "freshness"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.wants != nil {
				refuseYAML(t, yamlDefaults+c.yaml, c.wants...)
				return
			}
			mustLoadYAML(t, yamlDefaults+c.yaml)
		})
	}
	d := mustLoadYAML(t, yamlDefaults+"search_providers: { searxng: { base_url: \"http://s\", defaults: { language: uk, provider_options: { engines: [bing news] } } } }\n").SearchProviders["searxng"].Defaults
	if d == nil || d.Language != "uk" || d.ProviderOptions["engines"] == nil {
		t.Errorf("searxng defaults = %+v, want the yaml's", d)
	}
}

// Each provider's own operator key; none for a keyless or unknown one.
func TestSearchHostKey(t *testing.T) {
	c := &Config{Env: Env{BraveAPIKey: "b", SerperAPIKey: "s", ExaAPIKey: "e", TavilyAPIKey: "t"}}
	for id, want := range map[string]string{"brave": "b", "serper": "s", "exa": "e", "tavily": "t", "searxng": "", "nope": ""} {
		if got := c.SearchHostKey(id); got != want {
			t.Errorf("SearchHostKey(%q) = %q, want %q", id, got, want)
		}
	}
}
