package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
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
			// The pull makes the document, holding the embed the file has.
			e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/book","direction":"pull"}`)
			head := e.docsHead(t)
			out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","under_path":"/kb/book","direction":%q}`, direction))
			if e.docsHead(t) != head {
				t.Errorf("a folder sync with no edit made a commit: %v", out)
			}
			if direction == "both" {
				// The sync that takes an edit there is the one that wrote the text out.
				remoteCommit(t, e.f, "docs", map[string]string{"book/a.md": file + "\n## Added\n\n" + embedLine + "\n"})
				head = e.docsHead(t)
				e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/book"}`)
				if e.docsHead(t) != head {
					t.Error("a folder sync that only took an edit made a commit")
				}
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

// The pusher hashes the text a sync writes, so an edit to the document an
// embed names is no change of the document holding it.
func TestDocumentSyncPush_AnEditToAnEmbedsTargetIsNoChange(t *testing.T) {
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
	target := asStr(e.do(t, e.ctx, `{"op":"get_document","scope":"user","path":"/kb/secret_plan"}`)["document_id"])
	e.setBody(t, target, "Secret", "another text")
	if got := e.exportClean(t, docID); !strings.Contains(got, "another text") {
		t.Fatalf("export_md = %q, want the target's new text: the test proves nothing", got)
	}
	h, ok := p.localHash(context.Background(), "tnt", key, mscope, docID)
	if want := asStr(e.binding(t, docID)["local_hash"]); !ok || h != want {
		t.Errorf("the pusher's hash = %s (%v), the sync's %s", h, ok, want)
	}
}

// oddEmbeds are embed lines whose target reads as other Markdown.
var oddEmbeds = []string{"![[/kb/Q&A]]", "![[/kb/_drafts/x_]]", "![[a*b* c]]", "![[/kb/a]](x)", "![[A &amp; <b> ~~c~~]]"}

// embedLines is a Markdown body holding embedLine and every odd one.
func embedLines(tail string) string {
	return "see " + embedLine + " and " + strings.Join(oddEmbeds, " and ") + " " + tail
}

// richDoc is a bound Skybits or Google doc as the tests below use it.
type richDoc struct {
	d       *Document
	ctx     context.Context
	docID   string
	setBody func(title, body string)
	sync    func(direction string) map[string]any
	do      func(raw string) map[string]any
	text    func() string // the remote's text
	edit    func(from, to string)
	writes  func() int
	// table adds a table with one cell of text after the Usage section's text
	// (a paragraph ending in "tail"), as another writer would.
	table func(cell string)
	// link adds a paragraph after it holding one link, as another writer would.
	link func(url string)
}

func onRichDocs(t *testing.T, rule string, run func(t *testing.T, r richDoc)) {
	t.Run("skybits", func(t *testing.T) {
		e := newSkybitsEnv(t, sbIntro, sbUsage)
		embedTarget(t, e.d, e.ctx)
		id := e.bind(t, e.ctx, "Guide", "/kb/guide", "both", rule)
		e.sync(t, id, "both")
		run(t, richDoc{d: e.d, ctx: e.ctx, docID: id,
			setBody: func(title, body string) { t.Helper(); e.setBody(t, id, title, body) },
			sync:    func(dir string) map[string]any { t.Helper(); return e.sync(t, id, dir) },
			do:      func(raw string) map[string]any { t.Helper(); return syncDo(t, e.d, e.ctx, raw) },
			text:    func() string { return html.UnescapeString(e.f.html()) },
			edit:    func(from, to string) { t.Helper(); e.f.edit(t, from, to) },
			writes:  func() int { return e.f.toolCalls(skybitsToolEdit) },
			table: func(cell string) {
				t.Helper()
				e.f.edit(t, "tail</p>", "tail</p>\n<table>\n<tbody>\n<tr><th><p>h</p></th></tr>\n<tr><td><p>"+cell+"</p></td></tr>\n</tbody>\n</table>")
			},
			link: func(url string) {
				t.Helper()
				e.f.edit(t, "tail</p>", "tail</p>\n<p><a href=\""+url+"\">t</a></p>")
			}})
	})
	t.Run("gdocs", func(t *testing.T) {
		e := newGDocsEnv(t)
		embedTarget(t, e.d, e.ctx)
		id := e.bind(t, e.ctx, "both", rule)
		e.sync(t, id, "both")
		run(t, richDoc{d: e.d, ctx: e.ctx, docID: id,
			setBody: func(title, body string) { t.Helper(); e.setBody(t, id, title, body) },
			sync:    func(dir string) map[string]any { t.Helper(); return e.sync(t, id, dir) },
			do:      func(raw string) map[string]any { t.Helper(); return syncDo(t, e.d, e.ctx, raw) },
			text:    e.paraText,
			edit: func(from, to string) {
				t.Helper()
				if !e.g.ReplaceText(from, to) {
					t.Fatalf("no %q to edit", from)
				}
			},
			writes: func() int { return e.f.toolCalls(gdocsToolUpdate) },
			// Usage is the doc's last section.
			table: func(cell string) { e.g.Table([][]string{{"h"}, {cell}}) },
			link:  func(url string) { e.g.Para(gdocstest.Run{Text: "t", Style: gdocstest.Style{Link: url}}) }})
	})
}

func (r richDoc) quiet(t *testing.T) {
	t.Helper()
	n := r.writes()
	for _, dir := range []string{"pull", "push", "both"} {
		if out := r.sync(dir); out["written"] != false || out["state"] != syncStateInSync {
			t.Errorf("%s with no edit = %v", dir, out)
		}
	}
	if r.writes() != n {
		t.Error("a sync with no edit wrote the doc")
	}
}

// An embed made here goes out as its line whatever its target holds, and an
// edit there beside it leaves the document's line an embed.
func TestDocumentSyncRichDocs_AnEmbedSurvivesARemoteEditBesideIt(t *testing.T) {
	onRichDocs(t, "local", func(t *testing.T, r richDoc) {
		r.setBody("Usage", embedLines("tail"))
		if out := r.sync("both"); out["state"] != syncStateInSync || out["outgoing"] != float64(1) {
			t.Errorf("sync of embeds made here = %v", out)
		}
		if got := r.text(); !strings.Contains(got, embedLines("tail")) || strings.Contains(got, embedSecret) {
			t.Errorf("the doc is %q, want %q in it", got, embedLines("tail"))
		}
		r.quiet(t)
		for _, dir := range []string{"pull", "both"} {
			r.edit("tail", "tail edited by "+dir)
			if out := r.sync(dir); out["state"] != syncStateInSync || out["updated"] != float64(1) {
				t.Errorf("%s of an edit there = %v", dir, out)
			}
			r.quiet(t)
		}
		if got := storedBodies(t, r.d, r.ctx, r.docID); !strings.Contains(got, embedLines("tail edited by both edited by pull")) {
			t.Errorf("the document = %q, want the edits and every embed line", got)
		}
	})
}

// An embed line typed there as text is text here. (Inside code it comes in as
// written, and is an embed: code cannot be escaped.)
func TestDocumentSyncRichDocs_AnEmbedTypedThereIsText(t *testing.T) {
	onRichDocs(t, "local", func(t *testing.T, r richDoc) {
		r.setBody("Usage", "see ![[/kb/other]] tail")
		r.sync("both")
		r.edit("tail", embedLine)
		if out := r.sync("both"); out["state"] != syncStateInSync || len(out["conflicts"].([]any)) != 0 {
			t.Errorf("sync = %v", out)
		}
		got := storedBodies(t, r.d, r.ctx, r.docID)
		if strings.Contains(got, embedLine) || !strings.Contains(got, `see ![[/kb/other]] !\[\[/kb/secret`) {
			t.Errorf("the document = %q, want the typed line as text beside the embed", got)
		}
		if out := r.do(fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q,"include_metadata":false}`, r.docID)); strings.Contains(asStr(out["markdown"]), embedSecret) {
			t.Errorf("export_md expands a line typed there: %v", out)
		}
		if !strings.Contains(r.text(), embedLine) {
			t.Errorf("the doc is %q, want the typed line left as it is", r.text())
		}
		r.quiet(t)
	})
}

// A conflict that takes the remote's part keeps the document's embeds, when
// the rule decides and when a person does; the record shows them as written.
func TestDocumentSyncRichDocs_TakingTheRemotesPartKeepsTheEmbeds(t *testing.T) {
	for _, rule := range []string{syncConflictRemote, syncConflictHold} {
		t.Run(rule, func(t *testing.T) {
			onRichDocs(t, rule, func(t *testing.T, r richDoc) {
				r.setBody("Usage", embedLines("tail"))
				r.sync("both")
				r.setBody("Usage", embedLines("changed here"))
				r.edit("tail", "changed there")
				if out := r.sync("both"); len(out["conflicts"].([]any)) != 1 {
					t.Fatalf("sync = %v, want one conflict", out)
				}
				recs := r.do(fmt.Sprintf(`{"op":"list_conflicts","scope":"user","id":%q}`, r.docID))["conflicts"].([]any)
				if len(recs) != 1 {
					t.Fatalf("records = %v", recs)
				}
				rec := recs[0].(map[string]any)
				for side, want := range map[string]string{"base": "tail", "local": "changed here", "remote": "changed there"} {
					if got := asStr(rec[side].(map[string]any)["body"]); got != embedLines(want) {
						t.Errorf("the record's %s = %q, want %q", side, got, embedLines(want))
					}
				}
				if rule == syncConflictHold {
					r.do(fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"remote"}`, r.docID, rec["id"]))
				}
				if got := storedBodies(t, r.d, r.ctx, r.docID); !strings.Contains(got, embedLines("changed there")) {
					t.Errorf("the document = %q, want %q", got, embedLines("changed there"))
				}
				r.sync("both")
				r.quiet(t)
			})
		})
	}
}

