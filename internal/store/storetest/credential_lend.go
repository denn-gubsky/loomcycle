package storetest

import (
	"context"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// An agent-scope credential's lend_to (RFC IK) comes back from every read
// path, a conditional write keeps it, and a put without it clears it.
func testCredentialDefLendToRoundTripsOnEveryRead(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkCredentialDef("t", "agent", "x/orchestrator", "forge", "sealed-1")
	row.LendTo = []string{"x/reviewer", "x/review/**"}
	if _, err := s.CredentialDefPut(ctx, row); err != nil {
		t.Fatalf("put: %v", err)
	}
	want := []string{"x/reviewer", "x/review/**"}
	got, err := s.CredentialDefGet(ctx, "t", "agent", "x/orchestrator", "forge")
	if err != nil || !reflect.DeepEqual(got.LendTo, want) {
		t.Fatalf("get: lend_to=%v err=%v, want %v", got.LendTo, err, want)
	}
	list, err := s.CredentialDefList(ctx, "t", "agent", "x/orchestrator")
	if err != nil || len(list) != 1 || !reflect.DeepEqual(list[0].LendTo, want) {
		t.Fatalf("list = %+v err=%v, want one row lending to %v", list, err, want)
	}
	all, err := s.CredentialDefListAll(ctx)
	if err != nil || len(all) != 1 || !reflect.DeepEqual(all[0].LendTo, want) {
		t.Fatalf("list all = %+v err=%v, want one row lending to %v", all, err, want)
	}

	next := got
	next.Definition = mkCredentialDef("", "", "", "", "sealed-2").Definition
	if _, ok, err := s.CredentialDefPutIf(ctx, next, got.Definition); err != nil || !ok {
		t.Fatalf("PutIf: ok=%v err=%v", ok, err)
	}
	if got, _ = s.CredentialDefGet(ctx, "t", "agent", "x/orchestrator", "forge"); !reflect.DeepEqual(got.LendTo, want) {
		t.Errorf("lend_to after a PutIf = %v, want it kept", got.LendTo)
	}

	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("t", "agent", "x/orchestrator", "forge", "sealed-3")); err != nil {
		t.Fatalf("put without lend_to: %v", err)
	}
	if got, _ = s.CredentialDefGet(ctx, "t", "agent", "x/orchestrator", "forge"); got.LendTo != nil {
		t.Errorf("lend_to after a put without it = %v, want none", got.LendTo)
	}
}

// A sub-run's credential lend (RFC IK) is stored with the run and comes back
// from every read, and from a snapshot restore, so resume keeps it.
func testCreateRunCredentialLendRoundTrips(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, _ := s.CreateSession(ctx, "t", "x/reviewer", "")
	lend := &runident.CredentialLend{Parent: "x/orchestrator", Child: "x/reviewer", Names: []string{"forge"}}

	plain, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_lend_none"})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := s.GetRun(ctx, plain.ID); plain.CredentialLend != nil || got.CredentialLend != nil {
		t.Errorf("a run lent nothing reads back %+v / %+v, want nil", plain.CredentialLend, got.CredentialLend)
	}

	run, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_lend_set", CredentialLend: lend, LendEligible: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(run.CredentialLend, lend) {
		t.Errorf("CreateRun returned %+v, want %+v", run.CredentialLend, lend)
	}
	if !run.LendEligible {
		t.Error("CreateRun returned LendEligible=false")
	}
	got, err := s.GetRun(ctx, run.ID)
	if err != nil || !reflect.DeepEqual(got.CredentialLend, lend) {
		t.Fatalf("GetRun: %+v err=%v, want %+v", got.CredentialLend, err, lend)
	}
	if !got.LendEligible {
		t.Error("GetRun: LendEligible=false on read-back")
	}
	if p, _ := s.GetRun(ctx, plain.ID); p.LendEligible {
		t.Error("a run created without it reads back LendEligible=true")
	}
	if byAgent, _ := s.GetRunByAgentID(ctx, "a_lend_set"); !reflect.DeepEqual(byAgent.CredentialLend, lend) {
		t.Errorf("GetRunByAgentID: %+v, want %+v", byAgent.CredentialLend, lend)
	}

	restored := got
	restored.ID = "run_lend_restored"
	restored.AgentID = "a_lend_restored"
	if ok, err := s.SnapshotRestoreRun(ctx, restored); err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun: ok=%v err=%v", ok, err)
	}
	if back, _ := s.GetRun(ctx, "run_lend_restored"); !back.LendEligible {
		t.Error("a restored run reads back LendEligible=false")
	}
	if back, _ := s.GetRun(ctx, "run_lend_restored"); !reflect.DeepEqual(back.CredentialLend, lend) {
		t.Errorf("a restored run reads back %+v, want %+v", back.CredentialLend, lend)
	}
}

