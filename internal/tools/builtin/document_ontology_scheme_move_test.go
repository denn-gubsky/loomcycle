package builtin

// document_ontology_scheme_move_test.go — RFC GM P1.5 PR7: a scheme's concepts move into
// a scheme document and back, in place, keeping every chunk id.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem/sqlmemtest"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// addInline files an in-force chunk under parent in the ontology document.
func (e schemeDocEnv) addInline(t *testing.T, parent, title, body string) string {
	t.Helper()
	b, _ := json.Marshal(body)
	return e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+parent+
		`","title":"`+title+`","body":`+string(b)+`}`)["id"].(string)
}

// planMove plans moving the scheme entry, optionally into target.
func (e schemeDocEnv) planMove(t *testing.T, entry, target string) connector.PlanOntologyResult {
	t.Helper()
	return e.planOf(t, connector.OntologyChange{Op: connector.OntologyPlanMoveScheme, Entry: entry, Parent: target})
}

// moveScheme moves the scheme with the fingerprint of a fresh plan.
func (e schemeDocEnv) moveScheme(t *testing.T, entry, to, target string) connector.OntologySchemeMoveReport {
	t.Helper()
	plan := e.planMove(t, entry, target)
	rep, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: entry, To: to, DocumentID: target,
		PlanFingerprint: plan.Fingerprint})
	if err != nil {
		t.Fatalf("move %s to %s: %v", entry, to, err)
	}
	return rep
}

// chunkDoc is a chunk's document and parent as stored.
func (e schemeDocEnv) chunkDoc(t *testing.T, id string) (doc, parent string) {
	t.Helper()
	r := e.row(t, id)
	return r.DocumentID, r.ParentID
}

// conceptKeys lists the scheme's concepts as the read and describe_ontology give them:
// chunk id, tag and path, in read order.
func (e schemeDocEnv) conceptKeys(t *testing.T, name string) (read, described []string) {
	t.Helper()
	s := schemeOf(e.tenantRead(t), name)
	if s == nil {
		t.Fatalf("no scheme %q in force", name)
	}
	for _, c := range s.Concepts {
		read = append(read, c.ChunkID+" "+c.Tag+" "+strings.Join(c.Path, "/"))
	}
	for _, c := range e.describeSchemes(t)[name].Concepts {
		described = append(described, c.ChunkID+" "+c.Tag+" "+strings.Join(c.Path, "/"))
	}
	return read, described
}

// subjectEdges counts the subject statements to chunk id.
func (e schemeDocEnv) subjectEdges(t *testing.T, id string) int {
	t.Helper()
	key, _, _ := e.d.ontologyTenantKey(e.opCtx)
	res, err := e.d.query(e.opCtx, key, `SELECT count(*) FROM chunk_edges WHERE to_id = ? AND kind = 'subject'`, id)
	if err != nil {
		t.Fatalf("edges: %v", err)
	}
	return asInt(res.Rows[0][0])
}

// threeLevelScheme files an inline scheme "topics" with Risk > Market risk > FX risk and
// a document placed on FX risk.
func (e schemeDocEnv) threeLevelScheme(t *testing.T) (entry string, ids []string, placed string) {
	t.Helper()
	entry = e.addEntry(t, "topics", "Subjects we track.\n")
	a := e.addInline(t, entry, "Risk", "All risk.")
	b := e.addInline(t, a, "Market risk", "Prices move.")
	c := e.addInline(t, b, "FX risk", "Currencies move.")
	return entry, []string{a, b, c}, e.placeOn(t, c)
}

// TestSchemeMove_RoundTripKeepsIdsTagsAndPlacements: a three-level inline scheme with a
// placed document goes into a scheme document and back. Every concept keeps its chunk
// id, tag and path, the read and describe_ontology list the same concepts, the
// placement stays, and the content version moves each time.
func TestSchemeMove_RoundTripKeepsIdsTagsAndPlacements(t *testing.T) {
	assertSchemeMoveRoundTrip(t, newSchemeDocEnv(t, ""))
}

// TestSchemeMove_RoundTripOnPostgres: the same on the postgres tier.
func TestSchemeMove_RoundTripOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	assertSchemeMoveRoundTrip(t, newSchemeDocEnvOn(t, d, base, ""))
}

