package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HW P1b: a caller's delete marks rows deleted; the operator's purge and the
// runtime's internal removals remove them. Each case runs on sqlite and (with
// LOOMCYCLE_TEST_SQLMEM_PG_DSN) postgres.

func softUserKey(t *testing.T, d *Document, ctx context.Context) (sqlmem.ScopeKey, store.MemoryScope) {
	t.Helper()
	key, mscope, err := d.resolveScope(ctx, "user")
	if err != nil {
		t.Fatalf("resolveScope: %v", err)
	}
	return key, mscope
}

// softCount counts rows of stmt (a SELECT count(*)) in the user scope.
func softCount(t *testing.T, d *Document, ctx context.Context, stmt string, args ...any) int {
	t.Helper()
	key, _ := softUserKey(t, d, ctx)
	res, err := d.query(ctx, key, stmt, args...)
	if err != nil {
		t.Fatalf("%s: %v", stmt, err)
	}
	n, _ := asInt64(res.Rows[0][0])
	return int(n)
}

func softBodyHeld(t *testing.T, d *Document, ctx context.Context, chunkID string) bool {
	t.Helper()
	key, mscope := softUserKey(t, d, ctx)
	_, err := d.Store.MemoryGet(ctx, direntTenant(ctx), mscope, docMemScopeID(mscope, key), chunkBodyKey(chunkID))
	return err == nil
}

// TestDocumentSoftDelete_DeleteDocumentMarksRowsKeepsBodiesAndFreesItsName: the
// rows stay, marked; the bodies and tags stay; the Path name is recorded on the row
// and removed from the tree, so another document may take it.
func TestDocumentSoftDelete_DeleteDocumentMarksRowsKeepsBodiesAndFreesItsName(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Soft Doc", "/hw/soft")
		c := histCreateChunk(t, d, ctx, doc, "", "Soft Section", "soft body")
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"add_tags","scope":"user","id":%q,"tags":["hw-kept"]}`, c)); r.IsError {
			t.Fatalf("add_tags: %s", r.Text)
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc)); r.IsError {
			t.Fatalf("delete_document: %s", r.Text)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ? AND deleted_at IS NOT NULL AND deleted_paths LIKE '%/hw/soft%'`, doc); n != 1 {
			t.Errorf("document row marked with its path: %d rows, want 1", n)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunks WHERE document_id = ? AND deleted_at IS NULL`, doc); n != 0 {
			t.Errorf("%d chunks of the deleted document still live", n)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunk_tags WHERE chunk_id = ?`, c); n != 1 {
			t.Errorf("chunk tags kept: %d, want 1", n)
		}
		if !softBodyHeld(t, d, ctx, c) {
			t.Errorf("the deleted chunk's body is gone; a restore needs it")
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, doc)); !r.IsError {
			t.Errorf("get_document on a deleted document succeeded")
		}
		// The name is free: a new document takes it.
		again := histCreateDocument(t, d, ctx, "Soft Doc Again", "/hw/soft")
		if again == doc {
			t.Fatalf("the new document reused the deleted one's id")
		}
	})
}

