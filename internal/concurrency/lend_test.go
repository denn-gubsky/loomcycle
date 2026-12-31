package concurrency

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// admitWithSlot admits a run bound to a fresh RunSlot.
func admitWithSlot(t *testing.T, s *Semaphore, tenant, user string) (*RunSlot, func()) {
	t.Helper()
	rs := &RunSlot{}
	release, err := s.Admit(context.Background(), AdmitRequest{TenantID: tenant, UserID: user, Slot: rs})
	if err != nil {
		t.Fatal(err)
	}
	return rs, release
}

// startRunAsync admits a run in the background; the channel yields its release
// once it has a slot.
func startRunAsync(s *Semaphore, user string) chan func() {
	got := make(chan func(), 1)
	go func() {
		release, err := s.Admit(context.Background(), AdmitRequest{UserID: user})
		if err == nil {
			got <- release
		}
	}()
	return got
}

func admittedWithin(t *testing.T, got chan func(), d time.Duration) (func(), bool) {
	t.Helper()
	select {
	case r := <-got:
		return r, true
	case <-time.After(d):
		return nil, false
	}
}

// A run that lends its slot lets a waiting run start; taking it back, it goes
// ahead of every new run, and waits only for a slot to free.
func TestRunSlot_LendLetsAWaitingRunStartAndReclaimGoesFirst(t *testing.T) {
	s := New(1, 8, 0)
	rs, endA := admitWithSlot(t, s, "", "alice")

	b := startRunAsync(s, "bob")
	if _, ok := admittedWithin(t, b, 50*time.Millisecond); ok {
		t.Fatal("bob started while alice held the only slot")
	}
	rs.Lend()
	endB, ok := admittedWithin(t, b, time.Second)
	if !ok {
		t.Fatal("alice lent her slot and bob did not start")
	}
	if !rs.Lent() {
		t.Fatal("Lent() = false after Lend")
	}

	// carol queues behind bob as a NEW run; alice reclaims after her.
	c := startRunAsync(s, "carol")
	waitQueued(t, s, 1)
	reclaimed := make(chan error, 1)
	go func() { reclaimed <- rs.Reclaim(context.Background()) }()
	waitQueued(t, s, 2)
	endB()
	select {
	case err := <-reclaimed:
		if err != nil {
			t.Fatalf("Reclaim: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("bob ended and alice did not get her slot back")
	}
	if _, ok := admittedWithin(t, c, 50*time.Millisecond); ok {
		t.Fatal("carol, a new run, went ahead of alice reclaiming")
	}
	endA()
	endC, ok := admittedWithin(t, c, time.Second)
	if !ok {
		t.Fatal("alice ended and carol did not start")
	}
	endC()
	if st := s.Stats(); st.Active != 0 || st.Queued != 0 {
		t.Errorf("after all ended: %+v, want nothing active or queued", st)
	}
}

// A run that ends while its slot is lent gives back its user's count but no
// global slot — it holds none — so the runtime never counts a slot twice.
func TestRunSlot_EndingWhileLentGivesBackNoGlobalSlot(t *testing.T) {
	s := New(2, 8, 0).WithPerUserCap(1)
	rs, endA := admitWithSlot(t, s, "", "alice")
	rs.Lend()
	_, endB := admitWithSlot(t, s, "", "bob")
	_, endC := admitWithSlot(t, s, "", "carol")
	if st := s.Stats(); st.Active != 2 {
		t.Fatalf("active = %d with alice's slot lent and two runs started, want 2", st.Active)
	}
	endA()
	if st := s.Stats(); st.Active != 2 {
		t.Errorf("active = %d after alice ended lent, want 2 — her end freed a slot she did not hold", st.Active)
	}
	// Her user's count is given back: alice may start again.
	if _, err := s.Admit(context.Background(), AdmitRequest{UserID: "alice", Reject: true}); err == nil {
		t.Error("alice started a run with no free slot")
	}
	endB()
	endC()
	rs2, endA2 := admitWithSlot(t, s, "", "alice")
	_ = rs2
	endA2()
	if st := s.Stats(); st.Active != 0 {
		t.Errorf("active = %d at the end, want 0", st.Active)
	}
	endA() // idempotent
	if st := s.Stats(); st.Active != 0 {
		t.Errorf("a second end changed the count: %+v", st)
	}
}

// A reclaim whose ctx ends leaves the slot lent; the run's end then gives back
// no global slot. A Lend or Reclaim on a slot not bound, or a nil one, does
// nothing.
func TestRunSlot_ACancelledReclaimLeavesTheSlotLent(t *testing.T) {
	s := New(1, 8, 0)
	rs, endA := admitWithSlot(t, s, "", "alice")
	rs.Lend()
	_, endB := admitWithSlot(t, s, "", "bob")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rs.Reclaim(ctx) }()
	waitQueued(t, s, 1)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled reclaim reported a slot")
	}
	if !rs.Lent() {
		t.Fatal("the slot is not lent after a cancelled reclaim")
	}
	endA()
	if st := s.Stats(); st.Active != 1 || st.Queued != 0 {
		t.Errorf("after alice ended lent: %+v, want bob's one slot and nothing queued", st)
	}
	endB()

	var nilSlot *RunSlot
	nilSlot.Lend()
	if err := nilSlot.Reclaim(context.Background()); err != nil || nilSlot.Lent() {
		t.Error("a nil slot lent or reclaimed")
	}
	unbound := &RunSlot{}
	unbound.Lend()
	if unbound.Lent() {
		t.Error("a slot no Admit bound was lent")
	}
}

