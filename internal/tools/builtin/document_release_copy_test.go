package builtin

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IB P3 — copy_documents from_release: live documents written from what a release
// recorded, with copy_documents' refusals and bound.

// refusedCodes is a copy answer's refusals, document id → code.
func refusedCodes(out map[string]any) map[string]string {
	codes := map[string]string{}
	refused, _ := out["refused"].([]any)
	for _, r := range refused {
		m := r.(map[string]any)
		codes[asStr(m["document_id"])] = asStr(m["code"])
	}
	return codes
}

// TestDocumentReleaseCopy_WritesTheRecordedStateAsNewLiveDocuments: a copy from a
// release writes the documents as the release recorded them — the body edited since,
// the chunk added since left out, the document deleted since included, its tags, its
// image and the statement between members — under new ids at the recorded names,
// each chunk starting at revision 1 with one history entry, and the root records the
// release it came from.
func TestDocumentReleaseCopy_WritesTheRecordedStateAsNewLiveDocuments(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseAllScopes(base)
		tkey, _, err := d.resolveScope(ctx, "tenant")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := d.docSQL().DropScope(context.Background(), tkey); err != nil {
			t.Fatalf("DropScope (stale tenant): %v", err)
		}
		t.Cleanup(func() { _, _ = d.docSQL().DropScope(context.Background(), tkey) })
		s := seedCopyDocs(t, d, ctx)
		// bytea is where a string-typed write would corrupt the bytes.
		png := []byte{0x89, 'P', 'N', 'G', 0x00, 0xff, 0xfe, 0x01, '\\', 'x'}
		img := copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.guideDoc+`","title":"Diagram"}`)
		copyExec(t, d, ctx, `{"op":"set_asset","scope":"user","id":"`+asStr(img["id"])+`","media_type":"image/png","data":"`+base64.StdEncoding.EncodeToString(png)+`"}`)
		rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"approved"}`)
		recorded := map[string]string{}
		for _, doc := range []string{s.planDoc, s.guideDoc} {
			recorded[doc] = releaseExport(t, d, ctx, rel.ID, doc, false)
		}

		copyExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+s.planChunk+`","revision":2,"body":"a third draft"}`)
		copyExec(t, d, ctx, `{"op":"create_chunk","scope":"user","document_id":"`+s.planDoc+`","title":"Later","body":"added after the take"}`)
		copyExec(t, d, ctx, `{"op":"delete_document","scope":"user","id":"`+s.guideDoc+`"}`)

		out := copyExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":"`+rel.ID+`","dry_run":false}`)
		if refused, _ := out["refused"].([]any); len(refused) != 0 {
			t.Fatalf("nothing should be refused: %v", out)
		}
		if r, _ := out["from_release"].(map[string]any); r == nil || r["id"] != rel.ID {
			t.Errorf("the answer does not name the release: %v", out)
		}
		plan, guide := copiedID(t, out, s.planDoc), copiedID(t, out, s.guideDoc)
		if plan == "" || plan == s.planDoc || guide == "" || guide == s.guideDoc {
			t.Fatalf("a copy mints new ids: plan %q guide %q", plan, guide)
		}
		for _, c := range []struct{ src, dst, path string }{{s.planDoc, plan, "/proj/rfcs/plan"}, {s.guideDoc, guide, "/proj/docs/guide"}} {
			if got := cleanExport(t, d, ctx, "tenant", c.dst); got != recorded[c.src] {
				t.Errorf("the copy of %s is not the recorded state:\n--- recorded\n%s\n--- copy\n%s", c.src, recorded[c.src], got)
			}
			if got := copyExec(t, d, ctx, `{"op":"get_document","scope":"tenant","path":"`+c.path+`"}`); asStr(got["document_id"]) != c.dst {
				t.Errorf("%s in the tenant scope names %v, want the copy %s", c.path, got["document_id"], c.dst)
			}
		}
		edges := copyExec(t, d, ctx, `{"op":"get_edges","scope":"tenant","document_id":"`+plan+`","direction":"out"}`)
		if list, _ := edges["edges"].([]any); len(list) != 1 || list[0].(map[string]any)["to_document_id"] != guide {
			t.Errorf("the statement between the members should join the copies: %v", edges)
		}
		tags := copyExec(t, d, ctx, `{"op":"list_tags","scope":"tenant","document_id":"`+plan+`"}`)
		if b, _ := json.Marshal(tags); !strings.Contains(string(b), "area/plans") {
			t.Errorf("the recorded tags should come along: %v", tags)
		}
		if _, data, ok := d.readAssetRow(ctx, tkey, chunkTitled(t, d, ctx, "tenant", guide, "Diagram")); !ok || string(data) != string(png) {
			t.Errorf("the recorded image bytes should come across unchanged: ok=%v bytes=%v", ok, data)
		}
		part := chunkTitled(t, d, ctx, "tenant", plan, "Plan part")
		c := copyExec(t, d, ctx, `{"op":"get_chunk","scope":"tenant","id":"`+part+`"}`)
		if asInt(c["revision"]) != 1 || c["body"] != "the second draft of the plan" {
			t.Errorf("the copied chunk = %v, want revision 1 with the recorded body", c)
		}
		if revs, _ := copyExec(t, d, ctx, `{"op":"history","scope":"tenant","id":"`+part+`"}`)["revisions"].([]any); len(revs) != 1 {
			t.Errorf("revisions are not carried: the copy's history should hold revision 1 only, got %v", revs)
		}
		pc := copyExec(t, d, ctx, `{"op":"get_document","scope":"tenant","id":"`+plan+`"}`)
		root := copyExec(t, d, ctx, `{"op":"get_chunk","scope":"tenant","id":"`+asStr(pc["root_chunk_id"])+`"}`)
		from, _ := root["fields"].(map[string]any)["copied_from"].(map[string]any)
		if from["scope"] != "user" || from["document_id"] != s.planDoc || from["release_id"] != rel.ID {
			t.Errorf("the copy's root should record the release it came from, got %v", root["fields"])
		}
		// The source scope is as it was: the release, and the live plan's later edit.
		if got := copyExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+s.planChunk+`"}`); got["body"] != "a third draft" {
			t.Errorf("the copy changed the source: %v", got)
		}
	})
}

