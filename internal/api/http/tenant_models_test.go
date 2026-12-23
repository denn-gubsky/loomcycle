package http

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// tenantModelsServer is routedServer with an alias, user tiers and prices to
// change.
func tenantModelsServer(t *testing.T) (*Server, *httptest.Server, *recordingScriptedProvider) {
	t.Helper()
	srv, ts, prov, _ := routedServer(t)
	cfg := srv.cfg()
	cfg.Providers = map[string]config.ProviderConfig{"primary": {Driver: "openai"}, "secondary": {Driver: "openai"}, "script": {Driver: "code-js"}}
	cfg.Models = map[string]config.ModelRef{"fast": {Provider: "primary", Model: "model-a"}}
	cfg.Agents["pinned"] = config.AgentDef{Model: "fast", Tools: []string{}}
	cfg.UserTiers = map[string]config.UserTier{"default": {ProviderPriority: []string{"primary", "secondary"}}}
	cfg.Pricing = config.PricingConfig{Models: map[string]config.ModelPrice{"primary/model-a": {Input: 10}}}
	return srv, ts, prov
}

// keyedRecordingProvider needs a key, so denying the operator's leaves a tenant
// with none.
type keyedRecordingProvider struct{ *recordingScriptedProvider }

func (keyedRecordingProvider) KeyEnvName() string { return "PRIMARY_API_KEY" }

func setModels(t *testing.T, srv *Server, scope, tenant, doc string) {
	t.Helper()
	c, err := srv.ModelConfigManager().PlanPatch(context.Background(), scope, tenant, []byte(doc))
	if err != nil {
		t.Fatalf("plan %s: %v", doc, err)
	}
	if _, err := srv.ModelConfigManager().Commit(context.Background(), c, "ops"); err != nil {
		t.Fatal(err)
	}
}

// runModel starts a run over HTTP and returns the model the provider was asked
// for.
func runModel(t *testing.T, ts *httptest.Server, prov *recordingScriptedProvider, body string) string {
	t.Helper()
	n := len(prov.waitForRequests(t, 0))
	if code, resp := postRoutedRun(t, ts, `{`+body+`,`+routedSegments+`}`); code != http.StatusOK {
		t.Fatalf("run %s: %d %s", body, code, resp)
	}
	return prov.waitForRequests(t, n+1)[n].Model
}

