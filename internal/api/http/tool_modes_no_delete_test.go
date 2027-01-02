package http

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// tool_modes no_delete (WP-5 part A, F-6): a run holding Document and Memory in
// no_delete mode writes as before, and every call that deletes — a document, a
// Memory key, a SQL table — is refused before the tool runs. The store is read
// back afterwards, so "refused" means nothing was removed.
func TestToolModes_NoDeleteRefusesDeletesAndKeepsWritesInAModelRun(t *testing.T) {
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"keeper": {Model: "stub-model", SystemPrompt: "k", Tools: []string{"Document", "Memory"},
				MemoryScopes: []string{"user"}, SqlScopes: []string{"user"},
				ToolModes: map[string]string{"Document": config.ToolModeNoDelete, "Memory": config.ToolModeNoDelete}},
		},
	}
	calls := []struct {
		tool, input string
		refused     bool
	}{
		{"Document", modesImport, false},
		{"Document", `{"op":"delete_document","scope":"user","path":"/documents/notes"}`, true},
		{"Memory", `{"op":"set","scope":"user","key":"k","value":"v"}`, false},
		{"Memory", `{"op":"delete","scope":"user","key":"k"}`, true},
		{"Memory", `{"op":"sql_exec","scope":"user","statement":"CREATE TABLE t (x INTEGER)"}`, false},
		{"Memory", `{"op":"sql_exec","scope":"user","statement":"INSERT INTO t VALUES (1)"}`, false},
		{"Memory", `{"op":"sql_exec","scope":"user","statement":"DROP TABLE t"}`, true},
		{"Memory", `{"op":"sql_exec","scope":"user","statement":"ALTER TABLE t DROP COLUMN x"}`, true},
	}
	script := &scriptedProvider{}
	for i, c := range calls {
		script.scripts = append(script.scripts, modesCall("t"+string(rune('a'+i)), c.tool, c.input))
	}
	script.scripts = append(script.scripts, modesDone)

	cfg.Concurrency = config.Concurrency{MaxConcurrentRuns: 8, MaxQueueDepth: 8}
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "modes.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	doc := &builtin.Document{Store: st, SqlMem: mgr}
	mem := &builtin.Memory{Store: st, SqlMem: mgr}
	srv := New(cfg, &stubResolver{p: script}, []tools.Tool{doc, mem}, concurrency.New(8, 8, 5*time.Second), st)
	srv.sqlMem = mgr
	stopDetachedOnCleanup(t, srv)
	f := modesFixture{srv: srv, st: st, doc: doc}

	results := f.run(t, "keeper")
	if len(results) != len(calls) {
		t.Fatalf("tool results = %d, want %d", len(results), len(calls))
	}
	for i, c := range calls {
		r := results[i]
		refused := r.IsError && strings.Contains(r.Text, "no_delete mode")
		if refused != c.refused {
			t.Errorf("call %d (%s %s): refused = %v, want %v: %s", i+1, c.tool, c.input, refused, c.refused, r.Text)
		}
		if !c.refused && r.IsError {
			t.Errorf("call %d (%s %s) failed: %s", i+1, c.tool, c.input, r.Text)
		}
	}
	if n := f.documentCount(t); n != 1 {
		t.Errorf("the store holds %d documents after a refused delete_document, want 1", n)
	}
	got, err := mem.Execute(storeCtxWithScopes(), json.RawMessage(`{"op":"get","scope":"user","key":"k"}`))
	if err != nil || got.IsError || !strings.Contains(got.Text, `"v"`) {
		t.Errorf("Memory key k after a refused delete = %q (err %v), want its value", got.Text, err)
	}
	rows, err := mem.Execute(storeCtxWithScopes(), json.RawMessage(`{"op":"sql_query","scope":"user","statement":"SELECT x FROM t"}`))
	if err != nil || rows.IsError {
		t.Errorf("table t after a refused DROP = %q (err %v), want it readable", rows.Text, err)
	}
}

// storeCtxWithScopes is storeCtx with the user scope granted to Memory, for the
// fixture's own reads of the k/v and SQL planes.
func storeCtxWithScopes() context.Context {
	return tools.UpdateRunPolicy(storeCtx(), func(p *tools.RunPolicy) {
		p.Memory.AllowedScopes = []string{"user"}
		p.SqlMem.AllowedScopes = []string{"user"}
	})
}
