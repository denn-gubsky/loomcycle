package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// TestCopyDocuments_SchemeDocumentIsRefused: a scheme document is copied no more than
// the ontology is (RFC FO 3.4a condition 8), for every caller.
func TestCopyDocuments_SchemeDocumentIsRefused(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	out := e.mustDo(t, e.opCtx, `{"op":"copy_documents","scope":"tenant","to_scope":"user","dry_run":false,"document_ids":["`+e.schemeDoc+`"]}`)
	if b, _ := json.Marshal(out); !strings.Contains(string(b), copyIsSchemeDocument) {
		t.Errorf("copy_documents of a scheme document was not refused: %s", b)
	}
	// A proposed entry's @document refuses nothing (only an entry in force is followed).
	body, _ := json.Marshal("@document " + e.other + "\n")
	e.mustDo(t, e.agentCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"hijack","body":`+string(body)+`,"status":"proposed"}`)
	out = e.mustDo(t, e.opCtx, `{"op":"copy_documents","scope":"tenant","to_scope":"user","document_ids":["`+e.other+`"]}`)
	if b, _ := json.Marshal(out); strings.Contains(string(b), copyIsSchemeDocument) {
		t.Errorf("a proposal's @document refused a copy: %s", b)
	}
}

// TestMoveDocuments_SchemeDocumentIsRefused: moving it away would leave the reference
// naming nothing in the tenant scope.
func TestMoveDocuments_SchemeDocumentIsRefused(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	out := e.mustDo(t, e.opCtx, `{"op":"move_documents","scope":"tenant","to_scope":"user","document_ids":["`+e.schemeDoc+`"]}`)
	if b, _ := json.Marshal(out); !strings.Contains(string(b), copyIsSchemeDocument) {
		t.Errorf("move_documents of a scheme document was not refused: %s", b)
	}
	if g, r := e.do(t, e.opCtx, `{"op":"get_document","scope":"tenant","id":"`+e.schemeDoc+`"}`); r.IsError || g["document_id"] != e.schemeDoc {
		t.Errorf("the scheme document left the tenant scope: %s", r.Text)
	}
}

// TestDeleteDocument_ReferencedSchemeDocumentIsRefused: while an entry names it, the
// scheme document is not deleted by anyone, the operator included.
func TestDeleteDocument_ReferencedSchemeDocumentIsRefused(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	_, r := e.do(t, e.opCtx, `{"op":"delete_document","scope":"tenant","id":"`+e.schemeDoc+`"}`)
	if !r.IsError || !strings.Contains(r.Text, schemeDocumentReferencedCode) {
		t.Fatalf("the operator deleted a referenced scheme document: %s", r.Text)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"get_document","scope":"tenant","id":"`+e.schemeDoc+`"}`); r.IsError {
		t.Errorf("the scheme document is gone: %s", r.Text)
	}
	// A document nothing names is deleted as before.
	if _, r := e.do(t, e.opCtx, `{"op":"delete_document","scope":"tenant","id":"`+e.other+`"}`); r.IsError {
		t.Errorf("an ordinary document could not be deleted: %s", r.Text)
	}
}

// TestDocumentPeer_SchemeDocumentIsRefusedForEveryCaller: set_remote and sync on a
// referenced scheme document are refused for the operator too (owner ruling Q4): a
// peer pulled over it would rewrite the concepts past every ontology check.
func TestDocumentPeer_SchemeDocumentIsRefusedForEveryCaller(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	for _, req := range []string{
		`{"op":"set_remote","scope":"tenant","document_id":"` + e.schemeDoc + `","source":"peer","remote_ref":"/x"}`,
		`{"op":"sync","scope":"tenant","document_id":"` + e.schemeDoc + `"}`,
		`{"op":"sync","scope":"tenant","path":"/kb/schemes/file-plan","direction":"push"}`,
	} {
		for _, c := range []struct {
			who string
			ctx context.Context
		}{{"operator", e.opCtx}, {"agent", e.agentCtx}} {
			_, r := e.do(t, c.ctx, req)
			if !r.IsError {
				t.Errorf("%s: %s was allowed", c.who, req)
				continue
			}
			if c.who == "operator" && !strings.Contains(r.Text, schemeDocumentReferencedCode) {
				t.Errorf("%s: %s refused for another reason: %s", c.who, req, r.Text)
			}
		}
	}
}

