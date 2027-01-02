package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// RFC IO PR2: what a program's call reaches in-process is held to its grant,
// and the Decision flags PR1 left are applied where the tool can see what
// Check could not.

// appCtx marks ctx as carrying a program's call to tool under grant, with
// Check's decision for input, as ExecuteApp would.
func appCtx(ctx context.Context, grant appgrant.Grant, tool, input string) context.Context {
	return tools.WithAppCall(ctx, &tools.AppCall{Grant: grant, Tool: tool, Decision: appgrant.Check(grant, tool, json.RawMessage(input))})
}

func appCode(t *testing.T, r tools.Result) string {
	t.Helper()
	var b struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal([]byte(r.Text), &b); err != nil {
		return ""
	}
	return b.Code
}

// A Calc result written to a Memory key needs Memory set in the program's
// grant, asked where the reference is resolved, not only by the outer check.
func TestExecuteApp_CalcToCannotWriteAMemoryKeyTheGrantLeavesOut(t *testing.T) {
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	c := &Calc{Memory: &Memory{Store: s, MaxValueBytes: 65536, DefaultQuotaBytes: 1 << 20}}
	ctx := tools.UpdateRunPolicy(calcRefCtx(calcBase(), t.TempDir(), "Memory"), func(rp *tools.RunPolicy) {
		rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"user"}}
	})
	const in = `{"expr":"1+1","to":"memory:user/k"}`

	readOnly := appgrant.Grant{Tools: map[string][]string{"Calc": {"call", "call:to"}, "Memory": {"get"}}, Scopes: []string{"user"}}
	if _, res := calcExec(t, c, appCtx(ctx, readOnly, "Calc", `{}`), in); !res.IsError || appCode(t, res) != appgrant.RefuseOpNotGranted {
		t.Fatalf("a write to memory:user/k without Memory set: %+v", res)
	}
	if _, res := calcExec(t, c, ctx, `{"expr":"x","from":{"x":"memory:user/k"}}`); !res.IsError {
		t.Errorf("the refused write wrote the key: %s", res.Text)
	}
	writes := appgrant.Grant{Tools: map[string][]string{"Calc": {"call", "call:to"}, "Memory": {"get", "set"}}, Scopes: []string{"user"}}
	if _, res := calcExec(t, c, appCtx(ctx, writes, "Calc", `{}`), in); res.IsError {
		t.Errorf("a granted write: %s", res.Text)
	}
}

