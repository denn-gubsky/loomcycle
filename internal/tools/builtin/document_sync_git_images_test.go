package builtin

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IC Amendment 1: a git binding with images:omit writes an image part as a
// link to its chunk, so the image's bytes never reach the file.

var (
	gitImgA = []byte("\x89PNG\r\n\x1a\nfirst drawing")
	gitImgB = []byte("\x89PNG\r\n\x1a\nsecond drawing")
	gitImgC = []byte("\x89PNG\r\n\x1a\ndrawn in git")
)

// imageDoc makes a document at path with an Intro part and an image part
// "Figure" (caption "a chart", asset gitImgA), and answers the document's and
// the image chunk's ids.
func (e *gitSyncEnv) imageDoc(t *testing.T, title, path string) (docID, imgID string) {
	t.Helper()
	docID = syncNewDoc(t, e.d, e.ctx, title, path)
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"Intro","body":"hello"}`, docID))
	img := e.do(t, e.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"Figure","body":"a chart"}`, docID))
	imgID = asStr(img["id"])
	e.setImage(t, imgID, gitImgA)
	return docID, imgID
}

// setImage redraws the image: a new asset, nothing else.
func (e *gitSyncEnv) setImage(t *testing.T, imgID string, data []byte) {
	t.Helper()
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_asset","scope":"user","id":%q,"media_type":"image/png","data":%q}`, imgID, base64.StdEncoding.EncodeToString(data)))
}

func (e *gitSyncEnv) asset(t *testing.T, imgID string) []byte {
	t.Helper()
	_, data, ok, err := e.d.ReadAsset(e.ctx, "user", imgID)
	if err != nil || !ok {
		t.Fatalf("ReadAsset %s: ok=%v err=%v", imgID, ok, err)
	}
	return data
}

func (e *gitSyncEnv) syncOp(t *testing.T, docID, op, direction string) map[string]any {
	t.Helper()
	return e.do(t, e.ctx, fmt.Sprintf(`{"op":%q,"scope":"user","id":%q,"direction":%q}`, op, docID, direction))
}

func (e *gitSyncEnv) binding(t *testing.T, docID string) map[string]any {
	t.Helper()
	return e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID))
}

func dataURI(data []byte) string {
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(data)
}

