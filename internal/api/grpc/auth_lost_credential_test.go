package grpc

import (
	"context"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	a2aapi "github.com/denn-gubsky/loomcycle/internal/api/a2a"
	"github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
	lchttp "github.com/denn-gubsky/loomcycle/internal/api/http"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The gRPC interceptor and the A2A frontier take the open-mode decision from
// the HTTP server, as boot wires them. Once authentication was on, losing the
// last admin token must close both, not open them.
func TestAuth_LastAdminTokenGoneClosesGRPCAndA2A(t *testing.T) {
	ctx := context.Background()
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "grpc-lost.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	httpSrv := lchttp.New(&config.Config{}, oneProvider{&answerProvider{}}, []tools.Tool{}, concurrency.New(4, 4, time.Second), st)
	adapter := New(Config{
		Store:             st,
		CancelReg:         cancel.NewRegistry(),
		Connector:         httpSrv,
		Runner:            httpSrv,
		PrincipalResolver: httpSrv.ResolvePrincipal,
		AuthConfigured:    httpSrv.AuthConfigured,
	})
	frontier := a2aapi.FrontierAuthenticator(httpSrv.AuthConfigured, httpSrv.ResolvePrincipal, false, httpSrv.AuthGuard())

	assertClosed := func(when string) {
		t.Helper()
		called := false
		_, err := adapter.UnaryAuthInterceptor()(ctx, &loomcyclepb.GetAgentRequest{},
			&googlegrpc.UnaryServerInfo{FullMethod: loomcyclepb.Loomcycle_GetAgent_FullMethodName},
			func(context.Context, any) (any, error) { called = true; return nil, nil })
		if called || status.Code(err) != codes.Unauthenticated {
			t.Errorf("%s: gRPC call with no bearer: handler called = %v, err = %v; want Unauthenticated", when, called, err)
		}
		if peer, ok := frontier(ctx, http.Header{}); ok {
			t.Errorf("%s: A2A admitted a peer with no bearer as %q", when, peer.Name)
		}
	}

	if _, err := st.OperatorTokenDefCreate(ctx, store.OperatorTokenDefRow{
		DefID: "def_root", Name: "root", TenantID: "default", Subject: "root",
		TokenHash: "not-a-real-token-hash", AllowedScopes: []string{auth.ScopeAdmin},
	}); err != nil {
		t.Fatal(err)
	}
	assertClosed("with the token live")
	if err := st.OperatorTokenDefSetRetiredAt(ctx, "def_root", time.Now().Add(-time.Second)); err != nil {
		t.Fatal(err)
	}
	assertClosed("after the last admin token retired")
}
