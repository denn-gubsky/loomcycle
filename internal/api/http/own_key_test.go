package http

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/openai"
	"github.com/denn-gubsky/loomcycle/internal/resolve"
)

// ownKeyServer is a server whose tier model and pinned agent are on an OpenAI
// provider the operator holds no key for; tenant own-a holds one. vendor counts
// the requests that reached the provider and what they were sent with.
func ownKeyServer(t *testing.T, answer http.HandlerFunc) (srv *Server, has map[string]bool, calls *atomic.Int32) {
	t.Helper()
	calls = &atomic.Int32{}
	vendor := memoryServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer sk-own" {
			t.Errorf("the provider was called with Authorization %q, want the tenant's own key", got)
		}
		answer(w, r)
	}))
	prov, err := providers.NewDriver("openai", providers.DriverOptions{
		ID: "keyed", BaseURL: vendor.URL, APIKey: providers.NoOperatorKey, KeyEnvName: "KEYED_API_KEY", HTTPClient: vendor.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	srv, _ = operatorKeyTierServer(t, prov, false, nil)
	srv.cfg().Agents["pinned"] = config.AgentDef{Provider: "keyed", Model: "km", SystemPrompt: "you are pinned"}
	srv.resolver.SetOwnKeyOnly("keyed", "KEYED_API_KEY not set")
	return srv, setOwnKeys(srv, "own-a"), calls
}

func completes(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/event-stream")
	fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"+
		"data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
}

func runOf(agent string) string { return strings.Replace(tieredRun, `"tiered"`, `"`+agent+`"`, 1) }

// A tenant with its own key runs on a provider the server has no key for, by
// tier and by pin; a tenant without one is refused before the provider is
// called.
func TestRun_OwnKeyServesAProviderTheOperatorHasNoKeyFor(t *testing.T) {
	srv, _, calls := ownKeyServer(t, completes)
	for _, agent := range []string{"tiered", "pinned"} {
		rr := postRun(srv, keyOwnerPrincipal("own-a"), runOf(agent))
		if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "hello") {
			t.Errorf("%s with its own key: status %d body %s", agent, rr.Code, rr.Body.String())
		}
	}
	served := calls.Load()
	if served != 2 {
		t.Fatalf("%d provider calls, want 2", served)
	}
	if rr := postRun(srv, keyOwnerPrincipal("other"), runOf("tiered")); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("tier run without a key: status %d, want 503; body %s", rr.Code, rr.Body.String())
	}
	rr := postRun(srv, keyOwnerPrincipal("other"), runOf("pinned"))
	if rr.Code == http.StatusOK || !strings.Contains(rr.Body.String(), "not configured (set KEYED_API_KEY") {
		t.Errorf("pinned run without a key: status %d body %s, want it refused as not configured", rr.Code, rr.Body.String())
	}
	if calls.Load() != served {
		t.Error("a run without a key reached the provider")
	}
}

// Nothing probes such a provider, so a failure on it has to be remembered under
// the key that met it: a 429 cools it for that tenant, not for another one.
func TestRun_OwnKeyOnlyProviderCoolsPerKey(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		limited := true
		srv, has, _ := ownKeyServer(t, func(w http.ResponseWriter, r *http.Request) {
			if limited {
				w.Header().Set("Retry-After", "1") // the driver's own backoff takes two minutes
				http.Error(w, `{"error":"rate_limit"}`, http.StatusTooManyRequests)
				return
			}
			completes(w, r)
		})
		has["own-b"] = true
		postRun(srv, keyOwnerPrincipal("own-a"), tieredRun)
		limited = false
		if rr := postRun(srv, keyOwnerPrincipal("own-a"), tieredRun); rr.Code != http.StatusServiceUnavailable {
			t.Errorf("own-a: status %d, want 503 while its key cools", rr.Code)
		}
		if rr := postRun(srv, keyOwnerPrincipal("own-b"), tieredRun); rr.Code != http.StatusOK {
			t.Errorf("own-b: status %d, want 200; body %s", rr.Code, rr.Body.String())
		}
	})
}

// A gateway call with no key of the caller's own, and the operator's model list:
// they answer "not configured", as they did when the provider was not built.
func TestOwnKeyOnly_OperatorKeySurfacesAnswerNotConfigured(t *testing.T) {
	srv, _, calls := ownKeyServer(t, completes)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/_llm/chat", bytes.NewBufferString(
		`{"provider":"keyed","model":"km","messages":[{"role":"user","content":"hi"}]}`))
	srv.handleLLMChat(rr, req)
	if rr.Code != http.StatusBadRequest || !strings.Contains(rr.Body.String(), "provider_unavailable") {
		t.Errorf("gateway: status %d body %s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/v1/_providers/keyed/models", nil)
	req.SetPathValue("id", "keyed")
	srv.handleProviderModels(rr, req)
	if rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "provider_unavailable") {
		t.Errorf("model list: status %d body %s", rr.Code, rr.Body.String())
	}
	if calls.Load() != 0 {
		t.Error("the provider was called")
	}
}

