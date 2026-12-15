package storetest

import (
	"context"
	"encoding/json"
	"errors"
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
		{"AgentDefRetireAllByName_LeavesNoLiveVersionAndNoPointerInTenant", testAgentDefRetireAllByName},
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

// Retiring a name retires every live version of it in the caller's tenant and
// clears that tenant's active pointer, so a fresh create is free to take the
// name. Another tenant's versions and pointer, and the shared "" tenant's,
// stay. An operator-authored version refuses the whole call when the caller
// may not retire it, and then nothing moves. A name with no live version is
// not found.
func testAgentDefRetireAllByName(t *testing.T, s store.Store) {
	ctx := context.Background()
	const name = "rabn-agent"
	mk := func(id, tenant string, op bool) {
		r := mkDef(id, name, "")
		r.TenantID = tenant
		r.OperatorAuthored = op
		r.Definition = json.RawMessage(`{"v":"` + id + `"}`)
		if _, err := s.AgentDefCreate(ctx, r); err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
	}
	mk("rabn-a1", "tenant-a", false)
	mk("rabn-a2", "tenant-a", false)
	mk("rabn-a3", "tenant-a", false)
	mk("rabn-b1", "tenant-b", false)
	mk("rabn-s1", "", false)
	if err := s.AgentDefSetRetired(ctx, "rabn-a1", true); err != nil {
		t.Fatal(err)
	}
	for tenant, id := range map[string]string{"tenant-a": "rabn-a3", "tenant-b": "rabn-b1", "": "rabn-s1"} {
		if err := s.AgentDefSetActive(ctx, tenant, name, id, "", store.DefPromoter{}); err != nil {
			t.Fatal(err)
		}
	}

	retired, err := s.AgentDefRetireAllByName(ctx, "tenant-a", name, false)
	if err != nil {
		t.Fatalf("retire by name: %v", err)
	}
	if got := strings.Join(retired, ","); got != "rabn-a2,rabn-a3" {
		t.Errorf("retired = %q, want rabn-a2,rabn-a3 (the already-retired rabn-a1 is not listed)", got)
	}
	var nf *store.ErrNotFound
	if _, err := s.AgentDefGetActive(ctx, "tenant-a", name); !errors.As(err, &nf) {
		t.Errorf("tenant-a active after retire by name: err = %v, want not found (pointer cleared)", err)
	}
	for id, wantRetired := range map[string]bool{"rabn-a1": true, "rabn-a2": true, "rabn-a3": true, "rabn-b1": false, "rabn-s1": false} {
		got, err := s.AgentDefGet(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Retired != wantRetired {
			t.Errorf("%s retired = %v, want %v", id, got.Retired, wantRetired)
		}
	}
	for tenant, want := range map[string]string{"tenant-b": "rabn-b1", "": "rabn-s1"} {
		got, err := s.AgentDefGetActive(ctx, tenant, name)
		if err != nil || got.DefID != want {
			t.Errorf("tenant %q active = %q (%v), want %s", tenant, got.DefID, err, want)
		}
	}

	// Nothing live left in tenant-a: not found, and nothing written.
	if _, err := s.AgentDefRetireAllByName(ctx, "tenant-a", name, false); !errors.As(err, &nf) {
		t.Errorf("second retire by name: err = %v, want *store.ErrNotFound", err)
	}

	// The name is free: a new version takes it.
	mk("rabn-a4", "tenant-a", false)
	if err := s.AgentDefSetActive(ctx, "tenant-a", name, "rabn-a4", "", store.DefPromoter{}); err != nil {
		t.Fatalf("promote after retire by name: %v", err)
	}

	// An operator-authored live version refuses the call when asked to; the
	// pointer and every version stay as they were.
	mk("rabn-a5", "tenant-a", true)
	if _, err := s.AgentDefRetireAllByName(ctx, "tenant-a", name, true); err == nil {
		t.Fatal("retire by name over an operator-authored version unexpectedly succeeded")
	}
	if got, _ := s.AgentDefGetActive(ctx, "tenant-a", name); got.DefID != "rabn-a4" {
		t.Errorf("after refusal active = %q, want rabn-a4 (the refusal must roll back)", got.DefID)
	}
	for _, id := range []string{"rabn-a4", "rabn-a5"} {
		if got, _ := s.AgentDefGet(ctx, id); got.Retired {
			t.Errorf("after refusal %s is retired, want live", id)
		}
	}
}