// Under omit the file holds the link, and redrawing the image alone changes
// nothing: no outgoing part, no commit, the binding stays in_sync, and the
// hash the auto-push compares does not move.
func TestDocumentSyncGitImages_RedrawUnderOmitMakesNoCommitAndStaysInSync(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"push","images":"omit"}`, docID))
	if out := e.syncOp(t, docID, "sync", "push"); out["state"] != syncStateInSync || asStr(out["commit"]) == "" {
		t.Fatalf("first push = %v", out)
	}
	file := remoteFile(t, e.f, "docs", "docs/pic.md")
	if !strings.Contains(file, "![a chart](loom-image:"+imgID+")") || strings.Contains(file, "data:") {
		t.Fatalf("the file under omit is %q", file)
	}
	before := e.binding(t, docID)
	if before["images"] != syncImagesOmit {
		t.Errorf("get_binding images = %v, want omit", before["images"])
	}
	key, _, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	pusher := NewDocumentSyncPusher(e.d, slog.Default())
	if h, ok := pusher.localHash(e.ctx, tools.RunIdentity(e.ctx).TenantID, key, store.MemoryScopeUser, docID); !ok || h != before["local_hash"] {
		t.Fatalf("the auto-push hash = %q, the binding's = %v", h, before["local_hash"])
	}
	commits := e.commits(t, "docs")

	e.setImage(t, imgID, gitImgB)

	if h, _ := pusher.localHash(e.ctx, tools.RunIdentity(e.ctx).TenantID, key, store.MemoryScopeUser, docID); h != before["local_hash"] {
		t.Errorf("a redraw moved the auto-push hash: %q, was %v", h, before["local_hash"])
	}
	// outgoing is omitempty: a report with no outgoing part carries no key.
	if diff := e.syncOp(t, docID, "diff_remote", "push"); diff["dry_run"] != true || diff["outgoing"] != nil {
		t.Errorf("diff_remote after a redraw = %v, want nothing outgoing", diff)
	}
	out := e.syncOp(t, docID, "sync", "push")
	if out["state"] != syncStateInSync || asStr(out["commit"]) != "" || out["written"] != false {
		t.Errorf("push after a redraw = %v, want in_sync and no commit", out)
	}
	if n := e.commits(t, "docs"); n != commits {
		t.Errorf("a redraw made %d commits", n-commits)
	}
	after := e.binding(t, docID)
	if after["state"] != syncStateInSync || after["local_hash"] != before["local_hash"] {
		t.Errorf("binding after a redraw = %v, was %v", after, before)
	}
	if !bytes.Equal(e.asset(t, imgID), gitImgB) {
		t.Error("the redrawn image is not the stored one")
	}
}

// A pull never takes the image away: an untouched link counts as unchanged, and
// a link deleted in git is a part removed there, which deletes nothing here.
func TestDocumentSyncGitImages_PullKeepsTheAssetOfAnUntouchedOrDeletedLink(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"both","images":"omit"}`, docID))
	e.syncOp(t, docID, "sync", "push")
	link := "![a chart](loom-image:" + imgID + ")"

	remoteCommit(t, e.f, "docs", map[string]string{"docs/pic.md": "# Guide\n\n## Intro\n\nhello from git\n\n## Figure\n\n" + link + "\n"})
	out := e.syncOp(t, docID, "sync", "pull")
	if out["updated"] != float64(1) || out["state"] != syncStateInSync {
		t.Fatalf("pull of an Intro edit = %v, want one part updated and in_sync", out)
	}
	if !bytes.Equal(e.asset(t, imgID), gitImgA) {
		t.Error("a pull of an untouched link changed the stored image")
	}
	if got := e.exportClean(t, docID); !strings.Contains(got, "hello from git") || !strings.Contains(got, "![a chart]("+dataURI(gitImgA)+")") {
		t.Errorf("after the pull the document exports as %q", got)
	}

	remoteCommit(t, e.f, "docs", map[string]string{"docs/pic.md": "# Guide\n\n## Intro\n\nhello from git\n"})
	out = e.syncOp(t, docID, "sync", "pull")
	if removed, _ := out["removed_on_remote"].([]any); len(removed) != 1 {
		t.Errorf("pull of a deleted link = %v, want the part reported removed on the remote", out)
	}
	if !bytes.Equal(e.asset(t, imgID), gitImgA) {
		t.Error("a pull of a deleted link removed the stored image")
	}
}

