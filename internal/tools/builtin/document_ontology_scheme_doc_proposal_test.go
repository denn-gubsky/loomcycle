package builtin

// document_ontology_scheme_doc_proposal_test.go — RFC GM P1.5 PR4: proposals filed in
// a scheme document (RFC FO 3.4a condition 6). A concept proposed under a concept of a
// scheme kept in a scheme document is filed IN that document, where the concept would
// live; a change or retire proposal of such a concept is filed there too. Accepting and
// rejecting work as for an inline proposal, with the same plan, lock and retired checks.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// propose files propose_entity as the agent.
func (e schemeDocEnv) propose(t *testing.T, v map[string]any) (map[string]any, tools.Result) {
	t.Helper()
	v["op"], v["scope"] = "propose_entity", "tenant"
	b, _ := json.Marshal(v)
	return e.do(t, e.agentCtx, string(b))
}

func (e schemeDocEnv) mustPropose(t *testing.T, v map[string]any) string {
	t.Helper()
	out, r := e.propose(t, v)
	if r.IsError {
		t.Fatalf("propose %v: %s", v, r.Text)
	}
	return out["chunk_id"].(string)
}

// row is a chunk's stored row.
func (e schemeDocEnv) row(t *testing.T, id string) chunkRow {
	t.Helper()
	row, ok, err := e.d.getChunkRow(e.opCtx, mustTenantKey(t, e.d, e.opCtx), id)
	if err != nil || !ok {
		t.Fatalf("chunk %s: ok=%v %v", id, ok, err)
	}
	return row
}

// acceptAsRoute accepts or rejects a proposal the way the operator's proposals route
// (internal/api/http/ontology_proposals.go) does for a chunk that carries no change
// mark: the retired check, the scheme accept, the entry accept, then the status alone.
func (e schemeDocEnv) acceptAsRoute(t *testing.T, id string, accept bool) error {
	t.Helper()
	status := memrank.OntologyStatusRejected
	if accept {
		problem, err := e.d.RetiredProposalProblem(e.opCtx, "tenant", id)
		if err != nil {
			return err
		}
		if problem != "" {
			return errors.New("entry_retired: " + problem)
		}
		if handled, _, err := e.d.AcceptSchemeProposal(e.opCtx, "tenant", id, nil); handled || err != nil {
			return err
		}
		if handled, err := e.d.AcceptEntryProposal(e.opCtx, "tenant", id); handled || err != nil {
			return err
		}
		status = ""
	}
	if _, text, isErr := e.update(t, id, map[string]any{"status": status}); isErr {
		return errors.New(text)
	}
	return nil
}

func proposalOf(read OntologyRead, id string) *memrank.OntologyProposal {
	for i := range read.Proposals {
		if read.Proposals[i].ChunkID == id {
			return &read.Proposals[i]
		}
	}
	return nil
}

// TestProposeConcept_UnderSchemeDocumentConceptIsFiledInTheSchemeDocument: a concept
// proposed under a concept of a document scheme, or under the scheme itself, is filed
// in the scheme document (condition 6) — under that concept, or under the document's
// root, which stands for the scheme — and the read lists it with its parent.
func TestProposeConcept_UnderSchemeDocumentConceptIsFiledInTheSchemeDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	for _, c := range []struct{ parent, name, wantParent, wantRead string }{
		{"Compliance", "Regulatory reporting", e.concept, "Compliance"},
		{"file-plan/compliance", "Audit trails", e.concept, "Compliance"},
		{"file-plan", "Finance", e.schemeRoot, "file-plan"},
	} {
		id := e.mustPropose(t, map[string]any{"section": "schemes", "name": c.name, "parent": c.parent, "body": "Seen in 4 documents."})
		row := e.row(t, id)
		if row.DocumentID != e.schemeDoc || row.ParentID != c.wantParent {
			t.Errorf("%s under %s was filed in document %s under %s; want the scheme document %s under %s",
				c.name, c.parent, row.DocumentID, row.ParentID, e.schemeDoc, c.wantParent)
		}
		p := proposalOf(e.tenantRead(t), id)
		if p == nil || p.Section != memrank.SectionSchemes || p.Parent != c.wantRead || p.Status != memrank.OntologyStatusProposed {
			t.Errorf("the read lists %s as %+v", c.name, p)
		}
	}
	// The same concept again is a duplicate, wherever it was filed.
	if _, r := e.propose(t, map[string]any{"section": "schemes", "name": "Finance", "parent": "file-plan"}); !r.IsError ||
		!strings.Contains(r.Text, "already proposed") {
		t.Errorf("a second proposal of the same concept = %q (error %v)", r.Text, r.IsError)
	}
}

