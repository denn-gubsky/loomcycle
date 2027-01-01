package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
	"github.com/denn-gubsky/loomcycle/internal/workspace/engine"
	"github.com/denn-gubsky/loomcycle/internal/workspace/workspacepb"
)

// A parked durable workspace takes no place in the worker's capacity (RFC GW
// §8), as the core counts it; its disk is bounded instead.

// capacityWorker holds ws1 alone, at capacity 1, on a disk with free bytes to
// spare.
func capacityWorker(t *testing.T, free int64) (*worker, string) {
	t.Helper()
	w, root := newTestWorker(t)
	w.opt.Capacity = 1
	w.freeDiskForTest = func(string) (int64, bool) { return free, free >= 0 }
	return w, root
}

func openQuota(t *testing.T, w *worker, id string, quota int64) answer {
	t.Helper()
	raw, err := json.Marshal(workspace.OpenArgs{DiskQuotaBytes: quota})
	if err != nil {
		t.Fatal(err)
	}
	return w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: id, Op: workspace.OpOpen, Args: raw}, nil)
}

func execIn(w *worker, id string) answer {
	raw, _ := json.Marshal(workspace.ExecArgs{Command: "true", TimeoutMS: 10000})
	return w.run(context.Background(), &workspacepb.OpStart{WorkspaceId: id, Op: workspace.OpExec, Args: raw}, nil)
}

func wantClass(t *testing.T, a answer, class, what string) {
	t.Helper()
	if a.class != class {
		t.Fatalf("%s = %q (%s), want %q", what, a.class, a.detail, class)
	}
}

func TestCapacity_AParkedWorkspaceTakesNoPlace(t *testing.T) {
	w, _ := capacityWorker(t, 1<<40)
	wantClass(t, openQuota(t, w, "ws2", 1000), workspace.ClassAtCapacity, "an open beside a workspace in use")
	mustOK(t, park(w, "ws1"), "park")
	mustOK(t, openQuota(t, w, "ws2", 1000), "an open beside a parked workspace")
	wantClass(t, openQuota(t, w, "ws3", 1000), workspace.ClassAtCapacity, "a second open")
}

// A reopened workspace takes a place again, so parking never lets a worker
// run more workspaces than its capacity: not by the core's open, nor by an op
// sent without one.
func TestCapacity_AReopenNeedsAPlace(t *testing.T) {
	w, _ := capacityWorker(t, 1<<40)
	mustOK(t, park(w, "ws1"), "park")
	mustOK(t, openQuota(t, w, "ws2", 1000), "open ws2")
	wantClass(t, openQuota(t, w, "ws1", 0), workspace.ClassAtCapacity, "a reopen on a full worker")
	wantClass(t, execIn(w, "ws1"), workspace.ClassAtCapacity, "a command in a parked workspace on a full worker")

	mustOK(t, park(w, "ws2"), "park ws2")
	mustOK(t, openQuota(t, w, "ws1", 0), "a reopen with a place free")
	wantClass(t, execIn(w, "ws2"), workspace.ClassAtCapacity, "a command in ws2 after ws1 took the place")
	mustOK(t, park(w, "ws1"), "park ws1")
	mustOK(t, execIn(w, "ws2"), "a command with a place free")
	wantClass(t, openQuota(t, w, "ws3", 1000), workspace.ClassAtCapacity, "an open after the command took the place")
}

// Parked workspaces still hold disk: past the capacity counting them, a new
// one needs room for its quota and for those in use.
func TestCapacity_ParkedWorkspacesAreBoundedByTheDisk(t *testing.T) {
	for name, c := range map[string]struct {
		free int64
		want string
	}{
		"room":                       {1000, ""},
		"no room":                    {999, workspace.ClassAtCapacity},
		"a disk that cannot be read": {-1, workspace.ClassAtCapacity},
	} {
		t.Run(name, func(t *testing.T) {
			w, _ := capacityWorker(t, c.free)
			mustOK(t, park(w, "ws1"), "park")
			wantClass(t, openQuota(t, w, "ws2", 1000), c.want, "the open")
		})
	}
	t.Run("those in use keep theirs", func(t *testing.T) {
		w, _ := capacityWorker(t, 2999)
		w.opt.Capacity = 2
		mustOK(t, openQuota(t, w, "ws2", 2000), "open ws2")
		mustOK(t, park(w, "ws1"), "park")
		wantClass(t, openQuota(t, w, "ws3", 1000), workspace.ClassAtCapacity, "an open into ws2's room")
	})
	t.Run("below the capacity the disk is not asked", func(t *testing.T) {
		w, _ := capacityWorker(t, 0)
		w.opt.Capacity = 2
		mustOK(t, openQuota(t, w, "ws2", 1000), "the open")
	})
}

