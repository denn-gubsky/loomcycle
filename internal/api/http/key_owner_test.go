package http

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// quotaProvider answers 429 to the tenants in exhausted, as a vendor does to
// the account behind their key, and completes everyone else's run.
type quotaProvider struct {
	*keyedScriptedProvider
	exhausted map[string]bool
}

func (q *quotaProvider) ID() string { return "keyed" }
func (q *quotaProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	if q.exhausted[tools.RunIdentity(ctx).TenantID] {
		return nil, errors.New("keyed 429: rate_limit_error")
	}
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: "hi"}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1, Model: "km"}}
	close(ch)
	return ch, nil
}

const tieredRun = `{"agent":"tiered","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`

func keyOwnerPrincipal(tenant string) auth.Principal {
	return auth.Principal{TenantID: tenant, Subject: "u", Scopes: []string{auth.ScopeRunsCreate, auth.ScopeProvidersOperatorKey}}
}

// ownKeys gives each named tenant a tenant-scope key of its own.
func ownKeys(tenants ...string) func(context.Context, string, string, string, string) string {
	return func(_ context.Context, tenantID, _, _, name string) string {
		for _, t := range tenants {
			if t == tenantID && name == "KEYED_API_KEY" {
				return tenantID + "/tenant"
			}
		}
		return ""
	}
}

// A run that meets a 429 cools the model for the runs that use the same key:
// not for the operator's key, nor another tenant's, and not the other way
// round. Whole runs, so the loop's feedback wiring is what is tested.
func TestRun_RateLimitOnOneKeyLeavesOtherKeysTheModel(t *testing.T) {
	for _, tc := range []struct {
		name, exhausted    string
		available, refused []string
	}{
		{"a tenant's own key", "own-a", []string{"own-b", "operator-c"}, []string{"own-a"}},
		{"the operator's key", "operator-c", []string{"own-a", "own-b"}, []string{"operator-c", "operator-d"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := &quotaProvider{
				keyedScriptedProvider: &keyedScriptedProvider{scriptedProvider: &scriptedProvider{}, env: "KEYED_API_KEY"},
				exhausted:             map[string]bool{tc.exhausted: true},
			}
			srv, _ := operatorKeyTierServer(t, prov, false, nil)
			srv.SetCredOwner(ownKeys("own-a", "own-b"))

			if rr := postRun(srv, keyOwnerPrincipal(tc.exhausted), tieredRun); !strings.Contains(rr.Body.String(), "429") {
				t.Fatalf("the exhausted run should report its 429; status %d body %s", rr.Code, rr.Body.String())
			}
			for _, tenant := range tc.available {
				if rr := postRun(srv, keyOwnerPrincipal(tenant), tieredRun); rr.Code != http.StatusOK {
					t.Errorf("%s: status %d, want 200: another key's rate limit held it back; body %s", tenant, rr.Code, rr.Body.String())
				}
			}
			for _, tenant := range tc.refused {
				if rr := postRun(srv, keyOwnerPrincipal(tenant), tieredRun); rr.Code != http.StatusServiceUnavailable {
					t.Errorf("%s: status %d, want 503: its key is cooling", tenant, rr.Code)
				}
			}
		})
	}
}

// The provider fallback marks under the failing run's key too.
func TestFallback_MarksUnderTheRunsOwnKey(t *testing.T) {
	prov := &keyedScriptedProvider{scriptedProvider: &scriptedProvider{}, env: "KEYED_API_KEY"}
	srv, _ := operatorKeyTierServer(t, prov, false, nil)
	srv.SetCredOwner(ownKeys("own-a"))
	keys := &runKeys{ctx: context.Background(), tenantID: "own-a", agentName: "tiered", userID: "u"}
	srv.markStalledFn(keys)("keyed", "km", "boom")

	def := srv.cfg().Agents["tiered"]
	if _, _, _, err := srv.resolveAgentDef(context.Background(), def, "own-a", "u", "tiered", "", false); err == nil {
		t.Error("own-a resolved to the model its key stalled")
	}
	if _, _, _, err := srv.resolveAgentDef(context.Background(), def, "other", "u", "tiered", "", false); err != nil {
		t.Errorf("another tenant was held back: %v", err)
	}
	srv.clearStallFn(keys)("keyed", "km")
	if _, _, _, err := srv.resolveAgentDef(context.Background(), def, "own-a", "u", "tiered", "", false); err != nil {
		t.Errorf("own-a's success did not clear its stall: %v", err)
	}
}

// With nothing held against a provider no credential is read: the lookup would
// otherwise be added to every run start and every successful iteration.
func TestKeyOwner_NotLookedUpWithoutFeedback(t *testing.T) {
	prov := &keyedScriptedProvider{scriptedProvider: &scriptedProvider{}, env: "KEYED_API_KEY"}
	srv, _ := operatorKeyTierServer(t, prov, false, nil)
	var reads atomic.Int32
	srv.SetCredOwner(func(context.Context, string, string, string, string) string { reads.Add(1); return "" })
	def := srv.cfg().Agents["tiered"]
	resolveOnce := func() { _, _, _, _ = srv.resolveAgentDef(context.Background(), def, "t", "u", "tiered", "", false) }

	resolveOnce()
	srv.clearStallFn(&runKeys{ctx: context.Background(), tenantID: "t"})("keyed", "km")
	if n := reads.Load(); n != 0 {
		t.Fatalf("%d credential reads with nothing held against the provider, want 0", n)
	}
	srv.resolver.MarkRateLimitedFor("x", "keyed", "km", time.Minute)
	resolveOnce()
	if reads.Load() == 0 {
		t.Fatal("no credential read although the provider has feedback held against it")
	}
}

// A tenant reads its own key's state in the routing view.
func TestCallerSnapshot_ShowsTheTenantsOwnKey(t *testing.T) {
	prov := &keyedScriptedProvider{scriptedProvider: &scriptedProvider{}, env: "KEYED_API_KEY"}
	srv, _ := operatorKeyTierServer(t, prov, false, nil)
	srv.SetCredOwner(ownKeys("own-a"))
	srv.resolver.MarkRateLimited("keyed", "km", time.Minute)
	limited := func(tenant string, operatorView bool) bool {
		ctx := auth.WithPrincipal(context.Background(), keyOwnerPrincipal(tenant))
		return srv.callerSnapshot(ctx, operatorView)["keyed"].Models["km"].RateLimited
	}
	if limited("own-a", false) {
		t.Error("own-a is shown the operator key's rate limit")
	}
	if !limited("other", false) || !limited("own-a", true) {
		t.Error("a caller on the operator's key, or the operator's view, must show its rate limit")
	}
}
