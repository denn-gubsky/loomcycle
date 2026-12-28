package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/docremote/gdocs/gdocstest"
)

// No sync expands an `![[target]]` embed: the line crosses as it is, both ways,
// whoever wrote it and whoever runs the sync. An expanded one would send the
// remote another document's text.

const (
	embedSecret = "the other document's own text"
	embedLine   = "![[/kb/secret_plan]]"
)

// embedTarget makes the document embedLine names.
func embedTarget(t *testing.T, d *Document, ctx context.Context) {
	t.Helper()
	syncDo(t, d, ctx, fmt.Sprintf(`{"op":"import_md","scope":"user","path":"/kb/secret_plan","markdown":"# Secret\n\n%s\n"}`, embedSecret))
}

// storedBodies is the document's bodies as stored (a metadata export).
func storedBodies(t *testing.T, d *Document, ctx context.Context, docID string) string {
	t.Helper()
	return asStr(syncDo(t, d, ctx, fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q}`, docID))["markdown"])
}

func wantLiteralEmbed(t *testing.T, where, text string) {
	t.Helper()
	if strings.Contains(text, embedSecret) || !strings.Contains(text, embedLine) {
		t.Errorf("%s = %q, want the embed line as written and not its target's text", where, text)
	}
}

func TestDocumentSyncGit_AnEmbedAddedInTheFileIsNeverExpandedIntoIt(t *testing.T) {
	for _, tc := range []struct{ name, file string }{
		{"new part", gitSyncGuide + "\n## More\n\nsee\n\n" + embedLine + "\n\nend\n"},
		{"changed part", strings.Replace(gitSyncGuide, "hello", "hello "+embedLine, 1)},
		{"opening text", strings.Replace(gitSyncGuide, "# Guide\n", "# Guide\n\n"+embedLine+"\n", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newGitSyncEnv(t)
			embedTarget(t, e.d, e.ctx)
			docID := e.bindBoth(t, "")
			remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": tc.file})
			head := e.docsHead(t)

			out := e.sync(t, docID, "")
			if out["state"] != syncStateInSync || len(out["conflicts"].([]any)) != 0 {
				t.Errorf("sync = %v", out)
			}
			if got := remoteFile(t, e.f, "docs", "docs/guide.md"); got != strings.TrimSpace(tc.file) {
				t.Errorf("the file is %q, want it byte for byte as its writer left it", got)
			}
			if e.docsHead(t) != head {
				t.Error("the sync made a commit with nothing to say")
			}
			wantLiteralEmbed(t, "the document", storedBodies(t, e.d, e.ctx, docID))
			// The caller's own export still shows the target.
			if got := e.exportClean(t, docID); !strings.Contains(got, embedSecret) {
				t.Errorf("export_md no longer expands the embed: %q", got)
			}
			// A pull and a push with no edit report and write nothing.
			for _, dir := range []string{"pull", "push", "both"} {
				if out := e.syncOp(t, docID, "sync", dir); out["written"] != false || out["state"] != syncStateInSync {
					t.Errorf("%s with no edit = %v", dir, out)
				}
			}
			if e.docsHead(t) != head {
				t.Error("a sync with no edit made a commit")
			}
		})
	}
}

// A push that does write (another part changed here) leaves the embed line.
func TestDocumentSyncGit_APushWritesAnEmbedMadeHereAsItsLine(t *testing.T) {
	e := newGitSyncEnv(t)
	embedTarget(t, e.d, e.ctx)
	docID := e.bindBoth(t, "")
	e.setBody(t, docID, "Usage", "see "+embedLine)
	if diff := fmt.Sprint(e.syncOp(t, docID, "diff_remote", "push")); strings.Contains(diff, embedSecret) {
		t.Errorf("diff_remote holds the target's text: %s", diff)
	}
	if out := e.syncOp(t, docID, "sync", "push"); out["written"] != true || out["state"] != syncStateInSync {
		t.Fatalf("push = %v", out)
	}
	wantLiteralEmbed(t, "the file", remoteFile(t, e.f, "docs", "docs/guide.md"))
}

func TestDocumentSyncGit_AFolderNeverExpandsAnEmbed(t *testing.T) {
	for _, direction := range []string{"push", "both"} {
		t.Run(direction, func(t *testing.T) {
			e := newGitSyncEnv(t)
			embedTarget(t, e.d, e.ctx)
			file := "# A\n\n## Part\n\nalpha\n\n" + embedLine + "\n"
			remoteCommit(t, e.f, "docs", map[string]string{"book/a.md": file})
			e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/book","source":"repo","remote_ref":"docs:book","direction":"both"}`)
			// The pull makes the document; the sync under test follows a remote edit
			// it then holds.
			e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/book","direction":"pull"}`)
			head := e.docsHead(t)
			out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","under_path":"/kb/book","direction":%q}`, direction))
			if e.docsHead(t) != head {
				t.Errorf("a folder sync with no edit made a commit: %v", out)
			}
			// A document made here, holding an embed, is written as a new file.
			e.do(t, e.ctx, fmt.Sprintf(`{"op":"import_md","scope":"user","path":"/kb/book/b","markdown":"# B\n\n## Part\n\n%s\n"}`, embedLine))
			e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","under_path":"/kb/book","direction":%q}`, direction))
			wantLiteralEmbed(t, "a.md", remoteFile(t, e.f, "docs", "book/a.md"))
			wantLiteralEmbed(t, "b.md", remoteFile(t, e.f, "docs", "book/b.md"))
		})
	}
}