// A link replaced in git by a real image is pulled as the chunk's asset; the
// next pull takes nothing, and the next push writes the link back once, with
// no conflict. A link whose caption was edited in git sets only the caption.
func TestDocumentSyncGitImages_ImagePutInGitOverTheLinkIsPulledAsTheAsset(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"both","images":"omit"}`, docID))
	e.syncOp(t, docID, "sync", "push")

	remoteCommit(t, e.f, "docs", map[string]string{"docs/pic.md": "# Guide\n\n## Intro\n\nhello\n\n## Figure\n\n![a chart](" + dataURI(gitImgC) + ")\n"})
	out := e.syncOp(t, docID, "sync", "pull")
	if out["updated"] != float64(1) || len(out["conflicts"].([]any)) != 0 {
		t.Fatalf("pull of an image put in git = %v", out)
	}
	if !bytes.Equal(e.asset(t, imgID), gitImgC) {
		t.Fatalf("the image put in git was not pulled: %q", e.asset(t, imgID))
	}
	if out["state"] != syncStateLocalAhead {
		t.Errorf("state after the pull = %v, want local_ahead (the file still holds the bytes)", out["state"])
	}
	if again := e.syncOp(t, docID, "sync", "pull"); again["updated"] != float64(0) || again["written"] != false {
		t.Errorf("a second pull = %v, want nothing written", again)
	}
	commits := e.commits(t, "docs")
	push := e.syncOp(t, docID, "sync", "push")
	if push["state"] != syncStateInSync || asStr(push["commit"]) == "" || len(push["conflicts"].([]any)) != 0 {
		t.Fatalf("push after the pull = %v", push)
	}
	if n := e.commits(t, "docs"); n != commits+1 {
		t.Errorf("the push made %d commits, want one", n-commits)
	}
	if file := remoteFile(t, e.f, "docs", "docs/pic.md"); !strings.Contains(file, "![a chart](loom-image:"+imgID+")") || strings.Contains(file, "data:") {
		t.Errorf("the file after the push is %q", file)
	}

	remoteCommit(t, e.f, "docs", map[string]string{"docs/pic.md": "# Guide\n\n## Intro\n\nhello\n\n## Figure\n\n![a bar chart](loom-image:" + imgID + ")\n"})
	out = e.syncOp(t, docID, "sync", "pull")
	if out["updated"] != float64(1) || out["state"] != syncStateInSync {
		t.Fatalf("pull of a caption edit = %v", out)
	}
	if got := e.exportClean(t, docID); !strings.Contains(got, "![a bar chart]("+dataURI(gitImgC)+")") {
		t.Errorf("after the caption edit the document exports as %q", got)
	}
}

// Switching an existing binding changes only the render: the binding reads
// local_ahead, a pull takes nothing, and the next push rewrites the file once
// with no conflict. Switching back works the same way.
func TestDocumentSyncGitImages_SwitchingRewritesTheFileOnceWithoutConflict(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
	bind := func(images string) {
		e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"both","images":%q}`, docID, images))
	}
	bind(syncImagesInline)
	e.syncOp(t, docID, "sync", "push")
	if file := remoteFile(t, e.f, "docs", "docs/pic.md"); !strings.Contains(file, dataURI(gitImgA)) {
		t.Fatalf("the inline file is %q", file)
	}
	for _, step := range []struct{ images, want string }{
		{syncImagesOmit, "](loom-image:" + imgID + ")"},
		{syncImagesInline, "](" + dataURI(gitImgA) + ")"},
	} {
		bind(step.images)
		if b := e.binding(t, docID); b["state"] != syncStateLocalAhead || b["images"] != step.images {
			t.Fatalf("binding after switching to %s = %v, want local_ahead", step.images, b)
		}
		pull := e.syncOp(t, docID, "sync", "pull")
		if pull["updated"] != float64(0) || pull["created"] != float64(0) || len(pull["conflicts"].([]any)) != 0 || pull["state"] != syncStateLocalAhead {
			t.Fatalf("pull after switching to %s = %v, want nothing pulled, local_ahead", step.images, pull)
		}
		commits := e.commits(t, "docs")
		push := e.syncOp(t, docID, "sync", "push")
		if push["state"] != syncStateInSync || asStr(push["commit"]) == "" || len(push["conflicts"].([]any)) != 0 {
			t.Fatalf("push after switching to %s = %v", step.images, push)
		}
		if again := e.syncOp(t, docID, "sync", "push"); asStr(again["commit"]) != "" {
			t.Errorf("a second push after switching to %s committed again: %v", step.images, again)
		}
		if n := e.commits(t, "docs"); n != commits+1 {
			t.Errorf("switching to %s made %d commits, want one", step.images, n-commits)
		}
		if file := remoteFile(t, e.f, "docs", "docs/pic.md"); !strings.Contains(file, step.want) {
			t.Errorf("the file after switching to %s is %q", step.images, file)
		}
		if !bytes.Equal(e.asset(t, imgID), gitImgA) {
			t.Errorf("switching to %s changed the stored image", step.images)
		}
	}
}