// Under load, lending never lets more runs hold a global slot than the cap:
// runs lend and reclaim at random while others start and end.
func TestRunSlot_LendingNeverExceedsTheCap(t *testing.T) {
	const cap, runs = 3, 24
	s := New(cap, 1000, 0)
	var holding, peak atomic.Int64
	note := func(d int64) {
		n := holding.Add(d)
		for {
			p := peak.Load()
			if n <= p || peak.CompareAndSwap(p, n) {
				break
			}
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < runs; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rs := &RunSlot{}
			end, err := s.Admit(context.Background(), AdmitRequest{UserID: "u", Slot: rs})
			if err != nil {
				t.Error(err)
				return
			}
			note(1)
			for k := 0; k < 3; k++ {
				note(-1)
				rs.Lend()
				time.Sleep(time.Duration(i%3) * time.Millisecond)
				if err := rs.Reclaim(context.Background()); err != nil {
					t.Error(err)
				}
				note(1)
				time.Sleep(time.Millisecond)
			}
			note(-1)
			end()
		}(i)
	}
	wg.Wait()
	if p := peak.Load(); p > cap {
		t.Errorf("peak runs holding a slot = %d, cap %d", p, cap)
	}
	if st := s.Stats(); st.Active != 0 || st.Queued != 0 {
		t.Errorf("after all ended: %+v", st)
	}
}

// A lent run counts against the queue bound with the queued ones: lending is
// refused at the bound, and so is a new run. Runs alive stay within the cap
// plus the queue bound, whatever the per-user cap (off here).
func TestRunSlot_LentRunsCountAgainstTheQueueBound(t *testing.T) {
	s := New(1, 1, 0)
	a, endA := admitWithSlot(t, s, "", "")
	if !a.Lend() {
		t.Fatal("lending refused with the queue empty")
	}
	b, endB := admitWithSlot(t, s, "", "") // takes the lent slot
	if _, err := s.Admit(context.Background(), AdmitRequest{}); !IsBackpressure(err) {
		t.Errorf("a new run with one run lent and the bound at 1: err = %v, want backpressure", err)
	}
	if b.Lend() {
		t.Error("a second run lent past the queue bound")
	}
	if st := s.Stats(); st.Active != 1 {
		t.Errorf("active = %d, want b's 1", st.Active)
	}
	endB()
	if !a.TryReclaim() {
		t.Fatal("TryReclaim failed with a slot free")
	}
	endA()
	if st := s.Stats(); st.Active != 0 || st.Queued != 0 {
		t.Errorf("after both ended: %+v", st)
	}
	// The bound is free again: a run may lend, and one that ends lent gives
	// back no slot it does not hold.
	c, endC := admitWithSlot(t, s, "", "")
	if !c.Lend() {
		t.Error("lending refused after the lent run took its slot back and ended")
	}
	endC()
	if st := s.Stats(); st.Active != 0 {
		t.Errorf("a run that ended lent left active = %d", st.Active)
	}
}

