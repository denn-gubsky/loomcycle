package http

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// With cluster.session_lock: lease a session's cluster lock is a lease, which
// can be lost while its turn runs: the database could not be reached to renew
// it, and another replica may take the session. The turn is stopped before that
// can happen, and what it still writes carries the lease's epoch (its fence),
// so the store refuses it once another replica has taken the lease.

// sessionLease is one taking of a session's lease: *coord.Lease, or a fake.
type sessionLease interface {
	// Fence is what the holder's writes carry: none once the lease was let go,
	// the same one for good after it was lost.
	Fence() (store.LeaseFence, bool)
	Lost() bool
	// TakenOver loses the lease now: a write with its fence was refused.
	TakenOver()
	Release()
}

// leaseLocker is a clusterLocker whose lock is a lease.
type leaseLocker interface {
	clusterLocker
	TakeLease(ctx context.Context, id string, onLost func()) (sessionLease, bool)
}

type coordLeases struct{ *coord.Leases }

func (l coordLeases) TakeLease(ctx context.Context, id string, onLost func()) (sessionLease, bool) {
	lease, err := l.Take(ctx, id, onLost)
	if err != nil || lease == nil {
		return nil, false
	}
	return lease, true
}

// SetSessionLeases makes the cluster half of the session lock a lease, in
// place of SetPgSessionLocker's advisory lock. Call during boot wiring, before
// the server serves requests.
func (s *Server) SetSessionLeases(l *coord.Leases) { s.sessionLockPG = coordLeases{l} }

// sessionLostReason is why a turn whose lease was lost is stopped.
const sessionLostReason = "the lock on its session was lost: the database could not be reached for too long, and another replica may have gone on with the session"

// sessionFence is the lease a sessionHold holds now, as the run's writers and
// the lease's own goroutine see it. All methods take a nil receiver.
type sessionFence struct {
	mu     sync.Mutex
	lease  sessionLease
	onLost func() // stops the turn; set once the run has one
}

func (f *sessionFence) set(l sessionLease) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.lease = l
	f.mu.Unlock()
}

// current is the fence a write of the run must carry now.
func (f *sessionFence) current() (store.LeaseFence, bool) {
	if f == nil {
		return store.LeaseFence{}, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lease == nil {
		return store.LeaseFence{}, false
	}
	return f.lease.Fence()
}

// takenOver stops the turn: a write that carried fence was refused.
func (f *sessionFence) takenOver(fence store.LeaseFence) {
	f.mu.Lock()
	lease := f.lease
	f.mu.Unlock()
	if lease == nil {
		return
	}
	if now, ok := lease.Fence(); ok && now == fence {
		lease.TakenOver()
	}
}

func (f *sessionFence) lost() bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lease != nil && f.lease.Lost()
}

// stopOnLoss sets what stops the turn, and calls it if the lease is lost
// already.
func (f *sessionFence) stopOnLoss(stop func()) {
	if f == nil {
		return
	}
	f.mu.Lock()
	f.onLost = stop
	f.mu.Unlock()
	f.leaseLost()
}

// leaseLost is a lease's onLost. The lease may have been let go meanwhile, the
// run being parked or on its next turn: then there is nothing to stop.
func (f *sessionFence) leaseLost() {
	f.mu.Lock()
	stop := f.onLost
	lost := f.lease != nil && f.lease.Lost()
	f.mu.Unlock()
	if lost && stop != nil {
		stop()
	}
}

// keepLostFence is how long a run whose lease was lost stays fenced after it
// has let its session go: longer than its end is tried again
// (defaultRunEndRetryFor), and than its last tool calls may write.
const keepLostFence = 15 * time.Minute

// runFences finds the fence of a run's writes.
type runFences struct{ m sync.Map } // run id → *sessionFence

func (r *runFences) current(runID string) (store.LeaseFence, bool) {
	if v, ok := r.m.Load(runID); ok {
		return v.(*sessionFence).current()
	}
	return store.LeaseFence{}, false
}

// fenceRun makes the writes of runID carry the hold's lease, until the hold is
// released.
func (s *Server) fenceRun(runID string, h *sessionHold) {
	f, ok := s.store.(*traceFilterStore)
	if !ok || h == nil || h.fence == nil {
		return
	}
	f.fences.m.Store(runID, h.fence)
	h.unfence = func() {
		drop := func() { f.fences.m.CompareAndDelete(runID, h.fence) }
		if h.fence.lost() {
			time.AfterFunc(keepLostFence, drop)
			return
		}
		drop()
	}
}

// fenced runs one write of the run with its session's fence, if it has one. A
// write that overlapped the letting go of the session, or its taking back, is
// refused for a fence the run no longer has, and is made again.
func (t *traceFilterStore) fenced(ctx context.Context, runID string, write func(context.Context) error) error {
	fence, ok := t.fences.current(runID)
	if !ok {
		return write(ctx)
	}
	err := write(store.WithLeaseFence(ctx, fence))
	if !errors.Is(err, store.ErrLeaseLost) {
		return err
	}
	now, ok := t.fences.current(runID)
	switch {
	case !ok:
		return write(ctx)
	case now != fence:
		return write(store.WithLeaseFence(ctx, now))
	}
	if v, ok := t.fences.m.Load(runID); ok {
		v.(*sessionFence).takenOver(fence)
	}
	return err
}
