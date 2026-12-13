package mcp

// ontology_placements.go — the `ontology` tool's op=placements, the MCP twin of POST
// /v1/_ontology/placements (RFC HU P3). It goes through the shared connector, which
// holds who may place, the tenant and the changes.
//
// The change list is `placements`, not `changes`: op=plan already owns `changes`, with
// its own item shape and bound, and one argument cannot carry both schemas.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// handleOntologyPlacements serves op=placements: {scheme, placements: [{document_id,
// add?, remove?}], dry_run?, tenant?}.
func handleOntologyPlacements(ctx context.Context, env *handlerEnv, args json.RawMessage) *loommcp.CallToolResult {
	var p struct {
		Scheme     string                              `json:"scheme"`
		Placements []connector.OntologyPlacementChange `json:"placements"`
		DryRun     bool                                `json:"dry_run"`
		Tenant     string                              `json:"tenant"`
	}
	if err := json.Unmarshal(args, &p); err != nil {
		return ontologyRefusal("placements", connector.PlacementsInvalid, errors.New("invalid arguments: "+err.Error()))
	}
	switch {
	case p.Scheme == "":
		return ontologyRefusal("placements", connector.PlacementsInvalid, errors.New("scheme is required: a scheme's name from describe_ontology"))
	case len(p.Placements) == 0 || len(p.Placements) > connector.OntologyPlacementsMaxChanges:
		return ontologyRefusal("placements", connector.PlacementsInvalid,
			fmt.Errorf("placements is required: 1 to %d changes, each {document_id, add?, remove?}", connector.OntologyPlacementsMaxChanges))
	}
	res, err := env.connector.OntologyPlacements(ctx, connector.OntologyPlacementsRequest{
		Tenant: p.Tenant, Scheme: p.Scheme, Changes: p.Placements, DryRun: p.DryRun})
	if err != nil {
		var ref *connector.OntologyPlacementsRefusal
		if errors.As(err, &ref) {
			return ontologyRefusal("placements", ref.Code, errors.New(ref.Message))
		}
		return ontologyRefusal("placements", "ontology_write_failed", errors.New("the placements could not be changed; see the server log"))
	}
	return toolResultJSON(res)
}
