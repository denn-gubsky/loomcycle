package lifecycle

import (
	"context"
	"os"
	"path/filepath"
	"testing"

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
