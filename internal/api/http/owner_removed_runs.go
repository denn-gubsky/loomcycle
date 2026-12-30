package http

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A run acts under its owner's identity for as long as it lives: it reads
// and writes the owner's memory, documents and credentials, and calls
// providers on the owner's budget. Ending a user's account — a delete, a
// disable (any of its paths: the operator's PATCH, a gate's or SCIM's
// removal, the removal policy) or an erasure — therefore ends the user's
// live runs in that tenant too (owner ruling 2026-12-17). Revoking the
// user's tokens alone stops new requests, not the runs already going, nor a
// run a schedule, webhook or surface starts for the user.
//
// Two halves close it:
//
//   - the removal ends every live run of (tenant, subject) after the state
//     that removes the user is written (cancelRemovedOwnerRuns);
//   - a run checks its owner after it is registered for cancel, at its start
//     and at a resume (cancelIfOwnerRemoved), and ends itself if the owner is
//     gone.
//
// Each half writes before it reads what the other writes, so whichever comes
// second sees the first: a run admitted while its user is being removed is
// either listed by the removal or finds the user removed itself.
//
// Re-enabling a disabled user starts nothing again: the runs stay ended.

// The reasons a removed owner's run is ended with, recorded as its
// stop_reason, on its run_state event and in the audit trail.
const (
	reasonOwnerDeleted  = "owner removed: user deleted"
	reasonOwnerDisabled = "owner removed: user disabled"
	reasonOwnerErased   = "owner removed: user erased"
	// reasonOwnerGuestEnded: the owner is a guest (RFC IP) whose membership
	// no longer stands.
	reasonOwnerGuestEnded = "owner removed: guest membership ended"
	// reasonOwnerUnchecked ends a run whose owner's account could not be
	// read at its start: an owner that cannot be confirmed is not run for
	// (fail closed). Not "owner removed": nothing says the owner was.
	reasonOwnerUnchecked = "the owner's account could not be checked"
)

// auditUserRunsCancelled is the audit action of a removal that ended runs.
const auditUserRunsCancelled = "user_runs_cancelled"

// ownerRemovedRunsPage bounds one read of a removed user's live runs.
const ownerRemovedRunsPage = 1000

// ownerReadTimeout bounds one read of a run's owner, and ownerReadTries is
// how many reads a check makes before it reports a fault.
const (
	ownerReadTimeout = 2 * time.Second
	ownerReadTries   = 2
)

// errRunsNotEnded is a removal that ended some of the user's runs but not
// every one (a replica that did not answer, a row it could not end).
var errRunsNotEnded = errors.New("some of the user's live runs could not be ended now")

