package http

// ontology_scheme_page_test.go — RFC GM P1.5 PR6 (condition 9): GET /v1/_ontology cuts a
// scheme at 500 concepts, and GET /v1/_ontology/schemes/concepts pages the rest.

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
)

// importBigScheme imports a scheme document of n concepts (groups of a top concept and
// nine narrower ones) into the tenant scope and returns its id.
func (s *Server) importBigScheme(t *testing.T, mi memInject, title string, n int) string {
	t.Helper()
	var b strings.Builder
	b.WriteString("# " + title + "\n\n")
	for i := 0; i < n; i++ {
		if i%10 == 0 {
			fmt.Fprintf(&b, "## g%04d\n", i/10)
		} else {
			fmt.Fprintf(&b, "### g%04d-%d\n", i/10, i%10)
		}
	}
	res, err := s.ontologyDocument().Execute(s.ontologyDocCtx(context.Background(), mi),
		ontologyJSON(map[string]any{"op": "import_md", "scope": "tenant", "markdown": b.String()}))
	if err != nil || res.IsError {
		t.Fatalf("import_md: %v %s", err, res.Text)
	}
	var out struct {
		DocumentID string `json:"document_id"`
	}
	if err := json.Unmarshal([]byte(res.Text), &out); err != nil || out.DocumentID == "" {
		t.Fatalf("import_md answer %s: %v", res.Text, err)
	}
	return out.DocumentID
}

// bigSchemesFixture is a tenant ontology whose Schemes section names one scheme
// document per size, each scheme called s<size>.
func bigSchemesFixture(t *testing.T, sizes ...int) (*Server, memInject, map[string]string) {
	t.Helper()
	s, mi := ontologyFixture(t)
	docs := map[string]string{}
	var entries []ontologyTestChunk
	for _, n := range sizes {
		name := fmt.Sprintf("s%d", n)
		docs[name] = s.importBigScheme(t, mi, name+" concepts", n)
		entries = append(entries, ontologyTestChunk{title: name, body: "@document " + docs[name] + "\n"})
	}
	replaceOntologyWithSections(t, s, mi, []ontologyTestChunk{
		{title: "Schemes", body: "@section schemes\n", kids: entries},
	})
	return s, mi, docs
}

// fullSchemeRead is the tenant's cached read of one scheme, every concept.
func (s *Server) fullSchemeRead(t *testing.T, mi memInject, name string) []meminject.OntologyConcept {
	t.Helper()
	read, err := s.ontologyDocument().OntologyTermsFromTree(s.ontologyDocCtx(context.Background(), mi), "tenant", meminject.OntologyPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range read.Schemes {
		if sc.Name == name {
			return sc.Concepts
		}
	}
	t.Fatalf("no scheme %q in the read", name)
	return nil
}

// TestOntologyAPI_SchemeOver500ConceptsIsCutWithTotalAndNext: GET /v1/_ontology carries
// the first 500 concepts of a scheme of 600, in read order, with concepts_total and
// concepts_next; a scheme of 500 comes whole, without either.
func TestOntologyAPI_SchemeOver500ConceptsIsCutWithTotalAndNext(t *testing.T) {
	s, mi, _ := bigSchemesFixture(t, 600, 500)
	full := s.fullSchemeRead(t, mi, "s600")

	got := map[string]meminject.OntologyScheme{}
	for _, sc := range s.getOntology(t, mi.Tenant).Schemes {
		got[sc.Name] = sc
	}
	big := got["s600"]
	if len(big.Concepts) != 500 || big.ConceptsTotal != 600 || big.ConceptsNext != full[499].ChunkID {
		t.Fatalf("s600: %d concepts, total %d, next %q; want 500, 600, %q",
			len(big.Concepts), big.ConceptsTotal, big.ConceptsNext, full[499].ChunkID)
	}
	for i, c := range big.Concepts {
		if c.ChunkID != full[i].ChunkID {
			t.Fatalf("concept %d is %s, want %s (read order)", i, c.Name, full[i].Name)
		}
	}
	if fits := got["s500"]; len(fits.Concepts) != 500 || fits.ConceptsTotal != 0 || fits.ConceptsNext != "" {
		t.Errorf("s500: %d concepts, total %d, next %q; want it whole", len(fits.Concepts), fits.ConceptsTotal, fits.ConceptsNext)
	}
	if n := len(s.fullSchemeRead(t, mi, "s600")); n != 600 {
		t.Errorf("after the answer was cut the read holds %d concepts, want 600", n)
	}
}

type schemePage struct {
	Scheme         string                      `json:"scheme"`
	DocumentID     string                      `json:"document_id"`
	ContentVersion string                      `json:"content_version"`
	Total          int                         `json:"total"`
	Concepts       []meminject.OntologyConcept `json:"concepts"`
	Next           *string                     `json:"next"`
}

func (s *Server) schemeConcepts(ctx context.Context, query url.Values) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/v1/_ontology/schemes/concepts?"+query.Encode(), nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	s.handleOntologySchemeConcepts(rec, req)
	return rec
}

