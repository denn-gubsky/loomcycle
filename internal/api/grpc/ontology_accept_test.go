package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"google.golang.org/grpc/codes"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC GQ P7.5 — the gRPC twin of accepting a change or retire proposal with POST
// /v1/_ontology/proposals, and the plan's competency questions on the gRPC wire.

// Who may call it: an admin and a tenant operator, the scope POST
// /v1/_ontology/proposals asks.
func TestAcceptOntologyChangeRPC_IsOperatorOnly(t *testing.T) {
	as := func(scopes []string, r auth.Restrictions) context.Context {
		return auth.WithPrincipal(authz.WithMode(context.Background(), authz.ModeCompat), auth.Principal{TenantID: "acme", Subject: "s", Scopes: scopes, Restrictions: r})
	}
	method := grpcMethodPrefix + "AcceptOntologyChange"
	if got := requiredScopeForRPC(method); got != auth.ScopeTenant {
		t.Errorf("required scope = %q, want %q", got, auth.ScopeTenant)
	}
	for what, tc := range map[string]struct {
		ctx  context.Context
		want bool
	}{
		"an admin":           {as([]string{auth.ScopeAdmin}, auth.Restrictions{}), true},
		"a tenant operator":  {as([]string{auth.ScopeTenant}, auth.Restrictions{}), true},
		"a member":           {as([]string{auth.ScopeRunsCreate, auth.ScopeRunsRead}, auth.Restrictions{}), false},
		"an isolated user":   {as([]string{auth.ScopeUser}, auth.Restrictions{}), false},
		"a restricted token": {as([]string{auth.ScopeTenant}, auth.Restrictions{Agents: []string{"judge"}}), false},
	} {
		if err := enforceScope(tc.ctx, method); (err == nil) != tc.want {
			t.Errorf("%s: enforceScope = %v, want allowed=%v", what, err, tc.want)
		}
	}
}