// ownerRemovedReason reports why (tenant, subject) can no longer own a run
// that started at since, or "" when it can: its row in the tenant is an
// erasure's tombstone or disabled, or it has a deletion mark and no row, or
// a mark at or after since (the run outlived its user; a user made again
// under the subject later does not revive it). A pending user keeps its
// runs. No subject (the admin and legacy identities), no store, or no row
// and no mark (a deployment that keeps no user rows) is never removed. Each
// read is bounded and a faulted check is tried once more; a fault that
// stays is returned, never read as either answer.
func (s *Server) ownerRemovedReason(ctx context.Context, tenant, subject string, since time.Time) (string, error) {
	if s.store == nil || subject == "" {
		return "", nil
	}
	var err error
	for try := 0; try < ownerReadTries; try++ {
		readCtx, stop := context.WithTimeout(ctx, ownerReadTimeout)
		var reason string
		reason, err = s.ownerRemovedReasonOnce(readCtx, tenant, subject, since)
		stop()
		if err == nil {
			return reason, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return "", err
}

func (s *Server) ownerRemovedReasonOnce(ctx context.Context, tenant, subject string, since time.Time) (string, error) {
	row, err := s.store.UserGet(ctx, tenant, subject)
	noRow := isNotFound(err)
	if err != nil && !noRow {
		return "", err
	}
	if !noRow && row.TenantID == tenant {
		switch {
		case !row.ErasedAt.IsZero():
			return reasonOwnerErased, nil
		case row.Status == "disabled":
			return reasonOwnerDisabled, nil
		}
	}
	// A guest whose membership expired, or whose home account ended, owns no
	// run before the sweep has disabled its row.
	g, guest, err := s.guestMembership(ctx, tenant, subject)
	if err != nil {
		return "", err
	}
	if guest && !s.guestStands(g, time.Now()) {
		return reasonOwnerGuestEnded, nil
	}
	at, marked, err := s.store.UserLastDeletedAt(ctx, tenant, subject)
	if err != nil || !marked {
		return "", err
	}
	// The delete removes the row in the mark's own transaction, so a row
	// there now was made after the last mark.
	if noRow || row.TenantID != tenant || !at.Before(since) {
		return reasonOwnerDeleted, nil
	}
	return "", nil
}

// TriggerAuthorRemoved is the runner.TriggerAuthorCheck of the schedules,
// webhooks and team subscriptions this server's runs come from: the account
// rule a run's own user is held to, asked of the author, in the author's own
// tenant, and of everyone the author is held to. A deletion since authored
// refuses although the subject has an account again: the new one is not the
// account that wrote the definition.
//
// HeldTo names whose webhook started the run that wrote the definition
// (act_as_user). It grants nothing, but the definition is to be no freer than
// that run was, and with the webhook's author gone that run would not have
// started. Nor does the ceiling hold by itself: a removal unbinds the
// account's lists, so its rules, compiled again, deny less than they did.
func (s *Server) TriggerAuthorRemoved(ctx context.Context, author *authz.SubjectRef, authored time.Time) (string, error) {
	if author == nil {
		return "", nil
	}
	reason, err := s.ownerRemovedReason(ctx, author.TenantID, author.Subject, authored)
	if err != nil || reason != "" {
		return strings.TrimPrefix(reason, "owner removed: "), err
	}
	for _, h := range author.HeldTo {
		reason, err := s.ownerRemovedReason(ctx, h.TenantID, h.Subject, authored)
		if err != nil {
			return "", err
		}
		if reason != "" {
			return strings.TrimPrefix(reason, "owner removed: ") + ", of an account whose rules the author is held to", nil
		}
	}
	return "", nil
}

// ownerRemovedRefusal is a start refused because its owner is removed, or
// could not be checked.
type ownerRemovedRefusal struct{ reason string }

func (e *ownerRemovedRefusal) Error() string { return "run refused: " + e.reason }

// refuseRemovedOwner is the owner check of a start that has written nothing
// yet (a team walk, a sub-run): an error when the owner is removed or could
// not be checked, nil otherwise.
func (s *Server) refuseRemovedOwner(ctx context.Context, tenant, subject string) error {
	reason, err := s.ownerRemovedReason(ctx, tenant, subject, time.Now())
	if err != nil {
		slog.WarnContext(ctx, "run: cannot read the run's owner; the start is refused", "tenant", tenant, "err", err)
		reason = reasonOwnerUnchecked
	}
	if reason == "" {
		return nil
	}
	return &ownerRemovedRefusal{reason: reason}
}

// cancelIfOwnerRemoved ends run runID (registered under agentID) when its
// owner is removed. It is called once the run is in the cancel registry, so
// a removal that commits after this read lists the run and ends it, and one
// that committed before is seen here. The cancel goes through the registry,
// so the run ends as any cancelled run does: cancelled, with the reason.
func (s *Server) cancelIfOwnerRemoved(ctx context.Context, tenant, subject, agentID, runID string, since time.Time) bool {
	reason, err := s.ownerRemovedReason(ctx, tenant, subject, since)
	if err != nil {
		slog.WarnContext(ctx, "run: cannot read the run's owner; the run is cancelled", "run_id", runID, "tenant", tenant, "err", err)
		reason = reasonOwnerUnchecked
	}
	if reason == "" {
		return false
	}
	if _, ok := s.cancelReg.CancelLocalRun(agentID, runID, reason); ok {
		s.noteOwnerRemovedCancel(runID)
	}
	return true
}

// cancelRemovedOwnerRuns ends every live run of subject in tenant —
// running (a parked interactive run and a paused one included) or queued —
// with reason, and returns how many it ended. Called by each removal path
// once the state that removes the user is written. A run live on another
// replica is cancelled there (the cluster cancel coordinator); a sub-agent
// goes with its parent (the registry's cascade); a row no live loop holds (a
// paused or restored run, a crashed owner) is ended in the store, so no
// later resume picks it up. Another tenant's run, whatever its user id, is
// never touched. A run that ended on its own meanwhile, or whose cancel is
// already under way (this or an earlier removal cancelled it and its loop is
// still unwinding), is not a failure. A run that could not be ended (its
// owning replica did not answer, its row could not be ended) is logged, left
// out of the count, and makes the call return errRunsNotEnded with the count
// of those it did end, so the caller reports it and a retry finishes.
//
// The ended runs are recorded in the audit trail under
// user_runs_cancelled, with the reason.
func (s *Server) cancelRemovedOwnerRuns(ctx context.Context, tenant, subject, reason string) (int, error) {
	if s.store == nil || subject == "" {
		return 0, nil
	}
	s.pruneOwnerRemovedCancels()
	runs, err := s.liveRunsOfOwner(ctx, tenant, subject)
	if err != nil {
		return 0, err
	}
	// Oldest first: a parent starts before its children, and its cancel
	// takes them with it, so a child is not ended twice.
	slices.SortStableFunc(runs, func(a, b store.Run) int { return a.StartedAt.Compare(b.StartedAt) })
	cascaded := map[string]bool{}
	var ended []string
	notEnded := 0
	for _, run := range runs {
		if cascaded[run.AgentID] {
			ended = append(ended, run.ID)
			continue
		}
		outcome, below := s.endRemovedOwnerRun(ctx, run, reason)
		for _, id := range below {
			cascaded[id] = true
		}
		switch outcome {
		case runEnded:
			ended = append(ended, run.ID)
		case runAlreadyEnding:
		default:
			notEnded++
			slog.WarnContext(ctx, "users: a removed user's run could not be ended now", "run_id", run.ID, "tenant", tenant)
		}
	}
	if len(ended) > 0 {
		slog.InfoContext(ctx, "users: ended a removed user's runs", "tenant", tenant, "runs", len(ended), "reason", reason)
		s.recordOwnerRemovedRuns(ctx, tenant, subject, reason, ended)
	}
	if notEnded > 0 {
		return len(ended), fmt.Errorf("%w (%d of %d)", errRunsNotEnded, notEnded, len(runs))
	}
	return len(ended), nil
}

// countRemovedOwnerRuns is how many live runs cancelRemovedOwnerRuns would
// end now: an erasure's dry run.
func (s *Server) countRemovedOwnerRuns(ctx context.Context, tenant, subject string) (int, error) {
	if s.store == nil || subject == "" {
		return 0, nil
	}
	runs, err := s.liveRunsOfOwner(ctx, tenant, subject)
	return len(runs), err
}

// liveRunsOfOwner lists the running and queued runs of subject in tenant,
// every page. The store reads an empty tenant as every tenant, so each row
// is held to the tenant here too.
func (s *Server) liveRunsOfOwner(ctx context.Context, tenant, subject string) ([]store.Run, error) {
	var out []store.Run
	cursor := ""
	for {
		page, next, err := s.store.ListRunsByUser(ctx, tenant, subject,
			[]store.RunStatus{store.RunRunning, store.RunQueued}, ownerRemovedRunsPage, cursor)
		if err != nil {
			return nil, fmt.Errorf("list the user's runs: %w", err)
		}
		for _, r := range page {
			if r.TenantID == tenant && r.UserID == subject {
				out = append(out, r)
			}
		}
		if next == "" {
			return out, nil
		}
		cursor = next
	}
}

// removedRunOutcome is what ending one removed owner's run came to.
type removedRunOutcome int

const (
	// runNotEnded: nothing reached the run and its row still runs.
	runNotEnded removedRunOutcome = iota
	// runEnded: this call cancelled the run or ended its row.
	runEnded
	// runAlreadyEnding: the run had ended by itself, or a cancel this process
	// made for its owner's removal is still unwinding its loop.
	runAlreadyEnding
)

// ownerRemovedCancelTTL is how long a run this process cancelled for its
// owner's removal is taken as still unwinding.
const ownerRemovedCancelTTL = 10 * time.Minute

func (s *Server) noteOwnerRemovedCancel(runID string) {
	s.ownerRemovedCancels.Store(runID, time.Now())
}

func (s *Server) pruneOwnerRemovedCancels() {
	cutoff := time.Now().Add(-ownerRemovedCancelTTL)
	s.ownerRemovedCancels.Range(func(k, v any) bool {
		if at, ok := v.(time.Time); !ok || at.Before(cutoff) {
			s.ownerRemovedCancels.Delete(k)
		}
		return true
	})
}

// endRemovedOwnerRun ends one run of a removed owner, and returns what came
// of it and the agent ids of the runs below it that went with it.
func (s *Server) endRemovedOwnerRun(ctx context.Context, run store.Run, reason string) (removedRunOutcome, []string) {
	// A team walk live here is stopped as its cancel stops it.
	if e, ok := s.walks.get(run.ID); ok {
		e.cancel(cancel.CauseWithReason(reason))
		return runEnded, nil
	}
	// Live here: by run, so an agent id that names another run now is never
	// hit.
	if res, ok := s.cancelReg.CancelLocalRun(run.AgentID, run.ID, reason); ok {
		s.noteOwnerRemovedCancel(run.ID)
		return runEnded, res.Cascaded
	}
	// A run this process already cancelled for its owner's removal (an
	// earlier pass, or its own owner check) whose loop has yet to write its
	// end: it is ending, and its row is its loop's to finish.
	if _, ending := s.ownerRemovedCancels.Load(run.ID); ending {
		return runAlreadyEnding, nil
	}
	// Live on another replica: the cluster cancel names the agent id, so it
	// is sent only to a run another replica owns, while this process holds
	// no run under that id (the registry's own lookup would otherwise hit
	// it first) and the id still names this run. Single-replica, or a row
	// of this replica the registry does not hold, has no loop to reach.
	if s.ownedByAnotherReplica(run) {
		if _, heldHere := s.cancelReg.Get(run.AgentID); !heldHere {
			if cur, err := s.store.GetRunByAgentID(ctx, run.AgentID); err == nil && cur.ID == run.ID {
				if res, ok := s.cancelReg.Cancel(run.AgentID, reason); ok && res.Cancelled {
					return runEnded, res.Cascaded
				}
			} else if err != nil && !isNotFound(err) {
				slog.WarnContext(ctx, "users: read a removed user's run failed", "run_id", run.ID, "err", err)
			}
		}
	}
	// No live loop holds it: a paused or restored run, or one whose replica
	// is gone. Its row is ended, and the runs below it with it, so no resume
	// starts it again.
	if finished, below := s.FinishRunOwnerGone(ctx, run, reason); finished {
		return runEnded, below
	}
	// Not reached. It may have ended by itself since it was listed: that is
	// not a run left going.
	if now, err := s.store.GetRun(ctx, run.ID); err == nil && store.IsTerminalRunStatus(now.Status) {
		return runAlreadyEnding, nil
	}
	return runNotEnded, nil
}

// ownedByAnotherReplica reports whether run's row names a replica other
// than this one, in a cluster.
func (s *Server) ownedByAnotherReplica(run store.Run) bool {
	return s.replicaStore != nil && run.ReplicaID != "" && run.ReplicaID != s.replicaID
}

// recordOwnerRemovedRuns writes the audit record of the runs a removal
// ended: the tenant and subject, the reason, and the run ids (never
// content).
func (s *Server) recordOwnerRemovedRuns(ctx context.Context, tenant, subject, reason string, runIDs []string) {
	if s.tokenAudit == nil {
		return
	}
	ev := audit.Event{
		Action: auditUserRunsCancelled, TargetTenant: tenant, TargetSubject: subject,
		AuthReason: reason, OwnerRemovedRunIDs: runIDs,
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		ev.ActorTenant, ev.ActorSubject = p.TenantID, p.Subject
	}
	if err := s.tokenAudit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "users: audit write of a removed user's runs failed", "err", err)
	}
}