func TestTenantModels_TwoTenantsRunOneAgentOnTheirOwnModels(t *testing.T) {
	srv, ts, prov := tenantModelsServer(t)
	router := func(tenant string) string { return `"agent":"router","tenant_id":"` + tenant + `"` }
	if got := runModel(t, ts, prov, router("acme")); got != "model-a" {
		t.Fatalf("before any change acme runs on %s", got)
	}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"tiers":{"middle":[{"provider":"secondary","model":"model-b"}]},"models":{"fast":{"provider":"secondary","model":"model-b"}}}`)
	for body, want := range map[string]string{
		router("acme"): "model-b", router("beta"): "model-a",
		`"agent":"pinned","tenant_id":"acme"`: "model-b", `"agent":"pinned","tenant_id":"beta"`: "model-a",
	} {
		if got := runModel(t, ts, prov, body); got != want {
			t.Errorf("%s ran on %s, want %s", body, got, want)
		}
	}
	// Undo.
	c, err := srv.ModelConfigManager().PlanDelete(context.Background(), store.ModelConfigTenant, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.ModelConfigManager().Commit(context.Background(), c, "ops"); err != nil {
		t.Fatal(err)
	}
	if got := runModel(t, ts, prov, router("acme")); got != "model-a" {
		t.Errorf("after the undo acme runs on %s", got)
	}
	// The deployment's layer is every tenant's.
	setModels(t, srv, store.ModelConfigDeployment, "", `{"tiers":{"middle":[{"provider":"secondary","model":"model-b"}]}}`)
	if got := runModel(t, ts, prov, router("beta")); got != "model-b" {
		t.Errorf("after a deployment change beta runs on %s", got)
	}
}

// A broken or unknown configuration refuses the run with the reason and never
// calls a model the tenant did not choose.
func TestTenantModels_WhatCannotBeResolvedIsRefusedNotReplaced(t *testing.T) {
	srv, ts, prov := tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"hide":{"models":["fast"]},"user_tiers":{"trial":{"provider_priority":["secondary"]}}}`)
	setModels(t, srv, store.ModelConfigTenant, "gone", `{"models":{"mine":{"provider":"primary","model":"model-a"}},"tiers":{"middle":["mine"]}}`)
	ctx := context.Background()
	if _, err := srv.store.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "future", Body: `{"from_the_future":1}`}, 0); err != nil {
		t.Fatal(err)
	}
	if err := srv.ModelConfigManager().Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		body, says string
		code       int
	}{
		{`"agent":"pinned","tenant_id":"acme"`, "hides this alias", http.StatusBadRequest},
		{`"agent":"router","tenant_id":"acme","user_tier":"nope"`, "unknown user_tier", http.StatusBadRequest},
		{`"agent":"router","tenant_id":"beta","user_tier":"trial"`, "unknown user_tier", http.StatusBadRequest},
		{`"agent":"router","tenant_id":"future"`, "not available", http.StatusServiceUnavailable},
	} {
		code, resp := postRoutedRun(t, ts, `{`+tc.body+`,`+routedSegments+`}`)
		if code != tc.code || !strings.Contains(resp, tc.says) {
			t.Errorf("%s: %d %s; want %d saying %q", tc.body, code, resp, tc.code, tc.says)
		}
	}
	if n := len(prov.waitForRequests(t, 0)); n != 0 {
		t.Errorf("%d model calls were made", n)
	}
	if got := runModel(t, ts, prov, `"agent":"router","tenant_id":"acme","user_tier":"trial"`); got != "model-b" {
		t.Errorf("acme's own user tier runs on %s, want model-b", got)
	}
	if !srv.UserTierKnown(ctx, "acme", "trial") || srv.UserTierKnown(ctx, "beta", "trial") {
		t.Error("a user tier is known to the wrong tenant")
	}
}

func TestTenantModels_ACallIsPricedByWhoseKeyPaid(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"pricing":{"currency":"EUR","models":{"primary/model-a":{"input":1}}}}`)
	for _, tc := range []struct {
		tenant, source, currency string
		cost                     float64
	}{
		{"acme", "tenant", "EUR", 1}, {"acme", "user", "EUR", 1},
		{"acme", "operator", "USD", 10}, {"acme", "", "USD", 10}, {"beta", "tenant", "USD", 10},
	} {
		cost, cur := srv.priceCall(context.Background(), tc.tenant, "primary", "model-a", &providers.Usage{InputTokens: 1_000_000, CredentialSource: tc.source})
		if cost != tc.cost || cur != tc.currency {
			t.Errorf("%s on the key of %q: %v %s, want %v %s", tc.tenant, tc.source, cost, cur, tc.cost, tc.currency)
		}
	}
}

func TestTenantModels_ADeniedOperatorKeyRestrictsEveryRunOfTheTenant(t *testing.T) {
	srv, ts, prov := tenantModelsServer(t)
	srv.providers = &stubResolver{p: keyedRecordingProvider{prov}}
	ctx := context.Background()
	if err := srv.ModelConfigManager().SetPolicy(ctx, "acme", []byte(`{"operator_key":"deny"}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if !srv.operatorKeyRestrictedOrCaptured(ctx, "acme", false) || srv.operatorKeyRestrictedOrCaptured(ctx, "beta", false) {
		t.Error("the policy restricts the wrong tenant")
	}
	code, resp := postRoutedRun(t, ts, `{"agent":"router","tenant_id":"acme",`+routedSegments+`}`)
	if code != http.StatusForbidden || !strings.Contains(resp, "operator_key_restricted") {
		t.Errorf("acme without a key of its own: %d %s", code, resp)
	}
	if n := len(prov.waitForRequests(t, 0)); n != 0 {
		t.Errorf("%d model calls were made", n)
	}
	if got := runModel(t, ts, prov, `"agent":"router","tenant_id":"beta"`); got != "model-a" {
		t.Errorf("beta runs on %s", got)
	}
}

