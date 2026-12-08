package http

// ontology_scheme_document_test.go — POST /v1/_ontology/schemes/document (RFC GM P1.5,
// plan question 3): give an empty scheme a scheme document.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/memberpath"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

func (s *Server) postSchemeDocument(ctx context.Context, tenant, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/_ontology/schemes/document?tenant="+tenant, strings.NewReader(body)).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.handleOntologySchemeDocument(rec, req)
	return rec
}

// tenantDocuments is how many documents the tenant scope of mi holds.
func (s *Server) tenantDocuments(t *testing.T, mi memInject) int {
	t.Helper()
	res, err := s.ontologyDocument().Execute(s.ontologyDocCtx(context.Background(), mi),
		ontologyJSON(map[string]any{"op": "query_documents", "scope": "tenant", "limit": 1000}))
	if err != nil || res.IsError {
		t.Fatalf("query_documents: %v %s", err, res.Text)
	}
	var out struct {
		Documents []json.RawMessage `json:"documents"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil {
		t.Fatal(err)
	}
	return len(out.Documents)
}

func schemeNamed(schemes []meminject.OntologyScheme, name string) *meminject.OntologyScheme {
	for i := range schemes {
		if schemes[i].Name == name {
			return &schemes[i]
		}
	}
	return nil
}

// schemeDocumentFixture is a tenant ontology with an empty scheme (topics), one with an
// inline concept (inline), one already naming a document (named), one @locked (locked),
// and one retired (old).
func schemeDocumentFixture(t *testing.T) (*Server, memInject) {
	t.Helper()
	s, mi := ontologyFixture(t)
	other := s.importBigScheme(t, mi, "Named concepts", 1)
	replaceOntologyWithSections(t, s, mi, []ontologyTestChunk{
		{title: "Schemes", body: "@section schemes\n", kids: []ontologyTestChunk{
			{title: "topics", body: "What the corpus is about.\n"},
			{title: "inline", kids: []ontologyTestChunk{{title: "One"}}},
			{title: "named", body: "@document " + other + "\n"},
			{title: "locked", body: "Kept as published.\n@locked\n"},
			{title: "old"},
		}},
	})
	old := schemeNamed(s.getOntology(t, mi.Tenant).Schemes, "old")
	if old == nil {
		t.Fatal("no scheme old in the fixture")
	}
	rev, err := s.ontologyChunkRevision(s.ontologyDocCtx(context.Background(), mi), s.ontologyDocument(), old.ChunkID)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.ontologyDocument().Execute(s.ontologyDocCtx(context.Background(), mi), ontologyJSON(map[string]any{
		"op": "update_chunk", "scope": "tenant", "id": old.ChunkID, "status": meminject.OntologyStatusRetired, "revision": rev}))
	if err != nil || res.IsError {
		t.Fatalf("retire old: %v %s", err, res.Text)
	}
	return s, mi
}

// TestOntologySchemeDocument_CreatesTheDocumentAndPointsTheSchemeAtIt: 200 with the
// document and its path, and GET /v1/_ontology then reads the scheme from it.
func TestOntologySchemeDocument_CreatesTheDocumentAndPointsTheSchemeAtIt(t *testing.T) {
	s, mi := schemeDocumentFixture(t)
	rec := s.postSchemeDocument(context.Background(), mi.Tenant, `{"scheme":"topics"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST = %d %s", rec.Code, rec.Body.String())
	}
	var got struct {
		Scheme, DocumentID, Path, ContentVersion string
	}
	var raw map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatal(err)
	}
	got.Scheme, got.DocumentID, got.Path, got.ContentVersion = raw["scheme"], raw["document_id"], raw["path"], raw["content_version"]
	if got.Scheme != "topics" || got.DocumentID == "" || got.Path != meminject.OntologyPath+"-schemes/topics" || got.ContentVersion == "" {
		t.Fatalf("answer = %s", rec.Body.String())
	}
	sc := schemeNamed(s.getOntology(t, mi.Tenant).Schemes, "topics")
	if sc == nil || sc.Document != got.DocumentID || len(sc.Concepts) != 0 {
		t.Fatalf("GET /v1/_ontology reads topics as %+v", sc)
	}
}