// The routing view shows the provider as usable to the tenant that can use it.
func TestCallerSnapshot_OwnKeyOnlyProviderIsUsableToItsHolder(t *testing.T) {
	srv, _, _ := ownKeyServer(t, completes)
	available := func(tenant, model string) bool {
		snap := srv.callerSnapshot(withPrincipalCtx(tenant), false)
		av, _, _, _ := availStatus(snap, "keyed", model)
		return av
	}
	if !available("own-a", "km") {
		t.Error("own-a holds a key, but is shown the provider as unavailable")
	}
	if available("own-a", "km-*") {
		t.Error("a pattern has no catalogue to match, but is shown as available")
	}
	if available("other", "km") {
		t.Error("a tenant without a key is shown the provider as available")
	}
}

func withPrincipalCtx(tenant string) context.Context {
	return auth.WithPrincipal(context.Background(), keyOwnerPrincipal(tenant))
}

// The operator's key is set but the provider refuses it: a tenant with its own
// key still runs, by tier and by pin, and is shown the provider as usable; one
// without is refused before the provider is called.
func TestRun_OwnKeyServesAProviderThatRefusesTheOperatorsKey(t *testing.T) {
	srv, _, calls := ownKeyServer(t, completes)
	srv.resolver.SetReachable("keyed", true, []string{"km"}, "")
	srv.resolver.SetKeyRefused("keyed", "operator key refused: 401")
	for _, agent := range []string{"tiered", "pinned"} {
		if rr := postRun(srv, keyOwnerPrincipal("own-a"), runOf(agent)); rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "hello") {
			t.Errorf("%s with its own key: status %d body %s", agent, rr.Code, rr.Body.String())
		}
	}
	served := calls.Load()
	if served != 2 {
		t.Fatalf("%d provider calls, want 2", served)
	}
	if rr := postRun(srv, keyOwnerPrincipal("other"), tieredRun); rr.Code != http.StatusServiceUnavailable {
		t.Errorf("without a key: status %d, want 503; body %s", rr.Code, rr.Body.String())
	}
	if calls.Load() != served {
		t.Error("a run without a key reached the provider")
	}
	for tenant, want := range map[string]bool{"own-a": true, "other": false} {
		for _, model := range []string{"km", "unlisted"} {
			if got, _, _, _ := availStatus(srv.callerSnapshot(withPrincipalCtx(tenant), false), "keyed", model); got != want {
				t.Errorf("%s is shown %s available = %v, want %v", tenant, model, got, want)
			}
		}
	}
}

// The model configuration agrees: the provider is up for the tenant whose key
// it takes, and down for the one that would use the operator's.
func TestModelConfigAPI_ARefusedOperatorKeyLeavesTheTenantsProviderReachable(t *testing.T) {
	srv, _, prov := tenantModelsServer(t)
	srv.providers = &stubResolver{p: keyedRecordingProvider{prov}}
	srv.credHolder = func(_ context.Context, tenant, _, _, name string) (string, string, bool) {
		return "tenant", tenant, tenant == "acme" && name == "PRIMARY_API_KEY"
	}
	srv.resolver.SetKeyRefused("primary", "401")
	for tenant, want := range map[string]bool{"acme": true, "beta": false} {
		res, err := srv.ModelConfig(modelCaller(tenant, auth.ScopeTenant), connector.ModelConfigRequest{Op: "get"})
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, p := range res.Providers {
			if p.ID == "primary" {
				found = true
				if p.Reachable == nil || *p.Reachable != want {
					t.Errorf("%s: reachable = %v, want %v", tenant, p.Reachable, want)
				}
			}
		}
		if !found {
			t.Fatalf("%s: primary is not listed", tenant)
		}
	}
}

// Where a tier names a pattern, the views show the model the caller's run would
// get, and a resumed run finds the model it started with.
func TestViews_OwnKeyExpandsAPatternWhileTheOperatorsKeyIsRefused(t *testing.T) {
	srv, _, _ := ownKeyServer(t, completes)
	srv.cfg().Models = map[string]config.ModelRef{"newest": {Provider: "keyed", ModelPattern: "km-*"}}
	srv.cfg().Tiers["middle"] = []config.TierCandidate{{Model: "newest"}}
	srv.SetResolver(resolve.NewResolver([]string{"keyed"}, map[string][]resolve.Candidate{
		"middle": {{Provider: "keyed", ModelPattern: "km-*"}},
	}))
	srv.resolver.SetReachable("keyed", true, []string{"km-1"}, "")
	srv.resolver.SetKeyRefused("keyed", "401")
	for tenant, want := range map[string]bool{"own-a": true, "other": false} {
		view := routingForPrincipal(t, srv, keyOwnerPrincipal(tenant))
		c := view.UserTiers[0].Tiers[0].Cascade[0]
		if got := c.Model == "km-1" && boolIs(c.Available, true) && boolIs(c.Selected, true); got != want {
			t.Errorf("routing view of %s shows km-1 selected = %v, want %v: %+v", tenant, got, want, c)
		}
		active := false
		for _, m := range srv.buildConfig(withPrincipalCtx(tenant), configViewAuthed).Models {
			active = active || m.Model == "km-1" && m.Active
		}
		if active != want {
			t.Errorf("config view of %s shows km-1 active = %v, want %v", tenant, active, want)
		}
		if _, ok := srv.providerForModel(context.Background(), srv.cfg().Agents["tiered"], tenant, "", "tiered", "", false, "km-1"); ok != want {
			t.Errorf("a resumed run of %s keeps km-1 = %v, want %v", tenant, ok, want)
		}
	}
}