func wantSlots(t *testing.T, s *Semaphore, active, queued, lent, parked int) {
	t.Helper()
	if st := s.Stats(); st.Active != active || st.Queued != queued || st.Lent != lent || st.Parked != parked {
		t.Fatalf("active=%d queued=%d lent=%d parked=%d, want %d/%d/%d/%d",
			st.Active, st.Queued, st.Lent, st.Parked, active, queued, lent, parked)
	}
}

// Runs parked for a person do not count against the queue bound: with more of
// them than max_queue_depth, a new run still starts and another still queues.
func TestRunSlot_ParkedRunsDoNotCountAgainstTheQueueBound(t *testing.T) {
	s := New(1, 1, 0)
	var ends []func()
	for range 3 {
		rs, end := admitWithSlot(t, s, "", "alice")
		if !rs.LendParked() {
			t.Fatal("LendParked refused")
		}
		ends = append(ends, end)
	}
	wantSlots(t, s, 0, 0, 3, 3)
	_, endNew := admitWithSlot(t, s, "", "bob")
	queued := startRunAsync(s, "carol")
	waitQueued(t, s, 1)
	endNew()
	endQueued, ok := admittedWithin(t, queued, time.Second)
	if !ok {
		t.Fatal("the queued run did not start")
	}
	endQueued()
	for _, end := range ends {
		end()
		end() // idempotent
	}
	wantSlots(t, s, 0, 0, 0, 0)
}

// Past maxParked a parking run keeps its slot, and the room a parked run
// leaves is used again.
func TestRunSlot_ParkedRunsAreBounded(t *testing.T) {
	s := New(1, 1, 0)
	s.parked = DefaultMaxParked - 1
	first, endFirst := admitWithSlot(t, s, "", "alice")
	if !first.LendParked() {
		t.Fatal("the last place was refused")
	}
	second, endSecond := admitWithSlot(t, s, "", "bob")
	if second.LendParked() || second.Lent() {
		t.Fatal("lent past maxParked")
	}
	wantSlots(t, s, 1, 0, DefaultMaxParked, DefaultMaxParked)
	endFirst()
	if !second.LendParked() {
		t.Fatal("refused with a place free")
	}
	endSecond()
	wantSlots(t, s, 0, 0, DefaultMaxParked-1, DefaultMaxParked-1)
}

// A parked run takes its slot back with the queue full, keeps its per-user
// count throughout, and a reclaim that is cancelled puts it back among the
// parked.
func TestRunSlot_AParkedRunReclaimsPastAFullQueueAndUserCap(t *testing.T) {
	s := New(1, 0, 0).WithPerUserCap(1)
	rs, end := admitWithSlot(t, s, "", "alice")
	rs.LendParked()
	if got := s.Stats().PerUser["alice"]; got != 1 {
		t.Fatalf("a parked run's per-user count = %d, want 1", got)
	}
	_, endOther := admitWithSlot(t, s, "", "bob")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rs.Reclaim(ctx) }()
	waitQueued(t, s, 1)
	wantSlots(t, s, 1, 1, 0, 0)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a cancelled Reclaim returned nil")
	}
	wantSlots(t, s, 1, 0, 1, 1)

	go func() { done <- rs.Reclaim(context.Background()) }()
	waitQueued(t, s, 1)
	endOther()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantSlots(t, s, 1, 0, 0, 0)
	end()
	wantSlots(t, s, 0, 0, 0, 0)
	if got := s.Stats().PerUser["alice"]; got != 0 {
		t.Fatalf("per-user count after the end = %d, want 0", got)
	}
}

// A slot left lent for a lane becomes a parked one when the run parks, and is
// counted once.
func TestRunSlot_ParkingMovesASlotLentForALane(t *testing.T) {
	s := New(1, 1, 0)
	rs, end := admitWithSlot(t, s, "", "alice")
	rs.Lend()
	wantSlots(t, s, 0, 0, 1, 0)
	if !rs.LendParked() || !rs.LendParked() {
		t.Fatal("LendParked = false")
	}
	wantSlots(t, s, 0, 0, 1, 1)
	if !rs.TryReclaim() {
		t.Fatal("TryReclaim = false with a slot free")
	}
	wantSlots(t, s, 1, 0, 0, 0)
	end()
	wantSlots(t, s, 0, 0, 0, 0)
}