// TestDocumentSoftDelete_DeleteFromARunAndOffRunBothMark: the caller's plane does
// not change what a delete does; only purge (the operator's) removes.
func TestDocumentSoftDelete_DeleteFromARunAndOffRunBothMark(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		for name, cctx := range map[string]context.Context{
			"run":      tools.WithRunID(ctx, "run-hw-1"),
			"member":   tools.WithCallerTier(ctx, tools.TierMember),
			"operator": tools.WithCallerTier(ctx, tools.TierOperatorPlane),
		} {
			doc := histCreateDocument(t, d, ctx, "Plane "+name, "/hw/plane-"+name)
			if _, r := docExec(t, d, cctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc)); r.IsError {
				t.Fatalf("%s: delete_document: %s", name, r.Text)
			}
			if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ? AND deleted_at IS NOT NULL`, doc); n != 1 {
				t.Errorf("%s: document not marked (%d rows)", name, n)
			}
		}
	})
}

// TestDocumentSoftDelete_PurgeIsTheOperatorsOffRunAndRemovesAtOnce: purge from a
// run or a member is refused and removes nothing; the operator's purge removes the
// rows and the bodies.
func TestDocumentSoftDelete_PurgeIsTheOperatorsOffRunAndRemovesAtOnce(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Purge Doc", "/hw/purge")
		c := histCreateChunk(t, d, ctx, doc, "", "Purge Section", "purge body")
		for name, cctx := range map[string]context.Context{
			"run":    tools.WithRunID(ctx, "run-hw-2"),
			"member": tools.WithCallerTier(ctx, tools.TierMember),
		} {
			if _, r := docExec(t, d, cctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true}`, doc)); !r.IsError {
				t.Errorf("%s: purge accepted", name)
			}
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ? AND deleted_at IS NULL`, doc); n != 1 {
			t.Fatalf("a refused purge changed the document (%d live rows)", n)
		}
		op := tools.WithCallerTier(ctx, tools.TierOperatorPlane)
		if _, r := docExec(t, d, op, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true}`, doc)); r.IsError {
			t.Fatalf("operator purge: %s", r.Text)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ?`, doc); n != 0 {
			t.Errorf("purge left the document row")
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunks WHERE document_id = ?`, doc); n != 0 {
			t.Errorf("purge left %d chunk rows", n)
		}
		if softBodyHeld(t, d, ctx, c) {
			t.Errorf("purge left the chunk's body")
		}
	})
}

// TestDocumentSoftDelete_InternalRemovalStaysHard: a delete the runtime makes
// itself (withHardRemoval) removes the rows, as before soft delete (RFC HW Q11).
func TestDocumentSoftDelete_InternalRemovalStaysHard(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Internal Doc", "/hw/internal")
		c := histCreateChunk(t, d, ctx, doc, "", "Internal Section", "internal body")
		if _, r := docExec(t, d, withHardRemoval(ctx), fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, c)); r.IsError {
			t.Fatalf("delete_chunk: %s", r.Text)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunks WHERE id = ?`, c); n != 0 {
			t.Errorf("an internal delete_chunk left the row")
		}
		if _, r := docExec(t, d, withHardRemoval(ctx), fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc)); r.IsError {
			t.Fatalf("delete_document: %s", r.Text)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ?`, doc); n != 0 {
			t.Errorf("an internal delete_document left the row")
		}
	})
}