// The RPC hands the request to the connector and renders every field of the report
// and the comparison; a refusal carries HTTP's code as its ErrorInfo reason with the
// gRPC code matching HTTP's status, and what HTTP's 409 body carries beside the code
// in the metadata. The plan's own refusals map as PlanOntology's; an internal failure
// hides its text.
func TestAcceptOntologyChangeRPC_DelegatesToTheConnector(t *testing.T) {
	rep := connector.OntologyChangeAcceptReport{Proposal: "p1", Target: "c1", TargetName: "Memo", Kind: "class", Op: "retire",
		Applied: []string{"retire"}, Risk: "stales", Counts: map[string]int{"documents": 3}, Complete: true,
		Superseded: []string{"p2"}, Warnings: []string{"w"},
		Job: &connector.OntologyJobStatus{ID: "j1", Kind: "class_merge", Entry: "c1", From: []string{"Memo"}, To: "Note", State: "running"}}
	before := connector.OntologyQuestionsRun{Ran: 1, Pass: 1, Complete: true, TopDocuments: 10, Backend: "in_process", Issues: []string{"i"},
		Questions: []connector.OntologyQuestionResult{{ChunkID: "q1", Question: "Who approves leave?", Result: "pass",
			Sources: []connector.OntologyQuestionSource{{Form: "path", Value: "/kb/leave", DocumentID: "d1", Rank: 2}}}}}
	cmp := connector.OntologyQuestionsCompare{Before: before, Unavailable: "the run after failed"}
	mc := &mockConnector{acceptRes: connector.AcceptOntologyChangeResult{Tenant: "acme", ChangeAccepted: &rep, QuestionsRun: &cmp}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	res, err := client.AcceptOntologyChange(context.Background(), &loomcyclepb.AcceptOntologyChangeRequest{Tenant: "globex", ChunkId: "p1",
		PlanFingerprint: "fp", RunQuestions: true, Margins: map[string]float64{"2": 0.05}})
	if err != nil {
		t.Fatalf("AcceptOntologyChange: %v", err)
	}
	if !reflect.DeepEqual(mc.acceptReq, connector.AcceptOntologyChangeRequest{Tenant: "globex", ChunkID: "p1", PlanFingerprint: "fp",
		RunQuestions: true, Margins: map[string]float64{"2": 0.05}}) {
		t.Errorf("asked the connector %+v", mc.acceptReq)
	}
	c := res.GetChangeAccepted()
	got := connector.OntologyChangeAcceptReport{Proposal: c.GetProposal(), Target: c.GetTarget(), TargetName: c.GetTargetName(), Kind: c.GetKind(),
		Op: c.GetOp(), Applied: c.GetApplied(), Risk: c.GetRisk(), Complete: c.GetComplete(), Superseded: c.GetSuperseded(),
		Warnings: c.GetWarnings(), Job: jobFromProto(c.GetJob())}
	got.Counts = map[string]int{}
	for k, n := range c.GetCounts() {
		got.Counts[k] = int(n)
	}
	got.Job.Done = nil // proto3 reads an empty map back as empty, the fixture's is nil
	if res.GetTenant() != "acme" || !reflect.DeepEqual(got, rep) {
		t.Errorf("report = %+v\nwant %+v", got, rep)
	}
	if q := questionsCompareFromProto(res.GetQuestionsRun()); !reflect.DeepEqual(q, &cmp) {
		t.Errorf("questions_run = %+v\nwant %+v", q, &cmp)
	}

	mc.acceptRes.QuestionsRun = nil
	res, err = client.AcceptOntologyChange(context.Background(), &loomcyclepb.AcceptOntologyChangeRequest{ChunkId: "p1"})
	if err != nil || res.QuestionsRun != nil || mc.acceptReq.RunQuestions {
		t.Errorf("without run_questions: %v %v, asked %+v", err, res.GetQuestionsRun(), mc.acceptReq)
	}

	// A scheme accept's placements job (RFC HU P6) is carried as its id.
	mc.acceptRes = connector.AcceptOntologyChangeResult{Tenant: "acme", SchemeAccepted: &connector.OntologySchemeAcceptReport{
		Scheme: "Stances", Concepts: 2, Warnings: []string{"w"}, Job: "j9"}}
	res, err = client.AcceptOntologyChange(context.Background(), &loomcyclepb.AcceptOntologyChangeRequest{ChunkId: "p1"})
	if sa := res.GetSchemeAccepted(); err != nil || sa.GetJob() != "j9" || sa.GetScheme() != "Stances" || sa.GetConcepts() != 2 {
		t.Errorf("scheme_accepted = %+v, %v; want Stances, 2 concepts, job j9", sa, err)
	}

	applied, _ := json.Marshal([]string{"edit"})
	for _, tc := range []struct {
		err    error
		code   codes.Code
		reason string
		meta   map[string]string
	}{
		{&connector.OntologyAcceptRefusal{Code: "not_a_proposal", Message: "m"}, codes.NotFound, "not_a_proposal", nil},
		{&connector.OntologyAcceptRefusal{Code: "not_pending", Message: "m"}, codes.FailedPrecondition, "not_pending", nil},
		{&connector.OntologyAcceptRefusal{Code: "not_a_change_proposal", Message: "m"}, codes.InvalidArgument, "not_a_change_proposal", nil},
		{&connector.OntologyAcceptRefusal{Code: "plan_required", Message: "m", Fingerprint: "fp-now"}, codes.FailedPrecondition, "plan_required", map[string]string{"fingerprint": "fp-now"}},
		{&connector.OntologyAcceptRefusal{Code: "plan_stale", Message: "m", Fingerprint: "fp-now"}, codes.FailedPrecondition, "plan_stale", map[string]string{"fingerprint": "fp-now"}},
		{&connector.OntologyAcceptRefusal{Code: "partially_applied", Message: "m", Applied: []string{"edit"}}, codes.FailedPrecondition, "partially_applied",
			map[string]string{"applied": string(applied)}},
		{&connector.OntologyAcceptRefusal{Code: "partially_applied", Message: "m"}, codes.FailedPrecondition, "partially_applied",
			map[string]string{"applied": "[]"}},
		{&connector.OntologyAcceptRefusal{Code: "invalid_proposal", Message: "m"}, codes.InvalidArgument, "invalid_proposal", nil},
		{&connector.OntologyAcceptRefusal{Code: "entry_locked", Message: "m"}, codes.FailedPrecondition, "entry_locked", nil},
		{&connector.OntologyAcceptRefusal{Code: "rename_job_pending", Message: "m"}, codes.FailedPrecondition, "rename_job_pending", nil},
		{&connector.OntologyAcceptRefusal{Code: "target_changed", Message: "m"}, codes.FailedPrecondition, "target_changed", nil},
		{connector.WithMessage(connector.ErrOntologyPlanForbidden, "m"), codes.PermissionDenied, "forbidden", nil},
		{connector.WithMessage(connector.ErrOntologyPlanInvalid, "m"), codes.InvalidArgument, "invalid_request", nil},
		{connector.WithMessage(connector.ErrOntologyPlanUnavailable, "m"), codes.Unavailable, "unavailable", nil},
		{errors.New("dsn=postgres://secret"), codes.Internal, "ontology_write_failed", nil},
	} {
		mc.acceptErr = tc.err
		_, err := client.AcceptOntologyChange(context.Background(), &loomcyclepb.AcceptOntologyChangeRequest{ChunkId: "p1"})
		code, info := errorInfoOf(err)
		if code != tc.code || info == nil || info.GetReason() != tc.reason {
			t.Errorf("%v: code %v reason %v, want %v %s", tc.err, code, info, tc.code, tc.reason)
			continue
		}
		if !reflect.DeepEqual(info.GetMetadata(), tc.meta) && !(len(info.GetMetadata()) == 0 && len(tc.meta) == 0) {
			t.Errorf("%v: metadata %v, want %v", tc.err, info.GetMetadata(), tc.meta)
		}
		if tc.code == codes.Internal && strings.Contains(err.Error(), "secret") {
			t.Errorf("an internal failure leaked its text: %v", err)
		}
	}
}

// TestPlanOntologyRPC_RunQuestionsCarriesTheRun: the request's run_questions reaches
// the connector, and the run comes back with every field (HTTP's `questions`); with
// no run the field is absent.
func TestPlanOntologyRPC_RunQuestionsCarriesTheRun(t *testing.T) {
	run := connector.OntologyQuestionsRun{Ran: 1, Fail: 1, NotRun: 1, Complete: false, TopDocuments: 10, Backend: "in_process",
		Unavailable: "u", Issues: []string{"i"}, Note: "n", Questions: []connector.OntologyQuestionResult{{
			ChunkID: "q1", Question: "Who approves leave?", Groups: []string{"HR"}, Result: "pass", OutOfForce: true, WouldFail: true,
			Sources: []connector.OntologyQuestionSource{{Form: "path", Value: "/kb/leave", DocumentID: "d1", Rank: 2, Issue: "x", OutOfForce: true}},
		}}}
	mc := &mockConnector{planRes: connector.PlanOntologyResult{Tenant: "acme", Fingerprint: "fp", Questions: &run}}
	client, cleanup := startTestServerWithConnector(t, mc)
	defer cleanup()

	res, err := client.PlanOntology(context.Background(), &loomcyclepb.PlanOntologyRequest{RunQuestions: true})
	if err != nil {
		t.Fatalf("PlanOntology: %v", err)
	}
	if !mc.planReq.RunQuestions {
		t.Error("run_questions did not reach the connector")
	}
	if got := questionsRunFromProto(res.GetQuestions()); !reflect.DeepEqual(got, &run) {
		t.Errorf("questions = %+v\nwant %+v", got, &run)
	}

	mc.planRes.Questions = nil
	res, err = client.PlanOntology(context.Background(), &loomcyclepb.PlanOntologyRequest{
		Changes: []*loomcyclepb.OntologyChange{{Op: "retire", Entry: "c1"}}})
	if err != nil || res.Questions != nil || mc.planReq.RunQuestions {
		t.Errorf("without run_questions: %v %v, asked %+v", err, res.GetQuestions(), mc.planReq)
	}
}
