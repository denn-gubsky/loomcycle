package worker

import (
	"context"
	"os"
	"path/filepath"
	"time"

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

// inFlight are the ops working in one workspace, by the order they came.
type inFlight struct {
	cancels map[int]context.CancelFunc
	next    int
	// idle is closed when the last of them ends.
	idle chan struct{}
}

// takePlace admits op to workspace id until done is called: an op that works
// in a parked workspace puts it back in use first, or is refused when the
// worker has no place for it. The core opens a parked workspace as it pins
// it, which does the same; this holds for an op that comes before that open,
// and for a core of an earlier version, which sends none. cancel ends the op:
// a park calls it.
func (w *worker) takePlace(id, op string, cancel context.CancelFunc) (done func(), a answer) {
	if !workspace.ValidID(id) || !usesWorkspace(op) {
		return func() {}, answer{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if a := w.reopen(id); a.class != "" {
		return func() {}, a
	}
	f := w.working[id]
	if f == nil {
		f = &inFlight{cancels: map[int]context.CancelFunc{}, idle: make(chan struct{})}
		if w.working == nil {
			w.working = map[string]*inFlight{}
		}
		w.working[id] = f
	}
	n := f.next
	f.next++
	f.cancels[n] = cancel
	return func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		delete(f.cancels, n)
		if len(f.cancels) == 0 {
			close(f.idle)
			delete(w.working, id)
		}
	}, answer{}
}

// parkDrain bounds how long a park waits for the ops it cancelled. The core
// gives all of an ended run's workspaces 30 s together, so one that will not
// drain must leave time for the others.
const parkDrain = 10 * time.Second

// parkOp ends what runs in a durable workspace no run holds (RFC GW P12 plan
// §3.3) and keeps its directory. The mark comes first, so an op that arrives
// during the park must take a place; the ops admitted before it are ended,
// so none goes on in a workspace that is not counted.
func (w *worker) parkOp(ctx context.Context, id string) answer {
	w.mu.Lock()
	w.markParked(id)
	f := w.working[id]
	if f != nil {
		for _, cancel := range f.cancels {
			cancel()
		}
	}
	w.mu.Unlock()
	drained := true
	if f != nil {
		t := time.NewTimer(parkDrain)
		defer t.Stop()
		select {
		case <-f.idle:
		case <-t.C:
			drained = false
		case <-ctx.Done():
			drained = false
		}
	}
	// The update address its servers posted to goes with them
	// (servers.Drop).
	w.kernels.Drop(id)
	w.servers.Drop(id)
	err := w.engine.Forget(ctx, id)
	if err != nil || !drained {
		// Something of it may still run: it goes on taking a place.
		if uerr := w.unpark(id); uerr != nil {
			w.logger().Warn("cannot take back a workspace's parked mark", "workspace_id", id, "err", uerr)
		}
	}
	if err != nil {
		return refuse(workspace.ClassFailed, "ending the workspace's session: %v", err)
	}
	if !drained {
		return refuse(workspace.ClassFailed, "an op of the workspace is still running; try again")
	}
	return answer{}
}

// reopen puts a parked workspace back in use, when the worker has a place for
// it and the disk has room for its quota. The whole quota, not what its count
// leaves of it: the count is of file sizes, and a sparse or a hard-linked
// file's says nothing of the disk it may still take. The caller holds mu.
func (w *worker) reopen(id string) answer {
	if !w.isParked(id) {
		return answer{}
	}
	held, active, err := w.places()
	if err != nil {
		return refuse(workspace.ClassFailed, "listing the workspaces: %v", err)
	}
	if len(active) >= w.opt.Capacity {
		return w.full(len(active))
	}
	// It is one of those held: within the capacity counting them all, the
	// disk is asked nothing, as for an open.
	if len(held) > w.opt.Capacity && !w.diskHolds(w.limitOf(id), active) {
		return refuse(workspace.ClassAtCapacity, "this worker holds %d workspaces, %d of them parked, and its disk has no room for this one's quota beside them", len(held), len(held)-len(active))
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
	if len(held) >= workspace.MaxHeldWorkspaces {
		return refuse(workspace.ClassAtCapacity, "this worker holds %d workspaces, %d of them parked, the most it can list to the runtime; discard parked ones", len(held), len(held)-len(active))
	}
	if len(held) < w.opt.Capacity || quota == 0 {
		return answer{}
	}
	if !w.diskHolds(quota, active) {
		return refuse(workspace.ClassAtCapacity, "this worker holds %d workspaces, %d of them parked, and its disk has no room for another beside them", len(held), len(held)-len(active))
	}
	return answer{}
}

// diskHolds reports whether the free disk holds need bytes and the quotas of
// the workspaces in use. A disk that cannot be read holds nothing.
func (w *worker) diskHolds(need int64, active []string) bool {
	for _, id := range active {
		if _, ok := w.boundRoot(id); !ok {
			need += w.limitOf(id)
		}
	}
	read := freeDisk
	if w.freeDiskForTest != nil {
		read = w.freeDiskForTest
	}
	free, ok := read(w.opt.Root)
	return ok && free >= need
}
