package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store/cdc"
)

// RFC IC P4: a local change to a document bound with auto in direction push or
// both is synced by the pusher, which tails the change feed.

// newSyncPushEnv is newGitSyncEnv over a store whose writes land in the change
// feed, with a pusher whose clock runs ahead so every change is quiet.
func newSyncPushEnv(t *testing.T) (*gitSyncEnv, *DocumentSyncPusher) {
	t.Helper()
	d, ctx, s := documentFixture(t)
	d.Store = cdc.Wrap(s, nil)
	e := newGitSyncEnvOn(t, d, ctx)
	p := NewDocumentSyncPusher(d, nil)
	p.now = func() time.Time { return time.Now().Add(time.Minute) }
	return e, p
}

// bindPushed imports a document, binds it to docs:<file> with the given
// direction and auto, and syncs it once by hand so it has a base.
func (e *gitSyncEnv) bindPushed(t *testing.T, file, direction string, auto bool) string {
	t.Helper()
	out := e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/`+file+`","markdown":"# Notes\n\n## One\n\nfirst\n\n## Two\n\nsecond\n"}`)
	docID := asStr(out["document_id"])
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"set_remote","scope":"user","id":%q,"source":"repo","remote_ref":"docs:notes/%s.md","direction":%q,"auto":%t}`,
		docID, file, direction, auto))
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q,"direction":"push"}`, docID))
	return docID
}

func (e *gitSyncEnv) docsHead(t *testing.T) string {
	t.Helper()
	return gitRun(t, e.f.bare, "rev-parse", "docs")
}

func TestDocumentSyncPush_ALocalEditToAnAutoPushBindingReachesTheFileOnce(t *testing.T) {
	e, p := newSyncPushEnv(t)
	docID := e.bindPushed(t, "auto", "push", true)
	p.RunOnce(context.Background()) // consumes the import and the first sync's changes
	head := e.docsHead(t)

	e.setBody(t, docID, "Two", "second, edited here")
	p.RunOnce(context.Background())
	if got := remoteFile(t, e.f, "docs", "notes/auto.md"); !strings.Contains(got, "second, edited here") {
		t.Fatalf("after the pusher the file is %q, want the local edit", got)
	}
	if e.docsHead(t) == head {
		t.Fatal("the pusher made no commit")
	}
	head = e.docsHead(t)
	p.RunOnce(context.Background())
	if e.docsHead(t) != head {
		t.Error("a tick with no new change committed again")
	}
}

func TestDocumentSyncPush_OnlyAutoBindingsThatPushAreSynced(t *testing.T) {
	e, p := newSyncPushEnv(t)
	manual := e.bindPushed(t, "manual", "push", false)
	pullOnly := e.bindPushed(t, "pull", "pull", true)
	p.RunOnce(context.Background())
	head := e.docsHead(t)

	e.setBody(t, manual, "Two", "manual edit")
	e.setBody(t, pullOnly, "Two", "pull edit")
	p.RunOnce(context.Background())
	if e.docsHead(t) != head {
		t.Errorf("the pusher synced a binding without auto or one that only pulls: %s", gitRun(t, e.f.bare, "log", "-1", "--format=%B", "docs"))
	}
}

// A change younger than the quiet period is not consumed: the cursor waits
// before it, and the next tick past the quiet period syncs it.
func TestDocumentSyncPush_AChangeIsSyncedOnlyOnceQuiet(t *testing.T) {
	e, p := newSyncPushEnv(t)
	docID := e.bindPushed(t, "quiet", "push", true)
	p.RunOnce(context.Background())
	head := e.docsHead(t)

	e.setBody(t, docID, "Two", "still typing")
	p.now = time.Now // the edit is a moment old
	p.RunOnce(context.Background())
	if e.docsHead(t) != head {
		t.Fatal("a change inside the quiet period was synced")
	}
	p.now = func() time.Time { return time.Now().Add(time.Minute) }
	p.RunOnce(context.Background())
	if !strings.Contains(remoteFile(t, e.f, "docs", "notes/quiet.md"), "still typing") {
		t.Error("the change was not synced once it was quiet")
	}
}