// TestOntologySchemeConcepts_PagesEveryConceptOnceInReadOrder: three pages of a scheme
// of 1,200 concepts return each concept once, in the read's order (preorder), and the
// last names no next.
func TestOntologySchemeConcepts_PagesEveryConceptOnceInReadOrder(t *testing.T) {
	s, mi, docs := bigSchemesFixture(t, 1200)
	full := s.fullSchemeRead(t, mi, "s1200")
	var got []meminject.OntologyConcept
	after := ""
	for pages := 1; ; pages++ {
		if pages > 3 {
			t.Fatal("more than three pages of 500 for 1,200 concepts")
		}
		q := url.Values{"tenant": {mi.Tenant}, "scheme": {"s1200"}}
		if after != "" {
			q.Set("after", after)
		}
		rec := s.schemeConcepts(context.Background(), q)
		if rec.Code != http.StatusOK {
			t.Fatalf("page %d = %d: %s", pages, rec.Code, rec.Body.String())
		}
		var p schemePage
		if err := json.Unmarshal(rec.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		if p.Scheme != "s1200" || p.DocumentID != docs["s1200"] || p.Total != 1200 || p.ContentVersion == "" {
			t.Fatalf("page %d header = %+v", pages, p)
		}
		got = append(got, p.Concepts...)
		if p.Next == nil {
			if pages != 3 {
				t.Errorf("the last page was page %d, want 3", pages)
			}
			break
		}
		after = *p.Next
	}
	seen := map[string]bool{}
	for _, c := range got {
		if seen[c.ChunkID] {
			t.Fatalf("concept %s was paged twice", c.Name)
		}
		seen[c.ChunkID] = true
	}
	if len(got) != len(full) {
		t.Fatalf("paged %d concepts, want %d", len(got), len(full))
	}
	for i := range full {
		if got[i].ChunkID != full[i].ChunkID {
			t.Fatalf("concept %d is %s, want %s (read order)", i, got[i].Name, full[i].Name)
		}
	}
}

// TestOntologySchemeConcepts_Refusals: each refusal has its status and code.
func TestOntologySchemeConcepts_Refusals(t *testing.T) {
	s, mi, docs := bigSchemesFixture(t, 30)
	for _, c := range []struct {
		q    url.Values
		code int
		err  string
	}{
		{url.Values{"scheme": {"s30"}, "limit": {"0"}}, http.StatusBadRequest, "invalid_limit"},
		{url.Values{"scheme": {"s30"}, "limit": {"501"}}, http.StatusBadRequest, "invalid_limit"},
		{url.Values{"scheme": {"s30"}, "limit": {"ten"}}, http.StatusBadRequest, "invalid_limit"},
		{url.Values{"scheme": {"nope"}}, http.StatusNotFound, "scheme_not_found"},
		{url.Values{"scheme": {"s30"}, "after": {docs["s30"]}}, http.StatusConflict, "cursor_stale"},
	} {
		c.q.Set("tenant", mi.Tenant)
		rec := s.schemeConcepts(context.Background(), c.q)
		var body struct {
			Code string `json:"code"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		if rec.Code != c.code || body.Code != c.err {
			t.Errorf("%s = %d %s; want %d %s", c.q.Encode(), rec.Code, rec.Body.String(), c.code, c.err)
		}
	}
	rec := s.schemeConcepts(context.Background(), url.Values{"tenant": {mi.Tenant}, "scheme": {"s30"}, "limit": {"7"}})
	var p schemePage
	if err := json.Unmarshal(rec.Body.Bytes(), &p); rec.Code != http.StatusOK || err != nil || len(p.Concepts) != 7 || p.Next == nil {
		t.Errorf("limit 7 = %d %s; want 7 concepts and a next", rec.Code, rec.Body.String())
	}
	if rec := (&Server{}).schemeConcepts(context.Background(), url.Values{"scheme": {"s30"}}); rec.Code != http.StatusServiceUnavailable ||
		!strings.Contains(rec.Body.String(), "ontology_unavailable") {
		t.Errorf("without SQL Memory = %d %s; want 503 ontology_unavailable", rec.Code, rec.Body.String())
	}
}

// TestOntologySchemeConcepts_TenantOperatorCannotFocusAnotherTenant: ?tenant= is an
// admin's focus. A tenant operator naming another tenant reads its own, which has no
// such scheme; an admin naming it reads it.
func TestOntologySchemeConcepts_TenantOperatorCannotFocusAnotherTenant(t *testing.T) {
	s, mi, _ := bigSchemesFixture(t, 30)
	q := url.Values{"tenant": {mi.Tenant}, "scheme": {"s30"}}
	operator := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "globex", Subject: "o", Scopes: []string{auth.ScopeTenant}})
	if rec := s.schemeConcepts(operator, q); rec.Code != http.StatusNotFound {
		t.Errorf("another tenant's operator = %d %s; want 404", rec.Code, rec.Body.String())
	}
	admin := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "globex", Subject: "a", Scopes: []string{auth.ScopeAdmin}})
	if rec := s.schemeConcepts(admin, q); rec.Code != http.StatusOK {
		t.Errorf("an admin focused on %s = %d %s; want 200", mi.Tenant, rec.Code, rec.Body.String())
	}
}

// TestOntologySchemeConcepts_IsGatedAsTheOntologyRead: the route has GET
// /v1/_ontology's scope.
func TestOntologySchemeConcepts_IsGatedAsTheOntologyRead(t *testing.T) {
	if got, want := requiredScopeFor(http.MethodGet, "/v1/_ontology/schemes/concepts"), requiredScopeFor(http.MethodGet, "/v1/_ontology"); got != want || got != auth.ScopeTenant {
		t.Errorf("scope = %q, want %q as GET /v1/_ontology", got, want)
	}
}
