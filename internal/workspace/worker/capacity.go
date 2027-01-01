package worker

import (
	"os"
	"path/filepath"

	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// The capacity bounds the workspaces in use. A parked durable workspace (RFC
// GW P12) runs nothing and takes no place, as the core counts it (RFC GW §8);
// what it does take is disk, so a new workspace beside parked ones must also
// fit the disk (atCapacity).

// parkedSuffix names the empty file beside a workspace's directory that says
// it is parked: <id>.parked. Beside the directory for quotaSuffix's reasons,
// and a file so the mark outlives a restart of the worker.
const parkedSuffix = ".parked"

func (w *worker) parkedFile(id string) string { return filepath.Join(w.opt.Root, id+parkedSuffix) }

// markParked records that id is parked. One that cannot be recorded goes on
// taking a place, which refuses too much rather than too little.
func (w *worker) markParked(id string) {
	if err := os.WriteFile(w.parkedFile(id), nil, 0o600); err != nil {
		w.logger().Warn("cannot record that a workspace is parked; it goes on taking a place", "workspace_id", id, "err", err)
	}
}

func (w *worker) isParked(id string) bool {
	_, err := os.Lstat(w.parkedFile(id))
	return err == nil
}

// unpark forgets that id is parked, if it was.
func (w *worker) unpark(id string) error {
	if err := os.Remove(w.parkedFile(id)); err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// usesWorkspace reports whether op works in the workspace it names, which a
// parked one is no longer once it runs. An open decides for itself (reopen);
// the others leave a parked workspace parked.
func usesWorkspace(op string) bool {
	switch op {
	case workspace.OpOpen, workspace.OpPark, workspace.OpRemove, workspace.OpStatus:
		return false
	}
	return true
}

// takePlace puts a parked workspace back in use before op works in it, or
// refuses the op when the worker has no place for it. The core opens a parked
// workspace as it pins it, which does the same; this holds for an op that
// comes before that open, and for a core of an earlier version, which sends
// none.
func (w *worker) takePlace(id, op string) answer {
	if !workspace.ValidID(id) || !usesWorkspace(op) || !w.isParked(id) {
		return answer{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.reopen(id)
}

// reopen puts a parked workspace back in use, when the worker has a place for
// it. The caller holds mu.
func (w *worker) reopen(id string) answer {
	if !w.isParked(id) {
		return answer{}
	}
	_, active, err := w.places()
	if err != nil {
		return refuse(workspace.ClassFailed, "listing the workspaces: %v", err)
	}
	if len(active) >= w.opt.Capacity {
		return w.full(len(active))
	}
	if err := w.unpark(id); err != nil {
		return refuse(workspace.ClassFailed, "reopening the parked workspace: %v", err)
	}
	return answer{}
}

// places lists the workspaces held, and those of them not parked.
func (w *worker) places() (held, active []string, err error) {
	held, err = w.held()
	if err != nil {
		return nil, nil, err
	}
	for _, id := range held {
		if !w.isParked(id) {
			active = append(active, id)
		}
	}
	return held, active, nil
}

func (w *worker) full(active int) answer {
	return refuse(workspace.ClassAtCapacity, "this worker holds %d workspaces in use, its capacity", active)
}

// atCapacity refuses a new workspace of quota bytes on a worker whose places
// are taken. Parked workspaces take none, but without a bound of their own
// they would fill the disk under the ones in use: once the worker holds its
// capacity counting them, a new one is made only while the disk has room for
// its quota and the quotas of those in use. A disk that cannot be read keeps
// the count of all. quota is 0 for a workspace on a root, which takes no disk
// of the worker's.
func (w *worker) atCapacity(quota int64) answer {
	held, active, err := w.places()
	if err != nil {
		return refuse(workspace.ClassFailed, "listing the workspaces: %v", err)
	}
	if len(active) >= w.opt.Capacity {
		return w.full(len(active))
	}
	if len(held) < w.opt.Capacity || quota == 0 {
		return answer{}
	}
	need := quota
	for _, id := range active {
		if _, ok := w.boundRoot(id); !ok {
			need += w.limitOf(id)
		}
	}
	read := freeDisk
	if w.freeDiskForTest != nil {
		read = w.freeDiskForTest
	}
	if free, ok := read(w.opt.Root); !ok || free < need {
		return refuse(workspace.ClassAtCapacity, "this worker holds %d workspaces, %d of them parked, and its disk has no room for another beside them", len(held), len(held)-len(active))
	}
	return answer{}
}
