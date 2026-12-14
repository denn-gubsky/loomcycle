package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IC P3: a git binding synced in both directions — the three-way merge,
// the conflict rules and records, the splice, the mass-change guard, and what
// crosses beside the parts (moves, the title, a gone file's mark, the audit
// line) — against the loopback git server of P2's tests.

// bindBoth makes a document from the guide file's text and binds it both ways
// with rule, then runs the first sync so a base exists.
func (e *gitSyncEnv) bindBoth(t *testing.T, rule string) string {
	t.Helper()
	docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/guide.md","direction":"both","conflict_rule":%q}`, docID, rule))
	if out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); out["state"] != syncStateInSync {
		t.Fatalf("first sync both = %v", out)
	}
	return docID
}

func (e *gitSyncEnv) sync(t *testing.T, docID, extra string) map[string]any {
	t.Helper()
	return e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q%s}`, docID, extra))
}

func (e *gitSyncEnv) conflicts(t *testing.T, docID, status string) []any {
	t.Helper()
	out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"list_conflicts","scope":"user","id":%q,"status":%q}`, docID, status))
	list, _ := out["conflicts"].([]any)
	return list
}

func (e *gitSyncEnv) commits(t *testing.T, branch string) int {
	t.Helper()
	n := 0
	fmt.Sscan(gitRun(t, e.f.bare, "rev-list", "--count", branch), &n)
	return n
}