// TestAcceptProposal_SchemeDocumentConceptIsInForceWithItsTag: accepting a concept
// proposed into the scheme document puts it in force in that document, with the tag
// the scheme's path gives it; the chunk keeps its id.
func TestAcceptProposal_SchemeDocumentConceptIsInForceWithItsTag(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	id := e.mustPropose(t, map[string]any{"section": "schemes", "name": "Regulatory reporting", "parent": "Compliance"})
	if err := e.acceptAsRoute(t, id, true); err != nil {
		t.Fatalf("accept: %v", err)
	}
	read := e.tenantRead(t)
	c := conceptNamed(schemeOf(read, "file-plan"), "Regulatory reporting")
	if c == nil || c.ChunkID != id || c.Tag != "file-plan/compliance/regulatory-reporting" || c.Parent != "Compliance" || c.EntryStatus != "" {
		t.Fatalf("the accepted concept reads as %+v", c)
	}
	if proposalOf(read, id) != nil {
		t.Error("the accepted concept is still listed as a proposal")
	}
	if e.row(t, id).DocumentID != e.schemeDoc {
		t.Error("the accepted concept left the scheme document")
	}
}

// TestRejectProposal_SchemeDocumentConceptStaysInert: a rejected proposal in the
// scheme document is a tombstone: not in force, listed as rejected, and the same
// concept is not proposed again.
func TestRejectProposal_SchemeDocumentConceptStaysInert(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	id := e.mustPropose(t, map[string]any{"section": "schemes", "name": "Finance", "parent": "file-plan"})
	if err := e.acceptAsRoute(t, id, false); err != nil {
		t.Fatalf("reject: %v", err)
	}
	read := e.tenantRead(t)
	if conceptNamed(schemeOf(read, "file-plan"), "Finance") != nil {
		t.Error("a rejected concept is in force")
	}
	if p := proposalOf(read, id); p == nil || p.Status != memrank.OntologyStatusRejected {
		t.Errorf("the rejection is listed as %+v", p)
	}
	if _, r := e.propose(t, map[string]any{"section": "schemes", "name": "Finance", "parent": "file-plan"}); !r.IsError ||
		!strings.Contains(r.Text, "already rejected") {
		t.Errorf("re-proposing a rejected concept = %q (error %v)", r.Text, r.IsError)
	}
}

// TestRetiredProposalProblem_SchemeDocumentRetiredAncestorIsRefused: a proposal in the
// scheme document under a retired concept — a top concept included — or under the
// root of a retired scheme is refused on accept, as one under a retired inline entry
// is; so is one named as a retired concept beside it.
func TestRetiredProposalProblem_SchemeDocumentRetiredAncestorIsRefused(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	under := e.mustPropose(t, map[string]any{"section": "schemes", "name": "Regulatory reporting", "parent": "Compliance"})
	gone := e.addConcept(t, e.schemeRoot, "Archive", "")
	if _, text, isErr := e.update(t, gone, map[string]any{"status": memrank.OntologyStatusRetired}); isErr {
		t.Fatal(text)
	}
	// Raw proposals, as an agent's create_chunk files them (the guard lets it).
	twin := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.schemeRoot+
		`","title":"archive","status":"proposed"}`)["id"].(string)
	if _, text, isErr := e.update(t, e.concept, map[string]any{"status": memrank.OntologyStatusRetired}); isErr {
		t.Fatal(text)
	}
	for what, id := range map[string]string{"under a retired top concept": under, "named as a retired concept": twin} {
		problem, err := e.d.RetiredProposalProblem(e.opCtx, "tenant", id)
		if err != nil || problem == "" {
			t.Errorf("a proposal %s: problem %q (%v), want a refusal", what, problem, err)
		}
	}

	// Under the root, with the scheme entry retired: the root stands for the scheme.
	f := newSchemeDocEnv(t, "")
	top := f.mustPropose(t, map[string]any{"section": "schemes", "name": "Finance", "parent": "file-plan"})
	if _, text, isErr := f.update(t, f.entryID(t, "file-plan"), map[string]any{"status": memrank.OntologyStatusRetired}); isErr {
		t.Fatal(text)
	}
	if problem, err := f.d.RetiredProposalProblem(f.opCtx, "tenant", top); err != nil || problem == "" {
		t.Errorf("a proposal under the root of a retired scheme: problem %q (%v), want a refusal", problem, err)
	}
}

