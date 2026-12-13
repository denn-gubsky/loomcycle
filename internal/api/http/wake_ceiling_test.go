package http

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/channellisten"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/limits"
	"github.com/denn-gubsky/loomcycle/internal/steer"
)

// takeChannelWake takes one channel wake from the ceiling the way the pump
// does: a reservation settled as taken.
func takeChannelWake(t *testing.T, c channellisten.OwnerWakes) {
	t.Helper()
	if got := c.ReserveWake(); got != channellisten.WakeReserved {
		t.Fatalf("a channel wake under the ceiling was refused: %v", got)
	}
	c.SettleWake(true)
}

// RFC IA: channel and child-end wakes count against ONE ceiling since the
// operator's last turn, so together they cannot pass it; the operator's turn
// starts both again.
func TestWakeCeiling_ChannelAndChildWakesShareOneCount(t *testing.T) {
	if config.ChannelListenMaxWakesPerOwnerTurn != 100 {
		t.Fatalf("the ceiling is %d; this test splits 100", config.ChannelListenMaxWakesPerOwnerTurn)
	}
	ctx, cancel := context.WithCancel(context.Background())
	l := newListenServer(t, true).srv.newRunListener(ctx, "r1", "", "alice", false, nil)
	t.Cleanup(func() { cancel(); joinPump(t, l) })
	if l.pump == nil {
		t.Fatal("channel_listen is on and the listener has no pump")
	}
	gate := l.childWakeGate()
	for i := 0; i < 60; i++ {
		takeChannelWake(t, l.ceiling)
	}
	for i := 0; i < 40; i++ {
		if err := gate(ctx, []string{"r_c"}); err != nil {
			t.Fatalf("child wake %d refused under the ceiling: %v", i+1, err)
		}
	}
	if err := gate(ctx, []string{"r_c"}); !errors.Is(err, errWakeCeiling) {
		t.Errorf("the 101st wake (a child's) = %v, want the ceiling", err)
	}
	if got := l.ceiling.ReserveWake(); got != channellisten.WakeAtCeiling {
		t.Errorf("the 101st wake (a channel's) = %v, want WakeAtCeiling", got)
	}
	// An operator turn, through the hook the loop calls, lifts it for both.
	l.withOwnerTurn(nil)(steer.Message{Text: "back"})
	if err := gate(ctx, []string{"r_c"}); err != nil {
		t.Errorf("a child wake after the operator's turn = %v, want allowed", err)
	}
	takeChannelWake(t, l.ceiling)
}

