package http

import (
	"context"
	"encoding/json"
	"flag"
	"os"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

var updateModelConfigViews = flag.Bool("update-model-config-views", false, "rewrite the Web UI's model-configuration fixture")

const modelConfigViewsFixture = "../../../web/src/pages/routing/views.fixture.json"

// The routing page merges a layer under edit itself, to show an edit before it
// is checked. This is what the server makes of the same layers;
// web/src/pages/routing/draft.test.ts holds the page's merge to it.
func TestModelConfig_TheWebUIsFixtureIsWhatTheServerAnswers(t *testing.T) {
	type view struct {
		Name      string                     `json:"name"`
		Layer     json.RawMessage            `json:"layer"`
		Inherited *connector.ModelConfigView `json:"inherited"`
		Effective *connector.ModelConfigView `json:"effective"`
	}
	var got []view
	for _, tc := range []struct{ name, deployment, layer string }{
		{"nothing changed", `{}`, `{}`},
		{"a library list", `{}`, `{"tiers":{"middle":["slow","fast"],"high":[{"provider":"secondary","model":"model-b"}]}}`},
		{"an alias that inherited lists name", `{}`, `{"models":{"fast":{"provider":"secondary","model":"model-c"},"mine":{"provider":"primary","model":"model-d"}}}`},
		{"a provider order over the deployment's lists", `{"tiers":{"middle":["slow","fast"]}}`, `{"provider_priority":["secondary","primary"]}`},
		{"a provider order beside a list", `{}`, `{"provider_priority":["secondary"],"tiers":{"middle":["slow"]}}`},
		{"a user tier's fields and one list", `{}`, `{"user_tiers":{"default":{"tiers":{"low":["slow"]},"fallback_on_error":true,"retry_attempts":0}}}`},
		{"a user tier's order over the deployment's list", `{"user_tiers":{"default":{"tiers":{"low":["slow"]}}}}`, `{"user_tiers":{"default":{"provider_priority":["primary"]}}}`},
		{"a new user tier", `{}`, `{"user_tiers":{"pro":{},"max":{"tiers":{"high":["slow"]}}}}`},
		{"hidden entries", `{}`, `{"hide":{"models":["slow"],"tiers":["high"]}}`},
		{"defaults and prices", `{}`, `{"defaults":{"model":"slow"},"pricing":{"models":{"primary/model-a":{"input":1,"output":2}}}}`},
		{"prices in the tenant's currency", `{}`, `{"pricing":{"currency":"EUR","models":{"primary/model-a":{"input":1},"primary/model-b":{"input":2,"currency":"PLN"}}}}`},
		{"an alias that a list names beside its provider", `{}`, `{"models":{"same":{"provider":"secondary","model":"model-c"}}}`},
		{"a name beside a provider", `{}`, `{"tiers":{"low":[{"provider":"secondary","model":"any"},{"provider":"primary","model":"model-z"}]}}`},
		{"a provider of its own", `{}`, `{"providers":{"gateway":{"driver":"openai","base_url":"https://llm.acme.example/v1"}},"tiers":{"middle":[{"provider":"gateway","model":"llama"}]},"user_tiers":{"pro":{}}}`},
		{"an alias pointed at a provider of its own", `{}`, `{"providers":{"gateway":{"driver":"openai","base_url":"https://llm.acme.example/v1"}},"models":{"fast":{"provider":"gateway","model":"llama"}}}`},
		{"a speech alias on another model", `{}`, `{"models":{"voice":{"provider":"secondary","model":"tts-2","kind":"synthesizer"}}}`},
		{"over the deployment's entries", `{"models":{"extra":{"provider":"primary","model":"model-e"}},"tiers":{"high":["extra"]}}`, `{"models":{"extra":{"provider":"secondary","model":"model-f"}}}`},
	} {
		srv, _, _ := tenantModelsServer(t)
		cfg := srv.cfg()
		cfg.Models = map[string]config.ModelRef{
			"fast": {Provider: "primary", Model: "model-a"}, "slow": {Provider: "secondary", Model: "model-b"}, "any": {Model: "model-any"}, "voice": {Provider: "primary", Model: "tts-1", Kind: config.ModelKindSynthesizer}, "same": {Provider: "primary", Model: "model-s"},
		}
		cfg.Tiers = map[string][]config.TierCandidate{
			"middle": {{Model: "fast"}, {Provider: "secondary", Model: "model-b"}},
			"high":   {{Model: "slow"}, {Provider: "secondary", Model: "any"}},
		}
		cfg.Tiers["low"] = []config.TierCandidate{{Provider: "primary", Model: "same"}}
		cfg.Pricing = config.PricingConfig{Currency: "USD", Models: map[string]config.ModelPrice{"primary/model-s": {Input: 3, Output: 4}}}
		cfg.UserTiers["default"] = config.UserTier{ProviderPriority: []string{"primary", "secondary"}, RetryAttempts: 2,
			Tiers: map[string][]config.TierCandidate{"low": {{Model: "fast"}}}}
		cfg.ProviderPriority = []string{"primary", "secondary"}
		if err := srv.ModelConfigManager().SetPolicy(context.Background(), "acme", []byte(`{"own_providers":true}`), "ops"); err != nil {
			t.Fatal(err)
		}
		setModels(t, srv, store.ModelConfigDeployment, "", tc.deployment)
		setModels(t, srv, store.ModelConfigTenant, "acme", tc.layer)
		res, err := srv.ModelConfig(context.Background(), connector.ModelConfigRequest{Op: "get", Tenant: "acme"})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(res.Problems) > 0 {
			t.Errorf("%s: %+v; the fixture is for layers that work", tc.name, res.Problems)
		}
		got = append(got, view{tc.name, res.Layer, res.Inherited, res.Effective})
	}
	raw, err := json.MarshalIndent(got, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	raw = append(raw, '\n')
	if *updateModelConfigViews {
		if err := os.WriteFile(modelConfigViewsFixture, raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(modelConfigViewsFixture)
	if err != nil {
		t.Fatal(err)
	}
	if string(want) != string(raw) {
		t.Errorf("the server merges differently than %s records: rewrite it with -update-model-config-views and make web/src/pages/routing/draft.ts agree", modelConfigViewsFixture)
	}
}
