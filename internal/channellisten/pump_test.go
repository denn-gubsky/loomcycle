package channellisten

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/store/teststore"
)

type harness struct {
	t      *testing.T
	st     store.Store
	bus    *channels.Bus
	offers chan steer.Message
	parked atomic.Bool
	paused atomic.Bool
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	st, err := teststore.Open(t, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &harness{t: t, st: st, bus: channels.NewBus(), offers: make(chan steer.Message, 16)}
}

var appEvents = Channel{Name: "app/events", Stored: "app/events", TenantID: "t1", Scope: store.MemoryScopeUser, ScopeID: "alice"}

func (h *harness) pump(runID string, mod func(*Options)) *Pump {
	o := Options{
		RunID: runID, Store: h.st, Bus: h.bus,
		Offer: func(m steer.Message) bool {
			select {
			case h.offers <- m:
				return true
			default:
				return false
			}
		},
		Parked: h.parked.Load, Paused: h.paused.Load,
		Retry: 20 * time.Millisecond, Poll: time.Second,
	}
	if mod != nil {
		mod(&o)
	}
	p := New(o)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { p.Run(ctx); close(done) }()
	h.t.Cleanup(func() { cancel(); <-done })
	return p
}

func (h *harness) publish(ch Channel, payload string) {
	h.t.Helper()
	if _, _, err := h.st.ChannelPublish(context.Background(), store.ChannelMessage{
		Channel: ch.Stored, TenantID: ch.TenantID, Scope: ch.Scope, ScopeID: ch.ScopeID,
		Payload: json.RawMessage(payload), PublishedByUserID: "bob",
	}, 0); err != nil {
		h.t.Fatal(err)
	}
	time.Sleep(2 * time.Millisecond) // distinct visible_at, so the order is the publish order
	h.bus.Notify(ch.Stored)
}

func (h *harness) next(within time.Duration) (steer.Message, bool) {
	select {
	case m := <-h.offers:
		return m, true
	case <-time.After(within):
		return steer.Message{}, false
	}
}

func (h *harness) mustOffer() steer.Message {
	h.t.Helper()
	m, ok := h.next(2 * time.Second)
	if !ok {
		h.t.Fatal("no delivery was offered")
	}
	return m
}

func (h *harness) mustNotOffer(within time.Duration) {
	h.t.Helper()
	if m, ok := h.next(within); ok {
		h.t.Fatalf("a delivery was offered: %+v", m.Channel)
	}
}

func payloads(m steer.Message) []string {
	var out []string
	for _, it := range m.Channel.Messages {
		out = append(out, teststore.CanonicalJSON(it.Payload))
	}
	return out
}

// A listen from now skips what the channel held; a new message is offered,
// fenced as a channel delivery with its publisher, and the cursor moves only
// when the run records it.
func TestPump_ListensFromNowAndCommitsOnlyWhatTheRunRecorded(t *testing.T) {
	h := newHarness(t)
	h.publish(appEvents, `{"old":1}`)
	p := h.pump("r1", nil)
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	h.mustNotOffer(100 * time.Millisecond)

	h.publish(appEvents, `{"n":1}`)
	m := h.mustOffer()
	if !m.IsChannel() || m.Channel.Channel != "app/events" || m.Channel.Messages[0].Publisher != "bob" {
		t.Fatalf("delivery = %+v", m.Channel)
	}
	if got := payloads(m); len(got) != 1 || got[0] != `{"n":1}` {
		t.Fatalf("payloads = %v", got)
	}
	// Refused: offered again, the same message.
	m.SettleChannel(false)
	again := h.mustOffer()
	if got := payloads(again); len(got) != 1 || got[0] != `{"n":1}` {
		t.Fatalf("after a refusal, payloads = %v, want the same message again", got)
	}
	again.SettleChannel(true)
	h.mustNotOffer(100 * time.Millisecond)

	h.publish(appEvents, `{"n":2}`)
	if got := payloads(h.mustOffer()); len(got) != 1 || got[0] != `{"n":2}` {
		t.Fatalf("after a commit, payloads = %v, want only the next message", got)
	}
}

// One batch per channel at a time: what arrives meanwhile waits for the
// settle, and then comes as the next batch.
func TestPump_OffersOneBatchPerChannelAtATime(t *testing.T) {
	h := newHarness(t)
	p := h.pump("r1", nil)
	if err := p.Listen(context.Background(), appEvents, FromOldest); err != nil {
		t.Fatal(err)
	}
	h.publish(appEvents, `{"n":1}`)
	first := h.mustOffer()
	h.publish(appEvents, `{"n":2}`)
	h.mustNotOffer(100 * time.Millisecond)
	first.SettleChannel(true)
	if got := payloads(h.mustOffer()); len(got) != 1 || got[0] != `{"n":2}` {
		t.Fatalf("second batch = %v", got)
	}
}

// Two runs listening to one channel each get every message (RFC HL §1.1).
func TestPump_TwoListenersEachGetEveryMessage(t *testing.T) {
	h := newHarness(t)
	h2 := &harness{t: t, st: h.st, bus: h.bus, offers: make(chan steer.Message, 16)}
	for _, x := range []struct {
		h  *harness
		id string
	}{{h, "r1"}, {h2, "r2"}} {
		if err := x.h.pump(x.id, nil).Listen(context.Background(), appEvents, FromNow); err != nil {
			t.Fatal(err)
		}
	}
	h.publish(appEvents, `{"n":1}`)
	for _, x := range []*harness{h, h2} {
		m := x.mustOffer()
		if got := payloads(m); len(got) != 1 || got[0] != `{"n":1}` {
			t.Fatalf("payloads = %v", got)
		}
		m.SettleChannel(true)
	}
}

// While the run is parked, a channel without wake is not offered: its
// messages come with the next turn (Backlog).
func TestPump_ParkedOffersOnlyWakingChannels(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	quiet := appEvents
	loud := Channel{Name: "app/alerts", Stored: "app/alerts", TenantID: "t1", Scope: store.MemoryScopeUser, ScopeID: "alice", Wake: true}
	p := h.pump("r1", nil)
	for _, ch := range []Channel{quiet, loud} {
		if err := p.Listen(context.Background(), ch, FromNow); err != nil {
			t.Fatal(err)
		}
	}
	h.publish(quiet, `{"q":1}`)
	h.mustNotOffer(150 * time.Millisecond)

	h.publish(loud, `{"l":1}`)
	m := h.mustOffer()
	if m.Channel.Channel != "app/alerts" || !m.Channel.Wake {
		t.Fatalf("a parked run was offered %+v, want the waking channel", m.Channel)
	}
	m.SettleChannel(true)

	backlog := p.Backlog(context.Background())
	if len(backlog) != 1 || backlog[0].Channel.Channel != "app/events" || payloads(backlog[0])[0] != `{"q":1}` {
		t.Fatalf("backlog = %+v, want the quiet channel's message", backlog)
	}
	backlog[0].SettleChannel(true)
	if again := p.Backlog(context.Background()); len(again) != 0 {
		t.Fatalf("a recorded backlog came again: %+v", again)
	}
}

// The wake bound holds a parked run's waking deliveries back; the run's
// next turn still brings them.
func TestPump_TheWakeBoundHoldsWakesBack(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	var wakes atomic.Int32
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) {
		o.MaxWakesPerMinute = 1
		o.OnWake = func(Channel, int) { wakes.Add(1) }
	})
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(loud, `{"n":1}`)
	h.mustOffer().SettleChannel(true)
	if wakes.Load() != 1 {
		t.Fatalf("wakes = %d, want 1", wakes.Load())
	}
	h.publish(loud, `{"n":2}`)
	h.mustNotOffer(200 * time.Millisecond)
	if got := p.Backlog(context.Background()); len(got) != 1 || payloads(got[0])[0] != `{"n":2}` {
		t.Fatalf("backlog = %+v, want the held-back message", got)
	}
}

