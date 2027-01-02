package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// RFC IC P2: a document bound to a file in a git repository, synced one way at a
// time through the Git tool's network core, against a real git server (git's
// http-backend behind TLS, push enabled; no network beyond loopback).

const gitSyncGuide = "# Guide\n\n## Intro\n\nhello\n\n## Usage\n\nrun it\n"

type gitSyncEnv struct {
	d    *Document
	ctx  context.Context
	f    *gitServer
	sink *recordingSink
}

// newGitSyncEnv serves a repository whose main holds docs/guide.md and whose
// branch "docs" starts at main, and binds source "repo" to it (default branch
// allowed) and "repo-safe" (default branch not allowed).
func newGitSyncEnv(t *testing.T) *gitSyncEnv {
	t.Helper()
	d, ctx, _ := documentFixture(t)
	return newGitSyncEnvOn(t, d, ctx)
}

// newGitSyncEnvOn is newGitSyncEnv over a Document of either tier.
func newGitSyncEnvOn(t *testing.T, d *Document, ctx context.Context) *gitSyncEnv {
	t.Helper()
	f := newGitServer(t, true)
	head := remoteCommit(t, f, "main", map[string]string{"docs/guide.md": gitSyncGuide})
	if err := os.WriteFile(filepath.Join(f.bare, "refs", "heads", "docs"), []byte(head+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sink := &recordingSink{}
	resolve := func(_ context.Context, ref, target string) (string, string, error) {
		return "x-access-token", gitToolTestToken, nil
	}
	d.Git = &Git{Source: f.source(resolve), PushHosts: []string{f.host}, PushMaxBytes: 1 << 20, PushCredential: resolve,
		Audit: sink, AuthorName: "loomcycle-sync", AuthorEmail: "sync@loomcycle.invalid"}
	d.Cfg = &config.Config{DocumentSources: map[string]config.DocumentSource{
		"repo":      {Kind: config.DocumentSourceKindGit, Config: config.DocumentSourceConfig{BaseURL: f.repoURL, APIKeyEnv: "$cred:forge", AllowDefaultBranch: true}},
		"repo-safe": {Kind: config.DocumentSourceKindGit, Config: config.DocumentSourceConfig{BaseURL: f.repoURL, APIKeyEnv: "$cred:forge"}},
	}}
	return &gitSyncEnv{d: d, ctx: ctx, f: f, sink: sink}
}

// remoteCommit commits files (path to text) on branch of the served repository,
// as another writer would, and returns the commit. It writes to the repository
// itself, in one git process; a clone, commit and push take a dozen.
func remoteCommit(t *testing.T, f *gitServer, branch string, files map[string]string) string {
	t.Helper()
	var in strings.Builder
	data := func(s string) { fmt.Fprintf(&in, "data %d\n%s\n", len(s), s) }
	fmt.Fprintf(&in, "commit refs/heads/%s\ncommitter t <t@t> %d +0000\n", branch, time.Now().Unix())
	data("remote edit")
	fmt.Fprintf(&in, "from refs/heads/%s^0\n", branch)
	for p, text := range files {
		fmt.Fprintf(&in, "M 100644 inline %s\n", p)
		data(text)
	}
	cmd := exec.Command("git", "fast-import", "--quiet", "--done")
	cmd.Dir = f.bare
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	cmd.Stdin = strings.NewReader(in.String() + "done\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git fast-import: %v\n%s", err, out)
	}
	// The import leaves the branch as a file of its own, never only packed.
	head, err := os.ReadFile(filepath.Join(f.bare, "refs", "heads", branch))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(head))
}

func remoteFile(t *testing.T, f *gitServer, branch, p string) string {
	t.Helper()
	return gitRun(t, f.bare, "show", branch+":"+p)
}

func (e *gitSyncEnv) do(t *testing.T, ctx context.Context, body string) map[string]any {
	t.Helper()
	out, res := docExec(t, e.d, ctx, body)
	if res.IsError {
		t.Fatalf("%s: %s", body, res.Text)
	}
	return out
}