// A folder's documents follow the folder's images setting, a document made
// later included; a change to the folder reaches them at its next sync.
func TestDocumentSyncGitImages_FolderDocumentsFollowTheFolder(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, imgID := e.imageDoc(t, "A", "/kb/handbook/a")
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook","direction":"push","images":"omit"}`)
	if f := e.do(t, e.ctx, `{"op":"get_binding","scope":"user","under_path":"/kb/handbook"}`); f["images"] != syncImagesOmit {
		t.Fatalf("folder binding = %v", f)
	}
	if out := e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`); asStr(out["commit"]) == "" {
		t.Fatalf("folder push = %v", out)
	}
	if file := remoteFile(t, e.f, "docs", "handbook/a.md"); !strings.Contains(file, "](loom-image:"+imgID+")") || strings.Contains(file, "data:") {
		t.Fatalf("a.md under a folder with omit is %q", file)
	}
	if b := e.binding(t, docID); b["images"] != syncImagesOmit {
		t.Errorf("a's binding = %v, want images omit from the folder", b)
	}

	// The document's own setting does not hold against the folder's.
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:handbook/a.md","direction":"push","images":"inline"}`, docID))
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook","direction":"push","images":"inline"}`)
	e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`)
	if file := remoteFile(t, e.f, "docs", "handbook/a.md"); !strings.Contains(file, dataURI(gitImgA)) {
		t.Errorf("a.md after the folder switched to inline is %q", file)
	}
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook","direction":"push","images":"omit"}`)
	e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`)
	if b := e.binding(t, docID); b["images"] != syncImagesOmit {
		t.Errorf("a's binding after the folder switched back = %v, want omit", b)
	}
	if file := remoteFile(t, e.f, "docs", "handbook/a.md"); !strings.Contains(file, "](loom-image:"+imgID+")") {
		t.Errorf("a.md after the folder switched back to omit is %q", file)
	}
}

// images is a git binding's setting: a peer, a Skybits and a Google Docs
// binding refuse it, and a git binding refuses any value but inline or omit.
func TestDocumentSyncGitImages_PeerSkybitsAndGoogleDocsBindingsRefuseTheSetting(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	d.Cfg = &config.Config{DocumentSources: map[string]config.DocumentSource{"peerA": {Config: config.DocumentSourceConfig{BaseURL: "https://peer"}}}}
	docID := syncNewDoc(t, d, ctx, "Local", "/kb/local")
	_, res := docExec(t, d, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"peerA","remote_ref":"/docs/remote","images":"omit"}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "git binding's setting") {
		t.Errorf("a peer binding with images = %s", res.Text)
	}

	sb := newSkybitsEnv(t, sbIntro)
	sbDoc := syncNewDoc(t, sb.d, sb.ctx, "Guide", "/kb/guide")
	_, res = docExec(t, sb.d, sb.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"sb","remote_ref":"abc","images":"inline"}`, sbDoc))
	if !res.IsError || !strings.Contains(res.Text, "git binding's setting") {
		t.Errorf("a Skybits binding with images = %s", res.Text)
	}

	gd := newGDocsEnv(t)
	gdDoc := syncNewDoc(t, gd.d, gd.ctx, "Guide", "/kb/guide")
	_, res = docExec(t, gd.d, gd.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"gd","remote_ref":%q,"images":"omit"}`, gdDoc, gdocsTestDoc))
	if !res.IsError || !strings.Contains(res.Text, "git binding's setting") {
		t.Errorf("a Google Docs binding with images = %s", res.Text)
	}

	e := newGitSyncEnv(t)
	gitDoc := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
	_, res = docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/g.md","images":"drop"}`, gitDoc))
	if !res.IsError || !strings.Contains(res.Text, "images must be") {
		t.Errorf("a git binding with images drop = %s", res.Text)
	}
}

