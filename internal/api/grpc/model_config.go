// model_config.go — the gRPC twin of /v1/_model_config (RFC IU): one op-based
// RPC over the connector, which holds who may, the rules, the audit and the
// answer, so this transport cannot differ from HTTP or MCP in any of them.
package grpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/protoadapt"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/connector"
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

// modelConfigCode is the gRPC code of each connector.ModelConfigErrorCode.
var modelConfigCode = map[string]codes.Code{
	"invalid_model_config":     codes.InvalidArgument,
	"bad_request":              codes.InvalidArgument,
	"forbidden":                codes.PermissionDenied,
	"not_found":                codes.NotFound,
	"revision_conflict":        codes.Aborted,
	"rate_limited":             codes.ResourceExhausted,
	"provider_unavailable":     codes.Unavailable,
	"no_store":                 codes.FailedPrecondition,
	"audit_unavailable":        codes.Unavailable,
	"model_config_unavailable": codes.Unavailable,
	"internal":                 codes.Internal,
}

// maxViolationBytes bounds the entries a refusal names. They travel in the
// trailer, and a client that gets over 8 KiB of it may report the call as
// ResourceExhausted instead: a refusal that never clears, read as "retry".
const maxViolationBytes = 4096

func modelConfigViolations(problems []connector.ModelConfigIssue) *errdetails.BadRequest {
	cut := func(s string) string {
		if len(s) > 512 {
			return strings.ToValidUTF8(s[:512], "") + "..."
		}
		return s
	}
	bad := &errdetails.BadRequest{}
	size := 0
	for i, p := range problems {
		v := &errdetails.BadRequest_FieldViolation{Field: cut(p.Path), Description: cut(p.Message)}
		if size += len(v.Field) + len(v.Description) + 8; size > maxViolationBytes {
			bad.FieldViolations = append(bad.FieldViolations, &errdetails.BadRequest_FieldViolation{Description: fmt.Sprintf("and %d more", len(problems)-i)})
			break
		}
		bad.FieldViolations = append(bad.FieldViolations, v)
	}
	return bad
}

// modelConfigErrToStatus maps a refusal onto the gRPC code for HTTP's status,
// with HTTP's code as the ErrorInfo reason.
func modelConfigErrToStatus(err error) error {
	if st, ok := aclRefusalStatus(err); ok {
		return st
	}
	reason := connector.ModelConfigErrorCode(err)
	if reason == "" {
		// The refusals of a model test (a budget, a rate, no free slot), as any
		// model call gets them.
		return mapRunnerErr(err)
	}
	var (
		details []protoadapt.MessageV1
		invalid *connector.ModelConfigInvalidError
	)
	if errors.As(err, &invalid) {
		details = append(details, modelConfigViolations(invalid.Problems))
	}
	st := status.New(modelConfigCode[reason], err.Error())
	details = append([]protoadapt.MessageV1{&errdetails.ErrorInfo{Reason: reason, Domain: errorDomain}}, details...)
	if with, derr := st.WithDetails(details...); derr == nil {
		return with.Err()
	}
	return st.Err()
}
