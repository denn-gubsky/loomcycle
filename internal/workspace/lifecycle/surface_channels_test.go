package lifecycle

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fluid"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspacelink"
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

// failingChannelStore fails every declaration write, as a store fault would.
type failingChannelStore struct{ store.Store }

func (failingChannelStore) WorkspaceSetChannels(context.Context, string, string, *store.WorkspaceChannels, *store.WorkspaceChannels) (bool, error) {
	return false, errors.New("store down")
}

// A surface whose channels cannot be dropped is not closed: its page stays
// live, so the link's refusal of programs on those channels still stands.
// Unexpose says so; the idle sweep leaves it for its next pass.
func TestUnexpose_AFailedChannelDropLeavesTheSurfaceLive(t *testing.T) {
	f, o, r, surface, _ := surfaceFixture(t, true)
	m := New(f.h.D, failingChannelStore{f.st}, Limits{MaxPerRun: 4}, nil)
	m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: 15 * time.Minute})
	ctx := context.Background()
	if ok, err := m.Unexpose(ctx, o, "web", 8000); err == nil || ok {
		t.Errorf("unexpose = %v, %v; want the drop's error", ok, err)
	}
	m.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	if _, err := m.SweepExposures(ctx); err != nil {
		t.Fatal(err)
	}
	if got, err := f.st.WorkspaceExposureGet(ctx, "acme", surface.ID); err != nil || !got.Live() {
		t.Errorf("the surface = %+v, %v; want it live", got, err)
	}
	wantDeclared(t, f, r, append([]string{"progress"}, fluid.Channels...)...)
}

// A close acting on a copy of a surface read before that surface closed and
// another opened leaves the newer surface's channels declared.
func TestCloseExposure_AStaleSurfaceLeavesTheNewerSurfacesChannels(t *testing.T) {
	f, o, r, first, _ := surfaceFixture(t, true)
	ctx := context.Background()
	stale, err := f.st.WorkspaceExposureGet(ctx, "acme", first.ID)
	if err != nil || stale.FluidTree == nil {
		t.Fatalf("read the surface = %+v, %v", stale, err)
	}
	if _, err := f.m.Unexpose(ctx, o, "web", 8000); err != nil {
		t.Fatal(err)
	}
	// The run opens a second surface: its page, its tree, then its channels.
	second := mustExpose(t, f, o, 8000, 0)
	tree := `{"rev":0}`
	if ok, err := f.st.WorkspaceExposureSetTree(ctx, "acme", second.ID, nil, &tree); !ok || err != nil {
		t.Fatal(err)
	}
	cur, _ := f.m.Get(ctx, o, "web")
	if _, err := f.m.SetChannels(ctx, cur, *decl(append([]string{"progress"}, fluid.Channels...)...)); err != nil {
		t.Fatal(err)
	}
	if ok, err := f.m.closeExposure(ctx, "acme", stale, SurfaceIdle, time.Now()); ok || err != nil {
		t.Errorf("closing the stale copy = %v, %v; want nothing closed", ok, err)
	}
	got, _ := f.st.WorkspaceGet(ctx, "acme", r.ID)
	if got.Channels == nil || !reflect.DeepEqual(*got.Channels, *decl(append([]string{"progress"}, fluid.Channels...)...)) {
		t.Errorf("declared %#v; the live surface's channels must stay", got.Channels)
	}
}

// A lost worker's surface whose channels cannot be dropped is not closed: a
// lost workspace keeps its declaration and may be ready again, so the page
// stays live and the link's refusal on its channels with it. The plain page
// closes, and the run is still told the workspace is lost.
func TestMarkedLost_AFailedChannelDropLeavesTheSurfaceLive(t *testing.T) {
	f, _, r, surface, _ := surfaceFixture(t, true)
	m := New(f.h.D, failingChannelStore{f.st}, Limits{MaxPerRun: 4}, nil)
	m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: 15 * time.Minute})
	var closed []SurfaceClosed
	m.SetSurfaceNotifier(func(_ context.Context, _ string, c SurfaceClosed) { closed = append(closed, c) })
	told := 0
	m.SetLostNotifier(func(context.Context, store.WorkspaceRow) error { told++; return nil })
	cur, _ := f.st.WorkspaceGet(context.Background(), "acme", r.ID)
	m.markedLost(context.Background(), cur)
	got, err := f.st.WorkspaceExposureGet(context.Background(), "acme", surface.ID)
	if err != nil || !got.Live() {
		t.Errorf("the surface = %+v, %v; want it live", got, err)
	}
	if told != 1 || len(closed) != 1 || closed[0].ExposureID == surface.ID {
		t.Errorf("told lost %d times and of closed pages %+v; want 1 and the plain page only", told, closed)
	}
	wantDeclared(t, f, r, append([]string{"progress"}, fluid.Channels...)...)
}

