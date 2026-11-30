package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// RFC GQ P7.4b — run_questions on accepting a proposal and on rolling back to a
// release: the run before the write and the run after it, never a run for a write that
// was refused. The fixtures have no embedder, so a question whose source resolves is
// not_run and one whose source names nothing is unresolved; the search itself is the
// builtin's tests' (document_ontology_questions_compare_test.go).

// addTestQuestions writes a Questions section into mi's tenant ontology: one question
// whose source names nothing, one whose source is a document filed here.
func addTestQuestions(t *testing.T, s *Server, mi memInject) {
	t.Helper()
	doc, ctx := s.ontologyDocument(), s.ontologyDocCtx(context.Background(), mi)
	id, err := doc.TenantOntologyID(ctx)
	if err != nil || id == "" {
		t.Fatalf("ontology id: %v", err)
	}
	exec := func(v map[string]any) map[string]any {
		t.Helper()
		b, _ := json.Marshal(v)
		res, err := doc.Execute(ctx, b)
		if err != nil || res.IsError {
			t.Fatalf("%v: %v %s", v["op"], err, res.Text)
		}
		var out map[string]any
		_ = json.Unmarshal([]byte(res.Text), &out)
		return out
	}
	exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "Leave policy", "path": "/kb/leave"})
	section := exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": id, "title": "Questions", "body": "@section questions"})["id"]
	exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": id, "parent_id": section,
		"title": "Which rule applies?", "body": "@expect path /kb/nowhere"})
	exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": id, "parent_id": section,
		"title": "Who approves leave?", "body": "@expect path /kb/leave"})
}

// assertQuestionsRun checks a questions_run answer: a before and an after, each with
// the two questions (unresolved and not_run), and nothing stopped passing.
func assertQuestionsRun(t *testing.T, what string, qr any) {
	t.Helper()
	m, _ := qr.(map[string]any)
	if m == nil {
		t.Fatalf("%s: no questions_run", what)
	}
	for _, side := range []string{"before", "after"} {
		if dig(m, side, "unresolved") != float64(1) || dig(m, side, "not_run") != float64(1) {
			t.Errorf("%s: %s = %v, want one unresolved and one not_run", what, side, m[side])
		}
	}
	if sp, ok := m["stopped_passing"].([]any); !ok || len(sp) != 0 {
		t.Errorf("%s: stopped_passing = %v, want []", what, m["stopped_passing"])
	}
}

