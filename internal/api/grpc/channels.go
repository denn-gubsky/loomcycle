// channels.go — gRPC handlers for the v0.9.x Channel CRUD ops
// (publish / subscribe / peek / ack). Thin RPC wrappers around the
// Connector methods at internal/api/http/connector_impl_channels.go;
// every typed connector error maps to a specific gRPC status code so
// language-portable clients (Python, Java, the n8n adapter) can
// branch on `status.Code(err)` instead of parsing strings.
package grpc

import (
	"context"
	"errors"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// channelErrCode maps the typed Connector errors to gRPC status codes.
// One place; every Channel CRUD RPC funnels through it so the wire
// mapping stays consistent. Mirrors writeChannelError() at the HTTP
// boundary (internal/api/http/channels_admin.go).
func channelErrCode(err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, connector.ErrChannelNotDeclared):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, connector.ErrTeamNotFound), errors.Is(err, connector.ErrTeamChannelNotDeclared):
		return status.Error(codes.NotFound, err.Error())
	case errors.Is(err, connector.ErrTeamChannelUserRequired), errors.Is(err, connector.ErrTeamChannelBadCount):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, connector.ErrChannelScopeInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, connector.ErrChannelCursorInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, connector.ErrChannelCursorRegression):
		return status.Error(codes.FailedPrecondition, err.Error())
	case errors.Is(err, connector.ErrSystemPublisherUnwired):
		return status.Error(codes.Unavailable, err.Error())
	case errors.Is(err, connector.ErrChannelHooksInvalid):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, runner.ErrAgentNotAllowed):
		// The access-control refusal the channel operation asks of the
		// instance (RFC FY Part E), as the HTTP route answers 403.
		return status.Error(codes.PermissionDenied, err.Error())
	default:
		return status.Error(codes.Internal, err.Error())
	}
}

