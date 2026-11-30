package builtin

// document_ontology_scheme_doc_plan_test.go — RFC GM P1.5 PR3: plans and the GQ gates
// across the ontology's documents. A concept kept in a scheme document is an entry of
// the ontology like an inline one: an edit inside the scheme document makes a plan
// stale, what rests on such a concept is counted, and retiring, renaming, moving,
// deleting or locking it meets the same gates. Adding or dropping @document on a
// scheme entry is planned as what it does to the concepts it brings in or takes out.

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// placeOn files a new tenant document under the concept chunk: a subject statement
// from its root, the placement a plan counts as resting on the concept.
func (e schemeDocEnv) placeOn(t *testing.T, concept string) string {
	t.Helper()
	out := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Placed"}`)
	e.mustDo(t, e.opCtx, `{"op":"link_chunks","scope":"tenant","from_id":"`+out["root_chunk_id"].(string)+`","to_id":"`+concept+`","kind":"subject"}`)
	return out["document_id"].(string)
}

// planOf plans one change on the tenant ontology.
func (e schemeDocEnv) planOf(t *testing.T, ch connector.OntologyChange) connector.PlanOntologyResult {
	t.Helper()
	plan, err := e.d.PlanOntology(e.opCtx, []connector.OntologyChange{ch})
	if err != nil {
		t.Fatalf("plan %+v: %v", ch, err)
	}
	return plan
}

// update sends update_chunk on id at its current revision with the given fields.
func (e schemeDocEnv) update(t *testing.T, id string, fields map[string]any) (map[string]any, string, bool) {
	t.Helper()
	v := map[string]any{"op": "update_chunk", "scope": "tenant", "id": id, "revision": e.revision(t, id)}
	for k, x := range fields {
		v[k] = x
	}
	b, _ := json.Marshal(v)
	out, r := e.do(t, e.opCtx, string(b))
	return out, r.Text, r.IsError
}

// entryID is the chunk id of the scheme entry of that name, in force or out of it.
func (e schemeDocEnv) entryID(t *testing.T, name string) string {
	t.Helper()
	read := e.tenantRead(t)
	if s := schemeOf(read, name); s != nil {
		return s.ChunkID
	}
	if s := outOfForceScheme(read, name); s != nil {
		return s.ChunkID
	}
	t.Fatalf("no scheme %q", name)
	return ""
}

func wantCode(t *testing.T, what, text string, isErr bool, code string) {
	t.Helper()
	if !isErr || !strings.Contains(text, code) {
		t.Errorf("%s = %q (error %v), want a %s refusal", what, text, isErr, code)
	}
}

// TestOntologyPlanFingerprint_SchemeDocumentEditMakesThePlanStale: the plan's
// fingerprint covers every document of the ontology, so an edit inside a scheme
// document — a meaning edit, which bumps only the scheme document — changes it, and a
// change sent with the fingerprint from before is plan_stale. The signals report the
// same fingerprint.
func TestOntologyPlanFingerprint_SchemeDocumentEditMakesThePlanStale(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.placeOn(t, e.concept)
	before := ontologyFingerprintNow(t, e.d, e.opCtx)
	key := mustTenantKey(t, e.d, e.opCtx)
	sig, err := e.d.ontologySignalsAt(noWrites(e.opCtx), key, store.MemoryScopeTenant, 10, nil)
	if err != nil || sig.Ontology.Fingerprint != before {
		t.Fatalf("signals fingerprint %q (%v), want the plan's %q", sig.Ontology.Fingerprint, err, before)
	}

	e.setBody(t, e.concept, "Compliance records, kept for seven years.")
	after := ontologyFingerprintNow(t, e.d, e.opCtx)
	if after == before {
		t.Fatalf("an edit inside the scheme document left the plan fingerprint %q unchanged", before)
	}
	if sig, err = e.d.ontologySignalsAt(noWrites(e.opCtx), key, store.MemoryScopeTenant, 10, nil); err != nil || sig.Ontology.Fingerprint != after {
		t.Errorf("signals fingerprint after the edit %q (%v), want %q", sig.Ontology.Fingerprint, err, after)
	}
	_, text, isErr := e.update(t, e.concept, map[string]any{"status": memrank.OntologyStatusRetired, "plan_fingerprint": before})
	wantCode(t, "retire with the fingerprint from before the edit", text, isErr, planStaleCode)
}

