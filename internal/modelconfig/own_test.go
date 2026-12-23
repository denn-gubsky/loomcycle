package modelconfig

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

const acmeGateway = `"driver":"openai","base_url":"https://llm.acme.example/v1","credential":"ACME_LLM_KEY"`

func ownFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	if err := f.m.SetPolicy(context.Background(), "acme", []byte(`{"own_providers":true,"providers":["openai"],"models":["model-*"]}`), "ops"); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestOwn_ATenantAddsAProviderAndUsesIt(t *testing.T) {
	f := ownFixture(t)
	// The policy's lists are about the operator's providers.
	f.patch(t, store.ModelConfigTenant, "acme", `{"providers":{"gateway":{`+acmeGateway+`}},
		"models":{"big":{"provider":"gateway","model":"llama-70b"}},"tiers":{"middle":["big",{"provider":"gateway","model":"qwen"}]},
		"pricing":{"models":{"gateway/qwen":{"input":1}}}}`)
	e := f.effective(t, f.m, "acme")
	if p, ok, err := e.Own("gateway"); !ok || err != nil || p.Credential != "ACME_LLM_KEY" {
		t.Errorf("%+v %v %v", p, ok, err)
	}
	if ps := e.Problems(); len(ps) > 0 {
		t.Errorf("problems: %+v", ps)
	}
	if got := e.Config.UserTiers["free"].ProviderPriority; !slices.Equal(got, []string{"gateway", "deepseek"}) {
		t.Errorf("the free user tier may use %v", got)
	}
	if got := f.conf.Load().UserTiers["free"].ProviderPriority; len(got) != 1 {
		t.Errorf("the operator's own order became %v", got)
	}
	if _, ok, err := e.Own("openai"); ok || err != nil {
		t.Errorf("the operator's provider: own %v, %v", ok, err)
	}
	for _, other := range []string{"", "beta"} {
		if _, ok, _ := f.effective(t, f.m, other).Own("gateway"); ok || f.effective(t, f.m, other).Config.KnownProviderIDs()["gateway"] {
			t.Errorf("tenant %q has acme's provider", other)
		}
	}
	if f.conf.Load().KnownProviderIDs()["gateway"] {
		t.Error("the operator's configuration has it")
	}
}

func TestOwn_WhatIsRefused(t *testing.T) {
	f := ownFixture(t)
	entry := func(over string) string { return `{"providers":{"gateway":{` + acmeGateway + over + `}}}` }
	url := func(u string) string {
		return fmt.Sprintf(`{"providers":{"gateway":{"driver":"openai","base_url":%q}}}`, u)
	}
	many := []string{}
	for i := range MaxOwnProviders + 1 {
		many = append(many, fmt.Sprintf(`"p%d":{%s}`, i, acmeGateway))
	}
	for name, tc := range map[string]struct{ doc, want string }{
		"an operator's name":     {`{"providers":{"openai":{` + acmeGateway + `}}}`, "operator's providers"},
		"a name with a slash":    {`{"providers":{"a/b":{` + acmeGateway + `}}}`, "the name must be"},
		"code":                   {`{"providers":{"x":{"driver":"code-js","base_url":"https://a.example"}}}`, "driver"},
		"bedrock":                {`{"providers":{"x":{"driver":"anthropic-bedrock","base_url":"https://a.example"}}}`, "driver"},
		"an unknown field":       {entry(`,"api_key":"sk-1"`), "api_key"},
		"http":                   {url("http://llm.acme.example/v1"), "https"},
		"no address":             {url(""), "required"},
		"no host":                {url("https:///v1"), "no host"},
		"a password":             {url("https://u:hunter2@llm.acme.example/v1"), "user name"},
		"a query":                {url("https://llm.acme.example/v1?a=1"), "query"},
		"a fragment":             {url("https://llm.acme.example/v1#a"), "fragment"},
		"dots":                   {url("https://llm.acme.example/v1/../x"), "plain path"},
		"escapes":                {url("https://llm.acme.example/v1%2f.."), "plain path"},
		"a window of nothing":    {entry(`,"max_context_tokens":5`), "max_context_tokens"},
		"an endless wait":        {entry(`,"idle_timeout_ms":999999999`), "idle_timeout_ms"},
		"too many":               {`{"providers":{` + strings.Join(many, ",") + `}}`, "the limit is 20"},
		"a credential reference": {`{"providers":{"x":{"driver":"openai","base_url":"https://a.example","credential":"$cred:X"}}}`, "credential"},
	} {
		_, err := f.m.PlanPatch(context.Background(), store.ModelConfigTenant, "acme", []byte(tc.doc))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: the refusal repeats the password: %v", name, err)
		}
	}
	for name, tc := range map[string]struct{ scope, tenant, want string }{
		"a tenant without the policy": {store.ModelConfigTenant, "beta", "does not let"},
		"the deployment's layer":      {store.ModelConfigDeployment, "", "only a tenant's"},
	} {
		if _, err := f.m.PlanPatch(context.Background(), tc.scope, tc.tenant, []byte(entry(""))); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// The operator adds a provider of a name a tenant already uses: the tenant's
// runs stop with that reason, and go to neither endpoint.
func TestOwn_AnOperatorsNewProviderOfTheSameNameStopsTheTenants(t *testing.T) {
	f := ownFixture(t)
	f.patch(t, store.ModelConfigTenant, "acme", `{"providers":{"gateway":{`+acmeGateway+`}},"tiers":{"middle":[{"provider":"gateway","model":"qwen"}]}}`)
	c := base()
	c.Providers["gateway"] = c.Providers["openai"]
	f.conf.Store(c)
	e := f.effective(t, f.m, "acme")
	if _, ok, err := e.Own("gateway"); ok || err == nil || !strings.Contains(err.Error(), "operator's providers") {
		t.Errorf("own %v, %v", ok, err)
	}
	named := false
	for _, p := range e.Problems() {
		named = named || p.Path == "tiers.middle"
	}
	if !named {
		t.Errorf("the list that names it reads as working: %+v", e.Problems())
	}
}
