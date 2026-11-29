package builtin

// document_ontology_scheme_doc_rollback_test.go — RFC GM P1.5 PR5: rolling the ontology
// back to a release restores a scheme document's concepts in their own document.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// rollbackPlan plans rolling the tenant ontology back to release seq.
func (e schemeDocEnv) rollbackPlan(t *testing.T, seq int64) connector.PlanOntologyResult {
	t.Helper()
	return e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanRelease, Seq: seq})
}

// TestRollback_SchemeDocumentConceptsAreRestored: a rollback restores a scheme
// document's concepts in their own document: a renamed one renamed back, a retired one
// unretired, a moved one moved back, a deleted one added back under its parent in the
// scheme document, and one added since deleted.
func TestRollback_SchemeDocumentConceptsAreRestored(t *testing.T) {
	assertSchemeDocumentConceptsAreRestored(t, newSchemeDocEnv(t, ""))
}

// TestRollback_SchemeDocumentConceptsAreRestoredOnPostgres: the same on the postgres
// tier (the release's paged entry read and the grafted rows differ in dialect).
func TestRollback_SchemeDocumentConceptsAreRestoredOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	assertSchemeDocumentConceptsAreRestored(t, newSchemeDocEnvOn(t, d, base, ""))
}

func assertSchemeDocumentConceptsAreRestored(t *testing.T, e schemeDocEnv) {
	t.Helper()
	finance := e.addConcept(t, e.schemeRoot, "Finance", "Money matters.")
	audit := e.addConcept(t, e.concept, "Audit trails", "Who did what.")
	ledger := e.addConcept(t, finance, "Ledgers", "Books of account.")
	archive := e.addConcept(t, e.schemeRoot, "Archive", "Kept for good.")
	rel := e.release(t)

	if _, text, isErr := e.update(t, e.concept, map[string]any{"title": "Regulation"}); isErr {
		t.Fatalf("rename: %s", text)
	}
	if _, text, isErr := e.update(t, finance, map[string]any{"status": memrank.OntologyStatusRetired}); isErr {
		t.Fatalf("retire: %s", text)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"move_chunk","scope":"tenant","id":"`+audit+`","new_parent_id":"`+e.schemeRoot+`"}`); r.IsError {
		t.Fatalf("move: %s", r.Text)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"delete_chunk","scope":"tenant","id":"`+ledger+`"}`); r.IsError {
		t.Fatalf("delete: %s", r.Text)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"move_chunk","scope":"tenant","id":"`+archive+`","new_parent_id":"`+e.concept+`"}`); r.IsError {
		t.Fatalf("move under a concept: %s", r.Text)
	}
	added := e.addConcept(t, e.schemeRoot, "Marketing", "")

	plan := e.rollbackPlan(t, rel.Seq)
	// The scheme document's root is a parent a plan can name (it stands for the
	// scheme): moving Archive back to the top is a direct move the plan counts, not a
	// change it cannot count.
	for _, ch := range plan.Changes {
		if ch.Entry.ChunkID == archive && (ch.Op != connector.OntologyPlanMove || ch.Risk != connector.OntologyRiskNone) {
			t.Errorf("the plan's change of Archive = %s, want a move of risk none", diffJSON(ch))
		}
	}
	rep, err := e.d.ApplyOntologyRollback(e.opCtx, rel.Seq, plan.Fingerprint)
	if err != nil {
		t.Fatalf("apply: %v (report %s)", err, diffJSON(rep))
	}
	s := schemeOf(e.tenantRead(t), "file-plan")
	if c := conceptNamed(s, "Compliance"); c == nil || c.ChunkID != e.concept {
		t.Errorf("Compliance = %+v, want the renamed concept named back", c)
	}
	if c := conceptNamed(s, "Finance"); c == nil || c.ChunkID != finance || c.EntryStatus != "" {
		t.Errorf("Finance = %+v, want it in force again", c)
	}
	if c := conceptNamed(s, "Archive"); c == nil || c.Parent != "" {
		t.Errorf("Archive = %+v, want it back at the top of the scheme", c)
	}
	if c := conceptNamed(s, "Audit trails"); c == nil || c.Parent != "Compliance" {
		t.Errorf("Audit trails = %+v, want it back under Compliance", c)
	}
	back := conceptNamed(s, "Ledgers")
	if back == nil || back.Parent != "Finance" {
		t.Fatalf("Ledgers = %+v, want it added back under Finance", back)
	}
	if row := e.row(t, back.ChunkID); row.DocumentID != e.schemeDoc || row.ParentID != finance {
		t.Errorf("Ledgers came back as %+v, want it in the scheme document under Finance", row)
	}
	if c := conceptNamed(s, "Marketing"); c != nil {
		t.Errorf("Marketing, added since and resting on nothing, = %+v; want it deleted", c)
	}
	if _, r := e.do(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+added+`"}`); !r.IsError {
		t.Error("the chunk of Marketing is still stored")
	}
	// Ledgers has a new chunk id, so the diff to the release is that one entry only.
	got := e.diffTo(t, rel.Seq, 0)
	if len(got) != 2 || got[ledger].Change != connector.OntologyDiffRemoved || got[back.ChunkID].Change != connector.OntologyDiffAdded {
		t.Errorf("diff to the release after the rollback = %s, want Ledgers removed (old id) and added (new id) only", diffJSON(got))
	}
}

