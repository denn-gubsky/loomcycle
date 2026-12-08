// ontology_scheme_document.go — the gRPC twin of POST /v1/_ontology/schemes/document
// (RFC GM P1.5). The connector holds who may call it, in which tenant, and the work
// itself, so this transport only maps the shapes and the refusals, as
// MoveOntologyScheme does.
package grpc

import (
	"context"
	"errors"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// CreateOntologySchemeDocument gives an empty scheme of the tenant ontology a scheme
// document.
func (s *Server) CreateOntologySchemeDocument(ctx context.Context, req *loomcyclepb.CreateOntologySchemeDocumentRequest) (*loomcyclepb.CreateOntologySchemeDocumentResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "CreateOntologySchemeDocument requires a connector; this Server was constructed without one")
	}
	res, err := s.connector.CreateOntologySchemeDocument(ctx, connector.CreateOntologySchemeDocumentRequest{
		Tenant: req.GetTenant(), Scheme: req.GetScheme(), Title: req.GetTitle(), Path: req.GetPath(),
		PlanFingerprint: req.GetPlanFingerprint(),
	})
	if err != nil {
		return nil, ontologySchemeDocumentErrToStatus(err)
	}
	return &loomcyclepb.CreateOntologySchemeDocumentResponse{
		Tenant: res.Tenant, Scheme: res.Scheme, DocumentId: res.DocumentID, Path: res.Path, ContentVersion: res.ContentVersion,
	}, nil
}

// ontologySchemeDocumentErrToStatus maps a refusal onto the gRPC code matching HTTP's
// status, with HTTP's code as the ErrorInfo reason: INVALID_ARGUMENT for invalid_body
// (400) and document_refused (422), PERMISSION_DENIED for forbidden, NOT_FOUND for
// scheme_not_found, UNAVAILABLE for ontology_unavailable, and FAILED_PRECONDITION for
// every 409. On plan_required and plan_stale the ErrorInfo's metadata carries what
// HTTP's 409 body carries beside the code: `fingerprint`. An internal failure's text
// is not returned.
func ontologySchemeDocumentErrToStatus(err error) error {
	var ref *connector.OntologySchemeDocumentRefusal
	if !errors.As(err, &ref) {
		return statusWithReason(codes.Internal, "ontology_write_failed", "the scheme document could not be made; see the server log")
	}
	code := codes.FailedPrecondition
	switch ref.Code {
	case connector.SchemeDocInvalid, connector.SchemeDocCreateRefused:
		code = codes.InvalidArgument
	case connector.SchemeDocForbidden:
		code = codes.PermissionDenied
	case connector.SchemeDocNotFound:
		code = codes.NotFound
	case connector.SchemeDocUnavailable:
		code = codes.Unavailable
	}
	info := &errdetails.ErrorInfo{Reason: ref.Code, Domain: errorDomain}
	if ref.Code == connector.SchemeDocPlanRequired || ref.Code == connector.SchemeDocPlanStale {
		info.Metadata = map[string]string{"fingerprint": ref.Fingerprint}
	}
	st := status.New(code, ref.Message)
	if withDetails, derr := st.WithDetails(info); derr == nil {
		return withDetails.Err()
	}
	return st.Err()
}
