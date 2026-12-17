// ontology_lens_map.go — the gRPC twin of POST /v1/_ontology/lenses/refit (RFC HU
// P6). The connector holds who may ask and in which tenant, and the refit itself, so
// this transport only maps the shapes and the refusals.
package grpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// RefitLensMap refits one lens's map of the tenant's documents now.
func (s *Server) RefitLensMap(ctx context.Context, req *loomcyclepb.RefitLensMapRequest) (*loomcyclepb.RefitLensMapResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "RefitLensMap requires a connector; this Server was constructed without one")
	}
	res, err := s.connector.RefitLensMap(ctx, connector.RefitLensMapRequest{Tenant: req.GetTenant(), Lens: req.GetLens()})
	if err != nil {
		return nil, lensMapErrToStatus(err)
	}
	return &loomcyclepb.RefitLensMapResponse{
		Tenant: res.Tenant, Lens: res.Lens, Status: res.Status, Note: res.Note, Model: res.Model,
		Version: int32(res.Version), LensVersion: int32(res.LensVersion), Documents: int32(res.Documents),
		Placed: int32(res.Placed), Removed: int32(res.Removed), More: res.More,
	}, nil
}

// lensMapErrToStatus maps a refit refusal onto the gRPC code matching HTTP's status
// (400/403/409/503), with the shared code as the ErrorInfo reason. HTTP's 409
// lens_unavailable is FAILED_PRECONDITION, as this API's other 409s are: the lens is
// not in a state a map can be fitted in. An internal failure's text is not returned,
// as on HTTP.
func lensMapErrToStatus(err error) error {
	reason := connector.LensMapCode(err)
	switch {
	case errors.Is(err, connector.ErrLensMapForbidden):
		return statusWithReason(codes.PermissionDenied, reason, err.Error())
	case errors.Is(err, connector.ErrLensUnavailable):
		return statusWithReason(codes.FailedPrecondition, reason, err.Error())
	case errors.Is(err, connector.ErrLensMapLensRequired):
		return statusWithReason(codes.InvalidArgument, reason, err.Error())
	case errors.Is(err, connector.ErrLensMapUnavailable):
		return statusWithReason(codes.Unavailable, reason, err.Error())
	}
	return statusWithReason(codes.Internal, "refit_failed", "the lens map could not be refitted; see the server log")
}
