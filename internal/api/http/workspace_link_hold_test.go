package http

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/dispatch"
)

// RFC HL B16: the hold.

// fakeLinkApps answers the hold's question as told and counts the asks.
type fakeLinkApps struct {
	running bool
	err     error
	asks    atomic.Int32
}

func (f *fakeLinkApps) RunLinkedAppRunning(context.Context, string) (bool, error) {
	f.asks.Add(1)
	return f.running, f.err
}

func holdServer(t *testing.T, link config.WorkspaceLinkConfig, apps workspaceLinkApps) *Server {
	t.Helper()
	st, err := teststore.Open(t, filepath.Join(t.TempDir(), "hold.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	cfg := makeBaseConfig()
	cfg.Workspace.Link = link
	srv := New(cfg, &stubResolver{}, []tools.Tool{}, concurrency.New(2, 2, time.Second), st)
	if apps != nil {
		srv.SetWorkspaceLinkApps(apps)
	}
	return srv
}

func holdSeconds(n int) *int { return &n }

var linkOn = config.WorkspaceLinkConfig{Enabled: true, MaxHoldS: holdSeconds(3600)}

// A yes holds the run one step from now, and never past the park's start
// plus max_hold_s; each ask is one question to the worker.
func TestWorkspaceHold_HoldsOneStepCappedAtTheParksStartPlusMaxHold(t *testing.T) {
	apps := &fakeLinkApps{running: true}
	hold := holdServer(t, linkOn, apps).workspaceHoldFor("run1", false)
	if hold == nil {
		t.Fatal("no hold with the link on and a running application")
	}
	before := time.Now()
	end := hold(context.Background(), before)
	if end.Before(before.Add(linkHoldStep)) || end.After(time.Now().Add(linkHoldStep)) {
		t.Errorf("a fresh park is held to %v, want now + %v", end, linkHoldStep)
	}
	since := time.Now().Add(-(time.Hour - time.Minute)) // a minute of the bound left
	if end := hold(context.Background(), since); !end.Equal(since.Add(time.Hour)) {
		t.Errorf("near the bound held to %v, want the park's start + max_hold_s (%v)", end, since.Add(time.Hour))
	}
	if n := apps.asks.Load(); n != 2 {
		t.Errorf("the worker was asked %d times for 2 deadlines, want 2", n)
	}
	if end := hold(context.Background(), time.Now().Add(-time.Hour-time.Second)); !end.IsZero() {
		t.Errorf("past the bound held to %v, want no hold", end)
	}
	if n := apps.asks.Load(); n != 2 {
		t.Errorf("past the bound the worker was asked (%d asks), want no call", n)
	}
}

// No running application, or no answer, holds nothing.
func TestWorkspaceHold_NoRunningAppOrAnErrorHoldsNothing(t *testing.T) {
	for name, apps := range map[string]*fakeLinkApps{
		"no running server": {},
		"worker error":      {running: true, err: errors.New("worker gone")},
	} {
		t.Run(name, func(t *testing.T) {
			hold := holdServer(t, linkOn, apps).workspaceHoldFor("run1", false)
			if end := hold(context.Background(), time.Now()); !end.IsZero() {
				t.Errorf("held to %v, want no hold", end)
			}
		})
	}
}

// The hold is off with the link off, with max_hold_s 0, without the
// workspace bookkeeping, for a stateful run and for a sub-run.
func TestWorkspaceHold_OffWhenTheLinkOrTheHoldIsOffAndForStatefulAndSubRuns(t *testing.T) {
	running := &fakeLinkApps{running: true}
	cases := map[string]struct {
		link     config.WorkspaceLinkConfig
		apps     workspaceLinkApps
		stateful bool
	}{
		"link off":         {link: config.WorkspaceLinkConfig{MaxHoldS: holdSeconds(3600)}, apps: running},
		"max_hold_s 0":     {link: config.WorkspaceLinkConfig{Enabled: true, MaxHoldS: holdSeconds(0)}, apps: running},
		"no bookkeeping":   {link: linkOn},
		"a stateful run":   {link: linkOn, apps: running, stateful: true},
		"default max hold": {link: config.WorkspaceLinkConfig{Enabled: true}, apps: running}, // the one that holds
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			got := holdServer(t, c.link, c.apps).workspaceHoldFor("run1", c.stateful) != nil
			if want := name == "default max hold"; got != want {
				t.Errorf("hold set = %v, want %v", got, want)
			}
		})
	}
	srv := holdServer(t, linkOn, running)
	if srv.resumedIdleExtend(store.Run{ID: "child", ParentRunID: "root"}, false) != nil {
		t.Error("a resumed sub-run got an idle extender")
	}
	if srv.resumedIdleExtend(store.Run{ID: "root"}, false) == nil {
		t.Error("a resumed top-level run got no hold")
	}
}

