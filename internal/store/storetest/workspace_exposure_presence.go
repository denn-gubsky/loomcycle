package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH P3 (§6.8): a surface's presence notices are the owning agent's
// opt-in, kept on its live row in its own tenant, and read back with it.
func testWorkspaceExposurePresenceEventsOnTheLiveRow(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	if e := exposureRow(t, s, "acme", "ex1"); e.PresenceEvents {
		t.Fatal("a new surface tells presence")
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "other", "ex1", true); err != nil || ok {
		t.Fatalf("another tenant's write = %v, %v; want none", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.PresenceEvents {
		t.Fatal("another tenant turned presence on")
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "acme", "ex1", true); err != nil || !ok {
		t.Fatalf("on = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); !e.PresenceEvents {
		t.Fatal("presence on did not read back")
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "acme", "ex1", false); err != nil || !ok {
		t.Fatalf("off = %v, %v", ok, err)
	}
	if e := exposureRow(t, s, "acme", "ex1"); e.PresenceEvents {
		t.Fatal("presence off did not read back")
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", "closed", time.Now()); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.WorkspaceExposureSetPresenceEvents(ctx, "acme", "ex1", true); err != nil || ok {
		t.Fatalf("a closed row's write = %v, %v; want none", ok, err)
	}
}

// presenceMembers gives subjects a viewer entry on the tenant's exposure:
// a presence write needs one, or the owner's subject.
func presenceMembers(t *testing.T, s store.Store, tenant, exposure string, subjects ...string) {
	t.Helper()
	var ms []store.WorkspaceExposureMember
	for _, sub := range subjects {
		ms = append(ms, mkMember(store.WorkspaceMemberUser, sub, store.WorkspaceRoleViewer))
	}
	if err := s.WorkspaceExposureMemberPut(context.Background(), tenant, exposure, ms, false, 8, false); err != nil {
		t.Fatal(err)
	}
}

// RFC IH P3 (§6.8): one row per open page and one per person, upserted:
// a page's refresh rewrites its row, a page's leave removes it and keeps
// the person's last_seen, a stale page row goes at the next note, another
// tenant writes and reads nothing, and the close removes every row.
func testWorkspaceExposurePresenceOneRowEach(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	presenceMembers(t, s, "acme", "ex1", "bob", "carol")
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	list := func(tenant string) []store.WorkspaceExposurePresence {
		t.Helper()
		ps, err := s.WorkspaceExposurePresenceList(ctx, tenant, "ex1", t0.Add(-time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return ps
	}
	note := func(subject, stream string, at time.Time) {
		t.Helper()
		if err := s.WorkspaceExposurePresenceNote(ctx, "acme", "ex1", subject, stream, "participant", at, at.Add(-time.Minute), at.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	note("bob", "p1", t0)
	note("bob", "p1", t0.Add(15*time.Second))
	note("bob", "p2", t0.Add(20*time.Second))
	if ps := list("acme"); len(ps) != 2 || !ps[0].SeenAt.Equal(t0.Add(15*time.Second)) || ps[1].Stream != "p2" {
		t.Fatalf("after refreshes: %+v; want one row per page", ps)
	}
	if err := s.WorkspaceExposurePresenceLeave(ctx, "acme", "ex1", "bob", "p1", "participant", t0.Add(30*time.Second)); err != nil {
		t.Fatal(err)
	}
	if ps := list("acme"); len(ps) != 2 || ps[0].Stream != "" || !ps[0].SeenAt.Equal(t0.Add(30*time.Second)) || ps[1].Stream != "p2" {
		t.Fatalf("after p1 left: %+v; want bob's last_seen and p2", ps)
	}
	// p2's replica died with it open: the next note, past a minute, drops it.
	note("carol", "p3", t0.Add(2*time.Minute))
	if ps := list("acme"); len(ps) != 2 || ps[0].Stream != "" || ps[1].Subject != "carol" {
		t.Fatalf("after carol's note: %+v; want bob's last_seen and carol's page", ps)
	}
	if err := s.WorkspaceExposurePresenceNote(ctx, "other", "ex1", "mallory", "p9", "owner", t0, t0, t0); err != nil {
		t.Fatal(err)
	}
	if ps := list("other"); len(ps) != 0 {
		t.Fatalf("another tenant's note wrote %+v", ps)
	}
	if _, err := s.WorkspaceExposureClose(ctx, "acme", "ex1", "closed", time.Now()); err != nil {
		t.Fatal(err)
	}
	if ps := list("acme"); len(ps) != 0 {
		t.Fatalf("the close left %+v", ps)
	}
	note("bob", "p4", t0)
	if ps := list("acme"); len(ps) != 0 {
		t.Fatalf("a closed surface took a note: %+v", ps)
	}
}

// RFC IH P3: a person's last_seen is kept a day, and an erasure counts and
// removes a subject's rows on every surface of the tenant, no other
// subject's and no other tenant's.
func testWorkspaceExposurePresenceForgottenAndErased(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	presenceMembers(t, s, "acme", "ex1", "bob", "carol", "dave")
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	note := func(subject, stream string, at time.Time) {
		t.Helper()
		if err := s.WorkspaceExposurePresenceNote(ctx, "acme", "ex1", subject, stream, "participant", at, at.Add(-time.Minute), at.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	note("bob", "p1", t0)
	if err := s.WorkspaceExposurePresenceLeave(ctx, "acme", "ex1", "bob", "p1", "participant", t0); err != nil {
		t.Fatal(err)
	}
	note("carol", "p2", t0.Add(25*time.Hour))
	ps, err := s.WorkspaceExposurePresenceList(ctx, "acme", "ex1", time.Time{})
	if err != nil || len(ps) != 1 || ps[0].Subject != "carol" {
		t.Fatalf("a day after bob left: %+v, %v; want only carol's page, bob's last_seen forgotten", ps, err)
	}
	note("carol", "p3", t0.Add(25*time.Hour))
	note("dave", "p4", t0.Add(25*time.Hour))
	// carol in another tenant too: neither counted nor deleted from acme.
	createWorkspace(t, s, mkWorkspace("ws2", "other", "run2", "w", "wk2"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex2", "other", "ws2", 8791), 4); err != nil {
		t.Fatal(err)
	}
	presenceMembers(t, s, "other", "ex2", "carol")
	at := t0.Add(25 * time.Hour)
	if err := s.WorkspaceExposurePresenceNote(ctx, "other", "ex2", "carol", "q1", "participant", at, at.Add(-time.Minute), at.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n, err := s.WorkspaceExposurePresenceCountSubject(ctx, "acme", "carol"); err != nil || n != 2 {
		t.Fatalf("carol's rows counted %d, %v; want 2", n, err)
	}
	if n, err := s.WorkspaceExposurePresenceCountSubject(ctx, "other", "carol"); err != nil || n != 1 {
		t.Fatalf("carol's row in another tenant counted %d, %v; want its own 1", n, err)
	}
	if n, err := s.WorkspaceExposurePresenceDeleteSubject(ctx, "acme", "carol"); err != nil || n != 2 {
		t.Fatalf("carol's rows deleted %d, %v; want 2", n, err)
	}
	ps, err = s.WorkspaceExposurePresenceList(ctx, "acme", "ex1", time.Time{})
	if err != nil || len(ps) != 1 || ps[0].Subject != "dave" {
		t.Fatalf("after carol's erasure: %+v, %v; want dave's row only", ps, err)
	}
	if n, err := s.WorkspaceExposurePresenceCountSubject(ctx, "other", "carol"); err != nil || n != 1 {
		t.Fatalf("acme's erasure of carol left %d of her rows in another tenant, %v; want 1", n, err)
	}
	// A refused page's drop removes its row and records no last_seen.
	if err := s.WorkspaceExposurePresenceDrop(ctx, "other", "ex2", "carol", "q1"); err != nil {
		t.Fatal(err)
	}
	if n, err := s.WorkspaceExposurePresenceCountSubject(ctx, "other", "carol"); err != nil || n != 0 {
		t.Fatalf("after the drop: %d of carol's rows, %v; want none, no last_seen", n, err)
	}
}

// A presence row is written only for a subject who may still be on the
// surface: its owner, or one an unexpired entry names (their user entry, or
// any group entry, whose membership the caller's admission decides), whose
// account is not erased, disabled or deleted. A page that ends after an
// erasure removed the subject's entry and presence writes nothing back.
func testWorkspaceExposurePresenceOnlyForWhoMayBeOnIt(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
	t0 := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	note := func(subject, stream string) {
		t.Helper()
		if err := s.WorkspaceExposurePresenceNote(ctx, "acme", "ex1", subject, stream, "viewer", t0, t0.Add(-time.Minute), t0.Add(-24*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	leave := func(subject, stream string) {
		t.Helper()
		if err := s.WorkspaceExposurePresenceLeave(ctx, "acme", "ex1", subject, stream, "viewer", t0); err != nil {
			t.Fatal(err)
		}
	}
	count := func(subject string) int {
		t.Helper()
		n, err := s.WorkspaceExposurePresenceCountSubject(ctx, "acme", subject)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	// No entry: neither a page row nor a last_seen.
	note("zed", "p1")
	leave("zed", "p1")
	if n := count("zed"); n != 0 {
		t.Fatalf("a subject with no entry wrote %d presence rows; want none", n)
	}
	// The owner has no entry and is recorded.
	note("alice", "p2")
	leave("alice", "p2")
	if n := count("alice"); n != 1 {
		t.Fatalf("the owner's page and leave left %d rows; want her last_seen", n)
	}
	// A member is recorded; once their entry is gone (an unshare, or an
	// erasure's first step) a leave writes no last_seen back.
	presenceMembers(t, s, "acme", "ex1", "bob")
	note("bob", "p3")
	if n := count("bob"); n != 1 {
		t.Fatalf("a member's page wrote %d rows; want 1", n)
	}
	if _, err := s.WorkspaceExposureMemberDelete(ctx, "acme", "ex1", []store.WorkspaceExposureMemberKey{{Kind: store.WorkspaceMemberUser, MemberID: "bob"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WorkspaceExposurePresenceDeleteSubject(ctx, "acme", "bob"); err != nil {
		t.Fatal(err)
	}
	leave("bob", "p3")
	note("bob", "p4")
	if n := count("bob"); n != 0 {
		t.Fatalf("after bob's entry and rows went, his page wrote %d rows; want none", n)
	}
	// An expired entry admits no one.
	past := t0.Add(-time.Minute)
	gone := mkMember(store.WorkspaceMemberUser, "cara", store.WorkspaceRoleViewer)
	gone.ExpiresAt = &past
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{gone}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	note("cara", "p5")
	if n := count("cara"); n != 0 {
		t.Fatalf("an expired entry wrote %d rows; want none", n)
	}
	// An entry on another tenant's surface lets nothing through, neither
	// on this tenant's surface nor on this surface named under the other.
	createWorkspace(t, s, mkWorkspace("ws2", "other", "run2", "w", "wk2"))
	if _, err := s.WorkspaceExposureCreate(ctx, mkExposure("ex2", "other", "ws2", 8791), 4); err != nil {
		t.Fatal(err)
	}
	presenceMembers(t, s, "other", "ex2", "pia")
	note("pia", "p7")
	if err := s.WorkspaceExposurePresenceNote(ctx, "other", "ex1", "pia", "p8", "viewer", t0, t0.Add(-time.Minute), t0.Add(-24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if n := count("pia"); n != 0 {
		t.Fatalf("an entry in another tenant wrote %d rows in acme; want none", n)
	}
	if n, err := s.WorkspaceExposurePresenceCountSubject(ctx, "other", "pia"); err != nil || n != 0 {
		t.Fatalf("acme's surface named under another tenant took %d rows, %v; want none", n, err)
	}
	// The same subject erased in another tenant still writes here.
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "other", Subject: "olga", AccessMode: "tenant", Status: "active", CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UserErase(ctx, "other", "olga", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	presenceMembers(t, s, "acme", "ex1", "olga")
	note("olga", "p9")
	if n := count("olga"); n != 1 {
		t.Fatalf("olga, erased only in another tenant, wrote %d rows here; want 1", n)
	}
	// A group entry: the store cannot read groups, the caller's admission
	// decided, so a subject with no user entry is recorded.
	if err := s.WorkspaceExposureMemberPut(ctx, "acme", "ex1", []store.WorkspaceExposureMember{mkMember(store.WorkspaceMemberGroup, "proj", store.WorkspaceRoleViewer)}, false, 8, false); err != nil {
		t.Fatal(err)
	}
	note("gus", "p6")
	if n := count("gus"); n != 1 {
		t.Fatalf("a group member's page wrote %d rows; want 1", n)
	}
	// Even with a group entry: an erased, disabled or deleted account writes
	// nothing; a user made again after a deletion does.
	now := time.Now().UTC()
	for _, sub := range []string{"erin", "dina", "dell"} {
		if err := s.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: sub, AccessMode: "tenant", Status: "active", CreatedAt: now}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.UserErase(ctx, "acme", "erin", now); err != nil {
		t.Fatal(err)
	}
	disabled := "disabled"
	if err := s.UserUpdate(ctx, "acme", "dina", store.UserPatch{Status: &disabled}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UserDelete(ctx, "acme", "dell"); err != nil {
		t.Fatal(err)
	}
	for _, sub := range []string{"erin", "dina", "dell"} {
		note(sub, "q-"+sub)
		leave(sub, "q-"+sub)
		if n := count(sub); n != 0 {
			t.Fatalf("%s's ended account wrote %d presence rows; want none", sub, n)
		}
	}
	if err := s.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "dell", AccessMode: "tenant", Status: "active", CreatedAt: now.Add(time.Second)}); err != nil {
		t.Fatal(err)
	}
	note("dell", "q-dell")
	if n := count("dell"); n != 1 {
		t.Fatalf("a user made again after a deletion wrote %d rows; want 1", n)
	}
}
