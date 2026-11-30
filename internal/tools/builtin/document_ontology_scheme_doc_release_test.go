package builtin

// document_ontology_scheme_doc_release_test.go — RFC GM P1.5 PR5: releases and rollback
// across the ontology's documents (RFC FO 3.4a condition 7). A release copies the
// concepts of every scheme document the ontology follows, a release read shows them as
// they were, the release diff compares them entry by entry, a rollback restores them in
// their own document, and a subject erasure reaches their copies.

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
)

// release takes a release of the tenant ontology.
func (e schemeDocEnv) release(t *testing.T) OntologyRelease {
	t.Helper()
	return takeRelease(t, e.d, e.opCtx, OntologyReleaseApply)
}

// diffTo is the release diff from release from to to (0: the ontology in force), by
// chunk id.
func (e schemeDocEnv) diffTo(t *testing.T, from, to int64) map[string]connector.OntologyEntryDiff {
	t.Helper()
	got, err := e.d.DiffOntologyReleases(e.opCtx, from, to)
	if err != nil {
		t.Fatalf("diff %d..%d: %v", from, to, err)
	}
	out := map[string]connector.OntologyEntryDiff{}
	for _, c := range got.Changes {
		out[c.ChunkID] = c
	}
	return out
}

// TestOntologyRelease_SchemeDocumentConceptsAreCopiedWithTheirDocument: a release
// copies the scheme document's concepts beside the main document's chunks, each with
// the document it is kept in, and records the content version and the fingerprint the
// live read and a plan compute for the same state.
func TestOntologyRelease_SchemeDocumentConceptsAreCopiedWithTheirDocument(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	child := e.addConcept(t, e.concept, "Regulatory reporting", "Returns filed.")
	rel := e.release(t)

	entries := releaseEntries(t, e.d, e.opCtx, rel.Seq)
	for _, id := range []string{e.concept, child} {
		if got, ok := entries[id]; !ok || got.documentID != e.schemeDoc {
			t.Errorf("release entry %s = %+v (copied %v), want it copied from the scheme document %s", id, got, ok, e.schemeDoc)
		}
	}
	if got := entries[child]; got.parentID != e.concept || got.body != "Returns filed." {
		t.Errorf("the narrower concept's copy = %+v, want its parent and body as stored", got)
	}
	if got := entries[e.ontRoot]; got.documentID != e.ontology {
		t.Errorf("the main root's copy = %+v, want it copied from the main document", got)
	}
	if read := e.tenantRead(t); rel.ContentVersion != read.ContentVersion {
		t.Errorf("release content_version %s, want the live read's %s", rel.ContentVersion, read.ContentVersion)
	}
	fp, err := e.d.ontologyPlanFingerprint(e.opCtx, mustTenantKey(t, e.d, e.opCtx), e.ontology)
	if err != nil {
		t.Fatal(err)
	}
	if rel.Fingerprint != fp {
		t.Errorf("release fingerprint %s, want the plan fingerprint %s (every document of the ontology)", rel.Fingerprint, fp)
	}
	md, err := e.d.GetOntologyRelease(e.opCtx, rel.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(md.ExportMD, "Regulatory reporting") || !strings.Contains(md.ExportMD, "Returns filed.") {
		t.Errorf("the release's Markdown does not hold the scheme document's concepts:\n%s", md.ExportMD)
	}
	// The scheme document's root is no entry: its concepts are rendered under the
	// scheme entry, as the reader reads them, with no heading of the root between.
	if strings.Contains(md.ExportMD, "File plan concepts") || !strings.Contains(md.ExportMD, "#### Compliance") {
		t.Errorf("the release's Markdown renders the scheme document's root, or not its concepts under the entry:\n%s", md.ExportMD)
	}
}

// TestOntologyRelease_ReadShowsSchemeDocumentConceptsAsTheyWere: a release read grafts
// the scheme document's concepts from the release's own copy: compared with the
// ontology it was taken of, it differs in nothing, and after a rename in the scheme
// document it still shows the old name.
func TestOntologyRelease_ReadShowsSchemeDocumentConceptsAsTheyWere(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	rel := e.release(t)
	if got := e.diffTo(t, rel.Seq, 0); len(got) != 0 {
		t.Fatalf("a release diffed against the ontology it was taken of = %s, want no change", diffJSON(got))
	}
	loaded, err := e.d.loadRelease(e.opCtx, mustTenantKey(t, e.d, e.opCtx), rel.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if it, ok := loaded.items[e.concept]; !ok || it.kind != planKindConcept || it.state.Name != "Compliance" {
		t.Errorf("the release read's entry for the concept = %+v (read %v), want the concept Compliance", it, ok)
	}
	if _, text, isErr := e.update(t, e.concept, map[string]any{"title": "Regulation"}); isErr {
		t.Fatalf("rename: %s", text)
	}
	if loaded, err = e.d.loadRelease(e.opCtx, mustTenantKey(t, e.d, e.opCtx), rel.Seq); err != nil {
		t.Fatal(err)
	}
	if it := loaded.items[e.concept]; it.state.Name != "Compliance" {
		t.Errorf("after a rename the release read shows %q, want the name it had, Compliance", it.state.Name)
	}
}

// TestOntologyDiff_SchemeDocumentConceptRenameAndRetire: the release diff compares a
// scheme document's concepts entry by entry: a rename keeps the chunk, so it is one
// changed entry, and a retire is a status change. Both between two releases and
// between a release and the ontology in force.
func TestOntologyDiff_SchemeDocumentConceptRenameAndRetire(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	other := e.addConcept(t, e.schemeRoot, "Finance", "Money matters.")
	first := e.release(t)
	if _, text, isErr := e.update(t, e.concept, map[string]any{"title": "Regulation"}); isErr {
		t.Fatalf("rename: %s", text)
	}
	if _, text, isErr := e.update(t, other, map[string]any{"status": memrank.OntologyStatusRetired}); isErr {
		t.Fatalf("retire: %s", text)
	}
	second := e.release(t)
	for _, to := range []int64{0, second.Seq} {
		got := e.diffTo(t, first.Seq, to)
		if len(got) != 2 {
			t.Errorf("diff %d..%d = %s, want the rename and the retire only", first.Seq, to, diffJSON(got))
		}
		if c := got[e.concept]; c.Change != connector.OntologyDiffChanged || c.Kind != planKindConcept ||
			strings.Join(c.Changed, ",") != connector.OntologyDiffRenamed || c.Before.Name != "Compliance" || c.After.Name != "Regulation" {
			t.Errorf("diff %d..%d of the renamed concept = %s, want one changed entry, renamed", first.Seq, to, diffJSON(c))
		}
		if c := got[other]; c.Change != connector.OntologyDiffChanged || strings.Join(c.Changed, ",") != connector.OntologyDiffStatus ||
			c.After.Status != memrank.OntologyStatusRetired {
			t.Errorf("diff %d..%d of the retired concept = %s, want a status change to retired", first.Seq, to, diffJSON(c))
		}
	}
}

// TestOntologyDiff_DroppingDocumentReferenceShowsTheSchemeAndItsConcepts: dropping
// @document from a scheme entry is a directive change of the scheme (its document),
// and its concepts leave the read: each is removed, and says which document it was
// kept in.
func TestOntologyDiff_DroppingDocumentReferenceShowsTheSchemeAndItsConcepts(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	rel := e.release(t)
	entry := e.entryID(t, "file-plan")
	if _, text, isErr := e.update(t, entry, map[string]any{"body": "A large adopted file plan.\n@origin adopted\n"}); isErr {
		t.Fatalf("drop @document: %s", text)
	}
	got := e.diffTo(t, rel.Seq, 0)
	if c := got[entry]; c.Change != connector.OntologyDiffChanged || strings.Join(c.Changed, ",") != connector.OntologyDiffDirectives ||
		!strings.Contains(string(c.Before.Directives), e.schemeDoc) || strings.Contains(string(c.After.Directives), e.schemeDoc) {
		t.Errorf("the scheme entry's diff = %s, want a directive change dropping the document", diffJSON(c))
	}
	c := got[e.concept]
	if c.Change != connector.OntologyDiffRemoved {
		t.Fatalf("the scheme document's concept's diff = %s, want removed", diffJSON(c))
	}
	var dirs map[string]any
	_ = json.Unmarshal(c.Before.Directives, &dirs)
	if dirs["document"] != e.schemeDoc {
		t.Errorf("the removed concept's directives = %s, want its document %s", c.Before.Directives, e.schemeDoc)
	}
}

// TestReleaseErasure_SchemeDocumentEntryIsRedacted: a subject erasure reaches the
// entries a release copied from a scheme document by the rule it applies to the main
// document's: an entry holding the subject's key that the release does not show to be
// something else (here a chunk under a proposal, which no release copies) is redacted,
// in the entry and in the release's Markdown; a concept carrying the same key, which
// the release shows to be a concept, stays.
func TestReleaseErasure_SchemeDocumentEntryIsRedacted(t *testing.T) {
	e := newSchemeDocEnv(t, "")
	const key = "acme-ltd"
	fields := `,"fields":{"registry_key":"` + key + `"}`
	e.mustDo(t, e.opCtx, `{"op":"update_chunk","scope":"tenant","id":"`+e.concept+`","revision":`+
		jsonInt(e.revision(t, e.concept))+fields+`}`)
	proposed := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+e.schemeRoot+
		`","title":"Clients","status":"proposed"}`)["id"].(string)
	held := e.mustDo(t, e.opCtx, `{"op":"create_chunk","scope":"tenant","document_id":"`+e.schemeDoc+`","parent_id":"`+proposed+
		`","title":"Acme Ltd","body":"Run by Jane Roe."`+fields+`}`)["id"].(string)
	rel := e.release(t)
	if got, ok := releaseEntries(t, e.d, e.opCtx, rel.Seq)[held]; !ok || got.documentID != e.schemeDoc {
		t.Fatalf("the release did not copy the scheme document's chunk %s (%+v); the test does not reach its state", held, got)
	}

	got, err := e.d.EraseSubjectsFromReleases(e.opCtx, []SubjectBinding{{NaturalKey: key}}, false)
	if err != nil {
		t.Fatalf("erase: %v", err)
	}
	if got.Entries != 1 {
		t.Errorf("erasure = %+v, want the one scheme-document entry", got)
	}
	const erased = `SELECT count(*) FROM ontology_release_entries WHERE release_seq = ? AND chunk_id = ? AND body_sha = ? AND title = ?`
	if releaseCount(t, e.d, e.opCtx, erased, rel.Seq, held, releaseErasedSHA, releaseErasedTitle) != 1 {
		t.Error("the scheme document's entry was not redacted")
	}
	if releaseCount(t, e.d, e.opCtx, erased, rel.Seq, e.concept, releaseErasedSHA, releaseErasedTitle) != 0 {
		t.Error("the concept, which the release shows to be one, was redacted")
	}
	md, err := e.d.GetOntologyRelease(e.opCtx, rel.Seq)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(md.ExportMD, "Jane Roe") || strings.Contains(md.ExportMD, "Acme Ltd") {
		t.Errorf("the release's Markdown still holds the erased entry:\n%s", md.ExportMD)
	}
}
