package lifecycle

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// A user's erasure removes their durable workspaces, pinned or parked, rows
// and directories, and nothing of another user's or an ephemeral one
// (RFC GW P12 ruling Q2).
func TestEraseDurable_RemovesOnlyTheUsersDurableWorkspaces(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4, LostAfter: time.Minute}, worker.Options{})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	ctx := context.Background()
	alice, bob := f.run(t, "alice"), f.run(t, "bob")
	open := func(o Owner, name, lifetime string) store.WorkspaceRow {
		t.Helper()
		r, err := f.m.Open(ctx, o, OpenRequest{Name: name, Toolchains: []string{"python", "node"}, Lifetime: lifetime})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	pinned := open(alice, "one", store.WorkspaceLifetimeDurable)
	parked := open(alice, "two", store.WorkspaceLifetimeDurable)
	if err := f.m.Release(ctx, parked); err != nil {
		t.Fatal(err)
	}
	eph := open(alice, "tmp", "")
	bobs := open(bob, "one", store.WorkspaceLifetimeDurable)

	n, err := f.m.EraseDurable(ctx, "acme", "alice")
	if err != nil || n != 2 {
		t.Fatalf("erased %d, %v; want 2", n, err)
	}
	for _, r := range []store.WorkspaceRow{pinned, parked} {
		if _, err := f.st.WorkspaceGet(ctx, "acme", r.ID); err == nil {
			t.Errorf("%s's row survived", r.Name)
		}
		if _, err := os.Stat(f.h.Dir(r.ID)); !os.IsNotExist(err) {
			t.Errorf("%s's directory survived: %v", r.Name, err)
		}
	}
	for _, r := range []store.WorkspaceRow{eph, bobs} {
		if _, err := f.st.WorkspaceGet(ctx, "acme", r.ID); err != nil {
			t.Errorf("%s (%s) was removed: %v", r.Name, r.UserID, err)
		}
	}
}

// RFC JO 10-F1: the erasure counts what is gone, not what it asked for. A
// workspace whose files the worker could not remove is an error, one whose
// worker is away is neither counted nor an error, and both keep their rows.
func TestEraseDurable_CountsOnlyWhatIsGone(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root removes from a read-only folder")
	}
	f := newFixture(t, Limits{MaxPerRun: 4, LostAfter: time.Minute}, worker.Options{})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	ctx := context.Background()
	alice := f.run(t, "alice")
	r, err := f.m.Open(ctx, alice, OpenRequest{Name: "one", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
	if err != nil {
		t.Fatal(err)
	}
	// The worker's own folder read-only: the workspace's cannot be unlinked.
	if err := os.Chmod(f.h.Root, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(f.h.Root, 0o700) })
	if n, err := f.m.EraseDurable(ctx, "acme", "alice"); n != 0 || err == nil {
		t.Errorf("erasure the worker failed = %d, %v; want 0 and an error", n, err)
	}
	if got, err := f.st.WorkspaceGet(ctx, "acme", r.ID); err != nil || got.State != store.WorkspaceReleasing {
		t.Errorf("row = %+v, %v; want it releasing", got, err)
	}
	f.h.StopWorker()
	if n, err := f.m.EraseDurable(ctx, "acme", "alice"); n != 0 || err != nil {
		t.Errorf("erasure with the worker away = %d, %v; want 0, nil", n, err)
	}
	if err := os.Chmod(f.h.Root, 0o700); err != nil {
		t.Fatal(err)
	}
	f.h.StartWorker()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := f.st.WorkspaceGet(ctx, "acme", r.ID); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the worker's next attach did not finish the removal")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
