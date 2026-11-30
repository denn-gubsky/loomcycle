package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// legacyChannelCursorsDDL is channel_cursors as it stood before RFC HL: one
// cursor per (tenant_id, channel, scope, scope_id), by the table key and by
// the unique index the ack upsert targeted.
const legacyChannelCursorsDDL = `CREATE TABLE channel_cursors (
	channel    TEXT    NOT NULL,
	scope      TEXT    NOT NULL,
	scope_id   TEXT    NOT NULL,
	cursor     TEXT    NOT NULL,
	updated_at INTEGER NOT NULL,
	tenant_id  TEXT    NOT NULL DEFAULT '',
	PRIMARY KEY (tenant_id, channel, scope, scope_id)
)`

// TestChannelCursorSubscriber_AnUpgradedTableKeepsItsCursorsAndAdmitsASubscriber
// — on a database written before RFC HL, a cursor reads back as the shared
// one, and the old key and unique index are gone: a run's own cursor on the
// same channel and scope identity is admitted beside it.
func TestChannelCursorSubscriber_AnUpgradedTableKeepsItsCursorsAndAdmitsASubscriber(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := store.EncodeChannelCursor(time.Unix(0, 1_000), "msg_000000000000000000000001")
	newer := store.EncodeChannelCursor(time.Unix(0, 2_000), "msg_000000000000000000000002")
	for _, q := range []string{legacyChannelCursorsDDL,
		`CREATE UNIQUE INDEX uniq_channel_cursors_tenant ON channel_cursors(tenant_id, channel, scope, scope_id)`,
		`INSERT INTO channel_cursors (channel, scope, scope_id, cursor, updated_at, tenant_id) VALUES ('ch', 'agent', 'x', '` + old + `', 1, 'acme')`,
	} {
		if _, err := seed.Exec(q); err != nil {
			t.Fatalf("legacy schema: %v", err)
		}
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on a legacy DB must migrate it, got: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()

	if got, err := st.ChannelCommittedCursor(ctx, "acme", "ch", store.MemoryScopeAgent, "x"); err != nil || got != old {
		t.Fatalf("the legacy cursor after upgrade = %q, %v; want %q as the shared cursor", got, err, old)
	}
	if has, err := hasConstraintKey(ctx, st.db, "channel_cursors", []string{"tenant_id", "channel", "scope", "scope_id"}); err != nil || has {
		t.Fatalf("the upgraded table still has its four-column key = %v, %v", has, err)
	}
	var idx int
	if err := st.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = 'uniq_channel_cursors_tenant'`).Scan(&idx); err != nil || idx != 0 {
		t.Fatalf("the four-column unique index is still there (%d, %v)", idx, err)
	}
	run := store.ChannelCursorKey{TenantID: "acme", Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x", Subscriber: store.ChannelRunSubscriber("r1")}
	if err := st.ChannelAckAs(ctx, run, newer); err != nil {
		t.Fatalf("a run's own cursor beside the shared one: %v", err)
	}
	if got, _ := st.ChannelCommittedCursorAs(ctx, run); got != newer {
		t.Errorf("the run's cursor = %q, want %q", got, newer)
	}
	if got, _ := st.ChannelCommittedCursor(ctx, "acme", "ch", store.MemoryScopeAgent, "x"); got != old {
		t.Errorf("the shared cursor moved to %q, want %q", got, old)
	}
}

// TestChannelCursorSubscriber_AReopenedDBIsStable — every boot replays the
// migration: a second open must neither rebuild nor lose a subscriber's row.
func TestChannelCursorSubscriber_AReopenedDBIsStable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fresh.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	cur := store.EncodeChannelCursor(time.Unix(0, 1_000), "msg_000000000000000000000003")
	run := store.ChannelCursorKey{TenantID: "acme", Channel: "ch", Scope: store.MemoryScopeAgent, ScopeID: "x", Subscriber: store.ChannelRunSubscriber("r1")}
	if err := st.ChannelAckAs(ctx, run, cur); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	st, err = Open(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = st.Close() }()
	if got, _ := st.ChannelCommittedCursorAs(ctx, run); got != cur {
		t.Errorf("after reopen the run's cursor = %q, want %q", got, cur)
	}
}
