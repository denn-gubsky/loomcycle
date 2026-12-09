package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC HU P1 — one level of a scheme as a document tree over HTTP.

func (s *Server) getSchemeTree(ctx context.Context, q url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/_ontology/schemes/tree?"+q.Encode(), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.handleOntologySchemeTree(rec, req)
	return rec
}

// TestOntologySchemeTreeRoute_ListsALevelForAMember — the route is a read open to the
// member path, as GET /v1/_ontology is, asking read document. On a confirmed ontology it
// answers the scheme's top with each concept's members, a concept's direct documents,
// and the tenant it read.
func TestOntologySchemeTreeRoute_ListsALevelForAMember(t *testing.T) {
	gate, st := tokenAuthServer(t, "legacy")
	memberScopes, _ := auth.GrantableUserScopes("tenant")
	seedToken(t, st, "lct_member", "acme", "bob", memberScopes, time.Time{})
	if reached, code := runMW(t, gate, http.MethodGet, "/v1/_ontology/schemes/tree", "lct_member"); !reached || code == http.StatusForbidden {
		t.Errorf("a member on GET /v1/_ontology/schemes/tree = %d reached=%v, want admitted as GET /v1/_ontology", code, reached)
	}
	if sf, ok := authz.HTTPSurface(http.MethodGet, "/v1/_ontology/schemes/tree"); !ok || sf.Action != "read" || sf.Type != "document" {
		t.Errorf("GET /v1/_ontology/schemes/tree asks %+v (governed %v), want read document", sf, ok)
	}
	if got, want := requiredScopeFor(http.MethodGet, "/v1/_ontology/schemes/tree"), requiredScopeFor(http.MethodGet, "/v1/_ontology"); got != want {
		t.Errorf("scope = %q, want %q as GET /v1/_ontology", got, want)
	}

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
	page, err := doc.TenantSchemeConceptsPage(dctx, "topics", "", 500)
	if err != nil {
		t.Fatal(err)
	}
	market := ""
	for _, c := range page.Concepts {
		if c.Tag == "topics/risk/market-risk" {
			market = c.ChunkID
		}
	}
	if market == "" {
		t.Fatalf("no market-risk concept in %+v", page.Concepts)
	}
	placed := call(map[string]any{"op": "create_document", "scope": "tenant", "title": "Market note", "path": "/kb/market", "type": "Provision"})["document_id"].(string)
	ch := call(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": placed, "title": "Part", "body": "text"})["id"].(string)
	call(map[string]any{"op": "link_chunks", "scope": "tenant", "from_id": ch, "to_id": market, "kind": "subject"})

	decode := func(rec *httptest.ResponseRecorder) connector.OntologySchemeTreeResult {
		t.Helper()
		if rec.Code != http.StatusOK {
			t.Fatalf("tree = %d %s", rec.Code, rec.Body.String())
		}
		var res connector.OntologySchemeTreeResult
		if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
			t.Fatal(err)
		}
		return res
	}
	top := decode(s.getSchemeTree(context.Background(), url.Values{"tenant": {mi.Tenant}, "scheme": {"topics"}}))
	if top.Tenant != mi.Tenant || top.Scheme.Members != 1 || len(top.Children) != 1 || top.Children[0].Tag != "topics/risk" ||
		top.Children[0].Members != 1 || top.Children[0].DirectMembers != 0 || !top.Children[0].HasChildren {
		t.Errorf("top = %+v, want tenant %s, members 1, one child topics/risk with 1 member under it", top, mi.Tenant)
	}
	leaf := decode(s.getSchemeTree(context.Background(), url.Values{"tenant": {mi.Tenant}, "scheme": {"topics"}, "node": {"topics/risk/market-risk"}}))
	if len(leaf.Documents) != 1 || leaf.Documents[0].DocumentID != placed || leaf.Documents[0].Path != "/kb/market" ||
		leaf.Documents[0].Title != "Market note" || leaf.Documents[0].Placement == nil {
		t.Errorf("market-risk documents = %+v, want the placed document with its path and placement", leaf.Documents)
	}
}

// TestOntologySchemeTreeRoute_Refusals — each refusal has its status and code.
func TestOntologySchemeTreeRoute_Refusals(t *testing.T) {
	s, mi := ontologyFixture(t)
	s.confirmOntology(t, mi)
	for _, c := range []struct {
		q    url.Values
		code int
		err  string
	}{
		{url.Values{}, http.StatusBadRequest, "invalid_scheme"},
		{url.Values{"scheme": {"topics"}, "limit": {"0"}}, http.StatusBadRequest, "invalid_limit"},
		{url.Values{"scheme": {"topics"}, "limit": {"501"}}, http.StatusBadRequest, "invalid_limit"},
		{url.Values{"scheme": {"topics"}, "limit": {"ten"}}, http.StatusBadRequest, "invalid_limit"},
		{url.Values{"scheme": {"topics"}, "include_proposed": {"maybe"}}, http.StatusBadRequest, "invalid_include_proposed"},
		{url.Values{"scheme": {"nope"}}, http.StatusNotFound, "scheme_not_found"},
	} {
		c.q.Set("tenant", mi.Tenant)
		rec := s.getSchemeTree(context.Background(), c.q)
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.code || body.Code != c.err {
			t.Errorf("%s = %d %s; want %d %s", c.q.Encode(), rec.Code, rec.Body.String(), c.code, c.err)
		}
	}
	if rec := (&Server{}).getSchemeTree(context.Background(), url.Values{"scheme": {"topics"}}); rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "ontology_unavailable") {
		t.Errorf("without SQL Memory = %d %s; want 503 ontology_unavailable", rec.Code, rec.Body.String())
	}
}
