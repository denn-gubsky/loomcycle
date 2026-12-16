package subjectmergetest

// Accepting a whole-scheme proposal (RFC HU P6): POST /v1/_ontology/proposals, the
// AcceptOntologyChange RPC and the MCP ontology tool's op accept make the same write
// and answer the same scheme_accepted report, over one real server each.

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
)

// schemeAcceptOntologyMD has no Schemes section (the proposal carries one) and a lens
// in force, which the proposal names.
const schemeAcceptOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n### Document\n\n" +
	"## Lenses\n@section lenses\n\n### plain\n@kind raw\n"

// seedSchemeProposal confirms schemeAcceptOntologyMD and files a whole scheme with a
// lens, as a run would; it returns the proposal's chunk id.
func (e *env) seedSchemeProposal() string {
	e.t.Helper()
	out := e.opDocCall(fmt.Sprintf(`{"op":"import_md","scope":"tenant","markdown":%q}`, schemeAcceptOntologyMD))
	id, root := out["document_id"].(string), out["root_chunk_id"].(string)
	e.opDocCall(fmt.Sprintf(`{"op":"set_path","scope":"tenant","id":%q,"path":%q}`, id, meminject.OntologyPath))
	rev := e.opDocCall(fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, root))["revision"]
	e.opDocCall(fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"status":%q,"revision":%v}`, root, meminject.OntologyConfirmedStatus, rev))
	p := e.docCall(`{"op":"propose_entity","scope":"tenant","section":"schemes","name":"Stances","body":"How texts stand.",
		"header":{"origin":"generated","lens":"plain"},
		"concepts":[{"name":"For","notation":"F","children":[{"name":"Strongly for"}]},{"name":"Against","alt":["Opposed"]}]}`)
	chunk, _ := p["chunk_id"].(string)
	if chunk == "" {
		e.t.Fatalf("propose_entity answered no chunk_id: %v", p)
	}
	return chunk
}

// TestAcceptOntologyChange_SchemeProposalSameAnswerOnEveryTransport: each transport, on
// its own server seeded alike, accepts the whole scheme with its concepts (the Schemes
// section added, @lens written), and the scheme_accepted reports are the same.
func TestAcceptOntologyChange_SchemeProposalSameAnswerOnEveryTransport(t *testing.T) {
	var first *connector.OntologySchemeAcceptReport
	for _, s := range acceptSurfaces {
		e := newEnv(t)
		proposal := e.seedSchemeProposal()
		o := s.accept(e, operator, proposal, "")
		if !o.ok {
			t.Fatalf("%s: accept refused: %s %s", s.name, o.code, o.raw)
		}
		rep := o.res.SchemeAccepted
		if o.res.Tenant != tenant || rep == nil || o.res.ChangeAccepted != nil {
			t.Fatalf("%s: accept = %s, want scheme_accepted alone", s.name, o.raw)
		}
		if rep.Scheme != "Stances" || rep.Concepts != 3 || !rep.SectionCreated {
			t.Errorf("%s: scheme_accepted = %+v", s.name, rep)
		}
		read, err := e.doc.OntologyTermsFromTree(e.docCtx(), "tenant", meminject.OntologyPath)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, sc := range read.Schemes {
			if sc.Name == "Stances" {
				found = true
				if sc.Lens != "plain" || len(sc.Concepts) != 3 {
					t.Errorf("%s: the scheme in force = %+v", s.name, sc)
				}
			}
		}
		if !found {
			t.Errorf("%s: the scheme is not in force", s.name)
		}
		if first == nil {
			first = rep
		} else if !reflect.DeepEqual(rep, first) {
			a, _ := json.Marshal(rep)
			b, _ := json.Marshal(first)
			t.Errorf("%s report = %s\nhttp = %s", s.name, a, b)
		}
	}
}

// TestAcceptOntologyChange_SchemeProposalSameRefusalOnEveryTransport: a member is turned
// away at each transport's scope gate, and a scheme proposal whose lens left force
// since it was filed is invalid_proposal on all three, writing nothing.
func TestAcceptOntologyChange_SchemeProposalSameRefusalOnEveryTransport(t *testing.T) {
	e := newEnv(t)
	proposal := e.seedSchemeProposal()
	read, err := e.doc.OntologyTermsFromTree(e.docCtx(), "tenant", meminject.OntologyPath)
	if err != nil {
		t.Fatal(err)
	}
	lens := ""
	for _, l := range read.Lenses {
		if l.Name == "plain" {
			lens = l.ChunkID
		}
	}
	rev := e.opDocCall(fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, lens))["revision"]
	// An anchor on a raw lens is an issue: the lens goes out of force.
	e.opDocCall(fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"body":"@kind raw\n@anchors a\n"}`, lens, rev))
	for _, s := range acceptSurfaces {
		if o := s.accept(e, member, proposal, ""); o.ok || o.code != "insufficient_scope" {
			t.Errorf("%s: a member's accept: ok=%v code %q (%.200s), want refused at the scope gate", s.name, o.ok, o.code, o.raw)
		}
		if o := s.accept(e, operator, proposal, ""); o.ok || o.code != "invalid_proposal" {
			t.Errorf("%s: a lens out of force: ok=%v code %q (%.300s), want invalid_proposal", s.name, o.ok, o.code, o.raw)
		}
	}
	after, err := e.doc.OntologyTermsFromTree(e.docCtx(), "tenant", meminject.OntologyPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(after.Schemes) != 0 {
		t.Errorf("a refused accept put schemes in force: %+v", after.Schemes)
	}
}

// TestAcceptOntologyChange_SchemeMarginsReachTheAcceptOnEveryTransport: the margins a
// placements job takes (RFC HU P6) reach the accept on each transport: a margin over 1
// is invalid_proposal on all three, writing nothing, and valid margins accept the
// scheme with the same report. The scheme names no draft, so no job is started and
// each report's job is empty (the job itself: document_scheme_placements_job_test.go).
func TestAcceptOntologyChange_SchemeMarginsReachTheAcceptOnEveryTransport(t *testing.T) {
	var first *connector.OntologySchemeAcceptReport
	for _, s := range acceptSurfaces {
		e := newEnv(t)
		proposal := e.seedSchemeProposal()
		e.acceptMargins = map[string]float64{"2": 1.5}
		if o := s.accept(e, operator, proposal, ""); o.ok || o.code != "invalid_proposal" || !strings.Contains(o.raw, "margins") {
			t.Errorf("%s: margin 1.5: ok=%v code %q (%.300s), want invalid_proposal naming margins", s.name, o.ok, o.code, o.raw)
		}
		read, err := e.doc.OntologyTermsFromTree(e.docCtx(), "tenant", meminject.OntologyPath)
		if err != nil {
			t.Fatal(err)
		}
		if len(read.Schemes) != 0 {
			t.Errorf("%s: a refused accept put schemes in force", s.name)
		}
		e.acceptMargins = map[string]float64{"1": -1, "2": 0.05}
		o := s.accept(e, operator, proposal, "")
		if !o.ok || o.res.SchemeAccepted == nil {
			t.Fatalf("%s: accept with margins refused: %s %s", s.name, o.code, o.raw)
		}
		rep := o.res.SchemeAccepted
		if rep.Job != "" {
			t.Errorf("%s: a scheme with no draft started job %q", s.name, rep.Job)
		}
		if first == nil {
			first = rep
		} else if !reflect.DeepEqual(rep, first) {
			t.Errorf("%s report = %+v, http = %+v", s.name, rep, first)
		}
	}
}
