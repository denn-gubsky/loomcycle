// ontology_placements.go — the gRPC twin of POST /v1/_ontology/placements (RFC HU P3).
// The connector holds who may place, the tenant and the changes, so this transport only
// maps the shapes and the refusals, as OntologySchemeTree does.
package grpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// OntologyPlacements adds, removes and moves documents' placements under a scheme's
// concepts in bulk.
func (s *Server) OntologyPlacements(ctx context.Context, req *loomcyclepb.OntologyPlacementsRequest) (*loomcyclepb.OntologyPlacementsResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "OntologyPlacements requires a connector; this Server was constructed without one")
	}
	changes := make([]connector.OntologyPlacementChange, 0, len(req.GetChanges()))
	for _, c := range req.GetChanges() {
		changes = append(changes, connector.OntologyPlacementChange{DocumentID: c.GetDocumentId(), Add: c.GetAdd(), Remove: c.GetRemove()})
	}
	res, err := s.connector.OntologyPlacements(ctx, connector.OntologyPlacementsRequest{
		Tenant: req.GetTenant(), Scheme: req.GetScheme(), Changes: changes, DryRun: req.GetDryRun(),
	})
	if err != nil {
		return nil, ontologyPlacementsErrToStatus(err)
	}
	out := &loomcyclepb.OntologyPlacementsResponse{
		Tenant: res.Tenant, Scheme: res.Scheme, DryRun: res.DryRun, Counts: map[string]int32{},
	}
	for k, v := range res.Counts {
		out.Counts[k] = int32(v)
	}
	for _, r := range res.Results {
		out.Results = append(out.Results, &loomcyclepb.OntologyPlacementOutcome{
			Index: int32(r.Index), DocumentId: r.DocumentID, Add: r.Add, Remove: r.Remove, Outcome: r.Outcome,
			Reason: r.Reason, Detail: r.Detail, AddOutcome: r.AddOutcome, RemoveOutcome: r.RemoveOutcome,
			StatementId: r.StatementID,
		})
	}
	return out, nil
}

// ontologyPlacementsErrToStatus maps a refused call onto the gRPC code matching HTTP's
// status, with HTTP's code as the ErrorInfo reason. An internal failure's text is not
// returned.
func ontologyPlacementsErrToStatus(err error) error {
	var ref *connector.OntologyPlacementsRefusal
	if !errors.As(err, &ref) {
		return statusWithReason(codes.Internal, "ontology_write_failed", "the placements could not be changed; see the server log")
	}
	code := codes.Unavailable
	switch ref.Code {
	case connector.PlacementsInvalid:
		code = codes.InvalidArgument
	case connector.PlacementsForbidden:
		code = codes.PermissionDenied
	case connector.PlacementsSchemeNotFound:
		code = codes.NotFound
	}
	return statusWithReason(code, ref.Code, ref.Message)
}
