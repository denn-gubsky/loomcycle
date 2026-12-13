package http

// workspace_link_hold.go — the application link's hold (RFC HL §5, B16):
// a parked interactive run whose workspace's application still runs is not
// ended at its idle deadline, so the application's done can still wake it.
//
//   - Only with workspace.link.enabled and max_hold_s above 0.
//   - Only a top-level interactive run that is not stateful (ruling 4): a
//     sub-agent has no idle timeout, and a stateful run reads its channels
//     itself.
//   - Only while the run owns a ready workspace whose declaration has a
//     from: app channel with wake, and a server_start server runs there,
//     as the worker answers at this deadline (ruling 6;
//     lifecycle.Manager.RunLinkedAppRunning). _runtime does not count.
//   - Each yes holds for linkHoldStep, never past the park's start plus
//     max_hold_s; the next deadline asks again. A failure to answer holds
//     nothing.
//   - The bound counts from the first park after the operator's last turn
//     (the loop's idleSince, H-N1): a turn the application woke parks again
//     on the same bound, so a running application cannot keep the run past
//     max_hold_s of the operator's absence. A resumed run (restart,
//     snapshot restore) parks anew and so gets a fresh max_hold_s. The park's start is not persisted, so a
//     resume cannot know how long the run had already been held; a restart
//     is rare and operator-driven, and each window is still bounded.

import (
	"context"
	"log/slog"
	"time"
)

const (
	// linkHoldStep is how long one yes holds a parked run: how stale the
	// worker's answer may get before it is asked again.
	linkHoldStep = 10 * time.Minute
	// linkHoldTimeout bounds the worker's answer at a deadline: a worker that
	// does not answer ends the run as without a hold.
	linkHoldTimeout = 10 * time.Second
)

// workspaceLinkApps is what the hold needs of the workspace bookkeeping
// (internal/workspace/lifecycle.Manager).
type workspaceLinkApps interface {
	RunLinkedAppRunning(ctx context.Context, runID string) (bool, error)
}

// SetWorkspaceLinkApps lets a parked run be held while its workspace's
// application runs (RFC HL B16). Boot wiring only; unset while
// workspace.mode is off.
func (s *Server) SetWorkspaceLinkApps(a workspaceLinkApps) { s.linkApps = a }

// workspaceHoldFor is top-level run runID's hold, as a
// loop.RunOptions.IdleExtend; nil for a stateful run, or while the link or
// its hold is off. A sub-run is never asked: it has no idle timeout and its
// options carry no IdleExtend (resumedIdleExtend).
func (s *Server) workspaceHoldFor(runID string, stateful bool) func(context.Context, time.Time) time.Time {
	link := s.cfg().Workspace.Link
	maxHold := time.Duration(link.MaxHoldSeconds()) * time.Second
	if s.linkApps == nil || runID == "" || stateful || !link.Enabled || maxHold <= 0 {
		return nil
	}
	apps := s.linkApps
	return func(ctx context.Context, idleSince time.Time) time.Time {
		now := time.Now()
		limit := idleSince.Add(maxHold)
		if !now.Before(limit) {
			return time.Time{} // held as long as it may be: no worker call
		}
		ctx, cancel := context.WithTimeout(ctx, linkHoldTimeout)
		defer cancel()
		running, err := apps.RunLinkedAppRunning(ctx, runID)
		if err != nil {
			slog.WarnContext(ctx, "workspace link: cannot ask whether a parked run's application runs; it ends idle", "run_id", runID, "err", err)
			return time.Time{}
		}
		if !running {
			return time.Time{}
		}
		if end := now.Add(linkHoldStep); end.Before(limit) {
			return end
		}
		return limit
	}
}

// laterIdleExtend asks every non-nil extender and keeps the latest answer;
// nil when none is set, so a run without one keeps the loop's plain idle
// end.
func laterIdleExtend(fns ...func(context.Context, time.Time) time.Time) func(context.Context, time.Time) time.Time {
	var set []func(context.Context, time.Time) time.Time
	for _, f := range fns {
		if f != nil {
			set = append(set, f)
		}
	}
	switch len(set) {
	case 0:
		return nil
	case 1:
		return set[0]
	}
	return func(ctx context.Context, since time.Time) time.Time {
		var end time.Time
		for _, f := range set {
			if t := f(ctx, since); t.After(end) {
				end = t
			}
		}
		return end
	}
}
