package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// legacyWorkspacesDDL is workspaces as RFC HH left it (postgres 0147): every
// column but RFC HL's channels.
const legacyWorkspacesDDL = `CREATE TABLE workspaces (
	id             TEXT PRIMARY KEY,
	tenant_id      TEXT NOT NULL DEFAULT '',
	user_id        TEXT NOT NULL DEFAULT '',
	name           TEXT NOT NULL,
	worker_id      TEXT NOT NULL,
	kind           TEXT NOT NULL DEFAULT 'general',
	lifetime       TEXT NOT NULL DEFAULT 'ephemeral',
	engine         TEXT NOT NULL DEFAULT '',
	owner_run_id   TEXT NOT NULL,
	owner_agent_id TEXT NOT NULL DEFAULT '',
	root_run_id    TEXT NOT NULL DEFAULT '',
	state          TEXT NOT NULL,
	shares         TEXT NOT NULL DEFAULT '[]',
	owner_kind     TEXT NOT NULL DEFAULT 'run',
	opened_token   TEXT NOT NULL DEFAULT '',
	last_used_at   INTEGER NOT NULL DEFAULT 0,
	egress         TEXT NOT NULL DEFAULT '[]',
	root           TEXT NOT NULL DEFAULT '',
	git            TEXT NOT NULL DEFAULT '',
	toolchains     TEXT,
	created_at     INTEGER NOT NULL,
	updated_at     INTEGER NOT NULL,
	UNIQUE (owner_run_id, name)
)`

// TestWorkspaceChannels_AnUpgradedTableReadsNoneAndTakesADeclaration — on a
// database written before RFC HL P2, the column pass adds workspaces.channels:
// an old row reads back with no declaration (NULL), takes one by
// compare-and-set from none, and a second open of the upgraded file (the
// ALTER run again) keeps it.
func TestWorkspaceChannels_AnUpgradedTableReadsNoneAndTakesADeclaration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixNano()
	if _, err := seed.Exec(legacyWorkspacesDDL); err != nil {
		t.Fatalf("legacy schema: %v", err)
	}
	if _, err := seed.Exec(`INSERT INTO workspaces (id, tenant_id, user_id, name, worker_id, owner_run_id, state, created_at, updated_at)
		VALUES ('ws_old', 'acme', 'alice', 'work', 'w1', 'run-1', 'ready', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on a legacy DB must migrate it, got: %v", err)
	}
	old, err := st.WorkspaceGet(ctx, "acme", "ws_old")
	if err != nil || old.Channels != nil {
		t.Fatalf("the legacy row after upgrade = %#v, %v; want no declaration", old.Channels, err)
	}
	decl := &store.WorkspaceChannels{"done": {From: store.WorkspaceChannelFromApp, Wake: true, MaxMessages: 4}}
	if ok, err := st.WorkspaceSetChannels(ctx, "acme", "ws_old", old.Channels, decl); err != nil || !ok {
		t.Fatalf("set channels on the legacy row = %v, %v", ok, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	again, err := Open(path)
	if err != nil {
		t.Fatalf("a second open of the upgraded DB: %v", err)
	}
	defer func() { _ = again.Close() }()
	got, err := again.WorkspaceGet(ctx, "acme", "ws_old")
	if err != nil || got.Channels == nil || !reflect.DeepEqual(*got.Channels, *decl) {
		t.Fatalf("after reopening = %#v, %v; want %#v", got.Channels, err, decl)
	}
}
