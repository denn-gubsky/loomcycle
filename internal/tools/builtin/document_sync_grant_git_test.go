package builtin

import (
	"context"
	"fmt"
	"testing"
)

// auditCount is how many git_<op> network attempts the sink has recorded.
func (e *gitSyncEnv) auditCount() int {
	e.sink.mu.Lock()
	defer e.sink.mu.Unlock()
	return len(e.sink.evs)
}

// RFC IC Q8 on a git source (RFC IC P2): a run without document_sync is
// refused set_remote, sync, diff_remote and unbind of a document bound to a
// file, and of a folder bound to a directory, before the repository is
// reached; a folder sync cannot make per-document bindings past the grant,
// and a pull-only run cannot sync a push folder even when it asks for a pull.
func TestDocumentSyncGrant_GitDocumentAndFolderAreRefusedWithoutIt(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		e := newGitSyncEnvOn(t, d, ctx)
		none := withDocSync(e.ctx)
		op := operatorCtx(none)
		docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
		remoteCommit(t, e.f, "docs", map[string]string{"handbook/a.md": "# A\n\nalpha\n"})

		// A document bound to a file.
		_, res := docExec(t, e.d, none, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/guide.md"}`, docID))
		wantSyncGrantRefusal(t, res, "git set_remote")
		e.do(t, op, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/guide.md"}`, docID))
		before := e.auditCount()
		for _, body := range []string{
			`{"op":"sync","scope":"user","id":%q}`,
			`{"op":"diff_remote","scope":"user","id":%q}`,
			`{"op":"unbind","scope":"user","id":%q}`,
		} {
			_, res := docExec(t, e.d, none, fmt.Sprintf(body, docID))
			wantSyncGrantRefusal(t, res, "git "+body)
		}

		// A folder bound to a directory.
		_, res = docExec(t, e.d, none, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook"}`)
		wantSyncGrantRefusal(t, res, "folder set_remote")
		e.do(t, op, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook"}`)
		for _, body := range []string{
			`{"op":"sync","scope":"user","under_path":"/kb/handbook"}`,
			`{"op":"diff_remote","scope":"user","under_path":"/kb/handbook"}`,
			`{"op":"unbind","scope":"user","under_path":"/kb/handbook"}`,
		} {
			_, res := docExec(t, e.d, none, body)
			wantSyncGrantRefusal(t, res, "folder "+body)
		}
		if n := e.auditCount(); n != before {
			t.Errorf("refused calls reached the repository %d times", n-before)
		}
		if out, res := docExec(t, e.d, e.ctx, `{"op":"get_document","scope":"user","path":"/kb/handbook/a"}`); !res.IsError {
			t.Errorf("a refused folder sync made a document: %v", out)
		}
		if b := e.do(t, e.ctx, `{"op":"get_binding","scope":"user","under_path":"/kb/handbook"}`); b["bound"] != true {
			t.Errorf("a refused unbind ended the folder binding: %v", b)
		}

		// A push folder: a pull-only run may not sync it, even asking for a pull,
		// since the bindings it would make are push bindings.
		e.do(t, op, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook","direction":"push"}`)
		_, res = docExec(t, e.d, withDocSync(e.ctx, "pull"), `{"op":"sync","scope":"user","under_path":"/kb/handbook","direction":"pull"}`)
		wantSyncGrantRefusal(t, res, "a pull-only run syncing a push folder")

		// With the grant, the folder pull runs and makes a's binding.
		e.do(t, op, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook"}`)
		pulled := e.do(t, withDocSync(e.ctx, "pull"), `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`)
		if created, _ := pulled["created"].([]any); len(created) != 1 {
			t.Errorf("the granted folder pull = %v, want a made", pulled)
		}
	})
}

// Binding again replaces a binding, which ends it: a pull-only run may not
// re-bind a push binding of a document or a folder as a pull one, and the row
// stays as it was.
func TestDocumentSyncGrant_RebindingNeedsTheOldDirection(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		e := newGitSyncEnvOn(t, d, ctx)
		op := operatorCtx(withDocSync(e.ctx))
		pull := withDocSync(e.ctx, "pull")
		docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")

		e.do(t, op, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/guide.md","direction":"push"}`, docID))
		_, res := docExec(t, e.d, pull, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"main:other.md"}`, docID))
		wantSyncGrantRefusal(t, res, "a pull-only run re-binding a push document")
		if b := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID)); b["direction"] != "push" || b["remote_ref"] != "docs:docs/guide.md" {
			t.Errorf("the document's binding changed: %v", b)
		}

		e.do(t, op, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook","direction":"push"}`)
		_, res = docExec(t, e.d, pull, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"main:elsewhere"}`)
		wantSyncGrantRefusal(t, res, "a pull-only run re-binding a push folder")
		if b := e.do(t, e.ctx, `{"op":"get_binding","scope":"user","under_path":"/kb/handbook"}`); b["direction"] != "push" || b["remote_ref"] != "docs:handbook" {
			t.Errorf("the folder's binding changed: %v", b)
		}

		// A pull binding is one a pull-only run may bind again.
		e.do(t, op, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/guide.md"}`, docID))
		e.do(t, pull, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"main:docs/guide.md"}`, docID))
	})
}
