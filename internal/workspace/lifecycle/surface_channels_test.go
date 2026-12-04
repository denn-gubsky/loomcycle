package lifecycle

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// RFC HM P1 follow-up: a FluidUI surface's channels go with its page by any
// path that ends it, not only Surface op=close. Left declared, a workspace
// program could publish on them once the link's surface refusal (which keys
// on a live exposure holding a tree) no longer stands.

// surfaceFixture declares the workspace's own channel "progress" beside a
// surface's three, and exposes port 8000 for the surface (with a tree when
// fluidPage) and 8001 for a plain page.
func surfaceFixture(t *testing.T, fluidPage bool) (*fixture, Owner, store.WorkspaceRow, store.WorkspaceExposure, store.WorkspaceExposure) {
	t.Helper()
	f, o := exposeStateFixture(t, ExposeLimits{IdleTimeout: 15 * time.Minute})
	ctx := context.Background()
	r, err := f.m.Get(ctx, o, "web")
	if err != nil {
		t.Fatal(err)
	}
	if r, err = f.m.SetChannels(ctx, r, *decl(append([]string{"progress"}, fluid.Channels...)...)); err != nil {
		t.Fatalf("declare: %v", err)
	}
	surface := mustExpose(t, f, o, 8000, 0)
	if fluidPage {
		tree := `{"rev":0}`
		if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", surface.ID, nil, &tree); !ok || err != nil {
			t.Fatalf("set tree = %v, %v", ok, err)
		}
	}
	plain := mustExpose(t, f, o, 8001, 0)
	for _, name := range append([]string{"progress"}, fluid.Channels...) {
		seedWS(t, f.st, "acme", wsspec.StoredName(r.ID, name))
	}
	return f, o, r, surface, plain
}

// wantDeclared checks the workspace's stored declaration names exactly want,
// and which of its channels still hold their messages.
func wantDeclared(t *testing.T, f *fixture, r store.WorkspaceRow, want ...string) {
	t.Helper()
	got, err := f.st.WorkspaceGet(context.Background(), "acme", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Channels == nil || !reflect.DeepEqual(*got.Channels, *decl(want...)) {
		t.Fatalf("declared %#v, want %v", got.Channels, want)
	}
	for _, name := range append([]string{"progress"}, fluid.Channels...) {
		_, declared := (*got.Channels)[name]
		if held := heldWS(t, f.st, "acme", wsspec.StoredName(r.ID, name)); held != declared {
			t.Errorf("channel %s holds messages = %v, declared = %v", name, held, declared)
		}
	}
}

func TestUnexpose_ASurfacesPageDropsItsChannels(t *testing.T) {
	f, o, r, _, _ := surfaceFixture(t, true)
	if ok, err := f.m.Unexpose(context.Background(), o, "web", 8000); !ok || err != nil {
		t.Fatalf("unexpose = %v, %v", ok, err)
	}
	wantDeclared(t, f, r, "progress")
}

func TestSweepExposures_AnIdleSurfaceDropsItsChannels(t *testing.T) {
	f, _, r, surface, _ := surfaceFixture(t, true)
	f.m.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	if n, err := f.m.SweepExposures(context.Background()); n != 2 || err != nil {
		t.Fatalf("sweep = %d, %v; want both pages closed", n, err)
	}
	wantClosed(t, f, surface.ID, SurfaceIdle)
	wantDeclared(t, f, r, "progress")
}

func TestUnexpose_APlainPageLeavesTheWorkspacesChannels(t *testing.T) {
	f, o, r, _, _ := surfaceFixture(t, true)
	if ok, err := f.m.Unexpose(context.Background(), o, "web", 8001); !ok || err != nil {
		t.Fatalf("unexpose = %v, %v", ok, err)
	}
	wantDeclared(t, f, r, append([]string{"progress"}, fluid.Channels...)...)
}

// A page without a tree is no surface, even on a workspace that declares
// channels named like a surface's: its close leaves them.
func TestUnexpose_APageWithoutATreeLeavesChannelsOfTheSameNames(t *testing.T) {
	f, o, r, _, _ := surfaceFixture(t, false)
	if ok, err := f.m.Unexpose(context.Background(), o, "web", 8000); !ok || err != nil {
		t.Fatalf("unexpose = %v, %v", ok, err)
	}
	wantDeclared(t, f, r, append([]string{"progress"}, fluid.Channels...)...)
}

// The lost worker's path closes the pages the same way.
func TestCloseLostPages_ASurfaceDropsItsChannels(t *testing.T) {
	f, _, r, _, _ := surfaceFixture(t, true)
	f.m.closeLostPages(context.Background(), r)
	wantDeclared(t, f, r, "progress")
}

// With the surface's channels the only ones, the declaration becomes none.
func TestUnexpose_ASurfacesOnlyChannelsLeaveNoDeclaration(t *testing.T) {
	f, o := exposeStateFixture(t, ExposeLimits{})
	ctx := context.Background()
	r, _ := f.m.Get(ctx, o, "web")
	if _, err := f.m.SetChannels(ctx, r, *decl(fluid.Channels...)); err != nil {
		t.Fatal(err)
	}
	e := mustExpose(t, f, o, 8000, 0)
	tree := `{"rev":0}`
	if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", e.ID, nil, &tree); !ok || err != nil {
		t.Fatal(err)
	}
	if _, err := f.m.Unexpose(ctx, o, "web", 8000); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.st.WorkspaceGet(ctx, "acme", r.ID); got.Channels != nil {
		t.Errorf("declared %#v, want none", got.Channels)
	}
}
