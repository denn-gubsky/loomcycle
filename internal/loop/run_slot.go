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
// while the slot is lent. A sub-agent holds no slot and lends none, unless
// sub-runs are capped (concurrency/subrun.go): then it lends its own, whatever
// its children do, for they hold theirs.
func lendSlot(ctx context.Context, opts *RunOptions) (retry <-chan struct{}) {
	rs := concurrency.RunSlotFrom(ctx)
	if rs == nil {
		return nil
	}
	inUse := opts.SlotInUse
	if rs.SubRun() {
		inUse = nil
	} else if bg := tools.BackgroundOf(ctx); bg != nil {
		if working, changed := bg.Outstanding(); len(working) > 0 {
			return changed
		}
	}
	if rs.LendParkedUnless(inUse) && opts.OnSlotIdle != nil {
		opts.OnSlotIdle()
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
// the question is asked (a background child) may end long before the answer,
// and a workspace program may take a lent slot back and be done with it, so
// lending is tried again for as long as the wait lasts, as a park does. A
// sub-run's own slot needs none of this: concurrency.LendWhileWaiting lends it.
func (o *RunOptions) personWait(ctx context.Context, pending []providers.ToolUse) func() func() {
	rs := concurrency.RunSlotFrom(ctx)
	if len(pending) != 1 || pending[0].Name != interruptionToolName || rs == nil || rs.SubRun() {
		return nil
	}
	return func() func() {
		retry := lendSlot(ctx, o)
		again := time.NewTicker(parkHeartbeatInterval)
		stop, stopped := make(chan struct{}), make(chan struct{})
		safego.Go(ctx, "loop.slot_lend_retry", func() {
			defer close(stopped)
			for {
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
// when none is free, and then what the run let go while it had none
// (RunOptions.OnSlotBack). It is never refused a slot: neither the queue bound
// nor the per-user cap applies to a run already admitted, so the message that
// woke it is not dropped; it waits its user's turn with the new runs. An error
// means it must not go on: the run was cancelled, or its turn was stopped,
// which the error's ErrTurnCancelled says: by its operator while it waited,
// with armStop (RunOptions.ArmTurnCancel), or by OnSlotBack. A run that holds
// its slot asks OnSlotBack all the same: work beside it may have taken the slot
// back during the wait, and a run bound to no slot lets things go too.
func takeSlotBack(ctx context.Context, opts *RunOptions, armStop func(context.CancelCauseFunc) func(), emit func(providers.Event)) error {
	rs := concurrency.RunSlotFrom(ctx)
	queue := !rs.TryReclaim()
	if queue && opts.OnSlotIdle != nil {
		opts.OnSlotIdle()
	}
	var takeRest func(context.Context) error
	if opts.OnSlotBack != nil {
		takeRest = opts.OnSlotBack()
	}
	if !queue && takeRest == nil {
		return ctx.Err()
	}
	return waitAtBoundary(ctx, opts, armStop, func(waitCtx context.Context) error {
		if queue {
			since := time.Now()
			defer rs.Queued()()
			emit(providers.Event{Type: providers.EventQueued, Admission: &providers.AdmissionInfo{Reason: rs.QueueReason()}})
			if err := rs.Reclaim(waitCtx); err != nil {
				return err
			}
			if waitCtx.Err() != nil {
				return waitCtx.Err() // a slot came as the turn was stopped: not admitted to it
			}
			emit(providers.Event{Type: providers.EventAdmitted, Admission: &providers.AdmissionInfo{WaitMs: time.Since(since).Milliseconds()}})
		}
		if takeRest != nil {
			return takeRest(waitCtx)
		}
		return nil
	})
}

// waitAtBoundary runs wait, what the run waits for between two turns, on a ctx
// that the run's cancel and, with armStop, a stop of its turn end. Like the
// parks it is a clean boundary, so a runtime pause records the run as paused
// meanwhile: without that the pause would wait for this run, and this run for a
// slot no paused run gives up.
func waitAtBoundary(ctx context.Context, opts *RunOptions, armStop func(context.CancelCauseFunc) func(), wait func(context.Context) error) error {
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
		defer func() { got <- err }() // also when wait panics: the loop below waits for it
		err = wait(waitCtx)
	})
	for {
		// No ctx case: wait ends with ctx, and the run must not touch its slot,
		// or what wait takes back, before wait has let go of them.
		select {
		case err := <-got:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Also when wait got what it waited for as the turn was stopped:
			// the run parks, and lets it go again.
			if cause := context.Cause(waitCtx); errors.Is(cause, ErrTurnCancelled) {
				return cause
			}
			return err
		case <-pp.declared():
			pp.onDeclared()
		case <-pp.lifted():
			pp.onLifted()
		}
	}
}