func assertSchemeMoveRoundTrip(t *testing.T, e schemeDocEnv) {
	t.Helper()
	entry, ids, placed := e.threeLevelScheme(t)
	e.setBody(t, ids[2], "Currencies move against each other.") // history to read back
	e.confirm(t)                                                // describe_ontology lists a confirmed ontology's schemes
	readBefore, descBefore := e.conceptKeys(t, "topics")
	if len(readBefore) != 3 || strings.Join(readBefore, "|") != strings.Join(descBefore, "|") {
		t.Fatalf("before: read %v, described %v", readBefore, descBefore)
	}
	cv0 := e.tenantRead(t).ContentVersion
	edges := e.subjectEdges(t, ids[2])
	if edges != 1 {
		t.Fatalf("placement edges before = %d, want 1 (placed %s)", edges, placed)
	}

	plan := e.planMove(t, entry, "")
	if len(plan.Changes) != 1 || plan.Changes[0].Op != connector.OntologyPlanMoveScheme || plan.Changes[0].Counts["concepts"].N != 3 ||
		plan.Changes[0].Risk != connector.OntologyRiskNone {
		t.Fatalf("plan = %s, want one move_scheme of 3 concepts, risk none", diffJSON(plan))
	}
	rep, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: "topics", To: connector.SchemeMoveToDocument,
		PlanFingerprint: plan.Fingerprint})
	if err != nil {
		t.Fatalf("move to document: %v", err)
	}
	if !rep.DocumentCreated || rep.ToDocument == "" || rep.FromDocument != e.ontology || rep.Chunks != 3 || rep.Concepts != 3 {
		t.Fatalf("report = %s", diffJSON(rep))
	}
	read := e.tenantRead(t)
	if s := schemeOf(read, "topics"); s == nil || s.Document != rep.ToDocument {
		t.Fatalf("scheme after the move = %+v, want @document %s", s, rep.ToDocument)
	}
	cv1 := read.ContentVersion
	if cv1 == "" || cv1 == cv0 {
		t.Errorf("content version did not move: %q -> %q", cv0, cv1)
	}
	if rep.ContentVersion != cv1 || rep.ContentVersionBefore != cv0 {
		t.Errorf("report versions %q -> %q, want %q -> %q", rep.ContentVersionBefore, rep.ContentVersion, cv0, cv1)
	}
	root := e.docRoot(t, rep.ToDocument)
	if doc, parent := e.chunkDoc(t, ids[0]); doc != rep.ToDocument || parent != root {
		t.Errorf("top concept is in %s under %s, want %s under its root %s", doc, parent, rep.ToDocument, root)
	}
	if doc, parent := e.chunkDoc(t, ids[2]); doc != rep.ToDocument || parent != ids[1] {
		t.Errorf("leaf concept is in %s under %s, want %s under %s", doc, parent, rep.ToDocument, ids[1])
	}
	e.assertSameConcepts(t, "after the move to a document", readBefore)
	if n := e.subjectEdges(t, ids[2]); n != edges {
		t.Errorf("placement edges after the move = %d, want %d", n, edges)
	}
	if h := e.mustDo(t, e.opCtx, `{"op":"history","scope":"tenant","id":"`+ids[2]+`"}`); len(h["revisions"].([]any)) < 2 {
		t.Errorf("history of a moved concept = %v, want its revisions", h)
	}

	plan = e.planMove(t, entry, "")
	rep2, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: entry, To: connector.SchemeMoveToInline,
		PlanFingerprint: plan.Fingerprint})
	if err != nil {
		t.Fatalf("move inline: %v", err)
	}
	if rep2.FromDocument != rep.ToDocument || rep2.ToDocument != e.ontology || rep2.Chunks != 3 {
		t.Fatalf("report = %s", diffJSON(rep2))
	}
	read = e.tenantRead(t)
	if s := schemeOf(read, "topics"); s == nil || s.Document != "" {
		t.Fatalf("scheme after the move inline = %+v, want no @document", s)
	}
	if read.ContentVersion == cv1 {
		t.Errorf("content version did not move on the way back: %q", cv1)
	}
	if doc, parent := e.chunkDoc(t, ids[0]); doc != e.ontology || parent != entry {
		t.Errorf("top concept is in %s under %s, want %s under the entry %s", doc, parent, e.ontology, entry)
	}
	e.assertSameConcepts(t, "after the move back inline", readBefore)
	if n := e.subjectEdges(t, ids[2]); n != edges {
		t.Errorf("placement edges after the round trip = %d, want %d", n, edges)
	}
	// The emptied scheme document is left in place, holding its root only.
	if g := e.mustDo(t, e.opCtx, `{"op":"get_document","scope":"tenant","id":"`+rep.ToDocument+`"}`); g["document_id"] != rep.ToDocument &&
		g["id"] != rep.ToDocument {
		t.Errorf("the emptied scheme document = %v, want it kept", g)
	}
	// Tags do not change: no re-tag job was ever started.
	if job, err := e.d.OntologyJob(e.opCtx); err != nil || job != nil {
		t.Errorf("ontology job = %+v (%v), want none", job, err)
	}
}

