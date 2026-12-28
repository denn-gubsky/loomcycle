package loop

import (
	"context"
	"errors"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A run that waits for a person computes nothing, so it lends its global run
// slot for the wait (concurrency.RunSlot.LendParked): parked for its
// operator's next message, held for a review, or blocked on an Interruption
// question. It takes a slot back in ONE place, the top of its next iteration
// (takeSlotBack), so every way a wait can end — a message, a child's note, a
// channel delivery, a verdict, an answer, a stopped turn — passes it before
// the run computes again. A run that ends instead ends with its slot lent,
// which its release accounts for.

// interruptionToolName is the one tool whose call may wait for a person.
const interruptionToolName = "Interruption"

// lendSlot lends the run's slot while it waits for a person, unless something
// still computes under it: the run's sub-agents take no slot of their own, so
// the parent's stands for the whole tree. A non-nil channel closes when it is
// worth asking again (a background child changed state). Safe to call again
// while the slot is lent. A sub-agent holds no slot and lends none.
func lendSlot(ctx context.Context, opts *RunOptions) (retry <-chan struct{}) {
	rs := concurrency.RunSlotFrom(ctx)
	if rs == nil {
		return nil
	}
	if bg := tools.BackgroundOf(ctx); bg != nil {
		if working, changed := bg.Outstanding(); len(working) > 0 {
			return changed
		}
	}
	if opts.SlotInUse != nil && opts.SlotInUse() {
		return nil
	}
	if rs.LendParked() && opts.OnSlotIdle != nil {
		opts.OnSlotIdle(true)
	}
	return nil
}

// lendSlotToPark is lendSlot for a park on the steer queue. A message already
// waiting ends the park at once, so there is nothing to lend for.
func lendSlotToPark(ctx context.Context, opts *RunOptions) (retry <-chan struct{}) {
	if len(opts.SteerQueue) > 0 {
		return nil
	}
	return lendSlot(ctx, opts)
}

// personWait is what a tool call calls as it starts to wait for a person
// (tools.WithPersonWait): nil unless the turn made exactly that one call. A
// call beside it may be computing under the slot, and a tool that runs others
// (a team walk) must not lend it for one of them.
func (o *RunOptions) personWait(ctx context.Context, pending []providers.ToolUse) func() {
	if len(pending) != 1 || pending[0].Name != interruptionToolName || concurrency.RunSlotFrom(ctx) == nil {
		return nil
	}
	return func() { lendSlot(ctx, o) }
}

// takeSlotBack takes the run's slot back before it computes, waiting for one
// when none is free. It is never refused: neither the queue bound nor the
// per-user cap applies to a run already admitted, and it goes ahead of every
// new run, so the message that woke it is not dropped. An error means the run
// was cancelled and must not go on. A no-op for a run holding its slot.
func takeSlotBack(ctx context.Context, opts *RunOptions, emit func(providers.Event)) error {
	rs := concurrency.RunSlotFrom(ctx)
	if !rs.Lent() {
		return nil
	}
	if !rs.TryReclaim() {
		if err := waitForSlot(ctx, opts, rs, emit); err != nil {
			return err
		}
	}
	if opts.OnSlotIdle != nil {
		opts.OnSlotIdle(false)
	}
	return ctx.Err()
}

// waitForSlot queues the run for a slot, telling its readers with the events a
// new run uses. Like the parks it is a clean boundary, so a runtime pause
// records the run as paused while it waits: without that the pause would wait
// for this run, and this run for a slot no paused run gives up.
func waitForSlot(ctx context.Context, opts *RunOptions, rs *concurrency.RunSlot, emit func(providers.Event)) error {
	if opts.OnSlotIdle != nil {
		opts.OnSlotIdle(true)
	}
	since := time.Now()
	emit(providers.Event{Type: providers.EventQueued, Admission: &providers.AdmissionInfo{Reason: concurrency.QueueReasonGlobalCap}})
	defer providers.BeginWait(ctx)()
	pp := newParkPause(ctx, opts.PauseGate)
	defer pp.done()
	got := make(chan error, 1)
	safego.Go(ctx, "loop.slot_wait", func() {
		err := errors.New("waiting for a run slot failed")
		defer func() { got <- err }() // also when Reclaim panics: the loop below waits for it
		err = rs.Reclaim(ctx)
	})
	for {
		// No ctx case: Reclaim ends with ctx, and the run must not touch its
		// slot again before Reclaim has let go of it.
		select {
		case err := <-got:
			if err != nil {
				return err
			}
			emit(providers.Event{Type: providers.EventAdmitted, Admission: &providers.AdmissionInfo{WaitMs: time.Since(since).Milliseconds()}})
			return nil
		case <-pp.declared():
			pp.onDeclared()
		case <-pp.lifted():
			pp.onLifted()
		}
	}
}