// TestDocumentSoftDelete_DeleteChunkMarksTheLiveSubtreeOnly: a subtree's live
// rows take the delete's time; a descendant deleted earlier keeps its own, so a
// restore of the subtree leaves it deleted.
func TestDocumentSoftDelete_DeleteChunkMarksTheLiveSubtreeOnly(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Tree Doc", "/hw/tree")
		parent := histCreateChunk(t, d, ctx, doc, "", "Parent", "p")
		child := histCreateChunk(t, d, ctx, doc, parent, "Child", "c")
		early := histCreateChunk(t, d, ctx, doc, parent, "Early", "e")
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, early)); r.IsError {
			t.Fatalf("delete_chunk early: %s", r.Text)
		}
		key, _ := softUserKey(t, d, ctx)
		res, err := d.query(ctx, key, `SELECT deleted_at FROM chunks WHERE id = ?`, early)
		if err != nil {
			t.Fatal(err)
		}
		earlyAt, _ := asInt64(res.Rows[0][0])
		out, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, parent))
		if r.IsError {
			t.Fatalf("delete_chunk parent: %s", r.Text)
		}
		if got := int(out["cascade_deleted_descendants"].(float64)); got != 1 {
			t.Errorf("cascade_deleted_descendants = %d, want 1 (the live child)", got)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunks WHERE id IN (?, ?) AND deleted_at IS NOT NULL`, parent, child); n != 2 {
			t.Errorf("parent and child marked: %d, want 2", n)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunks WHERE id = ? AND deleted_at = ?`, early, earlyAt); n != 1 {
			t.Errorf("the earlier-deleted chunk's time changed")
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM documents WHERE id = ? AND deleted_at IS NULL`, doc); n != 1 {
			t.Errorf("deleting a chunk marked its document")
		}
	})
}

// TestDocumentSoftDelete_NaturalKeyIsFreedForAFreshFact: a deleted fact's natural
// key moves aside, so writing the same key again makes a new, live chunk rather
// than writing into the hidden one (RFC HW Q10).
func TestDocumentSoftDelete_NaturalKeyIsFreedForAFreshFact(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := newEntityDoc(t, d, ctx)
		upsert := `{"op":"upsert_chunk","scope":"user","document_id":"` + doc + `",
			"natural_key":"memory/fact/hw-key","title":"HW fact","body":"A fact.","type":"fact","subject":"HW"}`
		out, r := docExec(t, d, ctx, upsert)
		if r.IsError {
			t.Fatalf("upsert_chunk: %s", r.Text)
		}
		first := asStr(out["id"])
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, first)); r.IsError {
			t.Fatalf("delete_chunk: %s", r.Text)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunk_memory_meta WHERE chunk_id = ? AND natural_key IS NULL AND deleted_natural_key = 'memory/fact/hw-key'`, first); n != 1 {
			t.Errorf("the deleted fact's key was not moved aside")
		}
		out, r = docExec(t, d, ctx, upsert)
		if r.IsError {
			t.Fatalf("upsert_chunk again: %s", r.Text)
		}
		if again := asStr(out["id"]); again == first || again == "" {
			t.Errorf("upsert of the freed key wrote into %q, want a new chunk (deleted one was %q)", again, first)
		}
	})
}

// TestDocumentSoftDelete_DeadLinkSweeperKeepsADeletedChunksBody: the sweeper
// reaps rows whose chunk is GONE; a deleted chunk is still there, and its body is
// what a restore needs.
func TestDocumentSoftDelete_DeadLinkSweeperKeepsADeletedChunksBody(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Sweep Doc", "/hw/sweep")
		c := histCreateChunk(t, d, ctx, doc, "", "Sweep Section", "sweep body")
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, c)); r.IsError {
			t.Fatalf("delete_chunk: %s", r.Text)
		}
		key, mscope := softUserKey(t, d, ctx)
		rep, err := d.ReconcileDeadLinks(ctx, key, mscope, false)
		if err != nil {
			t.Fatalf("ReconcileDeadLinks: %v", err)
		}
		if rep.Bodies != 0 || rep.Sidecars != 0 {
			t.Errorf("sweeper reaped %d bodies, %d sidecars of a deleted chunk", rep.Bodies, rep.Sidecars)
		}
		if !softBodyHeld(t, d, ctx, c) {
			t.Errorf("the deleted chunk's body was reaped")
		}
	})
}

