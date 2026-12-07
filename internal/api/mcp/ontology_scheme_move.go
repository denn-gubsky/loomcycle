package mcp

// ontology_scheme_move.go — the `ontology` tool's op=move_scheme, the MCP twin of POST
// /v1/_ontology/schemes/move (RFC GM P1.5 PR7). It goes through the shared connector,
// which holds who may move a scheme, the tenant and the move itself.

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// handleOntologySchemeMove serves op=move_scheme: {scheme, to: "document" | "inline",
// document_id?, plan_fingerprint?, tenant?}.
func handleOntologySchemeMove(ctx context.Context, env *handlerEnv, args json.RawMessage) *loommcp.CallToolResult {
	var p struct {
		Scheme          string          `json:"scheme"`
		To              json.RawMessage `json:"to"`
		DocumentID      string          `json:"document_id"`
		PlanFingerprint string          `json:"plan_fingerprint"`
		Tenant          string          `json:"tenant"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return ontologyRefusal("move_scheme", connector.SchemeMoveInvalid, errors.New("invalid arguments: "+err.Error()))
	}
	var to string
	if len(p.To) > 0 && json.Unmarshal(p.To, &to) != nil {
		return ontologyRefusal("move_scheme", connector.SchemeMoveInvalid, errors.New(`to must be "document" or "inline"`))
	}
	res, err := env.connector.MoveOntologyScheme(ctx, connector.MoveOntologySchemeRequest{
		Tenant: p.Tenant, Scheme: p.Scheme, To: to, DocumentID: p.DocumentID, PlanFingerprint: p.PlanFingerprint,
	})
	if err != nil {
		return ontologySchemeMoveRefusal(err)
	}
	return toolResultJSON(res)
}

// ontologySchemeMoveRefusal renders a refused move as HTTP's error body: {code, error}
// with fingerprint and plan for plan_required and plan_stale. The plan's own refusals
// carry their codes; an internal failure carries no text, as on HTTP.
func ontologySchemeMoveRefusal(err error) *loommcp.CallToolResult {
	var ref *connector.OntologySchemeMoveRefusal
	if errors.As(err, &ref) {
		body := map[string]any{"code": ref.Code, "error": ref.Message}
		if ref.Plan != nil {
			body["fingerprint"], body["plan"] = ref.Plan.Fingerprint, ref.Plan
		}
		b, _ := json.Marshal(body)
		return toolErr(string(b))
	}
	if code := connector.OntologyPlanCode(err); code != "" {
		return ontologyRefusal("move_scheme", code, err)
	}
	return ontologyRefusal("move_scheme", "ontology_write_failed", errors.New("the scheme could not be moved; see the server log"))
}