// TestOntologyEdit_SchemeDocumentConceptInUseNeedsAPlan: retiring a concept of a
// scheme document that a document is placed under, or renaming one a document is
// filed under by its tag, needs a plan's fingerprint, as for an inline concept; with a
// fresh one the change applies.
func TestOntologyEdit_SchemeDocumentConceptInUseNeedsAPlan(t *testing.T) {
	assertSchemeDocumentConceptInUseNeedsAPlan(t, newSchemeDocEnv(t, ""))
}

// TestOntologyEdit_SchemeDocumentConceptInUseNeedsAPlanOnPostgres: the same on the
// postgres tier, whose SQL (the paged structure hash, the grafted rows, the
// IN-lists of the ontology's documents) differs in dialect.
func TestOntologyEdit_SchemeDocumentConceptInUseNeedsAPlanOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	assertSchemeDocumentConceptInUseNeedsAPlan(t, newSchemeDocEnvOn(t, d, base, ""))
}

func assertSchemeDocumentConceptInUseNeedsAPlan(t *testing.T, e schemeDocEnv) {
	t.Helper()
	e.placeOn(t, e.concept)
	_, text, isErr := e.update(t, e.concept, map[string]any{"status": memrank.OntologyStatusRetired})
	wantCode(t, "retire a scheme-document concept in use", text, isErr, planRequiredCode)
	filed := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Audit memo"}`)["document_id"].(string)
	e.mustDo(t, e.opCtx, `{"op":"add_tags","scope":"tenant","document_id":"`+filed+`","tags":["file-plan/compliance"]}`)
	_, text, isErr = e.update(t, e.concept, map[string]any{"title": "Regulation"})
	wantCode(t, "rename a scheme-document concept in use", text, isErr, planRequiredCode)

	plan := e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanRetire, Entry: e.concept})
	if len(plan.Changes) != 1 || plan.Changes[0].Risk == connector.OntologyRiskNone {
		t.Fatalf("the plan of retiring the concept finds nothing resting on it: %+v", plan.Changes)
	}
	if _, text, isErr = e.update(t, e.concept, map[string]any{"status": memrank.OntologyStatusRetired, "plan_fingerprint": plan.Fingerprint}); isErr {
		t.Fatalf("retire with a fresh fingerprint was refused: %s", text)
	}
	if g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+e.concept+`"}`); g["status"] != memrank.OntologyStatusRetired {
		t.Errorf("the concept's status is %v after the planned retire", g["status"])
	}
	// Retired, it is still in use: a delete is refused (the plan counts the placement).
	_, r := e.do(t, e.opCtx, `{"op":"delete_chunk","scope":"tenant","id":"`+e.concept+`"}`)
	wantCode(t, "delete a retired scheme-document concept in use", r.Text, r.IsError, entryHasDependentsCode)
}

// TestOntologyDelete_SchemeDocumentConceptInUseIsRefused: a concept of a scheme
// document that something rests on is retired, never deleted — even a leaf, which
// PR1 let the operator delete outright.
func TestOntologyDelete_SchemeDocumentConceptInUseIsRefused(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.placeOn(t, e.concept)
	_, r := e.do(t, e.opCtx, `{"op":"delete_chunk","scope":"tenant","id":"`+e.concept+`"}`)
	wantCode(t, "delete a scheme-document concept in use", r.Text, r.IsError, entryHasDependentsCode)
	if _, r := e.do(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+e.concept+`"}`); r.IsError {
		t.Errorf("the concept went with the refused delete: %s", r.Text)
	}
}

// TestDeleteChunk_SchemeDocumentConceptSubtreeIsPlanned: a concept with narrower
// concepts under it that nothing rests on is deleted with its subtree, as an inline
// one is (PR1 refused it outright until the plan could count it); the root stays
// refused while the document is referenced.
func TestDeleteChunk_SchemeDocumentConceptSubtreeIsPlanned(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	child := e.addConcept(t, e.concept, "Regulatory reporting", "Returns filed.")
	if _, r := e.do(t, e.opCtx, `{"op":"delete_chunk","scope":"tenant","id":"`+e.concept+`"}`); r.IsError {
		t.Fatalf("a concept subtree nothing rests on could not be deleted: %s", r.Text)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+child+`"}`); !r.IsError {
		t.Error("the narrower concept stayed after its broader one was deleted")
	}
}

