package worker

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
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