// resolve_conflict writes this side's part to the file as it is stored.
func TestDocumentSyncGit_ResolvingAConflictWritesTheEmbedLine(t *testing.T) {
	e := newGitSyncEnv(t)
	embedTarget(t, e.d, e.ctx)
	docID := e.bindBoth(t, syncConflictHold)
	e.setBody(t, docID, "Usage", "here "+embedLine)
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": strings.Replace(gitSyncGuide, "run it", "run it there", 1)})
	e.sync(t, docID, "")
	recs := e.conflicts(t, docID, "open")
	if len(recs) != 1 {
		t.Fatalf("open conflicts = %v, want one", recs)
	}
	rec := recs[0].(map[string]any)
	wantLiteralEmbed(t, "the record's local text", asStr(rec["local"].(map[string]any)["body"]))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"local"}`, docID, rec["id"]))
	wantLiteralEmbed(t, "the file", remoteFile(t, e.f, "docs", "docs/guide.md"))
}

// The binding's subject may not read the embedded document; the one who runs
// the sync may. Whose rights apply no longer matters: nothing is read.
func TestDocumentSyncGit_ASyncByAReaderWithMoreRightsSendsNoEmbeddedText(t *testing.T) {
	e := newGitSyncEnv(t)
	embedTarget(t, e.d, e.ctx)
	allow := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "browse", "sync"}, Resources: []string{"document:user", "document:user:/**"}}
	git := authz.Rule{Effect: authz.Allow, Actions: []string{"fetch", "push"}, Resources: []string{"git:*"}}
	member := func() *authz.Effective {
		eff := aclSet(t, allow, git, denyRule("read", "document:user:/kb/secret_plan"))
		eff.Subject.Class = "member"
		return eff
	}
	memberCtx := userDocCtx(e.ctx, member())
	if _, res := docExec(t, e.d, memberCtx, `{"op":"export_md","scope":"user","path":"/kb/secret_plan"}`); !res.IsError {
		t.Fatal("the member may read the secret: the test proves nothing")
	}
	docID := asStr(e.do(t, memberCtx, fmt.Sprintf(`{"op":"import_md","scope":"user","path":"/kb/mine","markdown":"# Mine\n\n## Part\n\n%s\n"}`, embedLine))["document_id"])
	e.do(t, memberCtx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:mine.md","direction":"push"}`, docID))

	e.d.SubjectACL = func(context.Context, authz.Subject) (*authz.Effective, error) { return member(), nil }
	operator := aclSet(t, allow, git)
	operator.Subject.ID = "op1"
	opCtx := userDocCtx(e.ctx, operator)
	if out := e.do(t, opCtx, fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q,"include_metadata":false}`, docID)); !strings.Contains(asStr(out["markdown"]), embedSecret) {
		t.Fatal("the operator's own export does not hold the secret: the test proves nothing")
	}
	if out := e.do(t, opCtx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); out["written"] != true {
		t.Fatalf("the operator's sync = %v", out)
	}
	wantLiteralEmbed(t, "the file", remoteFile(t, e.f, "docs", "mine.md"))
}

// asSyncedExpanded leaves the binding as a release that expanded embeds left
// it: Usage holds the embed here, and the file and the base its target's text.
func (e *gitSyncEnv) asSyncedExpanded(t *testing.T, docID string) {
	t.Helper()
	e.setBody(t, docID, "Usage", "see "+embedLine)
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": strings.Replace(gitSyncGuide, "run it", "see "+embedSecret, 1)})
	key, _, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	base, err := e.d.loadSyncBase(e.ctx, key, docID)
	if err != nil || len(base) != 2 {
		t.Fatalf("base = %v %v", base, err)
	}
	base[1].body = "see " + embedSecret
	if err := e.d.saveSyncBase(e.ctx, key, docID, base); err != nil {
		t.Fatal(err)
	}
}

// A binding synced by a release that expanded embeds: the document's embed is
// never overwritten by the copy in the file. A sync that writes the file puts
// the embed line back there, as one outgoing part and no conflict.
func TestDocumentSyncGit_ABindingSyncedWithExpandedEmbedsGetsItsLineBack(t *testing.T) {
	for _, direction := range []string{"pull", "push", "both"} {
		t.Run(direction, func(t *testing.T) {
			e := newGitSyncEnv(t)
			embedTarget(t, e.d, e.ctx)
			docID := e.bindBoth(t, "")
			e.asSyncedExpanded(t, docID)

			out := e.syncOp(t, docID, "sync", direction)
			if len(out["conflicts"].([]any)) != 0 || out["updated"] != float64(0) || out["created"] != float64(0) {
				t.Errorf("first sync = %v, want no conflict and nothing pulled", out)
			}
			wantLiteralEmbed(t, "the document", storedBodies(t, e.d, e.ctx, docID))
			file := remoteFile(t, e.f, "docs", "docs/guide.md")
			if direction == "pull" {
				if out["state"] != syncStateLocalAhead || !strings.Contains(file, embedSecret) {
					t.Errorf("a pull = %v, file %q; want local_ahead and the file untouched", out, file)
				}
				return
			}
			if out["state"] != syncStateInSync || out["outgoing"] != float64(1) {
				t.Errorf("first sync = %v, want one outgoing part and in_sync", out)
			}
			if want := strings.TrimSpace(strings.Replace(gitSyncGuide, "run it", "see "+embedLine, 1)); file != want {
				t.Errorf("the file is %q, want %q", file, want)
			}
			if again := e.syncOp(t, docID, "sync", direction); again["written"] != false || again["state"] != syncStateInSync {
				t.Errorf("second sync = %v", again)
			}
		})
	}
}

// The same binding whose copied text was also edited in the file: a recorded
// conflict, never a silent overwrite of either side.
func TestDocumentSyncGit_AnEditToAnExpandedCopyIsARecordedConflict(t *testing.T) {
	e := newGitSyncEnv(t)
	embedTarget(t, e.d, e.ctx)
	docID := e.bindBoth(t, "")
	e.asSyncedExpanded(t, docID)
	remoteCommit(t, e.f, "docs", map[string]string{"docs/guide.md": strings.Replace(gitSyncGuide, "run it", "see the copy, edited there", 1)})
	if out := e.sync(t, docID, ""); len(out["conflicts"].([]any)) != 1 {
		t.Errorf("sync = %v, want one conflict", out)
	}
	recs := e.conflicts(t, docID, "open")
	if len(recs) != 1 || !strings.Contains(fmt.Sprint(recs[0]), "the copy, edited there") {
		t.Errorf("records = %v, want the file's version kept", recs)
	}
	wantLiteralEmbed(t, "the document", storedBodies(t, e.d, e.ctx, docID))
}

// Many expanded embeds at once are over the mass-change guard: nothing is
// written until the caller allows it, and then every line comes back.
func TestDocumentSyncGit_ManyExpandedEmbedsWaitForTheMassChangeGuard(t *testing.T) {
	e := newGitSyncEnv(t)
	embedTarget(t, e.d, e.ctx)
	var here, there strings.Builder
	here.WriteString("# Index\n")
	there.WriteString("# Index\n")
	for i := range 5 {
		fmt.Fprintf(&here, "\n## P%d\n\n%s\n", i, embedLine)
		fmt.Fprintf(&there, "\n## P%d\n\n%s\n", i, embedSecret)
	}
	docID := asStr(e.do(t, e.ctx, fmt.Sprintf(`{"op":"import_md","scope":"user","path":"/kb/index","markdown":%q}`, here.String()))["document_id"])
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:index.md","direction":"both"}`, docID))
	e.sync(t, docID, "")
	remoteCommit(t, e.f, "docs", map[string]string{"index.md": there.String()})
	key, _, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	base, err := e.d.loadSyncBase(e.ctx, key, docID)
	if err != nil {
		t.Fatal(err)
	}
	for i := range base {
		base[i].body = embedSecret
	}
	if err := e.d.saveSyncBase(e.ctx, key, docID, base); err != nil {
		t.Fatal(err)
	}
	head := e.docsHead(t)
	if _, res := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); !res.IsError || !strings.Contains(res.Text, "mass_change") {
		t.Fatalf("sync = %s, want mass_change", res.Text)
	}
	if e.docsHead(t) != head {
		t.Fatal("a refused sync wrote the file")
	}
	if out := e.sync(t, docID, `,"allow_mass_change":true`); out["state"] != syncStateInSync || len(out["conflicts"].([]any)) != 0 {
		t.Errorf("allowed sync = %v", out)
	}
	if got := remoteFile(t, e.f, "docs", "index.md"); got != strings.TrimSpace(here.String()) {
		t.Errorf("the file is %q, want every embed line back", got)
	}
}