// An idle surface whose channels cannot be dropped reads as it is, live,
// not as a server error: it stays open until a later close manages it.
func TestExposureState_AnIdleSurfaceWhoseChannelsCannotDropReadsLive(t *testing.T) {
	f, _, _, surface, _ := surfaceFixture(t, true)
	m := New(f.h.D, failingChannelStore{f.st}, Limits{MaxPerRun: 4}, nil)
	m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: 15 * time.Minute})
	m.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	got, err := m.ExposureState(context.Background(), "acme", "alice", surface.ID)
	if err != nil || !got.Live() || got.ID != surface.ID {
		t.Errorf("state = %+v, %v; want the live row", got, err)
	}
}

// A lost worker's surface drops its channels, and its run is still told the
// workspace is lost.
func TestMarkedLost_ASurfaceDropsItsChannelsAndTheRunIsTold(t *testing.T) {
	f, _, r, _, _ := surfaceFixture(t, true)
	told := 0
	f.m.SetLostNotifier(func(ctx context.Context, got store.WorkspaceRow) error {
		if got.ID == r.ID {
			told++
		}
		return nil
	})
	cur, _ := f.st.WorkspaceGet(context.Background(), "acme", r.ID)
	f.m.markedLost(context.Background(), cur)
	if told != 1 {
		t.Errorf("the run was told lost %d times, want 1", told)
	}
	wantDeclared(t, f, r, "progress")
}

// A lost worker's surface whose channels cannot be dropped keeps the link's
// refusal standing through the worker's return: once the workspace reads
// ready again, a program in it still may not publish on events, input or
// state while they stay declared.
func TestMarkedLost_AFailedChannelDropKeepsProgramsOffTheChannelsOnceReadyAgain(t *testing.T) {
	f, _, r, _, _ := surfaceFixture(t, true)
	m := New(f.h.D, failingChannelStore{f.st}, Limits{MaxPerRun: 4}, nil)
	m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: 15 * time.Minute})
	ctx := context.Background()
	if ok, err := f.st.WorkspaceSetState(ctx, "acme", r.ID, store.WorkspaceReady, store.WorkspaceLost); !ok || err != nil {
		t.Fatalf("mark lost = %v, %v", ok, err)
	}
	cur, _ := f.st.WorkspaceGet(ctx, "acme", r.ID)
	m.markedLost(ctx, cur)
	// The worker comes back with the directory while its run lives
	// (dispatch's recoverLost).
	if ok, err := f.st.WorkspaceSetState(ctx, "acme", r.ID, store.WorkspaceLost, store.WorkspaceReady); !ok || err != nil {
		t.Fatalf("ready again = %v, %v", ok, err)
	}
	ready, err := f.st.WorkspaceGet(ctx, "acme", r.ID)
	if err != nil {
		t.Fatal(err)
	}
	check := workspacelink.SurfaceCheck(f.st)
	for _, name := range fluid.Channels {
		if ready.Channels == nil {
			break
		}
		if _, declared := (*ready.Channels)[name]; !declared {
			continue
		}
		if err := check(ctx, ready, name, []byte(`{}`)); !errors.Is(err, workspacelink.ErrSurfaceOwned) {
			t.Errorf("a program's publish on declared %s = %v; want ErrSurfaceOwned", name, err)
		}
	}
	// Once the store takes the drop, the idle sweep closes the surface and
	// its channels go with it.
	f.m.now = func() time.Time { return time.Now().Add(20 * time.Minute) }
	if n, err := f.m.SweepExposures(ctx); n != 1 || err != nil {
		t.Fatalf("sweep = %d, %v; want the surface closed", n, err)
	}
	wantDeclared(t, f, r, "progress")
}
