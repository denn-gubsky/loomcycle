package concurrency

import (
	"context"
	"sync"
)

// A run whose model call waits for a provider's lane is not computing, yet it
// used to keep its global run slot for as long as it waited: a saturated local
// provider then held every slot with waiters, and a run bound for an idle
// provider could not start. So the run LENDS its slot while that call waits and
// takes one back (RECLAIMS) before the call computes. The global cap then
// bounds the runs computing or working, not every run alive.
//
// Two rules keep that safe:
//
//   - A lent run counts against maxQueue with the queued ones (Semaphore.lent).
//     Lending is refused while queued + lent runs are at maxQueue, and so is a
//     new run: runs alive stay within maxConcurrent + maxQueue, as without
//     lending, whatever the per-user cap.
//   - A run never waits for a global slot while it holds a lane slot. Work that
//     does not lend (a tool's model call, a summary, a sub-agent's call) waits
//     for its lane HOLDING a global slot; a run that held the lane slot and
//     waited for that global slot would deadlock with it. So a granted call
//     takes its slot back only if one is free (TryReclaim); otherwise it gives
//     the lane slot back, waits for a global slot holding nothing (Reclaim),
//     and queues for the lane again holding it — the order everything else
//     uses (lanegate.Provider.Call).
//
// A run taking its slot back after a lane wait goes ahead of every new run, with
// the already-admitted work Wait serves.
//
// A run parked for a person (its operator's next message, a review's verdict,
// an answer to a question) lends its slot too (LendParked), or as many idle
// chats as there are slots would stop every other run for as long as people
// are away. It is counted apart (Semaphore.parked) and NOT against maxQueue: a
// lane wait ends by itself, a person may take an hour, and counted there
// maxQueue idle chats would refuse every new run. maxParked bounds them
// instead. The run keeps its per-user count, so a per-user cap still bounds
// how many chats one person may hold open.
//
// Woken, it is still not counted against maxQueue and never refused, but it
// does not go ahead of new runs: one person may wake as many chats as they
// like at once. It takes its user's turn in the round-robin queue new runs
// wait in, alternating there with that user's own new runs. So of the slots
// that go to that queue, while N users wait each gets one in every N, and a
// user's oldest woken run and oldest new run each start within 2N.

// maxParked bounds the runs parked for a person with their slot lent, and those
// woken and waiting for one. Such a run is a goroutine and its conversation in memory; past the bound a parking
// run keeps its slot, so runs alive stay bounded.
const maxParked = 512

// RunSlot is an admitted run's hold on its global slot. Bind one with
// AdmitRequest.Slot; the release Admit returns then ends it. A nil *RunSlot
// lends nothing. Its methods are for the run's own goroutine: end waits for a
// Reclaim in progress.
type RunSlot struct {
	mu sync.Mutex // serializes Lend, Reclaim and the run's end
	s  *Semaphore
	// who is whose run it is, for its turn in the queue; key is what its end
	// gives back for the user, empty for a run no per-user cap counts.
	who, key userKey
	qs       userQuotaGate
	lent     bool
	// parked: lent while the run waits for a person, so counted in s.parked
	// rather than s.lent. Meaningful only while lent.
	parked bool
	ended  bool
}

// lentCount is the counter a lent slot is in. Caller holds rs.mu and s.mu.
func (rs *RunSlot) lentCount() *int {
	if rs.parked {
		return &rs.s.parked
	}
	return &rs.s.lent
}

// runRelease is the release of an admitted run: plain releaseFn, or one bound
// to rs so the run can lend its global slot.
func (s *Semaphore) runRelease(who, key userKey, qs userQuotaGate, rs *RunSlot) func() {
	if rs == nil {
		return s.releaseFn(key, qs)
	}
	rs.mu.Lock()
	rs.s, rs.who, rs.key, rs.qs = s, who, key, qs
	rs.mu.Unlock()
	return rs.end
}

// SharedUserCount reports that the admitted run is counted against its user in
// the cluster's shared counter, which outlives this process: the run's row
// records it, so a resume after this process stops gives back exactly the
// slot the run took. false before admission, with the per-user cap off, for a
// run naming no user, and on a single replica.
func (rs *RunSlot) SharedUserCount() bool {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.qs != nil && rs.key.user != ""
}

// end gives back what the run holds when it ends: its per-user count, and its
// global slot unless it is lent. Idempotent. Nothing is lent afterwards: a run
// that somehow goes on past its release must not wait, or be told it waits, for
// a slot it will never hold.
func (rs *RunSlot) end() {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.ended || rs.s == nil {
		return
	}
	rs.ended = true
	if rs.lent {
		rs.s.mu.Lock()
		*rs.lentCount()--
		rs.s.mu.Unlock()
	}
	held := !rs.lent
	rs.lent = false
	rs.s.endRun(rs.key, rs.qs, held)
}

