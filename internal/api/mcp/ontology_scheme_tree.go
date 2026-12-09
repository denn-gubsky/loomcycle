package mcp

// ontology_scheme_tree.go — the `ontology` tool's op=tree, the MCP twin of GET
// /v1/_ontology/schemes/tree (RFC HU P1). It goes through the shared connector, which
// holds the tenant and the read.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// handleOntologySchemeTree serves op=tree: {scheme, node?, after?, limit?,
// include_proposed?, tenant?}.
func handleOntologySchemeTree(ctx context.Context, env *handlerEnv, args json.RawMessage) *loommcp.CallToolResult {
	var p struct {
		Scheme          string `json:"scheme"`
		Node            string `json:"node"`
		After           string `json:"after"`
		Limit           *int   `json:"limit"`
		IncludeProposed bool   `json:"include_proposed"`
		Tenant          string `json:"tenant"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return ontologyRefusal("tree", "invalid_request", errors.New("invalid arguments: "+err.Error()))
	}
	if p.Scheme == "" {
		return ontologyRefusal("tree", "invalid_request", errors.New("scheme is required: a scheme's name from describe_ontology"))
	}
	req := connector.OntologySchemeTreeRequest{Tenant: p.Tenant, Scheme: p.Scheme, Node: p.Node, After: p.After,
		IncludeProposed: p.IncludeProposed}
	if p.Limit != nil {
		// An explicit 0 is out of range, as HTTP's ?limit=0 is; absent is the default.
		req.Limit = *p.Limit
		if req.Limit == 0 {
			req.Limit = -1
		}
	}
	res, err := env.connector.OntologySchemeTree(ctx, req)
	if err != nil {
		var ref *connector.OntologySchemeTreeRefusal
		if errors.As(err, &ref) {
			return ontologyRefusal("tree", ref.Code, errors.New(ref.Message))
		}
		return ontologyRefusal("tree", "ontology_read_failed", errors.New("the scheme tree could not be read; see the server log"))
	}
	return toolResultJSON(res)
}
