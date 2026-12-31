package grpc

import (
	"context"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	googlegrpc "google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/openmode"
)

// throughInterceptors sends one call with md through the unary and the stream
// interceptor, and reports for each whether its handler ran and the error.
func throughInterceptors(s *Server, unary, stream string, md metadata.MD) (ran [2]bool, errs [2]error) {
	ctx := metadata.NewIncomingContext(context.Background(), md)
	_, errs[0] = s.UnaryAuthInterceptor()(ctx, nil, &googlegrpc.UnaryServerInfo{FullMethod: unary},
		func(context.Context, any) (any, error) { ran[0] = true; return nil, nil })
	errs[1] = s.StreamAuthInterceptor()(nil, ctxStream{ctx: ctx}, &googlegrpc.StreamServerInfo{FullMethod: stream},
		func(any, googlegrpc.ServerStream) error { ran[1] = true; return nil })
	return ran, errs
}

func openModeCases() []struct {
	name   string
	md     metadata.MD
	served bool
} {
	return []struct {
		name   string
		md     metadata.MD
		served bool
	}{
		{"loopback", metadata.Pairs(":authority", "127.0.0.1:8788"), true},
		{"localhost", metadata.Pairs(":authority", "localhost:8788"), true},
		{"public URL host", metadata.Pairs(":authority", "loomcycle.home.test"), true},
		{"own origin", metadata.Pairs(":authority", "localhost:8788", "origin", "http://localhost:8788", "sec-fetch-site", "same-origin"), true},
		{"foreign authority", metadata.Pairs(":authority", "evil.example:8788"), false},
		{"service name", metadata.Pairs(":authority", "loomcycle:8788"), false},
		{"no authority", metadata.MD{}, false},
		{"foreign origin", metadata.Pairs(":authority", "127.0.0.1:8788", "origin", "https://evil.example"), false},
		{"opaque origin", metadata.Pairs(":authority", "127.0.0.1:8788", "origin", "null"), false},
		{"cross-site page", metadata.Pairs(":authority", "127.0.0.1:8788", "sec-fetch-site", "cross-site"), false},
	}
}

// With no credential, a call for a name that is not this server's, or from
// another site's page, is refused before its handler, on unary and stream and
// on Health. The listener here is the opt-in posture's (every interface): the
// opt-in lets the server start, and does not widen the names it answers for,
// as on HTTP.
func TestOpenModeGuard_RefusesForeignAuthorityAndOrigin(t *testing.T) {
	s := &Server{
		aclMode:        authz.ModeCompat,
		authConfigured: func(context.Context) bool { return false },
		listenAddr:     "0.0.0.0:8788",
		publicURL:      "https://loomcycle.home.test",
	}
	for _, c := range openModeCases() {
		t.Run(c.name, func(t *testing.T) {
			for _, m := range [][2]string{
				{grpcMethodPrefix + "GetAgent", grpcMethodPrefix + "StreamRun"},
				{healthFullMethod, healthFullMethod},
			} {
				ran, errs := throughInterceptors(s, m[0], m[1], c.md)
				for i, kind := range []string{"unary", "stream"} {
					if ran[i] != c.served {
						t.Errorf("%s %s: handler ran = %v, want %v (err %v)", kind, m[i], ran[i], c.served, errs[i])
					}
					if c.served {
						continue
					}
					st := status.Convert(errs[i])
					if st.Code() != codes.PermissionDenied {
						t.Errorf("%s %s: code = %s, want PermissionDenied", kind, m[i], st.Code())
					}
					reason := ""
					for _, d := range st.Details() {
						if ei, ok := d.(*errdetails.ErrorInfo); ok {
							reason = ei.GetReason()
						}
					}
					if reason != openmode.RefusalCode {
						t.Errorf("%s %s: reason = %q, want %q", kind, m[i], reason, openmode.RefusalCode)
					}
				}
			}
		})
	}
}

// The listener's own address is a name of the server, another LAN address is
// not.
func TestOpenModeGuard_ListenHostIsAllowed(t *testing.T) {
	s := &Server{aclMode: authz.ModeCompat, listenAddr: "192.168.1.20:8788"} // no auth token: open mode
	for authority, served := range map[string]bool{"192.168.1.20:8788": true, "192.168.1.21:8788": false} {
		ran, errs := throughInterceptors(s, grpcMethodPrefix+"GetAgent", grpcMethodPrefix+"StreamRun", metadata.Pairs(":authority", authority))
		if ran != [2]bool{served, served} {
			t.Errorf("%s: handlers ran = %v, want %v (errs %v)", authority, ran, served, errs)
		}
	}
}

// With a credential configured the guard never answers: the bearer decides,
// whatever name the call used, and Health is served to anyone.
func TestOpenModeGuard_AuthOnIsUnchanged(t *testing.T) {
	s := &Server{
		aclMode:        authz.ModeCompat,
		authConfigured: func(context.Context) bool { return true },
		principalResolver: func(_ context.Context, bearer string) (auth.Principal, bool) {
			return auth.Principal{TenantID: "acme", Subject: "alice", Scopes: []string{auth.ScopeRunsRead}}, bearer == "good"
		},
	}
	for _, c := range openModeCases() {
		t.Run(c.name, func(t *testing.T) {
			if ran, errs := throughInterceptors(s, healthFullMethod, healthFullMethod, c.md); ran != [2]bool{true, true} {
				t.Errorf("Health: handlers ran = %v (errs %v)", ran, errs)
			}
			ran, errs := throughInterceptors(s, grpcMethodPrefix+"GetAgent", grpcMethodPrefix+"StreamRun", c.md)
			for i := range errs {
				if ran[i] || status.Code(errs[i]) != codes.Unauthenticated {
					t.Errorf("no bearer: handler ran = %v, err = %v; want Unauthenticated", ran[i], errs[i])
				}
			}
			md := metadata.Join(c.md, metadata.Pairs("authorization", "Bearer good"))
			if ran, errs := throughInterceptors(s, grpcMethodPrefix+"GetAgent", grpcMethodPrefix+"StreamRun", md); ran != [2]bool{true, true} {
				t.Errorf("good bearer: handlers ran = %v (errs %v)", ran, errs)
			}
		})
	}
}
