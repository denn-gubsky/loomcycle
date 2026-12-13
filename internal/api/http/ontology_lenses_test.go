package http

import "testing"

// TestOntologyAPI_ReadListsTheDeclaredLenses (RFC HU P4): the Ontology page's read
// carries the Lenses section as written — each lens with in_force and its issues — and
// leaves the field out without such a section.
func TestOntologyAPI_ReadListsTheDeclaredLenses(t *testing.T) {
	s, mi := ontologyFixture(t)
	replaceOntologyWithSections(t, s, mi, []ontologyTestChunk{
		{title: "Classes", body: "@section classes\n", kids: []ontologyTestChunk{{title: "Claim"}}},
		{title: "Schemes", body: "@section schemes\n", kids: []ontologyTestChunk{{title: "traits", body: "@lens obligations\n"}}},
		{title: "Lenses", body: "@section lenses\n", kids: []ontologyTestChunk{
			{title: "obligations", body: "@kind subspace\n@anchors capital requirements\n@anchors reporting duties\n"},
			{title: "plain", body: "@kind raw\n@anchors not taken by a raw lens\n"},
		}},
	})
	got := s.getOntology(t, mi.Tenant)
	if len(got.Lenses) != 2 {
		t.Fatalf("lenses = %d, want 2", len(got.Lenses))
	}
	if l := got.Lenses[0]; !l.InForce || l.Name != "obligations" || len(l.Anchors) != 2 {
		t.Errorf("obligations: %+v", l)
	}
	if l := got.Lenses[1]; l.InForce || len(l.Issues) == 0 {
		t.Errorf("plain (a raw lens with anchors): in force %v, issues %v", l.InForce, l.Issues)
	}

	replaceOntologyWithSections(t, s, mi, schemesLayout(false))
	if got := s.getOntology(t, mi.Tenant); got.Lenses != nil {
		t.Errorf("an ontology without a Lenses section reads %d lenses", len(got.Lenses))
	}
}
