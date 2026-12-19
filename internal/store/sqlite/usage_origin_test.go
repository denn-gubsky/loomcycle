package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestUsageOrigin_AnArchiveKeyedByFunctionKeyGainsTheOrigin — on a database
// written after the function key joined the archive's key but before the
// origin did (RFC IO), the archive is rebuilt onto the current key with its
// rows kept (reading an empty origin), the ledger gains the column, and a
// later fold of the same day and dimensions from a program's calls lands
// beside the old row instead of being refused or merged into it.
func TestUsageOrigin_AnArchiveKeyedByFunctionKeyGainsTheOrigin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "function-key-keyed.db")
	seed, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * 24 * time.Hour)
	bucket := (old.UnixNano() / nanosPerDay) * nanosPerDay
	for _, q := range []string{
		legacyTokenUsageDDL,
		`ALTER TABLE token_usage ADD COLUMN purpose TEXT NOT NULL DEFAULT 'chat'`,
		`ALTER TABLE token_usage ADD COLUMN audio_seconds REAL NOT NULL DEFAULT 0`,
		`ALTER TABLE token_usage ADD COLUMN input_chars INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE token_usage ADD COLUMN tier TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE token_usage ADD COLUMN user_tier TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE token_usage ADD COLUMN function_key TEXT NOT NULL DEFAULT ''`,
		`CREATE TABLE usage_archive (
			period_start          INTEGER NOT NULL,
			tenant_id             TEXT NOT NULL DEFAULT '',
			user_id               TEXT NOT NULL DEFAULT '',
			provider              TEXT NOT NULL,
			model                 TEXT NOT NULL,
			credential_source     TEXT NOT NULL,
			input_tokens          INTEGER NOT NULL DEFAULT 0,
			output_tokens         INTEGER NOT NULL DEFAULT 0,
			cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
			cache_read_tokens     INTEGER NOT NULL DEFAULT 0,
			cost                  REAL NOT NULL DEFAULT 0,
			cost_currency         TEXT NOT NULL DEFAULT '',
			call_count            INTEGER NOT NULL DEFAULT 0,
			unpriced_calls        INTEGER NOT NULL DEFAULT 0,
			purpose               TEXT NOT NULL DEFAULT 'chat',
			audio_seconds         REAL NOT NULL DEFAULT 0,
			input_chars           INTEGER NOT NULL DEFAULT 0,
			tier                  TEXT NOT NULL DEFAULT '',
			user_tier             TEXT NOT NULL DEFAULT '',
			function_key          TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (period_start, tenant_id, user_id, provider, model, credential_source, purpose, tier, user_tier, function_key)
		)`,
		`CREATE INDEX usage_archive_tenant_period ON usage_archive(tenant_id, period_start)`,
	} {
		if _, err := seed.Exec(q); err != nil {
			t.Fatalf("function-key-keyed schema: %v", err)
		}
	}
	if _, err := seed.Exec(`INSERT INTO usage_archive (period_start, tenant_id, user_id, provider, model, credential_source, purpose, input_tokens, call_count)
		VALUES (?, 't-or', '', 'p', 'm', 'operator', 'chat', 40, 4)`, bucket); err != nil {
		t.Fatal(err)
	}
	if err := seed.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatalf("Open on a function-key-keyed DB must migrate it, got: %v", err)
	}
	defer func() { _ = st.Close() }()
	ctx := context.Background()
	if has, err := hasConstraintKey(ctx, st.db, "usage_archive", currentUsageArchiveKey); err != nil || !has {
		t.Fatalf("upgraded usage_archive key includes origin = %v, %v", has, err)
	}

	if err := st.RecordCallUsage(ctx, store.TokenUsageRow{RunID: "r-or", TenantID: "t-or", Provider: "p", Model: "m",
		CredentialSource: "operator", InputTokens: 5, Origin: store.UsageOriginApp, TS: old}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RollupAndPruneUsage(ctx, time.Now().Add(-5*24*time.Hour)); err != nil {
		t.Fatalf("RollupAndPruneUsage on the upgraded DB: %v", err)
	}
	rows, err := st.db.Query(`SELECT origin, input_tokens FROM usage_archive WHERE tenant_id = 't-or'`)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]int64{}
	for rows.Next() {
		var k string
		var in int64
		if err := rows.Scan(&k, &in); err != nil {
			t.Fatal(err)
		}
		if _, dup := got[k]; dup {
			t.Fatalf("two archive rows for origin %q in one day bucket", k)
		}
		got[k] = in
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[""] != 40 || got[store.UsageOriginApp] != 5 {
		t.Errorf("archive by origin = %v, want {\"\": 40, app: 5}", got)
	}
}