// A sync in both directions writes this side; the changes it files must not
// start a sync that writes again (RFC IC 7, Loops).
func TestDocumentSyncPush_ItsOwnPullWritesDoNotLoop(t *testing.T) {
	e, p := newSyncPushEnv(t)
	docID := e.bindPushed(t, "both", "both", true)
	p.RunOnce(context.Background())

	// The file and this side each change a different part; the pusher's sync
	// merges both, writing the file's part here.
	remoteCommit(t, e.f, "docs", map[string]string{"notes/both.md": "# Notes\n\n## One\n\nfirst, edited there\n\n## Two\n\nsecond\n"})
	e.setBody(t, docID, "Two", "second, edited here")
	p.RunOnce(context.Background())
	got := remoteFile(t, e.f, "docs", "notes/both.md")
	if !strings.Contains(got, "first, edited there") || !strings.Contains(got, "second, edited here") {
		t.Fatalf("after the pusher the file is %q, want both edits", got)
	}
	if local := e.exportClean(t, docID); !strings.Contains(local, "first, edited there") {
		t.Fatalf("the file's edit was not pulled here: %q", local)
	}
	syncs := e.syncAuditLines()
	head := e.docsHead(t)
	for range 3 {
		p.RunOnce(context.Background())
	}
	if e.docsHead(t) != head || e.syncAuditLines() != syncs {
		t.Errorf("the pusher's own writes started another sync (%d audit lines, was %d)", e.syncAuditLines(), syncs)
	}
}

func (e *gitSyncEnv) syncAuditLines() int {
	e.sink.mu.Lock()
	defer e.sink.mu.Unlock()
	n := 0
	for _, ev := range e.sink.evs {
		if ev.Action == "document_sync" {
			n++
		}
	}
	return n
}

// Q11: a change-driven sync acts as the binding's subject and asks that
// subject's current rules; a revoked write right stops it, and an identity
// that cannot be compiled stops it too.
func TestDocumentSyncPush_ASubjectWhoMayNoLongerWriteIsNotSynced(t *testing.T) {
	e, p := newSyncPushEnv(t)
	allowAll := authz.Rule{Effect: authz.Allow, Actions: []string{"read", "write", "sync"}, Resources: []string{"document:user"}}
	set := func(rules ...authz.Rule) *authz.Effective {
		eff := aclSet(t, rules...)
		eff.Subject.Class = "member"
		return eff
	}
	// Bound as a member whose class is recorded.
	e.ctx = userDocCtx(e.ctx, set(allowAll))
	docID := e.bindPushed(t, "acl", "push", true)
	p.RunOnce(e.ctx)
	head := e.docsHead(t)

	var asked []authz.Subject
	e.d.SubjectACL = func(_ context.Context, subj authz.Subject) (*authz.Effective, error) {
		asked = append(asked, subj)
		return set(allowAll, denyRule("write", "document:user")), nil
	}
	e.setBody(t, docID, "Two", "after the revoke")
	p.RunOnce(context.Background()) // no caller identity: the pusher's own
	if e.docsHead(t) != head {
		t.Fatal("a sync ran for a subject who may no longer write")
	}
	if len(asked) == 0 || asked[0].ID != "u1" || asked[0].Class != "member" {
		t.Fatalf("the binding subject's rules were not asked: %v", asked)
	}

	e.d.SubjectACL = func(context.Context, authz.Subject) (*authz.Effective, error) {
		return nil, errors.New("resolver down")
	}
	e.setBody(t, docID, "Two", "resolver down")
	p.RunOnce(context.Background())
	if e.docsHead(t) != head {
		t.Error("a sync ran when the subject's rules could not be read")
	}
}

