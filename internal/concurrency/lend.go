package concurrency

import (
	"context"
	"errors"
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
// that go to that queue, while T tenants wait each gets one in every T; with N
// of its users waiting each of them gets one in every T×N, and a user's oldest
// woken run and oldest new run each start within 2×T×N.
//
// Work beside the run's own goroutine that computes under its slot (a workspace
// program's model call) takes it with Hold: the slot is not lent while such
// work runs, and work that finds it lent waits for it in the same turn a woken
// run takes, never ahead of one.

// DefaultMaxParked bounds the runs parked for a person with their slot lent, and
// those woken and waiting for one, whoever's they are. Such a run is a goroutine
// and its conversation in memory; past the bound a parking run keeps its slot,
// so runs alive stay bounded. WithParkedCap changes it.
const DefaultMaxParked = 512

// WithParkedCap sets how many runs may be parked for a person with their slot
// lent, or woken and waiting for one. n <= 0 is DefaultMaxParked. Lowered below
// what is parked now, it takes nothing back: a run that parks next keeps its
// slot until enough of them have ended or gone on.
func (s *Semaphore) WithParkedCap(n int) *Semaphore {
	if n <= 0 {
		n = DefaultMaxParked
	}
	s.mu.Lock()
	s.maxParked = n
	s.mu.Unlock()
	return s
}

// ErrSlotUnavailable is Hold's answer when as many runs as maxParked allows
// already wait: the caller is told at once, not queued.
var ErrSlotUnavailable = errors.New("no run slot is free, and too many runs wait for one")

// RunSlot is an admitted run's hold on its global slot. Bind one with
// AdmitRequest.Slot; the release Admit returns then ends it. A nil *RunSlot
// lends nothing. Its methods are for the run's own goroutine, except Hold, for
// work beside it.
type RunSlot struct {
	mu sync.Mutex // never held while waiting for a slot
	s  *Semaphore
	// who is whose run it is, for its turn in the queue; key is what its end
	// gives back for the user, empty for a run no per-user cap counts.
	who, key userKey
	qs       userQuotaGate
	// run: counted against who's tenant (tenantcap.go), but for the time the
	// slot is lent to wait for a person.
	run  bool
	lent bool
	// parked: lent while the run waits for a person, so counted in s.parked
	// rather than s.lent. Meaningful only while lent.
	parked bool
	ended  bool
	// holds is the work beside the run's goroutine that computes under the
	// slot, or waits to (Hold): the slot is not lent under it.
	holds int
	// pending is the one wait to take the slot back, nil while none waits.
	pending *slotWait
	// A sub-run's own slot (subrun.go): own says it is one, working and waiting
	// count its turn's tool calls by what they do now.
	own              bool
	working, waiting int
	onQueue          func(waiting bool)
}

// slotWait is a lent slot's place in the queue. The goroutine that queued it
// settles it; the others that want the slot wait for done and look again.
type slotWait struct {
	w    *semWaiter
	own  bool          // the run's own (Reclaim), not a Hold's
	done chan struct{} // closed once settled, whichever way
}

// lentCount is the counter a lent slot is in. Caller holds rs.mu and s.mu.
func (rs *RunSlot) lentCount() *int {
	if rs.parked {
		return &rs.s.parked
	}
	return &rs.s.lent
}

// runRelease is the release of an admitted run: plain releaseFn, or one bound
// to rs so the run can lend its global slot. run: it is counted against who's
// tenant, and the release gives that back.
func (s *Semaphore) runRelease(who, key userKey, qs userQuotaGate, rs *RunSlot, run bool) func() {
	if rs == nil {
		release := s.releaseFn(key, qs)
		if !run {
			return release
		}
		return sync.OnceFunc(func() {
			release()
			s.mu.Lock()
			s.tenantLeaveLocked(who.tenant)
			s.mu.Unlock()
		})
	}
	rs.mu.Lock()
	rs.s, rs.who, rs.key, rs.qs, rs.run = s, who, key, qs, run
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
	rs.settle()
	rs.s.mu.Lock()
	if rs.lent {
		*rs.lentCount()--
	}
	if rs.run && !(rs.lent && rs.parked) {
		rs.s.tenantLeaveLocked(rs.who.tenant)
	}
	rs.s.mu.Unlock()
	held := !rs.lent
	rs.lent = false
	rs.s.endRun(rs.key, rs.qs, held)
}

// Lend gives the run's global slot back while its call waits for a lane: the
// next waiting run, or work Wait serves, takes it. The run keeps its per-user
// count. It reports whether the slot is lent now: lending is refused while
// queued and lent runs are at the queue bound, and the run then waits holding
// its slot, as without lending. Refused too under work that holds the slot
// (Hold).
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
	if rs.holds > 0 {
		return false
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

// LendParkedUnless is LendParked, refused while inUse reports true, for work
// that computes under the slot without a Hold of its own. inUse is asked under
// the slot's lock and must not touch the slot.
func (rs *RunSlot) LendParkedUnless(inUse func() bool) bool {
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.s == nil || rs.ended {
		return false
	}
	if rs.holds > 0 || rs.pending != nil {
		return rs.lent // work beside the run holds the slot, or waits for it
	}
	if inUse != nil && inUse() {
		return false
	}
	return rs.lendParkedLocked()
}

// lendParkedLocked lends the slot, or moves a lent one, to the parked count.
// Caller holds rs.mu, with the slot bound, not ended and nothing pending.
func (rs *RunSlot) lendParkedLocked() bool {
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	if rs.lent && rs.parked {
		return true
	}
	if s.parked+s.woken >= s.maxParked {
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
	if rs.run {
		s.tenantLeaveLocked(rs.who.tenant)
	}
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
	// A Hold's wait may have been granted the slot this moment. If not, it
	// loses its place, which it could not have used: the caller goes on to
	// Reclaim, and the Hold shares the slot that brings.
	rs.settle()
	return rs.takeFree()
}

// Hold makes sure the run holds its slot for work beside its own goroutine that
// computes under it, and keeps it from being lent until the returned release is
// called. A slot the run has lent is taken back: at once when one is free, else
// in the turn a woken run of the run's user takes, or with the run's own
// Reclaim when that waits already. It waits as long as ctx allows and then
// returns ctx.Err(). ErrSlotUnavailable is a wait refused at the bound on
// waiting runs. waited reports that it queued, or joined a wait: what the
// caller checked before may have changed. It is decided under the slot's lock,
// so a caller must use it and not look at Lent first. Call it holding no lane
// slot (see the package comment).
func (rs *RunSlot) Hold(ctx context.Context) (release func(), waited bool, err error) {
	if rs == nil {
		return func() {}, false, nil
	}
	count := func(n int) {
		rs.mu.Lock()
		rs.holds += n
		if n < 0 {
			rs.lendIdle()
		}
		rs.mu.Unlock()
	}
	// Counted before the wait: a slot granted to it is not lent again before
	// this goroutine has seen it.
	count(1)
	waited, err = rs.wait(ctx, false)
	if err != nil {
		count(-1)
		return nil, waited, err
	}
	var once sync.Once
	return func() { once.Do(func() { count(-1) }) }, waited, nil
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
	_, err := rs.wait(ctx, true)
	return err
}

// wait takes a lent slot back; own is Reclaim's wait, else Hold's. At most one
// wait of a run is queued. The run's own displaces a Hold's, which has another
// place in the queue and another bound; everything else joins the one there is.
// waited reports that it did either, rather than find the slot held or free.
func (rs *RunSlot) wait(ctx context.Context, own bool) (waited bool, err error) {
	for {
		rs.mu.Lock()
		if p := rs.pending; p != nil && own && !p.own {
			rs.settle()
		}
		p := rs.pending
		mine := p == nil
		if mine {
			if rs.takeFree() {
				rs.mu.Unlock()
				return waited, nil
			}
			if p = rs.enqueue(own); p == nil {
				rs.mu.Unlock()
				return waited, ErrSlotUnavailable
			}
		}
		waited = true
		rs.mu.Unlock()

		if mine {
			select {
			case <-p.w.ch:
			case <-p.done:
			case <-ctx.Done():
			}
		} else {
			select {
			case <-p.done:
			case <-ctx.Done():
			}
		}

		rs.mu.Lock()
		if mine && rs.pending == p {
			rs.settle()
		}
		// Also when the slot was handed over as ctx ended: it is the run's.
		held := !rs.lent
		rs.mu.Unlock()
		if held {
			return waited, nil
		}
		if err := ctx.Err(); err != nil {
			return waited, err
		}
	}
}

// takeFree takes a lent slot back if one is free, and reports whether the run
// holds one. Caller holds rs.mu, with nothing pending.
func (rs *RunSlot) takeFree() bool {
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
	rs.wokenLocked()
	rs.lent = false
	return true
}

// wokenLocked counts the run against its tenant again when the slot it takes
// back was lent to wait for a person. Caller holds rs.mu and s.mu.
func (rs *RunSlot) wokenLocked() {
	if rs.run && rs.parked {
		rs.s.tenantEnterLocked(rs.who.tenant)
	}
}

// enqueue queues for the lent slot, counted in woken or queued and no longer as
// lent. nil is a Hold's wait refused at maxParked: only one that finds the slot
// lent for a lane adds to those counts. Caller holds rs.mu, with nothing pending.
func (rs *RunSlot) enqueue(own bool) *slotWait {
	s := rs.s
	s.mu.Lock()
	defer s.mu.Unlock()
	w := &semWaiter{ch: make(chan struct{}, 1), key: rs.who, woken: rs.parked || !own}
	if w.woken {
		if !rs.parked && s.parked+s.woken >= s.maxParked {
			return nil
		}
		s.woken++
		s.queue.push(w)
	} else {
		s.queued++
		s.admitted = append(s.admitted, w)
	}
	*rs.lentCount()--
	rs.wokenLocked()
	rs.pending = &slotWait{w: w, own: own, done: make(chan struct{})}
	return rs.pending
}

// settle ends the pending wait, if any: the run holds the slot when the wait
// was granted one, and else has it lent as before. Caller holds rs.mu.
func (rs *RunSlot) settle() {
	p := rs.pending
	if p == nil {
		return
	}
	s := rs.s
	s.mu.Lock()
	if s.removeWaiter(p.w) {
		if p.w.woken {
			s.woken--
		} else {
			s.queued--
		}
		*rs.lentCount()++
		if rs.run && rs.parked {
			s.tenantLeaveLocked(rs.who.tenant) // it goes on waiting for a person
		}
	} else {
		rs.lent = false // granted: whoever freed the slot counted it active
	}
	s.mu.Unlock()
	rs.pending = nil
	close(p.done)
}

type runSlotKey struct{}

// WithRunSlot puts the run's slot on the ctx its loop makes its own model calls
// under, so the lane those calls wait in can lend it. nil clears it: a
// sub-agent's calls run under its parent's ctx, and the parent's slot is not
// the child's to lend. Nor is the tool call the child was started from its own
// (LendWhileWaiting), so that is cleared always.
func WithRunSlot(ctx context.Context, rs *RunSlot) context.Context {
	if ctx.Value(slotCallKey{}) != nil {
		ctx = context.WithValue(ctx, slotCallKey{}, (*slotCall)(nil))
	}
	return context.WithValue(ctx, runSlotKey{}, rs)
}

// RunSlotFrom returns the slot WithRunSlot put on ctx, nil for none.
func RunSlotFrom(ctx context.Context) *RunSlot {
	rs, _ := ctx.Value(runSlotKey{}).(*RunSlot)
	return rs
}
