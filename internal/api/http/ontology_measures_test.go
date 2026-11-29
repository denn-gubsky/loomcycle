package http

import "testing"

// TestOntologyAPI_ReadListsTheDeclaredMeasures (RFC GM P8.1): the Ontology page's read
// carries the Measures section as written — each measure with in_force and its issues —
// and leaves the field out without such a section.
func TestOntologyAPI_ReadListsTheDeclaredMeasures(t *testing.T) {
	s, mi := ontologyFixture(t)
	replaceOntologyWithSections(t, s, mi, []ontologyTestChunk{
		{title: "Classes", body: "@section classes\n", kids: []ontologyTestChunk{{title: "Claim", body: "- `published` date\n"}}},
		{title: "Schemes", body: "@section schemes\n", kids: []ontologyTestChunk{{title: "traits"}}},
		{title: "Measures", body: "@section measures\n", kids: []ontologyTestChunk{
			{title: "volume", body: "@taxonomy traits\n@members Claim\n@period day by published\n@factor one = 1\n@acl analysts\n"},
			{title: "count", body: "@taxonomy traits\n@members Claim\n@period day by published\n@factor one = 1\n@acl analysts\n"},
		}},
	})
	got := s.getOntology(t, mi.Tenant)
	if len(got.Measures) != 2 {
		t.Fatalf("measures = %d, want 2", len(got.Measures))
	}
	if !got.Measures[0].InForce || got.Measures[0].Name != "volume" {
		t.Errorf("volume: %+v", got.Measures[0])
	}
	if got.Measures[1].InForce || len(got.Measures[1].Issues) == 0 {
		t.Errorf("count (a reserved name): in force %v, issues %v", got.Measures[1].InForce, got.Measures[1].Issues)
	}

	replaceOntologyWithSections(t, s, mi, schemesLayout(false))
	if got := s.getOntology(t, mi.Tenant); got.Measures != nil {
		t.Errorf("an ontology without a Measures section reads %d measures", len(got.Measures))
	}
}