// Each side's change goes to the other in one sync, in one commit; a part both
// changed keeps this document's version on both sides under the default rule,
// and the remote's version is kept as an open conflict record.
func TestDocumentSyncGit_BothCarriesEachSidesChangeAndKeepsLocalOnAConflict(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "")

	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nhello from there\n\n## Usage\n\nrun it\n"})
	e.setBody(t, docID, "Usage", "run it from here")
	before := e.commits(t, "docs")
	out := e.sync(t, docID, "")
	if out["state"] != syncStateInSync || out["updated"] != float64(1) || out["written"] != true {
		t.Fatalf("sync both = %v", out)
	}
	if e.commits(t, "docs") != before+1 {
		t.Errorf("a sync both made %d commits, want one", e.commits(t, "docs")-before)
	}
	got, file := e.exportClean(t, docID), remoteFile(t, e.f, "docs", "docs/guide.md")
	for _, want := range []string{"hello from there", "run it from here"} {
		if !strings.Contains(got, want) || !strings.Contains(file, want) {
			t.Errorf("want %q on both sides; document %q, file %q", want, got, file)
		}
	}
	// Nothing new: nothing written on either side.
	head := gitRun(t, e.f.bare, "rev-parse", "docs")
	if again := e.sync(t, docID, ""); again["written"] != false || again["state"] != syncStateInSync || gitRun(t, e.f.bare, "rev-parse", "docs") != head {
		t.Errorf("a sync with nothing new = %v", again)
	}

	// Both change Intro: local wins on both sides, the remote's text is kept.
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nedited there\n\n## Usage\n\nrun it from here\n"})
	e.setBody(t, docID, "Intro", "edited here")
	out = e.sync(t, docID, "")
	if out["state"] != syncStateInSync || len(out["conflicts"].([]any)) != 1 {
		t.Fatalf("conflicting sync = %v", out)
	}
	if file := remoteFile(t, e.f, "docs", "docs/guide.md"); !strings.Contains(file, "edited here") || strings.Contains(file, "edited there") {
		t.Errorf("the file after a local-rule conflict is %q", file)
	}
	recs := e.conflicts(t, docID, "open")
	if len(recs) != 1 {
		t.Fatalf("open conflicts = %v", recs)
	}
	rec := recs[0].(map[string]any)
	if rec["kept"] != conflictKeptLocal || rec["rule"] != syncConflictLocal || !strings.Contains(fmt.Sprint(rec["remote"]), "edited there") {
		t.Errorf("record = %v", rec)
	}
	// Taking local settles it without writing anything: both hold it already.
	res := e.do(t, e.ctx, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"local"}`, docID, rec["id"]))
	if res["resolved"] != true || res["written_local"] != false || res["written_remote"] != false {
		t.Errorf("resolve take local = %v", res)
	}
	if len(e.conflicts(t, docID, "open")) != 0 || len(e.conflicts(t, docID, "resolved")) != 1 {
		t.Errorf("after resolving, open %v", e.conflicts(t, docID, "all"))
	}
	// One document_sync audit line per sync, never a text.
	lines := 0
	for _, ev := range e.sink.evs {
		if ev.Action == "document_sync" {
			lines++
			if ev.DocSyncDirection == "" || ev.GitRepository == "" || ev.GitOutcome == "" {
				t.Errorf("audit line = %+v", ev)
			}
		}
	}
	if lines < 4 {
		t.Errorf("document_sync audit lines = %d, want one per sync and resolution", lines)
	}
}

// Under the rule hold a part both changed is written on neither side, the
// binding reports conflicts, and resolve_conflict writes the chosen text to
// the side that lacks it; the next sync then finds the two agreeing.
func TestDocumentSyncGit_HoldWritesNeitherSideUntilResolveConflictSettlesIt(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "hold")
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nthere\n\n## Usage\n\nrun it\n"})
	e.setBody(t, docID, "Intro", "here")
	e.setBody(t, docID, "Usage", "run it now")
	out := e.sync(t, docID, "")
	if out["state"] != syncStateConflicts {
		t.Fatalf("hold sync = %v", out)
	}
	got, file := e.exportClean(t, docID), remoteFile(t, e.f, "docs", "docs/guide.md")
	if !strings.Contains(got, "\nhere\n") || !strings.Contains(file, "there") || !strings.Contains(file, "run it now") {
		t.Errorf("hold wrote a side: document %q, file %q", got, file)
	}
	// A second sync renews the same record.
	e.sync(t, docID, "")
	recs := e.conflicts(t, docID, "open")
	if len(recs) != 1 || recs[0].(map[string]any)["kept"] != conflictKeptNeither {
		t.Fatalf("records = %v", recs)
	}
	id := recs[0].(map[string]any)["id"]
	res := e.do(t, e.ctx, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"text","body":"agreed"}`, docID, id))
	if res["written_local"] != true || res["written_remote"] != true {
		t.Fatalf("resolve take text = %v", res)
	}
	file = remoteFile(t, e.f, "docs", "docs/guide.md")
	if !strings.Contains(e.exportClean(t, docID), "agreed") || !strings.Contains(file, "agreed") || !strings.Contains(file, "run it now") {
		t.Errorf("after resolving: document %q, file %q", e.exportClean(t, docID), file)
	}
	if out := e.sync(t, docID, ""); out["state"] != syncStateInSync || out["written"] != false {
		t.Errorf("sync after the resolution = %v", out)
	}
	// A resolved record is not resolved twice.
	_, r := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"local"}`, docID, id))
	if !r.IsError {
		t.Errorf("resolving a resolved record answered %s", r.Text)
	}
}

// Under the rule remote a part both changed takes the file's text here; this
// side's version stays in the chunk's history and in the record.
func TestDocumentSyncGit_RemoteRuleTakesTheFilesVersion(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "remote")
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nthere\n\n## Usage\n\nrun it\n"})
	e.setBody(t, docID, "Intro", "here")
	if out := e.sync(t, docID, ""); out["state"] != syncStateInSync {
		t.Fatalf("remote-rule sync = %v", out)
	}
	if got := e.exportClean(t, docID); !strings.Contains(got, "there") {
		t.Errorf("document = %q", got)
	}
	recs := e.conflicts(t, docID, "open")
	if len(recs) != 1 || recs[0].(map[string]any)["kept"] != conflictKeptRemote || !strings.Contains(fmt.Sprint(recs[0].(map[string]any)["local"]), "here") {
		t.Errorf("records = %v", recs)
	}
}

// A part removed on one side is never removed from the other, nor brought
// back: each sync reports it, and the binding is diverged.
func TestDocumentSyncGit_BothNeverPropagatesARemovalAndNeverRestoresOne(t *testing.T) {
	e := newGitSyncEnv(t)
	out := e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/three","markdown":"# Three\n\n## A\n\na\n\n## B\n\nb\n\n## C\n\nc\n"}`)
	docID := asStr(out["document_id"])
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:three.md","direction":"both"}`, docID))
	e.sync(t, docID, "")
	// The file drops A; this side deletes C.
	remoteCommit(t, e.f, "docs", map[string]string{"three.md": "# Three\n\n## B\n\nb\n\n## C\n\nc\n"})
	cID, _ := e.partID(t, docID, "C")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, cID))
	for i := 0; i < 2; i++ {
		out := e.sync(t, docID, "")
		if out["state"] != syncStateDiverged || len(out["removed_on_remote"].([]any)) != 1 || len(out["removed_here"].([]any)) != 1 {
			t.Fatalf("sync %d = %v", i, out)
		}
		got, file := e.exportClean(t, docID), remoteFile(t, e.f, "docs", "three.md")
		if !strings.Contains(got, "## A") || strings.Contains(got, "## C") || strings.Contains(file, "## A") || !strings.Contains(file, "## C") {
			t.Errorf("sync %d: document %q, file %q", i, got, file)
		}
	}
}