// A refused wake (a run held for review is parked too) does not count
// against the bound.
func TestPump_ARefusedWakeIsNoWake(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	var wakes atomic.Int32
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) {
		o.MaxWakesPerMinute = 1
		o.OnWake = func(Channel, int) { wakes.Add(1) }
	})
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(loud, `{"n":1}`)
	for i := 0; i < 3; i++ {
		h.mustOffer().SettleChannel(false)
	}
	h.mustOffer().SettleChannel(true)
	if wakes.Load() != 1 {
		t.Fatalf("wakes = %d, want 1: refusals counted", wakes.Load())
	}
}

// A spent budget keeps a parked run asleep.
func TestPump_ASpentBudgetKeepsTheRunParked(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) { o.WakeAllowed = func() error { return errors.New("over budget") } })
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(loud, `{"n":1}`)
	h.mustNotOffer(200 * time.Millisecond)
}

// Nothing is offered while the runtime is paused, and an unlistened channel
// is offered no more.
func TestPump_PausedAndUnlistenedOfferNothing(t *testing.T) {
	h := newHarness(t)
	h.paused.Store(true)
	p := h.pump("r1", nil)
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(appEvents, `{"n":1}`)
	h.mustNotOffer(150 * time.Millisecond)
	h.paused.Store(false)
	p.Kick()
	h.mustOffer().SettleChannel(true)

	if !p.Unlisten("app/events") {
		t.Fatal("Unlisten reported the channel was not listened to")
	}
	h.publish(appEvents, `{"n":2}`)
	h.mustNotOffer(150 * time.Millisecond)
}

