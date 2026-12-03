package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// onSourceBodyRead runs hook at a read of chunkID's body in the source Memory
// scope: the moment a copy reads a body, after it copied the rows. once stops it
// after the first; the hook's own reads never run it again.
type onSourceBodyRead struct {
	store.Store
	scope   store.MemoryScope
	chunkID string
	once    bool
	fired   atomic.Bool
	inHook  atomic.Bool
	hook    func()
}

func (w *onSourceBodyRead) MemoryGet(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, key string) (store.MemoryEntry, error) {
	if scope == w.scope && key == chunkBodyKey(w.chunkID) && !(w.once && w.fired.Load()) && w.inHook.CompareAndSwap(false, true) {
		w.fired.Store(true)
		w.hook()
		w.inHook.Store(false)
	}
	return w.Store.MemoryGet(ctx, tenantID, scope, scopeID, key)
}

// editChunk updates id's body in the user scope at its current revision and
// returns the revision it now holds; "" on success.
func editChunk(t *testing.T, d *Document, ctx context.Context, id, body string) (int, string) {
	b, _ := json.Marshal(body)
	return updateChunkWith(t, d, ctx, id, `"body":`+string(b))
}

// retitleChunk is editChunk for the title: a revision with no history row, which
// a move's count of revision rows does not see.
func retitleChunk(t *testing.T, d *Document, ctx context.Context, id, title string) (int, string) {
	b, _ := json.Marshal(title)
	return updateChunkWith(t, d, ctx, id, `"title":`+string(b))
}

func updateChunkWith(t *testing.T, d *Document, ctx context.Context, id, change string) (int, string) {
	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, id))
	if r.IsError {
		return 0, "get_chunk: " + r.Text
	}
	rev := int(got["revision"].(float64))
	if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":%d,%s}`, id, rev, change)); r.IsError {
		return 0, "update_chunk: " + r.Text
	}
	return rev + 1, ""
}

// hookSourceRead installs onSourceBodyRead on d for the rest of the test.
func hookSourceRead(t *testing.T, d *Document, ctx context.Context, chunkID string, once bool, hook func()) *onSourceBodyRead {
	t.Helper()
	_, mscope, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatalf("scope: %v", err)
	}
	inner := d.Store
	w := &onSourceBodyRead{Store: inner, scope: mscope, chunkID: chunkID, once: once, hook: hook}
	d.Store = w
	t.Cleanup(func() { d.Store = inner })
	return w
}

func chunkAt(t *testing.T, d *Document, ctx context.Context, scope, id string) (int, string) {
	t.Helper()
	got := chunkAnswer(t, d, ctx, scope, id)
	return int(got["revision"].(float64)), asStr(got["body"])
}

func chunkAnswer(t *testing.T, d *Document, ctx context.Context, scope, id string) map[string]any {
	t.Helper()
	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":%q,"id":%q}`, scope, id))
	if r.IsError {
		t.Fatalf("get_chunk %s %s: %s", scope, id, r.Text)
	}
	return got
}