// TestDocumentReleaseCopy_DryRunIsTheDefaultAndWritesNothing: without dry_run false,
// the answer reports what would be copied and the target stays empty.
func TestDocumentReleaseCopy_DryRunIsTheDefaultAndWritesNothing(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseAllScopes(base)
	s := seedCopyDocs(t, d, ctx)
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
	out := copyExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":"`+rel.ID+`"}`)
	if out["dry_run"] != true {
		t.Errorf("dry_run should default to true: %v", out)
	}
	counts, _ := out["counts"].(map[string]any)
	if asInt(counts["documents"]) != 2 || asInt(counts["statements"]) != 1 {
		t.Errorf("a dry run should count two documents and one statement: %v", out)
	}
	if _, r := docExec(t, d, ctx, `{"op":"get_document","scope":"tenant","path":"/proj/rfcs/plan"}`); !r.IsError {
		t.Errorf("a dry run wrote the plan into the tenant scope")
	}
	if n := countIn(t, d, ctx, scopeKeyOf(t, d, ctx, "tenant"), `SELECT count(*) FROM documents`); n != 0 {
		t.Errorf("a dry run wrote %d document(s)", n)
	}
	_ = s
}

// TestDocumentReleaseCopy_ErasedDocumentIsRefusedAndNoErasedTextIsWritten (RFC IB §3.6):
// a document a purge redacted from the release is refused as erased, never written as
// live [erased] content, and the statement joining it to a member stays behind.
func TestDocumentReleaseCopy_ErasedDocumentIsRefusedAndNoErasedTextIsWritten(t *testing.T) {
	statementsBothTiers(t, func(t *testing.T, d *Document, base context.Context) {
		ctx := releaseAllScopes(base)
		tkey := scopeKeyOf(t, d, ctx, "tenant")
		if _, err := d.docSQL().DropScope(context.Background(), tkey); err != nil {
			t.Fatalf("DropScope (stale tenant): %v", err)
		}
		t.Cleanup(func() { _, _ = d.docSQL().DropScope(context.Background(), tkey) })
		s := seedReleaseErasure(t, d, ctx, "user")
		copyExec(t, d, tools.WithCallerTier(ctx, tools.TierOperatorPlane),
			fmt.Sprintf(`{"op":"delete_document","scope":"user","id":%q,"purge":true,"purge_releases":true}`, s.subject))

		out := copyExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":"`+s.both.ID+`","dry_run":false}`)
		if code := refusedCodes(out)[s.subject]; code != copyErased {
			t.Fatalf("the erased document is refused as %q, want %q: %v", code, copyErased, out)
		}
		if copiedID(t, out, s.other) == "" {
			t.Fatal("the other document, refused for nothing, should be copied")
		}
		if asInt(out["dangling_count"]) == 0 {
			t.Errorf("the statements joining the erased document should be left behind as dangling: %v", out)
		}
		tkey = scopeKeyOf(t, d, ctx, "tenant")
		if n := countIn(t, d, ctx, tkey, `SELECT count(*) FROM chunks WHERE title = ?`, releaseErasedTitle); n != 0 {
			t.Errorf("%d live chunk(s) titled %s were written", n, releaseErasedTitle)
		}
		if n := countIn(t, d, ctx, tkey, `SELECT count(*) FROM chunk_edge_evidence WHERE quote = ?`, releaseErasedTitle); n != 0 {
			t.Errorf("%d live evidence quote(s) %s were written", n, releaseErasedTitle)
		}
		if n := countIn(t, d, ctx, tkey, `SELECT count(*) FROM documents`); n != 1 {
			t.Errorf("the tenant scope holds %d documents, want the one copy", n)
		}
	})
}

