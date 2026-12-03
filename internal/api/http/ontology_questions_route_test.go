package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
)

// TestOntologyRoute_GetCarriesQuestionsForTheOperator (RFC GQ P7.3): GET /v1/_ontology
// carries the Questions section's questions, each with its sources and issues, for the
// operator's Ontology page, and a member's read carries none of them.
func TestOntologyRoute_GetCarriesQuestionsForTheOperator(t *testing.T) {
	s, mi := ontologyFixture(t)
	replaceOntologyWithSections(t, s, mi, []ontologyTestChunk{
		{title: "Classes", body: "@section classes", kids: []ontologyTestChunk{{title: "Memo"}}},
		{title: "Questions", body: "@section questions", kids: []ontologyTestChunk{
			{title: "Retention", kids: []ontologyTestChunk{
				{title: "Which memo sets the retention period?", body: "@expect key memo:retention\n@expect path /memos/retention"},
			}},
			{title: "Nobody wrote the sources yet"},
		}},
	})
	s.confirmOntology(t, mi)

	got := s.getOntology(t, mi.Tenant)
	if len(got.Questions) != 2 {
		t.Fatalf("GET /v1/_ontology questions = %+v, want two", got.Questions)
	}
	q := got.Questions[0]
	if q.Question != "Which memo sets the retention period?" || q.ChunkID == "" || len(q.Sources) != 2 ||
		q.Sources[0].Form != meminject.ExpectFormKey || q.Sources[0].Value != "memo:retention" ||
		len(q.Groups) != 1 || q.Groups[0] != "Retention" {
		t.Errorf("first question = %+v", q)
	}
	if iss := strings.Join(got.Questions[1].Issues, "; "); !strings.Contains(iss, meminject.IssueQuestionNeedsExpect) {
		t.Errorf("the question with no @expect carries issues %q", iss)
	}
	for _, n := range got.Notes {
		if strings.Contains(n, meminject.IssueQuestionNeedsExpect) {
			t.Errorf("a question's issue reached the notes: %q", n)
		}
	}

	member := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "m", Scopes: []string{auth.ScopeRunsCreate}})
	rec := httptest.NewRecorder()
	s.handleOntology(rec, httptest.NewRequest(http.MethodGet, "/v1/_ontology", nil).WithContext(member))
	if rec.Code != http.StatusOK {
		t.Fatalf("member GET = %d: %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); strings.Contains(body, `"questions"`) || strings.Contains(body, "retention period") {
		t.Errorf("a member's read carries the questions: %s", body)
	}

	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	rec = httptest.NewRecorder()
	s.handleOntology(rec, httptest.NewRequest(http.MethodGet, "/v1/_ontology", nil).WithContext(op))
	if !strings.Contains(rec.Body.String(), "retention period") {
		t.Errorf("a tenant operator's read carries no questions: %s", rec.Body.String())
	}
}