// One person returns to 40 idle chats at once, under the default caps. The
// woken chats do not fill the queue, so no new run is refused, and they take
// turns with the new ones: with three users waiting, each gets a slot within
// three grants, and a new run of the same person's within six.
func TestRunSlot_WokenRunsNeitherRefuseNorStarveNewRuns(t *testing.T) {
	s := New(8, 32, 0).WithQueuedPerUserCap(16)
	type grant struct {
		who string
		end func()
	}
	granted := make(chan grant, 64)
	var chats []*RunSlot
	var ends []func()
	for range 40 {
		rs, end := admitWithSlot(t, s, "", "alice")
		if !rs.LendParked() {
			t.Fatal("LendParked = false")
		}
		chats, ends = append(chats, rs), append(ends, end)
	}
	var busy []func()
	for range 8 {
		_, end := admitWithSlot(t, s, "", "busy")
		busy = append(busy, end)
	}
	for i, rs := range chats {
		go func() {
			if rs.Reclaim(context.Background()) == nil {
				granted <- grant{"alice's chat", ends[i]}
			}
		}()
	}
	waitQueued(t, s, 40)
	for i, who := range []string{"bob", "", "alice"} { // "" is a schedule that names no user
		go func() {
			end, err := s.Admit(context.Background(), AdmitRequest{UserID: who, Ticket: "new " + who})
			if err != nil {
				t.Errorf("a new run of %q beside the woken chats: %v", who, err)
				return
			}
			granted <- grant{"new " + who, end}
		}()
		waitQueued(t, s, 41+i)
	}
	pos := map[string]int{}
	for _, who := range []string{"new bob", "new ", "new alice"} {
		q, ok := s.Position(who)
		if !ok {
			t.Fatalf("%q has no position", who)
		}
		pos[who] = q.Position
	}

	// One slot frees at a time, so the order of the grants is the queue's.
	at := map[string]int{}
	next := busy[0]
	for n := 1; n <= 43; n++ {
		next()
		select {
		case g := <-granted:
			if at[g.who] == 0 {
				at[g.who] = n
			}
			next = g.end
		case <-time.After(2 * time.Second):
			t.Fatalf("grant %d never came: %+v", n, s.Stats())
		}
	}
	for who, within := range map[string]int{"alice's chat": 3, "new bob": 3, "new ": 3, "new alice": 6} {
		if at[who] == 0 || at[who] > within {
			t.Errorf("%q started at grant %d, want within %d", who, at[who], within)
		}
		if p, ok := pos[who]; ok && p != at[who] {
			t.Errorf("%q was told position %d and started at grant %d", who, p, at[who])
		}
	}
	next()
	for _, end := range busy[1:] {
		end()
	}
	wantSlots(t, s, 0, 0, 0, 0)
}

// A run whose release fired early lends and waits for nothing any more: it is
// not told to queue for a slot it can never hold.
func TestRunSlot_AnEndedSlotIsNotLent(t *testing.T) {
	s := New(1, 1, 0)
	rs, end := admitWithSlot(t, s, "", "alice")
	rs.LendParked()
	end()
	if rs.Lent() || !rs.TryReclaim() || rs.Reclaim(context.Background()) != nil || rs.LendParked() {
		t.Error("an ended slot still counts as lent")
	}
	end()
	wantSlots(t, s, 0, 0, 0, 0)
}

// holdWithin is a Hold that waits at most d.
func holdWithin(rs *RunSlot, d time.Duration) (func(), error) {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	release, _, err := rs.Hold(ctx)
	return release, err
}