// TestOntologyPlan_SchemeDocumentSubtreeIsCountedOnce: a plan of a scheme-document
// concept takes its narrower concepts as its subtree, and a statement between two
// concepts of the scheme document is internal to the ontology: counted once, by its
// from-end, not a second time as if it came from outside.
func TestOntologyPlan_SchemeDocumentSubtreeIsCountedOnce(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	a := e.addConcept(t, e.concept, "Audit trails", "")
	b := e.addConcept(t, e.concept, "Retention", "")
	e.mustDo(t, e.opCtx, `{"op":"link_chunks","scope":"tenant","from_id":"`+a+`","to_id":"`+b+`","kind":"related"}`)
	ch := e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanDelete, Entry: e.concept}).Changes[0]
	if len(ch.Subtree) != 2 {
		t.Errorf("the plan's subtree is %+v, want the two narrower concepts", ch.Subtree)
	}
	if n := ch.Counts["statements"].N; n != 1 {
		t.Errorf("statements = %d, want 1: the statement between two concepts of the subtree counted once", n)
	}
}

// TestOntologyPlan_SchemeDocumentOwnTagsAreNotDependents: the scheme document's
// concept chunks carry their own mirror tags (written at confirm, as the main
// document's are), so a rename of a concept nothing rests on is not staled by them.
func TestOntologyPlan_SchemeDocumentOwnTagsAreNotDependents(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	if _, err := e.d.MirrorSchemeTags(e.opCtx, false); err != nil {
		t.Fatal(err)
	}
	ch := e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanRename, Entry: e.concept, Name: "Regulation"}).Changes[0]
	if ch.Risk != connector.OntologyRiskNone {
		t.Errorf("a rename of a concept nothing rests on is %s: %+v", ch.Risk, ch.Counts)
	}
}

// TestOntologyPlan_SchemeDocumentConceptMovesWithinItsDocument: a plan moves a concept
// of a scheme document under another concept of it or to its top (the document's
// root), never into another document: move_chunk cannot make that move.
func TestOntologyPlan_SchemeDocumentConceptMovesWithinItsDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	child := e.addConcept(t, e.concept, "Audit trails", "")
	e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanMove, Entry: child, Parent: e.schemeRoot})
	inline := e.addEntry(t, "topics", "")
	_, err := e.d.PlanOntology(e.opCtx, []connector.OntologyChange{{Op: connector.OntologyPlanMove, Entry: child, Parent: inline}})
	if err == nil {
		t.Error("a plan moved a scheme-document concept under a scheme of the main document")
	}
}

// TestMoveChunk_SchemeDocumentConceptMovesToTheTopOfItsScheme: move_chunk takes a
// narrower concept of a scheme document to the top of its scheme, under the document's
// root. The structural gate reads the root as the parent the reader places it under,
// never the scheme entry above it in the main document, which would be a move across
// documents and refused.
func TestMoveChunk_SchemeDocumentConceptMovesToTheTopOfItsScheme(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	child := e.addConcept(t, e.concept, "Audit trails", "")
	if _, r := e.do(t, e.opCtx, `{"op":"move_chunk","scope":"tenant","id":"`+child+`","new_parent_id":"`+e.schemeRoot+`"}`); r.IsError {
		t.Fatalf("move to the scheme document's root: %s", r.Text)
	}
	if c := conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Audit trails"); c == nil || c.Parent != "" {
		t.Errorf("Audit trails = %+v, want a top concept of file-plan", c)
	}
}

// TestOntologyLock_SchemeDocumentLockedConceptKeepsItsName: @locked on a concept of a
// scheme document holds as on an inline one: no rename.
func TestOntologyLock_SchemeDocumentLockedConceptKeepsItsName(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.setBody(t, e.concept, "Compliance records.\n@locked")
	_, text, isErr := e.update(t, e.concept, map[string]any{"title": "Regulation"})
	wantCode(t, "rename a locked scheme-document concept", text, isErr, entryLockedCode)
}

