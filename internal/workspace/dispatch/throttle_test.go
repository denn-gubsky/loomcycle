package dispatch_test

import (
	"context"
	"net"
	"net/netip"
	"testing"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authguard/authguardtest"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// failFrom makes src's count n failures.
func failFrom(g *authguard.Guard, src string, n int) {
	for range n {
		g.After(context.Background(), &authguard.Attempt{Surface: authguard.SurfaceWorker, Source: src, Credential: "x"}, false)
	}
}

func attach(t *testing.T, target, tok, id string) error {
	t.Helper()
	_, err := dialFake(t, target, tok).hello(&workspacepb.Hello{WorkerId: id, ProtocolVersion: workspace.ProtocolVersion, Engine: workspace.EngineHost, Capacity: 1})
	return err
}

// A hand-set secret can be guessed, so its answers must not confirm a guess:
// an unknown one, a real one that may not attach and any from a blocked
// address get the same refusal, and each wrong one counts once.
func TestThrottle_AHandSetSecretIsPacedAndLearnsNothing(t *testing.T) {
	const src = "203.0.113.7"
	g, c := authguardtest.New()
	const before = authguard.FailureLimit - 3
	failFrom(g, src, before)
	d, target := core(t, newMemStore(), dispatch.Options{})
	d.SetGuard(g, func(netip.Addr, func(string) []string) net.IP { return net.ParseIP(src) })

	unknown := attach(t, target, "wrong-guess", "w1")
	if status.Code(unknown) != codes.Unavailable {
		t.Fatalf("an unknown secret: %v, want Unavailable", unknown)
	}
	if real := attach(t, target, tokHandAdmin, "w1"); real == nil || real.Error() != unknown.Error() {
		t.Errorf("a real admin secret answers %v, an unknown one %v: the difference confirms the guess", real, unknown)
	}
	if n := c.Failures(src) - before; n != 2 {
		t.Fatalf("%d failures counted, want 2", n)
	}
	// tokAcme is a hand-set secret that may attach, and does before the block.
	if err := attach(t, target, tokAcme, "w1"); err != nil {
		t.Fatalf("a good secret before the block: %v", err)
	}
	_ = attach(t, target, "wrong-again", "w1")
	if err := attach(t, target, tokAcme, "w2"); err == nil || err.Error() != unknown.Error() {
		t.Errorf("a good secret from the blocked address: %v, want the wrong secret's answer %v", err, unknown)
	}
	if n := c.Failures(src) - before; n != 3 {
		t.Errorf("%d failures counted, want 3: a blocked call is not judged", n)
	}
}

// A minted token cannot be guessed: it is neither counted nor paused, so a
// neighbour's wrong secrets never cut off a healthy worker, and its refusal
// still says why.
func TestThrottle_AMintedTokenIsLeftOut(t *testing.T) {
	const src = "203.0.113.7"
	minted := auth.TokenPrefix + "WorkerWorkerWorkerWorkerWorkerWorkerWorker"
	setToken(t, minted, &auth.Principal{TenantID: "acme", Subject: "w", Scopes: []string{auth.ScopeWorkersAttach}, TokenDefID: "def-minted"})
	g, c := authguardtest.New()
	failFrom(g, src, authguard.FailureLimit)
	d, target := core(t, newMemStore(), dispatch.Options{})
	d.SetGuard(g, func(netip.Addr, func(string) []string) net.IP { return net.ParseIP(src) })

	if err := attach(t, target, minted, "w1"); err != nil {
		t.Errorf("a minted token from a blocked address: %v", err)
	}
	if err := attach(t, target, tokAdmin, "w2"); status.Code(err) != codes.PermissionDenied {
		t.Errorf("a minted admin token: %v, want PermissionDenied", err)
	}
	if n := c.Failures(src); n != authguard.FailureLimit {
		t.Errorf("%d failures counted, want none added", n-authguard.FailureLimit)
	}
}

// The runtime's private socket has one caller, its own child: nothing there
// is counted.
func TestThrottle_ThePrivateSocketIsLeftOut(t *testing.T) {
	d, _, unix := localCore(t, "default")
	g, c := authguardtest.New()
	d.SetGuard(g, func(netip.Addr, func(string) []string) net.IP { return net.IPv4(127, 0, 0, 1) })
	if err := attach(t, unix, "wrong", "w1"); status.Code(err) != codes.PermissionDenied {
		t.Errorf("err = %v, want PermissionDenied", err)
	}
	if n := c.Failures("127.0.0.1"); n != 0 {
		t.Errorf("counted %d", n)
	}
}