func (e *gitSyncEnv) exportClean(t *testing.T, docID string) string {
	t.Helper()
	out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"export_md","scope":"user","document_id":%q,"include_metadata":false}`, docID))
	return asStr(out["markdown"])
}

// partID finds a document's part by its title.
func (e *gitSyncEnv) partID(t *testing.T, docID, title string) (string, int) {
	t.Helper()
	key, _, err := e.d.resolveScope(e.ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.d.query(e.ctx, key, `SELECT id, revision FROM chunks WHERE deleted_at IS NULL AND document_id = ? AND title = ?`, docID, title)
	if err != nil || len(res.Rows) != 1 {
		t.Fatalf("part %q of %s: %v %v", title, docID, err, res)
	}
	rev, _ := asInt64(res.Rows[0][1])
	return asStr(res.Rows[0][0]), int(rev)
}

func (e *gitSyncEnv) setBody(t *testing.T, docID, title, body string) {
	t.Helper()
	id, rev := e.partID(t, docID, title)
	b, _ := json.Marshal(map[string]any{"op": "update_chunk", "scope": "user", "id": id, "revision": rev, "body": body})
	e.do(t, e.ctx, string(b))
}

// A pull with no base takes the remote's text; after that it writes what changed
// only on the remote, and a part changed on both sides is reported as a
// conflict and left as it is here.
func TestDocumentSyncGit_PullWritesRemoteOnlyChangesAndReportsAPartChangedOnBothSides(t *testing.T) {
	e := newGitSyncEnv(t)
	docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"main:docs/guide.md"}`, docID))

	first := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if first["state"] != syncStateInSync || first["created"] != float64(2) {
		t.Fatalf("first pull = %v, want both parts created and in_sync", first)
	}
	if got := e.exportClean(t, docID); !strings.Contains(got, "## Intro\n\nhello") || !strings.Contains(got, "## Usage\n\nrun it") {
		t.Fatalf("after the first pull the document is %q", got)
	}

	remoteCommit(t, e.f, "main", map[string]string{"docs/guide.md": "# Guide\n\n## Intro\n\nhello world\n\n## Usage\n\nrun it twice\n"})
	e.setBody(t, docID, "Usage", "run it here")

	out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if out["updated"] != float64(1) || out["state"] != syncStateConflicts {
		t.Errorf("second pull = %v, want one part updated and the state conflicts", out)
	}
	conflicts, _ := out["conflicts"].([]any)
	if len(conflicts) != 1 || !strings.Contains(fmt.Sprint(conflicts[0]), "Usage") {
		t.Errorf("conflicts = %v, want Usage", conflicts)
	}
	got := e.exportClean(t, docID)
	if !strings.Contains(got, "hello world") {
		t.Errorf("the remote-only change was not pulled: %q", got)
	}
	if !strings.Contains(got, "run it here") || strings.Contains(got, "run it twice") {
		t.Errorf("a part changed on both sides was written over: %q", got)
	}
	// Nothing changed since: a pull writes nothing and keeps reporting it.
	again := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if again["updated"] != float64(0) || again["written"] != false || again["state"] != syncStateConflicts {
		t.Errorf("a pull with nothing new = %v", again)
	}
	b := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID))
	if b["kind"] != "git" || b["state"] != syncStateConflicts || !strings.Contains(asStr(b["remote_revision"]), ":") {
		t.Errorf("binding = %v", b)
	}
}

