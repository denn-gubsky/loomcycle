package http

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/providerbuild"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/openai"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/transcribe"
)

// ownEndpoint is an OpenAI-compatible server of a tenant's that answers with
// its name and a fixed usage.
func ownEndpoint(t *testing.T, name string) (ts *httptest.Server, calls *atomic.Int64) {
	t.Helper()
	calls = &atomic.Int64{}
	ts = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+name+"-key" {
			http.Error(w, "whose key is this", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodGet {
			fmt.Fprintf(w, `{"data":[{"id":"%s-large"}]}`, name)
			return
		}
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"content\":\"from %s\"},\"finish_reason\":\"stop\"}]}\n\n", name)
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500}}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(ts.Close)
	return ts, calls
}

// operatorsRegistry knows the operator's providers and no other.
type operatorsRegistry struct{ p providers.Provider }

func (r operatorsRegistry) Get(id string) (providers.Provider, error) {
	if id != "primary" && id != "secondary" {
		return nil, fmt.Errorf("unknown provider %q", id)
	}
	return r.p, nil
}

// ownProviderServer is tenantModelsServer with acme and beta allowed to add
// providers, whose keys are the ones in keys (tenant → key; none = not stored).
func ownProviderServer(t *testing.T, keys map[string]string) (*Server, *httptest.Server, *recordingScriptedProvider) {
	t.Helper()
	srv, ts, prov := tenantModelsServer(t)
	srv.providers = operatorsRegistry{prov}
	srv.SetCredHolder(func(_ context.Context, tenant, _, _, name string) (string, string, bool) {
		return "tenant", "", name == "LLM_KEY" && keys[tenant] != ""
	})
	srv.SetOwnProviderBuilder(func(tenant, id string, p modelconfig.OwnProvider) (providers.Provider, error) {
		return providerbuild.OwnProvider(providerbuild.Own{ID: id, Driver: p.Driver, BaseURL: p.BaseURL, PrivateHosts: []string{"127.0.0.1"},
			TLS: &tls.Config{RootCAs: trusted}, Key: func(context.Context) (providers.CredentialResolution, error) {
				if keys[tenant] == "" {
					return providers.CredentialResolution{}, fmt.Errorf("%w: there is no credential named %s", providers.ErrOwnProviderKey, p.Credential)
				}
				return providers.CredentialResolution{Value: keys[tenant], Scope: "tenant"}, nil
			}})
	})
	for _, tenant := range []string{"acme", "beta"} {
		if err := srv.ModelConfigManager().SetPolicy(t.Context(), tenant, []byte(`{"own_providers":true}`), "ops"); err != nil {
			t.Fatal(err)
		}
	}
	return srv, ts, prov
}

// trusted holds the certificate every httptest server uses.
var trusted = func() *x509.CertPool {
	ts := httptest.NewTLSServer(http.NotFoundHandler())
	defer ts.Close()
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	return pool
}()

func ownLayer(url, model string) string {
	return `{"providers":{"gateway":{"driver":"openai","base_url":"` + url + `/v1","credential":"LLM_KEY"}},
		"tiers":{"middle":[{"provider":"gateway","model":"` + model + `"}]},
		"pricing":{"currency":"EUR","models":{"gateway/` + model + `":{"input":2000,"output":4000}}}}`
}