// assertCopyAgreesWithAnUpdateWhileCopying: an update_chunk lands after the copy
// read the plan's rows and before it read the plan's body. The copy must not hold
// the older revision with the newer body: its row and body agree with one source
// revision (code review 2026-11-29 F-5, copy follow-up).
func assertCopyAgreesWithAnUpdateWhileCopying(t *testing.T, d *Document, ctx context.Context) {
	s := seedCopyDocs(t, d, ctx)
	want, msg := 0, ""
	w := hookSourceRead(t, d, ctx, s.planChunk, true, func() { want, msg = editChunk(t, d, ctx, s.planChunk, "edited while copying") })
	out := copyExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"tenant","under_path":"/proj","dry_run":false}`)
	if !w.fired.Load() || msg != "" {
		t.Fatalf("the update beside the copy did not run: fired=%v %s", w.fired.Load(), msg)
	}
	rev, body := chunkAt(t, d, ctx, "tenant", chunkTitled(t, d, ctx, "tenant", copiedID(t, out, s.planDoc), "Plan part"))
	if rev != want || body != "edited while copying" {
		t.Errorf("copy = revision %d body %q, want revision %d body %q (the source's)", rev, body, want, "edited while copying")
	}
}

// assertMoveCarriesAnUpdateWhileMoving: update_chunk retitles the plan after the
// move copied its rows, before its body. The plan is moved as the update left it;
// the update is never dropped with the source.
func assertMoveCarriesAnUpdateWhileMoving(t *testing.T, d *Document, ctx context.Context) {
	s := seedCopyDocs(t, d, ctx)
	want, msg := 0, ""
	w := hookSourceRead(t, d, ctx, s.planChunk, true, func() { want, msg = retitleChunk(t, d, ctx, s.planChunk, "Retitled while moving") })
	out := moveSet(t, d, ctx, `"under_path":"/proj"`)
	if !w.fired.Load() || msg != "" {
		t.Fatalf("the update beside the move did not run: fired=%v %s", w.fired.Load(), msg)
	}
	if moved, _ := out["moved"].([]any); len(moved) != 2 {
		t.Fatalf("both documents should move once the update is carried: %v", out)
	}
	got := chunkAnswer(t, d, ctx, "tenant", s.planChunk)
	if rev, title := int(got["revision"].(float64)), asStr(got["title"]); rev != want || title != "Retitled while moving" {
		t.Errorf("moved plan = revision %d title %q, want revision %d title %q (the update made during the move)", rev, title, want, "Retitled while moving")
	}
}

func TestCopyDocuments_ACopyAgreesWithAnUpdateMadeWhileCopying(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	assertCopyAgreesWithAnUpdateWhileCopying(t, d, grantedTenantCtx(ctx))
}

func TestMoveDocuments_CarriesAnUpdateMadeWhileMoving(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	assertMoveCarriesAnUpdateWhileMoving(t, d, grantedTenantCtx(ctx))
}

// TestCopyMove_UpdateWhileRunningOnPostgres is both on the Postgres tier.
func TestCopyMove_UpdateWhileRunningOnPostgres(t *testing.T) {
	for name, run := range map[string]func(*testing.T, *Document, context.Context){
		"copy": assertCopyAgreesWithAnUpdateWhileCopying,
		"move": assertMoveCarriesAnUpdateWhileMoving,
	} {
		t.Run(name, func(t *testing.T) {
			d, ctx := renamePostgresFixture(t)
			ctx = tools.UpdateRunPolicy(ctx, func(rp *tools.RunPolicy) {
				rp.Memory = tools.MemoryPolicyValue{AllowedScopes: []string{"user", "tenant"}}
				rp.SqlMem = tools.SqlMemPolicyValue{AllowedScopes: []string{"user", "tenant"}}
			})
			tkey, _, err := d.resolveScope(ctx, "tenant")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := d.docSQL().DropScope(context.Background(), tkey); err != nil {
				t.Fatalf("DropScope (stale tenant): %v", err)
			}
			t.Cleanup(func() { _, _ = d.docSQL().DropScope(context.Background(), tkey) })
			run(t, d, ctx)
		})
	}
}

// TestMoveDocuments_KeepsTheSourceOfAChunkThatKeepsChanging: the plan is updated at
// every read of its body, so the move can never copy a settled plan. It must keep
// the plan's source, with every update, and say the move is unfinished; never
// remove a source holding an update the target lacks.
func TestMoveDocuments_KeepsTheSourceOfAChunkThatKeepsChanging(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	ctx = grantedTenantCtx(ctx)
	s := seedCopyDocs(t, d, ctx)
	edits := 0
	w := hookSourceRead(t, d, ctx, s.planChunk, false, func() {
		edits++
		if _, msg := retitleChunk(t, d, ctx, s.planChunk, fmt.Sprintf("edit %d", edits)); msg != "" {
			t.Errorf("edit %d: %s", edits, msg)
		}
	})
	out := moveSet(t, d, ctx, `"under_path":"/proj"`)
	w.once = true // the reads below must not edit again
	if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, s.planDoc)); r.IsError {
		t.Fatalf("the plan's source was removed while it kept changing: %s (answer %v)", r.Text, out)
	}
	if title := asStr(chunkAnswer(t, d, ctx, "user", s.planChunk)["title"]); title != fmt.Sprintf("edit %d", edits) {
		t.Errorf("source plan title = %q, want the last update %q", title, fmt.Sprintf("edit %d", edits))
	}
	b, _ := json.Marshal(out["unfinished"])
	if unfinished, _ := out["unfinished"].([]any); len(unfinished) == 0 {
		t.Errorf("the answer should name the plan as unfinished (retry the move): %s", b)
	}
}

// TestMoveDocuments_SourceRemovalRefusesAChunkChangedAfterItWasCopied: the check
// inside the removal's transaction refuses a source whose chunk moved past the
// revision the target holds, and removes nothing.
func TestMoveDocuments_SourceRemovalRefusesAChunkChangedAfterItWasCopied(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	ctx = grantedTenantCtx(ctx)
	s := seedCopyDocs(t, d, ctx)
	key, mscope, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.query(ctx, key, `SELECT id, revision FROM chunks WHERE document_id = ?`, s.planDoc)
	if err != nil {
		t.Fatal(err)
	}
	copied := map[string]int{}
	for _, r := range res.Rows {
		copied[asStr(r[0])] = asInt(r[1])
	}
	if _, msg := editChunk(t, d, ctx, s.planChunk, "edited after the copy"); msg != "" {
		t.Fatal(msg)
	}
	if _, err := d.removeDocumentChecked(ctx, key, mscope, s.planDoc, d.sourceUnchangedSinceCopy(ctx, s.planDoc, copied)); err == nil {
		t.Fatal("the removal should be refused: the plan changed after it was copied")
	}
	if _, body := chunkAt(t, d, ctx, "user", s.planChunk); body != "edited after the copy" {
		t.Errorf("source plan body = %q, want it kept", body)
	}
}