// PublishChannel — mirrors POST /v1/_channels/{name}/publish (and the
// /v1/users/{user_id}/channels/{name}/publish variant; the URL family
// is HTTP-only — gRPC callers carry the scope distinction in the
// request fields directly).
func (s *Server) PublishChannel(ctx context.Context, req *loomcyclepb.PublishChannelRequest) (*loomcyclepb.PublishChannelResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := principalMayUseChannelScope(ctx, req.GetScope(), req.GetScopeId()); err != nil {
		return nil, err
	}
	resp, err := s.connector.PublishChannel(ctx, connector.ChannelPublishRequest{
		Channel:   req.GetChannel(),
		Scope:     req.GetScope(),
		ScopeID:   req.GetScopeId(),
		Payload:   req.GetPayload(),
		DeliverAt: req.GetDeliverAt(),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	return &loomcyclepb.PublishChannelResponse{
		MsgId:         resp.MsgID,
		Channel:       resp.Channel,
		CreatedAt:     resp.CreatedAt,
		VisibleAt:     resp.VisibleAt,
		Held:          resp.Held,
		AwaitingHooks: resp.AwaitingHooks,
		DroppedOldest: int32(resp.DroppedOldest),
		SubjectKnown:  resp.SubjectKnown,
	}, nil
}

// SubscribeChannel — mirrors POST /v1/_channels/{name}/subscribe. The
// HTTP route is a single-round-trip long-poll (not SSE); the gRPC RPC
// matches that semantic — unary, not server-streamed. Callers that
// want a continuous stream rebuild it via repeated SubscribeChannel
// calls (the n8n trigger node's pattern).
func (s *Server) SubscribeChannel(ctx context.Context, req *loomcyclepb.SubscribeChannelRequest) (*loomcyclepb.SubscribeChannelResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := principalMayUseChannelScope(ctx, req.GetScope(), req.GetScopeId()); err != nil {
		return nil, err
	}
	resp, err := s.connector.SubscribeChannel(ctx, connector.ChannelSubscribeRequest{
		Channel:     req.GetChannel(),
		Scope:       req.GetScope(),
		ScopeID:     req.GetScopeId(),
		FromCursor:  req.GetFromCursor(),
		MaxMessages: int(req.GetMaxMessages()),
		WaitMS:      int(req.GetWaitMs()),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	out := &loomcyclepb.SubscribeChannelResponse{
		Channel:    resp.Channel,
		NextCursor: resp.NextCursor,
		Messages:   make([]*loomcyclepb.ChannelMessage, 0, len(resp.Messages)),
	}
	for _, m := range resp.Messages {
		out.Messages = append(out.Messages, &loomcyclepb.ChannelMessage{
			Id:          m.ID,
			Value:       m.Value,
			PublishedAt: m.PublishedAt,
		})
	}
	return out, nil
}

// PeekChannel — mirrors GET /v1/_channels/{name}/peek. Non-destructive.
func (s *Server) PeekChannel(ctx context.Context, req *loomcyclepb.PeekChannelRequest) (*loomcyclepb.PeekChannelResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := principalMayUseChannelScope(ctx, req.GetScope(), req.GetScopeId()); err != nil {
		return nil, err
	}
	resp, err := s.connector.PeekChannel(ctx, connector.ChannelPeekRequest{
		Channel:     req.GetChannel(),
		Scope:       req.GetScope(),
		ScopeID:     req.GetScopeId(),
		FromCursor:  req.GetFromCursor(),
		MaxMessages: int(req.GetMaxMessages()),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	out := &loomcyclepb.PeekChannelResponse{
		Channel:    resp.Channel,
		Messages:   make([]*loomcyclepb.ChannelMessage, 0, len(resp.Messages)),
		NextCursor: resp.NextCursor,
	}
	for _, m := range resp.Messages {
		out.Messages = append(out.Messages, &loomcyclepb.ChannelMessage{
			Id:          m.ID,
			Value:       m.Value,
			PublishedAt: m.PublishedAt,
		})
	}
	return out, nil
}

// ListTeamChannels — mirrors GET /v1/_teamdef/{team}/channels. The connector
// resolves the team in the caller's tenant and confines the read to it.
func (s *Server) ListTeamChannels(ctx context.Context, req *loomcyclepb.ListTeamChannelsRequest) (*loomcyclepb.ListTeamChannelsResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := teamChannelScope(ctx, auth.ScopeChannelRead); err != nil {
		return nil, err
	}
	resp, err := s.connector.ListTeamChannels(ctx, connector.TeamChannelsRequest{Team: req.GetTeam(), Tenant: req.GetTenant()})
	if err != nil {
		return nil, channelErrCode(err)
	}
	out := &loomcyclepb.ListTeamChannelsResponse{
		Team:     resp.Team,
		Channels: make([]*loomcyclepb.TeamChannelDescriptor, 0, len(resp.Channels)),
	}
	for _, c := range resp.Channels {
		out.Channels = append(out.Channels, &loomcyclepb.TeamChannelDescriptor{
			Name: c.Name, Scope: c.Scope, Semantic: c.Semantic, Hold: c.Hold,
			DefaultTtl: int32(c.DefaultTTL), MaxMessages: int32(c.MaxMessages),
			DeclaredIn: c.DeclaredIn, DefId: c.DefID, Version: int32(c.Version),
			MessageCount: c.MessageCount, HeldCount: c.HeldCount, AwaitingHooksCount: c.AwaitingHooksCount,
			OldestVisibleAt: c.OldestVisibleAt, NewestVisibleAt: c.NewestVisibleAt,
		})
	}
	return out, nil
}

// PeekTeamChannel — mirrors GET /v1/_teamdef/{team}/channels/{name}/peek.
// Non-destructive. Which user's keyspace of a user-scoped channel a caller
// may read is the connector's decision, as on every transport.
func (s *Server) PeekTeamChannel(ctx context.Context, req *loomcyclepb.PeekTeamChannelRequest) (*loomcyclepb.PeekTeamChannelResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := teamChannelScope(ctx, auth.ScopeChannelRead); err != nil {
		return nil, err
	}
	resp, err := s.connector.PeekTeamChannel(ctx, connector.TeamChannelPeekRequest{
		Team: req.GetTeam(), Name: req.GetName(), Tenant: req.GetTenant(), UserID: req.GetUserId(),
		FromCursor: req.GetFromCursor(), MaxMessages: int(req.GetMaxMessages()),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	out := &loomcyclepb.PeekTeamChannelResponse{
		Team: resp.Team, Name: resp.Name, Scope: resp.Scope, DeclaredIn: resp.DeclaredIn,
		Messages:   make([]*loomcyclepb.ChannelMessage, 0, len(resp.Messages)),
		NextCursor: resp.NextCursor,
	}
	for _, m := range resp.Messages {
		out.Messages = append(out.Messages, &loomcyclepb.ChannelMessage{Id: m.ID, Value: m.Value, PublishedAt: m.PublishedAt})
	}
	return out, nil
}

// ReleaseTeamChannel — mirrors POST /v1/_teamdef/{team}/channels/{name}/release.
func (s *Server) ReleaseTeamChannel(ctx context.Context, req *loomcyclepb.ReleaseTeamChannelRequest) (*loomcyclepb.ReleaseTeamChannelResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := teamChannelScope(ctx, auth.ScopeChannelPublish); err != nil {
		return nil, err
	}
	resp, err := s.connector.ReleaseTeamChannel(ctx, connector.TeamChannelReleaseRequest{
		Team: req.GetTeam(), Name: req.GetName(), Tenant: req.GetTenant(), UserID: req.GetUserId(), Count: int(req.GetCount()),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	return &loomcyclepb.ReleaseTeamChannelResponse{
		Team: resp.Team, Name: resp.Name, Released: resp.Released,
		ReleasedCount: int32(resp.ReleasedCount), StillHeld: int32(resp.StillHeld),
	}, nil
}

// teamChannelScope refuses a caller whose token lacks the channel scope a
// team-channel operation needs — the gRPC twin of the HTTP teamChannelScopeOK.
// The RPCs are gated like the team, which a member reaches on the member path
// whatever it was granted; what they do is a channel read or write, so without
// this a token granted only runs:read would read a team's messages here while
// the channel RPCs refuse it. substrate:tenant implies both scopes; no
// principal (no authentication configured) is the operator.
func teamChannelScope(ctx context.Context, need string) error {
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || auth.HasScope(p.Scopes, need) {
		return nil
	}
	return status.Errorf(codes.PermissionDenied, "insufficient scope: a team's own channels require %s", need)
}

// AckChannel — mirrors POST /v1/_channels/{name}/ack.
func (s *Server) AckChannel(ctx context.Context, req *loomcyclepb.AckChannelRequest) (*loomcyclepb.AckChannelResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := principalMayUseChannelScope(ctx, req.GetScope(), req.GetScopeId()); err != nil {
		return nil, err
	}
	resp, err := s.connector.AckChannel(ctx, connector.ChannelAckRequest{
		Channel: req.GetChannel(),
		Scope:   req.GetScope(),
		ScopeID: req.GetScopeId(),
		Cursor:  req.GetCursor(),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	return &loomcyclepb.AckChannelResponse{Ok: resp.OK}, nil
}

// AwaitChannels — mirrors POST /v1/_channels/_await. Fan-in barrier across
// the channel set; non-committing. A timeout is NOT an error (the response
// carries timed_out=true) — only a malformed request / store fault errors.
func (s *Server) AwaitChannels(ctx context.Context, req *loomcyclepb.AwaitChannelsRequest) (*loomcyclepb.AwaitChannelsResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := principalMayUseChannelScope(ctx, req.GetScope(), req.GetScopeId()); err != nil {
		return nil, err
	}
	resp, err := s.connector.AwaitChannels(ctx, connector.ChannelAwaitRequest{
		Channels:    req.GetChannels(),
		Scope:       req.GetScope(),
		ScopeID:     req.GetScopeId(),
		Mode:        req.GetMode(),
		N:           int(req.GetN()),
		FromCursor:  req.GetFromCursor(),
		MaxMessages: int(req.GetMaxMessages()),
		WaitMS:      int(req.GetWaitMs()),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	results := make(map[string]*loomcyclepb.AwaitChannelEntry, len(resp.Results))
	for name, entry := range resp.Results {
		msgs := make([]*loomcyclepb.ChannelMessage, 0, len(entry.Messages))
		for _, m := range entry.Messages {
			msgs = append(msgs, &loomcyclepb.ChannelMessage{
				Id:          m.ID,
				Value:       m.Value,
				PublishedAt: m.PublishedAt,
			})
		}
		results[name] = &loomcyclepb.AwaitChannelEntry{Messages: msgs, NextCursor: entry.NextCursor}
	}
	return &loomcyclepb.AwaitChannelsResponse{
		Satisfied:     resp.Satisfied,
		TimedOut:      resp.TimedOut,
		Mode:          resp.Mode,
		Fired:         resp.Fired,
		TotalMessages: int32(resp.TotalMessages),
		Results:       results,
	}, nil
}

// BroadcastChannels — mirrors POST /v1/_channels/_broadcast. Fan-out of one
// payload to the channel set; atomic at the declare pre-flight (an
// undeclared channel returns NotFound with nothing published).
func (s *Server) BroadcastChannels(ctx context.Context, req *loomcyclepb.BroadcastChannelsRequest) (*loomcyclepb.BroadcastChannelsResponse, error) {
	if s.connector == nil {
		return nil, status.Error(codes.Unavailable, "connector not wired")
	}
	if err := principalMayUseChannelScope(ctx, req.GetScope(), req.GetScopeId()); err != nil {
		return nil, err
	}
	resp, err := s.connector.BroadcastChannels(ctx, connector.ChannelBroadcastRequest{
		Channels:  req.GetChannels(),
		Scope:     req.GetScope(),
		ScopeID:   req.GetScopeId(),
		Payload:   req.GetPayload(),
		DeliverAt: req.GetDeliverAt(),
	})
	if err != nil {
		return nil, channelErrCode(err)
	}
	out := &loomcyclepb.BroadcastChannelsResponse{
		Published:    int32(resp.Published),
		Failed:       int32(resp.Failed),
		Results:      make([]*loomcyclepb.BroadcastChannelEntry, 0, len(resp.Results)),
		SubjectKnown: resp.SubjectKnown,
	}
	for _, e := range resp.Results {
		out.Results = append(out.Results, &loomcyclepb.BroadcastChannelEntry{
			Channel:       e.Channel,
			MsgId:         e.MsgID,
			CreatedAt:     e.CreatedAt,
			VisibleAt:     e.VisibleAt,
			Error:         e.Error,
			Held:          e.Held,
			AwaitingHooks: e.AwaitingHooks,
		})
	}
	return out, nil
}
