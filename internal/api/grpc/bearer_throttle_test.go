package grpc

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authguard/authguardtest"
)

// TestGrpcAuthenticate_SharesTheFailedBearerThrottle pins ruling R10 (A-7) on
// gRPC: each wrong bearer is recorded against the caller's address, and a
// throttled address is refused ResourceExhausted before its bearer is
// resolved, so a right guess from it is refused too.
func TestGrpcAuthenticate_SharesTheFailedBearerThrottle(t *testing.T) {
	guard, failures := authguardtest.New()
	resolved := 0
	s := &Server{
		authConfigured: func(context.Context) bool { return true },
		principalResolver: func(_ context.Context, bearer string) (auth.Principal, bool) {
			resolved++
			return auth.Principal{Subject: "owner"}, bearer == "right"
		},
		guard: guard,
	}
	from := func(ip, bearer string) context.Context {
		return peer.NewContext(mdCtx(bearer), &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(ip), Port: 4242}})
	}
	for i := 0; i < authguard.FailureLimit; i++ {
		if _, err := s.authenticate(from("203.0.113.7", "wrong")); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("guess %d: %v, want Unauthenticated", i+1, err)
		}
	}
	if n := failures.Failures("203.0.113.7"); n != authguard.FailureLimit {
		t.Fatalf("recorded %d failures, want %d for the caller's address", n, authguard.FailureLimit)
	}
	before := resolved
	if _, err := s.authenticate(from("203.0.113.7", "right")); status.Code(err) != codes.ResourceExhausted {
		t.Fatalf("a right bearer from the throttled address: %v, want ResourceExhausted", err)
	}
	if resolved != before {
		t.Fatal("the throttled call's bearer was resolved")
	}
	// A minted token cannot be guessed, so it is checked all the same.
	minted, _, err := auth.MintToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.authenticate(from("203.0.113.7", minted)); status.Code(err) != codes.Unauthenticated || resolved != before+1 {
		t.Fatalf("an unknown minted token from the paused address: %v, resolved %d time(s), want it checked", err, resolved-before)
	}
	if _, err := s.authenticate(from("198.51.100.4", "right")); err != nil {
		t.Fatalf("another address: %v", err)
	}
	if n := failures.Failures("198.51.100.4"); n != 0 {
		t.Fatalf("a good bearer was recorded as %d failure(s)", n)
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
