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
	if rs.LendParkedUnless(opts.SlotInUse) && opts.OnSlotIdle != nil {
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
// (a team walk) must not lend it for one of them. What keeps the slot in use as
// the question is asked (a background child) may end long before the answer, so
// lending is tried again until the wait ends, as a park does.
func (o *RunOptions) personWait(ctx context.Context, pending []providers.ToolUse) func() func() {
	rs := concurrency.RunSlotFrom(ctx)
	if len(pending) != 1 || pending[0].Name != interruptionToolName || rs == nil {
		return nil
	}
	return func() func() {
		retry := lendSlot(ctx, o)
		if rs.Lent() {
			return func() {}
		}
		again := time.NewTicker(parkHeartbeatInterval)
		stop, stopped := make(chan struct{}), make(chan struct{})
		safego.Go(ctx, "loop.slot_lend_retry", func() {
			defer close(stopped)
			for !rs.Lent() {
				select {
				case <-retry:
				case <-again.C:
				case <-stop:
					return
				}
				retry = lendSlot(ctx, o)
			}
		})
		return func() {
			again.Stop()
			close(stop)
			<-stopped // it must not lend once the run goes on
		}
	}
}

// takeSlotBack takes the run's slot back before it computes, waiting for one
// when none is free. It is never refused: neither the queue bound nor the
// per-user cap applies to a run already admitted, so the message that woke it is
// not dropped; it waits its user's turn with the new runs. An error means it
// must not go on: the run was cancelled or, with armStop (RunOptions.
// ArmTurnCancel), its operator stopped the turn while it waited, which the
// error's ErrTurnCancelled says. A run that holds its slot is told so all the
// same (OnSlotIdle): work beside it may have taken the slot back during the wait.
func takeSlotBack(ctx context.Context, opts *RunOptions, armStop func(context.CancelCauseFunc) func(), emit func(providers.Event)) error {
	rs := concurrency.RunSlotFrom(ctx)
	if rs == nil {
		return nil
	}
	if !rs.TryReclaim() {
		if err := waitForSlot(ctx, opts, rs, armStop, emit); err != nil {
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
func waitForSlot(ctx context.Context, opts *RunOptions, rs *concurrency.RunSlot, armStop func(context.CancelCauseFunc) func(), emit func(providers.Event)) error {
	if opts.OnSlotIdle != nil {
		opts.OnSlotIdle(true)
	}
	since := time.Now()
	emit(providers.Event{Type: providers.EventQueued, Admission: &providers.AdmissionInfo{Reason: concurrency.QueueReasonGlobalCap}})
	defer providers.BeginWait(ctx)()
	pp := newParkPause(ctx, opts.PauseGate)
	defer pp.done()
	waitCtx, stopTurn := context.WithCancelCause(ctx)
	defer stopTurn(nil)
	if armStop != nil {
		defer armStop(stopTurn)()
	}
	got := make(chan error, 1)
	safego.Go(ctx, "loop.slot_wait", func() {
		err := errors.New("waiting for a run slot failed")
		defer func() { got <- err }() // also when Reclaim panics: the loop below waits for it
		err = rs.Reclaim(waitCtx)
	})
	for {
		// No ctx case: Reclaim ends with ctx, and the run must not touch its
		// slot again before Reclaim has let go of it.
		select {
		case err := <-got:
			// Also when a slot came as the turn was stopped: the run parks,
			// and lends it again.
			if cause := context.Cause(waitCtx); ctx.Err() == nil && errors.Is(cause, ErrTurnCancelled) {
				return cause
			}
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
