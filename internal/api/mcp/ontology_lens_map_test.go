package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/api/memberpath"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// RFC HU P6 — ontology op=refit_lens_map, the MCP twin of POST
// /v1/_ontology/lenses/refit.

// A refit rewrites the tenant's map of its documents, so it is the operator's: the
// op's twin route is carved out of the member path and asks the route's question,
// write document.
func TestOntologyTool_RefitLensMapIsTheOperatorsWrite(t *testing.T) {
	tw, ok := mcpToolTwins["ontology"].Ops["refit_lens_map"]
	if !ok || tw.Method != http.MethodPost || tw.Path != "/v1/_ontology/lenses/refit" {
		t.Fatalf("ontology refit_lens_map twin = %+v (%v), want POST /v1/_ontology/lenses/refit", tw, ok)
	}
	if !memberpath.CarvedOut(tw.Method, tw.Path) {
		t.Errorf("its route %s is not carved out of the member path", tw.Path)
	}
	q, ok, err := mcpTwinSurface("ontology", json.RawMessage(`{"op":"refit_lens_map"}`))
	route, routed := authz.HTTPSurface(tw.Method, tw.Path)
	if err != nil || !ok || !routed || q != route || q.Action != "write" || q.Type != "document" {
		t.Errorf("refit_lens_map asks %+v (%v %v), its route %+v; want write document on both", q, ok, err, route)
	}
}

// op=refit_lens_map hands the tenant and the lens to the connector as HTTP's route
// does and returns its answer unchanged; a refusal comes back as HTTP's {code, error},
// an internal failure without its text, and a missing lens is invalid_request before
// the connector.
func TestOntologyTool_RefitLensMapMatchesTheConnector(t *testing.T) {
	want := connector.RefitLensMapResult{Tenant: "acme", Lens: "shape", Status: "fitted", Model: "fake/m1",
		Version: 2, LensVersion: 1, Documents: 16, Placed: 16}
	mc := &mockConnector{lensRefitRes: want}
	env := &handlerEnv{connector: mc}
	call := func(args string) *loommcp.CallToolResult {
		t.Helper()
		out, err := handleOntology(context.Background(), env, json.RawMessage(args))
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	r := call(`{"op":"refit_lens_map","lens":"shape","tenant":"globex"}`)
	var got connector.RefitLensMapResult
	if r.IsError || json.Unmarshal([]byte(r.Content[0].Text), &got) != nil || got != want {
		t.Errorf("refit_lens_map = %s, want the connector's %+v", r.Content[0].Text, want)
	}
	if mc.lensRefitReq != (connector.RefitLensMapRequest{Tenant: "globex", Lens: "shape"}) {
		t.Errorf("refit_lens_map asked the connector %+v", mc.lensRefitReq)
	}

	refusal := func(r *loommcp.CallToolResult) (code, msg string) {
		var e struct{ Code, Error string }
		if !r.IsError || json.Unmarshal([]byte(r.Content[0].Text), &e) != nil {
			return "", r.Content[0].Text
		}
		return e.Code, e.Error
	}
	mc.lensRefitReq = connector.RefitLensMapRequest{}
	for _, args := range []string{`{"op":"refit_lens_map"}`, `{"op":"refit_lens_map","lens":""}`} {
		if code, msg := refusal(call(args)); code != "invalid_request" || mc.lensRefitReq != (connector.RefitLensMapRequest{}) {
			t.Errorf("%s = %s %q, connector got %+v; want invalid_request before the connector", args, code, msg, mc.lensRefitReq)
		}
	}
	for _, tc := range []struct {
		err  error
		code string
	}{
		{connector.WithMessage(connector.ErrLensMapForbidden, "for an operator"), "forbidden"},
		{connector.WithMessage(connector.ErrLensUnavailable, "no basis yet"), "lens_unavailable"},
		{connector.WithMessage(connector.ErrLensMapUnavailable, "no SQL Memory"), "unavailable"},
		{errors.New("open /var/lib/secret.db: denied"), "refit_failed"},
	} {
		mc.lensRefitErr = tc.err
		code, msg := refusal(call(`{"op":"refit_lens_map","lens":"shape"}`))
		if code != tc.code {
			t.Errorf("%v: code %q (%s), want %s", tc.err, code, msg, tc.code)
		}
		if strings.Contains(msg, "/var/lib") {
			t.Errorf("an internal failure's text reached the caller: %s", msg)
		}
	}
}
