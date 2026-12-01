package builtin

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestHookDef_EveryPromotePathRecordsItsPromoter (RFC HP §2): create with
// promote and an explicit promote each record who made the version active —
// a member's off-run promote as that member, an operator's re-promote as the
// operator — so the guard of P2 has a holder to read on every path.
func TestHookDef_EveryPromotePathRecordsItsPromoter(t *testing.T) {
	tool, s := hookDefFixture(t)
	member := tools.WithCallerTier(auth.WithPrincipal(hookTenantCtx("acme"),
		auth.Principal{TenantID: "acme", Subject: "dev", Scopes: []string{auth.ScopeRunsCreate}}), tools.TierMember)
	operator := tools.WithCallerTier(auth.WithPrincipal(hookTenantCtx("acme"),
		auth.Principal{TenantID: "acme", Subject: "ops", Scopes: []string{auth.ScopeTenant}}), tools.TierOperatorPlane)

	holder := func(what string) store.DefPromoter {
		t.Helper()
		active, err := s.HookDefGetActive(context.Background(), "acme", "net/gate")
		if err != nil {
			t.Fatalf("%s: active: %v", what, err)
		}
		if active.ActivePromoter == nil {
			t.Fatalf("%s: the active read carries no promoter", what)
		}
		return *active.ActivePromoter
	}

	created := mustHookDef(t, tool, member, `{"op":"create","name":"net/gate","overlay":`+httpHookOverlay+`}`)
	if p := holder("a member's create"); p.Class != store.DefPromoterMember || p.Subject == nil || p.Subject.Subject != "dev" {
		t.Errorf("a member's create recorded %+v, want the member dev", p)
	}
	mustHookDef(t, tool, operator, `{"op":"promote","def_id":"`+created["def_id"].(string)+`"}`)
	if p := holder("an operator's promote"); p.Class != store.DefPromoterOperator || p.Subject == nil || p.Subject.Subject != "ops" {
		t.Errorf("an operator's promote recorded %+v, want the operator ops", p)
	}
}
