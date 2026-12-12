package builtin

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HW P2: restore_document undoes one delete, list_deleted shows what is still
// restorable. Each case runs on sqlite and (with LOOMCYCLE_TEST_SQLMEM_PG_DSN)
// postgres.

// restoreOperator is the operator's own off-run call.
func restoreOperator(ctx context.Context) context.Context {
	return tools.WithCallerTier(ctx, tools.TierOperatorPlane)
}

func mustDoc(t *testing.T, d *Document, ctx context.Context, body string) map[string]any {
	t.Helper()
	out, r := docExec(t, d, ctx, body)
	if r.IsError {
		t.Fatalf("%s: %s", body, r.Text)
	}
	return out
}

// TestRestoreDocument_BringsBackRowsNameTagsAndKey: a restored document reads
// as before the delete — its chunks, tags, revision log, Path name and the
// natural key of its fact.
func TestRestoreDocument_BringsBackRowsNameTagsAndKey(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Back Doc", "/hw/back")
		c := histCreateChunk(t, d, ctx, doc, "", "Back Section", "back body")
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"add_tags","scope":"user","id":%q,"tags":["hw-back"]}`, c))
		fact := mustDoc(t, d, ctx, `{"op":"upsert_chunk","scope":"user","document_id":"`+doc+`",
			"natural_key":"memory/fact/hw-back","title":"HW back fact","body":"A fact.","type":"fact","subject":"HW"}`)["id"].(string)
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc))

		out := mustDoc(t, d, restoreOperator(ctx), fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, doc))
		if out["restored"] != true {
			t.Fatalf("restore answered %v", out)
		}
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, doc))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, c))
		if got := mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"history","scope":"user","id":%q}`, c)); len(got["revisions"].([]any)) == 0 {
			t.Errorf("the revision log did not come back")
		}
		if tags := mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"list_tags","scope":"user","id":%q}`, c)); !strings.Contains(fmt.Sprint(tags), "hw-back") {
			t.Errorf("tags did not come back: %v", tags)
		}
		key, _ := softUserKey(t, d, ctx)
		if _, err := d.Store.DirentGet(ctx, direntTenant(ctx), key.Scope, direntScopeID(key), "/hw/", "back"); err != nil {
			t.Errorf("the Path name did not come back: %v", err)
		}
		// The key is the fact's again: an upsert of it updates the same chunk.
		again := mustDoc(t, d, ctx, `{"op":"upsert_chunk","scope":"user","document_id":"`+doc+`",
			"natural_key":"memory/fact/hw-back","title":"HW back fact","body":"A fact, again.","type":"fact","subject":"HW"}`)["id"].(string)
		if again != fact {
			t.Errorf("the restored fact's key went to %s, want the restored chunk %s", again, fact)
		}
	})
}

// TestRestoreDocument_RefusesANameOrKeyTakenMeanwhile: what another document
// took since the delete is named in the refusal, and nothing changes; a new
// path restores under that name instead.
func TestRestoreDocument_RefusesANameOrKeyTakenMeanwhile(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		op := restoreOperator(ctx)
		doc := histCreateDocument(t, d, ctx, "Named Doc", "/hw/named")
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc))
		histCreateDocument(t, d, ctx, "Squatter", "/hw/named")
		_, r := docExec(t, d, op, fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, doc))
		wantRefused(t, r, "name taken", "/hw/named")
		mustDoc(t, d, op, fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q,"path":"/hw/named-restored"}`, doc))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"get_document","scope":"user","id":%q}`, doc))

		facts := newEntityDoc(t, d, ctx)
		up := `{"op":"upsert_chunk","scope":"user","document_id":"` + facts + `",
			"natural_key":"memory/fact/hw-taken","title":"Taken","body":"A fact.","type":"fact","subject":"HW"}`
		first := mustDoc(t, d, ctx, up)["id"].(string)
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, first))
		mustDoc(t, d, ctx, up) // a fresh chunk takes the key
		_, r = docExec(t, d, op, fmt.Sprintf(`{"op":"restore_document","scope":"user","chunk_id":%q}`, first))
		wantRefused(t, r, "key taken", "natural_key", "memory/fact/hw-taken")
		k, _ := softUserKey(t, d, ctx)
		if gone, _ := d.chunkDeleted(ctx, k, first); !gone {
			t.Errorf("a refused restore brought the chunk back")
		}
	})
}

// TestRestoreDocument_ChunkSubtreeLeavesAnEarlierDeleteDeleted: restoring a
// chunk brings back what that delete marked, not a descendant deleted before.
func TestRestoreDocument_ChunkSubtreeLeavesAnEarlierDeleteDeleted(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		doc := histCreateDocument(t, d, ctx, "Tree Back", "/hw/tree-back")
		parent := histCreateChunk(t, d, ctx, doc, "", "Parent", "p")
		child := histCreateChunk(t, d, ctx, doc, parent, "Child", "c")
		early := histCreateChunk(t, d, ctx, doc, parent, "Early", "e")
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, early))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, parent))
		out := mustDoc(t, d, restoreOperator(ctx), fmt.Sprintf(`{"op":"restore_document","scope":"user","chunk_id":%q}`, parent))
		if n := int(out["chunks_restored"].(float64)); n != 2 {
			t.Errorf("chunks_restored = %d, want 2 (parent and child)", n)
		}
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, child))
		if _, r := docExec(t, d, ctx, fmt.Sprintf(`{"op":"get_chunk","scope":"user","id":%q}`, early)); !r.IsError {
			t.Errorf("the chunk deleted earlier came back with its parent")
		}
	})
}

// TestRestoreDocument_WhoMayRestore: a run needs restore_scopes for the scope; a
// run in no_delete or read mode is refused whatever its grant; off-run, the
// scope's owner and the operator may, another member may not.
func TestRestoreDocument_WhoMayRestore(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		del := func(title string) string {
			doc := histCreateDocument(t, d, ctx, title, "/hw/who-"+strings.ToLower(strings.ReplaceAll(title, " ", "-")))
			mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, doc))
			return doc
		}
		restore := func(c context.Context, doc string) (map[string]any, tools.Result) {
			return docExec(t, d, c, fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, doc))
		}
		run := tools.WithRunID(ctx, "run-hw-restore")
		granted := tools.UpdateRunPolicy(run, func(rp *tools.RunPolicy) { rp.Restore = tools.RestorePolicyValue{Scopes: []string{"user"}} })

		doc := del("Run Doc")
		_, r := restore(run, doc)
		wantRefused(t, r, "run without a grant", "restore grant")
		_, r = restore(tools.UpdateRunPolicy(run, func(rp *tools.RunPolicy) { rp.Restore = tools.RestorePolicyValue{Scopes: []string{"tenant"}} }), doc)
		wantRefused(t, r, "run granted another scope", "restore grant")
		_, r = restore(noDeleteMode(granted, "Document"), doc)
		wantRefused(t, r, "run in no_delete mode")
		_, r = restore(readMode(granted, "Document"), doc)
		wantRefused(t, r, "run in read mode")
		if _, r = restore(granted, doc); r.IsError {
			t.Fatalf("a run holding restore_scopes [user]: %s", r.Text)
		}

		doc = del("Member Doc")
		other := auth.WithPrincipal(tools.WithCallerTier(ctx, tools.TierMember), auth.Principal{Subject: "someone-else", TenantID: tools.RunIdentity(ctx).TenantID})
		_, r = restore(other, doc)
		wantRefused(t, r, "another member", "owner")
		owner := auth.WithPrincipal(tools.WithCallerTier(ctx, tools.TierMember), auth.Principal{Subject: tools.RunIdentity(ctx).UserID, TenantID: tools.RunIdentity(ctx).TenantID})
		if _, r = restore(owner, doc); r.IsError {
			t.Fatalf("the scope's owner off-run: %s", r.Text)
		}
	})
}

// TestRestoreDocument_BringsBackWhatTheDeleteExpired (designer's choice, for the
// owner to confirm): a relation the delete expired because no live fact stated
// it, and a fact it marked source-gone, come back; a relation that ended for
// another reason before stays ended.
func TestRestoreDocument_BringsBackWhatTheDeleteExpired(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		dave := subjectNode(t, d, ctx, "Dave")
		shop := subjectNode(t, d, ctx, "Shop")
		cafe := subjectNode(t, d, ctx, "Cafe")
		facts := mustDoc(t, d, ctx, `{"op":"create_document","scope":"user","title":"Facts"}`)["document_id"].(string)
		up := func(key, body, rel string, about ...string) string {
			return mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"upsert_chunk","scope":"user","document_id":%q,"natural_key":%q,"title":%q,"body":%q,"about_ids":["%s"],"relation":%q}`,
				facts, key, body, body, strings.Join(about, `","`), rel))["id"].(string)
		}
		works := up("memory/fact/works", "Dave works at the shop.", "works_at", dave, shop)
		knows := up("memory/fact/knows", "Dave knows the cafe.", "knows", dave, cafe)
		// "knows" ends now, by its fact's own delete, and is not restored with the shop fact.
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, knows))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, works))
		if got := liveEdgeTargets(t, d, ctx, "user", dave, "works_at"); got[shop] {
			t.Fatalf("fixture: the relation outlived its only fact")
		}
		mustDoc(t, d, restoreOperator(ctx), fmt.Sprintf(`{"op":"restore_document","scope":"user","chunk_id":%q}`, works))
		if got := liveEdgeTargets(t, d, ctx, "user", dave, "works_at"); !got[shop] {
			t.Errorf("the relation the delete expired did not come back: %v", got)
		}
		if got := liveEdgeTargets(t, d, ctx, "user", dave, "knows"); got[cafe] {
			t.Errorf("a relation another delete ended came back with this restore: %v", got)
		}

		// source-gone: a fact derived from a passage; deleting the passage marks it,
		// restoring the passage clears it.
		passage, factsDoc, passageDoc := bridgeDoc(t, d, ctx)
		fact := mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"upsert_chunk","scope":"user","document_id":%q,"natural_key":"memory/leave","title":"25 days","body":"Staff get 25 days.",
			"source_chunk_id":%q,"char_start":13,"char_end":41}`, factsDoc, passage))["id"].(string)
		key, _, _ := d.resolveScope(ctx, "user")
		gone := func() int {
			res, err := d.query(ctx, key, `SELECT source_gone FROM chunk_memory_meta WHERE chunk_id = ?`, fact)
			if err != nil || len(res.Rows) != 1 {
				t.Fatalf("fact meta: %v %v", res, err)
			}
			return asInt(res.Rows[0][0])
		}
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, passageDoc))
		if gone() != 1 {
			t.Fatalf("fixture: the fact is not marked source-gone after its passage was deleted")
		}
		mustDoc(t, d, restoreOperator(ctx), fmt.Sprintf(`{"op":"restore_document","scope":"user","id":%q}`, passageDoc))
		if gone() != 0 {
			t.Errorf("restoring the passage left the fact marked source-gone")
		}
	})
}

// TestListDeleted_ShowsWhatIsRestorableAndUntilWhen: the deleted document, and a
// chunk deleted in a live document (the top of its subtree only), each with the
// end of its window.
func TestListDeleted_ShowsWhatIsRestorableAndUntilWhen(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		gone := histCreateDocument(t, d, ctx, "Listed Doc", "/hw/listed")
		live := histCreateDocument(t, d, ctx, "Live Listed", "/hw/live-listed")
		top := histCreateChunk(t, d, ctx, live, "", "Top", "t")
		histCreateChunk(t, d, ctx, live, top, "Below", "b")
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, gone))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, top))
		out := mustDoc(t, d, ctx, `{"op":"list_deleted","scope":"user"}`)
		docs, _ := out["documents"].([]any)
		if len(docs) != 1 || docs[0].(map[string]any)["document_id"] != gone {
			t.Fatalf("documents = %v, want the one deleted document", docs)
		}
		dd := docs[0].(map[string]any)
		if dd["restorable_until"].(float64) <= dd["deleted_at"].(float64) || !strings.Contains(fmt.Sprint(dd["paths"]), "/hw/listed") {
			t.Errorf("document entry %v: want its path and a window end after the delete", dd)
		}
		chunks, _ := out["chunks"].([]any)
		if len(chunks) != 1 || chunks[0].(map[string]any)["chunk_id"] != top {
			t.Errorf("chunks = %v, want only the top of the deleted subtree", chunks)
		}
		if int(out["retention_days"].(float64)) != 30 {
			t.Errorf("retention_days = %v, want the default 30", out["retention_days"])
		}
	})
}

// Q8: deleted rows count against the scope's quota until swept, so the list
// says how much each deletion holds — its chunks and the bytes of their stored
// text and revisions — and the total, for the "Recently deleted" view.
func TestListDeleted_ReportsTheSpaceEachDeletionHolds(t *testing.T) {
	deletedBothTiers(t, func(t *testing.T, d *Document, ctx context.Context) {
		gone := histCreateDocument(t, d, ctx, "Held Doc", "/hw/held")
		histCreateChunk(t, d, ctx, gone, "", "Part", strings.Repeat("x", 500))
		live := histCreateDocument(t, d, ctx, "Held Live", "/hw/held-live")
		top := histCreateChunk(t, d, ctx, live, "", "Top", strings.Repeat("y", 300))
		histCreateChunk(t, d, ctx, live, top, "Below", strings.Repeat("z", 200))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q}`, gone))
		mustDoc(t, d, ctx, fmt.Sprintf(`{"op":"delete_chunk","scope":"user","id":%q}`, top))
		out := mustDoc(t, d, ctx, `{"op":"list_deleted","scope":"user"}`)
		doc := out["documents"].([]any)[0].(map[string]any)
		if n, _ := doc["chunk_count"].(float64); n < 2 {
			t.Errorf("document chunk_count = %v, want its root and its part", doc["chunk_count"])
		}
		if b, _ := doc["held_bytes"].(float64); b < 500 {
			t.Errorf("document held_bytes = %v, want at least the 500-byte part", doc["held_bytes"])
		}
		ch := out["chunks"].([]any)[0].(map[string]any)
		if n, _ := ch["chunk_count"].(float64); n != 2 {
			t.Errorf("subtree chunk_count = %v, want the top and the one below it", ch["chunk_count"])
		}
		if b, _ := ch["held_bytes"].(float64); b < 500 {
			t.Errorf("subtree held_bytes = %v, want at least its 500 bytes of text", ch["held_bytes"])
		}
		total, _ := out["held_bytes"].(float64)
		if total != doc["held_bytes"].(float64)+ch["held_bytes"].(float64) {
			t.Errorf("total held_bytes = %v, want the sum of the entries", out["held_bytes"])
		}
	})
}