// A binding that does not set images writes the file exactly as export_md
// writes the document, the image's bytes inline: today's render, byte for byte.
func TestDocumentSyncGitImages_DefaultRenderIsTodaysInlineExport(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, _ := e.imageDoc(t, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"push"}`, docID))
	if b := e.binding(t, docID); b["images"] != syncImagesInline {
		t.Errorf("get_binding images = %v, want inline", b["images"])
	}
	e.syncOp(t, docID, "sync", "push")
	file := remoteFile(t, e.f, "docs", "docs/pic.md")
	if want := e.exportClean(t, docID); strings.TrimRight(file, "\n") != strings.TrimRight(want, "\n") {
		t.Errorf("the default file differs from export_md:\nfile   %q\nexport %q", file, want)
	}
	if !strings.Contains(file, "![a chart]("+dataURI(gitImgA)+")") {
		t.Errorf("the default file does not carry the image inline: %q", file)
	}
}

// The images column arrives on a scope provisioned before it, on both SQL
// tiers; until then the auto-push's no-provision read finds the binding and
// reads it as inline.
func TestDocumentSyncGitImages_ColumnMigratesOnAnOldScopeOnBothTiers(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		e := newGitSyncEnvOn(t, d, ctx)
		docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
		e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"push","images":"omit"}`, docID))
		e.syncOp(t, docID, "sync", "push")
		if file := remoteFile(t, e.f, "docs", "docs/pic.md"); !strings.Contains(file, "](loom-image:"+imgID+")") {
			t.Fatalf("the file is %q", file)
		}
		key, _, err := e.d.resolveScope(e.ctx, "user")
		if err != nil {
			t.Fatal(err)
		}
		if !e.d.bindingImagesNoProvision(e.ctx, key, docID) {
			t.Error("the no-provision read does not see omit")
		}
		for _, table := range []string{"document_sync_bindings", "document_sync_folders"} {
			if err := e.d.exec(e.ctx, key, `ALTER TABLE `+table+` DROP COLUMN images`); err != nil {
				t.Fatalf("drop %s.images: %v", table, err)
			}
		}
		if e.d.bindingImagesNoProvision(e.ctx, key, docID) {
			t.Error("a table without the column reads as omit")
		}
		if _, bound, err := e.d.triggerBinding(e.ctx, key, SyncTarget{DocumentID: docID}); err != nil || !bound {
			t.Errorf("the trigger's read of an old table = bound %v, err %v", bound, err)
		}
		if err := e.d.migrateSyncImages(e.ctx, key); err != nil {
			t.Fatal(err)
		}
		for _, table := range []string{"document_sync_bindings", "document_sync_folders"} {
			if !e.d.tableHasColumn(e.ctx, key, table, "images") {
				t.Errorf("%s has no images column after the migration", table)
			}
		}
		if b := e.binding(t, docID); b["images"] != syncImagesInline {
			t.Errorf("a binding from before the column reads %v, want inline", b["images"])
		}
	})
}

// An image redrawn here since the last sync and an image put in git over its
// link are a part changed on both sides: the binding's conflict_rule decides
// and a conflict is recorded. A pull never takes the file's image over the
// redraw.
func TestDocumentSyncGitImages_RedrawHereAndImageInGitIsAConflict(t *testing.T) {
	cases := []struct {
		name, direction, rule string
		wantAsset             []byte
		wantKept              string
	}{
		{"both, local rule", "both", "local", gitImgB, conflictKeptLocal},
		{"pull, local rule", "pull", "local", gitImgB, conflictKeptNeither},
		{"pull, hold", "pull", "hold", gitImgB, conflictKeptNeither},
		{"pull, remote rule", "pull", "remote", gitImgC, conflictKeptRemote},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newGitSyncEnv(t)
			docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
			e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":%q,"conflict_rule":%q,"images":"omit"}`, docID, tc.direction, tc.rule))
			e.syncOp(t, docID, "sync", "push")

			e.setImage(t, imgID, gitImgB)
			remoteCommit(t, e.f, "docs", map[string]string{"docs/pic.md": "# Guide\n\n## Intro\n\nhello\n\n## Figure\n\n![a chart](" + dataURI(gitImgC) + ")\n"})
			out := e.syncOp(t, docID, "sync", tc.direction)
			if cs, _ := out["conflicts"].([]any); len(cs) != 1 {
				t.Errorf("sync = %v, want one conflict", out)
			}
			if got := e.asset(t, imgID); !bytes.Equal(got, tc.wantAsset) {
				t.Errorf("the image after the sync is %q, want %q", got, tc.wantAsset)
			}
			recs := e.conflicts(t, docID, "all")
			if len(recs) != 1 {
				t.Fatalf("conflict records = %v, want one", recs)
			}
			if rec := recs[0].(map[string]any); rec["kept"] != tc.wantKept || rec["rule"] != tc.rule {
				t.Errorf("record = %v, want kept %s under %s", rec, tc.wantKept, tc.rule)
			}
		})
	}
}