// TestDocumentSoftDelete_EdgeToADeletedChunkIsHidden: the edge stays, for a
// restore, and no edge read shows it.
func TestDocumentSoftDelete_EdgeToADeletedChunkIsHidden(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Edge Doc", "/hw/edge")
		from := histCreateChunk(t, d, ctx, doc, "", "From", "from body")
		to := histCreateChunk(t, d, ctx, doc, "", "To", "to body")
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"link_chunks","scope":"user","from_id":%q,"to_id":%q,"kind":"cites"}`, from, to)); r.IsError {
			t.Fatalf("link_chunks: %s", r.Text)
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, to)); r.IsError {
			t.Fatalf("delete_chunk: %s", r.Text)
		}
		if n := softCount(t, d, ctx, `SELECT count(*) FROM chunk_edges WHERE from_id = ? AND to_id = ?`, from, to); n != 1 {
			t.Errorf("the edge row was removed; a restore needs it")
		}
		for _, op := range []string{
			fmt.Sprintf(`{"op":"get_edges","scope":"user","document_id":%q}`, doc),
			fmt.Sprintf(`{"op":"backlinks","scope":"user","id":%q}`, to),
			`{"op":"list_statements","scope":"user","status":"asserted"}`,
		} {
			_, r := docExec(t, d, ctx, op)
			if strings.Contains(r.Text, to) && !r.IsError {
				t.Errorf("%s shows the edge to the deleted chunk: %s", op, r.Text)
			}
		}
	})
}

// TestDocumentSoftDelete_SubjectErasureRemovesDeletedRowsForReal: a soft-deleted
// document of the subject is not a restorable copy that survives an erasure. Tier
// 1 drops the subject's SQL Memory database (the deleted rows with it) and the
// subject's user-scope Memory (the kept bodies with it).
func TestDocumentSoftDelete_SubjectErasureRemovesDeletedRowsForReal(t *testing.T) {
	d, ctx, st := documentFixture(t)
	doc := histCreateDocument(t, d, ctx, "Erased Doc", "/hw/erased")
	c := histCreateChunk(t, d, ctx, doc, "", "Erased Section", "erased body")
	if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc)); r.IsError {
		t.Fatalf("delete_document: %s", r.Text)
	}
	if !softBodyHeld(t, d, ctx, c) {
		t.Fatalf("precondition: the deleted chunk's body is kept")
	}
	key, _ := softUserKey(t, d, ctx)
	tenant := tools.RunIdentity(ctx).TenantID
	subject := tools.RunIdentity(ctx).UserID
	svc := &erasure.Service{Store: st, SqlMem: d.SqlMem}
	res, err := svc.Execute(context.Background(), erasure.ExecuteRequest{Tenant: tenant, Subject: subject, Confirm: subject})
	if err != nil {
		t.Fatalf("erasure: %v", err)
	}
	if res.Deleted["sql_memory_scopes"] < 1 {
		t.Errorf("erasure dropped no SQL scope: deleted=%v errors=%v", res.Deleted, res.Errors)
	}
	scopes, err := d.SqlMem.ListScopes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, sk := range scopes {
		if sk.Tenant == key.Tenant && sk.Scope == key.Scope && sk.ScopeID == key.ScopeID {
			t.Errorf("the subject's document plane survived the erasure, deleted rows and all (%+v)", sk)
		}
	}
	if softBodyHeld(t, d, ctx, c) {
		t.Errorf("the deleted chunk's body survived the erasure")
	}
}

// TestDocumentSoftDelete_HistoryTagsAndSnapshotOfADeletedChunkAreHidden: the
// revision log and the tags stay for a restore; history, get_version, list_tags
// and graph_snapshot show none of them.
func TestDocumentSoftDelete_HistoryTagsAndSnapshotOfADeletedChunkAreHidden(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Hist Gone", "/hw/hist-gone")
		c := histCreateChunk(t, d, ctx, doc, "", "Hist Section", "hist secret body")
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"add_tags","scope":"user","id":%q,"tags":["hw-hist-tag"]}`, c)); r.IsError {
			t.Fatalf("add_tags: %s", r.Text)
		}
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, c)); r.IsError {
			t.Fatalf("delete_chunk: %s", r.Text)
		}
		for _, op := range []string{
			fmt.Sprintf(`{"op":"history","scope":"user","id":%q}`, c),
			fmt.Sprintf(`{"op":"get_version","scope":"user","id":%q,"revision":1}`, c),
			fmt.Sprintf(`{"op":"diff","scope":"user","id":%q,"from_revision":1,"to_revision":1}`, c),
			fmt.Sprintf(`{"op":"list_tags","scope":"user","id":%q}`, c),
			`{"op":"list_tags","scope":"user"}`,
			fmt.Sprintf(`{"op":"graph_snapshot","scope":"user","document_ids":[%q]}`, doc),
		} {
			_, r := docExec(t, d, ctx, op)
			if !r.IsError && (strings.Contains(r.Text, c) || strings.Contains(r.Text, "hw-hist-tag") || strings.Contains(r.Text, "hist secret body")) {
				t.Errorf("%s shows the deleted chunk: %.200s", op, r.Text)
			}
		}
	})
}