// A push writes the document as the file in one commit by the operator's git
// identity with the binding's trailer, writes nothing when the file already
// holds it, and writes nothing over a part the remote changed since the base.
func TestDocumentSyncGit_PushWritesOneCommitAndNeverOverRemoteChanges(t *testing.T) {
	e := newGitSyncEnv(t)
	out := e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/notes","markdown":"# Notes\n\n## One\n\nfirst\n\n## Two\n\nsecond\n"}`)
	docID := asStr(out["document_id"])
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo-safe","remote_ref":"docs:notes/notes.md","direction":"push"}`, docID))

	pushed := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if pushed["written"] != true || pushed["state"] != syncStateInSync || asStr(pushed["commit"]) == "" {
		t.Fatalf("push = %v", pushed)
	}
	if got := remoteFile(t, e.f, "docs", "notes/notes.md"); got != strings.TrimSpace(e.exportClean(t, docID)) {
		t.Errorf("the file is %q, want the document's clean export", got)
	}
	log := gitRun(t, e.f.bare, "log", "-1", "--format=%an <%ae>%n%B", "docs")
	if !strings.HasPrefix(log, "loomcycle-sync <sync@loomcycle.invalid>") || !strings.Contains(log, gitSyncTrailer+": user/"+docID+" as u1") {
		t.Errorf("commit = %q, want the operator's identity and the binding's trailer", log)
	}
	head := gitRun(t, e.f.bare, "rev-parse", "docs")
	again := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if again["written"] != false || gitRun(t, e.f.bare, "rev-parse", "docs") != head {
		t.Errorf("a push with nothing new made a commit: %v", again)
	}

	// The remote changes one part, this side another: the push would lose the
	// remote's, so it writes nothing.
	remoteCommit(t, e.f, "docs", map[string]string{"notes/notes.md": "# Notes\n\n## One\n\nfirst, edited there\n\n## Two\n\nsecond\n"})
	e.setBody(t, docID, "Two", "second, edited here")
	head = gitRun(t, e.f.bare, "rev-parse", "docs")
	blocked := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if blocked["written"] != false || blocked["state"] != syncStateRemoteAhead || !strings.Contains(fmt.Sprint(blocked["remote_changes"]), "One") {
		t.Errorf("push over a remote change = %v, want remote_ahead naming One", blocked)
	}
	if gitRun(t, e.f.bare, "rev-parse", "docs") != head {
		t.Error("a blocked push moved the branch")
	}
	// A pull brings the remote's part in, keeping this side's; then the push goes.
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"pull"}`, docID))
	final := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if final["written"] != true {
		t.Fatalf("push after the pull = %v", final)
	}
	got := remoteFile(t, e.f, "docs", "notes/notes.md")
	if !strings.Contains(got, "first, edited there") || !strings.Contains(got, "second, edited here") {
		t.Errorf("the file after pull and push is %q, want both edits", got)
	}

	// Every network attempt is audited as the binding's subject, never with the
	// credential's value.
	e.sink.mu.Lock()
	defer e.sink.mu.Unlock()
	actions := map[string]int{}
	for _, ev := range e.sink.evs {
		actions[ev.Action]++
		raw, _ := json.Marshal(ev)
		if strings.Contains(string(raw), gitToolTestToken) {
			t.Errorf("an audit line holds the token: %s", raw)
		}
		if ev.TargetName != "document:user:"+docID || ev.ActorSubject != "u1" || ev.GitCredential != "$cred:forge" {
			t.Errorf("audit line %+v does not name the binding", ev)
		}
	}
	if actions["git_clone"] < 4 || actions["git_push"] != 2 || actions["git_ls_remote"] != 2 {
		t.Errorf("audit actions = %v", actions)
	}
}

// RFC IC Q3: a push to the repository's default branch is refused unless the
// source allows it, before anything is pushed.
func TestDocumentSyncGit_PushToTheDefaultBranchNeedsTheSourcesLeave(t *testing.T) {
	e := newGitSyncEnv(t)
	out := e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/notes","markdown":"# Notes\n\n## One\n\nfirst\n"}`)
	docID := asStr(out["document_id"])
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo-safe","remote_ref":"main:notes.md","direction":"push"}`, docID))
	head := gitRun(t, e.f.bare, "rev-parse", "main")
	_, res := docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "default_branch_not_allowed") {
		t.Fatalf("push to main through a source that does not allow it: %s", res.Text)
	}
	if gitRun(t, e.f.bare, "rev-parse", "main") != head {
		t.Fatal("the refused push moved main")
	}
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"main:notes.md","direction":"push"}`, docID))
	if out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); out["written"] != true {
		t.Errorf("push to main through a source that allows it = %v", out)
	}
}

// A push the remote rejects because another writer moved the branch is tried
// again over the new head when that writer left the bound file alone; when it
// changed the file, the sync stops and writes nothing over it.
func TestDocumentSyncGit_RejectedPushIsRetriedOnlyOverAnUntouchedFile(t *testing.T) {
	for _, touch := range []bool{false, true} {
		t.Run(fmt.Sprintf("touches_the_file=%v", touch), func(t *testing.T) {
			e := newGitSyncEnv(t)
			out := e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/notes","markdown":"# Notes\n\n## One\n\nfirst\n"}`)
			docID := asStr(out["document_id"])
			e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:notes.md","direction":"push"}`, docID))
			// Another writer pushes the moment this push asks to receive.
			var raced atomic.Bool
			inner := e.f.srv.Config.Handler
			e.f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("service") == "git-receive-pack" && raced.CompareAndSwap(false, true) {
					files := map[string]string{"other.md": "# Other\n"}
					if touch {
						files["notes.md"] = "# Notes\n\n## One\n\nwritten there\n"
					}
					remoteCommit(t, e.f, "docs", files)
				}
				inner.ServeHTTP(w, r)
			})
			res := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
			if !raced.Load() {
				t.Fatal("the race never ran: the test proves nothing")
			}
			got := remoteFile(t, e.f, "docs", "notes.md")
			if touch {
				if res["written"] != false || res["state"] != syncStateRemoteAhead || !strings.Contains(got, "written there") {
					t.Errorf("push over a file the other writer changed = %v; file %q", res, got)
				}
				return
			}
			if res["written"] != true || !strings.Contains(got, "first") || remoteFile(t, e.f, "docs", "other.md") != "# Other" {
				t.Errorf("retried push = %v; file %q", res, got)
			}
		})
	}
}