// The file is spliced: a line before its first heading and its own spacing
// around parts this side did not change stay byte for byte.
func TestDocumentSyncGit_PushSplicesTheFileKeepingItsOwnBytes(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "")
	own := "<!-- kept by the file -->\n# Guide\n\n## Intro\n\nhello\n\n\n\n## Usage\n\nrun it\n"
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": own})
	e.sync(t, docID, "") // only spacing changed there: nothing to carry
	e.setBody(t, docID, "Usage", "run it again")
	if out := e.sync(t, docID, ""); out["written"] != true {
		t.Fatalf("sync = %v", out)
	}
	file := remoteFile(t, e.f, "docs", "docs/guide.md")
	if !strings.HasPrefix(file, "<!-- kept by the file -->\n# Guide\n\n## Intro\n\nhello\n\n\n\n## Usage") || !strings.Contains(file, "run it again") {
		t.Errorf("spliced file = %q", file)
	}
}

// A sync with a base that would change more than the guard's share writes
// nothing; allow_mass_change runs it; diff_remote shows the reading.
func TestDocumentSyncGit_MassChangeGuardStopsALargeRewrite(t *testing.T) {
	for _, direction := range []string{"pull", "both"} {
		t.Run(direction, func(t *testing.T) {
			e := newGitSyncEnv(t)
			var md, changed strings.Builder
			md.WriteString("# Big\n")
			changed.WriteString("# Big\n")
			for i := 0; i < 10; i++ {
				fmt.Fprintf(&md, "\n## P%d\n\nbody %d\n", i, i)
				fmt.Fprintf(&changed, "\n## P%d\n\nrewritten %d\n", i, i)
			}
			b, _ := json.Marshal(md.String())
			out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"import_md","scope":"user","path":"/kb/big","markdown":%s}`, b))
			docID := asStr(out["document_id"])
			e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:big.md","direction":"push"}`, docID))
			e.sync(t, docID, "")
			remoteCommit(t, e.f, "docs", map[string]string{"big.md": changed.String()})

			diff := e.do(t, e.ctx, fmt.Sprintf(`{"op":"diff_remote","scope":"user","id":%q,"direction":%q}`, docID, direction))
			if mc, _ := diff["mass_change"].(map[string]any); mc["over"] != true || mc["changes"] != float64(10) || mc["limit"] != float64(3) {
				t.Errorf("diff_remote mass_change = %v", diff["mass_change"])
			}
			_, res := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":%q}`, docID, direction))
			if !res.IsError || !strings.Contains(res.Text, "mass_change") {
				t.Fatalf("guarded sync = %v %s", res.IsError, res.Text)
			}
			if strings.Contains(e.exportClean(t, docID), "rewritten") {
				t.Errorf("the guard let a write through")
			}
			if out := e.sync(t, docID, fmt.Sprintf(`,"direction":%q,"allow_mass_change":true`, direction)); out["updated"] != float64(10) {
				t.Errorf("allowed sync = %v", out)
			}
		})
	}
}

