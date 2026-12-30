package channellisten

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// heldStore holds the first read that finds messages after arm, once it has
// them and before the pump does: the moment between a pass choosing its
// channels and offering what it read.
type heldStore struct {
	Store
	armed   atomic.Bool
	holding chan struct{} // closed once a read is held
	release chan struct{} // closed by the test to let it go on
}

func holdReads(st Store) *heldStore {
	return &heldStore{Store: st, holding: make(chan struct{}), release: make(chan struct{})}
}

func (s *heldStore) ChannelReadAs(ctx context.Context, key store.ChannelCursorKey, from string, limit int) ([]store.ChannelMessage, string, error) {
	msgs, next, err := s.Store.ChannelReadAs(ctx, key, from, limit)
	if len(msgs) > 0 && s.armed.CompareAndSwap(true, false) {
		close(s.holding)
		<-s.release
	}
	return msgs, next, err
}

func (s *heldStore) waitHeld(t *testing.T) {
	t.Helper()
	select {
	case <-s.holding:
	case <-time.After(10 * time.Second):
		t.Fatal("the pump never read the message")
	}
}

// A batch the pump was reading when the run unlistened is not offered. The
// cursor stays before it and a waking batch's place in the wake bound comes
// back, so a later listen gets the message.
func TestPump_UnlistenDuringAReadOffersNothing(t *testing.T) {
	for _, parked := range []bool{false, true} {
		t.Run(fmt.Sprintf("parked=%v", parked), func(t *testing.T) {
			h := newHarness(t)
			h.parked.Store(parked)
			held := holdReads(h.st)
			ch := appEvents
			ch.Wake = true
			p := h.pump("r1", func(o *Options) { o.Store = held; o.MaxWakesPerMinute = 1 })
			if err := p.Listen(context.Background(), ch, FromNow); err != nil {
				t.Fatal(err)
			}
			held.armed.Store(true)
			h.publish(ch, `{"n":1}`)
			held.waitHeld(t)
			if !p.Unlisten(ch.Name) {
				t.Fatal("Unlisten reported the channel was not listened to")
			}
			close(held.release)
			h.mustNotOffer(150 * time.Millisecond)

			if err := p.Listen(context.Background(), ch, FromStored); err != nil {
				t.Fatal(err)
			}
			if got := payloads(h.mustOffer()); len(got) != 1 || got[0] != `{"n":1}` {
				t.Fatalf("after listening again, payloads = %v, want the message the run never saw", got)
			}
		})
	}
}

// A name that came to stand for another channel while the old one was being
// read brings only the new channel's messages.
func TestPump_ReplacingAChannelDuringAReadOffersOnlyTheNewOne(t *testing.T) {
	h := newHarness(t)
	held := holdReads(h.st)
	p := h.pump("r1", func(o *Options) { o.Store = held })
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	held.armed.Store(true)
	h.publish(appEvents, `{"from":"old"}`)
	held.waitHeld(t)
	replacement := appEvents
	replacement.Stored = "app/events-2"
	if err := p.Listen(context.Background(), replacement, FromNow); err != nil {
		t.Fatal(err)
	}
	h.publish(replacement, `{"from":"new"}`)
	close(held.release)
	if got := payloads(h.mustOffer()); len(got) != 1 || got[0] != `{"from":"new"}` {
		t.Fatalf("payloads = %v, want only the new channel's message", got)
	}
}

// Backlog leaves out a channel unlistened while it was being read.
func TestPump_UnlistenDuringABacklogReadLeavesItOut(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true) // the pump itself reads nothing: the channel does not wake
	held := holdReads(h.st)
	p := h.pump("r1", func(o *Options) { o.Store = held })
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	held.armed.Store(true)
	h.publish(appEvents, `{"n":1}`)
	got := make(chan []steer.Message, 1)
	go func() { got <- p.Backlog(context.Background()) }()
	held.waitHeld(t)
	p.Unlisten(appEvents.Name)
	close(held.release)
	if out := <-got; len(out) != 0 {
		t.Fatalf("backlog = %+v, want nothing from a channel the run left", out[0].Channel)
	}
}

// A listen again from now, while the batch read before the unlisten is still
// held, skips that batch: it is not taken back as if it had been offered.
func TestPump_ListenAgainFromNowDuringAReadSkipsTheOldBatch(t *testing.T) {
	h := newHarness(t)
	held := holdReads(h.st)
	p := h.pump("r1", func(o *Options) { o.Store = held })
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	held.armed.Store(true)
	h.publish(appEvents, `{"n":1}`)
	held.waitHeld(t)
	p.Unlisten(appEvents.Name)
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	close(held.release)
	h.mustNotOffer(150 * time.Millisecond)

	h.publish(appEvents, `{"n":2}`)
	if got := payloads(h.mustOffer()); len(got) != 1 || got[0] != `{"n":2}` {
		t.Fatalf("payloads = %v, want only what was published after listening again", got)
	}
}

// A listen again while a backlog read is held does not wait for that read,
// and the message comes once: from the pump, not from the backlog too.
func TestPump_ListenAgainDuringABacklogReadOffersTheMessageOnce(t *testing.T) {
	h := newHarness(t)
	h.parked.Store(true) // the pump itself reads nothing: the channel does not wake
	held := holdReads(h.st)
	p := h.pump("r1", func(o *Options) { o.Store = held })
	if err := p.Listen(context.Background(), appEvents, FromNow); err != nil {
		t.Fatal(err)
	}
	held.armed.Store(true)
	h.publish(appEvents, `{"n":1}`)
	got := make(chan []steer.Message, 1)
	go func() { got <- p.Backlog(context.Background()) }()
	held.waitHeld(t)
	p.Unlisten(appEvents.Name)
	h.parked.Store(false)
	if err := p.Listen(context.Background(), appEvents, FromStored); err != nil {
		t.Fatal(err)
	}
	m, ok := h.next(2 * time.Second)
	close(held.release)
	if out := <-got; len(out) != 0 {
		t.Fatalf("backlog = %+v, want nothing from the listen that ended", out[0].Channel)
	}
	if !ok {
		t.Fatal("the new listen waited for the old read")
	}
	if pl := payloads(m); len(pl) != 1 || pl[0] != `{"n":1}` {
		t.Fatalf("payloads = %v", pl)
	}
}
