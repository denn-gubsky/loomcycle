package dispatch_test

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authguard/authguardtest"
	"github.com/denn-gubsky/loomcycle/internal/conversion/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/conversion/wire"
	"github.com/denn-gubsky/loomcycle/internal/conversion/workerpb"
)

const guardSrc = "203.0.113.7"

func guardedPool(t *testing.T) (*dispatch.Dispatcher, string, *authguard.Guard, *authguardtest.Store) {
	t.Helper()
	g, c := authguardtest.New()
	d, target := pool(t, dispatch.Options{})
	d.SetGuard(g, func(netip.Addr, func(string) []string) net.IP { return net.ParseIP(guardSrc) })
	return d, target, g, c
}

func pauseGuardSrc(g *authguard.Guard, n int) {
	for range n {
		g.After(context.Background(), &authguard.Attempt{Surface: authguard.SurfaceConversion, Source: guardSrc}, false)
	}
}

// The endpoint had no limit at all. A paused address is told to retry, right
// token or wrong: a worker stops for good on Unauthenticated, and a healthy
// one must not stop for its neighbour's token.
func TestGuard_WrongTokensPauseTheAddress(t *testing.T) {
	_, target, g, c := guardedPool(t)
	pauseGuardSrc(g, authguard.FailureLimit-1)
	start := time.Now()
	_, err := attach(t, dial(t, target), "w", wire.ProtocolVersion, "wrong")
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("a wrong token: %v, want Unauthenticated", err)
	}
	if took := time.Since(start); took < authguard.MinRefusal {
		t.Errorf("refused after %v, want at least %v", took, authguard.MinRefusal)
	}
	for _, tok := range []string{"wrong", token} {
		if _, err := attach(t, dial(t, target), "w", wire.ProtocolVersion, tok); status.Code(err) != codes.Unavailable {
			t.Errorf("a paused address: %v, want Unavailable", err)
		}
	}
	if n := c.Failures(guardSrc); n != authguard.FailureLimit {
		t.Errorf("%d failures counted, want %d", n, authguard.FailureLimit)
	}
}

// A worker attached before its address was paused goes on taking jobs, and a
// wrong token on a slot from there is still refused.
func TestGuard_AnAttachedWorkerKeepsItsSlots(t *testing.T) {
	d, target, g, _ := guardedPool(t)
	attachFake(t, target, "w", wire.ProtocolVersion)
	pauseGuardSrc(g, authguard.FailureLimit)

	open := func(tok string) error {
		ctx, cancel := context.WithCancel(outgoing(t.Context(), tok, "w"))
		t.Cleanup(cancel)
		st, err := workerpb.NewWorkerServiceClient(dial(t, target)).Work(ctx)
		if err != nil {
			return err
		}
		if err := st.Send(&workerpb.WorkerFrame{Msg: &workerpb.WorkerFrame_Ready{Ready: &workerpb.Ready{WorkerId: "w"}}}); err != nil {
			t.Log(err) // the stream ended; Recv says why
		}
		if tok == token {
			return nil
		}
		_, err = st.Recv()
		return err
	}
	if err := open(token); err != nil {
		t.Fatal(err)
	}
	waitIdle(t, d, 1)
	start := time.Now()
	if err := open("wrong"); status.Code(err) != codes.Unavailable {
		t.Errorf("a wrong token: %v, want the paused address's answer", err)
	}
	if took := time.Since(start); took < authguard.MinRefusal {
		t.Errorf("refused after %v, want at least %v", took, authguard.MinRefusal)
	}
}
