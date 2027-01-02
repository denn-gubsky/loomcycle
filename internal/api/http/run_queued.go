package http

import (
	"context"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A run that has to wait for its slot is announced to its caller before it
// waits, and can be steered only once openSteering has registered it. Between
// the two, a steering call by its run id is refused with
// connector.ErrRunQueued, so that a client can tell a run that has not started
// from one that is gone.
//
// On the replica that holds the run, startingRuns covers all of that time,
// including its end: the row says "running" before the run can be steered. On
// any other replica, and after a restart until the run is queued again, the
// row's status decides.

// markStarting records a run announced before it can be steered. openSteering
// clears it, and so does the end of the run's admission.
func (s *Server) markStarting(runID, sessionID string) {
	if runID != "" {
		s.startingRuns.Store(runID, sessionID)
	}
}

func (s *Server) clearStarting(runID string) { s.startingRuns.Delete(runID) }

// startingRunErr is nil unless this replica holds runID and has not started
// it: then ErrRunQueued, or the opaque ErrRunNotInFlight for a caller that may
// not reach the run. Ask it BEFORE the steer registry: a run leaves
// startingRuns only once it is in the registry, so a run found in neither is
// not being started here.
func (s *Server) startingRunErr(ctx context.Context, runID string) error {
	sessionID, ok := s.startingRuns.Load(runID)
	if !ok {
		return nil
	}
	if !s.liveRunOwnershipOK(ctx, steer.Entry{RunID: runID, SessionID: sessionID.(string)}) {
		return connector.ErrRunNotInFlight
	}
	return connector.ErrRunQueued
}

// queuedForSteer reports a row of a run that takes steering once it starts. A
// team walk waiting in its group does not: it never takes any.
func queuedForSteer(run store.Run) bool {
	return run.Status == store.RunQueued && !runsNoLoop(run)
}

// writeRunQueued answers a steering call refused with ErrRunQueued.
func writeRunQueued(w http.ResponseWriter) {
	writeJSONError(w, http.StatusConflict, connector.RunQueuedCode, connector.ErrRunQueued.Error())
}