// With an HI lease and the hold both set, the later answer wins, and a
// zero from one does not cancel the other.
func TestWorkspaceHold_ComposedWithALeaseTheLaterWins(t *testing.T) {
	at := func(t time.Time) func(context.Context, time.Time) time.Time {
		return func(context.Context, time.Time) time.Time { return t }
	}
	now := time.Now()
	early, late := now.Add(time.Minute), now.Add(time.Hour)
	for name, c := range map[string]struct {
		lease, hold time.Time
		want        time.Time
	}{
		"lease later": {lease: late, hold: early, want: late},
		"hold later":  {lease: early, hold: late, want: late},
		"no lease":    {hold: early, want: early},
		"no hold":     {lease: early, want: early},
		"neither":     {},
	} {
		if got := laterIdleExtend(at(c.lease), at(c.hold))(context.Background(), now); !got.Equal(c.want) {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
	if laterIdleExtend(nil, nil) != nil {
		t.Error("no extender composed into one")
	}
	since := now.Add(-time.Minute)
	var told time.Time
	only := laterIdleExtend(nil, func(_ context.Context, s time.Time) time.Time { told = s; return late })
	if got := only(context.Background(), since); !got.Equal(late) || !told.Equal(since) {
		t.Errorf("a single extender = %v told %v, want %v told the park's start %v", got, told, late, since)
	}
}

// The end-to-end hold: an interactive run whose workspace declares a waking
// app channel and runs a server is still parked past its idle timeout, and
// ends at its park's start plus max_hold_s. Without the hold it ends at its
// idle timeout, as the same run does with no server running.
func TestWorkspaceHold_ARunningLinkedAppHoldsTheParkedRunUntilMaxHold(t *testing.T) {
	for _, withServer := range []bool{true, false} {
		name := map[bool]string{true: "server running", false: "no server"}[withServer]
		t.Run(name, func(t *testing.T) {
			agents := map[string]config.AgentDef{"builder": {Model: "stub-model", SystemPrompt: "b", Tools: []string{"Workspace"}, Workspace: wsAll}}
			f := newWSRunFixture(t, agents, &scriptedProvider{scripts: [][]providers.Event{
				wsCall("t1", `{"op":"open","name":"job"}`), wsDone}})
			// The declaration and the server are set up while the run is parked:
			// the idle timeout leaves them room under -race.
			const idle = 500 * time.Millisecond
			const maxHold = 2 * time.Second
			wait := 2 * idle // past the idle timeout, well before max_hold_s
			if !withServer {
				wait = 10 * time.Second // the run must end by itself
			}
			f.srv.cfg().Env.InteractiveIdleTimeout = idle
			f.srv.cfg().Workspace.Link = config.WorkspaceLinkConfig{Enabled: true, MaxHoldS: holdSeconds(int(maxHold / time.Second))}
			f.srv.SetWorkspaceLinkApps(f.mgr)

			in := f.input("builder")
			in.Interactive = true
			cb := f.callbacks()
			runIDs := make(chan string, 1)
			cb.OnRegistered = func(_, runID, _, _ string) { runIDs <- runID }
			done := make(chan error, 1)
			started := time.Now()
			go func() { done <- f.srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), in, cb) }()
			runID := <-runIDs
			waitUntil(t, "the open result", func() bool { return len(f.results()) >= 1 })
			ctx := authz.WithMode(context.Background(), authz.ModeCompat)
			rows, err := f.st.WorkspaceListByOwnerRun(ctx, "acme", runID)
			if err != nil || len(rows) != 1 {
				t.Fatalf("the run's workspaces = %v, %v", rows, err)
			}
			// The Workspace tool's channels arrive in PR 3: seed the declaration.
			decl := store.WorkspaceChannels{
				"done":     {From: store.WorkspaceChannelFromApp, Wake: true},
				"progress": {From: store.WorkspaceChannelFromApp},
			}
			if ok, err := f.st.WorkspaceSetChannels(ctx, "acme", rows[0].ID, nil, &decl); err != nil || !ok {
				t.Fatalf("declare = %v, %v", ok, err)
			}
			if withServer {
				args, _ := json.Marshal(workspace.ServerStartArgs{Command: "sleep 60"})
				if _, err := f.mgr.Do(ctx, rows[0], dispatch.Request{Op: workspace.OpServerStart, Args: args}); err != nil {
					t.Fatal(err)
				}
			}

			select {
			case err := <-done:
				if withServer {
					t.Fatalf("the run ended %v after it started, before max_hold_s, while its application ran: %v", time.Since(started), err)
				}
			case <-time.After(wait):
				if !withServer {
					t.Fatal("the run with no server running was held past its idle timeout")
				}
				if run, _ := f.st.GetRun(ctx, runID); run.Status != store.RunRunning {
					t.Errorf("the held run is %q, want still running (parked)", run.Status)
				}
				select {
				case err := <-done:
					if err != nil {
						t.Fatal(err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the held run did not end at max_hold_s")
				}
				if took := time.Since(started); took < maxHold {
					t.Errorf("the held run ended %v after it started, before max_hold_s %v", took, maxHold)
				}
			}
			run := waitRunStatus(t, f.st, runID, store.RunCompleted)
			if run.StopReason != loop.StopReasonIdleTimeout {
				t.Errorf("stop reason = %q, want %q", run.StopReason, loop.StopReasonIdleTimeout)
			}
		})
	}
}
