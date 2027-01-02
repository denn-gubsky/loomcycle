package concurrency

import (
	"context"
	"math"
	"sync"
)

// The cap on sub-runs (concurrency.max_concurrent_sub_runs).
//
// A top-level run holds one global slot for its whole tree, so nothing bounded
// how many sub-agents worked at once: 200 admitted runs that each fan out to
// four children are 1000 runs in memory. With the cap on, a sub-agent takes a
// slot of its own, from a second Semaphore (NewSubRuns), and waits for one when
// all are taken. It is never refused: its parent was admitted and depends on it.
//
// A parent that waits for its children while it holds a slot they need would
// wait forever, so a sub-run never waits for other runs holding its slot:
//
//   - It lends the slot while every tool call of its turn waits, for a child or
//     for a person (LendWhileWaiting). A call that still computes keeps it.
//   - It lends it while it waits between two turns for its background children
//     (LendWhileParked).
//   - It lends it while it waits for a provider's lane, parks for a message or
//     is held for a review, as a top-level run lends its global slot. Unlike
//     that one, a sub-run's slot stands for the sub-run alone: children at work
//     do not keep it from being lent, and lending is never refused.
//
// One wait keeps the slot: a read of a channel. It is bounded
// (LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS), so it delays others and blocks nobody.
//
// The slot is taken back where every lent slot is, at the top of the run's next
// turn. A sub-run starts with its slot lent, so its first turn waits for one the
// same way: its run exists, can be cancelled, and quiesces for a pause.

// NewSubRuns returns the semaphore sub-runs take their slots from; maxRuns <= 0
// is no cap. Its queue has no bound: a tree's size is bounded elsewhere.
func NewSubRuns(maxRuns int) *Semaphore {
	return New(subRunCap(maxRuns), math.MaxInt, 0).WithParkedCap(math.MaxInt)
}

// SetSubRunCap changes the cap of a NewSubRuns semaphore at runtime.
func (s *Semaphore) SetSubRunCap(maxRuns int) { s.SetCaps(subRunCap(maxRuns), math.MaxInt) }

func subRunCap(n int) int {
	if n <= 0 {
		return math.MaxInt
	}
	return n
}

// StartSubRun binds rs to s, lent: the run takes a slot before it computes
// (Reclaim), in the turn of its user. end gives back what it holds then.
func (s *Semaphore) StartSubRun(rs *RunSlot, tenantID, userID string) (end func()) {
	rs.mu.Lock()
	rs.s, rs.who = s, userKey{tenant: tenantID, user: userID}
	rs.own, rs.lent, rs.parked = true, true, true
	rs.mu.Unlock()
	s.mu.Lock()
	s.parked++
	s.mu.Unlock()
	return rs.end
}

// WaitSubRun is StartSubRun for a resumed sub-run: it returns once the run
// holds its slot. onQueue, when set, is called before it waits for one.
func (s *Semaphore) WaitSubRun(ctx context.Context, rs *RunSlot, tenantID, userID string, onQueue func()) (end func(), waited bool, err error) {
	end = s.StartSubRun(rs, tenantID, userID)
	if rs.TryReclaim() {
		return end, false, nil
	}
	if onQueue != nil {
		onQueue()
	}
	if err := rs.Reclaim(ctx); err != nil {
		end()
		return nil, true, err
	}
	return end, true, nil
}

