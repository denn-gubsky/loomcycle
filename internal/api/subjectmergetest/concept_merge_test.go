package subjectmergetest

// Concept merge (RFC HU P3): {op: merge, entry, into} for two concepts of one scheme,
// planned over HTTP and MCP of one server, then applied by the operator with
// POST /v1/_document update_chunk merge_into and the plan's fingerprint.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// TestPlanOntology_ConceptMergeIsTheSameOverHTTPAndMCP: the plan of merging Risk into
// Reporting carries the concept_merge job block, with Risk's tag moving to Reporting's,
// and HTTP and MCP give the same plan, every field. Applied over HTTP without the
// fingerprint it is refused plan_required; with it, the job runs to done.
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

	apply := func(fp string) (int, map[string]any) {
		rev := e.docCall(fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, risk))["revision"]
		body := fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"revision":%v,"merge_into":%q,"plan_fingerprint":%q}`, risk, rev, reporting, fp)
		resp, raw := e.do(http.MethodPost, "/v1/_document", operator, body, nil)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return resp.StatusCode, out
	}
	if code, out := apply(""); code != http.StatusConflict || out["code"] != "plan_required" {
		t.Fatalf("merge without a fingerprint = %d %v, want 409 plan_required", code, out)
	}
	code, out := apply(first.Fingerprint)
	job, _ := out["merge_job"].(map[string]any)
	if code != http.StatusOK || job == nil || job["kind"] != "concept_merge" || job["state"] != "done" {
		t.Fatalf("merge with the fingerprint = %d %v, want 200 and a concept_merge done", code, out)
	}
	tags := e.docCall(`{"op":"query_documents","scope":"tenant","tag":"topics/reporting/credit-risk"}`)
	if docs, _ := tags["documents"].([]any); len(docs) != 1 {
		t.Errorf("documents tagged topics/reporting/credit-risk after the merge = %v, want the credit memo", tags)
	}
}