// TestOntologyLock_SchemeDocumentLockedConceptHoldsTheReference: dropping @document
// from the scheme entry takes a locked concept of the scheme document out of the read,
// which the lock refuses as it refuses a retire.
func TestOntologyLock_SchemeDocumentLockedConceptHoldsTheReference(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.setBody(t, e.concept, "Compliance records.\n@locked")
	_, text, isErr := e.update(t, e.entryID(t, "file-plan"), map[string]any{"body": "A large adopted file plan.\n@origin adopted\n"})
	wantCode(t, "drop @document over a locked concept", text, isErr, entryLockedCode)
}

// TestConceptRetag_SchemeDocumentConceptRenameCarriesTags: renaming a concept of a
// scheme document starts the concept re-tag job, which carries a document filed under
// it by its tag to the new tag and leaves the scheme document's own tags to confirm.
func TestConceptRetag_SchemeDocumentConceptRenameCarriesTags(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	if _, err := e.d.MirrorSchemeTags(e.opCtx, false); err != nil {
		t.Fatal(err)
	}
	filed := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Audit memo"}`)["document_id"].(string)
	e.mustDo(t, e.opCtx, `{"op":"add_tags","scope":"tenant","document_id":"`+filed+`","tags":["file-plan/compliance"]}`)
	plan := e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanRename, Entry: e.concept, Name: "Regulation"})
	out, text, isErr := e.update(t, e.concept, map[string]any{"title": "Regulation", "plan_fingerprint": plan.Fingerprint})
	if isErr {
		t.Fatalf("planned rename refused: %s", text)
	}
	if job, _ := out["retag_job"].(map[string]any); job == nil || asStr(job["state"]) != jobStateDone {
		t.Fatalf("the rename started no finished retag job: %v", out)
	}
	tags := e.mustDo(t, e.opCtx, `{"op":"list_tags","scope":"tenant","document_id":"`+filed+`"}`)
	if b, _ := json.Marshal(tags); !strings.Contains(string(b), "file-plan/regulation") || strings.Contains(string(b), "file-plan/compliance") {
		t.Errorf("the filed document's tags after the rename: %s", b)
	}
	// The concept chunk's own mirror tag is the ontology's, rewritten at confirm.
	own := e.mustDo(t, e.opCtx, `{"op":"list_tags","scope":"tenant","id":"`+e.concept+`"}`)
	if b, _ := json.Marshal(own); !strings.Contains(string(b), "file-plan/compliance") {
		t.Errorf("the job rewrote the scheme document's own concept tag: %s", b)
	}
}

// TestOntologyRetire_SchemeEntryRetiresItsDocumentConcepts: retiring a scheme entry
// retires its concepts with it, in the same change, wherever they are kept: the
// concepts of its scheme document go too. The scheme document's root is not an entry
// and keeps its status.
func TestOntologyRetire_SchemeEntryRetiresItsDocumentConcepts(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	child := e.addConcept(t, e.concept, "Audit trails", "")
	if _, text, isErr := e.update(t, e.entryID(t, "file-plan"), map[string]any{"status": memrank.OntologyStatusRetired}); isErr {
		t.Fatalf("retiring the scheme entry was refused: %s", text)
	}
	for _, id := range []string{e.concept, child} {
		if g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+id+`"}`); g["status"] != memrank.OntologyStatusRetired {
			t.Errorf("concept %s is %v after its scheme was retired", id, g["status"])
		}
	}
	if g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+e.schemeRoot+`"}`); g["status"] == memrank.OntologyStatusRetired {
		t.Error("the scheme document's root was retired with the scheme")
	}
}

// TestOntologyEdit_DroppingDocumentReferenceNeedsAPlan: dropping @document from a
// scheme entry takes the scheme document's concepts out of the read, so with a
// document placed under one of them it needs a plan's fingerprint.
func TestOntologyEdit_DroppingDocumentReferenceNeedsAPlan(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.placeOn(t, e.concept)
	entry := e.entryID(t, "file-plan")
	_, text, isErr := e.update(t, entry, map[string]any{"body": "A large adopted file plan.\n@origin adopted\n"})
	wantCode(t, "drop @document while a concept is in use", text, isErr, planRequiredCode)
	if c := conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Compliance"); c == nil {
		t.Error("the refused edit took the scheme document's concepts out of the read")
	}
}