// A run listens to at most MaxPerRun channels; listening again to one only
// changes its wake.
func TestPump_ListenIsBoundedAndIdempotent(t *testing.T) {
	h := newHarness(t)
	p := h.pump("r1", func(o *Options) { o.MaxPerRun = 1 })
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	loud := appEvents
	loud.Wake = true
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatalf("listening again: %v", err)
	}
	if got := p.Listening(); len(got) != 1 || !got[0].Wake {
		t.Fatalf("listening = %+v, want the one channel, now waking", got)
	}
	other := Channel{Name: "b", Stored: "b", TenantID: "t1", Scope: store.MemoryScopeUser, ScopeID: "alice"}
	if err := p.Listen(context.Background(), other, FromNow); !errors.Is(err, ErrLimit) {
		t.Fatalf("a second channel: err = %v, want ErrLimit", err)
	}
}

// A workspace's own channel does not count against MaxPerRun and is never
// refused by it (RFC HL B5); an ordinary channel still is, whatever
// workspace channels the run listens to.
func TestPump_WorkspaceChannelsAreNotBoundedByMaxPerRun(t *testing.T) {
	h := newHarness(t)
	p := h.pump("r1", func(o *Options) { o.MaxPerRun = 1 })
	ws := func(name string) Channel {
		return Channel{Name: "@sim/" + name, Stored: "_ws/ws_1/" + name, TenantID: "t1", Scope: store.MemoryScopeTenant}
	}
	for _, name := range []string{"done", "progress", "_runtime"} {
		if err := p.Listen(context.Background(), ws(name), FromNow); err != nil {
			t.Fatalf("workspace channel %s: %v", name, err)
		}
	}
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatalf("the one ordinary channel MaxPerRun allows: %v", err)
	}
	other := Channel{Name: "b", Stored: "b", TenantID: "t1", Scope: store.MemoryScopeUser, ScopeID: "alice"}
	if err := p.Listen(context.Background(), other, FromNow); !errors.Is(err, ErrLimit) {
		t.Fatalf("a second ordinary channel: err = %v, want ErrLimit", err)
	}
	if err := p.Listen(context.Background(), ws("more"), FromNow); err != nil {
		t.Fatalf("a workspace channel past the bound: %v", err)
	}
}