// assertSameConcepts checks the read and describe_ontology list want for "topics".
func (e schemeDocEnv) assertSameConcepts(t *testing.T, when string, want []string) {
	t.Helper()
	read, described := e.conceptKeys(t, "topics")
	if strings.Join(read, "|") != strings.Join(want, "|") {
		t.Errorf("%s: the read lists %v, want %v", when, read, want)
	}
	if strings.Join(described, "|") != strings.Join(want, "|") {
		t.Errorf("%s: describe_ontology lists %v, want %v", when, described, want)
	}
}

// TestSchemeMove_RefusedWithoutTheCurrentPlan: no fingerprint is plan_required and an
// old one plan_stale, each carrying the current plan, and nothing moves.
func TestSchemeMove_RefusedWithoutTheCurrentPlan(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry, ids, _ := e.threeLevelScheme(t)
	old := e.planMove(t, entry, "").Fingerprint
	e.addInline(t, ids[0], "Credit risk", "") // the ontology moves on
	for _, c := range []struct{ given, code string }{{"", connector.SchemeMovePlanRequired}, {old, connector.SchemeMovePlanStale}} {
		_, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: entry, To: connector.SchemeMoveToDocument,
			PlanFingerprint: c.given})
		var ref *connector.OntologySchemeMoveRefusal
		if !errors.As(err, &ref) || ref.Code != c.code || ref.Plan == nil || ref.Plan.Fingerprint == "" || ref.Plan.Fingerprint == old ||
			len(ref.Plan.Changes) != 1 || ref.Plan.Changes[0].Counts["concepts"].N != 4 {
			t.Errorf("fingerprint %q: err = %v (%+v), want %s with the current plan of 4 concepts", c.given, err, ref, c.code)
		}
	}
	if doc, _ := e.chunkDoc(t, ids[0]); doc != e.ontology {
		t.Errorf("a refused move moved a concept to %s", doc)
	}
	if s := schemeOf(e.tenantRead(t), "topics"); s == nil || s.Document != "" {
		t.Errorf("a refused move wrote @document: %+v", s)
	}
}

// wantMoveRefused checks a move was refused with code and wrote nothing.
func wantMoveRefused(t *testing.T, what string, err error, sentinel error, contains string) {
	t.Helper()
	if !errors.Is(err, sentinel) || !strings.Contains(err.Error(), contains) {
		t.Errorf("%s: err = %v, want %v naming %q", what, err, sentinel, contains)
	}
}