// CredentialDefSetLendTo changes lend_to on a row only while it is placed by
// whoever the caller names, and changes nothing else.
func testCredentialDefSetLendToTouchesOnlyLendTo(t *testing.T, s store.Store) {
	ctx := context.Background()
	row := mkCredentialDef("t", "agent", "x/orchestrator", "forge", "sealed-1")
	row.PlacedBy = "ops"
	before, err := s.CredentialDefPut(ctx, row)
	if err != nil {
		t.Fatalf("put: %v", err)
	}
	if ok, err := s.CredentialDefSetLendTo(ctx, "t", "agent", "x/orchestrator", "forge", []string{"x/reviewer"}, ""); err != nil || ok {
		t.Fatalf("set by the owner of a placed row: ok=%v err=%v, want refused", ok, err)
	}
	if ok, err := s.CredentialDefSetLendTo(ctx, "t", "agent", "x/orchestrator", "forge", []string{"x/reviewer"}, "someone-else"); err != nil || ok {
		t.Fatalf("set by another placer: ok=%v err=%v, want refused", ok, err)
	}
	if ok, err := s.CredentialDefSetLendTo(ctx, "t", "agent", "x/orchestrator", "missing", []string{"x/reviewer"}, "ops"); err != nil || ok {
		t.Fatalf("set on a missing row: ok=%v err=%v, want false", ok, err)
	}
	if ok, err := s.CredentialDefSetLendTo(ctx, "t", "agent", "x/orchestrator", "forge", []string{"x/reviewer"}, "ops"); err != nil || !ok {
		t.Fatalf("set by its placer: ok=%v err=%v", ok, err)
	}
	got, err := s.CredentialDefGet(ctx, "t", "agent", "x/orchestrator", "forge")
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.LendTo, []string{"x/reviewer"}) {
		t.Errorf("lend_to = %v, want [x/reviewer]", got.LendTo)
	}
	if string(got.Definition) != string(before.Definition) || got.PlacedBy != "ops" || got.Backend != before.Backend || (got.ExpiresAt == nil) != (before.ExpiresAt == nil) {
		t.Errorf("SetLendTo changed more than lend_to: %+v, was %+v", got, before)
	}
	if ok, err := s.CredentialDefSetLendTo(ctx, "t", "agent", "x/orchestrator", "forge", nil, "ops"); err != nil || !ok {
		t.Fatalf("clear: ok=%v err=%v", ok, err)
	}
	if got, _ = s.CredentialDefGet(ctx, "t", "agent", "x/orchestrator", "forge"); got.LendTo != nil {
		t.Errorf("lend_to after clearing = %v, want none", got.LendTo)
	}

	// A row the agent wrote itself (no placer) takes it only with no placer
	// named: a placer's name does not match it.
	if _, err := s.CredentialDefPut(ctx, mkCredentialDef("t", "agent", "x/orchestrator", "own", "sealed-own")); err != nil {
		t.Fatalf("put own: %v", err)
	}
	if ok, err := s.CredentialDefSetLendTo(ctx, "t", "agent", "x/orchestrator", "own", []string{"x/reviewer"}, "ops"); err != nil || ok {
		t.Errorf("a placer on the agent's own row: ok=%v err=%v, want refused", ok, err)
	}
	if ok, err := s.CredentialDefSetLendTo(ctx, "t", "agent", "x/orchestrator", "own", []string{"x/reviewer"}, ""); err != nil || !ok {
		t.Errorf("the owner on its own row: ok=%v err=%v", ok, err)
	}
}

// credentialLendTests are the RFC IK cases, appended to Run's table.
func credentialLendTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"CredentialDefLendToRoundTripsOnEveryRead", testCredentialDefLendToRoundTripsOnEveryRead},
		{"CreateRunCredentialLendRoundTrips", testCreateRunCredentialLendRoundTrips},
		{"CredentialDefSetLendToTouchesOnlyLendTo", testCredentialDefSetLendToTouchesOnlyLendTo},
	}
}
