package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC HU P3 — placing documents under a scheme's concepts in bulk over HTTP.

func (s *Server) postPlacements(ctx context.Context, tenant, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/_ontology/placements?tenant="+tenant, strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.handleOntologyPlacements(rec, req)
	return rec
}

// placementsFixture is a confirmed schemeMoveOntologyMD ontology with one Provision
// document; it returns the server, its tenant and the document's id.
func placementsFixture(t *testing.T) (*Server, memInject, string) {
	t.Helper()
	s, mi := ontologyFixture(t)
	doc, dctx := s.ontologyDocument(), s.ontologyDocCtx(context.Background(), mi)
	call := func(v map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(v)
		res, err := doc.Execute(dctx, b)
		if err != nil || res.IsError {
			t.Fatalf("%v: %v %s", v["op"], err, res.Text)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Text), &out)
		return out
	}
	out := call(map[string]any{"op": "import_md", "scope": "tenant", "markdown": schemeMoveOntologyMD})
	call(map[string]any{"op": "set_path", "scope": "tenant", "id": out["document_id"], "path": meminject.OntologyPath})
	root := out["root_chunk_id"].(string)
	call(map[string]any{"op": "update_chunk", "scope": "tenant", "id": root, "status": meminject.OntologyConfirmedStatus,
		"revision": call(map[string]any{"op": "get_chunk", "scope": "tenant", "id": root})["revision"]})
	placed := call(map[string]any{"op": "create_document", "scope": "tenant", "title": "Market note", "path": "/kb/market", "type": "Provision"})["document_id"].(string)
	return s, mi, placed
}

// TestOntologyPlacementsRoute_OperatorPlacesAndAMemberIsRefused — the route is the
// operator's write: the gate refuses a member and admits the tenant operator, asking
// write document, and the handler refuses a member itself. An operator's dry run writes
// nothing; the call itself adds, the tree lists the document, a move takes it to the
// narrower concept, and the call that wrote is audited with the counts and no title.
func TestOntologyPlacementsRoute_OperatorPlacesAndAMemberIsRefused(t *testing.T) {
	gate, st := tokenAuthServer(t, "legacy")
	memberScopes, _ := auth.GrantableUserScopes("tenant")
	seedToken(t, st, "lct_member", "acme", "bob", memberScopes, time.Time{})
	seedToken(t, st, "lct_operator", "acme", "ops", []string{auth.ScopeTenant}, time.Time{})
	if reached, code := runMW(t, gate, http.MethodPost, "/v1/_ontology/placements", "lct_member"); reached || code != http.StatusForbidden {
		t.Errorf("a member on POST /v1/_ontology/placements = %d reached=%v, want 403", code, reached)
	}
	if reached, code := runMW(t, gate, http.MethodPost, "/v1/_ontology/placements", "lct_operator"); !reached || code == http.StatusForbidden {
		t.Errorf("the tenant operator on POST /v1/_ontology/placements = %d reached=%v, want admitted", code, reached)
	}
	if sf, ok := authz.HTTPSurface(http.MethodPost, "/v1/_ontology/placements"); !ok || sf.Action != "write" || sf.Type != "document" {
		t.Errorf("POST /v1/_ontology/placements asks %+v (governed %v), want write document", sf, ok)
	}

	s, mi, placed := placementsFixture(t)
	sink := &recordingSink{}
	s.reviewAudit = sink
	member := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "m", Scopes: []string{auth.ScopeRunsCreate}})
	if rec := s.postPlacements(member, mi.Tenant, `{"scheme":"topics","changes":[{"document_id":"`+placed+`","add":"topics/risk"}]}`); rec.Code != http.StatusForbidden {
		t.Errorf("a member's call = %d %s, want 403", rec.Code, rec.Body.String())
	}
	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	decode := func(rec *httptest.ResponseRecorder) connector.OntologyPlacementsResult {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("placements = %d %s", rec.Code, rec.Body.String())
		}
		var res connector.OntologyPlacementsResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(rec.Body.String(), "Market note") {
			t.Errorf("the answer carries a title: %s", rec.Body.String())
		}
		return res
	}
	add := `{"scheme":"topics","changes":[{"document_id":"` + placed + `","add":"topics/risk"}]`
	dry := decode(s.postPlacements(op, mi.Tenant, add+`,"dry_run":true}`))
	if !dry.DryRun || dry.Tenant != mi.Tenant || dry.Results[0].Outcome != connector.PlacementAdded || len(sink.events) != 0 {
		t.Fatalf("dry run = %+v, audit %d; want added, nothing recorded", dry, len(sink.events))
	}
	tree := func(node string) []string {
		t.Helper()
		res, err := s.OntologySchemeTree(op, connector.OntologySchemeTreeRequest{Tenant: mi.Tenant, Scheme: "topics", Node: node})
		if err != nil {
			t.Fatal(err)
		}
		ids := []string{}
		for _, d := range res.Documents {
			ids = append(ids, d.DocumentID)
		}
		return ids
	}
	if got := tree("topics/risk"); len(got) != 0 {
		t.Fatalf("after the dry run the tree lists %v, want nothing", got)
	}

	if res := decode(s.postPlacements(op, mi.Tenant, add+`}`)); res.Results[0].Outcome != connector.PlacementAdded {
		t.Fatalf("add = %+v", res)
	}
	if got := tree("topics/risk"); !reflect.DeepEqual(got, []string{placed}) {
		t.Errorf("tree after add = %v, want [%s]", got, placed)
	}
	move := decode(s.postPlacements(op, mi.Tenant, `{"scheme":"topics","changes":[{"document_id":"`+placed+`","add":"topics/risk/market-risk","remove":"topics/risk"}]}`))
	if r := move.Results[0]; r.Outcome != connector.PlacementMoved || r.AddOutcome != connector.PlacementAdded || r.RemoveOutcome != connector.PlacementRemoved {
		t.Errorf("move = %+v, want moved (added, removed)", r)
	}
	if got, gotLeaf := tree("topics/risk"), tree("topics/risk/market-risk"); len(got) != 0 || !reflect.DeepEqual(gotLeaf, []string{placed}) {
		t.Errorf("tree after move: risk %v, market-risk %v; want only market-risk", got, gotLeaf)
	}
	if len(sink.events) != 2 {
		t.Fatalf("audit records = %d, want one per call that wrote (2)", len(sink.events))
	}
	ev := sink.events[1]
	if ev.Action != "placement_changed" || ev.TargetTenant != mi.Tenant || ev.PlacementScheme != "topics" ||
		ev.PlacementCounts[connector.PlacementMoved] != 1 || ev.ActorSubject != "o" {
		t.Errorf("audit = %+v, want placement_changed for topics with moved 1 by o", ev)
	}
}