// TestOntologyEdit_AddingDocumentReferenceNeedsAPlan: adding @document to a scheme
// whose inline concepts something rests on takes those concepts out of the read.
func TestOntologyEdit_AddingDocumentReferenceNeedsAPlan(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	topics := e.addEntry(t, "topics", "")
	risk := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+topics+
		`","title":"Risk","body":""}`)["id"].(string)
	e.placeOn(t, risk)
	_, text, isErr := e.update(t, topics, map[string]any{"body": "@document " + e.other + "\n"})
	wantCode(t, "add @document over an inline concept in use", text, isErr, planRequiredCode)
}

// TestOntologyEdit_DocumentReferenceToRemoteBoundDocumentIsRefused: a scheme entry may
// not name a document bound to a peer (set_remote): a pull would rewrite its concepts
// past every ontology check (owner ruling Q3). Refused on create and on update.
func TestOntologyEdit_DocumentReferenceToRemoteBoundDocumentIsRefused(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	e.mustDo(t, e.opCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","revision":%d,"fields":{"_remote":{"source":"peer","ref":"/x"}}}`,
		otherRoot(t, e), e.revision(t, otherRoot(t, e))))
	body, _ := json.Marshal("@document " + e.other + "\n")
	_, r := e.do(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"peer-plan","body":`+string(body)+`}`)
	wantCode(t, "create a scheme entry naming a remote-bound document", r.Text, r.IsError, schemeDocumentRemoteCode)
	topics := e.addEntry(t, "topics", "")
	_, text, isErr := e.update(t, topics, map[string]any{"body": "@document " + e.other + "\n"})
	wantCode(t, "point a scheme entry at a remote-bound document", text, isErr, schemeDocumentRemoteCode)
}

// TestOntologyRead_RemoteBoundSchemeDocumentIsOutOfForce: the reader, not only the
// writer, refuses a peer-bound scheme document. An entry written while inert (its
// @document not followed, so the document is not guarded), the target then bound to a
// peer, and the entry put in force without a body write: the scheme is out of force,
// its concepts are absent, and the read stays complete. The binding is written as
// set_remote writes it (the root's `_remote` field); set_remote itself needs a
// configured document source.
func TestOntologyRead_RemoteBoundSchemeDocumentIsOutOfForce(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	concept := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.other+`","parent_id":"`+otherRoot(t, e)+
		`","title":"Pulled","body":""}`)["id"].(string)
	body, _ := json.Marshal("@document " + e.other + "\n")
	entry := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"peer-plan","body":`+string(body)+`,"status":"proposed"}`)["id"].(string)
	e.mustDo(t, e.opCtx, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":"%s","revision":%d,"fields":{"_remote":{"source":"peer","ref":"/x"}}}`,
		otherRoot(t, e), e.revision(t, otherRoot(t, e))))
	if _, text, isErr := e.update(t, entry, map[string]any{"status": ""}); isErr {
		t.Fatalf("putting the entry in force: %s", text)
	}
	read := e.tenantRead(t)
	if s := schemeOf(read, "peer-plan"); s != nil {
		t.Fatalf("a scheme naming a peer-bound document is in force: %+v", s.Concepts)
	}
	if s := outOfForceScheme(read, "peer-plan"); s == nil || !strings.Contains(strings.Join(s.Issues, "; "), "bound to a peer") {
		t.Errorf("the scheme is not listed out of force with the reason: %+v", read.SchemesOutOfForce)
	}
	if read.partial || read.ContentVersion == "" {
		t.Errorf("the read is partial (%v) or has no content version", read.partial)
	}
	if _, ok := planEntries(read)[concept]; ok {
		t.Error("a concept of the peer-bound document is an entry")
	}

	// A binding that appears on a document already followed changes the cached read's
	// key: the next read has that scheme out of force too.
	if schemeOf(read, "file-plan") == nil {
		t.Fatal("the file-plan scheme is not in force before its document is bound")
	}
	if _, text, isErr := e.update(t, e.schemeRoot, map[string]any{"fields": map[string]any{"_remote": map[string]any{"source": "peer", "ref": "/y"}}}); isErr {
		t.Fatalf("binding the scheme document's root: %s", text)
	}
	if schemeOf(e.tenantRead(t), "file-plan") != nil {
		t.Error("the cached read still has a scheme whose document became peer-bound")
	}
}

func otherRoot(t *testing.T, e schemeDocEnv) string {
	t.Helper()
	return e.mustDo(t, e.opCtx, `{"op":"get_document","scope":"tenant","id":"`+e.other+`"}`)["root_chunk_id"].(string)
}
