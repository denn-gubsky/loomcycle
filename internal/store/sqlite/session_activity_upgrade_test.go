package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A database from before the column gets every chat's last activity at open.
func TestSessionActivity_FilledForADatabaseFromBeforeTheColumn(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "db")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	with, _ := s.CreateSession(ctx, "t", "a", "u")
	without, _ := s.CreateSession(ctx, "t", "a", "u")
	run, err := s.CreateRun(ctx, with.ID, store.RunIdentity{TenantID: "t", UserID: "u"})
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP TRIGGER sessions_first_activity`, `DROP TRIGGER runs_session_activity_insert`, `DROP TRIGGER runs_session_activity_update`,
		`DROP INDEX sessions_by_user_activity`, `DROP INDEX sessions_by_tenant_activity`, `DROP INDEX sessions_by_activity`,
		`ALTER TABLE sessions DROP COLUMN last_activity_at`,
	} {
		if _, err := s.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rows, _, err := s.ListSessions(ctx, store.SessionFilter{TenantID: "t"}, 10, 0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("rows = %v, %v", rows, err)
	}
	for _, r := range rows {
		want := without.CreatedAt
		if r.SessionID == with.ID {
			want = run.StartedAt
		}
		if !r.LastActivity.Equal(want) {
			t.Errorf("%s: last activity = %v, want %v", r.SessionID, r.LastActivity, want)
		}
	}
}