// TestSchemeMove_Refusals: each state the move refuses, through the plan the move takes.
func TestSchemeMove_Refusals(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry, ids, _ := e.threeLevelScheme(t)
	fileplan := e.entryID(t, "file-plan")
	plan := func(entry, target string) error {
		_, err := e.d.PlanOntology(e.opCtx, []connector.OntologyChange{{Op: connector.OntologyPlanMoveScheme, Entry: entry, Parent: target}})
		return err
	}
	move := func(scheme, to, target string) error {
		_, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: scheme, To: to, DocumentID: target, PlanFingerprint: "x"})
		return err
	}

	// A direction the scheme is already in.
	wantMoveRefused(t, "to document on a document scheme", move(fileplan, connector.SchemeMoveToDocument, ""), ErrSchemeMoveRefused, "already")
	wantMoveRefused(t, "to inline on an inline scheme", move(entry, connector.SchemeMoveToInline, ""), ErrSchemeMoveRefused, "already")
	// A target that is not empty, is the ontology itself, or is named by another scheme.
	wantMoveRefused(t, "a target that is not empty", plan(entry, e.schemeDoc), ErrSchemeMoveRefused, "already holds the concepts")
	notEmpty := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Busy"}`)["document_id"].(string)
	e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+notEmpty+`","title":"x","body":"y"}`)
	wantMoveRefused(t, "a target holding a chunk", plan(entry, notEmpty), ErrSchemeMoveRefused, "is not empty")
	wantMoveRefused(t, "the ontology document as target", plan(entry, e.ontology), ErrSchemeMoveRefused, "main ontology document")
	// A target on an inline move is invalid.
	if err := plan(fileplan, e.other); !errors.Is(err, connector.ErrOntologyPlanInvalid) || errors.Is(err, ErrSchemeMoveRefused) {
		t.Errorf("a target on an inline move: err = %v, want invalid_request", err)
	}
	// A proposal is not a scheme in force.
	prop := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+e.section+
		`","title":"suggested","body":"","status":"proposed"}`)["id"].(string)
	if err := plan(prop, ""); !errors.Is(err, connector.ErrOntologyPlanNotFound) {
		t.Errorf("a proposed scheme: err = %v, want entry_not_found", err)
	}
	// An open change proposal of a concept of the scheme.
	if _, r := e.propose(t, map[string]any{"op": "propose_entity", "scope": "tenant", "section": "schemes", "change": "edit",
		"entry": ids[1], "meaning": "Prices and rates move."}); r.IsError {
		t.Fatalf("change proposal: %s", r.Text)
	}
	wantMoveRefused(t, "an open change proposal", plan(entry, ""), ErrSchemeMoveRefused, "open change or retire proposal")

	// A retired scheme.
	other := e.addEntry(t, "regions", "Where.\n")
	e.addInline(t, other, "Europe", "")
	if _, text, isErr := e.update(t, other, map[string]any{"status": memrank.OntologyStatusRetired}); isErr {
		t.Fatalf("retire: %s", text)
	}
	wantMoveRefused(t, "a retired scheme", plan(other, ""), ErrSchemeMoveRefused, "retired")

	// Chunks under a document scheme's entry, which the read skips.
	e.addInline(t, fileplan, "Stray", "")
	wantMoveRefused(t, "stray chunks under the entry", plan(fileplan, ""), ErrSchemeMoveRefused, "where the read skips them")

	// A scheme out of force.
	gone := e.addEntry(t, "gone", "@document 0123456789abcdef0123456789abcdef\n")
	wantMoveRefused(t, "a scheme out of force", plan(gone, ""), ErrSchemeMoveRefused, "out of force")
	// An unknown name.
	if err := move("nonesuch", connector.SchemeMoveToDocument, ""); !errors.Is(err, connector.ErrOntologyPlanNotFound) {
		t.Errorf("an unknown scheme: err = %v, want entry_not_found", err)
	}
	// The request's shape.
	var ref *connector.OntologySchemeMoveRefusal
	if err := move(entry, "sideways", ""); !errors.As(err, &ref) || ref.Code != connector.SchemeMoveInvalid {
		t.Errorf("to sideways: err = %v, want invalid_request", err)
	}
	if err := move(fileplan, connector.SchemeMoveToInline, e.other); !errors.As(err, &ref) || ref.Code != connector.SchemeMoveInvalid {
		t.Errorf("inline with a document_id: err = %v, want invalid_request", err)
	}
	// Inside a run.
	if _, err := e.d.MoveOntologyScheme(tools.WithRunID(e.opCtx, "r1"), connector.MoveOntologySchemeRequest{Scheme: entry,
		To: connector.SchemeMoveToDocument}); !errors.Is(err, connector.ErrOntologyPlanForbidden) {
		t.Errorf("inside a run: err = %v, want forbidden", err)
	}
	// Nothing moved.
	if doc, _ := e.chunkDoc(t, ids[0]); doc != e.ontology {
		t.Errorf("a refused move moved a concept to %s", doc)
	}
}

