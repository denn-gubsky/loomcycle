package lifecycle

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// A parked durable workspace takes no place on its worker, in the core's
// count and in the worker's own; reopening it takes one again, so a full
// worker refuses the reopen and the workspace stays parked with its files.
func TestDurable_AParkedWorkspaceLeavesItsPlaceAndAReopenTakesOne(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t, Limits{MaxPerRun: 4, DiskQuotaBytes: 1 << 20}, worker.Options{Capacity: 1})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	durable := OpenRequest{Name: "keep", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable}

	kept, err := f.m.Open(ctx, f.run(t, "alice"), durable)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(f.h.Dir(kept.ID), "keep.txt")
	if err := os.WriteFile(file, []byte("kept"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.m.Release(ctx, kept); err != nil {
		t.Fatal(err)
	}

	other := f.open(t, f.run(t, "bob"), "work")

	again := f.run(t, "alice")
	if _, err := f.m.Open(ctx, again, durable); dispatch.ClassOf(err) != workspace.ClassAtCapacity {
		t.Fatalf("a reopen on a full worker = %v, want at_capacity", err)
	}
	row, err := f.st.WorkspaceGet(ctx, "acme", kept.ID)
	if err != nil || row.OwnerKind != store.WorkspaceOwnerParked || row.State != store.WorkspaceReady {
		t.Fatalf("after the refused reopen: %+v, %v; want parked and ready", row, err)
	}

	if err := f.m.Release(ctx, other); err != nil {
		t.Fatal(err)
	}
	row, err = f.m.Open(ctx, again, durable)
	if err != nil || row.ID != kept.ID {
		t.Fatalf("a reopen with a place free = %+v, %v", row, err)
	}
	if b, err := os.ReadFile(file); err != nil || string(b) != "kept" {
		t.Errorf("the file after the reopen = %q, %v", b, err)
	}
	// In use again, it holds the place.
	if _, err := f.m.Open(ctx, f.run(t, "bob"), OpenRequest{Name: "work2", Toolchains: []string{"python", "node"}}); dispatch.ClassOf(err) != workspace.ClassAtCapacity {
		t.Errorf("an open beside the reopened workspace = %v, want at_capacity", err)
	}
}

// A reopen whose caller goes away once the worker has the open may have put
// the workspace back in use there. It is parked on the worker again, so the
// core and the worker agree that it takes no place.
func TestDurable_AReopenThatFailsLateIsParkedOnItsWorkerAgain(t *testing.T) {
	var (
		root  = t.TempDir()
		mark  atomic.Value // the parked mark's path
		leave atomic.Value // ends the reopen's caller
		gone  atomic.Bool
	)
	inUse := func() bool { return !onDisk(mark.Load().(string)) }
	f := newFixture(t, Limits{MaxPerRun: 4, DiskQuotaBytes: 1 << 20}, worker.Options{Capacity: 1, Root: root, Observe: func(op string, _ []byte) {
		cancel, armed := leave.Load().(context.CancelFunc)
		switch {
		case !armed:
		case op == workspace.OpOpen:
			gone.Store(true)
			cancel()
		case op == workspace.OpPark && gone.Load():
			// The open is done first, as it is on a worker that was slow
			// to answer rather than slow to start.
			for end := time.Now().Add(10 * time.Second); !inUse() && time.Now().Before(end); {
				time.Sleep(time.Millisecond)
			}
		}
	}})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	durable := OpenRequest{Name: "keep", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable}
	kept, err := f.m.Open(context.Background(), f.run(t, "alice"), durable)
	if err != nil {
		t.Fatal(err)
	}
	mark.Store(filepath.Join(root, kept.ID+".parked"))
	if err := f.m.Release(context.Background(), kept); err != nil {
		t.Fatal(err)
	}
	if inUse() {
		t.Fatal("the worker did not mark the workspace parked")
	}

	o := f.run(t, "alice")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	leave.Store(cancel)
	if _, err := f.m.Open(ctx, o, durable); err == nil {
		t.Fatal("the reopen succeeded with its caller gone")
	}
	row, err := f.st.WorkspaceGet(context.Background(), "acme", kept.ID)
	if err != nil || row.OwnerKind != store.WorkspaceOwnerParked {
		t.Fatalf("after the failed reopen: %+v, %v; want parked", row, err)
	}
	if inUse() {
		t.Error("the worker still counts a workspace the core has parked")
	}
}
