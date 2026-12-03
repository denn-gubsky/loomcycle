package builtin

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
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