// The pusher hashes the text a sync records, so a document with an embed is
// not synced again for its own sync.
func TestDocumentSyncPush_ThePushersHashIsTheSyncsForADocumentWithAnEmbed(t *testing.T) {
	e, p := newSyncPushEnv(t)
	embedTarget(t, e.d, e.ctx)
	docID := e.bindPushed(t, "embeds", "push", true)
	e.setBody(t, docID, "Two", embedLine)
	p.RunOnce(context.Background())
	wantLiteralEmbed(t, "the file", remoteFile(t, e.f, "docs", "notes/embeds.md"))
	key, mscope, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	h, ok := p.localHash(context.Background(), "tnt", key, mscope, docID)
	if want := asStr(e.binding(t, docID)["local_hash"]); !ok || h != want {
		t.Errorf("the pusher's hash = %s (%v), the sync's %s", h, ok, want)
	}
}

func TestDocumentSyncSkybits_AnEmbedCrossesAsItsLineBothWays(t *testing.T) {
	// In code an embed line is served unescaped, so it is an embed here too.
	e := newSkybitsEnv(t, sbIntro, sbUsage, "<h1>Code</h1>\n<p><code>"+embedLine+"</code></p>", "<h1>More</h1>\n<p>see "+embedLine+" end</p>")
	embedTarget(t, e.d, e.ctx)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "both", "local")
	before := e.f.html()
	if out := e.sync(t, docID, "both"); out["state"] != syncStateInSync || len(out["conflicts"].([]any)) != 0 {
		t.Errorf("first sync = %v", out)
	}
	if got := e.f.html(); got != before {
		t.Errorf("the doc is %q, want it as its writer left it", got)
	}
	wantLiteralEmbed(t, "the document", storedBodies(t, e.d, e.ctx, docID))

	// An edit there beside the embed leaves the document's line an embed.
	e.f.edit(t, "end", "edited there")
	e.sync(t, docID, "both")
	if got := storedBodies(t, e.d, e.ctx, docID); !strings.Contains(got, "see "+embedLine+" edited there") {
		t.Errorf("the document = %q, want the edit and the embed line", got)
	}
	// An embed made here goes out as its line, and does not come back changed.
	e.setBody(t, docID, "Usage", "from here "+embedLine)
	if out := e.sync(t, docID, "both"); out["state"] != syncStateInSync || out["outgoing"] != float64(1) {
		t.Errorf("sync of an embed made here = %v", out)
	}
	if got := e.f.html(); strings.Contains(got, embedSecret) || !strings.Contains(got, "from here "+embedLine) {
		t.Errorf("the doc is %q", got)
	}
	edits := e.f.toolCalls(skybitsToolEdit)
	for _, dir := range []string{"pull", "push", "both"} {
		if out := e.sync(t, docID, dir); out["written"] != false || out["state"] != syncStateInSync {
			t.Errorf("%s with no edit = %v", dir, out)
		}
	}
	if e.f.toolCalls(skybitsToolEdit) != edits {
		t.Error("a sync with no edit wrote the doc")
	}
}