func TestOwnProviders_ATenantsEndpointServesItsRunsAndIsCounted(t *testing.T) {
	keys := map[string]string{"acme": "acme-key", "beta": "beta-key"}
	srv, ts, prov := ownProviderServer(t, keys)
	acme, acmeCalls := ownEndpoint(t, "acme")
	beta, betaCalls := ownEndpoint(t, "beta")
	setModels(t, srv, store.ModelConfigTenant, "acme", ownLayer(acme.URL, "acme-large"))
	// The same name in another tenant is another endpoint.
	setModels(t, srv, store.ModelConfigTenant, "beta", ownLayer(beta.URL, "beta-large"))
	// Its own provider needs no key of the operator's.
	if err := srv.ModelConfigManager().SetPolicy(t.Context(), "acme", []byte(`{"own_providers":true,"operator_key":"deny","providers":["primary"]}`), "ops"); err != nil {
		t.Fatal(err)
	}
	for _, tenant := range []string{"acme", "beta", "acme"} {
		code, body := postRoutedRun(t, ts, `{"agent":"router","tenant_id":"`+tenant+`",`+routedSegments+`}`)
		if code != 200 || !strings.Contains(body, "from "+tenant) {
			t.Fatalf("%s: %d %s", tenant, code, body)
		}
	}
	if acmeCalls.Load() != 2 || betaCalls.Load() != 1 || len(prov.waitForRequests(t, 0)) != 0 {
		t.Errorf("acme's got %d calls, beta's %d, the operator's %d", acmeCalls.Load(), betaCalls.Load(), len(prov.waitForRequests(t, 0)))
	}
	// 1000 × 2000 + 500 × 4000 per million, a run.
	usage := modelConfigHTTP(t, ts, "GET", "/v1/_usage?tenant=beta&group_by=provider,source", "", 200, nil)
	for _, want := range []string{`"provider":"gateway"`, `"credential_source":"tenant"`, `"cost":4`, `"EUR"`} {
		if !strings.Contains(strings.ReplaceAll(usage, " ", ""), want) {
			t.Errorf("beta's usage has no %s: %s", want, usage)
		}
	}
	if srv.throughput.MedianCallMs("gateway", "acme-large") != 0 {
		t.Error("a tenant's provider is in the deployment's statistics")
	}
	if routing := modelConfigHTTP(t, ts, "GET", "/v1/_routing?tenant=acme", "", 200, nil); !strings.Contains(routing, `"acme-large"`) || strings.Contains(routing, "beta-large") {
		t.Errorf("acme's routing: %s", routing)
	}
	// The page can list its models and try one.
	var got connector.ModelConfigResult
	modelConfigHTTP(t, ts, "GET", "/v1/_model_config/providers/gateway/models?tenant=acme", "", 200, &got)
	if len(got.Models) != 1 || got.Models[0] != "acme-large" {
		t.Errorf("models: %v", got.Models)
	}
	got = connector.ModelConfigResult{}
	modelConfigHTTP(t, ts, "POST", "/v1/_model_config:test?tenant=acme", `{"provider":"gateway","model":"acme-large"}`, 200, &got)
	if got.Test == nil || !got.Test.OK || got.Test.Answer != "from acme" || got.Test.Cost == 0 {
		t.Errorf("test: %+v", got.Test)
	}
}