// The guard's share is the operator's: storage.sync_max_change_percent.
func TestDocumentSyncGit_MassChangeLimitIsTheOperatorsShareAndNeverBelowThree(t *testing.T) {
	pct := 50
	cfg := &config.Config{Storage: config.StorageConfig{SyncMaxChangePct: &pct}}
	if got := massChangeLimit(cfg, 10); got != 5 {
		t.Errorf("50%% of 10 = %d", got)
	}
	if got := massChangeLimit(nil, 100); got != 30 {
		t.Errorf("default share of 100 = %d", got)
	}
	if got := massChangeLimit(nil, 2); got != 3 {
		t.Errorf("floor = %d", got)
	}
}

// The title crosses (Q5), and a part the file moved under another section is
// moved here when this side left it where it was.
func TestDocumentSyncGit_TitleAndAMoveMadeInTheFileComeIn(t *testing.T) {
	e := newGitSyncEnv(t)
	out := e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/tree","markdown":"# Tree\n\n## A\n\na\n\n## B\n\nb\n\n### Leaf\n\nleaf\n"}`)
	docID := asStr(out["document_id"])
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:tree.md","direction":"both"}`, docID))
	e.sync(t, docID, "")
	remoteCommit(t, e.f, "docs", map[string]string{"tree.md": "# Tree renamed\n\n## A\n\na\n\n### Leaf\n\nleaf\n\n## B\n\nb\n"})
	out = e.sync(t, docID, "")
	if out["title_updated"] != true || out["moved"] != float64(1) || out["state"] != syncStateInSync {
		t.Fatalf("sync = %v", out)
	}
	got := e.exportClean(t, docID)
	if !strings.HasPrefix(got, "# Tree renamed") || !strings.Contains(got, "## A\n\na\n\n### Leaf") {
		t.Errorf("document = %q", got)
	}
	// And this side's title goes out.
	key, _, _ := e.d.resolveScope(e.ctx, "user")
	root, _ := e.d.documentRootChunk(e.ctx, key, docID)
	rev, _ := e.d.chunkRevision(e.ctx, key, root)
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%d,"title":"Tree again"}`, root, rev))
	e.sync(t, docID, "")
	if file := remoteFile(t, e.f, "docs", "tree.md"); !strings.HasPrefix(file, "# Tree again") {
		t.Errorf("file = %q", file)
	}
}

// A file gone from the remote leaves the binding remote_gone and marks an
// imported document's source removed (as the runtime, not the caller).
func TestDocumentSyncGit_AGoneFileMarksAnImportedDocumentsSource(t *testing.T) {
	e := newGitSyncEnv(t)
	remoteCommit(t, e.f, "docs", map[string]string{"kb/note.md": "# Note\n\n## One\n\none\n"})
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb","source":"repo","remote_ref":"docs:kb","direction":"pull"}`)
	out := e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb"}`)
	created, _ := out["created"].([]any)
	if len(created) != 1 {
		t.Fatalf("folder pull = %v", out)
	}
	docID := asStr(created[0].(map[string]any)["document_id"])
	work := t.TempDir()
	gitRun(t, work, "clone", "-q", "-b", "docs", e.f.bare, ".")
	gitRun(t, work, "rm", "-q", "kb/note.md")
	gitRun(t, work, "commit", "-q", "-m", "gone")
	gitRun(t, work, "push", "-q", "origin", "HEAD:refs/heads/docs")
	res := e.sync(t, docID, "")
	if res["state"] != syncStateRemoteGone || res["source_marked_removed"] != true {
		t.Fatalf("sync of a gone file = %v", res)
	}
	tags := e.do(t, e.ctx, fmt.Sprintf(`{"op":"list_tags","scope":"user","document_id":%q}`, docID))
	if !strings.Contains(fmt.Sprint(tags), sourceRemovedTag) {
		t.Errorf("tags = %v", tags)
	}
}