// SubRun reports that the slot is a sub-run's own (StartSubRun) and not the
// global slot a whole run tree stands on.
func (rs *RunSlot) SubRun() bool {
	if rs == nil {
		return false
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	return rs.own
}

// QueueReason is why a run waits to take this slot back.
func (rs *RunSlot) QueueReason() string {
	if rs.SubRun() {
		return QueueReasonSubRunCap
	}
	return QueueReasonGlobalCap
}

// OnQueue sets what is told that the run waits between two turns to take the
// slot back (true), and that it stopped waiting (false): the clock bounding the
// run, which does not count that time. Set before the run starts.
func (rs *RunSlot) OnQueue(f func(waiting bool)) {
	if rs == nil {
		return
	}
	rs.mu.Lock()
	rs.onQueue = f
	rs.mu.Unlock()
}

// Queued reports the start of such a wait to OnQueue, and its end when the
// returned func is called.
func (rs *RunSlot) Queued() (end func()) {
	if rs == nil {
		return func() {}
	}
	rs.mu.Lock()
	f := rs.onQueue
	rs.mu.Unlock()
	if f == nil {
		return func() {}
	}
	f(true)
	return func() { f(false) }
}

// SlotCalls is the tool calls of one turn of a sub-run, counted so that its
// slot is lent exactly while all of those under way wait. nil counts nothing.
type SlotCalls struct {
	rs       *RunSlot
	starting int // counted as working and not started yet; guarded by rs.mu
}

// slotCall is one of them.
type slotCall struct {
	rs    *RunSlot
	waits int // guarded by rs.mu, as ended is
	ended bool
}

// BeginCalls counts a turn's tool calls, of which n start at once: counted
// before any of them runs, so that one which waits at once does not lend the
// slot under the others. nil when the slot is not a sub-run's own.
func (rs *RunSlot) BeginCalls(n int) *SlotCalls {
	if !rs.SubRun() {
		return nil
	}
	rs.mu.Lock()
	rs.working += n
	rs.mu.Unlock()
	return &SlotCalls{rs: rs, starting: n}
}

// End drops the calls that never started. Call it once all others ended.
func (c *SlotCalls) End() {
	if c == nil {
		return
	}
	c.rs.mu.Lock()
	c.rs.working -= c.starting
	c.starting = 0
	c.rs.mu.Unlock()
}

// Start starts one call and returns the ctx it runs under. A call that starts
// late, behind others that lent the slot meanwhile, takes it back first, which
// may wait; when ctx ends that wait the call goes on and finds ctx ended.
func (c *SlotCalls) Start(ctx context.Context) (context.Context, func()) {
	if c == nil {
		return ctx, func() {}
	}
	rs := c.rs
	rs.mu.Lock()
	if c.starting > 0 {
		c.starting--
	} else {
		rs.working++
	}
	rs.mu.Unlock()
	_ = rs.Reclaim(ctx)
	call := &slotCall{rs: rs}
	return context.WithValue(ctx, slotCallKey{}, call), call.end
}

func (c *slotCall) end() {
	c.rs.mu.Lock()
	defer c.rs.mu.Unlock()
	if c.ended {
		return
	}
	c.ended = true
	if c.waits > 0 {
		c.rs.waiting--
	} else {
		c.rs.working--
	}
	c.rs.lendIdle()
}

type slotCallKey struct{}

// LendWhileWaiting says that the tool call ctx belongs to waits, for a child
// run or a person, until the returned func is called. While every call of the
// turn that is under way does, the sub-run's slot is lent. It does not take the
// slot back: what a call does after its wait is light, and the run takes it
// back before its next turn. A no-op for a call of a top-level run, and for one
// that has ended (a background child outlives it).
func LendWhileWaiting(ctx context.Context) (end func()) {
	c, _ := ctx.Value(slotCallKey{}).(*slotCall)
	if c == nil {
		return func() {}
	}
	c.wait(1)
	return sync.OnceFunc(func() { c.wait(-1) })
}

// LendWhileParked lends a sub-run's own slot while its loop, between two turns,
// waits for its background children, until the returned func is called. A no-op
// for a top-level run: its slot is what those children work under.
func (rs *RunSlot) LendWhileParked() (end func()) {
	if !rs.SubRun() {
		return func() {}
	}
	add := func(n int) {
		rs.mu.Lock()
		rs.waiting += n
		rs.lendIdle()
		rs.mu.Unlock()
	}
	add(1)
	return sync.OnceFunc(func() { add(-1) })
}

func (c *slotCall) wait(n int) {
	rs := c.rs
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if c.ended {
		return
	}
	was := c.waits > 0
	c.waits += n
	switch is := c.waits > 0; {
	case is && !was:
		rs.working--
		rs.waiting++
		rs.lendIdle()
	case was && !is:
		rs.waiting--
		rs.working++
	}
}

// lendIdle lends a sub-run's slot if its turn has come to nothing but waits.
// Asked whenever something that computes under the slot ends. Caller holds
// rs.mu.
func (rs *RunSlot) lendIdle() {
	if rs.own && !rs.ended && !rs.lent && rs.waiting > 0 && rs.working == 0 && rs.holds == 0 {
		rs.lendParkedLocked()
	}
}
