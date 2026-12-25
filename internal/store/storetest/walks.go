package storetest

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RunWalks is the contract of the listings of team walks, run by both backends.
func RunWalks(t *testing.T, factory Factory) {
	t.Helper()
	for _, tc := range []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"ListWalksPagesNewestFirst", testListWalksPagesNewestFirst},
		{"ListWalksFilters", testListWalksFilters},
		{"ListWalksShowsARestoredWalk", testListWalksShowsARestoredWalk},
		{"ListRunningRunsOfWalks", testListRunningRunsOfWalks},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cleanup := factory(t)
			defer cleanup()
			tc.fn(t, s)
		})
	}
}

// walkMaker creates team walks' own runs, and other runs, in one tenant.
func walkMaker(t *testing.T, s store.Store) func(tenant, user, agent string, labels map[string]string) store.Run {
	return func(tenant, user, agent string, labels map[string]string) store.Run {
		t.Helper()
		ctx := context.Background()
		sess, err := s.CreateSession(ctx, tenant, agent, user)
		if err != nil {
			t.Fatal(err)
		}
		var pc *store.ParentContext
		if labels != nil {
			pc = &store.ParentContext{Labels: labels}
		}
		r, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: agent, UserID: user, TenantID: tenant, ParentContext: pc})
		if err != nil {
			t.Fatalf("CreateRun %s: %v", agent, err)
		}
		return r
	}
}

// Walks are listed newest first, each once across pages, and nothing that is
// not a walk's own run is listed: not a member carrying the same labels, not
// an ordinary run.
func testListWalksPagesNewestFirst(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := walkMaker(t, s)
	labels := map[string]string{"project": "p1"}
	want := map[string]bool{}
	for range 25 {
		want[mk("t", "alice", "team:dev", labels).ID] = true
	}
	mk("t", "alice", "developer", labels)
	mk("t", "alice", "teamwork", nil)

	var got []store.Run
	cursor, pages := "", 0
	for {
		page, next, err := s.ListWalks(ctx, store.WalkFilter{TenantID: "t"}, 10, cursor)
		if err != nil {
			t.Fatalf("page %d: %v", pages, err)
		}
		pages++
		got = append(got, page...)
		if next == "" || pages > 10 {
			break
		}
		cursor = next
	}
	seen := map[string]bool{}
	for i, r := range got {
		if !want[r.ID] || seen[r.ID] {
			t.Errorf("listed %s (agent %s): not a walk, or twice", r.ID, r.AgentID)
		}
		seen[r.ID] = true
		if i > 0 && !runBefore(r, got[i-1]) {
			t.Errorf("row %d is not older than row %d", i, i-1)
		}
	}
	if len(seen) != len(want) || pages != 3 {
		t.Errorf("listed %d walks in %d pages, want %d in 3", len(seen), pages, len(want))
	}
	if _, _, err := s.ListWalks(ctx, store.WalkFilter{}, 10, "not-a-cursor"); !errors.Is(err, store.ErrInvalidRunCursor) {
		t.Errorf("a foreign cursor: err = %v, want ErrInvalidRunCursor", err)
	}
}

// Every filter narrows, and they narrow together.
func testListWalksFilters(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := walkMaker(t, s)
	a := mk("t", "alice", "team:dev", map[string]string{"project": "p1", "plan.item": "7"})
	b := mk("t", "bob", "team:dev", map[string]string{"project": "p1"})
	c := mk("t", "bob", "team:docs", map[string]string{"project": "p1x"})
	d := mk("t", "alice", "team:dev", nil)
	other := mk("u", "alice", "team:dev", map[string]string{"project": "p1"})
	if err := s.FinishRun(ctx, b.ID, store.RunCompleted, "", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		f    store.WalkFilter
		want []string
	}{
		{"tenant", store.WalkFilter{TenantID: "t"}, []string{a.ID, b.ID, c.ID, d.ID}},
		{"every_tenant", store.WalkFilter{}, []string{a.ID, b.ID, c.ID, d.ID, other.ID}},
		{"user", store.WalkFilter{TenantID: "t", UserID: "bob"}, []string{b.ID, c.ID}},
		{"team", store.WalkFilter{TenantID: "t", Team: "docs"}, []string{c.ID}},
		{"label_is_exact", store.WalkFilter{TenantID: "t", Labels: map[string]string{"project": "p1"}}, []string{a.ID, b.ID}},
		{"every_label_must_match", store.WalkFilter{TenantID: "t", Labels: map[string]string{"project": "p1", "plan.item": "7"}}, []string{a.ID}},
		{"label_nobody_has", store.WalkFilter{TenantID: "t", Labels: map[string]string{"plan": "7"}}, nil},
		{"status", store.WalkFilter{TenantID: "t", Statuses: []store.RunStatus{store.RunCompleted}}, []string{b.ID}},
		{"together", store.WalkFilter{TenantID: "t", UserID: "alice", Team: "dev", Statuses: []store.RunStatus{store.RunRunning}, Labels: map[string]string{"project": "p1"}}, []string{a.ID}},
	} {
		rows, _, err := s.ListWalks(ctx, tc.f, 50, "")
		if err != nil {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		got := runIDs(rows)
		slices.Sort(got)
		slices.Sort(tc.want)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: listed %v, want %v", tc.name, got, tc.want)
		}
	}
	rows, _, _ := s.ListWalks(ctx, store.WalkFilter{TenantID: "t", UserID: "alice", Labels: map[string]string{"plan.item": "7"}}, 1, "")
	if len(rows) != 1 || rows[0].ParentContext == nil || rows[0].ParentContext.Labels["project"] != "p1" {
		t.Errorf("a listed walk does not carry its labels: %+v", rows)
	}
}