// Work beside a run that holds its slot is never refused, however many pieces
// of it ask at once and whatever else touches the slot.
func TestRunSlot_HoldsAtOnceUnderAHeldSlotAreAllServed(t *testing.T) {
	s := New(1, 8, 0)
	rs, end := admitWithSlot(t, s, "", "alice")
	defer end()
	first, waited, err := rs.Hold(context.Background())
	if err != nil || waited {
		t.Fatalf("Hold of a held slot: waited %v, %v", waited, err)
	}
	defer first()
	var wg sync.WaitGroup
	var refused atomic.Int64
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5000 {
				release, err := holdWithin(rs, 0)
				if err != nil {
					refused.Add(1)
					continue
				}
				release()
			}
		}()
	}
	for range 5000 {
		if rs.LendParked() || rs.Lend() || !rs.TryReclaim() {
			t.Error("the slot was lent under work that holds it")
			break
		}
	}
	wg.Wait()
	if n := refused.Load(); n != 0 {
		t.Errorf("%d of 20000 holds of a held slot refused", n)
	}
}

// Work beside a run whose slot is lent, for a person or for a lane, waits for
// one, gives up when its time is over, and leaves the counters as they were.
func TestRunSlot_HoldWaitsForALentSlotAsLongAsItsCtx(t *testing.T) {
	for name, lend := range map[string]func(*RunSlot) bool{"parked": (*RunSlot).LendParked, "lane": (*RunSlot).Lend} {
		t.Run(name, func(t *testing.T) {
			parked := 0
			if name == "parked" {
				parked = 1
			}
			s := New(1, 8, 0)
			rs, end := admitWithSlot(t, s, "", "alice")
			if !lend(rs) {
				t.Fatal("not lent")
			}
			_, endOther := admitWithSlot(t, s, "", "bob")
			if _, err := holdWithin(rs, 20*time.Millisecond); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("Hold with no slot free = %v, want its deadline", err)
			}
			wantSlots(t, s, 1, 0, 1, parked)

			type held struct {
				release func()
				waited  bool
				err     error
			}
			got := make(chan held, 2)
			for range 2 { // the second joins the first's wait
				go func() { r, w, err := rs.Hold(context.Background()); got <- held{r, w, err} }()
			}
			waitQueued(t, s, 1)
			wantSlots(t, s, 1, 1, 0, 0)
			endOther()
			for range 2 {
				h := <-got
				if h.err != nil || !h.waited {
					t.Fatalf("Hold that waited: waited %v, %v", h.waited, h.err)
				}
				defer h.release()
			}
			wantSlots(t, s, 1, 0, 0, 0)
			if rs.LendParked() {
				t.Error("lent under the work that waited for it")
			}
			end()
			wantSlots(t, s, 0, 0, 0, 0)
		})
	}
	if release, _, err := (*RunSlot)(nil).Hold(context.Background()); err != nil {
		t.Error("a run with no slot of its own was refused")
	} else {
		release()
	}
}

// Work that waits for a slot takes its user's turn: a freed slot goes to
// another user's woken run that waited before it.
func TestRunSlot_AHoldNeverOutranksAnotherUsersWokenRun(t *testing.T) {
	s := New(1, 8, 0)
	alice, endAlice := admitWithSlot(t, s, "", "alice")
	defer endAlice()
	alice.LendParked()
	bob, endBob := admitWithSlot(t, s, "", "bob")
	bob.LendParked()
	_, endCarol := admitWithSlot(t, s, "", "carol")
	order := make(chan string, 2)
	go func() { _ = bob.Reclaim(context.Background()); order <- "bob" }()
	waitQueued(t, s, 1)
	go func() {
		release, _, err := alice.Hold(context.Background())
		if err != nil {
			t.Error(err)
			return
		}
		defer release()
		order <- "alice"
	}()
	waitQueued(t, s, 2)
	endCarol()
	if who := <-order; who != "bob" {
		t.Fatalf("%s got the slot first, want bob", who)
	}
	endBob()
	if who := <-order; who != "alice" {
		t.Fatalf("%s got the second slot", who)
	}
}

