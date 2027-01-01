package http

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// How a run's end reaches its row, and how a loop learns that something else
// already ended it.

const (
	// runEndWriteTimeout bounds one try, and separately the cost summary read
	// before it, so a slow read cannot spend the write's time.
	runEndWriteTimeout = 5 * time.Second
	// The retries outlast a database failover, and stop well before the
	// default 10 minutes after which the stale-run sweeper fails the row.
	defaultRunEndRetryFirst = time.Second
	defaultRunEndRetryFor   = 5 * time.Minute
	maxRunEndRetryDelay     = 30 * time.Second
)

// runEnd is the terminal state of one run.
type runEnd struct {
	runID, stopReason, errMsg string
	status                    store.RunStatus
	usage                     store.Usage
	// costed asks for runs.cost, the sum of the run's ledger rows, to be read
	// with the write. A failed read leaves the cost NULL (unpriced) rather
	// than hold the write back.
	costed bool
}

// writeRunEnd writes a run's terminal state. It returns after one try; a try
// that fails is repeated in the background for a few minutes, because the
// write is the only copy of the run's answer, and until it lands the row
// reads running and its session busy. Repeating is safe: the store writes only
// over a row that has not ended, so a cancel or a sweeper that got there first
// stands. A process that exits meanwhile loses the write.
func (s *Server) writeRunEnd(end runEnd) {
	// Before the write, so a heartbeat that sees its effect sees this too.
	s.runEndings.endedHere(end.runID)
	err := s.tryRunEnd(end)
	if err == nil {
		return
	}
	if errors.Is(err, store.ErrLeaseLost) {
		logRefusedEnd(end)
		return
	}
	slog.Error("store: writing a run's end failed; trying again in the background", "run_id", end.runID, "status", string(end.status), "err", err)
	delay, keepFor := s.runEndRetryFirst, s.runEndRetryFor
	if delay <= 0 {
		delay = defaultRunEndRetryFirst
	}
	if keepFor <= 0 {
		keepFor = defaultRunEndRetryFor
	}
	giveUp := time.Now().Add(keepFor)
	s.detached.Add(1)
	safego.Go(context.Background(), "run.end_retry", func() {
		defer s.detached.Done()
		for time.Now().Before(giveUp) {
			time.Sleep(delay)
			if delay *= 2; delay > maxRunEndRetryDelay {
				delay = maxRunEndRetryDelay
			}
			if err = s.tryRunEnd(end); err == nil {
				s.logRetriedEnd(end)
				return
			}
			if errors.Is(err, store.ErrLeaseLost) {
				logRefusedEnd(end)
				return
			}
		}
		slog.Error("store: a run's end could not be written; its answer is lost and the stale-run sweeper will fail it", "run_id", end.runID, "status", string(end.status), "err", err)
	})
}

// logRefusedEnd reports an end refused for good: the run lost its session's
// lease and another replica took it. The row reads running until the stale-run
// sweeper fails it.
func logRefusedEnd(end runEnd) {
	slog.Error("store: a run's end was refused: it had lost its session's lock and another replica took the session; its answer is not recorded and the stale-run sweeper will fail it", "run_id", end.runID, "status", string(end.status))
}

// logRetriedEnd says what a retry that returned no error came to. The store
// leaves a run that has ended as it is and does not say so, and between the
// first try and this one a sweeper may well have failed it.
func (s *Server) logRetriedEnd(end runEnd) {
	ctx, cancel := context.WithTimeout(context.Background(), runEndWriteTimeout)
	defer cancel()
	run, err := s.store.GetRun(ctx, end.runID)
	switch {
	case err != nil:
		slog.Warn("store: a run's end was tried again without an error, but its row could not be read back", "run_id", end.runID, "status", string(end.status), "err", err)
	case run.Status != end.status || run.StopReason != end.stopReason:
		slog.Error("store: a run's end came too late: something else had ended it, and its answer is not recorded", "run_id", end.runID, "status", string(end.status), "recorded_status", string(run.Status), "recorded_stop_reason", run.StopReason)
	default:
		slog.Info("store: a run's end was written after a retry", "run_id", end.runID, "status", string(end.status))
	}
}

func (s *Server) tryRunEnd(end runEnd) error {
	if end.costed {
		ctx, cancel := context.WithTimeout(context.Background(), runEndWriteTimeout)
		cost, currency, _, err := s.store.RunCostSummary(ctx, end.runID)
		cancel()
		if err != nil {
			slog.Warn("store: RunCostSummary failed", "run_id", end.runID, "err", err)
		} else {
			// Currency "" is unpriced, stored as NULL, not as zero.
			end.usage.Cost, end.usage.CostCurrency = cost, currency
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), runEndWriteTimeout)
	defer cancel()
	return s.store.FinishRun(ctx, end.runID, end.status, end.stopReason, end.usage, end.errMsg)
}

// runEndings remembers, per heartbeated run, whether this process has begun to
// write its end. The last heartbeat of a run may overlap that write and find
// the row ended by it; that is not a run ended elsewhere.
type runEndings struct{ m sync.Map } // run id → *atomic.Bool

// watch returns the flag endedHere sets for runID. Heartbeats made for one
// run share it.
func (r *runEndings) watch(runID string) *atomic.Bool {
	v, _ := r.m.LoadOrStore(runID, new(atomic.Bool))
	return v.(*atomic.Bool)
}

func (r *runEndings) endedHere(runID string) {
	if v, ok := r.m.LoadAndDelete(runID); ok {
		v.(*atomic.Bool).Store(true)
	}
}

// stopRunEndedElsewhere cancels the run this process is still working on
// although its row has ended: another replica declared this one dead (it lost
// the database for a while), the stale-run sweeper failed it, or its row was
// deleted. Its caller has been told so and may have started it again, so every
// further model call and tool call here is work done twice.
//
// The row is read before anything is stopped: only an ended or missing one
// stops a run, never one in some other state.
func (s *Server) stopRunEndedElsewhere(ctx context.Context, runID string) {
	reason := "the run's record was deleted"
	run, err := s.store.GetRun(ctx, runID)
	var gone *store.ErrNotFound
	switch {
	case errors.As(err, &gone):
	case err != nil:
		slog.Warn("run: its heartbeat was refused and its row could not be read", "run_id", runID, "err", err)
		return
	case !store.IsTerminalRunStatus(run.Status):
		return
	default:
		reason = fmt.Sprintf("already recorded as %s", run.Status)
		if run.ErrorMsg != "" {
			reason += ": " + run.ErrorMsg
		}
	}
	stopped := s.stopLocalWalk(runID, reason)
	if !stopped && s.cancelReg != nil {
		for _, e := range s.cancelReg.ListAll() {
			if e.RunID == runID {
				_, stopped = s.cancelReg.CancelLocalRun(e.AgentID, runID, reason)
				break
			}
		}
	}
	if stopped {
		slog.Warn("run: stopped here; its row had already ended", "run_id", runID, "reason", reason)
	}
}
