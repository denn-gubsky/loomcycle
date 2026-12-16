package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IH §6.13.8: on a durable git workspace adopting is a takeover, and the
// forge's proof runs at the open. When the forge refuses the credential the
// open fails git_access_denied, the run holds nothing to adopt from, and the
// surface stays parked and served; a later run the forge lets in adopts it.
func TestSurfaceAdopt_GitForgeRefusalLeavesParked(t *testing.T) {
	ctx := context.Background()
	forge := newRealForge(t)
	f := newGitFixture(t, forge)
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	f.m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: 15 * time.Minute, MaxLease: time.Hour})
	f.m.SetSurfacePersist(PersistLimits{Enabled: true, MaxPerUser: 4})
	o := f.run(t, "alice")
	r, err := f.m.Open(ctx, o, durableGitReq(forge, "app", forgeTokenA))
	if err != nil {
		t.Fatalf("durable git open: %v", err)
	}
	e, err := f.m.Expose(ctx, o, "app", 8790, "Review", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	tree := persistTree
	if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", e.ID, nil, &tree); err != nil || !ok {
		t.Fatalf("set tree = %v, %v", ok, err)
	}
	e.FluidTree = &tree
	if r, err = f.m.SetChannels(ctx, r, surfaceDecl(t)); err != nil {
		t.Fatalf("declare: %v", err)
	}
	if _, err := f.m.PersistSurface(ctx, o, r, e, persistAgent, "", false); err != nil {
		t.Fatalf("persist: %v", err)
	}
	f.finish(t, o.RunID, store.RunCompleted)
	if err := f.m.ReleaseRun(ctx, o.RunID); err != nil {
		t.Fatalf("release run: %v", err)
	}
	parked := func() store.WorkspaceExposure {
		t.Helper()
		got, err := f.st.WorkspaceExposureGet(ctx, "acme", e.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := parked(); !got.Live() || !got.Parked() {
		t.Fatalf("after its run = %+v; want parked", got)
	}

	o2 := f.run(t, "alice")
	if _, err := f.m.Open(ctx, o2, reopenReq("app", takeover(forge, "tok-revoked-at-the-forge"))); !errors.Is(err, ErrGitAccess) {
		t.Fatalf("reopen with a credential the forge refuses = %v; want ErrGitAccess", err)
	}
	row, err := f.st.WorkspaceGet(ctx, "acme", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.AdoptSurface(ctx, o2, row, persistAgent); !errors.Is(err, ErrNoParkedSurface) {
		t.Fatalf("adopt by the refused run = %v; want ErrNoParkedSurface (it holds no workspace)", err)
	}
	if got := parked(); !got.Live() || !got.Parked() || got.RunID != "" {
		t.Fatalf("after the forge's refusal = %+v; want still parked and served", got)
	}
	if _, _, err := f.m.OpenExposure(ctx, "acme", "alice", e.ID); err != nil {
		t.Fatalf("the parked surface after the refusal is not served: %v", err)
	}

	o3 := f.run(t, "alice")
	r3, err := f.m.Open(ctx, o3, reopenReq("app", takeover(forge, forgeTokenA)))
	if err != nil {
		t.Fatalf("reopen the forge lets in: %v", err)
	}
	if _, err := f.m.AdoptSurface(ctx, o3, r3, persistAgent); err != nil {
		t.Fatalf("adopt after a reopen the forge let in: %v", err)
	}
}