// TestAcceptSchemeProposal_SchemeDocumentMarkedConceptIsChecked: a concept carrying a
// concept_proposal mark in the scheme document is accepted through the scheme accept,
// not the generic one: its notation is written and, the scheme being adopted, it is
// locked; a mark whose tag is already in force beside it is refused.
func TestAcceptSchemeProposal_SchemeDocumentMarkedConceptIsChecked(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	mark := func(title string) string {
		v, _ := json.Marshal(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": e.schemeDoc,
			"parent_id": e.schemeRoot, "title": title, "status": "proposed",
			"fields": map[string]any{conceptProposalField: map[string]any{"notation": "F"}}})
		return e.mustDo(t, e.opCtx, string(v))["id"].(string)
	}
	id := mark("Finance")
	handled, _, err := e.d.AcceptSchemeProposal(e.opCtx, "tenant", id, nil)
	if !handled || err != nil {
		t.Fatalf("a marked concept in the scheme document: handled %v, %v", handled, err)
	}
	c := conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Finance")
	if c == nil || c.Notation != "F" || !c.Locked {
		t.Errorf("the accepted concept reads as %+v; want notation F, locked (an adopted scheme)", c)
	}
	dup := mark("compliance")
	handled, _, err = e.d.AcceptSchemeProposal(e.opCtx, "tenant", dup, nil)
	if !handled || !errors.Is(err, ErrSchemeProposalInvalid) {
		t.Errorf("a marked concept whose tag is in force: handled %v, %v; want invalid", handled, err)
	}
}

// TestAcceptChange_SchemeDocumentRetireNeedsThePlanAndGoesStale: a retire proposal of
// a scheme-document concept that a document is placed under is filed in the scheme
// document; accepting it needs the plan's fingerprint, a fingerprint from before an
// edit in the scheme document is stale, and with a fresh one the concept is retired.
func TestAcceptChange_SchemeDocumentRetireNeedsThePlanAndGoesStale(t *testing.T) {
	assertSchemeDocumentRetireNeedsThePlan(t, newSchemeDocEnv(t, ""))
}

// TestAcceptChange_SchemeDocumentRetireNeedsThePlanAndGoesStaleOnPostgres: the same
// on the postgres tier.
func TestAcceptChange_SchemeDocumentRetireNeedsThePlanAndGoesStaleOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	assertSchemeDocumentRetireNeedsThePlan(t, newSchemeDocEnvOn(t, d, base, ""))
}

func assertSchemeDocumentRetireNeedsThePlan(t *testing.T, e schemeDocEnv) {
	t.Helper()
	e.placeOn(t, e.concept)
	id := e.mustPropose(t, map[string]any{"change": "retire", "entry": "file-plan/compliance", "body": "Superseded."})
	if row := e.row(t, id); row.DocumentID != e.schemeDoc || row.ParentID != e.schemeRoot {
		t.Errorf("the retire proposal was filed in document %s under %s; want the scheme document %s under its root",
			row.DocumentID, row.ParentID, e.schemeDoc)
	}
	if p := proposalOf(e.tenantRead(t), id); p == nil || p.Change == nil || p.Change.Target != e.concept {
		t.Fatalf("the read lists the retire proposal as %+v", p)
	}
	var pr *ChangePlanRefusal
	if _, _, err := e.d.AcceptChangeProposal(e.opCtx, "tenant", id, ""); !errors.As(err, &pr) || pr.Code != planRequiredCode {
		t.Fatalf("accept with no fingerprint = %v, want plan_required", err)
	}
	before := pr.Fingerprint
	e.setBody(t, e.concept, "Compliance records, kept for seven years.")
	if _, _, err := e.d.AcceptChangeProposal(e.opCtx, "tenant", id, before); !errors.As(err, &pr) || pr.Code != planStaleCode {
		t.Fatalf("accept with the fingerprint from before an edit in the scheme document = %v, want plan_stale", err)
	}
	if _, rep, err := e.d.AcceptChangeProposal(e.opCtx, "tenant", id, pr.Fingerprint); err != nil || len(rep.Applied) != 1 {
		t.Fatalf("accept with a fresh fingerprint: %+v %v", rep, err)
	}
	if c := conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Compliance"); c == nil || c.EntryStatus != memrank.OntologyStatusRetired {
		t.Errorf("the concept reads as %+v after the accepted retire", c)
	}
	if _, ok, _ := e.d.getChunkRow(e.opCtx, mustTenantKey(t, e.d, e.opCtx), id); ok {
		t.Error("the accepted proposal was not removed")
	}
}