func TestOwnProviders_AnEntryThatCannotBeUsedRefusesTheRun(t *testing.T) {
	keys := map[string]string{}
	srv, ts, prov := ownProviderServer(t, keys)
	acme, calls := ownEndpoint(t, "acme")
	setModels(t, srv, store.ModelConfigTenant, "acme", ownLayer(acme.URL, "acme-large"))
	run := func() string {
		_, body := postRoutedRun(t, ts, `{"agent":"router","tenant_id":"acme",`+routedSegments+`}`)
		return body
	}
	info := func() connector.ModelConfigProvider {
		var got connector.ModelConfigResult
		modelConfigHTTP(t, ts, "GET", "/v1/_model_config?tenant=acme", "", 200, &got)
		for _, p := range got.Providers {
			if p.ID == "gateway" {
				return p
			}
		}
		t.Fatal("the page does not list the tenant's provider")
		return connector.ModelConfigProvider{}
	}
	if p := info(); !p.Own || p.Key != connector.ModelConfigKeyMissing || p.KeyName != "LLM_KEY" {
		t.Errorf("before the key is stored: %+v", p)
	}
	if body := run(); !strings.Contains(body, "no credential named LLM_KEY") {
		t.Errorf("without a key: %s", body)
	}
	keys["acme"] = "acme-key" // stored after the provider was added
	if p := info(); p.Key != connector.ModelConfigKeyTenant {
		t.Errorf("after: %+v", p)
	}
	if body := run(); !strings.Contains(body, "from acme") {
		t.Errorf("with a key: %s", body)
	}
	if err := srv.ModelConfigManager().SetPolicy(t.Context(), "acme", []byte(`{}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if body := run(); !strings.Contains(body, "does not let this tenant") {
		t.Errorf("with own_providers off again: %s", body)
	}
	if p := info(); !p.Own || !strings.Contains(p.Refused, "does not let this tenant") || p.Driver != "openai" || p.Key != connector.ModelConfigKeyTenant {
		t.Errorf("the page's entry of it: %+v", p)
	}
	if _, err := srv.providerFor(t.Context(), "acme", "gateway"); err == nil {
		t.Error("the name leads to a provider though the tenant's is not usable")
	}
	if calls.Load() != 1 || len(prov.waitForRequests(t, 0)) != 0 {
		t.Errorf("%d calls of the tenant's, %d of the operator's", calls.Load(), len(prov.waitForRequests(t, 0)))
	}
}

func TestOwnProviders_ADriverIsKeptUntilItsEntryChanges(t *testing.T) {
	built := 0
	o := ownProviders{build: func(string, string, modelconfig.OwnProvider) (providers.Provider, error) {
		built++
		return &recordingScriptedProvider{}, nil
	}}
	a, b := modelconfig.OwnProvider{BaseURL: "https://a"}, modelconfig.OwnProvider{BaseURL: "https://b"}
	get := func(tenant string, all map[string]modelconfig.OwnProvider) {
		if _, err := o.get(tenant, "x", all); err != nil {
			t.Fatal(err)
		}
	}
	get("t", map[string]modelconfig.OwnProvider{"x": a, "y": a})
	get("t", map[string]modelconfig.OwnProvider{"x": a, "y": a})
	get("other", map[string]modelconfig.OwnProvider{"x": a})
	if _, err := o.get("t", "y", map[string]modelconfig.OwnProvider{"x": a, "y": a}); err != nil || built != 3 {
		t.Fatalf("built %d, %v", built, err)
	}
	get("t", map[string]modelconfig.OwnProvider{"x": b})
	if built != 4 || len(o.built["t"]) != 1 {
		t.Errorf("built %d; kept %v", built, o.built["t"])
	}
	if _, err := (&ownProviders{}).get("t", "x", nil); err == nil || errors.Is(err, providers.ErrOwnProviderKey) {
		t.Errorf("without a builder: %v", err)
	}
}

// An inherited list runs in the operator's provider order, which cannot name the
// tenant's provider: the alias must lead there, not be skipped for the next entry.
func TestOwnProviders_AnAliasPointedAtOneIsRunInAnInheritedList(t *testing.T) {
	for name, order := range map[string][]string{"an order": {"primary", "secondary"}, "no order": nil} {
		srv, ts, prov := ownProviderServer(t, map[string]string{"acme": "acme-key"})
		cfg := srv.cfg()
		cfg.ProviderPriority = order
		cfg.UserTiers = map[string]config.UserTier{"default": {}}
		cfg.Tiers = map[string][]config.TierCandidate{"middle": {{Model: "fast"}}}
		if order != nil {
			cfg.Tiers["middle"] = append(cfg.Tiers["middle"], config.TierCandidate{Provider: "secondary", Model: "model-b"})
		}
		acme, calls := ownEndpoint(t, "acme")
		setModels(t, srv, store.ModelConfigTenant, "acme", `{"providers":{"gateway":{"driver":"openai","base_url":"`+acme.URL+`/v1","credential":"LLM_KEY"}},
			"models":{"fast":{"provider":"gateway","model":"acme-large"}}}`)
		code, body := postRoutedRun(t, ts, `{"agent":"router","tenant_id":"acme",`+routedSegments+`}`)
		if code != 200 || !strings.Contains(body, "from acme") || calls.Load() != 1 || len(prov.waitForRequests(t, 0)) != 0 {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
}

// A run can outlive the entry it runs on, and the operator can then take the name.
func TestOwnProviders_ARunStillOnOneIsNeverTakenForTheOperators(t *testing.T) {
	srv, _, _ := ownProviderServer(t, map[string]string{"acme": "acme-key"})
	acme, _ := ownEndpoint(t, "acme")
	setModels(t, srv, store.ModelConfigTenant, "acme", ownLayer(acme.URL, "acme-large"))
	p, err := srv.providerFor(t.Context(), "acme", "gateway")
	if err != nil {
		t.Fatal(err)
	}
	keys := &runKeys{ctx: srv.withRunCredentials(tools.WithRunIdentity(t.Context(), tools.RunIdentityValue{TenantID: "acme"})), tenantID: "acme"}
	events, err := p.Call(keys.ctx, providers.Request{Model: "acme-large"})
	if err != nil {
		t.Fatal(err)
	}
	for range events {
	}
	own := srv.usedKeyOwner(keys, "gateway")
	idle := &runKeys{ctx: t.Context(), tenantID: "acme"} // has not called yet
	if err := srv.ModelConfigManager().SetPolicy(t.Context(), "acme", []byte(`{}`), "ops"); err != nil {
		t.Fatal(err)
	}
	if own == "" || srv.usedKeyOwner(keys, "gateway") != own || srv.usedKeyOwner(idle, "gateway") != own {
		t.Errorf("the policy withdrawn: %q, then %q and %q", own, srv.usedKeyOwner(keys, "gateway"), srv.usedKeyOwner(idle, "gateway"))
	}
	setModels(t, srv, store.ModelConfigTenant, "acme", `{"providers":null,"tiers":null,"pricing":null}`)
	if srv.usedKeyOwner(keys, "gateway") != own {
		t.Error("the entry removed: a failure would hold back the operator's provider of that name")
	}
	if _, err := srv.providerFor(t.Context(), "acme", "primary"); err != nil || len(srv.own.built["acme"]) != 0 {
		t.Errorf("drivers kept for a tenant with no provider of its own: %v, %v", srv.own.built["acme"], err)
	}
}

// The tier OCR reads a page with is the tenant's, so its provider can be too.
func TestOwnProviders_OCRGoesToTheProviderItsTierNames(t *testing.T) {
	srv, _, _ := ownProviderServer(t, map[string]string{"acme": "acme-key"})
	acme, calls := ownEndpoint(t, "acme")
	setModels(t, srv, store.ModelConfigTenant, "acme", ownLayer(acme.URL, "acme-large"))
	srv.cfg().Transcription = config.TranscriptionConfig{OCR: &config.OCRConfig{Engine: config.OCREngineVision}}
	ocr, err := srv.FileOCR()
	if err != nil {
		t.Fatal(err)
	}
	ctx := tools.WithRunIdentity(t.Context(), tools.RunIdentityValue{TenantID: "acme"})
	plan, err := ocr.Engine.Plan(ctx, "image/png", "")
	if err != nil || plan.Provider != "gateway" {
		t.Fatalf("plan %+v: %v", plan, err)
	}
	var img bytes.Buffer
	if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 32, 32))); err != nil {
		t.Fatal(err)
	}
	page, err := transcribe.NewUnit(bytes.NewReader(img.Bytes()), 0, int64(img.Len()), "image/png")
	if err != nil {
		t.Fatal(err)
	}
	res, err := ocr.Engine.OCR(ctx, plan, page, transcribe.OCROptions{})
	if err != nil || calls.Load() != 1 {
		t.Errorf("%+v: %v, %d calls", res, err, calls.Load())
	}
}
