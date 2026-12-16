// ontology_accept.go — the gRPC twin of accepting a change or retire proposal with
// POST /v1/_ontology/proposals (RFC GQ P4.2, its transports in P7.5). The connector
// holds who may accept, in which tenant, and the accept itself, so this transport
// only maps the shapes and the refusals, as ApplyOntologyRollback does.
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

// AcceptOntologyChange accepts an open change, retire or scheme proposal of the tenant
// ontology.
func (s *Server) AcceptOntologyChange(ctx context.Context, req *loomcyclepb.AcceptOntologyChangeRequest) (*loomcyclepb.AcceptOntologyChangeResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "AcceptOntologyChange requires a connector; this Server was constructed without one")
	}
	res, err := s.connector.AcceptOntologyChange(ctx, connector.AcceptOntologyChangeRequest{
		Tenant: req.GetTenant(), ChunkID: req.GetChunkId(), PlanFingerprint: req.GetPlanFingerprint(),
		RunQuestions: req.GetRunQuestions(), Margins: req.GetMargins(),
	})
	if err != nil {
		return nil, ontologyAcceptErrToStatus(err)
	}
	return &loomcyclepb.AcceptOntologyChangeResponse{Tenant: res.Tenant, ChangeAccepted: changeAcceptedToProto(res.ChangeAccepted),
		SchemeAccepted: schemeAcceptedToProto(res.SchemeAccepted), QuestionsRun: questionsCompareToProto(res.QuestionsRun)}, nil
}

func schemeAcceptedToProto(r *connector.OntologySchemeAcceptReport) *loomcyclepb.OntologySchemeAccepted {
	if r == nil {
		return nil
	}
	return &loomcyclepb.OntologySchemeAccepted{Scheme: r.Scheme, Concepts: int32(r.Concepts), SectionCreated: r.SectionCreated, Job: r.Job,
		Warnings: r.Warnings}
}

func changeAcceptedToProto(r *connector.OntologyChangeAcceptReport) *loomcyclepb.OntologyChangeAccepted {
	if r == nil {
		return nil
	}
	out := &loomcyclepb.OntologyChangeAccepted{
		Proposal: r.Proposal, Target: r.Target, TargetName: r.TargetName, Kind: r.Kind, Op: r.Op, Applied: r.Applied,
		Risk: r.Risk, Complete: r.Complete, Superseded: r.Superseded, Warnings: r.Warnings, Job: ontologyJobToProto(r.Job),
	}
	if len(r.Counts) > 0 {
		out.Counts = make(map[string]int32, len(r.Counts))
		for k, n := range r.Counts {
			out.Counts[k] = int32(n)
		}
	}
	return out
}

// ontologyAcceptErrToStatus maps an accept refusal onto the gRPC code matching HTTP's
// status, with HTTP's code as the ErrorInfo reason, as ontologyRollbackErrToStatus
// does: NOT_FOUND for not_a_proposal (404), INVALID_ARGUMENT for invalid_proposal
// (422) and not_a_change_proposal, FAILED_PRECONDITION for every 409. What HTTP's 409
// body carries beside the code goes in the ErrorInfo's metadata: `fingerprint` on
// plan_required and plan_stale, `applied` (HTTP's JSON array) on partially_applied.
// The plan's own refusals map as PlanOntology's; an internal failure's text is not
// returned.
func ontologyAcceptErrToStatus(err error) error {
	var ref *connector.OntologyAcceptRefusal
	if !errors.As(err, &ref) {
		if connector.OntologyPlanCode(err) != "" {
			return planOntologyErrToStatus(err)
		}
		return statusWithReason(codes.Internal, "ontology_write_failed", "the accept could not be applied; see the server log")
	}
	code := codes.FailedPrecondition
	meta := map[string]string{}
	switch ref.Code {
	case connector.AcceptNotAProposal:
		code = codes.NotFound
	case connector.AcceptInvalid, connector.AcceptNotAChange:
		code = codes.InvalidArgument
	case connector.AcceptPartiallyApplied:
		applied := ref.Applied
		if applied == nil {
			applied = []string{}
		}
		b, _ := json.Marshal(applied)
		meta["applied"] = string(b)
	}
	if ref.Fingerprint != "" {
		meta["fingerprint"] = ref.Fingerprint
	}
	st := status.New(code, ref.Message)
	info := &errdetails.ErrorInfo{Reason: ref.Code, Domain: errorDomain}
	if len(meta) > 0 {
		info.Metadata = meta
	}
	if withDetails, derr := st.WithDetails(info); derr == nil {
		return withDetails.Err()
	}
	return st.Err()
}
