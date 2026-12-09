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
)

// RFC HU P1 — ontology op=tree, the MCP twin of GET /v1/_ontology/schemes/tree.

// TestOntologyTool_TreeAsksWhatItsRouteAsks: the op's twin is the GET route, which is a
// read open to the member path, and both ask read document.
func TestOntologyTool_TreeAsksWhatItsRouteAsks(t *testing.T) {
	tw, ok := mcpToolTwins["ontology"].Ops["tree"]
	if !ok || tw.Method != http.MethodGet || tw.Path != "/v1/_ontology/schemes/tree" {
		t.Fatalf("ontology tree twin = %+v (%v), want GET /v1/_ontology/schemes/tree", tw, ok)
	}
	if memberpath.CarvedOut(tw.Method, tw.Path) {
		t.Error("ontology tree: its route is carved out of the member path; it is a read open to members, as GET /v1/_ontology is")
	}
	q, ok, err := mcpTwinSurface("ontology", json.RawMessage(`{"op":"tree"}`))
	route, routed := authz.HTTPSurface(http.MethodGet, "/v1/_ontology/schemes/tree")
	if err != nil || !ok || !routed || q != route || q.Action != "read" || q.Type != "document" {
		t.Errorf("ontology tree asks %+v (%v %v), its route %+v; want read document on both", q, ok, err, route)
	}
}

// TestOntologyTool_TreeMatchesTheConnector: op=tree hands the request to the connector
// as HTTP does and returns its answer unchanged; a refusal is HTTP's {code, error}, and
// an internal failure carries no text.
func TestOntologyTool_TreeMatchesTheConnector(t *testing.T) {
	res := connector.OntologySchemeTreeResult{Tenant: "acme", OntologySchemeTree: connector.OntologySchemeTree{
		Scheme:   connector.OntologySchemeTreeScheme{Name: "topics", Members: 3, Unplaced: 1},
		Node:     &connector.OntologySchemeTreeNode{ChunkID: "c1", Tag: "topics/risk", Name: "Risk", Members: 3, DirectMembers: 1},
		Children: []connector.OntologySchemeTreeNode{{ChunkID: "c2", Tag: "topics/risk/market", Name: "Market", Members: 2, DirectMembers: 2}},
		Documents: []connector.OntologySchemeTreeDocument{{DocumentID: "d1", Title: "Note", Path: "/kb/n",
			Placement: &connector.OntologySchemeTreePlacement{Status: "asserted", Method: "manual"}, Also: []string{"topics/other"}}},
		NextCursor: "d1",
	}}
	mc := &mockConnector{schemeTreeRes: res}
	env := &handlerEnv{connector: mc}
	call := func(args string) (string, bool) {
		t.Helper()
		out, err := handleOntology(context.Background(), env, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out.Content[0].Text, out.IsError
	}

	text, isErr := call(`{"op":"tree","scheme":"topics","node":"topics/risk","after":"d0","limit":5,"include_proposed":true,"tenant":"globex"}`)
	var got connector.OntologySchemeTreeResult
	if isErr || json.Unmarshal([]byte(text), &got) != nil || !reflect.DeepEqual(got, res) {
		t.Errorf("tree = %s, want the connector's", text)
	}
	want := connector.OntologySchemeTreeRequest{Tenant: "globex", Scheme: "topics", Node: "topics/risk", After: "d0", Limit: 5, IncludeProposed: true}
	if mc.schemeTreeReq != want {
		t.Errorf("connector request = %+v, want %+v", mc.schemeTreeReq, want)
	}
	// Absent limit is the default (0); an explicit 0 is out of range, as HTTP's ?limit=0.
	call(`{"op":"tree","scheme":"topics"}`)
	if mc.schemeTreeReq.Limit != 0 {
		t.Errorf("no limit: connector limit = %d, want 0 (the default)", mc.schemeTreeReq.Limit)
	}
	call(`{"op":"tree","scheme":"topics","limit":0}`)
	if mc.schemeTreeReq.Limit >= 0 {
		t.Errorf("limit 0: connector limit = %d, want out of range", mc.schemeTreeReq.Limit)
	}

	if text, isErr := call(`{"op":"tree"}`); !isErr || !json.Valid([]byte(text)) {
		t.Errorf("no scheme = %s (error %v), want an invalid_request refusal", text, isErr)
	}
	mc.schemeTreeErr = &connector.OntologySchemeTreeRefusal{Code: connector.SchemeTreeNodeNotFound, Message: "node names no concept"}
	text, isErr = call(`{"op":"tree","scheme":"topics","node":"x"}`)
	var body struct{ Code, Error string }
	if !isErr || json.Unmarshal([]byte(text), &body) != nil || body.Code != connector.SchemeTreeNodeNotFound || body.Error != "node names no concept" {
		t.Errorf("refusal = %s, want {code: node_not_found, error}", text)
	}
	mc.schemeTreeErr = errors.New("pq: dial tcp 10.0.0.1:5432: secret path")
	text, isErr = call(`{"op":"tree","scheme":"topics"}`)
	if !isErr || json.Unmarshal([]byte(text), &body) != nil || body.Code != "ontology_read_failed" || body.Error == "" ||
		reflect.DeepEqual(body.Error, mc.schemeTreeErr.Error()) {
		t.Errorf("internal failure = %s, want ontology_read_failed without the store's text", text)
	}
}
