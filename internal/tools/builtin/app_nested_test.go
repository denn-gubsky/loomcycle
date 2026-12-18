package builtin

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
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
	s, err := sqlite.Open(":memory:")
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

// A program may not edit the tenant ontology: its edits start an operator's
// rename and merge jobs. Another tenant document's chunk still updates.
func TestExecuteApp_UpdateChunkOfAnOntologyEntryIsRefused(t *testing.T) {
	f := newRetiredFixture(t)
	grant := appgrant.Grant{Tools: map[string][]string{"Document": {"update_chunk", "get_chunk"}}, Scopes: []string{"tenant"}}
	app := appCtx(f.ctx, grant, "Document", `{"op":"update_chunk","scope":"tenant"}`)

	id := f.chunk("Reporting")
	g := f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": id})
	_, r := f.do(app, map[string]any{"op": "update_chunk", "scope": "tenant", "id": id, "revision": int(g["revision"].(float64)), "body": "edited by a program"})
	if !r.IsError || appCode(t, r) != appgrant.RefuseOpForbidden {
		t.Errorf("a program's update of an ontology concept: %+v", r)
	}

	doc := f.must(map[string]any{"op": "create_document", "scope": "tenant", "title": "Notes"})
	ch := f.must(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": doc["document_id"], "title": "One"})
	if _, r := f.do(app, map[string]any{"op": "update_chunk", "scope": "tenant", "id": ch["id"], "revision": 1, "body": "fine"}); r.IsError {
		t.Errorf("a program's update of an ordinary chunk: %s", r.Text)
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
	grant := appgrant.Grant{Tools: map[string][]string{"File": {"commit"}, "Document": {"import_md", "import_md:reimport", "add_tags", "export_md"}},
		Scopes: []string{"agent"}}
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