func TestTenantModels_FallbackStaysInTheTenantsListAndOutOfCode(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	ctx := context.Background()
	srv.resolver.SetReachable("script", true, []string{"robot"}, "")
	// The agent's own list is the operator's, and ends in code.
	srv.cfg().Agents["mixed"] = config.AgentDef{Tier: "middle", Models: map[string][]config.TierCandidate{
		"middle": {{Provider: "primary", Model: "model-a"}, {Provider: "script", Model: "robot"}}}}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"tiers":{"middle":[{"provider":"secondary","model":"model-b"},{"provider":"primary","model":"model-a"}]},
		"user_tiers":{"default":{"fallback_on_error":true,"provider_priority":["primary","secondary"]}}}`)
	if policy, _ := srv.fallbackForRun(ctx, "beta", "", "router", "", false, nil); policy.Enabled {
		t.Error("acme's fallback setting reached beta")
	}
	policy, next := srv.fallbackForRun(ctx, "acme", "", "router", "", false, nil)
	if !policy.Enabled {
		t.Fatal("acme's fallback setting does not apply")
	}
	outage := errors.New("503 from the provider")
	if _, model, _, err := next(ctx, "secondary", "model-b", outage); err != nil || model != "model-a" {
		t.Errorf("fallback chose %q, %v; want the tenant's second entry", model, err)
	}
	_, next = srv.fallbackForRun(ctx, "acme", "", "mixed", "", false, nil)
	if p, model, _, err := next(ctx, "primary", "model-a", outage); err == nil {
		t.Errorf("a prompt run fell back to %v/%s", p, model)
	}
	for _, tc := range []struct {
		tenant, from, to string
		refused          bool
	}{{"acme", "primary", "script", true}, {"acme", "script", "primary", true}, {"acme", "primary", "secondary", false}, {"beta", "primary", "script", false}} {
		if err := srv.refuseFallbackToCode(ctx, tc.tenant, tc.from, tc.to); (err != nil) != tc.refused || err != nil && !errors.Is(err, runner.ErrInvalidArgument) {
			t.Errorf("%s %s→%s: %v, want refused %v", tc.tenant, tc.from, tc.to, err, tc.refused)
		}
	}
}

// An operator's agent whose own list names a model and code runs the one the
// operator's order puts first. A tenant's order may not make that choice.
func TestTenantModels_ATenantsOrderDoesNotDecideWhetherAnAgentRunsAsCode(t *testing.T) {
	mixed := config.AgentDef{Tier: "middle", Models: map[string][]config.TierCandidate{
		"middle": {{Model: "fast"}, {Provider: "script", Model: "robot"}, {Provider: "primary", Model: "model-a"}}}}
	for doc, refused := range map[string]bool{
		`{"provider_priority":["primary","secondary"]}`:                            true,
		`{"user_tiers":{"default":{"provider_priority":["primary","secondary"]}}}`: true,
		`{"user_tiers":{"default":{"retry_attempts":2}}}`:                          false,
		// Pointed at a model that does not exist, the first entry is passed over.
		`{"models":{"fast":{"provider":"primary","model":"gone"}}}`:         true,
		`{"models":{"other":{"provider":"primary","model":"gone"}}}`:        false,
		`{"tiers":{"middle":[{"provider":"secondary","model":"model-b"}]}}`: false,
	} {
		srv, _, _ := tenantModelsServer(t)
		setModels(t, srv, store.ModelConfigTenant, "acme", doc)
		models, err := srv.tenantModels(context.Background(), "acme")
		if err != nil {
			t.Fatal(err)
		}
		if err := brokenRoute(models, mixed, ""); (err != nil) != refused {
			t.Errorf("%s: %v, want refused %v", doc, err, refused)
		}
		if err := brokenRoute(models, config.AgentDef{Tier: "middle", Models: map[string][]config.TierCandidate{"middle": mixed.Models["middle"][2:]}}, ""); err != nil {
			t.Errorf("%s: an all-model list is refused: %v", doc, err)
		}
	}
	srv, _, _ := tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"user_tiers":{"trial":{"retry_attempts":1}}}`)
	models, _ := srv.tenantModels(context.Background(), "acme")
	if err := brokenRoute(models, mixed, "trial"); err == nil {
		t.Error("a user tier the tenant made, which limits no provider, chose between code and a model")
	}

	// The operator's own mixed tier: the same alias would decide.
	srv, _, _ = tenantModelsServer(t)
	srv.cfg().Tiers["both"] = mixed.Models["middle"]
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"models":{"fast":{"provider":"primary","model":"gone"}},"user_tiers":{"trial":{"retry_attempts":1}}}`)
	models, _ = srv.tenantModels(context.Background(), "acme")
	if err := brokenRoute(models, config.AgentDef{Tier: "both"}, ""); err == nil {
		t.Error("a tenant's alias chose between code and a model in the operator's tier")
	}
	if err := brokenRoute(models, config.AgentDef{Tier: "middle"}, ""); err != nil {
		t.Errorf("an all-model tier is refused: %v", err)
	}
}

// Without a stored layer the resolver is asked exactly what it was asked
// before there were any.
func TestTenantModels_NoLayersLeaveTheRequestAsItWas(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	models, err := srv.tenantModels(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	if models.Config != srv.cfg() || libraryOf(models) != nil {
		t.Error("a tenant with no layer does not resolve on the operator's own configuration")
	}
	if err := brokenRoute(models, config.AgentDef{Tier: "high"}, "nope"); err != nil {
		t.Errorf("a refusal that did not exist before: %v", err)
	}
	if req := srv.tierRequest(models, config.AgentDef{Tier: "middle"}, "router", ""); req.Library != nil || req.UserTier == nil || req.UserTier.AnyProvider {
		t.Errorf("request = %+v", req)
	}
}

func TestTenantModels_TheViewsShowTheCallersTenant(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"models":{"mine":{"provider":"secondary","model":"model-b"}},"tiers":{"middle":["mine"]}}`)
	view := func(tenant, path string, h http.HandlerFunc) string {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(http.MethodGet, path, nil).WithContext(withPrincipalCtx(tenant)))
		if rec.Code != http.StatusOK {
			t.Fatalf("%s for %s: %d %s", path, tenant, rec.Code, rec.Body)
		}
		return strings.ReplaceAll(rec.Body.String(), `": "`, `":"`)
	}
	for path, h := range map[string]http.HandlerFunc{"/v1/_models": srv.handleListModels, "/v1/_routing": srv.handleRouting} {
		if got := view("acme", path, h); !strings.Contains(got, "model-b") || !strings.Contains(got, `"source":"`+modelconfig.SourceTenant+`"`) {
			t.Errorf("%s hides acme's own configuration: %s", path, got)
		}
		if got := view("beta", path, h); strings.Contains(got, `"mine"`) || strings.Contains(got, `"source":"`+modelconfig.SourceTenant+`"`) {
			t.Errorf("%s shows beta acme's configuration: %s", path, got)
		}
	}
}