// TestOntologyGates_SchemeDocumentMeetsTheOntologysRefusals: the refusals that keep an
// operator's write from taking a chunk out of the ontology unguarded (RFC GQ D3) cover
// a scheme document as they cover the main one: no demotion to a proposal, no closing
// (which the retention prune would then delete), no upsert over a live chunk, no
// reimport, no classification.
func TestOntologyGates_SchemeDocumentMeetsTheOntologysRefusals(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	key := mustTenantKey(t, e.d, e.opCtx)

	_, r := e.do(t, e.opCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","status":"proposed","revision":%d}`,
		e.concept, e.revision(t, e.concept)))
	if !r.IsError || !strings.Contains(r.Text, "cannot be made a proposal") {
		t.Errorf("a concept of the scheme document was demoted: %s", r.Text)
	}
	md, _ := json.Marshal("## Compliance\nNew text.\n")
	_, r = e.do(t, e.opCtx, `{"op":"import_md","scope":"tenant","reimport":true,"document_id":"`+e.schemeDoc+`","markdown":`+string(md)+`}`)
	if !r.IsError || !strings.Contains(r.Text, "reimport onto the tenant ontology is refused") {
		t.Errorf("a reimport onto the scheme document went ahead: %s", r.Text)
	}
	if err := e.d.ontologyCloseRefusal(e.opCtx, key, e.concept); err == nil {
		t.Error("a concept of the scheme document may be closed")
	}
	if r := e.d.ontologyUpsertRefusal(e.opCtx, key, e.concept); r == nil {
		t.Error("an upsert may rewrite a concept of the scheme document")
	}
	// The same calls on a document nothing names are not refused.
	out := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.other+`","title":"n","body":"x"}`)
	if err := e.d.ontologyCloseRefusal(e.opCtx, key, out["id"].(string)); err != nil {
		t.Errorf("closing an ordinary chunk was refused: %v", err)
	}
	if r := e.d.ontologyUpsertRefusal(e.opCtx, key, out["id"].(string)); r != nil {
		t.Errorf("an upsert over an ordinary chunk was refused: %s", r.Text)
	}

	// classify asks a confirmed ontology, so confirm it first.
	e.mustDo(t, e.opCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","status":"confirmed","revision":%d}`,
		e.ontRoot, e.revision(t, e.ontRoot)))
	_, r = e.do(t, e.opCtx, `{"op":"classify","scope":"tenant","document_id":"`+e.schemeDoc+`","write":"report"}`)
	if !r.IsError || !strings.Contains(r.Text, "is not classified") {
		t.Errorf("the scheme document was classified: %s", r.Text)
	}
}

// TestDeleteChunk_SchemeDocumentRootIsRefusedWhileReferenced: deleting the root chunk
// empties the scheme document as surely as delete_document, so it is refused for every
// caller while an entry names the document. Op delete_chunk refuses any root on its
// own; DeleteOntologyChunk, the exported door, does not, so the guard must.
func TestDeleteChunk_SchemeDocumentRootIsRefusedWhileReferenced(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	if _, r := e.do(t, e.opCtx, `{"op":"delete_chunk","scope":"tenant","id":"`+e.schemeRoot+`"}`); !r.IsError {
		t.Fatalf("delete_chunk took the root of a referenced scheme document: %s", r.Text)
	}
	err := e.d.DeleteOntologyChunk(e.opCtx, "tenant", e.schemeRoot)
	if err == nil || !strings.Contains(err.Error(), schemeDocumentReferencedCode) {
		t.Fatalf("DeleteOntologyChunk deleted the root of a referenced scheme document: %v", err)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+e.concept+`"}`); r.IsError {
		t.Errorf("a concept went with the refused delete: %s", r.Text)
	}
}

// TestDeleteChunk_SchemeDocumentConceptSubtreeIsRefusedWhileReferenced: a concept with
// narrower concepts under it is not deleted while the document is referenced (until
// RFC GM P1.5 PR3 asks the plan whether anything rests on them); a leaf still is.
func TestDeleteChunk_SchemeDocumentConceptSubtreeIsRefusedWhileReferenced(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	child := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.concept+
		`","title":"Regulatory reporting","body":"Returns filed."}`)["id"].(string)
	_, r := e.do(t, e.opCtx, `{"op":"delete_chunk","scope":"tenant","id":"`+e.concept+`"}`)
	if !r.IsError || !strings.Contains(r.Text, schemeDocumentReferencedCode) {
		t.Fatalf("the operator deleted a concept subtree of a referenced scheme document: %s", r.Text)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+child+`"}`); r.IsError {
		t.Errorf("the narrower concept went with the refused delete: %s", r.Text)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"delete_chunk","scope":"tenant","id":"`+child+`"}`); r.IsError {
		t.Errorf("a leaf concept could not be deleted by the operator: %s", r.Text)
	}
}
