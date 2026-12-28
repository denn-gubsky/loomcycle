package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

func modelCaller(tenant string, scopes ...string) context.Context {
	return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: tenant, Subject: "op", Scopes: scopes})
}

// modelConfigHTTP makes one request of the open-mode server, where the caller
// is an admin, and decodes the answer into out.
func modelConfigHTTP(t *testing.T, ts *httptest.Server, method, path, body string, want int, out any) string {
	t.Helper()
	req, err := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != want {
		t.Fatalf("%s %s %s: %d %s, want %d", method, path, body, resp.StatusCode, raw, want)
	}
	if out != nil {
		if err := json.Unmarshal(raw, out); err != nil {
			t.Fatalf("%s %s: %v in %s", method, path, err, raw)
		}
	}
	return string(raw)
}

const toModelB = `{"tiers":{"middle":[{"provider":"secondary","model":"model-b"}]}}`

// The whole scenario of RFC IU's P1 through the routes: look, try, save, run,
// lose a race, undo.
func TestModelConfigAPI_ATenantsModelIsChangedAndUndoneWithoutARestart(t *testing.T) {
	_, ts, prov := tenantModelsServer(t)
	const path = "/v1/_model_config?tenant=acme"
	run := func(tenant string) string {
		return runModel(t, ts, prov, `"agent":"router","tenant_id":"`+tenant+`"`)
	}
	var got connector.ModelConfigResult
	modelConfigHTTP(t, ts, "GET", path, "", 200, &got)
	if got.Revision != 0 || got.Scope != "tenant" || got.Tenant != "acme" || !got.CanEdit || got.Effective.Tiers["middle"].Source != "yaml" {
		t.Fatalf("before any change: %+v", got)
	}

	modelConfigHTTP(t, ts, "PATCH", path, `{"dry_run":true,"patch":`+toModelB+`}`, 200, &got)
	move := connector.ModelConfigMove{UserTier: "default", From: "primary/model-a", To: "secondary/model-b", Agents: []string{"router"}}
	if !got.DryRun || !got.Changed || got.Revision != 0 || !reflect.DeepEqual(got.Moves, []connector.ModelConfigMove{move}) {
		t.Errorf("dry run: %+v", got)
	}
	if m := run("acme"); m != "model-a" {
		t.Errorf("a dry run moved the tenant to %s", m)
	}

	modelConfigHTTP(t, ts, "PATCH", path, `{"patch":`+toModelB+`}`, 400, nil) // no base_revision
	got = connector.ModelConfigResult{}
	modelConfigHTTP(t, ts, "PATCH", path, `{"base_revision":0,"patch":`+toModelB+`}`, 200, &got)
	if got.DryRun || got.Revision != 1 || got.Effective.Tiers["middle"].Source != "tenant" || !got.Effective.Tiers["middle"].ListOrder ||
		got.Inherited.Tiers["middle"].Candidates[0].Model != "model-a" || !reflect.DeepEqual(got.Moves, []connector.ModelConfigMove{move}) {
		t.Errorf("saved: %+v", got)
	}
	if a, b := run("acme"), run("beta"); a != "model-b" || b != "model-a" {
		t.Errorf("acme runs on %s and beta on %s", a, b)
	}

	if body := modelConfigHTTP(t, ts, "PATCH", path, `{"base_revision":0,"patch":{"defaults":{"model":"fast"}}}`, 409, nil); !strings.Contains(body, "revision_conflict") {
		t.Errorf("a stale base: %s", body)
	}
	body := modelConfigHTTP(t, ts, "PATCH", path, `{"base_revision":1,"patch":{"tiers":{"middle":["nobody"]},"models":{"robot":{"provider":"script","model":"x"}}}}`, 400, nil)
	if !strings.Contains(body, `"tiers.middle"`) || !strings.Contains(body, `"models.robot"`) || !strings.Contains(body, "invalid_model_config") {
		t.Errorf("a refused change does not name every entry: %s", body)
	}

	modelConfigHTTP(t, ts, "DELETE", path+"&base_revision=1", "", 200, &got)
	if m := run("acme"); m != "model-a" {
		t.Errorf("after the delete acme runs on %s", m)
	}
	modelConfigHTTP(t, ts, "POST", "/v1/_model_config:restore?tenant=acme", `{"revision":1}`, 200, &got)
	if m := run("acme"); got.Revision != 3 || m != "model-b" {
		t.Errorf("after the restore: revision %d, acme runs on %s", got.Revision, m)
	}

	var hist connector.ModelConfigResult
	modelConfigHTTP(t, ts, "GET", "/v1/_model_config/revisions?tenant=acme", "", 200, &hist)
	var actions []string
	for _, r := range hist.Revisions {
		actions = append(actions, fmt.Sprint(r.Revision, r.Action))
		if r.Layer != nil {
			t.Error("the history carries every document")
		}
	}
	if want := []string{"3restore", "2delete", "1update"}; !slices.Equal(actions, want) {
		t.Errorf("history = %v, want %v", actions, want)
	}
	modelConfigHTTP(t, ts, "GET", "/v1/_model_config/revisions?tenant=acme&revision=1", "", 200, &hist)
	if len(hist.Revisions) != 1 || !strings.Contains(string(hist.Revisions[0].Layer), "model-b") {
		t.Errorf("revision 1 = %+v", hist.Revisions)
	}
	modelConfigHTTP(t, ts, "GET", "/v1/_model_config/revisions?tenant=acme&revision=9", "", 404, nil)
	for _, bad := range []string{"DELETE " + path + "&dry_run=yess", "DELETE " + path + "&base_revision=x", "GET /v1/_model_config", "GET /v1/_model_config?scope=all"} {
		method, target, _ := strings.Cut(bad, " ")
		modelConfigHTTP(t, ts, method, target, "", 400, nil)
	}
	modelConfigHTTP(t, ts, "PATCH", path, `{"op":"delete","base_revision":3}`, 400, nil)
	modelConfigHTTP(t, ts, "PATCH", path, `{"base_revision":3,"patsh":{}}`, 400, nil)
}