// A run may carry a principal of another tenant (an admin continuing a
// tenant's session). Its sub-agent still falls back within its own tenant's
// configuration.
func TestTenantModels_ASubAgentFallsBackInItsOwnTenantsConfiguration(t *testing.T) {
	for _, principal := range []string{"acme", "ops"} {
		srv, _, _ := tenantModelsServer(t)
		setModels(t, srv, store.ModelConfigTenant, "acme", `{"tiers":{"middle":[{"provider":"secondary","model":"model-b"}]},
			"user_tiers":{"default":{"fallback_on_error":true,"provider_priority":["primary","secondary"]}}}`)
		ctx := tools.WithRunIdentity(authz.WithMode(withPrincipalCtx(principal), authz.ModeCompat),
			tools.RunIdentityValue{AgentID: "a_parent", TenantID: "acme", UserID: "alice"})
		prep, err := srv.prepareSubRun(ctx, "router", "", "hi", "", false, func(providers.Event) {})
		if err != nil {
			t.Fatal(err)
		}
		if prep.Opts.Model != "model-b" || !prep.Opts.FallbackPolicy.Enabled {
			t.Errorf("principal of %s: starts on %s, fallback %v; want acme's", principal, prep.Opts.Model, prep.Opts.FallbackPolicy.Enabled)
		} else if _, model, _, err := prep.Opts.ReResolve(prep.LoopCtx, "secondary", "model-b", errors.New("503 from the provider")); err == nil {
			t.Errorf("principal of %s: fell back to %s, which acme's list leaves out", principal, model)
		}
		prep.cleanup()
	}
}

