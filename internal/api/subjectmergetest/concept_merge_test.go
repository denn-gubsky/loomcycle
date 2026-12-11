package subjectmergetest

// Concept merge (RFC HU P3): {op: merge, entry, into} for two concepts of one scheme,
// planned over HTTP and MCP of one server.

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// TestPlanOntology_ConceptMergeIsTheSameOverHTTPAndMCP: the plan of merging Risk into
// Reporting carries the concept_merge job block, with Risk's tag moving to Reporting's,
// and HTTP and MCP give the same plan, every field. (Applying it is the Document tool's
// update_chunk, which this server does not register; the builtin tests apply it.)
func TestPlanOntology_ConceptMergeIsTheSameOverHTTPAndMCP(t *testing.T) {
	e := newEnv(t)
	risk, reporting := e.seedRetagPlan()
	changes := []connector.OntologyChange{{Op: connector.OntologyPlanMerge, Entry: risk, Into: reporting}}
	var first connector.PlanOntologyResult
	for i, s := range []planSurface{{"http", (*env).planHTTP}, {"mcp", (*env).planMCP}} {
		p, o := s.plan(e, operator, changes)
		if !o.ok {
			t.Fatalf("%s: plan refused: %s %s", s.name, o.code, o.raw)
		}
		p = normalizedPlan(p)
		if i == 0 {
			first = p
			ch := p.Changes[0]
			if ch.Op != connector.OntologyPlanMerge || ch.Job == nil || ch.Job.Kind != "concept_merge" || ch.Risk != connector.OntologyRiskStales ||
				!reflect.DeepEqual(ch.Job.TagMoves, []connector.OntologyTagMove{{From: "topics/risk", To: "topics/reporting"}}) {
				t.Fatalf("http plan = %+v job %+v, want a concept_merge topics/risk -> topics/reporting", ch, ch.Job)
			}
			continue
		}
		if !reflect.DeepEqual(p, first) {
			a, _ := json.Marshal(p)
			b, _ := json.Marshal(first)
			t.Errorf("%s answered\n%s\nhttp answered\n%s", s.name, a, b)
		}
	}
}