// resolve_conflict take=remote on an image part pulls the file's image, as a
// pull does; the next push then writes the link, and the image stays.
func TestDocumentSyncGitImages_ResolveTakeRemotePullsTheImage(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"both","conflict_rule":"hold","images":"omit"}`, docID))
	e.syncOp(t, docID, "sync", "push")

	// The caption changes on both sides, so the part conflicts by its text.
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"body":"a chart, here","revision":%d}`, imgID, chunkRevision(t, e.d, e.ctx, imgID)))
	remoteCommit(t, e.f, "docs", map[string]string{"docs/pic.md": "# Guide\n\n## Intro\n\nhello\n\n## Figure\n\n![a chart, there](" + dataURI(gitImgC) + ")\n"})
	e.syncOp(t, docID, "sync", "pull")
	recs := e.conflicts(t, docID, "open")
	if len(recs) != 1 {
		t.Fatalf("open conflicts = %v, want one", recs)
	}
	res := e.do(t, e.ctx, fmt.Sprintf(`{"op":"resolve_conflict","scope":"user","id":%q,"conflict_id":%q,"take":"remote"}`, docID, recs[0].(map[string]any)["id"]))
	if res["resolved"] != true || res["image_not_taken"] != nil {
		t.Fatalf("resolve take remote = %v", res)
	}
	if got := e.asset(t, imgID); !bytes.Equal(got, gitImgC) {
		t.Fatalf("take=remote left the image %q, want the file's", got)
	}
	push := e.syncOp(t, docID, "sync", "push")
	if push["state"] != syncStateInSync || len(push["conflicts"].([]any)) != 0 {
		t.Fatalf("push after resolving = %v", push)
	}
	if file := remoteFile(t, e.f, "docs", "docs/pic.md"); !strings.Contains(file, "![a chart, there](loom-image:"+imgID+")") {
		t.Errorf("the file after the push is %q", file)
	}
	if got := e.asset(t, imgID); !bytes.Equal(got, gitImgC) {
		t.Errorf("the push left the image %q", got)
	}
}

