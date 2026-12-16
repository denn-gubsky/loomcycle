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

// RFC IH P3 (§6.8): one row per open page and one per person, upserted:
// a page's refresh rewrites its row, a page's leave removes it and keeps
// the person's last_seen, a stale page row goes at the next note, another
// tenant writes and reads nothing, and the close removes every row.
func testWorkspaceExposurePresenceOneRowEach(t *testing.T, s store.Store) {
	ctx := context.Background()
	newFedExposure(t, s, nil)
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