// The mark outlives a restart, goes with its workspace, and one left without
// its workspace is cleaned.
func TestCapacity_TheParkedMarkFollowsItsWorkspace(t *testing.T) {
	w, root := capacityWorker(t, 1<<40)
	mustOK(t, park(w, "ws1"), "park")
	stray := filepath.Join(root, "ws9"+parkedSuffix)
	if err := os.WriteFile(stray, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	again := &worker{opt: w.opt, engine: w.engine, freeDiskForTest: w.freeDiskForTest, log: w.logger()}
	again.cleanWork()
	if _, err := os.Lstat(stray); !os.IsNotExist(err) {
		t.Errorf("a mark with no workspace after the start: %v, want it removed", err)
	}
	mustOK(t, openQuota(t, again, "ws2", 1000), "an open after the restart")

	mustOK(t, again.run(context.Background(), &workspacepb.OpStart{WorkspaceId: "ws1", Op: workspace.OpRemove}, nil), "remove")
	if again.isParked("ws1") {
		t.Error("the mark outlived its workspace")
	}
}

// A parked workspace with little in it may still grow to its quota, so a
// reopen past the capacity counting parked ones asks the disk as an open
// does: without it, parked ones could be reopened and filled one by one.
func TestCapacity_AReopenIsBoundedByTheDisk(t *testing.T) {
	for name, c := range map[string]struct {
		free int64
		want string
	}{
		"room for its quota":         {1000, ""},
		"no room":                    {999, workspace.ClassAtCapacity},
		"a disk that cannot be read": {-1, workspace.ClassAtCapacity},
	} {
		t.Run(name, func(t *testing.T) {
			w, root := capacityWorker(t, 1<<40)
			if err := w.setLimit("ws1", 1000); err != nil {
				t.Fatal(err)
			}
			// A file of 900 bytes that holds no disk: what it may still take
			// is not what its size leaves of the quota.
			sparse := filepath.Join(root, "ws1", "sparse")
			writeFile(t, sparse, 0)
			if err := os.Truncate(sparse, 900); err != nil {
				t.Fatal(err)
			}
			mustOK(t, park(w, "ws1"), "park ws1")
			mustOK(t, openQuota(t, w, "ws2", 1000), "open ws2")
			mustOK(t, park(w, "ws2"), "park ws2")
			w.freeDiskForTest = func(string) (int64, bool) { return c.free, c.free >= 0 }
			wantClass(t, openQuota(t, w, "ws1", 0), c.want, "the reopen")
			if got := w.isParked("ws1"); got != (c.want != "") {
				t.Errorf("parked after the reopen = %v", got)
			}
		})
	}
}

// hookEngine lets a test act while the engine runs a command or ends a
// session.
type hookEngine struct {
	engine.Engine
	exec   func(ctx context.Context) error
	forget func() error
}

func (e *hookEngine) Exec(ctx context.Context, req engine.ExecRequest) (engine.ExecResult, error) {
	if e.exec != nil {
		return engine.ExecResult{}, e.exec(ctx)
	}
	return e.Engine.Exec(ctx, req)
}

func (e *hookEngine) Forget(ctx context.Context, id string) error {
	if e.forget != nil {
		return e.forget()
	}
	return e.Engine.Forget(ctx, id)
}

// An op that arrives while a park is ending the session must take a place
// like any other: it never runs in a workspace about to be counted out.
func TestCapacity_AnOpArrivingDuringAParkNeedsAPlace(t *testing.T) {
	w, _ := capacityWorker(t, 1<<40)
	var opened, ran answer
	w.engine = &hookEngine{Engine: w.engine, forget: func() error {
		opened, ran = openQuota(t, w, "ws2", 1000), execIn(w, "ws1")
		return nil
	}}
	mustOK(t, park(w, "ws1"), "park")
	mustOK(t, opened, "an open during the park")
	wantClass(t, ran, workspace.ClassAtCapacity, "a command during the park")
	if !w.isParked("ws1") {
		t.Error("the workspace is not parked")
	}
}

// An op admitted before the park is ended by it, before the session is.
func TestCapacity_AParkEndsTheOpsInFlight(t *testing.T) {
	w, _ := capacityWorker(t, 1<<40)
	started, ended := make(chan struct{}), make(chan struct{})
	endedFirst := false
	w.engine = &hookEngine{Engine: w.engine, exec: func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		close(ended)
		return ctx.Err()
	}, forget: func() error {
		select {
		case <-ended:
			endedFirst = true
		default:
		}
		return nil
	}}
	got := make(chan answer, 1)
	go func() { got <- execIn(w, "ws1") }()
	<-started
	mustOK(t, park(w, "ws1"), "park")
	if !endedFirst {
		t.Fatal("the session ended with a command still in flight")
	}
	wantClass(t, <-got, workspace.ClassFailed, "the command")
	if !w.isParked("ws1") || len(w.working) != 0 {
		t.Errorf("after the park: parked %v, %d workspaces with ops", w.isParked("ws1"), len(w.working))
	}
}

