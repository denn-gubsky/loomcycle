package worker

import (
	"context"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/fsops"
	"github.com/denn-gubsky/loomcycle/internal/safego"
)

// While a command, a cell or a server runs in a workspace, its files are
// measured again and again, and those are stopped once they pass the quota. Nothing stops a write at the quota itself: between two
// measurements a command can pass it, by as much as it writes in that time.
// It bounds how far an ordinary command goes, where a measurement after it
// alone let it fill the disk every workspace of the worker shares. It is no
// bound against an agent that means to fill it: see docs/WORKSPACES.md, "The
// disk quota", for what the count does not see.

const (
	// diskPollEvery is the least time between two measurements. A command
	// that ends sooner is measured once, after it, as it always was.
	diskPollEvery = time.Second
	// diskPollRest is how many times as long as a measurement took the next
	// one waits, up to diskPollMaxRest: walking a tree takes a tenth of the
	// time, or up to half of it in one so large that the walk is slow.
	diskPollRest    = 9
	diskPollMaxRest = 10 * time.Second
)

// diskRest is how long to wait after a measurement that took took.
func diskRest(took time.Duration) time.Duration {
	return min(max(diskPollEvery, diskPollRest*took), diskPollMaxRest)
}

// diskWatches are the workspaces measured while something runs in them, one
// watch each however much runs there.
type diskWatches struct {
	mu sync.Mutex
	by map[string]*diskWatch
}

type diskWatch struct {
	// stops end what runs in the workspace, by the order it joined.
	stops  map[int]func()
	next   int
	cancel context.CancelFunc
	// ending is held while endForDisk stops what runs.
	ending sync.Mutex
}

// watchDisk has workspace id, whose real directory is real, measured until
// the returned leave is called, and calls stop when its files pass its quota.
// stop may be called more than once, and after leave. The watch is nil for a
// workspace with no quota.
func (w *worker) watchDisk(ctx context.Context, id, real string, stop func()) (dw *diskWatch, leave func()) {
	if _, ok := w.boundRoot(id); ok {
		// A root has no quota (limitOf).
		return nil, func() {}
	}
	d := &w.disk
	d.mu.Lock()
	defer d.mu.Unlock()
	dw = d.by[id]
	if dw == nil {
		// The watch outlives the op that began it: a server does.
		wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		dw = &diskWatch{stops: map[int]func(){}, cancel: cancel}
		if d.by == nil {
			d.by = map[string]*diskWatch{}
		}
		d.by[id] = dw
		safego.Go(wctx, "workspace.worker.disk-watch", func() { w.runDiskWatch(wctx, id, real, dw) })
	}
	n := dw.next
	dw.next++
	dw.stops[n] = stop
	return dw, func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		delete(dw.stops, n)
		if len(dw.stops) == 0 {
			dw.cancel()
			if d.by[id] == dw {
				delete(d.by, id)
			}
		}
	}
}

func (w *worker) runDiskWatch(ctx context.Context, id, real string, dw *diskWatch) {
	wait := diskPollEvery
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		start := time.Now()
		// Twice: a file renamed under the walk can be counted at both its
		// names, and nothing is stopped for that.
		if w.pastQuota(ctx, id, real) && w.pastQuota(ctx, id, real) {
			w.logger().Warn("a workspace passed its disk quota while something ran in it; stopping its commands, cells and servers", "workspace_id", id)
			w.stopForDisk(ctx, id, real, dw)
		}
		wait = diskRest(time.Since(start))
	}
}

// pastQuota measures the workspace without its write lock, which an upload
// may hold for as long as it takes. A count that ran out of time is a lower
// bound, so it stops nothing wrongly.
func (w *worker) pastQuota(ctx context.Context, id, real string) bool {
	v, err := fsops.OpenVolumeFS(real, "")
	if err != nil {
		return false
	}
	defer v.Close()
	used, _ := treeSize(ctx, v, ".", time.Now().Add(w.measureBudget()))
	return ctx.Err() == nil && used+w.checkpointBytes(id) > w.limitOf(id)
}

// stopForDisk ends what runs in the workspace, then counts it under its lock,
// which marks it full if it still is: a server has no op whose end would.
func (w *worker) stopForDisk(ctx context.Context, id, real string, dw *diskWatch) {
	// What is stopped leaves the watch, which ends ctx.
	ctx = context.WithoutCancel(ctx)
	w.endForDisk(ctx, id, dw)
	v, err := fsops.OpenVolumeFS(real, "")
	if err != nil {
		return
	}
	defer v.Close()
	if u, release, err := w.writeLock(ctx, id, v); err == nil {
		w.measureLocked(ctx, u, v)
		release()
	}
}

// endForDisk stops the commands, cells and servers of a workspace over its
// quota, and on the container engine its session with everything left in it:
// a process a command put in the background and the kernels' included. The
// host engine has no session, so there such a process runs on. One call at a
// time: a command that waits here before it answers knows that no stop begun
// for it reaches what the agent starts next.
func (w *worker) endForDisk(ctx context.Context, id string, dw *diskWatch) {
	dw.ending.Lock()
	defer dw.ending.Unlock()
	w.disk.mu.Lock()
	stops := make([]func(), 0, len(dw.stops))
	for _, stop := range dw.stops {
		stops = append(stops, stop)
	}
	w.disk.mu.Unlock()
	var wg sync.WaitGroup
	for _, stop := range stops {
		wg.Add(1)
		safego.Go(ctx, "workspace.worker.disk-stop", func() {
			defer wg.Done()
			stop()
		})
	}
	wg.Wait()
	if w.hostEngine() {
		return
	}
	if err := w.engine.Forget(context.WithoutCancel(ctx), id); err != nil {
		w.logger().Warn("cannot end the session of a workspace over its disk quota", "workspace_id", id, "err", err)
	}
}