// TestSchemeMove_LockedConceptsAndProposalsMoveWithTheScheme: a lock keeps an entry's
// name and place, which the move does not change, so a locked concept moves; a
// new-concept proposal moves with its parent and stays a proposal in the same place.
func TestSchemeMove_LockedConceptsAndProposalsMoveWithTheScheme(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry := e.addEntry(t, "topics", "Subjects we track.\n")
	ids := []string{e.addInline(t, entry, "Risk", "All risk.")}
	ids = append(ids, e.addInline(t, ids[0], "Market risk", "Prices move.\n@locked\n"))
	ids = append(ids, e.addInline(t, ids[1], "FX risk", "Currencies move."))
	top := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+entry+
		`","title":"Climate risk","body":"","status":"proposed"}`)["id"].(string)
	under := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+ids[1]+
		`","title":"Rates risk","body":"","status":"proposed"}`)["id"].(string)
	plan := e.planMove(t, entry, "")
	ch := plan.Changes[0]
	if ch.Counts["chunks"].N != 5 || ch.Counts["chunks"].ByStatus[memrank.OntologyStatusProposed] != 2 ||
		!strings.Contains(strings.Join(ch.Notes, "\n"), "1 locked concept") {
		t.Fatalf("plan = %s, want 5 chunks, 2 proposals and the locked concept noted", diffJSON(ch))
	}
	rep := e.moveScheme(t, entry, connector.SchemeMoveToDocument, "")
	root := e.docRoot(t, rep.ToDocument)
	if doc, parent := e.chunkDoc(t, top); doc != rep.ToDocument || parent != root {
		t.Errorf("top-level proposal is in %s under %s, want %s under its root", doc, parent, rep.ToDocument)
	}
	if doc, parent := e.chunkDoc(t, under); doc != rep.ToDocument || parent != ids[1] {
		t.Errorf("nested proposal is in %s under %s, want %s under %s", doc, parent, rep.ToDocument, ids[1])
	}
	if r := e.row(t, top); r.Status != memrank.OntologyStatusProposed {
		t.Errorf("the proposal's status = %q, want it still proposed", r.Status)
	}
	s := schemeOf(e.tenantRead(t), "topics")
	if c := conceptNamed(s, "Market risk"); c == nil || !c.Locked || c.ChunkID != ids[1] {
		t.Errorf("the locked concept after the move = %+v", c)
	}
	// The read reports the proposals where it reports proposals of a document scheme.
	found := 0
	for _, p := range e.tenantRead(t).Proposals {
		if p.ChunkID == top || p.ChunkID == under {
			found++
		}
	}
	if found != 2 {
		t.Errorf("the read lists %d of the 2 moved proposals", found)
	}
}

// TestSchemeMove_FailureMidTransactionLeavesNothing: a statement of the move's
// transaction fails after the first one ran; both documents are as they were.
func TestSchemeMove_FailureMidTransactionLeavesNothing(t *testing.T) {
	assertFailureMidTransactionLeavesNothing(t, newSchemeDocEnv(t, ""))
}

// TestSchemeMove_FailureMidTransactionLeavesNothingOnPostgres: the same on the postgres
// tier.
func TestSchemeMove_FailureMidTransactionLeavesNothingOnPostgres(t *testing.T) {
	d, base := pgDocumentOrSkip(t)
	assertFailureMidTransactionLeavesNothing(t, newSchemeDocEnvOn(t, d, base, ""))
}

func assertFailureMidTransactionLeavesNothing(t *testing.T, e schemeDocEnv) {
	t.Helper()
	entry, ids, _ := e.threeLevelScheme(t)
	second := e.addInline(t, entry, "Operational risk", "") // a second top concept
	key, _, _ := e.d.ontologyTenantKey(e.opCtx)
	target := e.mustDo(t, e.opCtx, `{"op":"create_document","scope":"tenant","title":"Topics concepts"}`)
	targetDoc, targetRoot := target["document_id"].(string), target["root_chunk_id"].(string)
	// The parent update runs after every chunk's document_id was rewritten in the same
	// transaction. Two top concepts under the target's root break this index there:
	// a failure mid-transaction, on either tier.
	if err := e.d.exec(e.opCtx, key, `CREATE UNIQUE INDEX scheme_move_fail ON chunks(document_id) WHERE parent_id = '`+targetRoot+`'`); err != nil {
		t.Fatalf("index: %v", err)
	}
	cv := e.tenantRead(t).ContentVersion
	plan := e.planMove(t, entry, targetDoc)
	_, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: entry, To: connector.SchemeMoveToDocument,
		DocumentID: targetDoc, PlanFingerprint: plan.Fingerprint})
	if err == nil || !strings.Contains(err.Error(), "moving the chunks") {
		t.Fatalf("move = %v, want the transaction's failure", err)
	}
	e.assertUnmoved(t, entry, ids, cv)
	if doc, parent := e.chunkDoc(t, second); doc != e.ontology || parent != entry {
		t.Errorf("the second top concept is in %s under %s", doc, parent)
	}
	if n := len(e.mustDo(t, e.opCtx, `{"op":"query_chunks","scope":"tenant","document_id":"`+targetDoc+`"}`)["chunks"].([]any)); n != 1 {
		t.Errorf("the target document holds %d chunks after a failed move, want its root only", n)
	}
}

