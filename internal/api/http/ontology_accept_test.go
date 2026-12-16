package http

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	meminject "github.com/denn-gubsky/loomcycle/internal/memory"
)

// RFC GQ P7.5 — accepting a change or retire proposal through the connector, the path
// the gRPC AcceptOntologyChange RPC and the MCP ontology tool's op=accept take. It
// makes the write the HTTP route makes (applyChangeAccept) and refuses what the route
// refuses, with the route's codes.

// TestAcceptOntologyChange_AppliesARetireAndAnswersBothRuns: a retire proposal accepted
// through the connector is applied to its entry, answered with what was applied, and,
// asked with run_questions, with the run before and after the write.
func TestAcceptOntologyChange_AppliesARetireAndAnswersBothRuns(t *testing.T) {
	s, mi, exec := changeProposalFixture(t)
	addTestQuestions(t, s, mi)
	retire := exec(map[string]any{"op": "propose_entity", "change": "retire", "entry": "Memo"})["chunk_id"].(string)

	res, err := s.AcceptOntologyChange(tenantOperatorCtx(mi.Tenant), connector.AcceptOntologyChangeRequest{ChunkID: retire, RunQuestions: true})
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if res.Tenant != mi.Tenant || res.ChangeAccepted.Proposal != retire || !slices.Contains(res.ChangeAccepted.Applied, "retire") {
		t.Errorf("accept = %+v, want the retire applied in %s", res, mi.Tenant)
	}
	if res.QuestionsRun == nil || res.QuestionsRun.After == nil {
		t.Fatalf("questions_run = %+v, want a run before and after", res.QuestionsRun)
	}
	if res.QuestionsRun.Before.Unresolved != 1 || res.QuestionsRun.After.Unresolved != 1 {
		t.Errorf("questions_run = %+v, want one unresolved question before and after", res.QuestionsRun)
	}
	state := s.ontologyStateOrFail(t, mi.Tenant)
	for _, p := range state.Proposals {
		if p.ChunkID == retire {
			t.Errorf("the accepted proposal is still listed: %+v", p)
		}
	}

	// Without run_questions the answer carries no run.
	again := exec(map[string]any{"op": "propose_entity", "change": "retire", "entry": "supervises", "section": "relations"})["chunk_id"].(string)
	res, err = s.AcceptOntologyChange(tenantOperatorCtx(mi.Tenant), connector.AcceptOntologyChangeRequest{ChunkID: again})
	if err != nil {
		t.Fatalf("accept without run_questions: %v", err)
	}
	if res.QuestionsRun != nil || !slices.Contains(res.ChangeAccepted.Applied, "retire") {
		t.Errorf("an accept without run_questions = %+v, want the retire applied and no run", res)
	}
}

// acceptRefusalCode is the refusal's code, "" for an error that is not one.
func acceptRefusalCode(err error) string {
	var ref *connector.OntologyAcceptRefusal
	if errors.As(err, &ref) {
		return ref.Code
	}
	return ""
}

// TestAcceptOntologyChange_RefusalsAnswerNoQuestionsRun: an accept the route refuses
// is refused with the route's code — plan_required carrying the current fingerprint,
// not_pending, not_a_proposal — plus not_a_change_proposal for a proposal of another
// kind, which is left as it was. None answers a questions run, though each asked.
func TestAcceptOntologyChange_RefusalsAnswerNoQuestionsRun(t *testing.T) {
	s, mi, exec := changeProposalFixture(t)
	addTestQuestions(t, s, mi)
	op := tenantOperatorCtx(mi.Tenant)
	a := exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "Alice"})["root_chunk_id"]
	b := exec(map[string]any{"op": "create_document", "scope": "tenant", "title": "Bob"})["root_chunk_id"]
	exec(map[string]any{"op": "link_chunks", "scope": "tenant", "from_id": a, "to_id": b, "kind": "supervises"})
	edit := exec(map[string]any{"op": "propose_entity", "change": "edit", "entry": "supervises", "section": "relations",
		"name": "oversees"})["chunk_id"].(string)

	res, err := s.AcceptOntologyChange(op, connector.AcceptOntologyChangeRequest{ChunkID: edit, RunQuestions: true})
	var ref *connector.OntologyAcceptRefusal
	if !errors.As(err, &ref) || ref.Code != connector.AcceptPlanRequired || ref.Fingerprint == "" {
		t.Fatalf("accept without a plan = %v, want plan_required with the current fingerprint", err)
	}
	if res.QuestionsRun != nil {
		t.Errorf("the refused accept answered a questions run: %+v", res.QuestionsRun)
	}

	add := exec(map[string]any{"op": "propose_entity", "name": "Circular", "parent": "Memo"})["chunk_id"].(string)
	res, err = s.AcceptOntologyChange(op, connector.AcceptOntologyChangeRequest{ChunkID: add, RunQuestions: true})
	if acceptRefusalCode(err) != connector.AcceptNotAChange || res.QuestionsRun != nil {
		t.Errorf("accept of an add proposal = %v (questions_run %+v), want not_a_change_proposal and no run", err, res.QuestionsRun)
	}
	state := s.ontologyStateOrFail(t, mi.Tenant)
	var still bool
	for _, p := range state.Proposals {
		still = still || (p.ChunkID == add && p.Status == meminject.OntologyStatusProposed)
	}
	if !still {
		t.Error("the add proposal refused here is no longer an open proposal")
	}

	if code, out := postProposalBody(t, s, mi.Tenant, map[string]any{"chunk_id": add, "action": "reject"}); code != 200 {
		t.Fatalf("reject: %d %v", code, out)
	}
	res, err = s.AcceptOntologyChange(op, connector.AcceptOntologyChangeRequest{ChunkID: add, RunQuestions: true})
	if acceptRefusalCode(err) != connector.AcceptNotPending || res.QuestionsRun != nil {
		t.Errorf("accept of a rejected proposal = %v, want not_pending and no run", err)
	}
	res, err = s.AcceptOntologyChange(op, connector.AcceptOntologyChangeRequest{ChunkID: "no-such-chunk", RunQuestions: true})
	if acceptRefusalCode(err) != connector.AcceptNotAProposal || res.QuestionsRun != nil {
		t.Errorf("accept of an unknown chunk = %v, want not_a_proposal and no run", err)
	}
}

