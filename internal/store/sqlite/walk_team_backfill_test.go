package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestMigrate_MarksWalksWrittenBeforeTheColumn: a walk's own run written before
// runs.walk_team existed is known only by its agent id. After the upgrade it is
// in the listing of walks, and an ordinary agent's run is not.
func TestMigrate_MarksWalksWrittenBeforeTheColumn(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pre-walk-team.db")
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`DROP INDEX runs_walks`,
		`ALTER TABLE runs DROP COLUMN walk_team`,
		`ALTER TABLE runs DROP COLUMN walk_labels`,
		`INSERT INTO sessions(id, tenant_id, agent, created_at) VALUES ('s_1', 't', 'team:w', 1)`,
		`INSERT INTO runs(id, session_id, status, started_at, tenant_id, agent_id) VALUES ('r_walk', 's_1', 'completed', 10, 't', 'team:w')`,
		`INSERT INTO runs(id, session_id, status, started_at, tenant_id, agent_id) VALUES ('r_agent', 's_1', 'completed', 20, 't', 'teamwork')`,
	} {
		if _, err := seed.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatalf("Open after the upgrade: %v", err)
	}
	defer st.Close()
	got, _, err := st.ListWalks(context.Background(), store.WalkFilter{TenantID: "t", Team: "w"}, 10, "")
	if err != nil || len(got) != 1 || got[0].ID != "r_walk" {
		t.Errorf("listed %d walks (%v), want r_walk alone", len(got), err)
	}
}