func TestDocumentSyncGDocs_AnEmbedCrossesAsItsLineBothWays(t *testing.T) {
	e := newGDocsEnv(t)
	embedTarget(t, e.d, e.ctx)
	e.g.Heading(1, "More")
	e.g.Text("see " + embedLine + " end")
	e.g.Heading(1, "Code")
	e.g.Para(gdocstest.Run{Text: "x "}, gdocstest.Run{Text: "y"})
	e.g.Code(embedLine)
	docID := e.bind(t, e.ctx, "both", "local")
	before := e.paraText()
	if out := e.sync(t, docID, "both"); out["state"] != syncStateInSync || len(out["conflicts"].([]any)) != 0 {
		t.Errorf("first sync = %v", out)
	}
	if got := e.paraText(); got != before {
		t.Errorf("the doc is %q, want it as its writer left it", got)
	}
	wantLiteralEmbed(t, "the document", storedBodies(t, e.d, e.ctx, docID))

	if !e.g.ReplaceText("end", "edited there") {
		t.Fatal("no text to edit")
	}
	e.sync(t, docID, "both")
	if got := storedBodies(t, e.d, e.ctx, docID); !strings.Contains(got, "see "+embedLine+" edited there") {
		t.Errorf("the document = %q, want the edit and the embed line", got)
	}
	e.setBody(t, docID, "Usage", "from here "+embedLine)
	if out := e.sync(t, docID, "both"); out["state"] != syncStateInSync || out["outgoing"] != float64(1) {
		t.Errorf("sync of an embed made here = %v", out)
	}
	if got := e.paraText(); strings.Contains(got, embedSecret) || !strings.Contains(got, "from here "+embedLine) {
		t.Errorf("the doc is %q", got)
	}
	writes := e.f.toolCalls(gdocsToolUpdate)
	for _, dir := range []string{"pull", "push", "both"} {
		if out := e.sync(t, docID, dir); out["written"] != false || out["state"] != syncStateInSync {
			t.Errorf("%s with no edit = %v", dir, out)
		}
	}
	if e.f.toolCalls(gdocsToolUpdate) != writes {
		t.Error("a sync with no edit wrote the doc")
	}
}