func TestChannel_BoundedIsReadFromTheStoredName(t *testing.T) {
	for stored, want := range map[string]bool{
		"app/events": true, "_team/t1/x": true, "ws/x": true,
		"_ws/ws_1/done": false, "_ws/ws_1/_runtime": false,
	} {
		if got := (Channel{Name: "@sim/x", Stored: stored}).Bounded(); got != want {
			t.Errorf("Stored %q: Bounded = %v, want %v", stored, got, want)
		}
	}
}

// A name listened to again for another stored channel (the workspace was
// opened again under its name) reads the new one, not the old.
func TestPump_ListenUnderTheSameNameForAnotherChannelMovesIt(t *testing.T) {
	h := newHarness(t)
	p := h.pump("r1", nil)
	old := Channel{Name: "@sim/done", Stored: "_ws/ws_1/done", TenantID: "t1", Scope: store.MemoryScopeTenant, Wake: true}
	cur := old
	cur.Stored = "_ws/ws_2/done"
	for _, ch := range []Channel{old, cur} {
		if err := p.Listen(context.Background(), ch, FromOldest); err != nil {
			t.Fatal(err)
		}
	}
	if got := p.Listening(); len(got) != 1 || got[0].Stored != cur.Stored {
		t.Fatalf("listening = %+v, want only %s", got, cur.Stored)
	}
	h.publish(old, `{"from":"old"}`)
	h.mustNotOffer(150 * time.Millisecond)
	h.publish(cur, `{"from":"new"}`)
	if got := payloads(h.mustOffer()); len(got) != 1 || got[0] != `{"from":"new"}` {
		t.Fatalf("payloads = %v, want the new channel's message", got)
	}
}

// A resumed run goes on from its stored cursor: what arrived while it was
// away is delivered, what it recorded is not.
func TestPump_AResumedListenGoesOnFromTheStoredCursor(t *testing.T) {
	h := newHarness(t)
	p := h.pump("r1", nil)
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(appEvents, `{"n":1}`)
	h.mustOffer().SettleChannel(true)
	h.publish(appEvents, `{"n":2}`)
	_ = h.mustOffer() // offered, never settled: the replica went away

	h2 := &harness{t: t, st: h.st, bus: h.bus, offers: make(chan steer.Message, 16)}
	p2 := h2.pump("r1", nil)
	if err := p2.Listen(context.Background(), appEvents, FromStored); err != nil {
		t.Fatal(err)
	}
	if got := payloads(h2.mustOffer()); len(got) != 1 || got[0] != `{"n":2}` {
		t.Fatalf("after the resume, payloads = %v, want the unsettled message once", got)
	}
}

// Waking offers made before any is settled hold their places in the bound:
// several waking channels cannot pass it together.
func TestPump_UnsettledWakesHoldTheirPlacesInTheBound(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	p := h.pump("r1", func(o *Options) { o.MaxWakesPerMinute = 1 })
	for _, name := range []string{"a", "b", "c"} {
		ch := Channel{Name: name, Stored: name, TenantID: "t1", Scope: store.MemoryScopeUser, ScopeID: "alice", Wake: true}
		if err := p.Listen(context.Background(), ch, FromNow); err != nil {
			t.Fatal(err)
		}
		h.publish(ch, `{"n":1}`)
	}
	first := h.mustOffer()
	h.mustNotOffer(200 * time.Millisecond)
	// A refusal gives the place back; the next waking delivery may take it.
	first.SettleChannel(false)
	h.mustOffer().SettleChannel(true)
	h.mustNotOffer(200 * time.Millisecond)
}

