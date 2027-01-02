package http

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
)

// Both restore call sites answer with the SQL Memory scopes they left as they
// were, in one shape, and leave the field out when there is none.
func TestRestoreSnapshot_BothCallSitesNameTheSkippedSqlMemScopes(t *testing.T) {
	ctx := context.Background()
	srv, _ := makeServer(t, completingProvider(), makeBaseConfig())
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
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
	const want = `[{"tenant":"t1","scope":"user","scope_id":"u1","reason":"rows_in_the_way","tables":[{"name":"notes","reason":"has_rows"}]}]`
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

// A caller that hangs up does not stop a restore half way, and its result is in
// the log.
func TestRestoreSnapshot_GoesOnWhenTheCallerIsGone(t *testing.T) {
	ctx := context.Background()
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	key := sqlmem.ScopeKey{Tenant: "t1", Scope: "user", ScopeID: "u1"}
	for _, stmt := range []string{`CREATE TABLE notes (id TEXT)`, `INSERT INTO notes VALUES ('a')`} {
		if _, err := mgr.Exec(ctx, key, stmt, nil, 0); err != nil {
			t.Fatal(err)
		}
	}
	src, _ := makeServer(t, completingProvider(), makeBaseConfig())
	_, raw, err := snapshot.Capture(ctx, src.store, snapshot.CaptureOptions{SqlMem: mgr})
	if err != nil {
		t.Fatal(err)
	}
	for name, restore := range map[string]func(*Server, context.Context){
		"http": func(srv *Server, gone context.Context) {
			body, _ := json.Marshal(map[string]any{"json": json.RawMessage(raw)})
			req := httptest.NewRequest("POST", "/v1/_snapshots/inline/restore", bytes.NewReader(body)).WithContext(gone)
			req.SetPathValue("id", "inline")
			srv.handleRestoreSnapshot(httptest.NewRecorder(), req)
		},
		"connector": func(srv *Server, gone context.Context) {
			_, _ = srv.RestoreSnapshot(gone, connector.RestoreSnapshotRequest{RawJSON: raw})
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _ := makeServer(t, completingProvider(), makeBaseConfig())
			dst, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = dst.Close() })
			srv.sqlMem = dst
			var log syncBuffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
			defer slog.SetDefault(old)

			gone, cancel := context.WithCancel(ctx)
			cancel()
			restore(srv, gone)
			srv.detached.Wait() // its rule report may log too
			if res, err := dst.Query(ctx, key, `SELECT id FROM notes`, nil); err != nil || len(res.Rows) != 1 {
				t.Errorf("the scope after the caller hung up: %v, %v; want it restored", res, err)
			}
			if !strings.Contains(log.String(), "snapshot restore finished") || !strings.Contains(log.String(), "sqlmem_scopes:1") {
				t.Errorf("log = %s, want the restore's result", log.String())
			}
		})
	}
}
