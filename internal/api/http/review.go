package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// reviewRequest is the body of POST /v1/runs/{run_id}/review.
type reviewRequest struct {
	Decision string `json:"decision"`
	Feedback string `json:"feedback,omitempty"`
	Round    int    `json:"round,omitempty"` // the answer ruled on; 0 = whatever is held
}

// ReviewRun delivers an operator's verdict to a run held for review: approve
// lets it complete on the held answer; reject with feedback sends the feedback
// as its next user turn, and it revises and is held again; reject with no
// feedback ends it rejected. source is resolved by the caller at its auth
// boundary, never taken from the wire.
//
// round, when set, must be the round the run is held at: two people reviewing
// one run could otherwise have the second one's verdict land on a revision only
// the first one's feedback produced, which nobody has read.
//
// This is an operator act and is never offered as a tool: an agent must not be
// able to approve its own answer, or a sibling's.
//
// Gated on the tenant-scoped store rather than on the local steer registry, so
// a verdict sent to a replica that does not own the run still reaches it (the
// push below routes across replicas). A run the caller may not see is the same
// opaque ErrRunNotInFlight as one that does not exist.
func (s *Server) ReviewRun(ctx context.Context, runID, decision, feedback string, round int, source string) (bool, error) {
	if s.steerReg == nil || s.store == nil {
		return false, connector.ErrSteeringUnavailable
	}
	feedback = strings.TrimSpace(feedback)
	// Feedback is written into the run it sends back. A caller whose token
	// makes its words no-trace may approve or reject, and may not attach any.
	if feedback != "" && principalIsNoTrace(ctx) {
		return false, errNoTracePrincipalWrite
	}
	var kind string
	switch decision {
	case "approve":
		if feedback != "" {
			// Refused rather than dropped: feedback on an approval would be
			// read by nobody, and the caller should know that.
			return false, fmt.Errorf("%w: feedback is only read with reject", connector.ErrInvalidReviewDecision)
		}
		kind = steer.KindApprove
	case "reject":
		kind = steer.KindReject
	default:
		return false, fmt.Errorf(`%w: decision must be "approve" or "reject"`, connector.ErrInvalidReviewDecision)
	}

	if round < 0 {
		return false, fmt.Errorf("%w: round must be positive, or absent to rule on whatever is held", connector.ErrInvalidReviewDecision)
	}

	run, err := s.tenantStore(ctx).GetRun(ctx, runID)
	if err != nil {
		return false, connector.ErrRunNotInFlight
	}
	if run.SessionID != "" {
		// The tenant read above does not confine a member to its own
		// runs; the session gate does, as it does for steering.
		sess, serr := s.store.GetSession(ctx, run.SessionID)
		if serr != nil || !sessionOwnershipOK(ctx, sess) {
			return false, connector.ErrRunNotInFlight
		}
	} else if !runOwnershipOK(ctx, run) {
		// No session to gate on: the run's own owner confines it instead.
		return false, connector.ErrRunNotInFlight
	}
	if !s.allowlistReachesRun(ctx, runID) {
		return false, connector.ErrRunNotInFlight
	}
	if run.Status != store.RunRunning {
		return false, connector.ErrRunNotInFlight
	}
	hold, held := awaited.HoldOf(ctx, s.store, runID)
	if !held {
		return false, connector.ErrRunNotHeld
	}
	if round != 0 && round != hold.Round {
		return false, &connector.ReviewRoundError{Held: hold.Round, Given: round}
	}
	// Feedback is a turn the reviewer wrote, which the run revises on: from
	// someone other than its user, the user's own credentials stay out of it.
	if feedback != "" {
		if err := s.withholdForOtherSender(ctx, runID); err != nil {
			return false, err
		}
	}

	return s.pushVerdict(ctx, runID, steer.Message{
		Kind: kind, Text: feedback, Round: round, Source: source, EnqueuedAt: time.Now(),
	})
}

// sentBy stamps m with the person on ctx, whom a verdict is recorded under.
// A no-trace caller is not recorded.
func sentBy(ctx context.Context, m steer.Message) steer.Message {
	if p, ok := auth.PrincipalFromContext(ctx); ok && p.Subject != "" && !principalIsNoTrace(ctx) {
		m.SentBy, m.SentByTenant = p.Subject, p.TenantID
	}
	return m
}

// recordVerdict stores a verdict with who gave it, and returns the event's
// payload without them. A no-trace run has only the event.
func (s *Server) recordVerdict(ctx context.Context, runID string, v providers.ReviewVerdictInfo) *providers.ReviewVerdictInfo {
	if !s.runIsNoTrace(ctx, runID) {
		if err := s.store.RunVerdictPut(ctx, store.RunVerdict{RunID: runID, Round: v.Round, Verdict: v.Verdict, At: v.At,
			RuledBy: v.RuledBy, RuledByTenant: v.RuledByTenant}); err != nil {
			slog.Error("review: storing a verdict failed", "run_id", runID, "round", v.Round, "err", err)
		}
	}
	v.RuledBy, v.RuledByTenant = "", ""
	return &v
}

