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

// RFC HU P3 — ontology op=placements, the MCP twin of POST /v1/_ontology/placements.

// TestOntologyTool_PlacementsAsksWhatItsRouteAsks: the op's twin is the POST route, carved
// out of the member path, and both ask write document.
func TestOntologyTool_PlacementsAsksWhatItsRouteAsks(t *testing.T) {
	tw, ok := mcpToolTwins["ontology"].Ops["placements"]
	if !ok || tw.Method != http.MethodPost || tw.Path != "/v1/_ontology/placements" {
		t.Fatalf("ontology placements twin = %+v (%v), want POST /v1/_ontology/placements", tw, ok)
	}
	if !memberpath.CarvedOut(tw.Method, tw.Path) {
		t.Error("ontology placements: its route is open to the member path; it is the operator's write")
	}
	q, ok, err := mcpTwinSurface("ontology", json.RawMessage(`{"op":"placements"}`))
	route, routed := authz.HTTPSurface(http.MethodPost, "/v1/_ontology/placements")
	if err != nil || !ok || !routed || q != route || q.Action != "write" || q.Type != "document" {
		t.Errorf("ontology placements asks %+v (%v %v), its route %+v; want write document on both", q, ok, err, route)
	}
}

// TestOntologyTool_PlacementsMatchesTheConnector: op=placements hands the request to the
// connector as HTTP does and returns its answer unchanged; a refusal is HTTP's {code,
// error}, and an internal failure carries no text.
func TestOntologyTool_PlacementsMatchesTheConnector(t *testing.T) {
	res := connector.OntologyPlacementsResult{Tenant: "acme", OntologyPlacements: connector.OntologyPlacements{
		Scheme: "topics", DryRun: true, Counts: map[string]int{connector.PlacementAdded: 1, connector.PlacementRefused: 1},
		Results: []connector.OntologyPlacementOutcome{
			{Index: 0, DocumentID: "d1", Add: "topics/risk", Outcome: connector.PlacementAdded},
			{Index: 1, DocumentID: "d2", Remove: "topics/risk", Outcome: connector.PlacementRefused, Reason: connector.PlacementReasonNotProjected},
		},
	}}
	mc := &mockConnector{placementsRes: res}
	env := &handlerEnv{connector: mc}
	call := func(args string) (string, bool) {
		t.Helper()
		out, err := handleOntology(context.Background(), env, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out.Content[0].Text, out.IsError
	}

	text, isErr := call(`{"op":"placements","scheme":"topics","dry_run":true,"tenant":"globex",
		"placements":[{"document_id":"d1","add":"topics/risk"},{"document_id":"d2","add":"c9","remove":"topics/risk"}]}`)
	var got connector.OntologyPlacementsResult
	if isErr || json.Unmarshal([]byte(text), &got) != nil || !reflect.DeepEqual(got, res) {
		t.Errorf("placements = %s, want the connector's", text)
	}
	want := connector.OntologyPlacementsRequest{Tenant: "globex", Scheme: "topics", DryRun: true, Changes: []connector.OntologyPlacementChange{
		{DocumentID: "d1", Add: "topics/risk"}, {DocumentID: "d2", Add: "c9", Remove: "topics/risk"}}}
	if !reflect.DeepEqual(mc.placementsReq, want) {
		t.Errorf("connector request = %+v, want %+v", mc.placementsReq, want)
	}

	many := make([]string, connector.OntologyPlacementsMaxChanges+1)
	for i := range many {
		many[i] = `{"document_id":"d","add":"c"}`
	}
	for _, args := range []string{
		`{"op":"placements","placements":[{"document_id":"d","add":"c"}]}`,
		`{"op":"placements","scheme":"topics"}`,
		`{"op":"placements","scheme":"topics","placements":[` + strings.Join(many, ",") + `]}`,
		`{"op":"placements","scheme":"topics","placements":"d"}`,
	} {
		var body struct{ Code string }
		text, isErr := call(args)
		if !isErr || json.Unmarshal([]byte(text), &body) != nil || body.Code != connector.PlacementsInvalid {
			t.Errorf("%.60s = %s (error %v), want invalid_request", args, text, isErr)
		}
	}
	mc.placementsErr = &connector.OntologyPlacementsRefusal{Code: connector.PlacementsForbidden, Message: "for an operator"}
	text, isErr = call(`{"op":"placements","scheme":"topics","placements":[{"document_id":"d","add":"c"}]}`)
	var body struct{ Code, Error string }
	if !isErr || json.Unmarshal([]byte(text), &body) != nil || body.Code != connector.PlacementsForbidden || body.Error != "for an operator" {
		t.Errorf("refusal = %s, want {code: forbidden, error}", text)
	}
	mc.placementsErr = errors.New("pq: dial tcp 10.0.0.1:5432: secret path")
	text, isErr = call(`{"op":"placements","scheme":"topics","placements":[{"document_id":"d","add":"c"}]}`)
	if !isErr || json.Unmarshal([]byte(text), &body) != nil || body.Code != "ontology_write_failed" || strings.Contains(body.Error, "secret") {
		t.Errorf("internal failure = %s, want ontology_write_failed without the store's text", text)
	}
}