// A run that wants its slot back while its program waits for it does not wait
// in the program's place: after a lane wait it is ahead of new runs as ever.
// The program shares the slot the run is given.
func TestRunSlot_TheRunsOwnReclaimDisplacesAHoldsWait(t *testing.T) {
	s := New(1, 8, 0)
	rs, end := admitWithSlot(t, s, "", "alice")
	defer end()
	rs.Lend()
	_, endOther := admitWithSlot(t, s, "", "bob")
	fresh := make(chan func(), 1)
	go func() {
		e, err := s.Admit(context.Background(), AdmitRequest{UserID: "carol"})
		if err != nil {
			t.Error(err)
		}
		fresh <- e
	}()
	waitQueued(t, s, 1)
	held := make(chan error, 1)
	go func() { _, _, err := rs.Hold(context.Background()); held <- err }()
	waitQueued(t, s, 2)
	reclaimed := make(chan error, 1)
	go func() { reclaimed <- rs.Reclaim(context.Background()) }()
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
		s.mu.Lock()
		n := len(s.admitted)
		s.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the run's own wait is not ahead of the new runs")
		}
	}
	wantSlots(t, s, 1, 2, 0, 0)
	endOther()
	if err := <-reclaimed; err != nil {
		t.Fatal(err)
	}
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	wantSlots(t, s, 1, 1, 0, 0)
	end()
	(<-fresh)()
	wantSlots(t, s, 0, 0, 0, 0)
}

// The waits for a slot of runs whose slot is lent for a lane count within
// maxParked: at the bound one is refused at once.
func TestRunSlot_AHoldIsRefusedAtTheBoundOnWaitingRuns(t *testing.T) {
	s := New(1, 8, 0)
	rs, end := admitWithSlot(t, s, "", "alice")
	defer end()
	rs.Lend()
	_, endOther := admitWithSlot(t, s, "", "bob")
	defer endOther()
	s.mu.Lock()
	s.parked = DefaultMaxParked
	s.mu.Unlock()
	if _, err := holdWithin(rs, time.Minute); !errors.Is(err, ErrSlotUnavailable) {
		t.Fatalf("Hold at the bound = %v, want ErrSlotUnavailable", err)
	}
	s.mu.Lock()
	s.parked = 0
	s.mu.Unlock()
	wantSlots(t, s, 1, 0, 1, 0)
}

// A run may end, be woken and have its program call all at once: no slot is
// lost or counted twice.
func TestRunSlot_HoldsReclaimsAndEndsLeaveNothingCounted(t *testing.T) {
	s := New(2, 1000, 0)
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rs := &RunSlot{}
			end, err := s.Admit(context.Background(), AdmitRequest{UserID: string(rune('a' + i%5)), Slot: rs})
			if err != nil {
				t.Error(err)
				return
			}
			var calls sync.WaitGroup
			for range 3 {
				calls.Add(1)
				go func() {
					defer calls.Done()
					for n := range 20 {
						if release, err := holdWithin(rs, time.Duration(n%4)*100*time.Microsecond); err == nil {
							release()
						}
					}
				}()
			}
			for n := range 40 {
				if n%2 == 0 {
					rs.LendParked()
				} else {
					rs.Lend()
				}
				if !rs.TryReclaim() {
					_ = rs.Reclaim(context.Background())
				}
			}
			rs.LendParked()
			if i%2 == 0 {
				calls.Wait()
			}
			end()
			calls.Wait()
		}()
	}
	wg.Wait()
	wantSlots(t, s, 0, 0, 0, 0)
}

// WithParkedCap moves the bound both ways while runs are parked: a lowered one
// takes nothing back, and 0 is the default.
func TestRunSlot_TheParkedBoundIsASetting(t *testing.T) {
	s := New(1, 1, 0).WithParkedCap(1)
	first, endFirst := admitWithSlot(t, s, "", "alice")
	defer endFirst()
	if !first.LendParked() {
		t.Fatal("the only place was refused")
	}
	second, endSecond := admitWithSlot(t, s, "", "bob")
	defer endSecond()
	if second.LendParked() {
		t.Fatal("lent past a bound of 1")
	}
	if st := s.Stats(); st.ParkedPlaces != 1 || st.ParkedMax != 1 {
		t.Errorf("stats = %d of %d places, want 1 of 1", st.ParkedPlaces, st.ParkedMax)
	}
	s.WithParkedCap(2)
	if !second.LendParked() {
		t.Fatal("refused after the bound was raised to 2")
	}
	s.WithParkedCap(1)
	if !first.Lent() || !second.Lent() {
		t.Error("lowering the bound took a slot back")
	}
	if s.WithParkedCap(0); s.Stats().ParkedMax != DefaultMaxParked {
		t.Errorf("a bound of 0 = %d, want the default", s.Stats().ParkedMax)
	}
}