// TestSchemeMove_FailedBodyWriteUndoesTheMove: the chunks moved, then the scheme entry's
// body write failed; the chunks go back and the entry is as it was.
func TestSchemeMove_FailedBodyWriteUndoesTheMove(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry, ids, _ := e.threeLevelScheme(t)
	cv := e.tenantRead(t).ContentVersion
	docs := e.mustDo(t, e.opCtx, `{"op":"query_documents","scope":"tenant"}`)["documents"].([]any)
	plan := e.planMove(t, entry, "")
	inner := e.d.Store
	w := &beforeBodyWrite{Store: inner, marker: "@document", fail: errors.New("injected body-write failure")}
	e.d.Store = w
	_, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: entry, To: connector.SchemeMoveToDocument,
		PlanFingerprint: plan.Fingerprint})
	e.d.Store = inner
	if !w.fired.Load() || err == nil || !strings.Contains(err.Error(), "injected body-write failure") {
		t.Fatalf("move = %v (fired %v), want the injected body-write failure", err, w.fired.Load())
	}
	e.assertUnmoved(t, entry, ids, cv)
	if after := e.mustDo(t, e.opCtx, `{"op":"query_documents","scope":"tenant"}`)["documents"].([]any); len(after) != len(docs) {
		t.Errorf("the document a failed move created was left: %d documents, want %d", len(after), len(docs))
	}
}

// TestSchemeMove_EntryChangedDuringTheMoveUndoesIt: the entry's revision moved between
// the body write and the claim; the body and the chunks go back.
func TestSchemeMove_EntryChangedDuringTheMoveUndoesIt(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry, ids, _ := e.threeLevelScheme(t)
	key, _, _ := e.d.ontologyTenantKey(e.opCtx)
	cv := e.tenantRead(t).ContentVersion
	plan := e.planMove(t, entry, "")
	inner := e.d.Store
	w := &beforeBodyWrite{Store: inner, marker: "@document", hook: func() {
		if err := e.d.exec(e.opCtx, key, `UPDATE chunks SET revision = revision + 1 WHERE id = ?`, entry); err != nil {
			t.Errorf("bump: %v", err)
		}
	}}
	e.d.Store = w
	_, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: entry, To: connector.SchemeMoveToDocument,
		PlanFingerprint: plan.Fingerprint})
	e.d.Store = inner
	if !w.fired.Load() || err == nil || !strings.Contains(err.Error(), "changed during the move") {
		t.Fatalf("move = %v (fired %v), want the claim refused", err, w.fired.Load())
	}
	if err := e.d.exec(e.opCtx, key, `UPDATE chunks SET revision = revision - 1 WHERE id = ?`, entry); err != nil {
		t.Fatal(err)
	}
	e.assertUnmoved(t, entry, ids, cv)
}

// assertUnmoved checks the inline scheme is as it was before a failed move.
func (e schemeDocEnv) assertUnmoved(t *testing.T, entry string, ids []string, cv string) {
	t.Helper()
	parents := []string{entry, ids[0], ids[1]}
	for i, id := range ids {
		if doc, parent := e.chunkDoc(t, id); doc != e.ontology || parent != parents[i] {
			t.Errorf("concept %d is in %s under %s, want %s under %s", i, doc, parent, e.ontology, parents[i])
		}
	}
	g := e.mustDo(t, e.opCtx, `{"op":"get_chunk","scope":"tenant","id":"`+entry+`"}`)
	if b, _ := g["body"].(string); strings.Contains(b, "@document") {
		t.Errorf("the entry kept the failed move's body: %q", b)
	}
	read := e.tenantRead(t)
	if s := schemeOf(read, "topics"); s == nil || s.Document != "" || conceptNamed(s, "FX risk") == nil || conceptNamed(s, "FX risk").ChunkID != ids[2] {
		t.Errorf("scheme after a failed move = %+v", s)
	}
	if read.ContentVersion != cv {
		t.Errorf("content version after a failed move = %q, want %q", read.ContentVersion, cv)
	}
}

// TestSchemeMove_ReleasesAndDiffShowTheDocumentChange: the release the move takes reads
// as the ontology in force, and the diff from before the move names the scheme entry's
// change and the concepts' document, losing no concept.
func TestSchemeMove_ReleasesAndDiffShowTheDocumentChange(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry, ids, _ := e.threeLevelScheme(t)
	before := e.release(t)
	rep := e.moveScheme(t, entry, connector.SchemeMoveToDocument, "")
	if rep.Release == 0 {
		t.Fatalf("the move took no release: %s", diffJSON(rep))
	}
	if now := e.diffTo(t, rep.Release, 0); len(now) != 0 {
		t.Errorf("release %d differs from the ontology in force: %s", rep.Release, diffJSON(now))
	}
	diff := e.diffTo(t, before.Seq, rep.Release)
	if c, ok := diff[entry]; !ok || c.Change != connector.OntologyDiffChanged {
		t.Errorf("the scheme entry's change = %+v, want changed", c)
	}
	for id, c := range diff {
		if c.Change == connector.OntologyDiffRemoved || c.Change == connector.OntologyDiffAdded {
			t.Errorf("the diff %s %s: a move loses and adds no concept", c.Change, id)
		}
	}
	for _, id := range ids {
		if c, ok := diff[id]; !ok || !strings.Contains(diffJSON(c), rep.ToDocument) {
			t.Errorf("concept %s's change = %s, want it to name its document %s", id, diffJSON(c), rep.ToDocument)
		}
	}
}

