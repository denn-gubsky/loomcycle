// walk_group.go — the gRPC twin of /v1/_walk_groups (RFC JR): one op-based RPC
// (list|set|delete) over the connector, which holds the rules, so this
// transport cannot differ from HTTP or MCP.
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

// WalkGroup lists, sets or deletes a tenant's walk groups.
func (s *Server) WalkGroup(ctx context.Context, req *loomcyclepb.WalkGroupRequest) (*loomcyclepb.WalkGroupResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unimplemented, "WalkGroup requires a connector; this Server was constructed without one")
	}
	res, err := s.connector.WalkGroup(ctx, connector.WalkGroupRequest{
		Op: req.GetOp(), Tenant: req.GetTenant(), Name: req.GetName(), MaxRunning: int(req.GetMaxRunning()),
	})
	if err != nil {
		return nil, walkGroupErrToStatus(err)
	}
	out := &loomcyclepb.WalkGroupResponse{}
	for _, g := range res.Groups {
		out.Groups = append(out.Groups, &loomcyclepb.WalkGroupEntry{
			Tenant: g.Tenant, Name: g.Name, MaxRunning: int32(g.MaxRunning),
			Running: int32(g.Running), Queued: int32(g.Queued), UpdatedAt: g.UpdatedAt, UpdatedBy: g.UpdatedBy,
		})
	}
	return out, nil
}

func walkGroupErrToStatus(err error) error {
	if st, ok := aclRefusalStatus(err); ok {
		return st
	}
	var code codes.Code
	var reason string
	switch {
	case errors.Is(err, connector.ErrWalkGroupInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, connector.ErrWalkGroupForbidden):
		return status.Error(codes.PermissionDenied, err.Error())
	case errors.Is(err, connector.ErrWalkGroupNotFound):
		code, reason = codes.NotFound, "walk_group_not_found"
	case errors.Is(err, connector.ErrWalkGroupInUse):
		code, reason = codes.FailedPrecondition, "walk_group_in_use"
	case errors.Is(err, connector.ErrWalkGroupStoreUnavailable):
		return status.Error(codes.FailedPrecondition, err.Error())
	default:
		return status.Errorf(codes.Internal, "walk group: %v", err)
	}
	// The reason is HTTP's code for the same refusal.
	st, derr := status.New(code, err.Error()).WithDetails(&errdetails.ErrorInfo{Reason: reason, Domain: errorDomain})
	if derr != nil {
		return status.Error(code, err.Error())
	}
	return st.Err()
}
