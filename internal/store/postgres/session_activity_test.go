package postgres

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// seedSessions writes chats with three runs each, with the column emptied as
// for a database from before it. User u3 has a third of every tenant's chats.
func seedSessions(t *testing.T, s *Store, n int) {
	t.Helper()
	for _, q := range []string{
		`ALTER TABLE sessions DISABLE TRIGGER USER`, `ALTER TABLE runs DISABLE TRIGGER USER`,
		fmt.Sprintf(`INSERT INTO sessions (id, tenant_id, agent, user_id, created_at, pinned)
			SELECT 's_' || lpad(i::text, 8, '0'), 't' || i %% 20, 'agent', 'u' || CASE WHEN i %% 3 = 0 THEN 3 ELSE i %% 1000 END, now() - i * interval '1 minute', i %% 500 = 0
			FROM generate_series(1, %d) i`, n),
		`INSERT INTO runs (id, session_id, tenant_id, user_id, status, started_at, completed_at, input_tokens)
			SELECT 'r_' || s.id || '_' || k, s.id, s.tenant_id, s.user_id, 'completed',
			       s.created_at + k * interval '7 seconds', s.created_at + k * interval '9 seconds', k
			FROM sessions s, generate_series(1, 3) k`,
		`ALTER TABLE sessions ENABLE TRIGGER USER`, `ALTER TABLE runs ENABLE TRIGGER USER`,
		`UPDATE online_jobs SET done_at = NULL`, `ANALYZE sessions, runs`,
	} {
		if _, err := s.pool.Exec(context.Background(), q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.activity.ready.Store(false)
}

func activityFixture(t *testing.T) (*Store, string) {
	t.Helper()
	fix := freshSchema(t, pgDSNFromEnv(t))
	t.Cleanup(fix.cleanup)
	s := fix.store.(*Store)
	return s, s.DirectPool().Config().ConnString()
}

func TestSessionActivity_ListsTheSameBeforeAndAfterTheFill(t *testing.T) {
	s, dsn := activityFixture(t)
	ctx := context.Background()
	seedSessions(t, s, 2500) // more than two batches

	f := store.SessionFilter{TenantID: "t3", From: time.Now().Add(-30 * time.Hour)}
	before, totalBefore, err := s.ListSessions(ctx, f, 40, 5)
	if err != nil || len(before) != 40 {
		t.Fatalf("before: %d rows, %v", len(before), err)
	}
	prunable, err := s.PrunableAgedSessions(ctx, time.Now().Add(-20*time.Hour), store.SessionAgentsAny, nil, 50)
	if err != nil || len(prunable) != 50 {
		t.Fatalf("prunable before: %d, %v", len(prunable), err)
	}

	// A run that starts before the fill reaches its chat.
	run, err := s.CreateRun(ctx, "s_00002400", store.RunIdentity{TenantID: "t0", UserID: "u3"})
	if err != nil {
		t.Fatal(err)
	}
	if err := runOnlineJobs(ctx, dsn, sessionActivityJobs, false, time.Second); err != nil {
		t.Fatal(err)
	}
	s.activity.nextCheck.Store(0)
	if expr := s.sessionActivityExpr(ctx); expr != "s.last_activity_at" {
		t.Fatalf("after the fill the listing still works the value out: %s", expr)
	}
	after, totalAfter, err := s.ListSessions(ctx, f, 40, 5)
	if err != nil || totalAfter != totalBefore || fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("after the fill: total %d, want %d, %v\n got %v\nwant %v", totalAfter, totalBefore, err, after, before)
	}
	prunedAfter, err := s.PrunableAgedSessions(ctx, time.Now().Add(-20*time.Hour), store.SessionAgentsAny, nil, 50)
	if err != nil || fmt.Sprint(prunedAfter) != fmt.Sprint(prunable) {
		t.Errorf("prunable after = %v, %v; want %v", prunedAfter, err, prunable)
	}
	var wrong int
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM sessions s WHERE last_activity_at IS DISTINCT FROM
		(SELECT MAX(GREATEST(started_at, completed_at)) FROM runs WHERE session_id = s.id)`).Scan(&wrong); err != nil || wrong != 0 {
		t.Errorf("%d chats carry another value than their runs give, %v", wrong, err)
	}
	var got time.Time
	if err := s.pool.QueryRow(ctx, `SELECT last_activity_at FROM sessions WHERE id = 's_00002400'`).Scan(&got); err != nil || got.Sub(run.StartedAt).Abs() > time.Millisecond {
		t.Errorf("the chat with a new run = %v, want %v, %v", got, run.StartedAt, err)
	}
}

// The page must come off an index in order, not out of a sort of every chat.
func TestSessionActivity_PagesAreReadOffAnIndex(t *testing.T) {
	s, dsn := activityFixture(t)
	ctx := context.Background()
	n := 20000
	if os.Getenv("LOOMCYCLE_ACTIVITY_BENCH") != "" {
		n = 300000
	}
	seedSessions(t, s, n)
	filters := map[string]store.SessionFilter{
		"user":   {TenantID: "t3", UserID: "u3"},
		"tenant": {TenantID: "t3"},
		"all":    {},
	}
	measure := func(when string) {
		for name, f := range filters {
			start := time.Now()
			if _, _, err := s.ListSessions(ctx, f, 50, 0); err != nil {
				t.Fatal(err)
			}
			t.Logf("%s, %s: %v", when, name, time.Since(start).Round(100*time.Microsecond))
		}
		start := time.Now()
		if _, err := s.PrunableAgedSessions(ctx, time.Now().Add(-time.Hour), store.SessionAgentsAny, nil, 500); err != nil {
			t.Fatal(err)
		}
		t.Logf("%s, prunable: %v", when, time.Since(start).Round(100*time.Microsecond))
	}
	measure("before the fill")
	if err := runOnlineJobs(ctx, dsn, sessionActivityJobs, false, time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(ctx, `ANALYZE sessions`); err != nil {
		t.Fatal(err)
	}
	s.activity.nextCheck.Store(0)
	measure("after")

	const order = ` AND s.archived_at IS NULL AND NOT EXISTS (SELECT 1 FROM runs rd WHERE rd.session_id = s.id AND rd.status = 'configured')
		ORDER BY s.pinned DESC, s.last_activity_at DESC, s.id DESC LIMIT 50`
	for where, index := range map[string]string{
		"s.tenant_id = 't3' AND s.user_id = 'u3'": "sessions_by_user_activity",
		"s.tenant_id = 't3'":                      "sessions_by_tenant_activity",
		"TRUE":                                    "sessions_by_activity",
	} {
		rows, err := s.pool.Query(ctx, "EXPLAIN SELECT s.id FROM sessions s WHERE "+where+order)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var line string
			if err := rows.Scan(&line); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, line)
		}
		text := strings.Join(plan, "\n")
		if !strings.Contains(text, index) || strings.Contains(text, "Sort") {
			t.Errorf("%s: want %s in order, without a sort:\n%s", where, index, text)
		}
	}
}
