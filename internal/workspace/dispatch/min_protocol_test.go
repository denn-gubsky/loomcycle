package dispatch_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// An op that names a MinProtocol is refused on an older worker before
// anything is sent (RFC ID part A: a commit whose committer an older worker
// would drop), and runs on a worker of that protocol.
func TestDo_AnOpIsRefusedOnAWorkerOlderThanItsMinProtocol(t *testing.T) {
	d, target := core(t, newMemStore(), dispatch.Options{StreamWait: 200 * time.Millisecond})
	old := dialFake(t, target, tokAcme)
	old.attachV("old", workspace.CommitterProtocolVersion-1)
	old.heartbeat(time.Second)
	waitAttached(t, d, acmeID("old"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := d.Do(ctx, acmeID("old"), dispatch.Request{TenantID: "acme", WorkspaceID: "ws1", Op: workspace.OpGitLocal,
		MinProtocol: workspace.CommitterProtocolVersion})
	if dispatch.ClassOf(err) != workspace.ClassProtocolTooOld || !strings.Contains(err.Error(), "protocol") {
		t.Fatalf("an op past the worker's protocol: %v, want %s", err, workspace.ClassProtocolTooOld)
	}

	_, _ = realWorker(t, target, tokAcme, "w1", worker.Options{IdleStreams: 1})
	waitAttached(t, d, acmeID("w1"))
	if err := d.Open(ctx, "acme", "", acmeID("w1"), "ws1"); err != nil {
		t.Fatal(err)
	}
	// An op the worker lacks: its answer shows the op reached the worker.
	if _, err := d.Do(ctx, acmeID("w1"), dispatch.Request{TenantID: "acme", WorkspaceID: "ws1", Op: "launch",
		MinProtocol: workspace.CommitterProtocolVersion}); dispatch.ClassOf(err) != workspace.ClassUnsupportedOp {
		t.Fatalf("an op on a worker of its protocol: %v, want the worker's own unsupported_op", err)
	}
}