// TestDocumentReleaseCopy_ReleaseTheCallerCannotReadInFullIsMissing (RFC IB §9.2): a
// caller denied a name the release recorded is told there is no such release, and
// nothing is written.
func TestDocumentReleaseCopy_ReleaseTheCallerCannotReadInFullIsMissing(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseAllScopes(base)
	seedCopyDocs(t, d, ctx)
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
	denied := tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.ACL = aclSet(t, authz.Rule{Effect: authz.Deny, Actions: []string{"read"}, Resources: []string{"document:user:/proj/docs/guide"}})
	})
	_, r := docExec(t, d, denied, `{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":"`+rel.ID+`","dry_run":false}`)
	if !r.IsError || !strings.Contains(r.Text, "no such release") {
		t.Fatalf("a release the caller cannot read in full: %s", r.Text)
	}
	if strings.Contains(r.Text, "guide") {
		t.Errorf("the refusal names the hidden document: %s", r.Text)
	}
	if n := countIn(t, d, ctx, scopeKeyOf(t, d, ctx, "tenant"), `SELECT count(*) FROM documents`); n != 0 {
		t.Errorf("a refused copy wrote %d document(s)", n)
	}
}

// TestDocumentReleaseCopy_KeepsEveryCopyDocumentsRefusal: a name the target holds, a
// subject document, an id the release does not hold, a same-scope copy without a
// path_map, a target the caller may not write, and a set past the 500 bound are each
// refused as copy_documents refuses them; the rest is copied.
func TestDocumentReleaseCopy_KeepsEveryCopyDocumentsRefusal(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseAllScopes(base)
	s := seedCopyDocs(t, d, ctx)
	subjectRoot := seedSubjectWithFact(t, d, ctx, "user", "dave", "person:dave", "Dave runs the shop")
	subjectDoc := asStr(copyExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+subjectRoot+`"}`)["document_id"])
	rel := takeDocRelease(t, d, ctx, fmt.Sprintf(`{"op":"take_release","scope":"user","document_ids":[%q,%q,%q],"name":"v1"}`,
		s.planDoc, s.guideDoc, subjectDoc))
	copyExec(t, d, ctx, `{"op":"create_document","scope":"tenant","title":"Taken","path":"/proj/docs/guide"}`)

	out := copyExec(t, d, ctx, fmt.Sprintf(`{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":%q,
		"document_ids":[%q,%q,%q,"nope"],"dry_run":false}`, rel.ID, s.planDoc, s.guideDoc, subjectDoc))
	want := map[string]string{s.guideDoc: copyPathCollision, subjectDoc: copyIsSubject, "nope": copyNotFound}
	codes := refusedCodes(out)
	for id, code := range want {
		if codes[id] != code {
			t.Errorf("document %s: refused as %q, want %q (all: %v)", id, codes[id], code, codes)
		}
	}
	if copiedID(t, out, s.planDoc) == "" {
		t.Error("the plan, refused for nothing, should still be copied")
	}

	if _, r := docExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"user","from_release":"`+rel.ID+`"}`); !r.IsError || !strings.Contains(r.Text, "path_map") {
		t.Errorf("a same-scope copy without path_map: %s", r.Text)
	}
	noTenant := tools.UpdateRunPolicy(base, func(p *tools.RunPolicy) {
		p.Release = tools.ReleasePolicyValue{Scopes: []string{"user"}}
	})
	if _, r := docExec(t, d, noTenant, `{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":"`+rel.ID+`","dry_run":false}`); !r.IsError {
		t.Errorf("a copy into a scope the caller may not write was accepted: %s", r.Text)
	}
	if _, r := docExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":"`+rel.ID+`","under_path":"/proj"}`); !r.IsError || r.Error.Category != tools.CategoryValidation {
		t.Errorf("under_path with from_release: want a validation refusal, got %s", r.Text)
	}
	ids := make([]string, copyMaxDocuments+1)
	for i := range ids {
		ids[i] = fmt.Sprintf("%032x", i)
	}
	raw, _ := json.Marshal(ids)
	if _, r := docExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"tenant","from_release":"`+rel.ID+`","document_ids":`+string(raw)+`}`); !r.IsError || !strings.Contains(r.Text, fmt.Sprint(copyMaxDocuments)) {
		t.Errorf("a set past the bound: %s", r.Text)
	}
}

// TestDocumentReleaseCopy_SameScopeWithAPathMapForksTheMark: a copy into the scope the
// release was taken in, under new names, is the fork from a mark; the originals keep
// their names and bodies.
func TestDocumentReleaseCopy_SameScopeWithAPathMapForksTheMark(t *testing.T) {
	d, base, _ := documentFixture(t)
	ctx := releaseAllScopes(base)
	s := seedCopyDocs(t, d, ctx)
	rel := takeDocRelease(t, d, ctx, `{"op":"take_release","scope":"user","under_path":"/proj","name":"v1"}`)
	copyExec(t, d, ctx, `{"op":"update_chunk","scope":"user","id":"`+s.planChunk+`","revision":2,"body":"a third draft"}`)
	out := copyExec(t, d, ctx, `{"op":"copy_documents","scope":"user","to_scope":"user","from_release":"`+rel.ID+`",
		"path_map":{"/proj":"/fork"},"dry_run":false}`)
	fork := copyExec(t, d, ctx, `{"op":"get_document","scope":"user","path":"/fork/rfcs/plan"}`)
	if asStr(fork["document_id"]) != copiedID(t, out, s.planDoc) {
		t.Fatalf("/fork/rfcs/plan = %v, want the copy", fork)
	}
	part := chunkTitled(t, d, ctx, "user", asStr(fork["document_id"]), "Plan part")
	if got := copyExec(t, d, ctx, `{"op":"get_chunk","scope":"user","id":"`+part+`"}`); got["body"] != "the second draft of the plan" {
		t.Errorf("the fork's body = %v, want the recorded one", got["body"])
	}
	if got := copyExec(t, d, ctx, `{"op":"get_document","scope":"user","path":"/proj/rfcs/plan"}`); asStr(got["document_id"]) != s.planDoc {
		t.Errorf("the original lost its name: %v", got)
	}
}
