package lifecycle

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/erasure"
)

// An erasure, run through the erasure service wired as the server wires it,
// closes the user's persistent surface with reason erased (RFC IH D28), not
// owner_gone: the account step's close of the user's pages runs before the
// durable workspaces go, and carries the erasure's reason.
func TestSurfaceClose_ErasureServiceClosesErased(t *testing.T) {
	p := newPersistFixtureWith(t, true, true)
	ctx := context.Background()
	p.endRun(t, p.o)
	if e := p.row(t); !e.Parked() {
		t.Fatalf("fixture surface = %+v; want parked", e)
	}
	svc := &erasure.Service{Store: p.st, EraseDurableWorkspaces: p.m.EraseDurable, CloseUserPages: p.m.CloseErasedUserSurfaces}
	if _, err := svc.Execute(ctx, erasure.ExecuteRequest{Tenant: "acme", Subject: "alice", Confirm: "alice"}); err != nil {
		t.Fatal(err)
	}
	if e := p.row(t); e.Live() || e.ClosedReason != SurfaceErased {
		t.Fatalf("after the erasure = %+v (reason %q); want closed erased", e, e.ClosedReason)
	}
}
