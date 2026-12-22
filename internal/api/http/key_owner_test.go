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
	onCall    func() // runs once the key is taken, before the vendor answers
}

func (q *quotaProvider) ID() string { return "keyed" }
func (q *quotaProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	// As every driver does before it sends.
	if _, _, _, err := providers.ResolveKeyOrOperator(ctx, q.env, "sk-operator"); err != nil {
		return nil, err
	}
	if q.onCall != nil {
		q.onCall()
	}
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

// setOwnKeys gives each named tenant a tenant-scope key of its own, and returns
// the live set.
func setOwnKeys(srv *Server, tenants ...string) map[string]bool {
	has := map[string]bool{}
	for _, t := range tenants {
		has[t] = true
	}
	srv.SetCredentialResolver(func(ctx context.Context, name string) (providers.CredentialResolution, bool, error) {
		if !has[tools.RunIdentity(ctx).TenantID] || name != "KEYED_API_KEY" {
			return providers.CredentialResolution{}, false, nil
		}
		return providers.CredentialResolution{Value: "sk-own", Scope: "tenant"}, true, nil
	})
	srv.SetCredHolder(func(_ context.Context, tenantID, _, _, name string) (string, string, bool) {
		return "tenant", "", has[tenantID] && name == "KEYED_API_KEY"
	})
	return has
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
			setOwnKeys(srv, "own-a", "own-b")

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

// A tenant that deletes its key while its call is under way still owns the 429
// that call meets: charged to the operator's key it would cool the model for
// every tenant.
func TestRun_KeyDeletedDuringTheCallIsNotChargedToTheOperator(t *testing.T) {
	prov := &quotaProvider{
		keyedScriptedProvider: &keyedScriptedProvider{scriptedProvider: &scriptedProvider{}, env: "KEYED_API_KEY"},
		exhausted:             map[string]bool{"own-a": true},
	}
	srv, _ := operatorKeyTierServer(t, prov, false, nil)
	has := setOwnKeys(srv, "own-a")
	prov.onCall = func() { delete(has, "own-a") }
	if rr := postRun(srv, keyOwnerPrincipal("own-a"), tieredRun); !strings.Contains(rr.Body.String(), "429") {
		t.Fatalf("status %d body %s, want the run's 429", rr.Code, rr.Body.String())
	}
	if rr := postRun(srv, keyOwnerPrincipal("other"), tieredRun); rr.Code != http.StatusOK {
		t.Errorf("another tenant: status %d, want 200; body %s", rr.Code, rr.Body.String())
	}
}

// What a run's calls met is recorded and cleared under the key they used.
func TestKeyFeedback_MarksAndClearsUnderTheRunsOwnKey(t *testing.T) {
	prov := &keyedScriptedProvider{scriptedProvider: &scriptedProvider{}, env: "KEYED_API_KEY"}
	srv, _ := operatorKeyTierServer(t, prov, false, nil)
	setOwnKeys(srv, "own-a")
	ctx := srv.withRunCredentials(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "own-a", UserID: "u"}))
	if _, _, _, err := providers.ResolveKeyOrOperator(ctx, "KEYED_API_KEY", "sk-operator"); err != nil {
		t.Fatal(err)
	}
	keys := &runKeys{ctx: ctx, tenantID: "own-a", agentName: "tiered", userID: "u"}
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
	srv.SetCredHolder(func(context.Context, string, string, string, string) (string, string, bool) {
		reads.Add(1)
		return "", "", false
	})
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
	setOwnKeys(srv, "own-a")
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

// Two calls of one run overlap and the key is deleted between them: the first
// went out on the tenant's key, so its failure stays the tenant's although the
// second was given the operator's.
func TestUsedKeyOwner_OwnKeyIsNotReplacedByTheOperators(t *testing.T) {
	prov := &keyedScriptedProvider{scriptedProvider: &scriptedProvider{}, env: "KEYED_API_KEY"}
	srv, _ := operatorKeyTierServer(t, prov, false, nil)
	has := setOwnKeys(srv, "own-a")
	ctx := srv.withRunCredentials(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "own-a", UserID: "u"}))
	keys := &runKeys{ctx: ctx, tenantID: "own-a", userID: "u"}
	take := func() string {
		_, source, _, err := providers.ResolveKeyOrOperator(ctx, "KEYED_API_KEY", "sk-operator")
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	first := take()
	delete(has, "own-a")
	if second := take(); first != "tenant" || second != "operator" {
		t.Fatalf("keys used = %q then %q, want tenant then operator", first, second)
	}
	srv.markRateLimitedFn("", keys)("keyed", "km", 0)
	if srv.resolver.Snapshot()["keyed"].Models["km"].RateLimited {
		t.Error("the tenant's 429 cooled the model on the operator's key")
	}
}