// heldReviewFrom is the hold a run was in when its events stop — the same rule
// as heldForReview, read from events already in hand — or nil when its latest
// hold-ending event is not a hold.
func heldReviewFrom(events []store.Event) *loop.HeldReview {
	ending := map[string]bool{}
	for _, t := range awaited.HoldEndingEvents {
		ending[t] = true
	}
	for i := len(events) - 1; i >= 0; i-- {
		ev := events[i]
		if !ending[ev.Type] {
			continue
		}
		if ev.Type != string(providers.EventAwaitingReview) {
			return nil
		}
		var p providers.Event
		if err := json.Unmarshal(ev.Payload, &p); err != nil || p.AwaitingReview == nil {
			return &loop.HeldReview{Round: 1, HeldAt: ev.Timestamp}
		}
		return &loop.HeldReview{SinceTurn: p.AwaitingReview.SinceTurn, Round: p.AwaitingReview.Round, HeldAt: ev.Timestamp, HeldBy: p.AwaitingReview.HeldBy}
	}
	return nil
}

// HeldReview is the answer a run held for review waits for a verdict on, or nil
// when it is not held. The gRPC run read shares it. The caller has cleared the
// reader to see the run.
func (s *Server) HeldReview(ctx context.Context, run store.Run) *connector.HeldReview {
	if run.Status != store.RunRunning {
		return nil
	}
	hold, held := awaited.HoldOf(ctx, s.store, run.ID)
	if !held {
		return nil
	}
	return &connector.HeldReview{Round: hold.Round, HeldBy: hold.HeldBy, ExpiresAt: hold.ExpiresAt, Answer: s.runFinalText(ctx, run)}
}

func heldForReview(ctx context.Context, st store.Store, runID string) bool {
	held, _ := awaited.HeldBy(ctx, st, runID)
	return held
}

// releaseHeldRun approves a held run whose review was just disarmed, so the
// retune takes effect now rather than at the hold's next heartbeat (which
// remains the backstop for a disarm that lands as the hold begins). Best
// effort: a run that is not held has nothing to release, and a failed push
// is caught by that backstop.
//
// A hold an agent_stop hook took is left alone: disarming review did not take
// it, so it does not release it. It waits for a verdict like any other.
func (s *Server) releaseHeldRun(ctx context.Context, runID string) {
	if s.steerReg == nil || s.store == nil {
		return
	}
	if held, by := awaited.HeldBy(ctx, s.store, runID); !held || by != "" {
		return
	}
	if _, err := s.pushVerdict(ctx, runID, steer.Message{
		Kind: steer.KindApprove, Source: steer.SourceRetune, EnqueuedAt: time.Now(),
	}); err != nil {
		slog.Warn("review: releasing a held run after its review was disarmed failed", "run_id", runID, "err", err)
	}
}

func (s *Server) pushVerdict(ctx context.Context, runID string, m steer.Message) (bool, error) {
	delivered, err := s.steerReg.Push(ctx, runID, sentBy(ctx, m))
	switch {
	case errors.Is(err, steer.ErrQueueFull):
		return false, connector.ErrSteerQueueFull
	case errors.Is(err, steer.ErrRunNotFound):
		return false, connector.ErrRunNotInFlight
	case err != nil:
		return false, err
	}
	return delivered, nil
}

// handleRunReview serves POST /v1/runs/{run_id}/review — an operator's verdict
// on a run held for review. 404 for a run that is not live (or not the
// caller's); 409 {code:"not_held"} for a live run that is not held, and 409
// {code:"round_mismatch", round} for one held at another round than the
// request's; 400 for a decision other than approve/reject; 429 when the run's input queue is full.
func (s *Server) handleRunReview(w http.ResponseWriter, r *http.Request) {
	runID := r.PathValue("run_id")
	if !validIdent(runID) {
		http.Error(w, "run_id must match [A-Za-z0-9_-]{1,128}", http.StatusBadRequest)
		return
	}
	var req reviewRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON body: %v", err), http.StatusBadRequest)
		return
	}
	source := store.InterruptResolvedByAPI
	if hasSessionCookie(r) {
		source = store.InterruptResolvedByWebUI
	}
	var mismatch *connector.ReviewRoundError
	delivered, err := s.ReviewRun(r.Context(), runID, req.Decision, req.Feedback, req.Round, source)
	switch {
	case errors.Is(err, connector.ErrInvalidReviewDecision):
		http.Error(w, strings.TrimPrefix(err.Error(), "connector: "), http.StatusBadRequest)
		return
	case errors.Is(err, connector.ErrRunNotHeld):
		writeJSON(w, http.StatusConflict, map[string]any{
			"code": "not_held", "error": "the run is not held for review",
		})
		return
	case errors.As(err, &mismatch):
		writeJSON(w, http.StatusConflict, map[string]any{
			"code": "round_mismatch", "error": mismatch.Error(), "round": mismatch.Held,
		})
		return
	case errors.Is(err, connector.ErrSteerQueueFull):
		w.Header().Set("Retry-After", "1")
		http.Error(w, "run input queue full; retry shortly", http.StatusTooManyRequests)
		return
	case errors.Is(err, connector.ErrRunNotInFlight):
		http.Error(w, "no in-flight run for that run_id", http.StatusNotFound)
		return
	case errors.Is(err, connector.ErrSteeringUnavailable):
		http.Error(w, "review is not enabled on this server", http.StatusServiceUnavailable)
		return
	case err != nil:
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"run_id": runID, "decision": req.Decision, "delivered": delivered})
}