// TestAcceptChange_SchemeDocumentEditRenamesAndMovesInItsDocument: an edit proposal
// that renames a narrower concept of the scheme document and moves it to the top of
// the scheme (parent: the scheme) is applied within the scheme document: the move goes
// under the document's root, and the concept reads under its new tag.
func TestAcceptChange_SchemeDocumentEditRenamesAndMovesInItsDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	narrower := e.addConcept(t, e.concept, "Audit trails", "Audit records.")
	id := e.mustPropose(t, map[string]any{"change": "edit", "entry": narrower, "name": "Audit logs", "parent": "file-plan"})
	_, rep, err := e.d.AcceptChangeProposal(e.opCtx, "tenant", id, ontologyFingerprintNow(t, e.d, e.opCtx))
	if err != nil {
		t.Fatalf("accept: %+v %v", rep, err)
	}
	if strings.Join(rep.Applied, ",") != "rename,move" {
		t.Errorf("applied %v, want rename and move", rep.Applied)
	}
	if row := e.row(t, narrower); row.DocumentID != e.schemeDoc || row.ParentID != e.schemeRoot {
		t.Errorf("the moved concept is in document %s under %s; want the scheme document's root", row.DocumentID, row.ParentID)
	}
	if c := conceptNamed(schemeOf(e.tenantRead(t), "file-plan"), "Audit logs"); c == nil || c.ChunkID != narrower || c.Tag != "file-plan/audit-logs" {
		t.Errorf("the edited concept reads as %+v", c)
	}
}

// TestProposeChange_SchemeDocumentConceptMovesOnlyWithinItsDocument: an edit that
// would move a scheme-document concept under a chunk of another document is refused at
// filing: move_chunk cannot make it.
func TestProposeChange_SchemeDocumentConceptMovesOnlyWithinItsDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	inline := e.addEntry(t, "topics", "Topics.")
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+inline+`","title":"Risk","body":""}`)
	if _, r := e.propose(t, map[string]any{"change": "edit", "entry": "file-plan/compliance", "parent": "topics/risk"}); !r.IsError ||
		!strings.Contains(r.Text, "another document") {
		t.Errorf("a move to an inline concept = %q (error %v), want a refusal", r.Text, r.IsError)
	}
}

// TestEntryProposalCap_CountsSchemeDocumentProposals: the per-run cap counts the open
// proposals of every document of the ontology: one filed in a scheme document counts
// as one filed in the main document does.
func TestEntryProposalCap_CountsSchemeDocumentProposals(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	runID := tools.RunID(e.agentCtx)
	filed := map[string]any{entryProposalField: memrank.ProposedEntry{Kind: planKindClass,
		FiledBy: &memrank.ProposalFiler{Agent: "curator", RunID: runID}}}
	v, _ := json.Marshal(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": e.schemeDoc,
		"parent_id": e.schemeRoot, "title": "Filed elsewhere", "status": "proposed", "fields": filed})
	e.mustDo(t, e.opCtx, string(v))
	for i := 0; i < entryProposalCap-1; i++ {
		e.mustPropose(t, map[string]any{"name": "Kind" + string(rune('A'+i)), "meaning": "A kind of thing."})
	}
	if _, r := e.propose(t, map[string]any{"name": "KindZ", "meaning": "A kind of thing."}); !r.IsError || !strings.Contains(r.Text, proposalCapCode) {
		t.Errorf("the run's proposal past the cap = %q (error %v); the scheme document's proposal was not counted", r.Text, r.IsError)
	}
}

// TestAcceptChange_SchemeDocumentMoveStopsOnAWriteInAnotherDocument: the move of a
// scheme-document concept is made only when the whole ontology is what the update
// left. A write to the main document between the update and the move stops it
// (partially_applied), though the target's own document shows only the update.
func TestAcceptChange_SchemeDocumentMoveStopsOnAWriteInAnotherDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	narrower := e.addConcept(t, e.concept, "Audit trails", "Audit records.")
	id := e.mustPropose(t, map[string]any{"change": "edit", "entry": narrower, "meaning": "Logs.", "parent": "file-plan"})
	entry := e.entryID(t, "file-plan")
	e.d.betweenAcceptWrites = func() {
		e.d.betweenAcceptWrites = nil
		e.setBody(t, entry, "A large adopted file plan, revised.\n@origin adopted\n@document "+e.schemeDoc+"\n")
	}
	_, rep, err := e.d.AcceptChangeProposal(e.opCtx, "tenant", id, ontologyFingerprintNow(t, e.d, e.opCtx))
	if !errors.Is(err, ErrChangePartiallyApplied) || strings.Join(rep.Applied, ",") != "edit" {
		t.Fatalf("accept with a main-document write between = %v, applied %v; want partially_applied after the edit", err, rep.Applied)
	}
	if e.row(t, narrower).ParentID != e.concept {
		t.Error("the move was made after another write to the ontology")
	}
}