// images is kept on the binding: binding the same file again without it (to
// change the direction, the rule or auto) keeps the stored value, for a
// document and for a folder, whose documents then stay as they were. Only an
// explicit images:inline switches back.
func TestDocumentSyncGitImages_RebindWithoutImagesKeepsTheSetting(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, _ := e.imageDoc(t, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"push","images":"omit"}`, docID))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"both","conflict_rule":"hold"}`, docID))
	if b := e.binding(t, docID); b["images"] != syncImagesOmit || b["direction"] != "both" {
		t.Errorf("binding after a re-bind without images = %v, want omit kept", b)
	}
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/other.md","direction":"push"}`, docID))
	if b := e.binding(t, docID); b["images"] != syncImagesInline {
		t.Errorf("binding to another file without images = %v, want inline", b)
	}
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/other.md","direction":"push","images":"omit"}`, docID))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/other.md","direction":"push","images":"inline"}`, docID))
	if b := e.binding(t, docID); b["images"] != syncImagesInline {
		t.Errorf("binding after images:inline = %v, want inline", b)
	}

	aID, imgID := e.imageDoc(t, "A", "/kb/handbook/a")
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook","direction":"push","images":"omit"}`)
	e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`)
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook","direction":"both","auto":true}`)
	if f := e.do(t, e.ctx, `{"op":"get_binding","scope":"user","under_path":"/kb/handbook"}`); f["images"] != syncImagesOmit {
		t.Errorf("folder after a re-bind without images = %v, want omit kept", f)
	}
	commits := e.commits(t, "docs")
	e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`)
	if n := e.commits(t, "docs"); n != commits {
		t.Errorf("the folder's sync after the re-bind made %d commits", n-commits)
	}
	if b := e.binding(t, aID); b["images"] != syncImagesOmit {
		t.Errorf("a's binding after the folder re-bind = %v, want omit", b)
	}
	if file := remoteFile(t, e.f, "docs", "handbook/a.md"); !strings.Contains(file, "](loom-image:"+imgID+")") || strings.Contains(file, "data:") {
		t.Errorf("a.md after the folder re-bind is %q", file)
	}
}

// A link names its own chunk only: one edited in git to name another chunk,
// or a new part holding a link, stays literal text and attaches no image.
func TestDocumentSyncGitImages_ForeignOrForgedLinkStaysText(t *testing.T) {
	e := newGitSyncEnv(t)
	docID, imgID := e.imageDoc(t, "Guide", "/kb/guide")
	_, otherImg := e.imageDoc(t, "Other", "/kb/other")
	e.setImage(t, otherImg, gitImgB)
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/pic.md","direction":"both","images":"omit"}`, docID))
	e.syncOp(t, docID, "sync", "push")

	foreign := "![a chart](loom-image:" + otherImg + ")"
	forged := "![stolen](loom-image:" + imgID + ")"
	remoteCommit(t, e.f, "docs", map[string]string{"docs/pic.md": "# Guide\n\n## Intro\n\nhello\n\n## Figure\n\n" + foreign + "\n\n## Extra\n\n" + forged + "\n"})
	out := e.syncOp(t, docID, "sync", "pull")
	if out["updated"] != float64(1) || out["created"] != float64(1) {
		t.Fatalf("pull = %v", out)
	}
	if got := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, imgID)); strings.TrimSpace(asStr(got["body"])) != foreign {
		t.Errorf("Figure's body = %q, want the foreign link as text", got["body"])
	}
	if !bytes.Equal(e.asset(t, imgID), gitImgA) || !bytes.Equal(e.asset(t, otherImg), gitImgB) {
		t.Error("a foreign link moved an image")
	}
	md := e.exportClean(t, docID)
	if !strings.Contains(md, forged) {
		t.Errorf("the new part is not the forged link as text: %q", md)
	}
	// Figure keeps its own image (its caption is now the link's text); no
	// other part gains one, and the other chunk's image is attached nowhere.
	if strings.Count(md, "data:image/") != 1 || !strings.Contains(md, dataURI(gitImgA)) || strings.Contains(md, dataURI(gitImgB)) {
		t.Errorf("a link attached an image: %q", md)
	}
}

// Switching images on a document with no image changes nothing in its file,
// so the binding does not read local_ahead.
func TestDocumentSyncGitImages_SwitchOnADocumentWithoutImagesIsNotLocalAhead(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := syncNewDoc(t, e.d, e.ctx, "Plain", "/kb/plain")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"Intro","body":"hello"}`, docID))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/plain.md","direction":"push"}`, docID))
	e.syncOp(t, docID, "sync", "push")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/plain.md","direction":"push","images":"omit"}`, docID))
	if b := e.binding(t, docID); b["state"] == syncStateLocalAhead || b["images"] != syncImagesOmit {
		t.Errorf("binding after switching a document without images = %v", b)
	}
}