// File import makes a Document import_md, which the program's grant must name.
func TestExecuteApp_FileImportCannotReachADocumentOpTheGrantLeavesOut(t *testing.T) {
	f, ctx, d, docs := fileDocRun(t)
	if err := os.WriteFile(filepath.Join(docs, "note.md"), []byte("# Note\n\nbody\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	in := map[string]any{"op": "import", "path": "volume:docs:note.md"}
	fileOnly := appgrant.Grant{Tools: map[string][]string{"File": {"import"}}, Scopes: []string{"user"}}
	if _, res := fileOp(t, f, appCtx(ctx, fileOnly, "File", `{"op":"import"}`), in); !res.IsError || appCode(t, res) != appgrant.RefuseOpNotGranted {
		t.Fatalf("an import without Document import_md: %+v", res)
	}
	if out, _ := docExec(t, d, ctx, `{"op":"query_documents","scope":"user"}`); len(jsonArray(out["documents"])) != 0 {
		t.Errorf("the refused import made a document: %v", out)
	}
	both := appgrant.Grant{Tools: map[string][]string{"File": {"import"}, "Document": {"import_md"}}, Scopes: []string{"user"}}
	if _, res := fileOp(t, f, appCtx(ctx, both, "File", `{"op":"import"}`), in); res.IsError {
		t.Errorf("a granted import: %s", res.Text)
	}
}

// A program's document made without a path claims the default name: a name
// another document holds is reported and left with its holder.
func TestExecuteApp_DocumentWithoutAPathNeverRepointsATakenName(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	first, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"Plan"}`)
	if r.IsError {
		t.Fatal(r.Text)
	}
	grant := appgrant.Grant{Tools: map[string][]string{"Document": {"create_document"}}, Scopes: []string{"user"}}
	const in = `{"op":"create_document","scope":"user","title":"Plan"}`
	second, r := docExec(t, d, appCtx(ctx, grant, "Document", in), in)
	if r.IsError {
		t.Fatal(r.Text)
	}
	if second["path_taken"] != true {
		t.Errorf("a program's create over a taken name: %v, want path_taken", second)
	}
	got, r := docExec(t, d, ctx, `{"op":"get_document","scope":"user","path":"/documents/Plan"}`)
	if r.IsError || got["document_id"] != first["document_id"] {
		t.Errorf("/documents/Plan names %v, want the first document %v", got["document_id"], first["document_id"])
	}
}

// A program's extract of a recording runs speech-to-text only when its grant
// names File transcribe and has a model budget.
func TestExecuteApp_ExtractOfARecordingNeedsTranscribe(t *testing.T) {
	f, ctx, _, docs := fileDocRun(t)
	if err := os.WriteFile(filepath.Join(docs, "call.wav"), testWAV(1000, time.Second), 0o600); err != nil {
		t.Fatal(err)
	}
	grant := appgrant.Grant{Tools: map[string][]string{"File": {"extract"}}, Scopes: []string{"user"}}
	in := map[string]any{"op": "extract", "path": "volume:docs:call.wav"}
	_, res := fileOp(t, f, appCtx(ctx, grant, "File", `{"op":"extract"}`), in)
	if !res.IsError || appCode(t, res) != appgrant.RefuseOpNotGranted {
		t.Errorf("a program's extract of a recording: %+v", res)
	}
}

// A program's commit writes to the scope its checkout recorded; a grant that
// does not name that scope is refused before anything is read or written.
func TestExecuteApp_FileCommitIsJudgedOnTheCheckoutsScope(t *testing.T) {
	f, _, _ := coSetup(t, lifecycle.Limits{})
	f.checkoutKB(t, f.ctx)
	ws, err := f.ws.tool.Manager.Get(context.Background(), f.owner(), "w")
	if err != nil {
		t.Fatal(err)
	}
	grant := appgrant.Grant{Tools: map[string][]string{"File": {"commit"}, "Document": {"import_md", "import_md:reimport", "add_tags", "export_md"}},
		Scopes: []string{"agent"}, Workspace: "w", WorkspaceID: ws.ID}
	in := map[string]any{"op": "commit", "from": "workspace:w:docs/"}
	_, res := f.exec(t, appCtx(f.ctx, grant, "File", `{"op":"commit","scope":"agent"}`), in)
	if !res.IsError || appCode(t, res) != appgrant.RefuseScopeNotGranted {
		t.Errorf("a commit of a user-scope checkout under a grant of agent: %+v", res)
	}
	grant.Scopes = []string{"user"}
	if _, res := f.exec(t, appCtx(f.ctx, grant, "File", `{"op":"commit"}`), in); res.IsError {
		t.Errorf("a dry-run commit in the granted scope: %s", res.Text)
	}
}

// A program's SQL while the agent holds a transaction open on the scope is
// refused, so it neither joins the agent's transaction nor aborts it; once the
// agent commits, the same statement runs on its own.
func TestExecuteApp_SQLWhileTheRunHoldsATransactionIsRefused(t *testing.T) {
	tool, _, ctx, cleanup := sqlMemoryFixture(t)
	defer cleanup()
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", TenantID: "tenantA", AgentID: "a_test", RootRunID: "run-1"})
	ctx = withSqlScopes(ctx, "agent")
	run := func(c context.Context, payload string) tools.Result {
		t.Helper()
		res, err := tool.Execute(c, json.RawMessage(payload))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	grant := appgrant.Grant{Tools: map[string][]string{"Memory": {"sql_query", "sql_exec"}}, Scopes: []string{"agent"}}
	const bad = `{"op":"sql_exec","scope":"agent","statement":"INSERT INTO nope VALUES (1)"}`
	app := appCtx(ctx, grant, "Memory", bad)

	if r := run(ctx, `{"op":"sql_exec","scope":"agent","statement":"CREATE TABLE t (x INT)"}`); r.IsError {
		t.Fatal(r.Text)
	}
	if r := run(ctx, `{"op":"sql_begin","scope":"agent"}`); r.IsError {
		t.Fatal(r.Text)
	}
	if r := run(ctx, `{"op":"sql_exec","scope":"agent","statement":"INSERT INTO t VALUES (1)"}`); r.IsError {
		t.Fatal(r.Text)
	}
	for _, payload := range []string{bad, `{"op":"sql_query","scope":"agent","statement":"SELECT count(*) FROM t"}`} {
		r := run(app, payload)
		if !r.IsError || r.Error == nil || r.Error.Code != SQLCodeTxnOpen {
			t.Errorf("a program's %s inside the agent's transaction = %+v, want %s", payload, r, SQLCodeTxnOpen)
		}
	}
	if r := run(ctx, `{"op":"sql_commit","scope":"agent"}`); r.IsError {
		t.Fatalf("the agent's commit after the program's refused statements: %s", r.Text)
	}
	if r := run(app, `{"op":"sql_query","scope":"agent","statement":"SELECT count(*) FROM t"}`); r.IsError || !strings.Contains(r.Text, "1") {
		t.Errorf("a program's query after the commit = %+v", r)
	}
}

// A program bound to one of its run's workspaces reaches that workspace and
// no other: a File copy, extract or write naming a sibling workspace of the
// same run is refused, whatever name the binding carries — the workspace's
// id decides, on the row the reference resolves to.
func TestExecuteApp_FileReachesOnlyTheBoundWorkspacesID(t *testing.T) {
	f := newFCFixture(t, inbox.Service{}, lifecycle.Limits{})
	f.open(t, "ws_a")
	f.open(t, "ws_b")
	f.wsPut(t, "ws_a", "a.txt", "mine")
	f.wsPut(t, "ws_b", "secrets/key.txt", "theirs")
	rowA, err := f.ws.tool.Manager.Get(context.Background(), f.owner(), "ws_a")
	if err != nil {
		t.Fatal(err)
	}
	grant := appgrant.Grant{Tools: map[string][]string{"File": {"copy", "extract"}}, Scopes: []string{"user"}, Workspace: "ws_a", WorkspaceID: rowA.ID}
	run := func(g appgrant.Grant, in map[string]any) tools.Result {
		t.Helper()
		raw, _ := json.Marshal(in)
		_, res := f.exec(t, appCtx(f.ctx, g, "File", string(raw)), in)
		return res
	}
	for _, in := range []map[string]any{
		{"op": "copy", "from": "workspace:ws_b:secrets/key.txt", "to": "workspace:ws_a:loot.txt"},
		{"op": "copy", "from": "workspace:ws_a:a.txt", "to": "workspace:ws_b:planted.txt"},
		{"op": "extract", "path": "workspace:ws_b:secrets/key.txt"},
	} {
		if r := run(grant, in); !r.IsError || !strings.Contains(r.Text, `"code":"`+appgrant.RefuseWorkspaceNotBound+`"`) {
			t.Errorf("%v from a program bound to ws_a = %+v, want %s", in, r, appgrant.RefuseWorkspaceNotBound)
		}
	}
	// A binding whose name and id disagree: the id is the workspace.
	lying := grant
	lying.Workspace = "ws_b"
	if r := run(lying, map[string]any{"op": "copy", "from": "workspace:ws_b:secrets/key.txt", "to": "workspace:ws_b:out.txt"}); !r.IsError || !strings.Contains(r.Text, `"code":"`+appgrant.RefuseWorkspaceNotBound+`"`) {
		t.Errorf("a ref to ws_b under a binding of ws_a's id = %+v", r)
	}
	if f.wsHas(t, "ws_a", "loot.txt") || f.wsHas(t, "ws_b", "planted.txt") || f.wsHas(t, "ws_b", "out.txt") {
		t.Error("a refused call wrote a file")
	}
	if r := run(grant, map[string]any{"op": "copy", "from": "workspace:ws_a:a.txt", "to": "workspace:ws_a:b.txt"}); r.IsError {
		t.Errorf("a copy inside the bound workspace: %s", r.Text)
	}
}

// A program's import_md reads a volume: image only when its grant holds Read
// (or File), the tools that reach a volume themselves: a Document grant alone
// does not read the run's volume files into a document.
func TestExecuteApp_ImportMDReadsAVolumeImageOnlyWithReadOrFile(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx, _, _ := volumeDocCtx(t, base, []string{"Document", "Read", "File"})
	md := "# Doc\n\n## Logo\n\n![logo](volume:docs:logo.png)\n"
	in, _ := json.Marshal(map[string]any{"op": "import_md", "scope": "user", "markdown": md})
	for _, tc := range []struct {
		name  string
		tools map[string][]string
		want  int
	}{
		{"Document only", map[string][]string{"Document": {"import_md"}}, 0},
		{"with Read", map[string][]string{"Document": {"import_md"}, "Read": {"call"}}, 1},
		{"with File", map[string][]string{"Document": {"import_md"}, "File": {"copy"}}, 1},
	} {
		g := appgrant.Grant{Tools: tc.tools, Scopes: []string{"user"}}
		out, r := docExec(t, d, appCtx(ctx, g, "Document", string(in)), string(in))
		if r.IsError {
			t.Fatalf("%s: import_md: %s", tc.name, r.Text)
		}
		if got := asInt(out["image_chunks"]); got != tc.want {
			t.Errorf("%s: image_chunks = %d, want %d (%v)", tc.name, got, tc.want, out)
		}
	}
}

// A program's statement reads whether a transaction is open once, and never
// runs on one: a transaction the agent opens between that read and the
// statement's dispatch is not joined; the statement takes the plain path.
func TestExecuteApp_AppTxnRouteReadsOnceAndTakesThePlainPath(t *testing.T) {
	tool, _, ctx, cleanup := sqlMemoryFixture(t)
	defer cleanup()
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: "alice", TenantID: "tenantA", AgentID: "a_test", RootRunID: "run-1"})
	ctx = withSqlScopes(ctx, "agent")
	var reads atomic.Int32
	// Closed at the first read, open at every later one: the agent's
	// sql_begin landing just after the program's check.
	tool.txnOpen = func(string) bool { return reads.Add(1) > 1 }
	grant := appgrant.Grant{Tools: map[string][]string{"Memory": {"sql_query", "sql_exec"}}, Scopes: []string{"agent"}}
	for _, in := range []string{
		`{"op":"sql_exec","scope":"agent","statement":"CREATE TABLE t (x INT)"}`,
		`{"op":"sql_query","scope":"agent","statement":"SELECT count(*) FROM t"}`,
	} {
		reads.Store(0)
		res, err := tool.Execute(appCtx(ctx, grant, "Memory", in), json.RawMessage(in))
		if err != nil {
			t.Fatal(err)
		}
		if res.IsError {
			t.Errorf("%s with a transaction opening after the check = %s, want it run on the plain path", in, res.Text)
		}
		if n := reads.Load(); n != 1 {
			t.Errorf("%s read whether a transaction is open %d times, want once", in, n)
		}
	}
}
