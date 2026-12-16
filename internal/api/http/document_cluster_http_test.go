package http

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HU P5: Document op=cluster reaches the HTTP surface through
// POST /v1/_document, as every Document op does. The clustering itself is the
// tool's (internal/tools/builtin/document_cluster_test.go); this pins the
// route's share on a store that keeps no vectors (SQLite, no embedder).

// clusterLensOntologyMD is a confirmed-able ontology with one raw lens, plain.
const clusterLensOntologyMD = "# Tenant Ontology\n\n" +
	"## Classes\n@section classes\n\n### Provision\n\n" +
	"## Lenses\n@section lenses\n\n### plain\n@kind raw\n"

// installClusterOntology writes md as the tenant ontology of tnt, confirmed,
// as the tool's operator.
func installClusterOntology(t *testing.T, f *browseFixture, md string) {
	t.Helper()
	op := tools.WithCallerTier(f.writer, tools.TierOperatorPlane)
	mj, _ := json.Marshal(md)
	out := f.op(t, op, `{"op":"import_md","scope":"tenant","markdown":`+string(mj)+`}`)
	docID, _ := out["document_id"].(string)
	root, _ := out["root_chunk_id"].(string)
	pj, _ := json.Marshal(meminject.OntologyPath)
	f.op(t, op, fmt.Sprintf(`{"op":"set_path","scope":"tenant","id":%q,"path":%s}`, docID, pj))
	g := f.op(t, op, fmt.Sprintf(`{"op":"get_chunk","scope":"tenant","id":%q}`, root))
	rev, _ := g["revision"].(float64)
	f.op(t, op, fmt.Sprintf(`{"op":"update_chunk","scope":"tenant","id":%q,"status":%q,"revision":%d}`,
		root, meminject.OntologyConfirmedStatus, int(rev)))
}

// Without vectors the tenant operator's cluster call is a success that says
// why nothing was clustered, and writes no draft.
func TestDocumentClusterHTTP_WithoutVectorsAnswersVectorsFalseAndWritesNothing(t *testing.T) {
	f := newBrowseFixture(t)
	installClusterOntology(t, f, clusterLensOntologyMD)
	operator := auth.Principal{TenantID: "tnt", Subject: "ops", Scopes: []string{auth.ScopeTenant}}

	rec := f.call(t, operator, "POST", "/v1/_document", `{"op":"cluster","scope":"tenant","lens":"plain","levels":2,"min_size":3}`)
	if rec.Code != 200 {
		t.Fatalf("cluster: %d %s", rec.Code, rec.Body.String())
	}
	var rep struct {
		Lens     *string         `json:"lens"`
		Vectors  *bool           `json:"vectors"`
		Note     string          `json:"note"`
		DryRun   *bool           `json:"dry_run"`
		Inputs   map[string]any  `json:"inputs"`
		Clusters []any           `json:"clusters"`
		Draft    json.RawMessage `json:"draft"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
		t.Fatalf("decode: %v\n%s", err, rec.Body.String())
	}
	if rep.Vectors == nil || *rep.Vectors || rep.Note == "" || rep.Draft != nil {
		t.Errorf("answer = %s; want vectors false with a note and no draft", rec.Body.String())
	}
	if rep.Lens == nil || *rep.Lens != "plain" || rep.DryRun == nil || *rep.DryRun || rep.Clusters == nil {
		t.Errorf("answer = %s; want lens plain, dry_run false and an empty clusters list", rec.Body.String())
	}
	if rep.Inputs["levels"] != float64(2) || rep.Inputs["min_size"] != float64(3) || rep.Inputs["runs"] != float64(5) {
		t.Errorf("inputs = %v; want the call's levels and min_size, and the default runs", rep.Inputs)
	}

	ls := f.call(t, operator, "POST", "/v1/_path", `{"op":"ls","scope":"tenant","path":"/","recursive":true}`)
	if ls.Code != 200 || !strings.Contains(ls.Body.String(), meminject.OntologyPath) {
		t.Fatalf("ls /: %d %s; want the ontology listed", ls.Code, ls.Body.String())
	}
	if strings.Contains(ls.Body.String(), "/taxonomies") {
		t.Errorf("a cluster call without vectors wrote under /taxonomies: %s", ls.Body.String())
	}
}

// The tool's refusals reach the route as the tool's own: a lens the ontology
// does not declare is refused, naming lens_unavailable.
func TestDocumentClusterHTTP_UnknownLensIsRefusedAsTheToolRefusesIt(t *testing.T) {
	f := newBrowseFixture(t)
	installClusterOntology(t, f, clusterLensOntologyMD)
	operator := auth.Principal{TenantID: "tnt", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	rec := f.call(t, operator, "POST", "/v1/_document", `{"op":"cluster","scope":"tenant","lens":"nosuch"}`)
	if rec.Code != 422 || !strings.Contains(rec.Body.String(), "lens_unavailable") {
		t.Fatalf("cluster with an unknown lens: %d %s; want 422 naming lens_unavailable", rec.Code, rec.Body.String())
	}
}

// RFC HU P6: op=cluster_edit reaches the route as every Document op does, its
// refusals as the tool's own: a draft that does not exist is named so.
func TestDocumentClusterHTTP_ClusterEditOfAMissingDraftIsRefusedAsTheToolRefusesIt(t *testing.T) {
	f := newBrowseFixture(t)
	installClusterOntology(t, f, clusterLensOntologyMD)
	operator := auth.Principal{TenantID: "tnt", Subject: "ops", Scopes: []string{auth.ScopeTenant}}
	rec := f.call(t, operator, "POST", "/v1/_document",
		`{"op":"cluster_edit","scope":"tenant","draft":"/taxonomies/.drafts/none","action":"rename","id":"c1","name":"x"}`)
	if rec.Code == 200 || !strings.Contains(rec.Body.String(), "cluster_edit: no draft") {
		t.Fatalf("cluster_edit of a missing draft: %d %s; want the tool's refusal", rec.Code, rec.Body.String())
	}
}