// An unlisten while a batch is in flight, then a listen again before it
// settles, does not read the batch a second time: the channel comes back
// still in flight, and the next batch follows only once the first settles.
func TestPump_ListenAgainWithABatchInFlightDoesNotOfferItTwice(t *testing.T) {
	h := newHarness(t)
	p := h.pump("r1", nil)
	ctx := context.Background()
	if err := p.Listen(ctx, appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(appEvents, `{"n":1}`)
	first := h.mustOffer()

	p.Unlisten(appEvents.Name)
	if err := p.Listen(ctx, appEvents, FromStored); err != nil {
		t.Fatal(err)
	}
	p.Kick()
	h.mustNotOffer(150 * time.Millisecond)

	first.SettleChannel(true)
	h.publish(appEvents, `{"n":2}`)
	if got := payloads(h.mustOffer()); len(got) != 1 || got[0] != `{"n":2}` {
		t.Fatalf("after the first batch settled, payloads = %v, want only the next message", got)
	}
}

// H-N1: a program cannot drive a parked run without end. After
// MaxWakesPerOwnerTurn wakes since the operator's last turn, waking messages
// wait in their channel (they come with the next turn), the run is told once,
// and the operator's turn starts the count again.
func TestPump_TheOwnerTurnCeilingHoldsWakesUntilTheOperatorsTurn(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	const ceiling = 100
	var told atomic.Int32
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) {
		o.MaxWakesPerMinute = 0 // only the ceiling bounds this test
		o.MaxWakesPerOwnerTurn = ceiling
		o.OnWakeCeiling = func() { told.Add(1) }
	})
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	// Each of the first ceiling wakes is offered (mustOffer waits up to 2 s,
	// so a slow runner does not end the count early); the next 50 are not.
	for i := 0; i < ceiling; i++ {
		h.publish(loud, `{"n":1}`)
		h.mustOffer().SettleChannel(true)
	}
	for i := 0; i < 50; i++ {
		h.publish(loud, `{"n":1}`)
	}
	h.mustNotOffer(300 * time.Millisecond)
	if n := told.Load(); n != 1 {
		t.Errorf("the run was told %d times, want once", n)
	}
	// The operator's turn takes what waited, as its backlog.
	got := p.Backlog(context.Background())
	if len(got) != 1 {
		t.Fatalf("backlog = %d deliveries, want the held messages to wait in the channel", len(got))
	}
	got[0].SettleChannel(true)
	p.OwnerTurn()
	h.publish(loud, `{"n":2}`)
	h.mustOffer().SettleChannel(true)
}

// RFC IA: with no OwnerWakes hook the pump counts its own wakes against
// MaxWakesPerOwnerTurn and tells OnWakeCeiling, exactly as before the hook.
func TestPump_NilOwnerWakeHookCountsAsBefore(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	const ceiling = 3
	var told atomic.Int32
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) {
		o.MaxWakesPerMinute = 0
		o.MaxWakesPerOwnerTurn = ceiling
		o.OnWakeCeiling = func() { told.Add(1) }
		o.OwnerWakes = nil
	})
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < ceiling; i++ {
		h.publish(loud, `{"n":1}`)
		h.mustOffer().SettleChannel(true)
	}
	h.publish(loud, `{"n":1}`)
	h.mustNotOffer(300 * time.Millisecond)
	if n := told.Load(); n != 1 {
		t.Errorf("OnWakeCeiling told %d times, want once", n)
	}
}

// sharedWakes is an OwnerWakes a test fills: limit places, counted across
// every source that takes from it.
type sharedWakes struct {
	mu                     sync.Mutex
	limit, taken, reserved int
	asks                   int // ReserveWake calls
}

func (s *sharedWakes) ReserveWake() WakeReservation {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asks++
	switch {
	case s.taken+s.reserved < s.limit:
		s.reserved++
		return WakeReserved
	case s.taken < s.limit:
		return WakePending
	}
	return WakeAtCeiling
}

func (s *sharedWakes) SettleWake(taken bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reserved--
	if taken {
		s.taken++
	}
}

func (s *sharedWakes) counts() (taken, reserved int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.taken, s.reserved
}

