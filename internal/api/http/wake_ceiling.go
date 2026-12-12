package http

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/channellisten"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// errWakeCeiling refuses a child-end wake past the run's wake ceiling.
var errWakeCeiling = errors.New("the run took its wake ceiling since its operator's last turn")

// wakeCeiling is a top-level run's count of the turns wakes started since its
// operator's last turn (H-N1), shared by every source of a wake: a channel
// listened to with wake (the pump takes from it through
// channellisten.OwnerWakes) and a background child's end (RFC IA). One count,
// so together they cannot drive the run past max turns while nobody is
// there: without it an agent could loop by itself — wake, spawn a notify
// child, park, wake — with no person present.
//
// Made for every top-level run, with or without a listener pump; the
// operator's turn resets it (runListener.withOwnerTurn).
type wakeCeiling struct {
	runID, tenantID string
	max             int

	mu sync.Mutex
	// taken are the wakes since the operator's last turn; reserved, the
	// channel deliveries offered and not yet settled, which hold their
	// places so offers made together cannot pass the bound.
	taken, reserved int
	// told is whether the ceiling was logged since the operator's last turn.
	told bool
}

func newWakeCeiling(runID, tenantID string) *wakeCeiling {
	return &wakeCeiling{runID: runID, tenantID: tenantID, max: config.ChannelListenMaxWakesPerOwnerTurn}
}

// ReserveWake is the pump's ask for a channel wake's place.
func (c *wakeCeiling) ReserveWake() channellisten.WakeReservation {
	c.mu.Lock()
	switch {
	case c.taken+c.reserved < c.max:
		c.reserved++
		c.mu.Unlock()
		return channellisten.WakeReserved
	case c.taken < c.max:
		c.mu.Unlock()
		return channellisten.WakePending // the last places are held by offers not yet settled
	}
	tell := c.atCeilingLocked()
	c.mu.Unlock()
	c.tell(tell, "channel")
	return channellisten.WakeAtCeiling
}

// SettleWake turns a reserved channel wake into a taken one, or frees it.
func (c *wakeCeiling) SettleWake(taken bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reserved > 0 {
		c.reserved--
	}
	if taken {
		c.taken++
	}
}

// takeChildWake takes a place for a child-end wake, which is taken at once:
// it has no delivery to settle. False past the ceiling; a place held by a
// channel offer not yet settled counts as taken.
func (c *wakeCeiling) takeChildWake() bool {
	c.mu.Lock()
	if c.taken+c.reserved < c.max {
		c.taken++
		c.mu.Unlock()
		return true
	}
	tell := c.taken >= c.max && c.atCeilingLocked()
	c.mu.Unlock()
	c.tell(tell, "child")
	return false
}

// giveBackChildWake returns a place takeChildWake took for a wake that did
// not happen after all (its budget refused it).
func (c *wakeCeiling) giveBackChildWake() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.taken > 0 {
		c.taken--
	}
}

// ownerTurn starts the count again: the operator took a turn.
func (c *wakeCeiling) ownerTurn() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.taken, c.told = 0, false
}

// atCeilingLocked reports whether this is the first refusal at the ceiling
// since the operator's last turn, and marks it told.
func (c *wakeCeiling) atCeilingLocked() bool {
	tell := !c.told
	c.told = true
	return tell
}

// tell logs the ceiling once per operator turn, off the lock.
func (c *wakeCeiling) tell(tell bool, source string) {
	if !tell {
		return
	}
	slog.Warn("channel listen: the run took its wake ceiling since its operator's last turn; waking messages wait in their channels until the operator's next turn",
		"run_id", c.runID, "tenant", c.tenantID, "max_wakes", c.max, "source", source)
}

// childWakeGate is the loop's ChildWakeAllowed for the run (RFC IA), in the
// RFC's order: a place under the shared ceiling, the hard token budget (a
// wake is a model call), then the audit. nil — the wake is off — for a run
// with no listener (a resumed sub-run).
func (l *runListener) childWakeGate() func(context.Context, []string) error {
	if l == nil || l.ceiling == nil {
		return nil
	}
	budget := l.s.wakeBudgetCheck(l.tenantID, l.userID)
	return func(_ context.Context, childRunIDs []string) error {
		if !l.ceiling.takeChildWake() {
			return errWakeCeiling
		}
		if budget != nil {
			if err := budget(); err != nil {
				// Not a wake: its place goes back.
				l.ceiling.giveBackChildWake()
				return err
			}
		}
		l.s.recordChildWake(l.runID, l.tenantID, childRunIDs)
		return nil
	}
}

// recordChildWake audits a child-end wake (RFC IA), beside channel_wake: the
// run and the children whose end woke it. Best effort: the wake happens.
func (s *Server) recordChildWake(runID, tenantID string, childRunIDs []string) {
	slog.Info("wake on child end: a background child's end woke a parked run", "run_id", runID, "tenant", tenantID,
		"child_run_ids", strings.Join(childRunIDs, ","))
	if s.tokenAudit == nil {
		return
	}
	if err := s.tokenAudit.Record(audit.Event{Action: "child_wake", TargetTenant: tenantID, TargetName: "run:" + runID,
		ChildWakeRunID: runID, ChildWakeChildRunIDs: childRunIDs}); err != nil {
		slog.Warn("audit: child_wake not recorded", "run_id", runID, "err", err)
	}
}