// TestRollback_SchemeDocumentEditAfterThePlanIsStale: a rollback planned, then an edit
// inside the scheme document, is refused plan_stale with the earlier plan's
// fingerprint, writing nothing; planned again, it applies.
func TestRollback_SchemeDocumentEditAfterThePlanIsStale(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	rel := e.release(t)
	if _, text, isErr := e.update(t, e.concept, map[string]any{"title": "Regulation"}); isErr {
		t.Fatalf("rename: %s", text)
	}
	plan := e.rollbackPlan(t, rel.Seq)
	e.setBody(t, e.concept, "Compliance records, kept for seven years.")

	_, err := e.d.ApplyOntologyRollback(e.opCtx, rel.Seq, plan.Fingerprint)
	var refusal *ChangePlanRefusal
	if !errors.As(err, &refusal) || refusal.Code != planStaleCode {
		t.Fatalf("apply with the plan from before the edit = %v, want plan_stale", err)
	}
	if c := conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Regulation"); c == nil {
		t.Fatal("the refused rollback wrote")
	}
	if _, err := e.d.ApplyOntologyRollback(e.opCtx, rel.Seq, e.rollbackPlan(t, rel.Seq).Fingerprint); err != nil {
		t.Fatalf("apply with a fresh plan: %v", err)
	}
	c := conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Compliance")
	if c == nil || c.Meaning != "Compliance records." {
		t.Errorf("after the rollback Compliance = %+v, want its name and meaning as released", c)
	}
}

// TestRollback_SchemeDocumentNoLongerReferencedIsRefused: a release whose scheme kept
// its concepts in a scheme document the ontology no longer follows from that scheme
// cannot be rolled back to by restoring the concepts somewhere else: the plan is
// refused, naming the document, and nothing is written.
func TestRollback_SchemeDocumentNoLongerReferencedIsRefused(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	rel := e.release(t)
	if _, text, isErr := e.update(t, e.entryID(t, "file-plan"), map[string]any{"body": "A large adopted file plan.\n@origin adopted\n"}); isErr {
		t.Fatalf("drop @document: %s", text)
	}
	_, err := e.d.PlanOntology(e.opCtx, []connector.OntologyChange{{Op: connector.OntologyPlanRelease, Seq: rel.Seq}})
	if !errors.Is(err, connector.ErrOntologyPlanInvalid) || !strings.Contains(err.Error(), e.schemeDoc) {
		t.Errorf("plan of the rollback = %v, want invalid naming the scheme document %s", err, e.schemeDoc)
	}
}