// A folder binding (Q7): a pull makes a document for each .md file below the
// directory, named by its path, from source_kind git, and reports a file whose
// name is not a Path name; a push writes the folder's documents in one commit.
func TestDocumentSyncGit_FolderPullMakesDocumentsAndPushWritesThemInOneCommit(t *testing.T) {
	e := newGitSyncEnv(t)
	remoteCommit(t, e.f, "docs", map[string]string{
		"handbook/a.md":        "# A\n\n## Part\n\nalpha\n",
		"handbook/sub/b.md":    "# B\n\nbeta\n",
		"handbook/Bad Name.md": "# Bad\n",
		"handbook/skip.txt":    "not markdown\n",
	})
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/handbook","source":"repo","remote_ref":"docs:handbook"}`)
	pulled := e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`)
	created, _ := pulled["created"].([]any)
	if len(created) != 2 || !strings.Contains(fmt.Sprint(pulled["skipped"]), "Bad Name.md") {
		t.Fatalf("folder pull = %v, want a and sub/b made, Bad Name.md skipped", pulled)
	}
	a := e.do(t, e.ctx, `{"op":"get_document","scope":"user","path":"/kb/handbook/a"}`)
	aID := asStr(a["document_id"])
	if !strings.Contains(fmt.Sprint(a), "git") {
		t.Errorf("a made document does not say it came from git: %v", a)
	}
	if b := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, aID)); b["remote_ref"] != "docs:handbook/a.md" {
		t.Errorf("a's binding = %v", b)
	}
	// A second pull with nothing new makes nothing.
	if again := e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook"}`); len(again["created"].([]any)) != 0 {
		t.Errorf("a second pull made documents: %v", again)
	}

	e.setBody(t, aID, "Part", "alpha, edited here")
	e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/handbook/c","markdown":"# C\n\ngamma\n"}`)
	before := gitRun(t, e.f.bare, "rev-list", "--count", "docs")
	pushed := e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/handbook","direction":"push"}`)
	if asStr(pushed["commit"]) == "" {
		t.Fatalf("folder push = %v", pushed)
	}
	count, err1 := strconv.Atoi(gitRun(t, e.f.bare, "rev-list", "--count", "docs"))
	was, err2 := strconv.Atoi(before)
	if err1 != nil || err2 != nil {
		t.Fatalf("rev-list --count: %v %v", err1, err2)
	}
	if count != was+1 {
		t.Errorf("the folder push made %d commits, want one", count-was)
	}
	if !strings.Contains(remoteFile(t, e.f, "docs", "handbook/a.md"), "alpha, edited here") || !strings.Contains(remoteFile(t, e.f, "docs", "handbook/c.md"), "gamma") {
		t.Error("the folder push did not write a.md's edit and the new c.md")
	}
	list := e.do(t, e.ctx, `{"op":"list_bindings","scope":"user","under_path":"/kb/handbook"}`)
	if folders, _ := list["folders"].([]any); len(folders) != 1 {
		t.Errorf("list_bindings folders = %v", list["folders"])
	}
	if out := e.do(t, e.ctx, `{"op":"unbind","scope":"user","under_path":"/kb/handbook"}`); out["unbound"] != true {
		t.Errorf("unbind folder = %v", out)
	}
}

