package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
)

// Both restore call sites answer with the SQL Memory scopes they left as they
// were, in one shape, and leave the field out when there is none.
func TestRestoreSnapshot_BothCallSitesNameTheSkippedSqlMemScopes(t *testing.T) {
	ctx := context.Background()
	srv, _ := makeServer(t, completingProvider(), makeBaseConfig())
	mgr, err := sqlmem.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	srv.sqlMem = mgr
	key := sqlmem.ScopeKey{Tenant: "t1", Scope: "user", ScopeID: "u1"}
	exec := func(stmt string) {
		t.Helper()
		if _, err := mgr.Exec(ctx, key, stmt, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	exec(`CREATE TABLE notes (id TEXT)`)
	exec(`INSERT INTO notes VALUES ('a'), ('b')`)
	_, raw, err := snapshot.Capture(ctx, srv.store, snapshot.CaptureOptions{SqlMem: mgr})
	if err != nil {
		t.Fatal(err)
	}

	viaHTTP := func() map[string]json.RawMessage {
		body, _ := json.Marshal(map[string]any{"json": json.RawMessage(raw)})
		req := httptest.NewRequest("POST", "/v1/_snapshots/inline/restore", bytes.NewReader(body))
		req.SetPathValue("id", "inline")
		rec := httptest.NewRecorder()
		srv.handleRestoreSnapshot(rec, req)
		out := map[string]json.RawMessage{}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%v: %s", err, rec.Body.String())
		}
		return out
	}
	viaConnector := func() map[string]json.RawMessage {
		res, err := srv.RestoreSnapshot(ctx, connector.RestoreSnapshotRequest{RawJSON: raw})
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(res)
		out := map[string]json.RawMessage{}
		if err := json.Unmarshal(b, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	const want = `[{"tenant":"t1","scope":"user","scope_id":"u1","tables":[{"name":"notes","reason":"has_rows"}]}]`
	for name, restore := range map[string]func() map[string]json.RawMessage{"http": viaHTTP, "connector": viaConnector} {
		// Every row is there: restored, and nothing to report.
		if got, ok := restore()["sqlmem_skipped"]; ok {
			t.Errorf("%s: a restore with nothing in the way sent sqlmem_skipped %s", name, got)
		}
	}
	exec(`DELETE FROM notes WHERE id = 'b'`)
	for name, restore := range map[string]func() map[string]json.RawMessage{"http": viaHTTP, "connector": viaConnector} {
		out := restore()
		if got := string(out["sqlmem_skipped"]); got != want {
			t.Errorf("%s: sqlmem_skipped = %s, want %s", name, got, want)
		}
		var counts map[string]int
		_ = json.Unmarshal(out["restored"], &counts)
		if counts["sqlmem_scopes"] != 0 || counts["sqlmem_scopes_skipped"] != 1 {
			t.Errorf("%s: restored = %v, want the scope counted as skipped only", name, counts)
		}
		if !strings.Contains(string(out["warnings"]), "sqlmem scope t1/user/u1: NOT restored") {
			t.Errorf("%s: warnings = %s, want one naming the scope", name, out["warnings"])
		}
	}
}