// TestAcceptOntologyChange_CallerAndRequestAreChecked: a member may not accept, and a
// request without a chunk id is invalid, before anything is read.
func TestAcceptOntologyChange_CallerAndRequestAreChecked(t *testing.T) {
	s, mi, exec := changeProposalFixture(t)
	retire := exec(map[string]any{"op": "propose_entity", "change": "retire", "entry": "Memo"})["chunk_id"].(string)
	member := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: mi.Tenant, Subject: "m", Scopes: []string{auth.ScopeRunsCreate}})
	if _, err := s.AcceptOntologyChange(member, connector.AcceptOntologyChangeRequest{ChunkID: retire}); !errors.Is(err, connector.ErrOntologyPlanForbidden) {
		t.Errorf("a member's accept = %v, want forbidden", err)
	}
	if _, err := s.AcceptOntologyChange(tenantOperatorCtx(mi.Tenant), connector.AcceptOntologyChangeRequest{ChunkID: "  "}); !errors.Is(err, connector.ErrOntologyPlanInvalid) {
		t.Errorf("an accept without chunk_id = %v, want invalid_request", err)
	}
	state := s.ontologyStateOrFail(t, mi.Tenant)
	var open bool
	for _, p := range state.Proposals {
		open = open || p.ChunkID == retire
	}
	if !open {
		t.Error("a refused accept removed the proposal")
	}
}

// TestAcceptOntologyChange_AcceptsSchemeProposalAsTheRouteDoes: a whole-scheme proposal
// accepted through the connector (RFC HU P6) is put in force with its concepts, as the
// route's scheme branch does, answering scheme_accepted and, asked, the questions run.
func TestAcceptOntologyChange_AcceptsSchemeProposalAsTheRouteDoes(t *testing.T) {
	s, mi, exec := changeProposalFixture(t)
	addTestQuestions(t, s, mi)
	p := exec(map[string]any{"op": "propose_entity", "section": "schemes", "name": "Stances", "body": "How texts stand.",
		"header":   map[string]any{"origin": "generated"},
		"concepts": []map[string]any{{"name": "For"}, {"name": "Against"}}})["chunk_id"].(string)

	res, err := s.AcceptOntologyChange(tenantOperatorCtx(mi.Tenant), connector.AcceptOntologyChangeRequest{ChunkID: p, RunQuestions: true})
	if err != nil {
		t.Fatalf("accept: %v", err)
	}
	if res.ChangeAccepted != nil || res.SchemeAccepted == nil || res.SchemeAccepted.Scheme != "Stances" || res.SchemeAccepted.Concepts != 2 {
		t.Fatalf("accept = %+v, want scheme_accepted for Stances with 2 concepts", res)
	}
	if res.QuestionsRun == nil || res.QuestionsRun.After == nil {
		t.Errorf("questions_run = %+v, want a run before and after", res.QuestionsRun)
	}
	for _, pr := range s.ontologyStateOrFail(t, mi.Tenant).Proposals {
		if pr.ChunkID == p {
			t.Errorf("the accepted scheme is still a proposal: %+v", pr)
		}
	}
}

// TestAcceptMargins_NullTurnsALevelOff: the route's margins reach the accept with a null
// margin read as a negative one, which turns its level off (RFC HU P6), and no margins
// as none, so the defaults apply.
func TestAcceptMargins_NullTurnsALevelOff(t *testing.T) {
	half := 0.05
	got := acceptMargins(map[string]*float64{"1": nil, "2": &half})
	if len(got) != 2 || got["1"] != -1 || got["2"] != 0.05 {
		t.Errorf("margins = %v, want 1 off and 2 at 0.05", got)
	}
	if acceptMargins(nil) != nil {
		t.Error("no margins became some: the defaults would not apply")
	}
}