// TestSchemeMove_AReadDuringTheMoveIsNotServedAfterIt: a read cached between the chunk
// move and the body write (the scheme's concepts gone from the main document, no
// @document yet) is never served once the move is done.
func TestSchemeMove_AReadDuringTheMoveIsNotServedAfterIt(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry, _, _ := e.threeLevelScheme(t)
	plan := e.planMove(t, entry, "")
	inner := e.d.Store
	var during OntologyRead
	w := &beforeBodyWrite{Store: inner, marker: "@document", hook: func() { during = e.tenantRead(t) }}
	e.d.Store = w
	rep, err := e.d.MoveOntologyScheme(e.opCtx, connector.MoveOntologySchemeRequest{Scheme: entry, To: connector.SchemeMoveToDocument,
		PlanFingerprint: plan.Fingerprint})
	e.d.Store = inner
	if err != nil || !w.fired.Load() {
		t.Fatalf("move = %v (fired %v)", err, w.fired.Load())
	}
	if s := schemeOf(during, "topics"); s == nil || len(s.Concepts) != 0 {
		t.Fatalf("the read during the move = %+v, want the scheme without concepts (the window this test is about)", s)
	}
	if s := schemeOf(e.tenantRead(t), "topics"); s == nil || s.Document != rep.ToDocument || len(s.Concepts) != 3 {
		t.Errorf("the read after the move = %+v, want its 3 concepts from document %s", s, rep.ToDocument)
	}
}

// TestSchemeMove_RollbackAcrossTheMoveIsRefusedUntilMovedBack: a rollback to a release
// taken before a move is refused while the concepts are in another document than the
// release kept them in, with nothing written; once moved back, it plans and applies.
func TestSchemeMove_RollbackAcrossTheMoveIsRefusedUntilMovedBack(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	entry, ids, _ := e.threeLevelScheme(t)
	before := e.release(t)
	rep := e.moveScheme(t, entry, connector.SchemeMoveToDocument, "")
	_, err := e.d.PlanOntology(e.opCtx, []connector.OntologyChange{{Op: connector.OntologyPlanRelease, Seq: before.Seq}})
	if !errors.Is(err, connector.ErrOntologyPlanInvalid) || !strings.Contains(err.Error(), "schemes/move") || !strings.Contains(err.Error(), "to: inline") {
		t.Fatalf("rollback plan across a move = %v, want invalid_request naming the move back", err)
	}
	if _, err := e.d.ApplyOntologyRollback(e.opCtx, before.Seq, "x"); !errors.Is(err, connector.ErrOntologyPlanInvalid) {
		t.Fatalf("rollback across a move = %v, want it refused", err)
	}
	if doc, _ := e.chunkDoc(t, ids[0]); doc != rep.ToDocument {
		t.Errorf("a refused rollback moved a concept to %s", doc)
	}

	// The other way: a release with the scheme in its document, then moved inline.
	inDoc := e.release(t)
	e.moveScheme(t, entry, connector.SchemeMoveToInline, "")
	_, err = e.d.PlanOntology(e.opCtx, []connector.OntologyChange{{Op: connector.OntologyPlanRelease, Seq: inDoc.Seq}})
	if !errors.Is(err, connector.ErrOntologyPlanInvalid) || !strings.Contains(err.Error(), "document_id "+rep.ToDocument) {
		t.Fatalf("rollback plan across a move inline = %v, want invalid_request naming document %s", err, rep.ToDocument)
	}

	// Moved back as the release kept it, the rollback to before plans and applies.
	e.addInline(t, ids[0], "Credit risk", "")
	plan := e.rollbackPlan(t, before.Seq)
	rb, err := e.d.ApplyOntologyRollback(e.opCtx, before.Seq, plan.Fingerprint)
	if err != nil {
		t.Fatalf("rollback after moving back: %v (%s)", err, diffJSON(rb))
	}
	if !rb.Matches {
		t.Errorf("rollback report = %s, want the release's content version", diffJSON(rb))
	}
	if s := schemeOf(e.tenantRead(t), "topics"); s == nil || conceptNamed(s, "Credit risk") != nil || len(s.Concepts) != 3 {
		t.Errorf("scheme after the rollback = %+v", s)
	}
}

