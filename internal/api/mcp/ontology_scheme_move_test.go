package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/memberpath"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// RFC GM P1.5 PR7 — ontology op move_scheme, the MCP twin of POST
// /v1/_ontology/schemes/move.

// TestOntologyTool_MoveSchemeIsTheOperatorsAsItsRoute: the op's twin route is carved
// out of the member path and asks write document, as the route does.
func TestOntologyTool_MoveSchemeIsTheOperatorsAsItsRoute(t *testing.T) {
	tw, ok := mcpToolTwins["ontology"].Ops["move_scheme"]
	if !ok || tw.Method != http.MethodPost || tw.Path != "/v1/_ontology/schemes/move" {
		t.Fatalf("ontology move_scheme twin = %+v (%v), want POST /v1/_ontology/schemes/move", tw, ok)
	}
	if !memberpath.CarvedOut(tw.Method, tw.Path) {
		t.Error("ontology move_scheme: its route is not carved out of the member path")
	}
	q, ok, err := mcpTwinSurface("ontology", json.RawMessage(`{"op":"move_scheme"}`))
	route, routed := authz.HTTPSurface(http.MethodPost, "/v1/_ontology/schemes/move")
	if err != nil || !ok || !routed || q != route || q.Action != "write" || q.Type != "document" {
		t.Errorf("ontology move_scheme asks %+v (%v %v), its route %+v; want write document on both", q, ok, err, route)
	}
}

// TestOntologyTool_MoveSchemeMatchesTheConnector: op=move_scheme hands the request to
// the connector as HTTP does and returns its answer unchanged; a refusal is HTTP's body
// — {code, error, fingerprint, plan} for plan_required and plan_stale, {code, error}
// otherwise — and an internal failure carries no text.
func TestOntologyTool_MoveSchemeMatchesTheConnector(t *testing.T) {
	res := connector.MoveOntologySchemeResult{Tenant: "acme", Move: connector.OntologySchemeMoveReport{
		Scheme: connector.OntologyPlanEntry{ChunkID: "s1", Name: "topics", Section: "schemes", Kind: "scheme"}, To: "document",
		FromDocument: "d0", ToDocument: "d1", DocumentCreated: true, Concepts: 3, Chunks: 4, ContentVersionBefore: "a", ContentVersion: "b", Release: 7,
	}}
	mc := &mockConnector{schemeMoveRes: res}
	env := &handlerEnv{connector: mc}
	call := func(args string) *loommcp.CallToolResult {
		t.Helper()
		out, err := handleOntology(context.Background(), env, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	r := call(`{"op":"move_scheme","scheme":"topics","to":"document","document_id":"d1","plan_fingerprint":"fp","tenant":"globex"}`)
	var got connector.MoveOntologySchemeResult
	if r.IsError || json.Unmarshal([]byte(r.Content[0].Text), &got) != nil || !reflect.DeepEqual(got, res) {
		t.Errorf("move_scheme = %s, want the connector's", r.Content[0].Text)
	}
	want := connector.MoveOntologySchemeRequest{Tenant: "globex", Scheme: "topics", To: "document", DocumentID: "d1", PlanFingerprint: "fp"}
	if mc.schemeMoveReq != want {
		t.Errorf("move_scheme asked the connector %+v, want %+v", mc.schemeMoveReq, want)
	}

	body := func(r *loommcp.CallToolResult) map[string]any {
		var m map[string]any
		if !r.IsError || json.Unmarshal([]byte(r.Content[0].Text), &m) != nil {
			return map[string]any{"raw": r.Content[0].Text}
		}
		return m
	}
	mc.schemeMoveReq = connector.MoveOntologySchemeRequest{}
	if b := body(call(`{"op":"move_scheme","scheme":"topics","to":3}`)); b["code"] != "invalid_request" || mc.schemeMoveReq != (connector.MoveOntologySchemeRequest{}) {
		t.Errorf("a numeric to = %v, connector got %+v; want invalid_request before the connector", b, mc.schemeMoveReq)
	}

	plan := &connector.PlanOntologyResult{Fingerprint: "fp-now", Changes: []connector.OntologyPlannedChange{{Op: "move_scheme"}}}
	for _, tc := range []struct {
		err  error
		code string
		plan bool
	}{
		{&connector.OntologySchemeMoveRefusal{Code: "plan_required", Message: "m", Plan: plan}, "plan_required", true},
		{&connector.OntologySchemeMoveRefusal{Code: "plan_stale", Message: "m", Plan: plan}, "plan_stale", true},
		{&connector.OntologySchemeMoveRefusal{Code: "scheme_move_refused", Message: "m"}, "scheme_move_refused", false},
		{connector.WithMessage(connector.ErrOntologyPlanNotFound, "no such scheme"), "entry_not_found", false},
		{errors.New("pq: secret dsn"), "ontology_write_failed", false},
	} {
		mc.schemeMoveErr = tc.err
		b := body(call(`{"op":"move_scheme","scheme":"topics","to":"inline"}`))
		_, hasPlan := b["plan"]
		if b["code"] != tc.code || hasPlan != tc.plan || (tc.plan && b["fingerprint"] != "fp-now") {
			t.Errorf("%v = %v, want code %s (plan %v)", tc.err, b, tc.code, tc.plan)
		}
		if e, _ := b["error"].(string); tc.code == "ontology_write_failed" && e != "the scheme could not be moved; see the server log" {
			t.Errorf("an internal failure's text reached the caller: %q", e)
		}
	}
}
