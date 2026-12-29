package http

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/errclassify"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/storetest"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// registerCallers are the callers of the registration tests: two members and an
// operator of acme, an operator of another tenant, and the two that are nobody's
// tenant operator but the deployment's.
func registerCallers(t *testing.T) map[string]context.Context {
	t.Helper()
	scopes, err := auth.GrantableUserScopes("tenant")
	if err != nil {
		t.Fatal(err)
	}
	as := func(p auth.Principal) context.Context { return auth.WithPrincipal(context.Background(), p) }
	return map[string]context.Context{
		"bob":           as(auth.Principal{TenantID: "acme", Subject: "bob", Scopes: scopes, TokenDefID: "t1"}),
		"bob again":     as(auth.Principal{TenantID: "acme", Subject: "bob", Scopes: scopes, TokenDefID: "t2"}),
		"eve":           as(auth.Principal{TenantID: "acme", Subject: "eve", Scopes: scopes}),
		"ops":           as(auth.Principal{TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant}}),
		"other ops":     as(auth.Principal{TenantID: "acme", Subject: "ops2", Scopes: []string{auth.ScopeTenant}}),
		"acme admin":    as(auth.Principal{TenantID: "acme", Subject: "root", Scopes: []string{auth.ScopeAdmin}}),
		"globex ops":    as(auth.Principal{TenantID: "globex", Subject: "ops", Scopes: []string{auth.ScopeTenant}}),
		"admin":         as(auth.Principal{Subject: "root", Scopes: []string{auth.ScopeAdmin}}),
		"tenantless":    as(auth.Principal{Subject: "ops", Scopes: []string{auth.ScopeTenant}}),
		"no sign-in":    context.Background(),
		"legacy":        as(auth.Principal{Subject: "default", Legacy: true}),
		"bob elsewhere": as(auth.Principal{TenantID: "globex", Subject: "bob", Scopes: scopes}),
	}
}

func registerReq(name, prompt string) connector.RegisterAgentRequest {
	return connector.RegisterAgentRequest{Name: name, SystemPrompt: prompt, Tools: []string{"Read"}}
}

// registeredPrompt is the system prompt of tenant's live registration of name,
// "" when there is none.
func registeredPrompt(t *testing.T, st store.Store, tenant, name string) string {
	t.Helper()
	row, err := st.DynamicAgentGet(context.Background(), tenant, name)
	if err != nil {
		return ""
	}
	var def config.AgentDef
	if err := json.Unmarshal(row.Definition, &def); err != nil {
		t.Fatal(err)
	}
	return def.SystemPrompt
}

// TestRegisterAgent_AMemberChangesOnlyItsOwnRegistration (RFC HP amendment
// 2026-12-29): a member removes or replaces the registration it made, with any
// token, and no other; an operator changes any in its tenant. Without it a
// member removes an operator's registration and then makes its own version of
// the name active, which the promote guard refuses while the name is registered.
func TestRegisterAgent_AMemberChangesOnlyItsOwnRegistration(t *testing.T) {
	h := newReviewHarness(t)
	callers := registerCallers(t)
	n := 0
	const unrecorded = "a server before the record"
	for by, may := range map[string]string{
		"bob":        "bob, bob again, ops, other ops, acme admin",
		"eve":        "eve, ops, other ops, acme admin",
		"ops":        "ops, other ops, acme admin",
		"acme admin": "ops, other ops, acme admin",
		unrecorded:   "ops, other ops, acme admin",
	} {
		for _, who := range []string{"bob", "bob again", "eve", "ops", "other ops", "acme admin"} {
			for _, change := range []string{"unregister", "replace"} {
				t.Run(by+"/"+who+"/"+change, func(t *testing.T) {
					n++
					name := fmt.Sprintf("desk-%d", n)
					if by == unrecorded {
						def, _ := json.Marshal(config.AgentDef{SystemPrompt: "first", Tools: []string{"Read"}})
						storetest.PutRegistration(t, h.st, store.DynamicAgent{TenantID: "acme", Name: name, Definition: def, CreatedAt: time.Now()})
					} else if _, err := h.srv.RegisterAgent(callers[by], registerReq(name, "first")); err != nil {
						t.Fatalf("register: %v", err)
					}

					want := map[string]string{"unregister": "", "replace": "second"}[change]
					var err error
					if change == "unregister" {
						err = h.srv.UnregisterAgent(callers[who], name)
					} else {
						_, err = h.srv.RegisterAgent(callers[who], registerReq(name, "second"))
					}
					allowed := strings.Contains(", "+may+",", ", "+who+",")
					switch {
					case allowed && err != nil:
						t.Errorf("refused: %v", err)
					case !allowed && err == nil:
						t.Error("allowed")
					case !allowed:
						want = "first"
						for _, subject := range []string{"eve", "bob", "ops", "root"} {
							if strings.Contains(err.Error(), subject) {
								t.Errorf("the refusal names %s: %v", subject, err)
							}
						}
					}
					if got := registeredPrompt(t, h.st, "acme", name); got != want {
						t.Errorf("the registration now holds %q, want %q", got, want)
					}
				})
			}
		}
	}
}