// A push in both directions that loses its race to a writer who changed the
// file starts again from a fresh read and carries that writer's change in.
func TestDocumentSyncGit_BothStartsAgainWhenTheFileMovesUnderItsPush(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "")
	e.setBody(t, docID, "Usage", "run it here")
	var raced atomic.Bool
	inner := e.f.srv.Config.Handler
	e.f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("service") == "git-receive-pack" && raced.CompareAndSwap(false, true) {
			remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nhello there\n\n## Usage\n\nrun it\n"})
		}
		inner.ServeHTTP(w, r)
	})
	out := e.sync(t, docID, "")
	if !raced.Load() {
		t.Fatal("the race never ran: the test proves nothing")
	}
	file := remoteFile(t, e.f, "docs", "docs/guide.md")
	if out["state"] != syncStateInSync || !strings.Contains(file, "hello there") || !strings.Contains(file, "run it here") ||
		!strings.Contains(e.exportClean(t, docID), "hello there") {
		t.Errorf("sync = %v; file %q", out, file)
	}
}

// resolve_conflict is a sync: in a run it needs the grant for the direction it
// writes.
func TestDocumentSyncGit_ResolveConflictNeedsTheGrantForTheSideItWrites(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "hold")
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nthere\n\n## Usage\n\nrun it\n"})
	e.setBody(t, docID, "Intro", "here")
	e.sync(t, docID, "")
	id := e.conflicts(t, docID, "open")[0].(map[string]any)["id"]
	pull := inRunCtx(withDocSync(e.ctx, "pull"))
	_, res := docExec(t, e.d, pull, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"local"}`, docID, id))
	wantSyncGrantRefusal(t, res, "a pull-only run taking local (a push)")
	_, res = docExec(t, e.d, pull, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"text","body":"x"}`, docID, id))
	wantSyncGrantRefusal(t, res, "a pull-only run taking a text (both)")
	if _, res := docExec(t, e.d, pull, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"remote"}`, docID, id)); res.IsError {
		t.Errorf("a pull-only run taking remote: %s", res.Text)
	}
}

// A folder synced both ways writes every changed file in one commit and
// brings each file's change in.
func TestDocumentSyncGit_FolderBothWritesOneCommit(t *testing.T) {
	e := newGitSyncEnv(t)
	remoteCommit(t, e.f, "docs", map[string]string{"kb/a.md": "# A\n\n## One\n\none\n", "kb/b.md": "# B\n\n## Two\n\ntwo\n"})
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb","source":"repo","remote_ref":"docs:kb","direction":"both"}`)
	first := e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb"}`)
	if len(first["created"].([]any)) != 2 {
		t.Fatalf("first folder sync = %v", first)
	}
	aID, _ := e.d.docIDFromInput(e.ctx, mustUserKey(t, e), docInput{Path: "/kb/a"})
	bID, _ := e.d.docIDFromInput(e.ctx, mustUserKey(t, e), docInput{Path: "/kb/b"})
	e.setBody(t, aID, "One", "one here")
	e.setBody(t, bID, "Two", "two here")
	remoteCommit(t, e.f, "docs", map[string]string{"kb/c.md": "# C\n\n## Three\n\nthree\n"})
	before := e.commits(t, "docs")
	out := e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb"}`)
	if e.commits(t, "docs") != before+1 || out["state"] != syncStateInSync || len(out["created"].([]any)) != 1 {
		t.Fatalf("folder sync both = %v (commits %d)", out, e.commits(t, "docs")-before)
	}
	if !strings.Contains(remoteFile(t, e.f, "docs", "kb/a.md"), "one here") || !strings.Contains(remoteFile(t, e.f, "docs", "kb/b.md"), "two here") {
		t.Errorf("files not written")
	}
}

