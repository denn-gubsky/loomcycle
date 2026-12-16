package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// childOf makes a sub-run of parent's run, of user, carrying agentID.
func (f *fixture) childOf(t *testing.T, parent Owner, user, agentID string) Owner {
	t.Helper()
	r, err := f.st.CreateRun(context.Background(), f.sess, store.RunIdentity{AgentID: agentID, UserID: user, TenantID: "acme",
		ParentAgentID: parent.AgentID, ParentRunID: parent.RunID})
	if err != nil {
		t.Fatal(err)
	}
	return Owner{TenantID: "acme", UserID: user, RunID: r.ID, AgentID: agentID, RootRunID: parent.RootRunID}
}

// An agent handle names only a child of the owning run: an unrelated run
// of the tenant that carries the handle is not found by it (by its run id
// it is, which the owner names on purpose), and a handle two live children
// hold is refused as ambiguous.
func TestSurfaceShare_AgentHandleResolvedOnlyAmongTheOwningRunsChildren(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	stranger := f.runAs(t, "bob", "a_handle")
	if out := share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: "a_handle", Role: "viewer"}); out[0].Refused != MemberNotFound {
		t.Fatalf("an unrelated run by its handle: %+v; want member_not_found", out[0])
	}
	if out := share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: stranger.RunID, Role: "viewer"}); out[0].Refused != "" || out[0].RunID != stranger.RunID {
		t.Fatalf("an unrelated run by its run id: %+v", out[0])
	}
	f.childOf(t, o, "bob", "a_twin")
	f.childOf(t, o, "carol", "a_twin")
	if _, err := f.m.ShareSurface(context.Background(), "acme", e.ID, MemberGrantor{Kind: "run", ID: o.RunID},
		[]MemberEntry{{Kind: "run", ID: "a_twin", Role: "viewer"}}, false, false); !errors.Is(err, ErrShareArgument) {
		t.Fatalf("a handle two live children hold: %v; want refused", err)
	}
}

// A run entry is the grant of the run that wrote it: once another run
// holds the surface (an adoption whose park left the entry behind), it
// admits no one, whether or not the park's removal ran.
func TestAdmitAgent_RunEntryOfAnEarlierOwningRunIsInert(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	helper := f.childOf(t, o, "bob", "a_helper")
	share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: "a_helper", Role: "participant"})
	c := AgentCaller{TenantID: "acme", UserID: "bob", RunID: helper.RunID, Join: true}
	cur, err := f.st.WorkspaceExposureGet(context.Background(), "acme", e.ID)
	if err != nil {
		t.Fatal(err)
	}
	if role, err := f.m.runMemberRole(context.Background(), cur, c); err != nil || role != "participant" {
		t.Fatalf("before: %q, %v", role, err)
	}
	// The next owning run, with the entry left behind (no dropRunMembers).
	cur.RunID = f.run(t, "alice").RunID
	if role, err := f.m.runMemberRole(context.Background(), cur, c); err != nil || role != "" {
		t.Fatalf("after another run took the surface: %q, %v; want none", role, err)
	}
}

// staleRunEntry writes, straight to the store, a {kind: run} entry of
// surface id granted by run grantor: what a handover whose removal failed
// leaves behind.
func staleRunEntry(t *testing.T, st store.Store, id, grantor string) {
	t.Helper()
	if err := st.WorkspaceExposureMemberPut(context.Background(), "acme", id, []store.WorkspaceExposureMember{{Kind: store.WorkspaceMemberRun,
		MemberID: "run_stale", Role: store.WorkspaceRoleParticipant, GrantedByKind: "run", GrantedBy: grantor}}, false, 0, false); err != nil {
		t.Fatal(err)
	}
}

func hasRunEntry(t *testing.T, st store.Store, id string) bool {
	t.Helper()
	rows, err := st.WorkspaceExposureMemberList(context.Background(), "acme", id)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Kind == store.WorkspaceMemberRun {
			return true
		}
	}
	return false
}

// Owner ruling 2026-12-16: an earlier owning run's run entry is dropped at
// the next share, so it does not count toward max_members.
func TestSurfaceShare_EarlierOwningRunsEntryDroppedAndUncounted(t *testing.T) {
	f, o, e, d, _ := sharedFixture(t)
	f.m.SetSurfaceSharing(SharingLimits{Enabled: true, MaxMembers: 1, MaxMemberTTL: 7 * 24 * time.Hour}, d)
	staleRunEntry(t, f.st, e.ID, "run_before")
	if out := share(t, f, o, e.ID, MemberEntry{Kind: "user", ID: "bob", Role: "viewer"}); out[0].Refused != "" {
		t.Fatalf("bob: %+v", out[0])
	}
	if hasRunEntry(t, f.st, e.ID) {
		t.Fatal("an earlier owning run's run entry outlived the share")
	}
}

// Owner ruling 2026-12-16: the adoption drops the run entries the run
// before added, when the park could not.
func TestSurfaceAdopt_DropsTheRunBeforesRunEntries(t *testing.T) {
	p := newPersistFixture(t)
	ctx := context.Background()
	p.endRun(t, p.o)
	staleRunEntry(t, p.st, p.e.ID, p.o.RunID)
	o2 := p.run(t, "alice")
	r2 := p.openBoard(t, o2)
	if _, err := p.m.AdoptSurface(ctx, o2, r2, persistAgent); err != nil {
		t.Fatal(err)
	}
	if hasRunEntry(t, p.st, p.e.ID) {
		t.Fatal("the run before's run entry outlived the adoption")
	}
}

// A run entry admits only while the run that granted it lives: a surface
// kept unparked by a durable pin after its owning run ended admits none.
func TestAdmitAgent_RunEntryEndsWithItsGrantingRunOnAnUnparkedSurface(t *testing.T) {
	f, o, e, _, _ := sharedFixture(t)
	helper := f.childOf(t, o, "bob", "a_helper")
	share(t, f, o, e.ID, MemberEntry{Kind: "run", ID: "a_helper", Role: "participant"})
	c := AgentCaller{TenantID: "acme", UserID: "bob", RunID: helper.RunID, Join: true}
	if role, err := f.m.runMemberRole(context.Background(), e, c); err != nil || role != "participant" {
		t.Fatalf("before: %q, %v", role, err)
	}
	f.finish(t, o.RunID, store.RunCompleted)
	if role, err := f.m.runMemberRole(context.Background(), e, c); err != nil || role != "" {
		t.Fatalf("after the owning run ended: %q, %v; want none", role, err)
	}
}