// TestOntologyPlacementsRoute_Refusals — each whole-call refusal has its status and code.
func TestOntologyPlacementsRoute_Refusals(t *testing.T) {
	s, mi, placed := placementsFixture(t)
	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	many := make([]string, 501)
	for i := range many {
		many[i] = `{"document_id":"` + placed + `","add":"topics/risk"}`
	}
	for _, c := range []struct {
		body string
		code int
		err  string
	}{
		{`{"scheme":"topics"`, http.StatusBadRequest, "invalid_body"},
		{`{"scheme":"topics","changes":[],"extra":1}`, http.StatusBadRequest, "invalid_body"},
		{`{"changes":[{"document_id":"x","add":"topics/risk"}]}`, http.StatusBadRequest, "invalid_request"},
		{`{"scheme":"topics","changes":[]}`, http.StatusBadRequest, "invalid_request"},
		{`{"scheme":"topics","changes":[` + strings.Join(many, ",") + `]}`, http.StatusBadRequest, "invalid_request"},
		{`{"scheme":"nope","changes":[{"document_id":"x","add":"topics/risk"}]}`, http.StatusNotFound, "scheme_not_found"},
	} {
		rec := s.postPlacements(op, mi.Tenant, c.body)
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.code || body.Code != c.err {
			t.Errorf("%.80s = %d %s; want %d %s", c.body, rec.Code, rec.Body.String(), c.code, c.err)
		}
	}
	if rec := (&Server{}).postPlacements(context.Background(), "", `{"scheme":"topics","changes":[{"document_id":"x","add":"y"}]}`); rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "ontology_unavailable") {
		t.Errorf("without SQL Memory = %d %s; want 503 ontology_unavailable", rec.Code, rec.Body.String())
	}
}
