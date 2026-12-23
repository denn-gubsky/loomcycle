package http

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A dry_run where the request does not read one must not become a real change.
func TestModelConfigAPI_AParameterInTheWrongPlaceChangesNothing(t *testing.T) {
	srv, ts, _ := tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigTenant, "acme", toModelB)
	modelConfigHTTP(t, ts, "PUT", "/v1/_model_config/policy?tenant=acme", `{"policy":{"operator_key":"deny"}}`, 200, nil)
	const layer = "/v1/_model_config?tenant=acme"
	for _, bad := range [][3]string{
		{"PUT", "/v1/_model_config/policy?tenant=acme", `{"dry_run":true,"policy":{"self_service":false}}`},
		{"PUT", "/v1/_model_config/policy?tenant=acme", `{"base_revision":1,"policy":{"self_service":false}}`},
		{"PUT", "/v1/_model_config/policy?tenant=acme", `{}`},
		{"PATCH", layer + "&dry_run=true", `{"base_revision":1,"patch":{"tiers":null}}`},
		{"DELETE", layer, `{"dry_run":true}`},
		{"DELETE", layer + "&dryrun=true", ""},
		{"POST", "/v1/_model_config:restore?tenant=acme&dry_run=true", `{"revision":1}`},
		{"POST", "/v1/_model_config:test?tenant=acme", `{"dry_run":true,"model":"fast"}`},
		{"GET", layer + "&revision=1", ""},
	} {
		if body := modelConfigHTTP(t, ts, bad[0], bad[1], bad[2], 400, nil); !strings.Contains(body, "bad_request") {
			t.Errorf("%v: %s", bad, body)
		}
	}
	ctx := context.Background()
	if row, err := srv.ModelConfigManager().Layer(ctx, store.ModelConfigTenant, "acme"); err != nil || row.Revision != 1 {
		t.Errorf("the layer changed: %+v, %v", row, err)
	}
	if p, err := srv.ModelConfigManager().StoredPolicy(ctx, "acme"); err != nil || p == nil || !strings.Contains(p.Body, "deny") {
		t.Errorf("the policy changed: %+v, %v", p, err)
	}
	modelConfigHTTP(t, ts, "PUT", "/v1/_model_config/policy?tenant=acme", `{"policy":null}`, 200, nil)
	if p, err := srv.ModelConfigManager().StoredPolicy(ctx, "acme"); err != nil || p != nil {
		t.Errorf("null did not take the policy away: %+v, %v", p, err)
	}
}

func TestReloadConfig_WarnsWhenItBreaksTheDeploymentsOwnLayer(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigDeployment, "", `{"tiers":{"middle":["fast"]}}`)
	next := *srv.cfg()
	warnings := func() string {
		t.Helper()
		srv.SetConfigReloader(func() (*config.Config, error) { return &next, nil })
		res, err := srv.ReloadConfig(context.Background(), true)
		if err != nil {
			t.Fatal(err)
		}
		return strings.Join(res.Warnings, "\n")
	}
	if got := warnings(); got != "" {
		t.Errorf("nothing changed: %q", got)
	}
	next.Models = map[string]config.ModelRef{}
	if got := warnings(); !strings.Contains(got, "every tenant's runs") || !strings.Contains(got, "tiers.middle") {
		t.Errorf("warnings = %q, want the deployment's tier named", got)
	}
}

func storeAgent(t *testing.T, srv *Server, tenant, name string) {
	t.Helper()
	ctx := context.Background()
	id := "def-" + tenant + "-" + name
	if _, err := srv.store.AgentDefCreate(ctx, store.AgentDefRow{DefID: id, Name: name, Version: 1, TenantID: tenant,
		Definition: []byte(`{"tier":"middle","system_prompt":"x","tools":[]}`), CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := srv.store.AgentDefSetActive(ctx, tenant, name, id, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
}

func TestModelConfigAPI_EveryAgentAChangeReachesIsCountedOrSaidNotToBe(t *testing.T) {
	srv, ts, prov := tenantModelsServer(t)
	storeAgent(t, srv, "", "shared-stored")
	storeAgent(t, srv, "acme", "acme-own")
	storeAgent(t, srv, "beta", "beta-own")
	dry := connector.ModelConfigRequest{Op: "update", DryRun: true, Patch: json.RawMessage(toModelB)}
	res, err := srv.ModelConfig(modelCaller("acme", auth.ScopeTenant), dry)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Moves) != 1 || !slices.Equal(res.Moves[0].Agents, []string{"acme-own", "router", "shared-stored"}) {
		t.Errorf("a tenant's change moves %+v", res.Moves)
	}
	dry.Scope = "deployment"
	if res, err = srv.ModelConfig(modelCaller("", auth.ScopeAdmin), dry); err != nil {
		t.Fatal(err)
	}
	if len(res.Moves) != 1 || !slices.Equal(res.Moves[0].Agents, []string{"router", "shared-stored"}) ||
		len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0].Message, "2 agent(s) that tenants made themselves were not checked") {
		t.Errorf("the deployment's change: moves %+v, warnings %+v", res.Moves, res.Warnings)
	}
	setModels(t, srv, store.ModelConfigTenant, "acme", toModelB)
	if m := runModel(t, ts, prov, `"agent":"shared-stored","tenant_id":"acme"`); m != "model-b" {
		t.Errorf("the shared agent ran on %s, so the preview above is wrong", m)
	}
}

