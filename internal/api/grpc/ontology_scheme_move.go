// ontology_scheme_move.go — the gRPC twin of POST /v1/_ontology/schemes/move (RFC GM
// P1.5 PR7). The connector holds who may move a scheme, in which tenant, and the move
// itself, so this transport only maps the shapes and the refusals, as
// ApplyOntologyRollback does.
package grpc

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// MoveOntologyScheme moves a scheme's concepts into a scheme document, or back into
// the ontology document, keeping every chunk id.
func (s *Server) MoveOntologyScheme(ctx context.Context, req *loomcyclepb.MoveOntologySchemeRequest) (*loomcyclepb.MoveOntologySchemeResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "MoveOntologyScheme requires a connector; this Server was constructed without one")
	}
	res, err := s.connector.MoveOntologyScheme(ctx, connector.MoveOntologySchemeRequest{
		Tenant: req.GetTenant(), Scheme: req.GetScheme(), To: req.GetTo(), DocumentID: req.GetDocumentId(),
		PlanFingerprint: req.GetPlanFingerprint(),
	})
	if err != nil {
		// A refused move answers a partly filled result; it was not applied, so
		// none of it is rendered.
		return nil, ontologySchemeMoveErrToStatus(err)
	}
	m := res.Move
	return &loomcyclepb.MoveOntologySchemeResponse{Tenant: res.Tenant, Move: &loomcyclepb.OntologySchemeMoveReport{
		Scheme: &loomcyclepb.OntologyPlanEntry{ChunkId: m.Scheme.ChunkID, Name: m.Scheme.Name, Section: m.Scheme.Section, Kind: m.Scheme.Kind},
		To:     m.To, FromDocument: m.FromDocument, ToDocument: m.ToDocument, DocumentCreated: m.DocumentCreated,
		Concepts: int32(m.Concepts), Chunks: int32(m.Chunks), ContentVersionBefore: m.ContentVersionBefore,
		ContentVersion: m.ContentVersion, Release: m.Release, Notes: m.Notes, Warnings: m.Warnings,
	}}, nil
}

// ontologySchemeMoveErrToStatus maps a move refusal onto the gRPC code matching HTTP's
// status, with HTTP's code as the ErrorInfo reason: INVALID_ARGUMENT for
// invalid_request (422), FAILED_PRECONDITION for every 409. On plan_required and
// plan_stale the ErrorInfo's metadata carries what HTTP's 409 body carries beside the
// code: `fingerprint` and `plan` (HTTP's JSON object), so a client can retry without
// planning again. The plan's own refusals map as PlanOntology's; an internal
// failure's text is not returned.
func ontologySchemeMoveErrToStatus(err error) error {
	var ref *connector.OntologySchemeMoveRefusal
	if !errors.As(err, &ref) {
		if connector.OntologyPlanCode(err) != "" {
			return planOntologyErrToStatus(err)
		}
		return statusWithReason(codes.Internal, "ontology_write_failed", "the scheme could not be moved; see the server log")
	}
	code := codes.FailedPrecondition
	if ref.Code == connector.SchemeMoveInvalid {
		code = codes.InvalidArgument
	}
	info := &errdetails.ErrorInfo{Reason: ref.Code, Domain: errorDomain}
	if ref.Plan != nil {
		meta := map[string]string{"fingerprint": ref.Plan.Fingerprint}
		if b, merr := json.Marshal(ref.Plan); merr == nil {
			meta["plan"] = string(b)
		}
		info.Metadata = meta
	}
	st := status.New(code, ref.Message)
	if withDetails, derr := st.WithDetails(info); derr == nil {
		return withDetails.Err()
	}
	return st.Err()
}
