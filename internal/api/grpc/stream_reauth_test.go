package grpc

import (
	"context"
	"testing"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
)

type ctxStream struct {
	googlegrpc.ServerStream
	ctx context.Context
}

func (s ctxStream) Context() context.Context { return s.ctx }

// A streaming RPC opened with a bearer carries the means to check that bearer
// again, which refuses it once it no longer resolves or no longer holds the
// RPC's scope, and hands on the caller as it is now. Open mode carries none.
func TestStreamAuthInterceptor_CarriesTheCredentialsRecheck(t *testing.T) {
	p := auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeRunsRead}}
	known, open := true, false
	s := &Server{
		aclMode:           authz.ModeCompat,
		authConfigured:    func(context.Context) bool { return !open },
		principalResolver: func(context.Context, string) (auth.Principal, bool) { return p, known },
	}
	info := &googlegrpc.StreamServerInfo{FullMethod: grpcMethodPrefix + "StreamRun"}
	local := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs("authorization", "Bearer good", ":authority", "127.0.0.1:8788"))
	call := func(check func(ctx context.Context, reauth connector.StreamReauth)) {
		t.Helper()
		if err := s.StreamAuthInterceptor()(nil, ctxStream{ctx: local}, info, func(_ any, ss googlegrpc.ServerStream) error {
			check(ss.Context(), connector.StreamReauthFrom(ss.Context()))
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	call(func(ctx context.Context, reauth connector.StreamReauth) {
		if reauth == nil {
			t.Fatal("the stream carries no re-check")
		}
		p.Subject = "renamed"
		fresh, err := reauth(ctx)
		if err != nil {
			t.Fatalf("re-check of a live token: %v", err)
		}
		if got, _ := auth.PrincipalFromContext(fresh); got.Subject != "renamed" {
			t.Errorf("the re-check handed on %q, want the caller as it is now", got.Subject)
		}
		p.Scopes = []string{auth.ScopeChannelRead}
		if _, err := reauth(ctx); status.Code(err) != codes.PermissionDenied {
			t.Errorf("re-check without the scope = %v, want PermissionDenied", err)
		}
		known = false
		if _, err := reauth(ctx); status.Code(err) != codes.Unauthenticated {
			t.Errorf("re-check of a revoked token = %v, want Unauthenticated", err)
		}
	})
	open = true
	call(func(_ context.Context, reauth connector.StreamReauth) {
		if reauth != nil {
			t.Error("open mode carries a re-check")
		}
	})
}