// A park that could not end the session leaves the workspace counted.
func TestCapacity_AFailedParkKeepsItsPlace(t *testing.T) {
	w, _ := capacityWorker(t, 1<<40)
	w.engine = &hookEngine{Engine: w.engine, forget: func() error { return errors.New("no answer") }}
	wantClass(t, park(w, "ws1"), workspace.ClassFailed, "the park")
	wantClass(t, openQuota(t, w, "ws2", 1000), workspace.ClassAtCapacity, "an open beside it")
}

// A park that gave up waiting for an op says so: a run must not be given a
// workspace the last one still works in.
func TestCapacity_AParkThatLeavesAnOpRunningFails(t *testing.T) {
	w, _ := capacityWorker(t, 1<<40)
	started, asked, end := make(chan struct{}), make(chan struct{}), make(chan struct{})
	w.engine = &hookEngine{Engine: w.engine, exec: func(ctx context.Context) error {
		close(started)
		<-ctx.Done()
		close(asked)
		<-end // it does not end when asked
		return ctx.Err()
	}}
	got := make(chan answer, 1)
	go func() { got <- execIn(w, "ws1") }()
	<-started
	// The park's own deadline is the caller's here.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { <-asked; cancel() }()
	a := w.run(ctx, &workspacepb.OpStart{WorkspaceId: "ws1", Op: workspace.OpPark}, nil)
	wantClass(t, a, workspace.ClassFailed, "the park")
	wantClass(t, openQuota(t, w, "ws2", 1000), workspace.ClassAtCapacity, "an open beside it")
	close(end)
	<-got
	mustOK(t, park(w, "ws1"), "a park once it is quiet")
}

// The core refuses for good a worker that lists more workspaces than it
// takes, so a worker at that count makes no new one, whatever its disk holds.
func TestCapacity_TheWorkspacesHeldStayWithinWhatAHelloMayList(t *testing.T) {
	w, root := capacityWorker(t, 1<<40)
	mustOK(t, park(w, "ws1"), "park")
	for i := 1; i < workspace.MaxHeldWorkspaces-1; i++ {
		id := filepath.Join(root, fmt.Sprintf("parked%d", i))
		if err := os.Mkdir(id, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(id+parkedSuffix, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustOK(t, openQuota(t, w, "last", 1000), "the last workspace a Hello may list")
	mustOK(t, park(w, "last"), "park")
	wantClass(t, openQuota(t, w, "more", 1000), workspace.ClassAtCapacity, "one more")
	mustOK(t, openQuota(t, w, "last", 0), "a reopen, which adds none")
}

// The core allows 30 s for the release of all of an ended run's workspaces.
func TestCapacity_OneStuckParkLeavesTimeForTheRunsOthers(t *testing.T) {
	if parkDrain > 10*time.Second {
		t.Errorf("a park waits up to %v", parkDrain)
	}
}