type namedKeyProvider struct {
	*recordingScriptedProvider
	key string
}

func (p namedKeyProvider) KeyEnvName() string { return p.key }

type twoProviders struct{ primary, secondary providers.Provider }

func (r twoProviders) Get(id string) (providers.Provider, error) {
	if id == "secondary" {
		return r.secondary, nil
	}
	return r.primary, nil
}

// Where the operator's key is not the tenant's to use, a preview that names a
// provider the tenant has no key for names one no run goes to.
func TestModelConfigAPI_APreviewLeavesOutProvidersTheTenantHasNoKeyFor(t *testing.T) {
	srv, ts, prov := tenantModelsServer(t)
	srv.cfg().Agents["pinned"] = config.AgentDef{Provider: "primary", Model: "model-a", Tools: []string{}}
	srv.providers = twoProviders{namedKeyProvider{prov, "PRIMARY_API_KEY"}, namedKeyProvider{prov, "SECONDARY_API_KEY"}}
	has := func(tenant, name string) bool { return tenant == "acme" && name == "SECONDARY_API_KEY" }
	srv.credHolder = func(_ context.Context, tenant, _, _, name string) (string, string, bool) {
		return "tenant", tenant, has(tenant, name)
	}
	srv.credKeyable = func(_ context.Context, tenant, _, _, name string) bool { return has(tenant, name) }
	if err := srv.ModelConfigManager().SetPolicy(context.Background(), "acme", []byte(`{"operator_key":"deny"}`), "ops"); err != nil {
		t.Fatal(err)
	}
	zero := int64(0)
	res, err := srv.ModelConfig(modelCaller("acme", auth.ScopeTenant), connector.ModelConfigRequest{Op: "update", BaseRevision: &zero,
		Patch: json.RawMessage(`{"tiers":{"middle":[{"provider":"primary","model":"model-z"},{"provider":"secondary","model":"model-b"}]}}`)})
	if err != nil {
		t.Fatal(err)
	}
	ran := runModel(t, ts, prov, `"agent":"router","tenant_id":"acme"`)
	for _, a := range res.Agents {
		switch a.Name {
		case "router":
			if a.Provider != "secondary" || a.Model != ran {
				t.Errorf("router is said to run on %s/%s, and ran on %s", a.Provider, a.Model, ran)
			}
		case "pinned":
			if !strings.Contains(a.Problem, `no key for provider "primary"`) {
				t.Errorf("an agent pinned to a provider without a key: %+v", a)
			}
		}
	}
	for _, m := range res.Moves {
		if strings.HasPrefix(m.To, "primary/") {
			t.Errorf("a move to a provider the tenant has no key for: %+v", m)
		}
	}
}

func TestModelConfigAPI_ATestReadsANameAsATierDoes(t *testing.T) {
	srv, _, prov := tenantModelsServer(t)
	srv.cfg().Models["pic"] = config.ModelRef{Provider: "primary", Model: "image-1", Kind: config.ModelKindImageGenerator}
	srv.cfg().Models["newest"] = config.ModelRef{Provider: "primary", ModelPattern: "model-*"}
	test := func(tenant, provider, model string) (connector.ModelConfigResult, error) {
		return srv.ModelConfig(modelCaller(tenant, auth.ScopeTenant), connector.ModelConfigRequest{Op: "test", Provider: provider, Model: model})
	}
	if res, err := test("a1", "primary", "fast"); err != nil || res.Test.Model != "model-a" || prov.requests()[0].Model != "model-a" {
		t.Errorf("a yaml alias beside its provider: %+v, %v, sent %+v", res.Test, err, prov.requests())
	}
	for i, tc := range [][2]string{{"", "pic"}, {"primary", "pic"}, {"", "newest"}, {"primary", "newest"}} {
		if _, err := test("b"+string(rune('0'+i)), tc[0], tc[1]); !errors.Is(err, connector.ErrModelConfigInvalid) {
			t.Errorf("%v: %v, want a refusal", tc, err)
		}
	}
	if n := len(prov.requests()); n != 1 {
		t.Errorf("%d calls, want the one", n)
	}
}

// unreachableProvider fails as a driver whose address does not answer.
type unreachableProvider struct {
	*recordingScriptedProvider
	err error
}

func (p unreachableProvider) ListModels(context.Context) ([]string, error) { return nil, p.err }
func (p unreachableProvider) Call(context.Context, providers.Request) (<-chan providers.Event, error) {
	return nil, p.err
}

