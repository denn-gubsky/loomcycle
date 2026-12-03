package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// failedBodyChunk creates a chunk (revision 1, title "s", body "original") and runs
// update_chunk on it with a new title and body, whose body write fails. hook, when
// set, runs just before that write.
func failedBodyUpdate(t *testing.T, d *Document, ctx context.Context, hook func(id string)) (id string) {
	t.Helper()
	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	if r.IsError {
		t.Fatalf("create_document: %s", r.Text)
	}
	c, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"s","body":"original"}`, asStr(out["document_id"])))
	if r.IsError {
		t.Fatalf("create_chunk: %s", r.Text)
	}
	id = asStr(c["id"])
	inner := d.Store
	w := &beforeBodyWrite{Store: inner, marker: "from the failed update", fail: errors.New("injected body-write failure")}
	if hook != nil {
		w.hook = func() { hook(id) }
	}
	d.Store = w
	_, r = docExec(t, d, ctx, fmt.Sprintf(`{"op":"update_chunk","scope":"user","id":%q,"revision":1,"title":"new title","body":"from the failed update"}`, id))
	d.Store = inner
	if !w.fired.Load() {
		t.Fatal("the update never reached its body write")
	}
	if !r.IsError || !strings.Contains(r.Text, "injected body-write failure") {
		t.Fatalf("update_chunk = %q, want its body-write error", r.Text)
	}
	return id
}

// assertFailedBodyWriteRollsBackTheClaim: update_chunk has claimed revision 2 when its
// body write fails. The claim is undone, so the chunk reads as it was — revision 1,
// its old title and body — and never as revision 2 with revision 1's body (owner
// ruling on the #3174 leftover: roll back on failure).
func assertFailedBodyWriteRollsBackTheClaim(t *testing.T, d *Document, ctx context.Context) {
	id := failedBodyUpdate(t, d, ctx, nil)
	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, id))
	if r.IsError {
		t.Fatalf("get_chunk: %s", r.Text)
	}
	if rev := int(got["revision"].(float64)); rev != 1 || got["title"] != "s" || got["body"] != "original" {
		t.Errorf("chunk = revision %d title %q body %q, want revision 1 title %q body %q (the failed update undone)",
			rev, got["title"], got["body"], "s", "original")
	}
}

func TestUpdateChunk_AFailedBodyWriteRollsBackTheRevisionClaim(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	assertFailedBodyWriteRollsBackTheClaim(t, d, ctx)
}

func TestUpdateChunk_AFailedBodyWriteRollsBackTheRevisionClaimPostgres(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	assertFailedBodyWriteRollsBackTheClaim(t, d, ctx)
}

// TestUpdateChunk_RollbackLeavesANewerRevisionAlone: a writer that takes no lease
// moves the chunk past the claimed revision before the failed body write. The undo
// is guarded on the claimed revision, so it changes nothing.
func TestUpdateChunk_RollbackLeavesANewerRevisionAlone(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	key, _, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	id := failedBodyUpdate(t, d, ctx, func(id string) {
		if err := d.exec(ctx, key, `UPDATE chunks SET revision = revision + 1 WHERE id = ?`, id); err != nil {
			t.Errorf("bump: %v", err)
		}
	})
	got, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, id))
	if r.IsError {
		t.Fatalf("get_chunk: %s", r.Text)
	}
	if rev := int(got["revision"].(float64)); rev != 3 || got["title"] != "new title" {
		t.Errorf("chunk = revision %d title %q, want revision 3 title %q (a newer revision is never rolled back)", rev, got["title"], "new title")
	}
}

// failingUpdate runs the update_chunk call req (a JSON object) through a store whose
// body write for marker fails; hook, when set, runs just before that write.
func failingUpdate(t *testing.T, d *Document, ctx context.Context, marker string, req map[string]any, hook func()) {
	t.Helper()
	inner := d.Store
	w := &beforeBodyWrite{Store: inner, marker: marker, fail: errors.New("injected body-write failure"), hook: hook}
	d.Store = w
	b, _ := json.Marshal(req)
	_, r := docExec(t, d, ctx, string(b))
	d.Store = inner
	if !w.fired.Load() {
		t.Fatalf("the update never reached its body write: %s", r.Text)
	}
	if !r.IsError || !strings.Contains(r.Text, "injected body-write failure") {
		t.Fatalf("update_chunk = %q, want its body-write error", r.Text)
	}
}

// taggedChunk creates a chunk in the user scope tagged "old" (revision 1).
func taggedChunk(t *testing.T, d *Document, ctx context.Context) string {
	t.Helper()
	out, r := docExec(t, d, ctx, `{"op":"create_document","scope":"user","title":"D"}`)
	if r.IsError {
		t.Fatalf("create_document: %s", r.Text)
	}
	c, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"create_chunk","scope":"user","document_id":%q,"title":"s","body":"original","tags":["old"]}`, asStr(out["document_id"])))
	if r.IsError {
		t.Fatalf("create_chunk: %s", r.Text)
	}
	return asStr(c["id"])
}

func chunkTagsOf(t *testing.T, d *Document, ctx context.Context, scope, id string) string {
	t.Helper()
	key, _, err := d.resolveScope(ctx, scope)
	if err != nil {
		t.Fatal(err)
	}
	tags, err := d.listChunkTags(ctx, key, id)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(tags, ",")
}