// TestRollback_DocumentReferenceAddedSinceIsDroppedWithItsConcepts: a scheme that
// took @document since the release is edited back to its inline concepts, which come
// back into force; the scheme document's concepts leave the read with the reference,
// and stay stored in their document, untouched: a rollback does not delete concepts
// from a document that is no longer the ontology's.
func TestRollback_DocumentReferenceAddedSinceIsDroppedWithItsConcepts(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	topics := e.addEntry(t, "topics", "Subjects.")
	risk := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+topics+
		`","title":"Risk","body":"Risk matters."}`)["id"].(string)
	rel := e.release(t)

	out := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Topic concepts"}`)
	moved := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+out["document_id"].(string)+
		`","parent_id":"`+out["root_chunk_id"].(string)+`","title":"Operations","body":"Running things."}`)["id"].(string)
	if _, text, isErr := e.update(t, topics, map[string]any{"body": "Subjects.\n@document " + out["document_id"].(string) + "\n"}); isErr {
		t.Fatalf("add @document: %s", text)
	}
	if c := conceptNamed(schemeOf(e.tenantRead(t), "topics"), "Operations"); c == nil {
		t.Fatal("the scheme document's concept is not read; the test does not reach its state")
	}

	if _, err := e.d.ApplyOntologyRollback(e.opCtx, rel.Seq, e.rollbackPlan(t, rel.Seq).Fingerprint); err != nil {
		t.Fatalf("apply: %v", err)
	}
	s := schemeOf(e.tenantRead(t), "topics")
	if s == nil || s.Document != "" {
		t.Fatalf("topics = %+v, want the scheme back inline", s)
	}
	if c := conceptNamed(s, "Risk"); c == nil || c.ChunkID != risk {
		t.Errorf("Risk = %+v, want the inline concept in force again", c)
	}
	if c := conceptNamed(s, "Operations"); c != nil {
		t.Errorf("Operations = %+v, want it out of the read", c)
	}
	if row := e.row(t, moved); row.ID != moved || row.Status != "" {
		t.Errorf("the scheme document's concept = %+v, want it stored, untouched", row)
	}
}

// TestRollback_SchemeDocumentConceptRenameCarriesTags: rolling back a rename of a
// scheme document's concept carries the documents filed under its tag back with it, as
// a live rename does: the rollback's write is update_chunk, whose gate starts the
// re-tag job.
func TestRollback_SchemeDocumentConceptRenameCarriesTags(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	if _, err := e.d.MirrorSchemeTags(e.opCtx, false); err != nil {
		t.Fatal(err)
	}
	filed := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Audit memo"}`)["document_id"].(string)
	e.mustDo(t, e.opCtx, `{"op":"add_tags","scope":"tenant","document_id":"`+filed+`","tags":["file-plan/compliance"]}`)
	rel := e.release(t)
	plan := e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanRename, Entry: e.concept, Name: "Regulation"})
	if _, text, isErr := e.update(t, e.concept, map[string]any{"title": "Regulation", "plan_fingerprint": plan.Fingerprint}); isErr {
		t.Fatalf("planned rename refused: %s", text)
	}
	tagsOf := func() string {
		b, _ := json.Marshal(e.mustDo(t, e.opCtx, `{"op":"list_tags","scope":"tenant","document_id":"`+filed+`"}`))
		return string(b)
	}
	if got := tagsOf(); !strings.Contains(got, "file-plan/regulation") {
		t.Fatalf("the live rename did not re-tag the filed document: %s", got)
	}
	if _, err := e.d.ApplyOntologyRollback(e.opCtx, rel.Seq, e.rollbackPlan(t, rel.Seq).Fingerprint); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got := tagsOf(); !strings.Contains(got, "file-plan/compliance") || strings.Contains(got, "file-plan/regulation") {
		t.Errorf("after the rollback the filed document's tags are %s, want file-plan/compliance only", got)
	}
}