// TestOntologySchemeDocument_RefusalsAnswerTheirCodeAndLeaveNoDocument: each refusal has
// its status and code, and none leaves a document behind — the locked entry's included,
// which is refused only after the document was created.
func TestOntologySchemeDocument_RefusalsAnswerTheirCodeAndLeaveNoDocument(t *testing.T) {
	s, mi := schemeDocumentFixture(t)
	before := s.tenantDocuments(t, mi)
	runPlane := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "bot",
		Scopes: []string{auth.ScopeTenant}, Restrictions: auth.Restrictions{Agents: []string{"chat"}}})
	for _, c := range []struct {
		name string
		ctx  context.Context
		body string
		code int
		err  string
	}{
		{"no scheme", context.Background(), `{}`, http.StatusBadRequest, "invalid_body"},
		{"unknown field", context.Background(), `{"scheme":"topics","doc":"x"}`, http.StatusBadRequest, "invalid_body"},
		{"unknown scheme", context.Background(), `{"scheme":"nope"}`, http.StatusNotFound, "scheme_not_found"},
		{"has @document", context.Background(), `{"scheme":"named"}`, http.StatusConflict, "scheme_has_document"},
		{"inline concepts", context.Background(), `{"scheme":"inline"}`, http.StatusConflict, "scheme_not_empty"},
		{"retired", context.Background(), `{"scheme":"old"}`, http.StatusConflict, "scheme_retired"},
		{"locked", context.Background(), `{"scheme":"locked"}`, http.StatusConflict, "entry_locked"},
		{"inside a run", tools.WithRunID(context.Background(), "r_1"), `{"scheme":"topics"}`, http.StatusForbidden, "forbidden"},
		{"a run-plane token", runPlane, `{"scheme":"topics"}`, http.StatusForbidden, "forbidden"},
	} {
		rec := s.postSchemeDocument(c.ctx, mi.Tenant, c.body)
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.code || body.Code != c.err {
			t.Errorf("%s = %d %s; want %d %s", c.name, rec.Code, rec.Body.String(), c.code, c.err)
		}
	}
	if n := s.tenantDocuments(t, mi); n != before {
		t.Errorf("refused calls left %d documents; want %d", n, before)
	}
	if sc := schemeNamed(s.getOntology(t, mi.Tenant).Schemes, "topics"); sc == nil || sc.Document != "" {
		t.Errorf("a refused call pointed topics at a document: %+v", sc)
	}
}

// TestOntologySchemeDocument_TenantOperatorCannotTargetAnotherTenant: ?tenant= is an
// admin's focus. A tenant operator naming another tenant acts on its own, which has no
// such scheme, and the other tenant's scheme is untouched; an admin naming it acts there.
func TestOntologySchemeDocument_TenantOperatorCannotTargetAnotherTenant(t *testing.T) {
	s, mi := schemeDocumentFixture(t)
	operator := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "globex", Subject: "o", Scopes: []string{auth.ScopeTenant}})
	if rec := s.postSchemeDocument(operator, mi.Tenant, `{"scheme":"topics"}`); rec.Code != http.StatusNotFound {
		t.Errorf("another tenant's operator = %d %s; want 404", rec.Code, rec.Body.String())
	}
	if sc := schemeNamed(s.getOntology(t, mi.Tenant).Schemes, "topics"); sc == nil || sc.Document != "" {
		t.Fatalf("another tenant's operator changed topics: %+v", sc)
	}
	admin := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "globex", Subject: "a", Scopes: []string{auth.ScopeAdmin}})
	if rec := s.postSchemeDocument(admin, mi.Tenant, `{"scheme":"topics"}`); rec.Code != http.StatusOK {
		t.Errorf("an admin focused on %s = %d %s; want 200", mi.Tenant, rec.Code, rec.Body.String())
	}
}

// TestOntologySchemeDocument_IsAnOperatorWrite: the route has adopt's scope and is
// carved out of the member path as adopt is.
func TestOntologySchemeDocument_IsAnOperatorWrite(t *testing.T) {
	if got, want := requiredScopeFor(http.MethodPost, "/v1/_ontology/schemes/document"), requiredScopeFor(http.MethodPost, "/v1/_ontology/adopt"); got != want || got != auth.ScopeTenant {
		t.Errorf("scope = %q, want %q as POST /v1/_ontology/adopt", got, want)
	}
	if !memberpath.CarvedOut(http.MethodPost, "/v1/_ontology/schemes/document") {
		t.Error("the route is open to the member path")
	}
}

