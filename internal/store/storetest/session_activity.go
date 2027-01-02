package storetest

import (
	"context"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// testSessionLastActivity: a chat's last activity is the latest start or end of
// its runs, whichever statement wrote it, and creation for a chat without runs.
func testSessionLastActivity(t *testing.T, s store.Store) {
	ctx := context.Background()
	last := func(id string) time.Time {
		t.Helper()
		rows, _, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "act", IncludeConfigured: true}, 50, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rows {
			if r.SessionID == id {
				return r.LastActivity
			}
		}
		t.Fatalf("chat %s is not listed", id)
		return time.Time{}
	}
	want := func(what, id string, at time.Time) {
		t.Helper()
		if got := last(id); got.Sub(at).Abs() > time.Millisecond {
			t.Errorf("%s: last activity = %v, want %v", what, got, at)
		}
	}
	runOf := func(id string) store.Run {
		t.Helper()
		r, err := s.GetRun(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	a, err := s.CreateSession(ctx, "act", "agent", "u")
	if err != nil {
		t.Fatal(err)
	}
	want("no runs", a.ID, a.CreatedAt)
	time.Sleep(5 * time.Millisecond)
	r1, err := s.CreateRun(ctx, a.ID, store.RunIdentity{TenantID: "act", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	want("started", a.ID, r1.StartedAt)
	time.Sleep(5 * time.Millisecond)
	r2, err := s.CreateRun(ctx, a.ID, store.RunIdentity{TenantID: "act", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	want("a second run started", a.ID, r2.StartedAt)
	time.Sleep(5 * time.Millisecond)
	if err := s.FinishRun(ctx, r1.ID, store.RunCompleted, "end_turn", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	want("the first finished", a.ID, runOf(r1.ID).CompletedAt)
	time.Sleep(5 * time.Millisecond)
	if _, err := s.SweepStaleRuns(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if r := runOf(r2.ID); r.CompletedAt.IsZero() {
		t.Fatal("the sweep ended nothing")
	}
	want("the sweep ended the second", a.ID, runOf(r2.ID).CompletedAt)

	// A restored chat is as old as it was, and its runs may arrive in any order.
	day := 24 * time.Hour
	old := time.Now().Add(-100 * day).Truncate(time.Millisecond)
	if _, err := s.SnapshotRestoreSession(ctx, store.Session{ID: "s_act_restored", TenantID: "act", Agent: "agent", UserID: "u", CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	want("restored", "s_act_restored", old)
	for _, r := range []struct {
		id  string
		end time.Duration
	}{{"r_act_late", 9 * day}, {"r_act_early", 2 * day}} {
		if _, err := s.SnapshotRestoreRun(ctx, store.Run{ID: r.id, SessionID: "s_act_restored", AgentID: "a_" + r.id, TenantID: "act", UserID: "u",
			Status: store.RunCompleted, StartedAt: old.Add(r.end - time.Hour), CompletedAt: old.Add(r.end)}); err != nil {
			t.Fatal(err)
		}
	}
	want("restored with runs", "s_act_restored", old.Add(9*day))

	// Newest first, and the filters read the same value.
	rows, _, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "act", To: old.Add(9 * day)}, 50, 0)
	if err != nil || len(rows) != 1 || rows[0].SessionID != "s_act_restored" {
		t.Errorf("up to the old chat's last activity = %v, %v", summaryIDs(rows), err)
	}
	ids, err := s.PrunableAgedSessions(ctx, old.Add(8*day), store.SessionAgentsAny, nil, 100)
	if err != nil || len(ids) != 0 {
		t.Errorf("prunable before the last run ended = %v, %v; want none", ids, err)
	}
	ids, err = s.PrunableAgedSessions(ctx, old.Add(10*day), store.SessionAgentsAny, nil, 100)
	if err != nil || len(ids) != 1 || ids[0] != "s_act_restored" {
		t.Errorf("prunable after it = %v, %v; want the old chat", ids, err)
	}
}
