package lifecycle

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// stateTold records what a manager told runs of their workspaces.
type stateTold struct {
	mu   sync.Mutex
	runs []string
	got  []WorkspaceStateChange
}

func (s *stateTold) watch(m *Manager) {
	m.SetWorkspaceStateNotifier(func(_ context.Context, runID string, c WorkspaceStateChange) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.runs = append(s.runs, runID)
		s.got = append(s.got, c)
	})
}

func (s *stateTold) all() ([]string, []WorkspaceStateChange) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.runs...), append([]WorkspaceStateChange(nil), s.got...)
}

// waitFor returns what was told once at least n changes were. A notice follows
// the store's compare-and-set (markedReady lists the pages first), so a row
// read as ready does not mean its run was told yet.
func (s *stateTold) waitFor(t *testing.T, n int) ([]string, []WorkspaceStateChange) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		runs, got := s.all()
		if len(got) >= n || time.Now().After(deadline) {
			return runs, got
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A workspace that shows no page is lost all the same, and its run is told:
// before workspace_lost a run heard of a lost workspace only through a
// page's surface_closed.
func TestMarkLost_TellsTheRunOfAWorkspaceWithNoPage(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4, LostAfter: time.Minute}, worker.Options{})
	var told stateTold
	told.watch(f.m)
	o := f.run(t, "alice")
	f.open(t, o, "game")
	f.h.StopWorker()
	f.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	if n, _ := f.m.MarkLost(context.Background()); n != 1 {
		t.Fatalf("marked lost %d, want 1", n)
	}
	runs, got := told.all()
	if len(got) != 1 || runs[0] != o.RunID || got[0].State != store.WorkspaceLost || got[0].Name != "game" || len(got[0].Surfaces) != 0 {
		t.Fatalf("told %v %+v; want one lost of game to %s with no pages", runs, got, o.RunID)
	}
	// A second sweep finds the row lost already: nothing is told twice.
	if n, _ := f.m.MarkLost(context.Background()); n != 0 {
		t.Fatalf("second sweep marked %d, want 0", n)
	}
	if _, got := told.all(); len(got) != 1 {
		t.Errorf("told %d times after a second sweep, want 1", len(got))
	}
}

// A workspace with a page tells its run workspace_lost naming the page, which
// closed (page_kept false) and got its own surface_closed.
func TestMarkLost_TellsTheRunOfAWorkspaceWithAClosedPage(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4, LostAfter: time.Minute}, worker.Options{})
	f.m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: time.Hour})
	var told stateTold
	told.watch(f.m)
	var closed []SurfaceClosed
	f.m.SetSurfaceNotifier(func(_ context.Context, _ string, c SurfaceClosed) { closed = append(closed, c) })
	o := f.run(t, "alice")
	f.open(t, o, "web")
	e, err := f.m.Expose(context.Background(), o, "web", 8000, "", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	f.h.StopWorker()
	f.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	if n, _ := f.m.MarkLost(context.Background()); n != 1 {
		t.Fatalf("marked lost %d, want 1", n)
	}
	_, got := told.all()
	want := []SurfaceState{{ExposureID: e.ID}}
	if len(got) != 1 || got[0].State != store.WorkspaceLost || got[0].Name != "web" || len(got[0].Surfaces) != 1 || got[0].Surfaces[0] != want[0] {
		t.Fatalf("told %+v; want one lost of web with page %s closed", got, e.ID)
	}
	if len(closed) != 1 || closed[0].Reason != SurfaceLost {
		t.Errorf("surface_closed %+v; want it as before, reason lost", closed)
	}
}

// PR #3345's case: a surface whose channels cannot be dropped stays live
// when its workspace is lost, so it gets no surface_closed; workspace_lost
// is how its run hears, with the page kept. The plain page closes.
func TestMarkedLost_AKeptSurfaceIsToldAsPageKept(t *testing.T) {
	f, _, r, surface, plain := surfaceFixture(t, true)
	m := New(f.h.D, failingChannelStore{f.st}, Limits{MaxPerRun: 4}, nil)
	m.SetExpose(ExposeLimits{Enabled: true, MaxPerWorkspace: 2, IdleTimeout: 15 * time.Minute})
	var told stateTold
	told.watch(m)
	cur, _ := f.st.WorkspaceGet(context.Background(), "acme", r.ID)
	m.markedLost(context.Background(), cur)
	_, got := told.all()
	if len(got) != 1 || got[0].State != store.WorkspaceLost {
		t.Fatalf("told %+v; want one lost", got)
	}
	pages := map[string]bool{}
	for _, s := range got[0].Surfaces {
		pages[s.ExposureID] = s.Kept
	}
	if kept, ok := pages[surface.ID]; !ok || !kept {
		t.Errorf("the surface %s told as %v (listed %v); want kept", surface.ID, kept, ok)
	}
	if kept, ok := pages[plain.ID]; !ok || kept {
		t.Errorf("the plain page %s told as %v (listed %v); want closed", plain.ID, kept, ok)
	}
}

// A lost workspace its worker comes back with is ready again, and its run is
// told once, with the pages still live; another attach tells nothing more.
func TestRestart_ReadyAgainTellsTheRunOnce(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4, LostAfter: time.Minute}, worker.Options{})
	var told stateTold
	told.watch(f.m)
	ctx := context.Background()
	o := f.run(t, "alice")
	r := f.open(t, o, "game")
	f.h.StopWorker()
	f.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	if n, _ := f.m.MarkLost(ctx); n != 1 {
		t.Fatalf("marked lost %d, want 1", n)
	}
	f.m.now = time.Now
	f.h.StartWorker()
	waitState(t, f, r.ID, store.WorkspaceReady)
	runs, got := told.waitFor(t, 2)
	if len(got) != 2 || got[1].State != store.WorkspaceReady || got[1].Name != "game" || runs[1] != o.RunID {
		t.Fatalf("told %v %+v; want lost then ready of game to %s", runs, got, o.RunID)
	}
	f.h.StopWorker()
	f.h.StartWorker()
	waitState(t, f, r.ID, store.WorkspaceReady)
	// The second attach finds the row ready: no compare-and-set from lost.
	time.Sleep(200 * time.Millisecond)
	if _, got := told.all(); len(got) != 2 {
		t.Errorf("told %d changes after a second attach, want 2", len(got))
	}
}

// A workspace no run owns (one opened over the MCP server) tells no one.
func TestTellState_AWorkspaceNoRunOwnsTellsNoOne(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	var told stateTold
	told.watch(f.m)
	f.m.tellState(context.Background(), store.WorkspaceRow{Name: "p", OwnerKind: store.WorkspaceOwnerPrincipal, OwnerRunID: "pin"}, store.WorkspaceLost, nil)
	if _, got := told.all(); len(got) != 0 {
		t.Errorf("told %+v; want nothing", got)
	}
}
