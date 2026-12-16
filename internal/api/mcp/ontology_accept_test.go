package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/memberpath"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RFC GQ P7.5 — ontology op accept, the MCP twin of accepting a change or retire
// proposal with POST /v1/_ontology/proposals, and run_questions on op plan.

// Accepting rewrites the tenant's vocabulary, the operator's decision: the op's twin
// route is carved out of the member path and asks write document, as the route does.
func TestOntologyTool_AcceptIsTheOperatorsAsItsRoute(t *testing.T) {
	tw, ok := mcpToolTwins["ontology"].Ops["accept"]
	if !ok || tw.Method != http.MethodPost || tw.Path != "/v1/_ontology/proposals" {
		t.Fatalf("ontology accept twin = %+v (%v), want POST /v1/_ontology/proposals", tw, ok)
	}
	if !memberpath.CarvedOut(tw.Method, tw.Path) {
		t.Error("ontology accept: its route is not carved out of the member path")
	}
	q, ok, err := mcpTwinSurface("ontology", json.RawMessage(`{"op":"accept"}`))
	route, routed := authz.HTTPSurface(http.MethodPost, "/v1/_ontology/proposals")
	if err != nil || !ok || !routed || q != route || q.Action != "write" || q.Type != "document" {
		t.Errorf("ontology accept asks %+v (%v %v), its route %+v; want write document on both", q, ok, err, route)
	}
}

// ontology op=accept hands the chunk id, the fingerprint, run_questions and the tenant
// to the connector and returns its answer unchanged; a refusal is HTTP's error body —
// {code, error, fingerprint} for plan_required and plan_stale, {code, error, applied}
// for partially_applied, {code, error} otherwise — the plan's own refusals carry their
// codes, and an internal failure carries no text.
func TestOntologyTool_AcceptMatchesTheConnector(t *testing.T) {
	before := connector.OntologyQuestionsRun{Ran: 1, Pass: 1, Complete: true, TopDocuments: 10, Backend: "in_process", Issues: []string{},
		Questions: []connector.OntologyQuestionResult{{ChunkID: "q1", Question: "Who approves leave?", Result: "pass",
			Sources: []connector.OntologyQuestionSource{{Form: "path", Value: "/kb/leave", DocumentID: "d1", Rank: 2}}}}}
	res := connector.AcceptOntologyChangeResult{Tenant: "acme", ChangeAccepted: &connector.OntologyChangeAcceptReport{Proposal: "p1",
		Target: "c1", TargetName: "Memo", Kind: "class", Op: "retire", Applied: []string{"retire"}, Risk: "none", Complete: true},
		QuestionsRun: &connector.OntologyQuestionsCompare{Before: before, StoppedPassing: []connector.OntologyQuestionChange{},
			Unavailable: "the run after failed"}}
	mc := &mockConnector{acceptRes: res}
	call := func(args string) (bool, string) {
		t.Helper()
		out, err := handleOntology(context.Background(), &handlerEnv{connector: mc}, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out.IsError, out.Content[0].Text
	}

	isErr, text := call(`{"op":"accept","tenant":"globex","chunk_id":"p1","plan_fingerprint":"fp","run_questions":true,
		"margins":{"2":0.05,"1":null}}`)
	var got connector.AcceptOntologyChangeResult
	if isErr || json.Unmarshal([]byte(text), &got) != nil || !reflect.DeepEqual(got, res) {
		t.Errorf("accept = %s, want the connector's", text)
	}
	// A null margin turns its level off, as a negative one does (RFC HU P6).
	if !reflect.DeepEqual(mc.acceptReq, connector.AcceptOntologyChangeRequest{Tenant: "globex", ChunkID: "p1", PlanFingerprint: "fp",
		RunQuestions: true, Margins: map[string]float64{"2": 0.05, "1": -1}}) {
		t.Errorf("asked the connector %+v", mc.acceptReq)
	}

	for _, tc := range []struct {
		err  error
		want map[string]any
	}{
		{&connector.OntologyAcceptRefusal{Code: "plan_stale", Message: "m", Fingerprint: "fp-now"},
			map[string]any{"code": "plan_stale", "error": "m", "fingerprint": "fp-now"}},
		{&connector.OntologyAcceptRefusal{Code: "partially_applied", Message: "m"},
			map[string]any{"code": "partially_applied", "error": "m", "applied": []any{}}},
		{&connector.OntologyAcceptRefusal{Code: "not_a_change_proposal", Message: "m"},
			map[string]any{"code": "not_a_change_proposal", "error": "m"}},
		{connector.WithMessage(connector.ErrOntologyPlanForbidden, "m"), map[string]any{"code": "forbidden", "error": "m"}},
	} {
		mc.acceptErr = tc.err
		isErr, text := call(`{"op":"accept","chunk_id":"p1"}`)
		var body map[string]any
		if !isErr || json.Unmarshal([]byte(text), &body) != nil || !reflect.DeepEqual(body, tc.want) {
			t.Errorf("%v: answer %s, want %v", tc.err, text, tc.want)
		}
	}
	mc.acceptErr = errors.New("dsn=postgres://secret")
	isErr, text = call(`{"op":"accept","chunk_id":"p1"}`)
	if !isErr || !strings.Contains(text, "ontology_write_failed") || strings.Contains(text, "secret") {
		t.Errorf("an internal failure = %s, want ontology_write_failed without its text", text)
	}
}

// ontology op=plan hands run_questions to the connector (with no changes, a plan of
// the ontology as it stands) and returns the run as the connector answered it.
func TestOntologyTool_PlanRunQuestionsMatchesTheConnector(t *testing.T) {
	run := connector.OntologyQuestionsRun{Ran: 1, Fail: 1, TopDocuments: 10, Backend: "in_process", Issues: []string{},
		Questions: []connector.OntologyQuestionResult{{ChunkID: "q1", Question: "Who approves leave?", Result: "fail",
			Sources: []connector.OntologyQuestionSource{{Form: "path", Value: "/kb/leave", DocumentID: "d1"}}}}}
	res := connector.PlanOntologyResult{Tenant: "acme", Fingerprint: "fp", Changes: []connector.OntologyPlannedChange{},
		Issues: []string{}, NewIssues: []string{}, Complete: true, Questions: &run}
	mc := &mockConnector{planRes: res}
	out, err := handleOntology(context.Background(), &handlerEnv{connector: mc}, json.RawMessage(`{"op":"plan","run_questions":true}`))
	if err != nil {
		t.Fatal(err)
	}
	var got connector.PlanOntologyResult
	if out.IsError || json.Unmarshal([]byte(out.Content[0].Text), &got) != nil || !reflect.DeepEqual(got, res) {
		t.Errorf("plan = %s, want the connector's", out.Content[0].Text)
	}
	if !mc.planReq.RunQuestions || len(mc.planReq.Changes) != 0 {
		t.Errorf("asked the connector %+v, want run_questions and no changes", mc.planReq)
	}
}