// The opening text is a part like any other.
func TestDocumentSyncRichDocs_AnEmbedInTheOpeningTextSurvives(t *testing.T) {
	onRichDocs(t, "local", func(t *testing.T, r richDoc) {
		root := r.do(fmt.Sprintf(`{"op":"get_document","scope":"user","document_id":%q}`, r.docID))["root_chunk_id"]
		c := r.do(fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, root))
		r.do(fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%v,"body":%q}`, root, c["revision"], embedLines("opening")))
		if out := r.sync("both"); out["state"] != syncStateInSync {
			t.Errorf("sync = %v", out)
		}
		r.edit("opening", "edited there")
		r.sync("both")
		if got := storedBodies(t, r.d, r.ctx, r.docID); !strings.Contains(got, embedLines("edited there")) {
			t.Errorf("the document = %q, want %q", got, embedLines("edited there"))
		}
		r.quiet(t)
	})
}

// A part that shows an embed's syntax as text, or in code, keeps it so, and an
// embed line the remote puts in another part than the one that holds it here
// comes in as text.
func TestDocumentSyncRichDocs_TextShowingAnEmbedStaysText(t *testing.T) {
	onRichDocs(t, "local", func(t *testing.T, r richDoc) {
		const usage = "embed ![[/kb/other]] shown !\\[\\[/kb/other\\]\\] code `![[/kb/other]]` "
		r.setBody("Usage", usage+"tail")
		r.setBody("Intro", "syntax !\\[\\[/kb/other\\]\\] opening")
		r.sync("both")
		r.quiet(t)
		r.edit("tail", "edited there")
		r.edit("opening", "and ![[/kb/other]] typed")
		if out := r.sync("both"); out["state"] != syncStateInSync || out["updated"] != float64(2) {
			t.Errorf("sync = %v", out)
		}
		got := storedBodies(t, r.d, r.ctx, r.docID)
		for _, want := range []string{usage + "edited there", "syntax !\\[\\[/kb/other\\]\\] and !\\[\\[/kb/other\\]\\] typed"} {
			if !strings.Contains(got, want) {
				t.Errorf("the document = %q, want %q in it", got, want)
			}
		}
		r.quiet(t)
	})
}

// A table in the section (which a sync cannot write to a Google Doc) does not
// cost the part its embeds, and the sides still compare as equal.
func TestDocumentSyncRichDocs_AnEmbedSurvivesATableInItsSection(t *testing.T) {
	onRichDocs(t, "local", func(t *testing.T, r richDoc) {
		r.setBody("Usage", "see ![[/kb/other]] tail")
		r.sync("both")
		r.table("cell ![[/kb/typed]]")
		for _, tail := range []string{"tail", "edited there"} {
			if tail != "tail" {
				r.edit("tail", tail)
			}
			if out := r.sync("both"); out["state"] != syncStateInSync || out["updated"] != float64(1) {
				t.Errorf("sync = %v", out)
			}
			got := storedBodies(t, r.d, r.ctx, r.docID)
			if !strings.Contains(got, "see ![[/kb/other]] "+tail) || !strings.Contains(got, "| cell !\\[\\[/kb/typed\\]\\] |") {
				t.Errorf("the document = %q, want its embed, and the cell's as text", got)
			}
			r.quiet(t)
		}
	})
}

// An embed in the URL of a link made there is no embed here: a reader of this
// document gets no other document's text through it.
func TestDocumentSyncRichDocs_AnEmbedInALinksURLIsNoEmbed(t *testing.T) {
	onRichDocs(t, "local", func(t *testing.T, r richDoc) {
		r.setBody("Usage", "see ![[/kb/other]] tail")
		r.sync("both")
		r.link("https://example.com/" + embedLine)
		if out := r.sync("both"); out["state"] != syncStateInSync || out["updated"] != float64(1) {
			t.Errorf("sync = %v", out)
		}
		const want = "see ![[/kb/other]] tail\n\n[t](https://example.com/!%5B%5B/kb/secret_plan%5D%5D)"
		if got := storedBodies(t, r.d, r.ctx, r.docID); !strings.Contains(got, want) {
			t.Errorf("the document = %q, want %q in it", got, want)
		}
		if out := r.do(fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q,"include_metadata":false}`, r.docID)); strings.Contains(asStr(out["markdown"]), embedSecret) {
			t.Errorf("export_md expands an embed in a link's URL: %v", out)
		}
		r.quiet(t)
	})
}