// TestRegisterAgent_OnlyAnAdminChangesASharedTierRegistration: a registration
// with no tenant is every tenant's, so a tenant's operator does not reach it.
func TestRegisterAgent_OnlyAnAdminChangesASharedTierRegistration(t *testing.T) {
	for who, may := range map[string]bool{"admin": true, "legacy": true, "no sign-in": true, "tenantless": false, "ops": false, "bob": false} {
		for _, change := range []string{"unregister", "replace"} {
			h := newReviewHarness(t)
			callers := registerCallers(t)
			if _, err := h.srv.RegisterAgent(callers["admin"], registerReq("desk", "first")); err != nil {
				t.Fatalf("register: %v", err)
			}
			// ops and bob reach only their own tenant, so for them it is a name
			// nobody registered there.
			want := map[string]string{"unregister": "", "replace": "second"}[change]
			if change == "unregister" {
				_ = h.srv.UnregisterAgent(callers[who], "desk")
			} else {
				_, _ = h.srv.RegisterAgent(callers[who], registerReq("desk", "second"))
			}
			if !may {
				want = "first"
			}
			if got := registeredPrompt(t, h.st, "", "desk"); got != want {
				t.Errorf("%s, %s: the shared registration now holds %q, want %q", who, change, got, want)
			}
		}
	}
}

// TestRegisterAgent_AnEndedRegistrationFreesTheName: once an operator's
// registration has expired, swept or not, or was removed, a member registers the
// name, and holds it. Removing a name nobody registered stays no error, and
// another tenant's registration of the name is not looked at.
func TestRegisterAgent_AnEndedRegistrationFreesTheName(t *testing.T) {
	h := newReviewHarness(t)
	callers := registerCallers(t)
	if _, err := h.srv.RegisterAgent(callers["globex ops"], registerReq("desk", "globex")); err != nil {
		t.Fatal(err)
	}
	def, _ := json.Marshal(config.AgentDef{SystemPrompt: "expired", Tools: []string{"Read"}})
	storetest.PutRegistration(t, h.st, store.DynamicAgent{TenantID: "acme", Name: "desk", Definition: def,
		CreatedAt: time.Now().Add(-time.Hour), ExpiresAt: time.Now().Add(-time.Minute)})
	if err := h.srv.UnregisterAgent(callers["bob"], "desk"); err != nil {
		t.Errorf("removing a name nobody has registered: %v", err)
	}
	if _, err := h.srv.RegisterAgent(callers["bob"], registerReq("desk", "bob's")); err != nil {
		t.Fatalf("registering a name whose registration expired: %v", err)
	}
	if err := h.srv.UnregisterAgent(callers["eve"], "desk"); err == nil {
		t.Error("eve removed bob's registration")
	}
	if err := h.srv.UnregisterAgent(callers["bob elsewhere"], "desk"); err == nil {
		t.Error("a member of globex removed its operator's registration")
	}
	if got := registeredPrompt(t, h.st, "acme", "desk"); got != "bob's" {
		t.Errorf("acme's registration holds %q", got)
	}
	if got := registeredPrompt(t, h.st, "globex", "desk"); got != "globex" {
		t.Errorf("globex's registration holds %q", got)
	}
	if err := h.srv.UnregisterAgent(callers["ops"], "desk"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.srv.RegisterAgent(callers["eve"], registerReq("desk", "eve's")); err != nil {
		t.Errorf("registering a name an operator freed: %v", err)
	}
}

// unsettledStore answers every registration write as if another call had
// changed the name in between.
type unsettledStore struct{ store.Store }

func (unsettledStore) DynamicAgentPut(context.Context, store.DynamicAgent, time.Time) (bool, error) {
	return false, nil
}

func (unsettledStore) DynamicAgentDelete(context.Context, string, string, time.Time) (bool, error) {
	return false, nil
}

// TestRegisterAgent_AWriteThatNeverSettlesMayBeRetried: the caller is told to
// call again, not that the name is taken.
func TestRegisterAgent_AWriteThatNeverSettlesMayBeRetried(t *testing.T) {
	h := newReviewHarness(t)
	bob := registerCallers(t)["bob"]
	if _, err := h.srv.RegisterAgent(bob, registerReq("desk", "first")); err != nil {
		t.Fatal(err)
	}
	h.srv.store = unsettledStore{h.st}
	_, registerErr := h.srv.RegisterAgent(bob, registerReq("desk", "second"))
	for call, err := range map[string]error{"register": registerErr, "unregister": h.srv.UnregisterAgent(bob, "desk")} {
		if info, ok := errclassify.CategoryOf(err); !ok || info.Category != tools.CategoryTransient || !info.Retryable {
			t.Errorf("%s: %v classified as %+v (%v), want transient and retryable", call, err, info, ok)
		}
	}
}