// postProposalBody posts a raw body to the proposals route.
func postProposalBody(t *testing.T, s *Server, tenant string, body map[string]any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, "/v1/_ontology/proposals?tenant="+tenant, strings.NewReader(string(b)))
	rec := httptest.NewRecorder()
	s.handleOntologyProposal(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

// TestOntologyProposals_AcceptWithRunQuestionsAnswersBeforeAndAfter: accepting a retire
// proposal and an add proposal with run_questions answers the questions run before and
// after the write beside the usual state; without it the answer carries none. With a
// reject, run_questions is refused.
func TestOntologyProposals_AcceptWithRunQuestionsAnswersBeforeAndAfter(t *testing.T) {
	s, mi, exec := changeProposalFixture(t)
	addTestQuestions(t, s, mi)
	retire := exec(map[string]any{"op": "propose_entity", "change": "retire", "entry": "Memo"})["chunk_id"].(string)
	add := exec(map[string]any{"op": "propose_entity", "name": "Circular"})["chunk_id"].(string)
	other := exec(map[string]any{"op": "propose_entity", "name": "Bulletin"})["chunk_id"].(string)

	code, out := postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": retire, "action": "accept", "run_questions": true})
	if code != http.StatusOK || out["change_accepted"] == nil {
		t.Fatalf("accept of the retire = %d %v, want 200 with change_accepted", code, out)
	}
	assertQuestionsRun(t, "retire", out["questions_run"])

	code, out = postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": add, "action": "accept", "run_questions": true})
	if code != http.StatusOK {
		t.Fatalf("accept of the add = %d %v, want 200", code, out)
	}
	assertQuestionsRun(t, "add", out["questions_run"])

	code, out = postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": other, "action": "reject", "run_questions": true})
	if code != http.StatusBadRequest || out["code"] != "invalid_body" {
		t.Errorf("a reject with run_questions = %d %v, want 400 invalid_body", code, out)
	}
	code, out = postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": other, "action": "accept"})
	if code != http.StatusOK || out["questions_run"] != nil {
		t.Errorf("an accept without run_questions = %d questions_run %v, want 200 and none", code, out["questions_run"])
	}
}

// TestOntologyProposals_RefusedAcceptAnswersNoQuestionsRun: an accept refused
// plan_required, or not pending, answers its refusal and no questions run, though it
// asked for one: a comparison of a write that did not happen would read as a write that
// broke nothing.
func TestOntologyProposals_RefusedAcceptAnswersNoQuestionsRun(t *testing.T) {
	s, mi, exec := changeProposalFixture(t)
	addTestQuestions(t, s, mi)
	a := exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "Alice"})["root_chunk_id"]
	b := exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "Bob"})["root_chunk_id"]
	exec(map[string]any{"op": "link_chunks", "scope": "tenant", "from_id": a, "to_id": b, "kind": "supervises"})
	edit := exec(map[string]any{"op": "propose_entity", "change": "edit", "entry": "supervises", "section": "relations",
		"name": "oversees"})["chunk_id"].(string)

	code, out := postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": edit, "action": "accept", "run_questions": true})
	if code != http.StatusConflict || out["code"] != "plan_required" {
		t.Fatalf("accept without a plan = %d %v, want 409 plan_required", code, out)
	}
	if _, ok := out["questions_run"]; ok {
		t.Errorf("the refused accept answered a questions run: %v", out["questions_run"])
	}

	rejected := exec(map[string]any{"op": "propose_entity", "name": "Circular"})["chunk_id"].(string)
	if code, out := postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": rejected, "action": "reject"}); code != http.StatusOK {
		t.Fatalf("reject: %d %v", code, out)
	}
	code, out = postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": rejected, "action": "accept", "run_questions": true})
	if code != http.StatusConflict || out["code"] != "not_pending" {
		t.Fatalf("accept of a rejected proposal = %d %v, want 409 not_pending", code, out)
	}
	if _, ok := out["questions_run"]; ok {
		t.Errorf("the refused accept answered a questions run: %v", out["questions_run"])
	}
}

// TestOntologyRollbackRoute_RunQuestionsAnswersBeforeAndAfter: a rollback asked with
// run_questions answers both runs; refused plan_stale it answers none; without the flag
// the answer is as before.
func TestOntologyRollbackRoute_RunQuestionsAnswersBeforeAndAfter(t *testing.T) {
	s, mi := ontologyFixture(t)
	provision := installPlanOntology(t, s, mi)
	addTestQuestions(t, s, mi)
	rel := s.takeTestRelease(t, mi, builtin.OntologyReleaseConfirm)
	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	plan := func() string {
		t.Helper()
		res, err := s.PlanOntology(op, connector.PlanOntologyRequest{Changes: []connector.OntologyChange{{Op: connector.OntologyPlanRelease, Seq: rel.Seq}}})
		if err != nil {
			t.Fatalf("plan: %v", err)
		}
		return res.Fingerprint
	}
	stale := plan()
	doc, dctx := s.ontologyDocument(), s.ontologyDocCtx(context.Background(), mi)
	get, _ := doc.Execute(dctx, []byte(`{"op":"get_chunk","scope":"tenant","id":"`+provision+`"}`))
	var row struct {
		Revision int `json:"revision"`
	}
	_ = json.Unmarshal([]byte(get.Text), &row)
	retire, _ := json.Marshal(map[string]any{"op": "update_chunk", "scope": "tenant", "id": provision, "revision": row.Revision,
		"status": meminject.OntologyStatusRetired, "plan_fingerprint": stale})
	if res, err := doc.Execute(dctx, retire); err != nil || res.IsError {
		t.Fatalf("retire Provision: %v %s", err, res.Text)
	}

	code, out := s.postRollback(t, op, mi.Tenant, fmt.Sprintf(`{"seq":%d,"plan_fingerprint":%q,"run_questions":true}`, rel.Seq, stale))
	if code != http.StatusConflict || out["code"] != "plan_stale" {
		t.Fatalf("rollback with a stale fingerprint = %d %v, want 409 plan_stale", code, out)
	}
	if _, ok := out["questions_run"]; ok {
		t.Errorf("the refused rollback answered a questions run: %v", out["questions_run"])
	}
	code, out = s.postRollback(t, op, mi.Tenant, fmt.Sprintf(`{"seq":%d,"plan_fingerprint":%q,"run_questions":true}`, rel.Seq, plan()))
	if code != http.StatusOK || dig(out, "rollback", "matches") != true {
		t.Fatalf("rollback with the plan's fingerprint = %d %v, want 200", code, out)
	}
	assertQuestionsRun(t, "rollback", out["questions_run"])

	code, out = s.postRollback(t, op, mi.Tenant, fmt.Sprintf(`{"seq":%d,"plan_fingerprint":%q}`, rel.Seq, plan()))
	if code != http.StatusOK || out["questions_run"] != nil {
		t.Errorf("rollback without run_questions = %d questions_run %v, want 200 and none", code, out["questions_run"])
	}
}