// TestSchemeMove_TwoThousandConceptsWithinTheRowCap: a 2,000-concept inline scheme moves
// into a document and back under the default row cap, in batched statements.
func TestSchemeMove_TwoThousandConceptsWithinTheRowCap(t *testing.T) {
	d, base := documentFixtureWithRowCap(t, 10000)
	e := newSchemeDocEnvOn(t, d, base, "")
	entry := e.addEntry(t, "big", "A large scheme.\n")
	var b strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&b, "# g%04d\n", i)
		for k := 1; k < 10; k++ {
			fmt.Fprintf(&b, "## g%04d-%d\n", i, k)
		}
	}
	mj, _ := json.Marshal(b.String())
	e.mustDo(t, e.opCtx, `{"op":"import_md","scope":"tenant","document_id":"`+e.ontology+`","parent_id":"`+entry+`","markdown":`+string(mj)+`}`)
	s := schemeOf(e.tenantRead(t), "big")
	if s == nil || len(s.Concepts) != 2000 {
		t.Fatalf("big scheme = %d concepts, want 2000", len(s.Concepts))
	}
	first := s.Concepts[0].ChunkID
	start := time.Now()
	rep := e.moveScheme(t, entry, connector.SchemeMoveToDocument, "")
	if rep.Chunks != 2000 {
		t.Fatalf("moved %d chunks, want 2000", rep.Chunks)
	}
	if s := schemeOf(e.tenantRead(t), "big"); s == nil || len(s.Concepts) != 2000 || s.Concepts[0].ChunkID != first {
		t.Fatalf("after the move: %d concepts", len(s.Concepts))
	}
	e.moveScheme(t, entry, connector.SchemeMoveToInline, "")
	if s := schemeOf(e.tenantRead(t), "big"); s == nil || len(s.Concepts) != 2000 || s.Document != "" {
		t.Fatalf("after the move back: %+v", s)
	}
	t.Logf("2,000 concepts there and back in %s", time.Since(start))
}

// TestSchemeMove_InlinePastTheRowCapIsRefused: a move inline that would take the
// ontology document past what one SQL read returns is refused before anything moves.
func TestSchemeMove_InlinePastTheRowCapIsRefused(t *testing.T) {
	d, base := documentFixtureWithRowCap(t, 40)
	e := newSchemeDocEnvOn(t, d, base, "")
	doc := e.addBigScheme(t, "wide", 50)
	_, err := e.d.PlanOntology(e.opCtx, []connector.OntologyChange{{Op: connector.OntologyPlanMoveScheme, Entry: e.entryID(t, "wide")}})
	wantMoveRefused(t, "inline past the row cap", err, ErrSchemeMoveRefused, "row cap")
	if n := len(e.mustDo(t, e.opCtx, `{"op":"query_chunks","scope":"tenant","document_id":"`+doc+`","limit":100}`)["chunks"].([]any)); n < 40 {
		t.Errorf("the scheme document holds %d chunks after a refused move", n)
	}
}

// documentFixtureWithRowCap is documentFixture with the SQL row cap set to maxRows.
func documentFixtureWithRowCap(t *testing.T, maxRows int) (*Document, context.Context) {
	t.Helper()
	s, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	mgr, err := sqlmemtest.New(sqlmem.Config{Root: t.TempDir(), MaxRows: maxRows})
	if err != nil {
		t.Fatalf("sqlmem.New: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	ctx := tools.WithAgentName(authz.WithMode(context.Background(), authz.ModeCompat), "doc-agent")
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{AgentID: "a", UserID: "u1", TenantID: "tnt"})
	return &Document{Store: s, SqlMem: mgr, Bus: channels.NewBus()}, ctx
}

// TestWithoutDocumentDirective_RemovesEitherSpellingOnly: the @document lines go, in
// the bare and the bullet spelling; an example in a fence stays.
func TestWithoutDocumentDirective_RemovesEitherSpellingOnly(t *testing.T) {
	in := "Meaning.\n@document abc\n- `@document` def\n```\n@document example\n```\n@origin adopted\n"
	want := "Meaning.\n```\n@document example\n```\n@origin adopted\n"
	if got := withoutDocumentDirective(in); got != want {
		t.Errorf("withoutDocumentDirective = %q, want %q", got, want)
	}
	if got := withDocumentDirective("Meaning.\n@document old\n", "new"); got != "Meaning.\n@document new\n" {
		t.Errorf("withDocumentDirective = %q", got)
	}
}