func TestModelConfigAPI_AProvidersErrorIsQuotedToAnAdminOnly(t *testing.T) {
	srv, _, prov := tenantModelsServer(t)
	for text, want := range map[string]string{
		`Get "http://10.0.0.7:11434/api/tags": dial tcp: refused`:  "could not be reached",
		`openai 401: {"error":"bad key org-operator"}`:             "refused the key",
		`openai 429: org-operator is over its limit`:               "limiting requests",
		`openai 400: org-operator may not use this`:                "HTTP 400",
		`openai 404: org-operator: the model model-a is not found`: "does not serve this model",
	} {
		srv.providers = &stubResolver{p: unreachableProvider{prov, errors.New(text)}}
		tenant := "t-" + want
		op, admin := modelCaller(tenant, auth.ScopeTenant), modelCaller("root", auth.ScopeAdmin)
		list := connector.ModelConfigRequest{Op: "provider_models", Provider: "primary"}
		test := connector.ModelConfigRequest{Op: "test", Provider: "primary", Model: "model-a"}
		_, err := srv.ModelConfig(op, list)
		res, testErr := srv.ModelConfig(op, test)
		if err == nil || testErr != nil {
			t.Fatalf("%s: list %v, test %v", text, err, testErr)
		}
		for _, got := range []string{err.Error(), res.Test.Error} {
			if !strings.Contains(got, want) || strings.Contains(got, "10.0.0.7") || strings.Contains(got, "org-operator") {
				t.Errorf("a tenant operator is told %q, want %q", got, want)
			}
		}
		list.Tenant = tenant + "-admin"
		if _, err := srv.ModelConfig(admin, list); err == nil || !strings.Contains(err.Error(), text) {
			t.Errorf("an admin is told %v, want the provider's own words", err)
		}
	}
}

// racingSink stores another change while the first is being recorded.
type racingSink struct {
	recordingSink
	race func()
}

func (r *racingSink) Record(ev audit.Event) error {
	if len(r.events) == 0 {
		r.race()
	}
	return r.recordingSink.Record(ev)
}

func TestModelConfigAPI_TheAuditSaysWhenARecordedChangeWasNotMade(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	sink := &racingSink{race: func() {
		if _, err := srv.store.ModelConfigAppend(context.Background(), store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"defaults":{"model":"fast"}}`}, 0); err != nil {
			t.Error(err)
		}
	}}
	srv.tokenAudit = sink
	zero := int64(0)
	_, err := srv.ModelConfig(modelCaller("acme", auth.ScopeTenant), connector.ModelConfigRequest{Op: "update", BaseRevision: &zero, Patch: json.RawMessage(toModelB)})
	if !errors.Is(err, connector.ErrModelConfigConflict) {
		t.Fatalf("err = %v, want a conflict", err)
	}
	if len(sink.events) != 2 || sink.events[0].Action != "model_config_update" || sink.events[1].Action != "model_config_update_failed" {
		t.Errorf("audited %+v", sink.events)
	}
}

// A client that goes away after the record is written leaves a finished change,
// and a store that does not answer one nobody calls failed.
func TestModelConfigAPI_ARecordedChangeIsFinishedOrCalledUnconfirmed(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	zero := int64(0)
	req := connector.ModelConfigRequest{Op: "update", BaseRevision: &zero, Patch: json.RawMessage(toModelB)}
	ctx, cancel := context.WithCancel(modelCaller("acme", auth.ScopeTenant))
	defer cancel()
	sink := &racingSink{race: cancel}
	srv.tokenAudit = sink
	_, _ = srv.ModelConfig(ctx, req)
	if row, err := srv.ModelConfigManager().Layer(context.Background(), store.ModelConfigTenant, "acme"); err != nil || row.Revision != 1 || len(sink.events) != 1 {
		t.Errorf("after the client went away: %+v, %v, audited %+v", row, err, sink.events)
	}

	sink = &racingSink{race: func() { _ = srv.store.Close() }}
	srv.tokenAudit = sink
	if _, err := srv.ModelConfig(modelCaller("beta", auth.ScopeTenant), req); err == nil {
		t.Error("a closed store took a change")
	}
	if len(sink.events) != 2 || sink.events[1].Action != "model_config_update_unconfirmed" {
		t.Errorf("audited %+v", sink.events)
	}
}

func TestModelConfigAPI_TheAuditNamesThePolicyFieldsThatChanged(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	sink := &recordingSink{}
	srv.tokenAudit = sink
	for _, step := range []struct {
		policy string
		want   []string
	}{
		{`{"operator_key":"deny","models":["model-*"]}`, []string{"policy.models", "policy.operator_key"}},
		{`{"operator_key":"allow","models":["model-*"]}`, []string{"policy.operator_key"}},
		{`null`, []string{"policy.models", "policy.operator_key"}},
	} {
		if _, err := srv.ModelConfig(modelCaller("root", auth.ScopeAdmin), connector.ModelConfigRequest{Op: "set_policy", Tenant: "acme", Policy: json.RawMessage(step.policy)}); err != nil {
			t.Fatal(err)
		}
		if got := sink.events[len(sink.events)-1].ModelConfigEntries; !slices.Equal(got, step.want) {
			t.Errorf("%s: audited %v, want %v", step.policy, got, step.want)
		}
	}
}