// TestOntologyRollback_SchemeDocumentNoLongerFollowedAnswersNoQuestionsRun: since RFC
// GM P1.5 PR5 the plan of a rollback is refused when a scheme document the release
// copied is no longer followed from its scheme. Asked with run_questions, that refusal
// answers no questions run on the connector every transport goes through: no result
// computed for a plan that was refused is returned as if it had run.
func TestOntologyRollback_SchemeDocumentNoLongerFollowedAnswersNoQuestionsRun(t *testing.T) {
	s, mi := ontologyFixture(t)
	installPlanOntology(t, s, mi)
	addTestQuestions(t, s, mi)
	doc, dctx := s.ontologyDocument(), s.ontologyDocCtx(context.Background(), mi)
	exec := func(v map[string]any) map[string]any {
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
	ontology, err := doc.TenantOntologyID(dctx)
	if err != nil || ontology == "" {
		t.Fatalf("ontology id: %v", err)
	}
	scheme := exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "File plan concepts", "path": "/kb/schemes/file-plan"})
	exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": scheme["document_id"], "parent_id": scheme["root_chunk_id"],
		"title": "Compliance", "body": "Compliance records."})
	section := exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": ontology, "title": "Schemes", "body": "@section schemes"})["id"]
	entry := exec(map[string]any{"op": "create_chunk", "scope": "tenant", "document_id": ontology, "parent_id": section, "title": "file-plan",
		"body": "A large adopted file plan.\n@origin adopted\n@document " + scheme["document_id"].(string) + "\n"})["id"].(string)
	rel := s.takeTestRelease(t, mi, builtin.OntologyReleaseConfirm)
	rev := exec(map[string]any{"op": "get_chunk", "scope": "tenant", "id": entry})["revision"]
	exec(map[string]any{"op": "update_chunk", "scope": "tenant", "id": entry, "revision": rev, "body": "A large adopted file plan.\n@origin adopted\n"})

	op := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "o", Scopes: []string{auth.ScopeTenant}})
	res, err := s.ApplyOntologyRollback(op, connector.ApplyOntologyRollbackRequest{Seq: rel.Seq, PlanFingerprint: strings.Repeat("f", 64), RunQuestions: true})
	if !errors.Is(err, connector.ErrOntologyPlanInvalid) || !strings.Contains(err.Error(), scheme["document_id"].(string)) {
		t.Fatalf("rollback = %v, want the plan refused naming the scheme document", err)
	}
	if res.QuestionsRun != nil {
		t.Errorf("the refused rollback answered a questions run: %+v", res.QuestionsRun)
	}
	code, out := s.postRollback(t, op, mi.Tenant, fmt.Sprintf(`{"seq":%d,"plan_fingerprint":%q,"run_questions":true}`, rel.Seq, strings.Repeat("f", 64)))
	if code != http.StatusBadRequest || out["code"] != "invalid_request" {
		t.Errorf("the route = %d %v, want 400 invalid_request", code, out)
	}
	if _, ok := out["questions_run"]; ok {
		t.Errorf("the route answered a questions run: %v", out["questions_run"])
	}
}
