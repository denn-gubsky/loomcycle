package lifecycle

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
	"github.com/denn-gubsky/loomcycle/internal/workspace/worker"
)

// RFC IO PR4: the app address's flag on an op, and the end of a
// workspace's binding at its release or park.

// appHooksRecorder gives the address when gives holds and records each end.
type appHooksRecorder struct {
	mu         sync.Mutex
	gives      bool
	notOffered bool
	ended      []string
}

func (a *appHooksRecorder) hooks() AppHooks {
	return AppHooks{
		Gives:   func(context.Context, store.WorkspaceRow) bool { a.mu.Lock(); defer a.mu.Unlock(); return a.gives },
		Offered: func(string) bool { a.mu.Lock(); defer a.mu.Unlock(); return !a.notOffered },
		End:     func(r store.WorkspaceRow) { a.mu.Lock(); defer a.mu.Unlock(); a.ended = append(a.ended, r.ID) },
	}
}

func (a *appHooksRecorder) endedIDs() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.ended...)
}

// Only an op that starts a process in a run's workspace is asked, and only
// with the hooks set.
func TestApiOp_OnlyAProcessOfARunsWorkspaceWithTheHooks(t *testing.T) {
	run := store.WorkspaceRow{OwnerKind: store.WorkspaceOwnerRun, OwnerRunID: "run_1"}
	m := &Manager{}
	if m.apiOp(context.Background(), run, workspace.OpExec) {
		t.Fatal("an op without the hooks set was given the address")
	}
	rec := &appHooksRecorder{gives: true}
	m.SetApp(rec.hooks())
	for _, c := range []struct {
		row  store.WorkspaceRow
		op   string
		want bool
	}{
		{run, workspace.OpExec, true},
		{run, workspace.OpServerStart, true},
		{run, workspace.OpRunCell, true},
		{run, workspace.OpRead, false},
		{run, workspace.OpServerLogs, false},
		{store.WorkspaceRow{OwnerKind: store.WorkspaceOwnerPrincipal}, workspace.OpExec, false},
		{store.WorkspaceRow{OwnerKind: store.WorkspaceOwnerParked}, workspace.OpExec, false},
	} {
		if got := m.apiOp(context.Background(), c.row, c.op); got != c.want {
			t.Errorf("%s of a %q workspace: api %v, want %v", c.op, c.row.OwnerKind, got, c.want)
		}
	}
	rec.notOffered = true
	if m.apiOp(context.Background(), run, workspace.OpExec) {
		t.Error("an op on a worker the engine rule refuses was given the address")
	}
	rec.notOffered = false
	rec.gives = false
	if m.apiOp(context.Background(), run, workspace.OpExec) {
		t.Error("an op the hook refused was given the address")
	}
}

// End to end on the fixture's host worker: an exec the hook gives the
// address finds LOOMCYCLE_API_URL, one it does not finds none; releasing
// the workspace ends its binding.
func TestApi_AnOpTheHookGivesFindsTheAddressAndReleaseEndsTheBinding(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	rec := &appHooksRecorder{}
	f.m.SetApp(rec.hooks())
	o := f.run(t, "alice")
	r := f.open(t, o, "work")
	env := func() string {
		res, err := f.m.Do(context.Background(), r, dispatch.Request{Op: workspace.OpExec, Args: []byte(`{"command":"printenv ` + workspace.ApiURLEnv + ` || echo none","timeout_ms":5000}`)})
		if err != nil {
			t.Fatal(err)
		}
		var ans workspace.ExecAnswer
		_ = json.Unmarshal(res.Output, &ans)
		return strings.TrimSpace(ans.Output)
	}
	if got := env(); got != "none" {
		t.Fatalf("an exec the hook did not give found %q", got)
	}
	rec.mu.Lock()
	rec.gives = true
	rec.mu.Unlock()
	if got := env(); !strings.HasPrefix(got, "http://127.0.0.1:") {
		t.Fatalf("an exec the hook gave found %q", got)
	}
	if err := f.m.Release(context.Background(), r); err != nil {
		t.Fatal(err)
	}
	wantEndedOnly(t, rec.endedIDs(), r.ID)
}

// Parking a durable workspace ends its binding too: the next run that pins
// it binds afresh.
func TestApi_ParkingADurableWorkspaceEndsItsBinding(t *testing.T) {
	f := newFixture(t, Limits{MaxPerRun: 4}, worker.Options{})
	f.m.SetDurable(DurableLimits{Enabled: true, MaxPerUser: 8})
	rec := &appHooksRecorder{gives: true}
	f.m.SetApp(rec.hooks())
	r, err := f.m.Open(context.Background(), f.run(t, "alice"), OpenRequest{Name: "keep", Toolchains: []string{"python", "node"}, Lifetime: store.WorkspaceLifetimeDurable})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.Release(context.Background(), r); err != nil {
		t.Fatalf("park: %v", err)
	}
	wantEndedOnly(t, rec.endedIDs(), r.ID)
}

// wantEndedOnly holds that workspace id's binding was ended, after its row
// moved as well as before (removeWith and unpin end it at both), and no
// other workspace's.
func wantEndedOnly(t *testing.T, got []string, id string) {
	t.Helper()
	if len(got) != 2 {
		t.Fatalf("ended %v, want %s before and after its row moved", got, id)
	}
	for _, g := range got {
		if g != id {
			t.Fatalf("ended %v, want only %s", got, id)
		}
	}
}