// A paused run whose tenant's configuration cannot be read here is left paused:
// a refusal would settle it as failed for good.
func TestTenantModels_AnUnreadableConfigurationLeavesAPausedRunPaused(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	ctx := context.Background()
	if _, err := srv.store.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"from_the_future":1}`}, 0); err != nil {
		t.Fatal(err)
	}
	if err := srv.ModelConfigManager().Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	run := store.Run{ID: "r_1", TenantID: "acme", Agent: "router"}
	for name, rec := range map[string]runConfigRecord{"plain": {}, "with an override": {Routing: &routingOverride{Tier: "middle"}}} {
		_, refusal, err := srv.resumeRoute(ctx, run, rec, srv.cfg().Agents["router"], nil)
		if refusal != "" || !errors.Is(err, modelconfig.ErrUnavailable) {
			t.Errorf("%s: refusal %q, %v; want no refusal", name, refusal, err)
		}
	}
}

// An agent that runs code under a name that is no alias keeps doing so: a
// tenant may not make the name an alias of a model.
func TestTenantModels_ANewAliasDoesNotTurnACodeAgentIntoAModel(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	srv.cfg().Defaults = config.Defaults{Provider: "script", Model: "robot"}
	srv.cfg().Models["no-provider"] = config.ModelRef{Model: "robot"}
	doc := `{"models":{"no-provider":{"provider":"primary","model":"model-a"},"my-script":{"provider":"primary","model":"model-a"},"fast":{"provider":"secondary","model":"model-b"}}}`
	setModels(t, srv, store.ModelConfigTenant, "acme", doc)
	setModels(t, srv, store.ModelConfigDeployment, "", `{"models":{"theirs":{"provider":"primary","model":"model-a"}}}`)
	models, err := srv.tenantModels(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	for model, refused := range map[string]bool{"my-script": true, "no-provider": true, "fast": false, "theirs": false, "robot": false} {
		if err := brokenRoute(models, config.AgentDef{Model: model}, ""); (err != nil) != refused {
			t.Errorf("model: %s: %v, want refused %v", model, err, refused)
		}
	}

	// The operator's default came to run code after the tenant set its own.
	srv, _, _ = tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"defaults":{"provider":"primary","model":"model-a"},"models":{"my-script":{"provider":"primary","model":"model-a"}}}`)
	next := *srv.cfg()
	next.Defaults = config.Defaults{Provider: "script", Model: "robot"}
	models, err = modelconfig.NewManager(srv.store, func() *config.Config { return &next }).Effective(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := brokenRoute(models, config.AgentDef{Model: "my-script"}, ""); err == nil {
		t.Error("the tenant's own default hides that the agent ran code")
	}
}

// The describe pass walks the list whose health it checked.
func TestTenantModels_DescribingImagesUsesTheListItJudged(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	ut := srv.cfg().UserTiers["default"]
	ut.Tiers = map[string][]config.TierCandidate{"middle": {{Provider: "primary", Model: "model-a"}}}
	srv.cfg().UserTiers["default"] = ut
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"tiers":{"middle":[{"provider":"secondary","model":"model-b"}]}}`)
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme"})
	// The provider takes no images, and the refusal names what was resolved.
	if _, _, _, err := srv.resolveVisionModel(ctx, "middle"); err == nil || !strings.Contains(err.Error(), "primary/model-a") {
		t.Errorf("resolved %v, want the default user tier's list", err)
	}
}
