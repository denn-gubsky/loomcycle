package sqlite

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestGeneratedMedia_AnUpgradedDatabaseGainsTheColumns — a database written
// before RFC IT opens, its rows read back with no pieces and no record, and
// new rows keep theirs.
func TestGeneratedMedia_AnUpgradedDatabaseGainsTheColumns(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "pre-media.db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCallUsage(ctx, store.TokenUsageRow{RunID: "r", Provider: "p", Model: "m", CredentialSource: "operator", InputTokens: 7}); err != nil {
		t.Fatal(err)
	}
	if err := st.FileProvenancePut(ctx, store.FileProvenanceRow{TenantID: "t", Volume: "docs", Path: "a", SHA256: "x", Source: "run"}); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE token_usage DROP COLUMN pieces`, `ALTER TABLE usage_archive DROP COLUMN pieces`,
		`ALTER TABLE file_provenance DROP COLUMN generated`, `ALTER TABLE file_provenance DROP COLUMN generated_input`,
		`ALTER TABLE file_provenance DROP COLUMN generated_by`,
	} {
		if _, err := st.db.ExecContext(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	_ = st.Close()

	st, err = Open(path)
	if err != nil {
		t.Fatalf("Open on a pre-media database must migrate it, got: %v", err)
	}
	defer func() { _ = st.Close() }()
	if got, err := st.TokenUsageForRun(ctx, "r"); err != nil || len(got) != 1 || got[0].Pieces != 0 || got[0].InputTokens != 7 {
		t.Errorf("old ledger row = %+v, %v", got, err)
	}
	if got, err := st.FileProvenanceGet(ctx, "t", "docs", "a"); err != nil || got.Generated != nil || got.SHA256 != "x" {
		t.Errorf("old provenance row = %+v, %v", got, err)
	}
	if err := st.RecordCallUsage(ctx, store.TokenUsageRow{RunID: "r2", TenantID: "t", Provider: "p", Model: "m", CredentialSource: "operator",
		Purpose: store.UsagePurposeImageGeneration, Pieces: 3, TS: time.Now().Add(-10 * 24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RollupAndPruneUsage(ctx, time.Now().Add(-5*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	var pieces int64
	if err := st.db.QueryRowContext(ctx, `SELECT pieces FROM usage_archive WHERE tenant_id = 't'`).Scan(&pieces); err != nil || pieces != 3 {
		t.Errorf("archived pieces = %d, %v; want 3", pieces, err)
	}
}
