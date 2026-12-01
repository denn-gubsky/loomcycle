package storetest

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// agentDefRetireOthersTests are Run's entries for this file, kept out of
// Run's table so that function stays inside its funclen allowance.
func agentDefRetireOthersTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"AgentDefSetActiveRetireOthers_LeavesOneLiveActiveVersionInTenant", testAgentDefSetActiveRetireOthers},
	}
}

// RFC HO D6: promoting with retire_others leaves exactly one live version of
// the name in the caller's tenant — the active one — and touches no other
// tenant's versions, the shared "" tenant's included. An operator-authored
// version refuses the whole call when the caller may not retire it, and then
// nothing moves.
func testAgentDefSetActiveRetireOthers(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "rto-agent"
	mk := func(id, tenant string, op bool) {
		r := mkDef(id, name, "")
		r.TenantID = tenant
		r.OperatorAuthored = op
		r.Definition = json.RawMessage(`{"v":"` + id + `"}`)
		if _, err := s.AgentDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	mk("rto-a1", "tenant-a", false)
	mk("rto-a2", "tenant-a", false)
	mk("rto-a3", "tenant-a", false)
	mk("rto-b1", "tenant-b", false)
	mk("rto-s1", "", false)
	if err := s.AgentDefSetActive(ctx, "tenant-a", name, "rto-a1", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "tenant-b", name, "rto-b1", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}
	if err := s.AgentDefSetActive(ctx, "", name, "rto-s1", "", store.DefPromoter{}); err != nil {
		t.Fatal(err)
	}

	retired, err := s.AgentDefSetActiveRetireOthers(ctx, "tenant-a", name, "rto-a3", "promoter", store.DefPromoter{}, false)
	if err != nil {
		t.Fatalf("retire others: %v", err)
	}
	if got := strings.Join(retired, ","); got != "rto-a1,rto-a2" {
		t.Errorf("retired = %q, want rto-a1,rto-a2", got)
	}
	active, err := s.AgentDefGetActive(ctx, "tenant-a", name)
	if err != nil || active.DefID != "rto-a3" {
		t.Fatalf("tenant-a active = %q (%v), want rto-a3", active.DefID, err)
	}
	live := map[string]bool{}
	rows, err := s.AgentDefListByName(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if !r.Retired {
			live[r.DefID] = true
		}
	}
	for id, want := range map[string]bool{"rto-a1": false, "rto-a2": false, "rto-a3": true, "rto-b1": true, "rto-s1": true} {
		if live[id] != want {
			t.Errorf("%s live = %v, want %v", id, live[id], want)
		}
	}
	for tenant, want := range map[string]string{"tenant-b": "rto-b1", "": "rto-s1"} {
		got, err := s.AgentDefGetActive(ctx, tenant, name)
		if err != nil || got.DefID != want {
			t.Errorf("tenant %q active = %q (%v), want %s", tenant, got.DefID, err, want)
		}
	}

	// Another tenant's def is refused.
	if _, err := s.AgentDefSetActiveRetireOthers(ctx, "tenant-a", name, "rto-b1", "", store.DefPromoter{}, false); err == nil {
		t.Error("cross-tenant retire others unexpectedly succeeded")
	}

	// An operator-authored live version refuses the call when asked to, and
	// the pointer stays where it was.
	mk("rto-a4", "tenant-a", true)
	mk("rto-a5", "tenant-a", false)
	if _, err := s.AgentDefSetActiveRetireOthers(ctx, "tenant-a", name, "rto-a5", "", store.DefPromoter{}, true); err == nil {
		t.Fatal("retire others over an operator-authored version unexpectedly succeeded")
	}
	if got, _ := s.AgentDefGetActive(ctx, "tenant-a", name); got.DefID != "rto-a3" {
		t.Errorf("after refusal active = %q, want rto-a3 (the refusal must roll the pointer back)", got.DefID)
	}
	for _, id := range []string{"rto-a3", "rto-a4"} {
		if got, _ := s.AgentDefGet(ctx, id); got.Retired {
			t.Errorf("after refusal %s is retired, want live", id)
		}
	}
}
