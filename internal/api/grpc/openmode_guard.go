package grpc

import (
	"context"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/openmode"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The open-mode guard, the twin of HTTP's (internal/api/http/openmode_guard.go):
// with no credential configured, a call is served only when its :authority names
// this server, and never when a browser sent it from another site's page.
//
// It is defence in depth. No browser reaches this listener directly: it speaks
// cleartext HTTP/2 only, with no gRPC-Web. A proxy on the same host that
// translates (TLS termination, gRPC-Web) can put one there, past the boot check,
// since the listener itself is on loopback. Every gRPC call is an HTTP/2 POST,
// so each is held to the Origin check HTTP applies to a write.

const openModeFix = "; this server has no credential (open mode), so only local, same-origin calls are served. " +
	"Set LOOMCYCLE_AUTH_TOKEN to use it from elsewhere, or set LOOMCYCLE_PUBLIC_URL to the name clients call it by"

// inOpenMode reports whether the server authenticates nobody. A store fault
// reads as "auth on" (authConfigured fails closed).
func (s *Server) inOpenMode(ctx context.Context) bool {
	if s.authConfigured != nil {
		return !s.authConfigured(ctx)
	}
	return s.authToken == ""
}

// openModeRefusal is the refusal a call gets in open mode, or nil. The caller
// asks inOpenMode. PermissionDenied for both checks: gRPC has no counterpart
// of HTTP's 421, and a client must not retry either one.
func (s *Server) openModeRefusal(ctx context.Context) error {
	md, _ := metadata.FromIncomingContext(ctx)
	authority := mdCarrier(md).Get(":authority")
	if !openmode.HostAllowed(authority, s.listenAddr, s.publicURL) {
		return openModeStatus("the call names a host this server does not answer for")
	}
	if !openmode.SameOrigin(mdCarrier(md).Get("sec-fetch-site"), md.Get("origin"), authority) {
		return openModeStatus("a call from another site is refused")
	}
	return nil
}

func openModeStatus(msg string) error {
	st := status.New(codes.PermissionDenied, msg+openModeFix)
	withDetails, err := st.WithDetails(&errdetails.ErrorInfo{
		Reason:   openmode.RefusalCode,
		Domain:   errorDomain,
		Metadata: map[string]string{"category": string(tools.CategoryPermission), "is_retryable": "false"},
	})
	if err != nil {
		return st.Err()
	}
	return withDetails.Err()
}