// RFC IA: with channel_listen and workspace.link off there is no pump, and
// child-end wakes are still bounded by the ceiling.
func TestWakeCeiling_ChildWakeBoundedWithoutListener(t *testing.T) {
	ctx := context.Background()
	l := newListenServer(t, false).srv.newRunListener(ctx, "r1", "", "alice", false, nil)
	if l.pump != nil {
		t.Fatal("channel_listen is off and the listener has a pump")
	}
	gate := l.childWakeGate()
	if gate == nil {
		t.Fatal("a top-level run without a pump has no child wake gate")
	}
	for i := 0; i < config.ChannelListenMaxWakesPerOwnerTurn; i++ {
		if err := gate(ctx, []string{"r_c"}); err != nil {
			t.Fatalf("child wake %d refused under the ceiling: %v", i+1, err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := gate(ctx, []string{"r_c"}); !errors.Is(err, errWakeCeiling) {
			t.Fatalf("a wake past the ceiling = %v, want refused", err)
		}
	}
	l.withOwnerTurn(nil)(steer.Message{Text: "back"})
	if err := gate(ctx, []string{"r_c"}); err != nil {
		t.Errorf("a child wake after the operator's turn = %v, want allowed", err)
	}
}

// A run without a listener (a resumed sub-run) has no gate: the wake is off.
func TestChildWake_NoListenerNoGate(t *testing.T) {
	var l *runListener
	if l.childWakeGate() != nil {
		t.Error("a nil listener returned a child wake gate")
	}
}

// RFC IA: a child-end wake is a model call; over the hard token budget it
// is refused, and the refused wake does not take a place under the ceiling.
func TestChildWake_RefusedOverHardBudget(t *testing.T) {
	ls := newListenServer(t, false)
	seedBudget(t, ls.st, 1000, 1000)
	ls.srv.limits = limits.New(ls.st)
	if err := ls.srv.SeedLimits(context.Background()); err != nil {
		t.Fatal(err)
	}
	l := ls.srv.newRunListener(context.Background(), "r1", "acme", "alice", false, nil)
	if err := l.childWakeGate()(context.Background(), []string{"r_c"}); err == nil || errors.Is(err, errWakeCeiling) {
		t.Fatalf("a child wake over the hard budget = %v, want the budget's refusal", err)
	}
	l.ceiling.mu.Lock()
	taken := l.ceiling.taken
	l.ceiling.mu.Unlock()
	if taken != 0 {
		t.Errorf("a refused wake took %d places under the ceiling, want 0", taken)
	}
}

// RFC IA: an allowed child-end wake is audited as child_wake, naming the run
// and the children whose end woke it.
func TestChildWake_Audited(t *testing.T) {
	ls := newListenServer(t, false)
	sink := &recordingSink{}
	ls.srv.tokenAudit = sink
	l := ls.srv.newRunListener(context.Background(), "r1", "acme", "alice", false, nil)
	if err := l.childWakeGate()(context.Background(), []string{"r_c1", "r_c2"}); err != nil {
		t.Fatal(err)
	}
	if len(sink.events) != 1 {
		t.Fatalf("audit events = %+v, want one", sink.events)
	}
	ev := sink.events[0]
	if ev.Action != "child_wake" || ev.TargetTenant != "acme" || ev.ChildWakeRunID != "r1" ||
		strings.Join(ev.ChildWakeChildRunIDs, ",") != "r_c1,r_c2" || ev.TargetName != "run:r1" {
		t.Errorf("audit = %+v, want child_wake for r1 naming r_c1 and r_c2", ev)
	}
	// A refused wake is not audited.
	sink.events = nil
	for i := 0; i < config.ChannelListenMaxWakesPerOwnerTurn; i++ {
		_ = l.childWakeGate()(context.Background(), []string{"r_c"})
	}
	sink.events = nil
	if err := l.childWakeGate()(context.Background(), []string{"r_c"}); err == nil {
		t.Fatal("the wake past the ceiling was allowed")
	}
	if len(sink.events) != 0 {
		t.Errorf("a refused wake was audited: %+v", sink.events)
	}
}

// RFC IA, through the real pump: child wakes that fill the run's ceiling hold
// back a channel wake too, and the operator's turn lets it through. The pump's
// own count is gone; a pump still counting alone would deliver here.
func TestWakeCeiling_ChildWakesHoldBackTheChannelPump(t *testing.T) {
	h := newListenServer(t, true)
	ctx, cancel := context.WithCancel(context.Background())
	queue, unregister := h.srv.steerReg.Register(steer.Entry{RunID: "r1"})
	defer unregister()
	h.srv.steerReg.SetParked("r1", true)
	l := h.srv.newRunListener(ctx, "r1", "", "alice", false, nil)
	t.Cleanup(func() { cancel(); joinPump(t, l) })
	row := channelListenRow{Channel: "app/events", Stored: "app/events", Scope: "tenant", Wake: true}
	if err := l.pump.Listen(ctx, row.pumpChannel(), channellisten.FromStored); err != nil {
		t.Fatal(err)
	}
	gate := l.childWakeGate()
	for i := 0; i < config.ChannelListenMaxWakesPerOwnerTurn; i++ {
		if err := gate(ctx, []string{"r_c"}); err != nil {
			t.Fatalf("child wake %d refused: %v", i+1, err)
		}
	}
	h.publish(t, `{"guess":"owl"}`)
	select {
	case m := <-queue:
		t.Fatalf("the pump woke the run past the shared ceiling: %+v", m)
	case <-time.After(400 * time.Millisecond):
	}
	l.withOwnerTurn(nil)(steer.Message{Text: "back"})
	h.publish(t, `{"guess":"fox"}`)
	select {
	case <-queue:
	case <-time.After(5 * time.Second):
		t.Fatal("after the operator's turn the channel wake still did not come")
	}
}