func mustUserKey(t *testing.T, e *gitSyncEnv) sqlmem.ScopeKey {
	t.Helper()
	key, _, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// Deleting a document ends its binding with its conflict records (Q6).
func TestDocumentSyncGit_DeletingTheDocumentDropsItsConflictRecords(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "hold")
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nthere\n\n## Usage\n\nrun it\n"})
	e.setBody(t, docID, "Intro", "here")
	e.sync(t, docID, "")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, docID))
	key := mustUserKey(t, e)
	res, err := e.d.query(e.ctx, key, `SELECT count(*) FROM document_sync_conflicts`)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := asInt64(res.Rows[0][0]); n != 0 {
		t.Errorf("conflict records after the delete = %d", n)
	}
}

// Both tiers: a two-way sync, a held conflict's record, its listing and its
// resolution.
func TestDocumentSyncGit_BothTiersTwoWayConflictRecords(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		e := newGitSyncEnvOn(t, d, ctx)
		docID := e.bindBoth(t, "hold")
		remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide renamed\n\n## Intro\n\nthere\n\n## Usage\n\nrun it\n"})
		e.setBody(t, docID, "Intro", "here")
		e.setBody(t, docID, "Usage", "run it now")
		if out := e.sync(t, docID, ""); out["state"] != syncStateConflicts || out["title_updated"] != true {
			t.Fatalf("sync = %v", out)
		}
		recs := e.conflicts(t, docID, "open")
		if len(recs) != 1 {
			t.Fatalf("records = %v", recs)
		}
		res := e.do(t, e.ctx, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"remote"}`, docID, recs[0].(map[string]any)["id"]))
		if res["written_local"] != true {
			t.Errorf("resolve = %v", res)
		}
		if out := e.sync(t, docID, ""); out["state"] != syncStateInSync {
			t.Errorf("sync after resolving = %v", out)
		}
		if file := remoteFile(t, e.f, "docs", "docs/guide.md"); !strings.Contains(file, "run it now") || !strings.Contains(file, "there") {
			t.Errorf("file = %q", file)
		}
	})
}

// A conflict record holds a part's text, so it shows only what the caller may
// read live: a record of a part withheld from the caller (the ontology's
// Questions) is neither listed nor resolvable, and a record of a document the
// caller may not read is not listed.
func TestDocumentSyncGit_ConflictRecordsHideWhatTheCallerCannotRead(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := e.bindBoth(t, "hold")
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nthere\n\n## Usage\n\nrun it\n"})
	e.setBody(t, docID, "Intro", "here")
	e.sync(t, docID, "")
	recs := e.conflicts(t, docID, "open")
	if len(recs) != 1 {
		t.Fatalf("records = %v", recs)
	}
	recID := asStr(recs[0].(map[string]any)["id"])
	introID, _ := e.partID(t, docID, "Intro")

	// Straight through dispatch, without Execute's row backstop.
	key, mscope, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	withheld := withQuestionWithholding(e.ctx, &questionWithholding{chunks: map[string]bool{introID: true}})
	call := func(v map[string]any) tools.Result {
		b, _ := json.Marshal(v)
		var in docInput
		_ = json.Unmarshal(b, &in)
		res, err := e.d.dispatch(withheld, key, mscope, in, b)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := call(map[string]any{"op": "list_conflicts", "scope": "user", "id": docID})
	if res.IsError || strings.Contains(res.Text, recID) || strings.Contains(res.Text, "there") {
		t.Errorf("list_conflicts showed a withheld part's record: %s", res.Text)
	}
	res = call(map[string]any{"op": "resolve_conflict", "scope": "user", "id": docID, "conflict_id": recID, "take": "remote"})
	if !res.IsError || !strings.Contains(res.Text, "no conflict record") {
		t.Errorf("resolve_conflict of a withheld part's record = %v %s", res.IsError, res.Text)
	}

	denied := userDocCtx(e.ctx, aclSet(t,
		authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:user"}},
		denyRule("read", "document:user:/kb/**")))
	out := e.do(t, denied, `{"op":"list_conflicts","scope":"user"}`)
	if list, _ := out["conflicts"].([]any); len(list) != 0 {
		t.Errorf("list_conflicts showed an unreadable document's records: %v", list)
	}
}