// A walk's run put back from a snapshot is listed under its labels too.
func testListWalksShowsARestoredWalk(t *testing.T, s store.Store) {
	ctx := context.Background()
	sess, err := s.CreateSession(ctx, "t", "team:dev", "alice")
	if err != nil {
		t.Fatal(err)
	}
	ok, err := s.SnapshotRestoreRun(ctx, store.Run{ID: "r_restored", SessionID: sess.ID, Status: store.RunFailed, AgentID: "team:dev", TenantID: "t",
		ParentContext: &store.ParentContext{Labels: map[string]string{"project": "p1"}}})
	if err != nil || !ok {
		t.Fatalf("SnapshotRestoreRun = %v, %v", ok, err)
	}
	rows, _, err := s.ListWalks(ctx, store.WalkFilter{TenantID: "t", Team: "dev", Labels: map[string]string{"project": "p1"}}, 10, "")
	if err != nil || len(rows) != 1 || rows[0].ID != "r_restored" {
		t.Errorf("listed %v, %v; want the restored walk", runIDs(rows), err)
	}
}

// The running runs of the named walks, their own and those in them, oldest
// first, and whether some were left out.
func testListRunningRunsOfWalks(t *testing.T, s store.Store) {
	ctx := context.Background()
	mk := walkMaker(t, s)
	member := func(walkID string) store.Run {
		t.Helper()
		sess, err := s.CreateSession(ctx, "t", "writer", "alice")
		if err != nil {
			t.Fatal(err)
		}
		r, err := s.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "writer", UserID: "alice", TenantID: "t",
			ParentContext: &store.ParentContext{WalkID: walkID, State: "a", StateVisit: 1}})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	a, b, c := mk("t", "alice", "team:a", nil), mk("t", "alice", "team:b", nil), mk("t", "alice", "team:c", nil)
	a1, b1, ended := member(a.ID), member(b.ID), member(a.ID)
	member(c.ID)
	if err := s.FinishRun(ctx, ended.ID, store.RunCompleted, "", store.Usage{}, ""); err != nil {
		t.Fatal(err)
	}
	got, more, err := s.ListRunningRunsOfWalks(ctx, []string{a.ID, b.ID}, 10)
	want := []string{a.ID, b.ID, a1.ID, b1.ID}
	ids := runIDs(got)
	for i := 1; i < len(got); i++ {
		if !runBefore(got[i-1], got[i]) {
			t.Errorf("row %d is not older than row %d", i-1, i)
		}
	}
	slices.Sort(ids)
	slices.Sort(want)
	if err != nil || more || !slices.Equal(ids, want) {
		t.Errorf("listed %v (more %v, %v), want %v", ids, more, err, want)
	}
	if got, more, err := s.ListRunningRunsOfWalks(ctx, []string{a.ID, b.ID}, 3); err != nil || !more || len(got) != 3 {
		t.Errorf("limit 3 = %d rows, more %v, %v; want 3 and more", len(got), more, err)
	}
	if got, more, err := s.ListRunningRunsOfWalks(ctx, nil, 3); err != nil || more || len(got) != 0 {
		t.Errorf("no walks = %d rows, more %v, %v; want nothing", len(got), more, err)
	}
}