// assertFailedBodyWriteRestoresTheTags: update_chunk replaced the chunk's tags in its
// claim's transaction, then its body write failed. The undo puts the old tags back,
// with the revision, so the chunk reads as it was before the call.
func assertFailedBodyWriteRestoresTheTags(t *testing.T, d *Document, ctx context.Context) {
	id := taggedChunk(t, d, ctx)
	failingUpdate(t, d, ctx, "from the failed update", map[string]any{"op": "update_chunk", "scope": "user", "id": id, "revision": 1,
		"tags": []string{"new"}, "body": "from the failed update"}, nil)
	if got := chunkTagsOf(t, d, ctx, "user", id); got != "old" {
		t.Errorf("tags = %q, want %q (the failed update's tags undone)", got, "old")
	}
}

func TestUpdateChunk_AFailedBodyWriteRestoresTheTags(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	assertFailedBodyWriteRestoresTheTags(t, d, ctx)
}

func TestUpdateChunk_AFailedBodyWriteRestoresTheTagsPostgres(t *testing.T) {
	d, ctx := pgDocumentOrSkip(t)
	assertFailedBodyWriteRestoresTheTags(t, d, ctx)
}

// TestUpdateChunk_RollbackLeavesANewerWritersTagsAlone: a tag write that takes no
// lease and moves no revision lands between the claim and the failing body write. The
// chunk's tags are no longer the set the update wrote, so the undo leaves them alone.
func TestUpdateChunk_RollbackLeavesANewerWritersTagsAlone(t *testing.T) {
	d, ctx, _ := documentFixture(t)
	key, _, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatal(err)
	}
	id := taggedChunk(t, d, ctx)
	failingUpdate(t, d, ctx, "from the failed update", map[string]any{"op": "update_chunk", "scope": "user", "id": id, "revision": 1,
		"tags": []string{"new"}, "body": "from the failed update"}, func() {
		if err := d.exec(ctx, key, `INSERT INTO chunk_tags (chunk_id, tag) VALUES (?, ?)`, id, "other"); err != nil {
			t.Errorf("tag: %v", err)
		}
	})
	if got := chunkTagsOf(t, d, ctx, "user", id); got != "new,other" {
		t.Errorf("tags = %q, want %q (a newer writer's tags are never rolled back)", got, "new,other")
	}
}

// assertFailedBodyWriteLeavesTheSubtreeUnretired: the operator retires an ontology entry
// and, in the same call, writes its fields; the body write fails. The undo un-retires
// the entry and the descendants the cascade retired, at their old revisions.
func assertFailedBodyWriteLeavesTheSubtreeUnretired(t *testing.T, f *retiredFixture, hook func(child string)) (entry, child string) {
	t.Helper()
	entry, child = f.chunk("Risk Management"), f.chunk("outsourcing")
	g := f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": entry})
	fp := f.planFingerprint(entry)
	var h func()
	if hook != nil {
		h = func() { hook(child) }
	}
	failingUpdate(f.t, f.d, f.ctx, "from the failed update", map[string]any{"op": "update_chunk", "scope": "tenant", "id": entry,
		"revision": int(g["revision"].(float64)), "status": memrank.OntologyStatusRetired, "plan_fingerprint": fp,
		"fields": map[string]any{"note": "from the failed update"}}, h)
	return entry, child
}

func checkSubtreeUnretired(t *testing.T, f *retiredFixture) {
	t.Helper()
	childRev := int(f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": f.chunk("outsourcing")})["revision"].(float64))
	entry, child := assertFailedBodyWriteLeavesTheSubtreeUnretired(t, f, nil)
	if s := f.status(entry); s != "" {
		t.Errorf("entry status = %q, want it unretired", s)
	}
	got := f.must(map[string]any{"op": "get_chunk", "scope": "tenant", "id": child})
	if s, _ := got["status"].(string); s != "" || int(got["revision"].(float64)) != childRev {
		t.Errorf("child = status %q revision %v, want status \"\" revision %d (the failed retire's cascade undone)", s, got["revision"], childRev)
	}
}

func TestUpdateChunk_AFailedBodyWriteLeavesTheSubtreeUnretired(t *testing.T) {
	checkSubtreeUnretired(t, newRetiredFixture(t))
}

func TestUpdateChunk_AFailedBodyWriteLeavesTheSubtreeUnretiredPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	checkSubtreeUnretired(t, &retiredFixture{t: t, d: d, ctx: operatorCtx(installTenantOntology(t, d, base, retiredOntologyMD, memrank.OntologyConfirmedStatus))})
}

// TestUpdateChunk_RollbackLeavesANewerRevisionOfADescendantAlone: a writer moves a
// descendant past the revision the cascade gave it before the failing body write.
// The undo is guarded per descendant, so that one keeps the newer writer's state.
func TestUpdateChunk_RollbackLeavesANewerRevisionOfADescendantAlone(t *testing.T) {
	f := newRetiredFixture(t)
	key := mustTenantKey(t, f.d, f.ctx)
	entry, child := assertFailedBodyWriteLeavesTheSubtreeUnretired(t, f, func(child string) {
		if err := f.d.exec(f.ctx, key, `UPDATE chunks SET revision = revision + 1 WHERE id = ?`, child); err != nil {
			t.Errorf("bump: %v", err)
		}
	})
	if s := f.status(entry); s != "" {
		t.Errorf("entry status = %q, want it unretired", s)
	}
	if s := f.status(child); s != memrank.OntologyStatusRetired {
		t.Errorf("child status = %q, want it left retired (a newer revision is never rolled back)", s)
	}
}
