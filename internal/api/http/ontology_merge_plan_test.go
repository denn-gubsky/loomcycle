package http

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// TestOntologyPlanRoute_MergeCarriesInto (RFC GQ P7.10): the route's body decoder, which
// refuses unknown keys, admits a merge's into and hands it to the plan: a survivor that
// is not a class in force is 404 entry_not_found naming it, into on any other op is 400
// invalid_request, and a merge without into is 400 too.
func TestOntologyPlanRoute_MergeCarriesInto(t *testing.T) {
	s, mi := ontologyFixture(t)
	entry := installPlanOntology(t, s, mi)
	code, out := s.postPlan(t, context.Background(), mi.Tenant, fmt.Sprintf(`{"changes":[{"op":"merge","entry":%q,"into":"no-such-class"}]}`, entry))
	if code != http.StatusNotFound || out["code"] != "entry_not_found" || !strings.Contains(fmt.Sprint(out["error"]), "no-such-class") {
		t.Errorf("merge into an unknown class = %d %v, want 404 entry_not_found naming it", code, out)
	}
	code, out = s.postPlan(t, context.Background(), mi.Tenant, fmt.Sprintf(`{"changes":[{"op":"retire","entry":%q,"into":%q}]}`, entry, entry))
	if code != http.StatusBadRequest || out["code"] != "invalid_request" {
		t.Errorf("into on a retire = %d %v, want 400 invalid_request", code, out)
	}
	code, out = s.postPlan(t, context.Background(), mi.Tenant, fmt.Sprintf(`{"changes":[{"op":"merge","entry":%q}]}`, entry))
	if code != http.StatusBadRequest || out["code"] != "invalid_request" {
		t.Errorf("a merge without into = %d %v, want 400 invalid_request", code, out)
	}
}