// RFC IA: with an OwnerWakes hook the pump's wakes are counted in it and
// bounded by it, not by MaxWakesPerOwnerTurn: wakes another source took
// leave the pump fewer, and an untaken delivery gives its place back.
func TestPump_OwnerWakeHookIsTheCeiling(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	shared := &sharedWakes{limit: 3, taken: 1} // one wake another source took
	var told atomic.Int32
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) {
		o.MaxWakesPerMinute = 0
		o.MaxWakesPerOwnerTurn = 100 // not the bound: the hook is
		o.OnWakeCeiling = func() { told.Add(1) }
		o.OwnerWakes = shared
	})
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(loud, `{"n":1}`)
	h.mustOffer().SettleChannel(false) // not taken: its place comes back
	if taken, reserved := shared.counts(); taken != 1 || reserved != 0 {
		t.Fatalf("after an untaken wake: taken %d reserved %d, want 1 and 0", taken, reserved)
	}
	h.publish(loud, `{"n":2}`)
	h.mustOffer().SettleChannel(true) // the untaken message rides with it
	h.publish(loud, `{"n":3}`)
	h.mustOffer().SettleChannel(true)
	h.publish(loud, `{"n":4}`)
	h.mustNotOffer(300 * time.Millisecond)
	if taken, _ := shared.counts(); taken != 3 {
		t.Errorf("taken = %d, want the shared limit 3", taken)
	}
	if n := told.Load(); n != 0 {
		t.Errorf("OnWakeCeiling told %d times with a hook, want 0: the hook's owner tells", n)
	}
	// The owner resets the shared count at the operator's turn; OwnerTurn
	// then offers what the ceiling held back at once.
	shared.mu.Lock()
	shared.taken = 0
	shared.mu.Unlock()
	p.OwnerTurn()
	h.mustOffer().SettleChannel(true)
}

// RFC IA: a parked pump polling a waking channel with nothing in it holds no
// place under the shared ceiling, so it cannot refuse a background child's
// end wake that comes while it reads.
func TestPump_AnEmptyChannelHoldsNoWakePlace(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true)
	shared := &sharedWakes{limit: 3}
	loud := appEvents
	loud.Wake = true
	p := h.pump("r1", func(o *Options) {
		o.MaxWakesPerMinute = 0
		o.Poll = 10 * time.Millisecond
		o.OwnerWakes = shared
	})
	if err := p.Listen(context.Background(), loud, FromNow); err != nil {
		t.Fatal(err)
	}
	h.mustNotOffer(200 * time.Millisecond)
	shared.mu.Lock()
	asks := shared.asks
	shared.mu.Unlock()
	if asks != 0 {
		t.Errorf("the pump asked for a wake place %d times with nothing to deliver, want 0", asks)
	}
	h.publish(loud, `{"n":1}`)
	h.mustOffer().SettleChannel(true)
	if taken, reserved := shared.counts(); taken != 1 || reserved != 0 {
		t.Errorf("after one delivered wake: taken %d reserved %d, want 1 and 0", taken, reserved)
	}
}

// RFC IH D10, D20: what a surface's people do while the run is busy comes in
// one turn, up to 20 events, not one turn each; any other channel keeps its
// own batch.
func TestChannelListen_SharedSurfaceWakesCoalesced(t *testing.T) {
	h := newHarness(t)
	p := h.pump("r1", nil)
	events := Channel{Name: "@board/events", Stored: "_ws/ws_1/events", TenantID: "t1", Scope: store.MemoryScopeTenant, Wake: true}
	if err := p.Listen(context.Background(), events, FromNow); err != nil {
		t.Fatal(err)
	}
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(events, `{"n":0}`)
	first := h.mustOffer() // the run is busy with it
	for i := 1; i <= 25; i++ {
		h.publish(events, `{"n":1}`)
	}
	first.SettleChannel(true)
	if got := len(h.mustOffer().Channel.Messages); got != SurfaceEventsBatch {
		t.Fatalf("the surface's next turn carries %d events, want %d", got, SurfaceEventsBatch)
	}
	h.publish(appEvents, `{"n":0}`)
	busy := h.mustOffer()
	for i := 1; i <= 20; i++ {
		h.publish(appEvents, `{"n":1}`)
	}
	busy.SettleChannel(true)
	if got := len(h.mustOffer().Channel.Messages); got != 16 {
		t.Fatalf("another channel's batch carries %d, want its own 16", got)
	}
}