func TestSyncFromTrigger_RefusesAnInvalidOrUnboundTarget(t *testing.T) {
	e, _ := newSyncPushEnv(t)
	docID := syncNewDoc(t, e.d, e.ctx, "Loose", "/kb/loose")
	for name, tc := range map[string]struct {
		target SyncTarget
		want   error
	}{
		"neither":    {SyncTarget{TenantID: "tnt", Scope: "user", ScopeID: "u1"}, ErrSyncTargetInvalid},
		"both":       {SyncTarget{TenantID: "tnt", Scope: "user", ScopeID: "u1", DocumentID: docID, UnderPath: "/kb"}, ErrSyncTargetInvalid},
		"agentScope": {SyncTarget{TenantID: "tnt", Scope: "agent", ScopeID: "doc-agent", DocumentID: docID}, ErrSyncTargetInvalid},
		"unbound":    {SyncTarget{TenantID: "tnt", Scope: "user", ScopeID: "u1", DocumentID: docID}, ErrSyncTargetNotBound},
		"otherTenant": {SyncTarget{TenantID: "tnt", Scope: "user", DocumentID: docID,
			Actor: &authz.SubjectRef{TenantID: "other", Subject: "u1", Class: "member"}}, ErrSyncTargetInvalid},
	} {
		if _, err := e.d.SyncFromTrigger(context.Background(), tc.target); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", name, err, tc.want)
		}
	}
}

// lastChangeAt is when the feed's newest change was filed.
func lastChangeAt(t *testing.T, e *gitSyncEnv) time.Time {
	t.Helper()
	changes, err := e.d.Store.GetMemoryChangesSinceAllTenants(context.Background(), 0, 100000)
	if err != nil || len(changes) == 0 {
		t.Fatalf("change feed: %v (%d rows)", err, len(changes))
	}
	return changes[len(changes)-1].At
}

// A document edited without pause is deferred while it has a young change, but
// not for longer than the maximum delay: it is then synced though still edited.
func TestDocumentSyncPush_ADocumentEditedWithoutPauseIsStillSyncedAfterTheMaximumDelay(t *testing.T) {
	e, p := newSyncPushEnv(t)
	docID := e.bindPushed(t, "busy", "push", true)
	p.RunOnce(context.Background())
	head := e.docsHead(t)

	e.setBody(t, docID, "One", "edit one")
	e.setBody(t, docID, "Two", "edit two")
	young := lastChangeAt(t, e)
	p.now = func() time.Time { return young.Add(syncPushQuiet - time.Nanosecond) }
	p.RunOnce(context.Background())
	if e.docsHead(t) != head {
		t.Fatal("a document with a young change was synced before the maximum delay")
	}
	k := syncPushDoc{tenant: "tnt", scope: "user", scopeID: "u1", doc: docID}
	since, ok := p.deferred[k]
	if !ok {
		t.Fatalf("the document was not recorded as deferred: %v", p.deferred)
	}
	// Still being edited, but deferred since longer than the maximum delay.
	p.deferred[k] = since.Add(-syncPushMaxDelay)
	e.setBody(t, docID, "One", "edit three")
	young = lastChangeAt(t, e)
	p.now = func() time.Time { return young.Add(syncPushQuiet - time.Nanosecond) }
	p.RunOnce(context.Background())
	if !strings.Contains(remoteFile(t, e.f, "docs", "notes/busy.md"), "edit two") {
		t.Error("a document deferred past the maximum delay was not synced")
	}
}

// Every edit to an auto push binding reaches the file, not only the first one
// after the process started. The pusher ticks on the server's background ctx,
// which carries no run identity (cmd/loomcycle startDocumentSyncPush): the
// hash it takes of a document must read that document's text all the same.
func TestDocumentSyncPush_EverySuccessiveLocalEditReachesTheFile(t *testing.T) {
	e, p := newSyncPushEnv(t)
	docID := e.bindPushed(t, "successive", "push", true)
	bg := context.Background() // as the server ticks it
	p.RunOnce(bg)
	for i, body := range []string{"edit one", "edit two", "edit three"} {
		head := e.docsHead(t)
		e.setBody(t, docID, "Two", body)
		p.RunOnce(bg)
		if got := remoteFile(t, e.f, "docs", "notes/successive.md"); !strings.Contains(got, body) {
			t.Fatalf("edit %d: after the pusher the file is %q, want %q", i+1, got, body)
		}
		if e.docsHead(t) == head {
			t.Fatalf("edit %d: the pusher made no commit", i+1)
		}
	}
}