// TestCreateOntologySchemeDocument_TenantOperatorCannotTargetAnotherTenant: the
// connector method the gRPC CreateOntologySchemeDocument RPC calls confines a tenant
// operator as the route does. Naming another tenant acts on its own, which has no such
// scheme (scheme_not_found), and leaves the other tenant's scheme untouched; an admin
// naming it acts there and is answered with that tenant.
func TestCreateOntologySchemeDocument_TenantOperatorCannotTargetAnotherTenant(t *testing.T) {
	s, mi := schemeDocumentFixture(t)
	operator := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "globex", Subject: "o", Scopes: []string{auth.ScopeTenant}})
	_, err := s.CreateOntologySchemeDocument(operator, connector.CreateOntologySchemeDocumentRequest{Tenant: mi.Tenant, Scheme: "topics"})
	var ref *connector.OntologySchemeDocumentRefusal
	if !errors.As(err, &ref) || ref.Code != connector.SchemeDocNotFound {
		t.Errorf("another tenant's operator = %v; want %s", err, connector.SchemeDocNotFound)
	}
	if sc := schemeNamed(s.getOntology(t, mi.Tenant).Schemes, "topics"); sc == nil || sc.Document != "" {
		t.Fatalf("another tenant's operator changed topics: %+v", sc)
	}
	admin := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "globex", Subject: "a", Scopes: []string{auth.ScopeAdmin}})
	res, err := s.CreateOntologySchemeDocument(admin, connector.CreateOntologySchemeDocumentRequest{Tenant: mi.Tenant, Scheme: "topics"})
	if err != nil || res.Tenant != mi.Tenant || res.DocumentID == "" {
		t.Fatalf("an admin focused on %s = %+v, %v", mi.Tenant, res, err)
	}
	if sc := schemeNamed(s.getOntology(t, mi.Tenant).Schemes, "topics"); sc == nil || sc.Document != res.DocumentID {
		t.Errorf("topics reads as %+v; want document %s", sc, res.DocumentID)
	}
}

// TestCreateOntologySchemeDocument_RefusalCarriesTheCode: a refusal reaches every
// transport as a connector refusal with the Document's code, and the operator check
// keeps a run-plane token off here, not only at the route.
func TestCreateOntologySchemeDocument_RefusalCarriesTheCode(t *testing.T) {
	s, mi := schemeDocumentFixture(t)
	runPlane := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "bot",
		Scopes: []string{auth.ScopeTenant}, Restrictions: auth.Restrictions{Agents: []string{"chat"}}})
	for _, c := range []struct {
		name string
		ctx  context.Context
		req  connector.CreateOntologySchemeDocumentRequest
		code string
	}{
		{"a run-plane token", runPlane, connector.CreateOntologySchemeDocumentRequest{Scheme: "topics"}, connector.SchemeDocForbidden},
		{"has @document", context.Background(), connector.CreateOntologySchemeDocumentRequest{Tenant: mi.Tenant, Scheme: "named"}, "scheme_has_document"},
		{"no scheme", context.Background(), connector.CreateOntologySchemeDocumentRequest{Tenant: mi.Tenant}, connector.SchemeDocInvalid},
	} {
		_, err := s.CreateOntologySchemeDocument(c.ctx, c.req)
		var ref *connector.OntologySchemeDocumentRefusal
		if !errors.As(err, &ref) || ref.Code != c.code {
			t.Errorf("%s = %v; want %s", c.name, err, c.code)
		}
	}
}

// TestSchemeDocumentCodes_ConnectorMatchesTheDocument: the connector names the codes the
// Document answers with; a drift would map a refusal to the wrong status on gRPC.
func TestSchemeDocumentCodes_ConnectorMatchesTheDocument(t *testing.T) {
	for _, p := range [][2]string{
		{connector.SchemeDocInvalid, builtin.SchemeDocCodeInvalid},
		{connector.SchemeDocForbidden, builtin.SchemeDocCodeForbidden},
		{connector.SchemeDocNotFound, builtin.SchemeDocCodeNotFound},
		{connector.SchemeDocCreateRefused, builtin.SchemeDocCodeCreateRefused},
		{connector.SchemeDocUnavailable, builtin.SchemeDocCodeUnavailable},
		{connector.SchemeDocPlanRequired, builtin.SchemeDocCodePlanRequired},
		{connector.SchemeDocPlanStale, builtin.SchemeDocCodePlanStale},
	} {
		if p[0] != p[1] {
			t.Errorf("connector code %q, the Document's %q", p[0], p[1])
		}
	}
}