// Lend gives the run's global slot back while its call waits for a lane: the
// next waiting run, or work Wait serves, takes it. The run keeps its per-user
// count. It reports whether the slot is lent now: lending is refused while
// queued and lent runs are at the queue bound, and the run then waits holding
// its slot, as without lending.
func (rs *RunSlot) Lend() bool {
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.s == nil || rs.ended {
		return false
	}
	if rs.lent {
		return true
	}
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.queued+s.lent >= s.maxQueue {
		return false
	}
	rs.lent, rs.parked = true, false
	s.lent++
	s.active--
	s.wakeNextLocked()
	return true
}

// LendParked gives the run's global slot back while the run waits for a
// person. Like Lend, but counted against maxParked and not against the queue
// bound. It reports whether the slot is lent now; false leaves the run holding
// it. The caller makes sure nothing computes under the slot meanwhile: a run's
// sub-agents share it.
func (rs *RunSlot) LendParked() bool { return rs.LendParkedUnless(nil) }

// LendParkedUnless is LendParked, refused while inUse reports true. It is asked
// under the slot's lock, so work that first makes itself visible to inUse and
// then calls TryHold never runs beside a lent slot: either inUse sees it, or
// TryHold sees the slot lent. inUse must not touch the slot.
func (rs *RunSlot) LendParkedUnless(inUse func() bool) bool {
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.s == nil || rs.ended || (inUse != nil && inUse()) {
		return false
	}
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if rs.lent && rs.parked {
		return true
	}
	if s.parked+s.woken >= maxParked {
		return rs.lent
	}
	if rs.lent {
		// Lent for a lane by a call that ended without taking it back.
		s.lent--
	} else {
		s.active--
	}
	rs.lent, rs.parked = true, true
	s.parked++
	s.wakeNextLocked()
	return true
}

// Lent reports whether the run's slot is lent now.
func (rs *RunSlot) Lent() bool {
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.lent
}

// TryReclaim takes a global slot back only if one is free, and reports whether
// the run holds one now. For a call that holds a lane slot: it must not wait.
func (rs *RunSlot) TryReclaim() bool {
	if rs == nil {
		return true
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.tryReclaimLocked()
}

// TryHold is TryReclaim for work beside the run's own goroutine: it also
// reports false, without waiting, while the run itself waits in Reclaim.
func (rs *RunSlot) TryHold() bool {
	if rs == nil {
		return true
	}
	if !rs.mu.TryLock() {
		return false
	}
	defer rs.mu.Unlock()
	return rs.tryReclaimLocked()
}

func (rs *RunSlot) tryReclaimLocked() bool {
	if rs.s == nil || !rs.lent {
		return true
	}
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.active >= s.maxConcurrent {
		return false
	}
	s.active++
	*rs.lentCount()--
	rs.lent = false
	return true
}

// Reclaim takes a global slot back for a run that lent its own: at once when
// one is free. Else a run that lent it for a lane waits ahead of every new run,
// in FIFO order with the work Wait serves, and one that waited for a person
// waits its user's turn (see the package comment). It never refuses — the run
// was admitted. It returns ctx.Err() when ctx ends first; the slot then stays
// lent, and the run's end gives back no global slot. Call it holding no lane
// slot (see the package comment). A no-op unless the slot is lent.
func (rs *RunSlot) Reclaim(ctx context.Context) error {
	if rs == nil {
		return nil
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.s == nil || !rs.lent {
		return nil
	}
	s := rs.s
	s.mu.Lock()
	if s.active < s.maxConcurrent {
		s.active++
		*rs.lentCount()--
		s.mu.Unlock()
		rs.lent = false
		return nil
	}
	// Waiting now: counted in woken or queued, not as lent.
	w := &semWaiter{ch: make(chan struct{}, 1), key: rs.who, woken: rs.parked}
	waiting := &s.queued
	if w.woken {
		waiting = &s.woken
		s.queue.push(w)
	} else {
		s.admitted = append(s.admitted, w)
	}
	*waiting++
	*rs.lentCount()--
	s.mu.Unlock()

	select {
	case <-w.ch:
		rs.lent = false
		return nil
	case <-ctx.Done():
		s.mu.Lock()
		if s.removeWaiter(w) {
			*waiting--
			*rs.lentCount()++
			s.mu.Unlock()
			return ctx.Err()
		}
		// The slot was handed over as ctx ended: it is the run's now.
		s.mu.Unlock()
		<-w.ch
		rs.lent = false
		return nil
	}
}

type runSlotKey struct{}

// WithRunSlot puts the run's slot on the ctx its loop makes its own model calls
// under, so the lane those calls wait in can lend it. nil clears it: a
// sub-agent's calls run under its parent's ctx, and the parent's slot is not
// the child's to lend.
func WithRunSlot(ctx context.Context, rs *RunSlot) context.Context {
	return context.WithValue(ctx, runSlotKey{}, rs)
}

// RunSlotFrom returns the slot WithRunSlot put on ctx, nil for none.
func RunSlotFrom(ctx context.Context) *RunSlot {
	rs, _ := ctx.Value(runSlotKey{}).(*RunSlot)
	return rs
}