// A document under a folder bound with auto push is synced by its own binding
// the same way: each edit reaches its file.
func TestDocumentSyncPush_EverySuccessiveEditUnderAFolderBindingReachesTheFile(t *testing.T) {
	e, p := newSyncPushEnv(t)
	out := e.do(t, e.ctx, `{"op":"import_md","scope":"user","path":"/kb/folder/a","markdown":"# A\n\n## Part\n\nalpha\n"}`)
	docID := asStr(out["document_id"])
	e.do(t, e.ctx, `{"op":"set_remote","scope":"user","under_path":"/kb/folder","source":"repo","remote_ref":"docs:folder","direction":"push","auto":true}`)
	e.do(t, e.ctx, `{"op":"sync","scope":"user","under_path":"/kb/folder","direction":"push"}`)
	bg := context.Background()
	p.RunOnce(bg)
	for i, body := range []string{"edit one", "edit two", "edit three"} {
		e.setBody(t, docID, "Part", body)
		p.RunOnce(bg)
		if got := remoteFile(t, e.f, "docs", "folder/a.md"); !strings.Contains(got, body) {
			t.Fatalf("edit %d: after the pusher the file is %q, want %q", i+1, got, body)
		}
	}
}

// An edit made while the pusher's sync runs, after the sync read the text, is
// pushed by a later tick: the pusher's memory of its own sync must not cover
// text that sync never read.
func TestDocumentSyncPush_AnEditMadeDuringASyncIsPushedByTheNextTick(t *testing.T) {
	e, p := newSyncPushEnv(t)
	docID := e.bindPushed(t, "midsync", "push", true)
	bg := context.Background()
	p.RunOnce(bg)
	e.setBody(t, docID, "Two", "edit one")
	p.synced = func() {
		p.synced = nil
		e.setBody(t, docID, "Two", "edit made mid-sync")
	}
	p.RunOnce(bg)
	if got := remoteFile(t, e.f, "docs", "notes/midsync.md"); !strings.Contains(got, "edit one") {
		t.Fatalf("the first edit was not pushed: %q", got)
	}
	p.RunOnce(bg)
	if got := remoteFile(t, e.f, "docs", "notes/midsync.md"); !strings.Contains(got, "edit made mid-sync") {
		t.Fatalf("an edit made during a sync was never pushed: the file is %q", got)
	}
}

// After another sync (by hand, or another replica's) moved the binding on, a
// revert to the text this pusher last synced is still pushed: the pusher's
// memory holds only while the binding is where that sync left it.
func TestDocumentSyncPush_ARevertAfterAnotherSyncIsPushed(t *testing.T) {
	e, p := newSyncPushEnv(t)
	docID := e.bindPushed(t, "revert", "both", true)
	bg := context.Background()
	p.RunOnce(bg)
	e.setBody(t, docID, "Two", "version one")
	p.RunOnce(bg) // the pusher syncs version one
	if got := remoteFile(t, e.f, "docs", "notes/revert.md"); !strings.Contains(got, "version one") {
		t.Fatalf("version one was not pushed: %q", got)
	}
	e.setBody(t, docID, "Two", "version two")
	e.do(t, e.ctx, fmt.Sprintf(`{"op":"sync","scope":"user","id":%q}`, docID)) // a sync by hand
	p.RunOnce(bg)
	if got := remoteFile(t, e.f, "docs", "notes/revert.md"); !strings.Contains(got, "version two") {
		t.Fatalf("the sync by hand did not push version two: %q", got)
	}
	e.setBody(t, docID, "Two", "version one")
	p.RunOnce(bg)
	if got := remoteFile(t, e.f, "docs", "notes/revert.md"); !strings.Contains(got, "version one") {
		t.Fatalf("a revert to the text the pusher last synced was not pushed: the file is %q", got)
	}
}