func TestModelConfigAPI_WhoMayChangeWhat(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	admin, operator, member := modelCaller("root", auth.ScopeAdmin), modelCaller("acme", auth.ScopeTenant), modelCaller("acme", auth.ScopeRunsCreate)
	zero := int64(0)
	update := connector.ModelConfigRequest{Op: "update", BaseRevision: &zero, DryRun: true, Patch: json.RawMessage(toModelB)}
	with := func(r connector.ModelConfigRequest, scope, tenant string) connector.ModelConfigRequest {
		r.Scope, r.Tenant = scope, tenant
		return r
	}
	get := connector.ModelConfigRequest{Op: "get"}
	policy := connector.ModelConfigRequest{Op: "set_policy", Policy: json.RawMessage(`{"models":["model-*"]}`)}
	for name, tc := range map[string]struct {
		ctx  context.Context
		req  connector.ModelConfigRequest
		want error
	}{
		"operator reads its own":           {operator, get, nil},
		"operator changes its own":         {operator, update, nil},
		"operator names itself":            {operator, with(update, "tenant", "acme"), nil},
		"operator names another tenant":    {operator, with(get, "", "beta"), connector.ErrModelConfigForbidden},
		"operator asks for the deployment": {operator, with(get, "deployment", ""), connector.ErrModelConfigForbidden},
		"operator sets its policy":         {operator, policy, connector.ErrModelConfigForbidden},
		"admin changes a tenant's":         {admin, with(update, "", "acme"), nil},
		"admin changes the deployment's":   {admin, with(update, "deployment", ""), nil},
		"admin sets a tenant's policy":     {admin, with(policy, "", "acme"), nil},
		"admin sets the deployment's":      {admin, with(policy, "deployment", ""), connector.ErrModelConfigInvalid},
		"deployment with a tenant":         {admin, with(get, "deployment", "acme"), connector.ErrModelConfigInvalid},
		"a member reads":                   {member, get, connector.ErrModelConfigForbidden},
		"a member changes":                 {member, update, connector.ErrModelConfigForbidden},
		"an unknown op":                    {operator, connector.ModelConfigRequest{Op: "drop"}, connector.ErrModelConfigInvalid},
	} {
		if _, err := srv.ModelConfig(tc.ctx, tc.req); !errors.Is(err, tc.want) || tc.want == nil && err != nil {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	held := auth.WithPrincipal(operator, auth.Principal{TenantID: "acme", Subject: "op", Scopes: []string{auth.ScopeTenant}, Restrictions: auth.Restrictions{Agents: []string{"router"}}})
	if _, err := srv.ModelConfig(held, get); !errors.Is(err, connector.ErrModelConfigForbidden) {
		t.Errorf("a token held to the run plane: %v", err)
	}
}

func TestModelConfigAPI_ThePolicyHoldsTheTenantOperator(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	admin, operator := modelCaller("root", auth.ScopeAdmin), modelCaller("acme", auth.ScopeTenant)
	set := func(policy string) connector.ModelConfigResult {
		t.Helper()
		res, err := srv.ModelConfig(admin, connector.ModelConfigRequest{Op: "set_policy", Tenant: "acme", Policy: json.RawMessage(policy)})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	zero := int64(0)
	update := func(ctx context.Context) error {
		_, err := srv.ModelConfig(ctx, connector.ModelConfigRequest{Op: "update", Tenant: "acme", BaseRevision: &zero, DryRun: true, Patch: json.RawMessage(toModelB)})
		return err
	}
	if res := set(`{"self_service":false}`); res.Policy.SelfService || string(res.StoredPolicy) == "" {
		t.Errorf("policy = %+v, stored %s", res.Policy, res.StoredPolicy)
	}
	if err := update(operator); !errors.Is(err, connector.ErrModelConfigForbidden) {
		t.Errorf("self_service off: %v", err)
	}
	if res, err := srv.ModelConfig(operator, connector.ModelConfigRequest{Op: "get"}); err != nil || res.CanEdit {
		t.Errorf("self_service off: may edit %v, %v", res.CanEdit, err)
	}
	if err := update(admin); err != nil {
		t.Errorf("self_service holds the admin: %v", err)
	}
	set(`{"providers":["primary"]}`)
	var invalid *connector.ModelConfigInvalidError
	if err := update(operator); !errors.As(err, &invalid) || invalid.Problems[0].Path != "tiers.middle" {
		t.Errorf("a provider the policy leaves out: %v", err)
	}
	res := set(`null`)
	if !res.Policy.SelfService || res.StoredPolicy != nil {
		t.Errorf("the policy was not taken away: %+v %s", res.Policy, res.StoredPolicy)
	}
	if err := update(operator); err != nil {
		t.Errorf("after the policy was taken away: %v", err)
	}
	if _, err := srv.ModelConfig(admin, connector.ModelConfigRequest{Op: "set_policy", Tenant: "acme", Policy: json.RawMessage(`{"operator_key":"maybe"}`)}); !errors.Is(err, connector.ErrModelConfigInvalid) {
		t.Errorf("an invalid policy: %v", err)
	}
}

func TestModelConfigAPI_AChangeIsAuditedBeforeItApplies(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	operator := modelCaller("acme", auth.ScopeTenant)
	zero := int64(0)
	req := connector.ModelConfigRequest{Op: "update", BaseRevision: &zero,
		Patch: json.RawMessage(`{"models":{"mine":{"provider":"primary","model":"model-a"}},"tiers":{"middle":["mine"]},"defaults":{"model":"mine"}}`)}
	srv.tokenAudit = failingSink{errors.New("disk full")}
	if _, err := srv.ModelConfig(operator, req); !errors.Is(err, connector.ErrModelConfigAuditUnavailable) {
		t.Errorf("with no audit record: %v", err)
	}
	if row, err := srv.ModelConfigManager().Layer(context.Background(), store.ModelConfigTenant, "acme"); err != nil || row.Revision != 0 {
		t.Errorf("the change was made all the same: %+v %v", row, err)
	}
	sink := &recordingSink{}
	srv.tokenAudit = sink
	dry := req
	dry.DryRun = true
	if _, err := srv.ModelConfig(operator, dry); err != nil || len(sink.events) != 0 {
		t.Errorf("a dry run: %v, audited %+v", err, sink.events)
	}
	if _, err := srv.ModelConfig(operator, req); err != nil {
		t.Fatal(err)
	}
	if len(sink.events) != 1 {
		t.Fatalf("audited %+v", sink.events)
	}
	ev := sink.events[0]
	if ev.Action != "model_config_update" || ev.TargetTenant != "acme" || ev.TargetName != "tenant" || ev.ActorSubject != "op" || ev.ModelConfigRevision != 1 ||
		!slices.Equal(ev.ModelConfigEntries, []string{"defaults.model", "models.mine", "tiers.middle"}) {
		t.Errorf("event = %+v", ev)
	}
	// The same document again changes nothing, and is no event.
	one := int64(1)
	req.BaseRevision = &one
	if res, err := srv.ModelConfig(operator, req); err != nil || res.Changed || res.Revision != 1 || len(sink.events) != 1 {
		t.Errorf("an unchanged document: %+v %v, %d events", res, err, len(sink.events))
	}
}

func TestModelConfigAPI_AChangeSaysWhatItWillBreak(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	cfg := srv.cfg()
	cfg.Agents["loyal"] = config.AgentDef{Tier: "middle", Providers: []string{"primary"}, Tools: []string{}}
	cfg.UserTiers["free"] = config.UserTier{ProviderPriority: []string{"primary"}}
	cfg.Webhooks = map[string]config.Webhook{"intake": {UserTier: "free", TenantID: "acme"}, "other": {UserTier: "free", TenantID: "beta"}}
	ctx := context.Background()
	row, err := srv.store.WebhookDefCreate(ctx, store.WebhookDefRow{DefID: "wd1", Name: "stored", TenantID: "acme", Definition: json.RawMessage(`{"user_tier":"free"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.WebhookDefSetActive(ctx, "acme", "stored", row.DefID, "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	dry := func(patch string) string {
		t.Helper()
		res, err := srv.ModelConfig(modelCaller("acme", auth.ScopeTenant), connector.ModelConfigRequest{Op: "update", DryRun: true, Patch: json.RawMessage(patch)})
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, w := range res.Warnings {
			out = append(out, w.Path+": "+w.Message)
		}
		return strings.Join(out, "\n")
	}
	if got := dry(toModelB); !strings.Contains(got, `"loyal" among them`) || strings.Contains(got, "does not list") {
		t.Errorf("an agent left with no model: %q", got)
	}
	if got := dry(`{"tiers":{"middle":[{"provider":"primary","model":"model-z"}]}}`); !strings.Contains(got, `tiers.middle: primary does not list a model named "model-z"`) {
		t.Errorf("a model the provider does not list: %q", got)
	}
	got := dry(`{"hide":{"user_tiers":["free"]}}`)
	if !strings.Contains(got, `webhook "intake"`) || !strings.Contains(got, `webhook "stored"`) || strings.Contains(got, `"other"`) {
		t.Errorf("a hidden user tier: %q", got)
	}
	srv.providers = &stubResolver{p: keyedRecordingProvider{&recordingScriptedProvider{}}}
	if err := srv.ModelConfigManager().SetPolicy(ctx, "acme", []byte(`{"operator_key":"deny"}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if got := dry(toModelB); !strings.Contains(got, "tiers.middle: none of its models can run: no key") {
		t.Errorf("a tier without a key: %q", got)
	}
}

// What the operator removes can break a tenant's configuration: the admin is
// told when changing the deployment's layer, as when reloading the yaml.
func TestModelConfigAPI_ADeploymentChangeNamesTheTenantsItBreaks(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	setModels(t, srv, store.ModelConfigDeployment, "", `{"models":{"shared":{"provider":"primary","model":"model-a"}}}`)
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"tiers":{"middle":["shared"]}}`)
	res, err := srv.ModelConfig(modelCaller("", auth.ScopeAdmin), connector.ModelConfigRequest{Op: "delete", Scope: "deployment", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || res.Warnings[0].Tenant != "acme" || res.Warnings[0].Path != "tiers.middle" {
		t.Errorf("warnings = %+v", res.Warnings)
	}
}

func TestModelConfigAPI_AModelIsTestedOnTheTenantsKeyAndCharged(t *testing.T) {
	srv, _, prov := tenantModelsServer(t)
	prov.defaultS = []providers.Event{{Type: providers.EventText, Text: "ok"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1_000_000, OutputTokens: 3, CredentialSource: "tenant"}}}
	srv.providers = &stubResolver{p: keyedRecordingProvider{prov}}
	srv.credHolder = func(_ context.Context, tenant, _, _, name string) (string, string, bool) {
		return "tenant", tenant, tenant == "acme" && name == "PRIMARY_API_KEY"
	}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"pricing":{"models":{"primary/model-a":{"input":3}}}}`)
	operator := modelCaller("acme", auth.ScopeTenant)
	test := func(ctx context.Context, tenant, provider, model string) (connector.ModelConfigResult, error) {
		return srv.ModelConfig(ctx, connector.ModelConfigRequest{Op: "test", Tenant: tenant, Provider: provider, Model: model})
	}
	res, err := test(operator, "", "", "fast")
	if err != nil {
		t.Fatal(err)
	}
	if r := res.Test; !r.OK || r.Answer != "ok" || r.Model != "model-a" || r.Key != "tenant" || r.Cost != 3 || r.InputTokens != 1_000_000 {
		t.Errorf("test = %+v", r)
	}
	if rows, err := srv.store.UsageReport(context.Background(), store.UsageQuery{TenantID: "acme"}); err != nil || len(rows) == 0 {
		t.Errorf("the call was not charged to the tenant: %+v, %v", rows, err)
	}
	if _, err := test(operator, "", "", "fast"); !errors.Is(err, connector.ErrModelConfigRateLimited) {
		t.Errorf("a second test at once: %v", err)
	}
	n := len(prov.waitForRequests(t, 0))
	for name, tc := range map[string][2]string{"code": {"script", "x"}, "an unknown alias": {"", "nope"}, "an unknown provider": {"nowhere", "x"}, "no model": {"primary", ""}} {
		if _, err := test(modelCaller("beta", auth.ScopeTenant), "", tc[0], tc[1]); !errors.Is(err, connector.ErrModelConfigInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := srv.ModelConfigManager().SetPolicy(context.Background(), "beta", []byte(`{"operator_key":"deny"}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if _, err := test(modelCaller("beta", auth.ScopeTenant), "", "primary", "model-a"); !errors.Is(err, connector.ErrModelConfigProvider) || !strings.Contains(err.Error(), "PRIMARY_API_KEY") {
		t.Errorf("without a key: %v", err)
	}
	if got := len(prov.waitForRequests(t, 0)); got != n {
		t.Errorf("a refused test made %d call(s)", got-n)
	}

	list := func(tenant string) ([]string, error) {
		r, err := srv.ModelConfig(modelCaller(tenant, auth.ScopeTenant), connector.ModelConfigRequest{Op: "provider_models", Provider: "primary"})
		return r.Models, err
	}
	if got, err := list("acme"); err != nil || !slices.Equal(got, []string{"stub-model"}) {
		t.Errorf("models = %v, %v", got, err)
	}
	if err := srv.ModelConfigManager().SetPolicy(context.Background(), "gamma", []byte(`{"models":["model-*"]}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if got, err := list("gamma"); err != nil || len(got) != 0 {
		t.Errorf("a model the policy leaves out is offered: %v, %v", got, err)
	}
}

// Every answer says whether the caller may change the layer, not only the ones
// that carry it.
func TestModelConfigAPI_EveryAnswerSaysWhetherTheCallerMayEdit(t *testing.T) {
	srv, _, prov := tenantModelsServer(t)
	prov.defaultS = []providers.Event{{Type: providers.EventText, Text: "ok"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{}}}
	if err := srv.ModelConfigManager().SetPolicy(context.Background(), "locked", []byte(`{"self_service":false}`), "ops"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, tenant, scope string
		want                bool
	}{
		{"a tenant operator", "acme", auth.ScopeTenant, true},
		{"a tenant operator without self_service", "locked", auth.ScopeTenant, false},
		{"an admin", "ops", auth.ScopeAdmin, true},
	} {
		for _, req := range []connector.ModelConfigRequest{
			{Op: "get"}, {Op: "revisions"}, {Op: "test", Provider: "primary", Model: "model-a"}, {Op: "provider_models", Provider: "primary"},
		} {
			res, err := srv.ModelConfig(modelCaller(tc.tenant, tc.scope), req)
			if err != nil {
				t.Fatalf("%s, %s: %v", tc.name, req.Op, err)
			}
			if res.CanEdit != tc.want {
				t.Errorf("%s, %s: can_edit = %v, want %v", tc.name, req.Op, res.CanEdit, tc.want)
			}
		}
	}
}

// A document this version cannot read must still be seen and removed.
func TestModelConfigAPI_AnUnreadableLayerCanBeSeenAndRemoved(t *testing.T) {
	srv, _, _ := tenantModelsServer(t)
	ctx := context.Background()
	if _, err := srv.store.ModelConfigAppend(ctx, store.ModelConfigRow{Scope: store.ModelConfigTenant, TenantID: "acme", Body: `{"from_the_future":1}`}, 0); err != nil {
		t.Fatal(err)
	}
	if err := srv.ModelConfigManager().Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	admin := modelCaller("root", auth.ScopeAdmin)
	res, err := srv.ModelConfig(admin, connector.ModelConfigRequest{Op: "get", Tenant: "acme"})
	if err != nil || res.Revision != 1 || res.Effective != nil || len(res.Problems) != 1 || !strings.Contains(string(res.Layer), "from_the_future") {
		t.Fatalf("get: %+v, %v", res, err)
	}
	if res, err = srv.ModelConfig(modelCaller("acme", auth.ScopeTenant), connector.ModelConfigRequest{Op: "get"}); err != nil || !res.CanEdit {
		t.Errorf("get by the tenant's operator, who may remove it: can_edit = %v, %v", res.CanEdit, err)
	}
	if res, err = srv.ModelConfig(admin, connector.ModelConfigRequest{Op: "delete", Tenant: "acme"}); err != nil || res.Effective == nil {
		t.Errorf("delete: %+v, %v", res, err)
	}
}

// The question a transport's gate asks is asked again behind it, so a caller
// that reaches the connector another way is held to its access rules too.
func TestModelConfigAPI_AnAccessRuleHoldsBehindTheGate(t *testing.T) {
	srv, _, _ := aclMgmtServer(t, authz.ModeCompat)
	ops := aclCaller(t, srv, "acme", "ops", auth.ScopeTenant)
	for _, w := range [][2]string{
		{"acldef", `{"op":"create","name":"models-fixed","rules":[{"effect":"deny","actions":["manage"],"resources":["runtime:routing"]}]}`},
		{"aclbinding", `{"op":"create","acl":"models-fixed","subject_kind":"user","subject_id":"kim"}`},
	} {
		if res := twinCall(t, srv, ops, w[0], w[1]); res.IsError {
			t.Fatalf("%s: %s", w[1], res.Text)
		}
	}
	kim := aclCaller(t, srv, "acme", "kim", auth.ScopeTenant)
	base := int64(0)
	for _, op := range []string{"update", "delete", "restore", "test", "provider_models", "set_policy"} {
		_, err := srv.ModelConfig(kim, connector.ModelConfigRequest{Op: op, BaseRevision: &base, Patch: []byte(`{}`), Revision: 1, Provider: "p", Model: "m"})
		var denied *errACLDenied
		if !errors.As(err, &denied) {
			t.Errorf("%s: %v, want the access rule's refusal", op, err)
		}
	}
	if _, err := srv.ModelConfig(kim, connector.ModelConfigRequest{Op: "get"}); err != nil {
		t.Errorf("reading is not managing: %v", err)
	}
}

// An admin's test of a tenant's model is the tenant's call: its spent budget
// refuses it.
func TestModelConfigAPI_ATestOfAnotherTenantsModelAsksItsBudget(t *testing.T) {
	srv, _, prov := tenantModelsServer(t)
	spent := int64(0)
	srv.LimitsTracker().PutLimit(store.TokenLimitRow{TenantID: "acme", Scope: "tenant", HardLimit: &spent})
	_, err := srv.ModelConfig(modelCaller("ops", auth.ScopeAdmin), connector.ModelConfigRequest{Op: "test", Tenant: "acme", Model: "fast"})
	var limited *connector.TokenLimitError
	if !errors.As(err, &limited) || len(prov.waitForRequests(t, 0)) != 0 {
		t.Errorf("err = %v after %d call(s), want the tenant's budget to refuse", err, len(prov.waitForRequests(t, 0)))
	}
}
