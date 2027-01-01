package builtin

import (
	"context"
	"fmt"
	"time"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// contextWaitReasonMax bounds op=wait's free-text reason, in characters. It
// is kept in the result and so in the transcript.
const contextWaitReasonMax = 200

// What ended a wait (RFC II Q3).
const (
	waitEndedByTime  = "time"
	waitEndedByPause = "pause"
	waitEndedBySteer = "steer"
)

// execWait blocks for up to ms, so an agent waiting on something outside
// loomcycle (a CI job, a deploy) spends one tool call instead of a model call
// per check. It ends early on a runtime pause, so the run reaches its
// iteration boundary and parks there, and on input for the run, which the loop
// delivers at that boundary as usual. Cancellation ends it as it ends any
// call. The run keeps its admission slot throughout (RFC II Q4: in-call only).
func (c *Context) execWait(ctx context.Context, in contextInput) (tools.Result, error) {
	// The MCP `context` tool reaches this code with no run behind it: nothing
	// there could pause or steer the wait, and it would only hold the
	// caller's request open.
	if tools.IsOffRunPlane(ctx) || tools.RunID(ctx) == "" {
		return errBusiness("op=wait is available only inside an agent run", "Wait on your own side, then call again."), nil
	}
	if c.WaitCapMs <= 0 {
		return errValidation("wait_disabled: the operator has turned Context op=wait off on this server",
			"Do not call op=wait here; check again later with your next step instead."), nil
	}
	if in.MS == nil {
		return errValidation("missing required field: ms", "Pass ms, the milliseconds to wait (more than 0)."), nil
	}
	if *in.MS <= 0 {
		return errValidation("ms must be more than 0", "Pass ms, the milliseconds to wait (more than 0)."), nil
	}
	if utf8.RuneCountInString(in.Reason) > contextWaitReasonMax {
		return errValidation(fmt.Sprintf("reason is longer than %d characters", contextWaitReasonMax),
			"Shorten reason, or leave it out."), nil
	}
	waitMs := *in.MS
	clamped := false
	if waitMs > int64(c.WaitCapMs) {
		waitMs, clamped = int64(c.WaitCapMs), true
	}

	start := time.Now()
	endedBy, err := blockForWait(ctx, time.Duration(waitMs)*time.Millisecond)
	if err != nil {
		return tools.Result{}, err
	}
	// now differs on every answer, so waiting again with the same arguments is
	// never refused as a repeated identical call (tools.refuseConsecutive).
	now := time.Now().UTC()
	out := map[string]any{
		"waited_ms": now.Sub(start).Milliseconds(),
		"ended_by":  endedBy,
		"now":       now.Format(time.RFC3339Nano), // as op=time's now_rfc3339
	}
	if clamped {
		out["clamped_to_ms"] = waitMs
	}
	if in.Reason != "" {
		out["reason"] = in.Reason
	}
	return okJSON(out)
}

// blockForWait is the blocking part of op=wait, modelled on awaitBackground.
// Input already waiting when the wait starts ends it at once: it is due at the
// next boundary either way. A pause already declared has its channel closed,
// so it ends the wait at once too.
func blockForWait(ctx context.Context, d time.Duration) (string, error) {
	defer concurrency.LendWhileWaiting(ctx)()
	defer providers.BeginWait(ctx)()
	var paused, arrived <-chan struct{} // nil: never fires
	if gate := tools.PauseGateFromContext(ctx); gate != nil {
		paused = gate.PauseCh()
	}
	sig := tools.SteerSignalFromContext(ctx)
	if sig != nil {
		var waiting bool
		if arrived, waiting = sig.InputWatch(); waiting {
			sig.NoteWaitEnded()
			return waitEndedBySteer, nil
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return waitEndedByTime, nil
	case <-paused:
		return waitEndedByPause, nil
	case <-arrived:
		sig.NoteWaitEnded()
		return waitEndedBySteer, nil
	case <-ctx.Done():
		return "", ctx.Err()
	}
}