// The first sync after a release that wrote the target's text there.
func TestDocumentSyncRichDocs_ABindingSyncedWithExpandedEmbedsGetsItsLineBack(t *testing.T) {
	for _, direction := range []string{"pull", "push", "both"} {
		t.Run(direction, func(t *testing.T) {
			onRichDocs(t, "local", func(t *testing.T, r richDoc) {
				// As a release that expanded embeds left it: the copy there and in the base.
				r.setBody("Usage", "see "+embedSecret)
				r.sync("both")
				key, _, err := r.d.resolveScope(r.ctx, "user")
				if err != nil {
					t.Fatal(err)
				}
				base, err := r.d.loadSyncBase(r.ctx, key, r.docID)
				if err != nil || !strings.Contains(fmt.Sprint(base), embedSecret) {
					t.Fatalf("base = %v %v, want the copy", base, err)
				}
				r.setBody("Usage", "see "+embedLine)
				out := r.sync(direction)
				if len(out["conflicts"].([]any)) != 0 || out["updated"] != float64(0) {
					t.Errorf("sync = %v, want no conflict and nothing pulled", out)
				}
				wantLiteralEmbed(t, "the document", storedBodies(t, r.d, r.ctx, r.docID))
				if direction == "pull" {
					if out["state"] != syncStateLocalAhead || !strings.Contains(r.text(), embedSecret) {
						t.Errorf("a pull = %v, the doc %q; want local_ahead and the doc untouched", out, r.text())
					}
					return
				}
				if out["state"] != syncStateInSync || out["outgoing"] != float64(1) {
					t.Errorf("sync = %v, want one outgoing part and in_sync", out)
				}
				if got := r.text(); strings.Contains(got, embedSecret) || !strings.Contains(got, "see "+embedLine) {
					t.Errorf("the doc is %q, want the embed line back", got)
				}
			})
		})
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