// The binding's subject is asked fetch and push on git:<host>/<path>: a rule
// that denies push refuses the push before anything is sent, and a credential
// the resolver will not give for the repository leaves the binding needing one.
func TestDocumentSyncGit_GitRulesAndCredentialAreTheSubjects(t *testing.T) {
	e := newGitSyncEnv(t)
	eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "tnt", ID: "u1", Class: "member"},
		Bindings: []authz.Binding{{ACL: "acl", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"acl": {ACL: authz.ACL{Name: "acl", Rules: []authz.Rule{
			{Effect: authz.Allow, Actions: []string{"read", "write", "delete", "link", "browse", "sync"}, Resources: []string{"document:*"}},
			{Effect: authz.Allow, Actions: []string{"fetch"}, Resources: []string{"git:*"}},
			{Effect: authz.Deny, Actions: []string{"push"}, Resources: []string{"git:" + e.f.host + "/acme/*"}},
		}}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	ctx := userDocCtx(e.ctx, eff)
	out := e.do(t, ctx, `{"op":"import_md","scope":"user","path":"/kb/notes","markdown":"# Notes\n\n## One\n\nfirst\n"}`)
	docID := asStr(out["document_id"])
	e.do(t, ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:notes.md","direction":"push"}`, docID))
	_, res := docExec(t, e.d, ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "acl_denied") {
		t.Fatalf("push the subject's rules deny = %s", res.Text)
	}
	if _, err := os.Stat(filepath.Join(e.f.bare)); err == nil {
		if got := gitRun(t, e.f.bare, "ls-tree", "--name-only", "docs"); strings.Contains(got, "notes.md") {
			t.Error("a refused push wrote the file")
		}
	}

	e.d.Git.Source.Credential = func(context.Context, string, string) (string, string, error) {
		return "", "", ErrGitCredentialURLNotAllowed
	}
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:notes.md"}`, docID))
	_, res = docExec(t, e.d, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID))
	if !res.IsError || !strings.Contains(res.Text, "credential_url_not_allowed") {
		t.Fatalf("pull with a credential that does not cover the repository = %s", res.Text)
	}
	if b := e.do(t, e.ctx, fmt.Sprintf(`{"op":"get_binding","scope":"user","id":%q}`, docID)); b["state"] != syncStateNeedsReauth {
		t.Errorf("binding state = %v, want needs_reauth", b["state"])
	}
}

// A git reference names a branch and a file of the source's own repository.
func TestDocumentSyncGit_RemoteRefNamesABranchAndAFileOfTheSourcesRepository(t *testing.T) {
	const repo = "https://git.example.org/acme/docs.git"
	for ref, want := range map[string]string{
		"main:docs/guide.md":        "main:docs/guide.md",
		repo + "#main:docs/a.md":    "main:docs/a.md",
		"release/2026:README.md":    "release/2026:README.md",
		repo + "/#trunk:x/y/z.md":   "trunk:x/y/z.md",
		"main: docs/spaced.md":      "main:docs/spaced.md",
		"feature-x:deep/er/file.md": "feature-x:deep/er/file.md",
	} {
		r, err := parseGitSyncRef(ref, repo, false)
		if err != nil || r.String() != want {
			t.Errorf("%q = %v %v, want %s", ref, r, err, want)
		}
	}
	for _, bad := range []string{"docs/guide.md", ":docs/a.md", "main:", "main:docs/", "main:/etc/passwd", "main:../x.md",
		"main:a/./b.md", "main:.git/config", "main:a/.GIT/b", "https://evil.example/x.git#main:a.md", "ma..in:a.md", "-x:a.md", "refs/heads/main:a.md"} {
		if _, err := parseGitSyncRef(bad, repo, false); err == nil {
			t.Errorf("%q was taken", bad)
		}
	}
	if r, err := parseGitSyncRef("main:docs/", repo, true); err != nil || r.Path != "docs" {
		t.Errorf("folder ref = %v %v", r, err)
	}
	if r, err := parseGitSyncRef("main:", repo, true); err != nil || r.Path != "" {
		t.Errorf("folder ref at the top = %v %v", r, err)
	}
}

// The binding, its base and a folder binding are rows of the scope's document
// plane on both SQL tiers: a pull, a push and a folder's bindings round-trip on
// SQLite and on Postgres.
func TestDocumentSyncGit_BothTiersPullPushAndFolderRows(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		e := newGitSyncEnvOn(t, d, ctx)
		docID := syncNewDoc(t, e.d, e.ctx, "Guide", "/kb/guide")
		e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:docs/guide.md"}`, docID))
		if out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)); out["created"] != float64(2) {
			t.Fatalf("pull = %v", out)
		}
		e.setBody(t, docID, "Intro", "hello from here")
		if out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID)); out["written"] != true {
			t.Fatalf("push = %v", out)
		}
		if got := remoteFile(t, e.f, "docs", "docs/guide.md"); !strings.Contains(got, "hello from here") {
			t.Errorf("the file is %q", got)
		}
		// The next pull finds both sides agreeing.
		if out := e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"pull"}`, docID)); out["state"] != syncStateInSync || out["written"] != false {
			t.Errorf("pull after the push = %v", out)
		}
		e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb","source":"repo","remote_ref":"docs:other"}`)
		b := e.do(t, e.ctx, `{"op":"get_binding","scope":"user","under_path":"/kb"}`)
		if b["bound"] != true || b["remote_ref"] != "docs:other" || b["folder"] != true {
			t.Errorf("folder binding = %v", b)
		}
		if out := e.do(t, e.ctx, `{"op":"unbind","scope":"user","under_path":"/kb"}`); out["unbound"] != true {
			t.Errorf("unbind = %v", out)
		}
	})
}
