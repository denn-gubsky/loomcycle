package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The stale-run sweep must find the running runs through runs_running instead of
// scanning every run ever made. Mirrors the postgres test.
func TestSweepStaleRuns_ReadsOnlyTheRunningRuns(t *testing.T) {
	s := newTestStore(t)
	now := time.Now().UnixNano()
	rows, err := s.db.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+sweepStaleRunsSQL,
		string(store.RunFailed), now, "heartbeat timeout", "heartbeat_timeout", now, now)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(plan, "\n"); !strings.Contains(got, "runs_running") {
		t.Errorf("the sweep does not use runs_running; plan:\n%s", got)
	}
}
