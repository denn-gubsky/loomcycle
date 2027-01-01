// n8n.go — gRPC handlers for the v0.9.x n8n RFC Phase 0 RPCs.
// ListChannels is sync request/response; StreamUserRunStates is a
// server-streamed RPC backed by the Connector's visitor-pattern.
package grpc

import (
	"context"
	"encoding/json"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// ListChannels — mirrors GET /v1/_channels.
func (s *Server) ListChannels(ctx context.Context, _ *loomcyclepb.ListChannelsRequest) (*loomcyclepb.ListChannelsResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	resp, err := s.connector.ListChannels(ctx)
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	// n8n picks a channel to publish to or await; a document's change feed is
	// neither, and there is one per document ever edited.
	resp.Channels = connector.WithoutDocumentFeeds(resp.Channels)
	// Nor is a workspace's own channel: its opening run's and its application's.
	resp.Channels = connector.WithoutWorkspaceChannels(resp.Channels)
	out := &loomcyclepb.ListChannelsResponse{
		Channels: make([]*loomcyclepb.ChannelDescriptor, 0, len(resp.Channels)),
	}
	for _, c := range resp.Channels {
		out.Channels = append(out.Channels, &loomcyclepb.ChannelDescriptor{
			Name:               c.Name,
			Scope:              c.Scope,
			Semantic:           c.Semantic,
			Publisher:          c.Publisher,
			Period:             c.Period,
			DefaultTtl:         int32(c.DefaultTTL),
			MaxMessages:        int32(c.MaxMessages),
			MessageCount:       c.MessageCount,
			OldestVisibleAt:    c.OldestVisibleAt,
			NewestVisibleAt:    c.NewestVisibleAt,
			Description:        c.Description,
			Hold:               c.Hold,
			Source:             c.Source,
			HooksJson:          hooksJSON(c.Hooks),
			WebhooksJson:       channelWebhooksJSON(c.Webhooks),
			HeldCount:          c.HeldCount,
			AwaitingHooksCount: c.AwaitingHooksCount,
		})
	}
	return out, nil
}

// StreamUserRunStates — server-streamed RPC that mirrors
// GET /v1/users/{user_id}/agents/stream. Yields one RunStateEvent
// per matching state transition until ctx fires.
func (s *Server) StreamUserRunStates(req *loomcyclepb.StreamUserRunStatesRequest, stream loomcyclepb.Loomcycle_StreamUserRunStatesServer) error {
	if s.connector == nil {
		return status.Error(codes.Unavailable, "connector not wired")
	}
	if req.GetUserId() == "" {
		return status.Error(codes.InvalidArgument, "user_id is required")
	}
	// A member (isolated or not) holds runs:read, so it reaches this RPC — but
	// it may stream only its OWN runs. Another user id is the same opaque
	// not-found the HTTP stream returns, so the RPC is no cross-user existence
	// oracle.
	if p, ok := auth.PrincipalFromContext(stream.Context()); auth.OwnRowsOnly(p, ok) && req.GetUserId() != p.Subject {
		return status.Error(codes.NotFound, "no such user")
	}

	// Tenant isolation (RFC L/N): confine the stream to the caller's tenant,
	// mirroring the HTTP handleStreamUserAgents which sets TenantID/TenantScoped
	// from principalTenantScope. Without this a scoped principal streamed every
	// tenant's live run-state transitions (the connector filter is gated on
	// TenantScoped, which the gRPC path previously left false).
	tenantID, allTenants := grpcTenantScope(stream.Context())
	cReq := connector.StreamUserRunStatesRequest{
		UserID:   req.GetUserId(),
		Statuses: req.GetStatuses(),
		Agent:    req.GetAgent(),
		// Narrow to one team walk's runs. Applied by the connector against
		// each event's parent_context.walk_id, exactly as the HTTP handler's
		// ?walk_id= does — the two transports must not disagree about what a
		// walk filter means.
		WalkID: req.GetWalkId(),
		// One run's direct children, by each event's parent_run_id.
		ParentRunID:  req.GetParentRunId(),
		Labels:       req.GetLabels(),
		TenantID:     tenantID,
		TenantScoped: !allTenants,
	}

	visit := func(evt connector.RunStateEvent) error {
		// Translate Connector event into the proto event. Send error
		// propagates as a non-sentinel error from the visitor; the
		// connector loop will treat it as a real error and unwind.
		return stream.Send(runStateEventToProto(evt))
	}

	err := s.connector.StreamUserRunStates(stream.Context(), cReq, visit)
	if err != nil {
		return runStateStreamError(err)
	}
	return nil
}

func runStateStreamError(err error) error {
	switch {
	case errors.Is(err, connector.ErrRunStateStreamUnavailable):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, connector.ErrInvalidWalkFilter):
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return status.Error(codes.Internal, err.Error())
}

func runStateEventToProto(evt connector.RunStateEvent) *loomcyclepb.RunStateEvent {
	return &loomcyclepb.RunStateEvent{
		RunId:         evt.RunID,
		AgentId:       evt.AgentID,
		Agent:         evt.Agent,
		UserId:        evt.UserID,
		ParentAgentId: evt.ParentAgentID,
		ParentRunId:   evt.ParentRunID,
		Status:        evt.Status,
		StopReason:    evt.StopReason,
		Error:         evt.Error,
		Ts:            evt.TS,
		ParentContext: parentContextToProto(evt.ParentContext),
		AwaitedState:  evt.AwaitedState,
		AwaitedOn:     evt.AwaitedOn,
		HoldExpiresAt: evt.HoldExpiresAt,
		NeedsPerson:   needsPersonToProto(evt.NeedsPerson),
		Content:       evt.Content,
	}
}

// StreamWalks mirrors HTTP's GET /v1/walks/stream. The connector decides from
// the principal on the ctx which walks the caller sees.
func (s *Server) StreamWalks(req *loomcyclepb.StreamWalksRequest, stream loomcyclepb.Loomcycle_StreamWalksServer) error {
	if s.connector == nil {
		return status.Error(codes.Unavailable, "connector not wired")
	}
	err := s.connector.StreamWalks(stream.Context(), connector.WalkStreamRequest{
		Labels: req.GetLabels(), Team: req.GetTeam(), WalksOnly: req.GetWalksOnly(), Tenant: req.GetTenant(),
	}, func(f connector.WalkStreamFrame) error {
		out := &loomcyclepb.WalkStreamFrame{}
		switch {
		case f.Open:
			out.Frame = &loomcyclepb.WalkStreamFrame_Open{Open: &loomcyclepb.WalkStreamOpen{}}
		case f.Event != nil:
			out.Frame = &loomcyclepb.WalkStreamFrame_RunState{RunState: runStateEventToProto(*f.Event)}
		default:
			out.Frame = &loomcyclepb.WalkStreamFrame_Gap{Gap: &loomcyclepb.WalkStreamGap{Lost: f.Lost}}
		}
		return stream.Send(out)
	})
	if err != nil {
		return runStateStreamError(err)
	}
	return nil
}

// parentContextToProto maps the run's lineage onto the wire message, or nil
// when the run carried none.
//
// It exists because the gRPC transport used to drop this entirely: the HTTP
// SSE frame has carried `parent_context` since v0.12.x, and a gRPC subscriber
// could neither attribute a finishing sub-agent to the request that started it
// nor tell which wave of a walk a run belonged to. The walk_id FILTER is
// server-side, so a client can now narrow the stream — but narrowing is only
// half of it; placing a run inside the walk needs the wave fields.
//
// Every field is copied explicitly rather than by reflection so a field added
// to store.ParentContext fails to compile here instead of silently going
// missing on one transport, which is the failure this whole change is fixing.
func parentContextToProto(pc *store.ParentContext) *loomcyclepb.ParentContext {
	if pc == nil {
		return nil
	}
	return &loomcyclepb.ParentContext{
		RootAgentRunId:  pc.RootAgentRunID,
		FunctionKey:     pc.FunctionKey,
		TierAtRun:       pc.TierAtRun,
		BoardScope:      pc.BoardScope,
		BoardChunkId:    pc.BoardChunkID,
		BoardDocumentId: pc.BoardDocumentID,
		WalkId:          pc.WalkID,
		WaveId:          pc.WaveID,
		WaveIndex:       int32(pc.WaveIndex),
		State:           pc.State,
		StateVisit:      int32(pc.StateVisit),
		Labels:          pc.Labels,
	}
}

// hooksJSON is a channel's hooks as the descriptor carries them: JSON, or
// nothing when the channel has none.
func hooksJSON(h hooks.EventHooks) []byte {
	if len(h) == 0 {
		return nil
	}
	b, err := json.Marshal(h)
	if err != nil {
		return nil
	}
	return b
}

// channelWebhooksJSON is a channel's webhooks on the wire, as JSON
// ([{"name": ..., "params": {...}}]) like its hooks: a param may be a
// string, a number or a boolean, which a typed proto message would have to
// spell as a oneof for no reader's benefit. Empty when there are none.
func channelWebhooksJSON(ws []config.ChannelWebhook) []byte {
	if len(ws) == 0 {
		return nil
	}
	b, err := json.Marshal(ws)
	if err != nil {
		return nil
	}
	return b
}