// A base stored when an embed line was still escaped there: an edit to the
// part on one side is that side's edit, not a conflict.
func TestDocumentSyncSkybits_ABaseHoldingAnEscapedEmbedIsNoConflict(t *testing.T) {
	e := newSkybitsEnv(t, "<h1>More</h1>\n<p>see "+embedLine+" end</p>")
	embedTarget(t, e.d, e.ctx)
	docID := e.bind(t, e.ctx, "Guide", "/kb/guide", "both", "local")
	e.sync(t, docID, "both")
	key, _, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	base, err := e.d.loadSyncBase(e.ctx, key, docID)
	if err != nil || len(base) != 1 {
		t.Fatalf("base = %v %v", base, err)
	}
	base[0].body = `see !\[\[/kb/secret_plan\]\] end`
	if err := e.d.saveSyncBase(e.ctx, key, docID, base); err != nil {
		t.Fatal(err)
	}
	e.setBody(t, docID, "More", "see "+embedLine+" edited here")
	if out := e.sync(t, docID, "both"); out["state"] != syncStateInSync || len(out["conflicts"].([]any)) != 0 || out["outgoing"] != float64(1) {
		t.Errorf("sync = %v, want one outgoing part and no conflict", out)
	}
	if got := e.f.html(); !strings.Contains(got, "see "+embedLine+" edited here") {
		t.Errorf("the doc is %q", got)
	}
}

// A peer binding carries bodies as they are stored.
func TestDocumentSync_APeerGetsTheEmbedLine(t *testing.T) {
	peer := newStatefulPeer()
	srv := httptest.NewServer(peer.handler())
	t.Cleanup(srv.Close)
	d, ctx, _ := documentFixture(t)
	d.Cfg = &config.Config{DocumentSources: map[string]config.DocumentSource{"peerA": {Config: config.DocumentSourceConfig{BaseURL: srv.URL}}}}
	embedTarget(t, d, ctx)
	docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")
	body, _ := json.Marshal(map[string]any{"op": "upsert_chunk", "scope": "user", "document_id": docID, "natural_key": "nk1", "title": "Alpha", "type": "note", "body": embedLine})
	syncDo(t, d, ctx, string(body))
	syncDo(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/remote"}`, docID))
	syncDo(t, d, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
	if got := peer.keyedBodies()["nk1"]; got != embedLine {
		t.Errorf("the peer holds %q, want %q", got, embedLine)
	}
	syncDo(t, d, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	wantLiteralEmbed(t, "the document after a pull", storedBodies(t, d, ctx, docID))
}
