package grpc

import (
	"context"
	"os"
	"testing"

	googlegrpc "google.golang.org/grpc"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/authz/authztest"
)

// Every access evaluation in these tests must carry a stamped rollout mode,
// as every production surface does (review 2026-11-29, B-5).
func TestMain(m *testing.M) { os.Exit(authztest.Main(m)) }

// compatModeServerOpts stamps the compat mode on every call of a test server
// built without the auth interceptors, as authenticate stamps an open-mode
// call: the handlers then decide as a deployment with no principal does.
func compatModeServerOpts() []googlegrpc.ServerOption {
	return []googlegrpc.ServerOption{
		googlegrpc.ChainUnaryInterceptor(func(ctx context.Context, req any, _ *googlegrpc.UnaryServerInfo, h googlegrpc.UnaryHandler) (any, error) {
			return h(authz.WithMode(ctx, authz.ModeCompat), req)
		}),
		googlegrpc.ChainStreamInterceptor(func(srv any, ss googlegrpc.ServerStream, _ *googlegrpc.StreamServerInfo, h googlegrpc.StreamHandler) error {
			return h(srv, &principalStream{ServerStream: ss, ctx: authz.WithMode(ss.Context(), authz.ModeCompat)})
		}),
	}
}
