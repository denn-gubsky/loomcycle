package storetest

import (
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// batchReadTests are Run's entries for this file, kept out of Run's table so
// that function stays inside its funclen allowance.
func batchReadTests() []struct {
	name string
	fn   func(*testing.T, store.Store)
} {
	return []struct {
		name string
		fn   func(*testing.T, store.Store)
	}{
		{"ScheduleDefGetManyReturnsTheNamedRows", testScheduleDefGetMany},
		{"OperatorTokenDefGetManyReturnsTheNamedRows", testOperatorTokenDefGetMany},
	}
}

// ScheduleDefGetMany returns exactly the rows asked for, skips an unknown id,
// and reads past one batch of ids (the SQLite tier binds them in batches).
func testScheduleDefGetMany(t *testing.T, s store.Store) {
	ctx := context.Background()
	for _, id := range []string{"gm-1", "gm-2", "gm-3"} {
		if _, err := s.ScheduleDefCreate(ctx, mkScheduleDef(id, "sched-"+id, "")); err != nil {
			t.Fatal(err)
		}
	}
	ids := []string{"gm-3", "gm-1", "gm-missing"}
	for i := 0; i < 600; i++ {
		ids = append(ids, fmt.Sprintf("gm-pad-%d", i))
	}
	rows, err := s.ScheduleDefGetMany(ctx, ids)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range rows {
		got = append(got, r.DefID)
	}
	sort.Strings(got)
	if fmt.Sprint(got) != "[gm-1 gm-3]" {
		t.Errorf("rows = %v, want [gm-1 gm-3]", got)
	}
	if rows, err := s.ScheduleDefGetMany(ctx, nil); err != nil || len(rows) != 0 {
		t.Errorf("no ids: rows=%v err=%v, want none", rows, err)
	}
}

// OperatorTokenDefGetMany keys the rows by def_id, carries what validity is
// read from (RetiredAt), and leaves an unknown id out.
func testOperatorTokenDefGetMany(t *testing.T, s store.Store) {
	ctx := context.Background()
	if _, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("gmt-1", "alice", "acme", "alice", "hash-gm1", []string{"runs:create"})); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OperatorTokenDefCreate(ctx, mkOperatorTokenDef("gmt-2", "bob", "beta", "bob", "hash-gm2", []string{"runs:create"})); err != nil {
		t.Fatal(err)
	}
	retiredAt := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	if err := s.OperatorTokenDefSetRetiredAt(ctx, "gmt-2", retiredAt); err != nil {
		t.Fatal(err)
	}
	got, err := s.OperatorTokenDefGetMany(ctx, []string{"gmt-1", "gmt-2", "gmt-missing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("rows = %d, want 2", len(got))
	}
	if r := got["gmt-1"]; r.TenantID != "acme" || r.Subject != "alice" || !r.ValidAt(time.Now()) {
		t.Errorf("gmt-1 = %+v, want acme/alice and valid", r)
	}
	if r := got["gmt-2"]; r.TenantID != "beta" || r.ValidAt(time.Now()) {
		t.Errorf("gmt-2 = %+v, want beta and no longer valid", r)
	}
	if _, ok := got["gmt-missing"]; ok {
		t.Error("an unknown id is in the map")
	}
	if m, err := s.OperatorTokenDefGetMany(ctx, nil); err != nil || len(m) != 0 {
		t.Errorf("no ids: map=%v err=%v, want empty", m, err)
	}
}
