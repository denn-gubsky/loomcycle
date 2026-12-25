package grpc

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
)

// TestGrpcAuthenticate_SharesTheFailedBearerThrottle pins ruling R10 (A-7) on
// gRPC: each wrong bearer is recorded against the caller's address, and a
// throttled address is refused ResourceExhausted before its bearer is
// resolved, so a right guess from it is refused too.
func TestGrpcAuthenticate_SharesTheFailedBearerThrottle(t *testing.T) {
	failures := map[string]int{}
	resolved := 0
	s := &Server{
		authConfigured: func(context.Context) bool { return true },
		principalResolver: func(_ context.Context, bearer string) (auth.Principal, bool) {
			resolved++
			return auth.Principal{Subject: "owner"}, bearer == "right"
		},
		bearerThrottled:     func(src string) bool { return failures[src] >= 3 },
		recordBearerFailure: func(_ context.Context, src string) { failures[src]++ },
	}
	from := func(ip, bearer string) context.Context {
		return peer.NewContext(mdCtx(bearer), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 4242}})
	}
	for i := 0; i < 3; i++ {
		if _, err := s.authenticate(from("203.0.113.7", "wrong")); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("guess %d: %v, want Unauthenticated", i+1, err)
		}
	}
	if failures["203.0.113.7"] != 3 {
		t.Fatalf("recorded failures = %v, want 3 for the caller's address", failures)
	}
	before := resolved
	if _, err := s.authenticate(from("203.0.113.7", "right")); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a right bearer from the throttled address: %v, want ResourceExhausted", err)
	}
	if resolved != before {
		t.Fatal("the throttled call's bearer was resolved")
	}
	if _, err := s.authenticate(from("198.51.100.4", "right")); err != nil {
		t.Fatalf("another address: %v", err)
	}
	if failures["198.51.100.4"] != 0 {
		t.Fatalf("a good bearer was recorded as a failure: %v", failures)
	}
}

// A link-local peer's address comes with a zone, which must not hide it from
// the throttle.
func TestGrpcPeerIP_AZonedPeerKeepsItsAddress(t *testing.T) {
	ctx := peer.NewContext(context.Background(), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("fe80::1"), Zone: "en0", Port: 4242}})
	if got := grpcPeerIP(ctx); !got.Equal(net.ParseIP("fe80::1")) {
		t.Errorf("grpcPeerIP = %v, want fe80::1", got)
	}
}
