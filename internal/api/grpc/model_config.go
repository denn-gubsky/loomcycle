// model_config.go — the gRPC twin of /v1/_model_config (RFC IU): one op-based
// RPC over the connector, which holds who may, the rules, the audit and the
// answer, so this transport cannot differ from HTTP or MCP in any of them.
package grpc

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
)

// ModelConfig reads and changes the stored model configuration.
func (s *Server) ModelConfig(ctx context.Context, req *loomcyclepb.ModelConfigRequest) (*loomcyclepb.ModelConfigResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "ModelConfig requires a connector; this Server was constructed without one")
	}
	res, err := s.connector.ModelConfig(ctx, connector.ModelConfigRequest{
		Op: req.GetOp(), Scope: req.GetScope(), Tenant: req.GetTenant(), BaseRevision: req.BaseRevision,
		Patch: req.GetPatchJson(), DryRun: req.GetDryRun(), Revision: req.GetRevision(),
		Provider: req.GetProvider(), Model: req.GetModel(), Policy: req.GetPolicyJson(),
	})
	if err != nil {
		return nil, modelConfigErrToStatus(err)
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, status.Error(codes.Internal, "model configuration: the answer could not be encoded")
	}
	return &loomcyclepb.ModelConfigResponse{Scope: res.Scope, Tenant: res.Tenant, Revision: res.Revision, ResultJson: raw}, nil
}

// modelConfigErrToStatus maps a refusal onto the gRPC code for HTTP's status,
// with HTTP's code as the ErrorInfo reason.
func modelConfigErrToStatus(err error) error {
	if st, ok := aclRefusalStatus(err); ok {
		return st
	}
	var (
		code    codes.Code
		reason  string
		details []protoadapt.MessageV1
		invalid *connector.ModelConfigInvalidError
	)
	switch {
	case errors.As(err, &invalid):
		code, reason = codes.InvalidArgument, "invalid_model_config"
		bad := &errdetails.BadRequest{}
		for _, p := range invalid.Problems {
			bad.FieldViolations = append(bad.FieldViolations, &errdetails.BadRequest_FieldViolation{Field: p.Path, Description: p.Message})
		}
		details = append(details, bad)
	case errors.Is(err, connector.ErrModelConfigInvalid):
		code, reason = codes.InvalidArgument, "bad_request"
	case errors.Is(err, connector.ErrModelConfigForbidden):
		code, reason = codes.PermissionDenied, "forbidden"
	case errors.Is(err, connector.ErrModelConfigNotFound):
		code, reason = codes.NotFound, "not_found"
	case errors.Is(err, connector.ErrModelConfigConflict):
		code, reason = codes.Aborted, "revision_conflict"
	case errors.Is(err, connector.ErrModelConfigRateLimited):
		code, reason = codes.ResourceExhausted, "rate_limited"
	case errors.Is(err, connector.ErrModelConfigProvider):
		code, reason = codes.Unavailable, "provider_unavailable"
	case errors.Is(err, connector.ErrModelConfigNoStore):
		code, reason = codes.FailedPrecondition, "no_store"
	case errors.Is(err, connector.ErrModelConfigAuditUnavailable):
		code, reason = codes.Unavailable, "audit_unavailable"
	case errors.Is(err, modelconfig.ErrUnavailable):
		code, reason = codes.Unavailable, "model_config_unavailable"
	default:
		// The refusals of a model test (a budget, a rate, no free slot), as any
		// model call gets them.
		return mapRunnerErr(err)
	}
	st := status.New(code, err.Error())
	details = append([]protoadapt.MessageV1{&errdetails.ErrorInfo{Reason: reason, Domain: errorDomain}}, details...)
	if with, derr := st.WithDetails(details...); derr == nil {
		return with.Err()
	}
	return st.Err()
}
