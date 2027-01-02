package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/errkind"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// resume.go — F42 / RFC X Phase 2: re-dispatch snapshotted paused runs.
//
// A snapshot captures pause_state='paused' runs as DATA (the run row + its
// transcript), but nothing backs them with a live goroutine on the target
// instance — so before this they were a stuck "running" zombie that
// `POST /v1/_resume` couldn't wake (409 not_paused: the runtime isn't paused,
// only the row). ResumePausedRuns reconstructs each paused run's loop from its
// transcript and re-enters loop.Run mid-conversation, so a mid-run experiment
// genuinely continues after a snapshot→restore or a process restart.
//
// Called from two places (see finishRestore + the boot wiring):
//   - after a snapshot restore writes the rows, on every transport that
//     restores (HTTP, gRPC, MCP), and
//   - at boot, scanning the store for any paused runs (crash recovery).
//
// WHAT A RESUMED RUN IS BUILT FROM: its own row and its run_config record
// (runConfigRecord), not from the definition as it stands now and not from
// whoever triggered the resume. The row gives its tenant, user, tier, starting
// model, interactive flag, parent run and operator-key / isolation bits. The
// record gives its sampling, tool choice, output format, compaction, context
// mode, budgets, run timeout, routing, interactive / review state, interruption
// narrowing, caller host narrowing, added and pinned hooks, a sub-run's spawn
// ceiling (its parent's volumes and fan-out width), and the definition it
// started on — an AgentDef version by id, a registered agent's row by digest,
// or the operator's static definition, read past any registered agent or
// AgentDef that has shadowed its name since; one gone or changed since fails
// the run, one in another tenant is refused. A row recorded before a piece of
// the record existed resumes that piece from the definition, as before —
// except a sub-run's inherited ceilings, which fail closed (no caller hosts,
// no volumes, serial fan-out).
//
// LIMITATIONS:
//   - Per-run SECRETS (UserBearer / named UserCredentials) are never persisted
//     with the run, so a resumed run can't restore them; a tool call that needs
//     ${run.user_bearer} / ${run.credentials.*} in an MCP header degrades.
//   - Run METADATA is not recorded: the loop is re-entered with none, so a
//     code-js orchestrator reads no metadata on its resumed turns.
//   - SKILLS are not pinned. The Skill tool loads the SkillDef version active
//     when it is called, for a live run and a resumed one alike; a skill loaded
//     before the pause stays as loaded, in the replayed transcript.
//   - The MODEL restored is the one the run STARTED on. A mid-run provider
//     fallback is not recorded on the row, so a resumed run does not continue
//     on the fallback target.
//   - A STATIC agent is pinned by kind, not by content. A run that started on
//     one resumes on the static definition as the operator's configuration
//     holds it at resume — an edit applied by a config reload in between is
//     followed, as every run of it follows the operator's yaml — and fails if
//     it was removed. A run recorded before the static marker existed resumes
//     by name, so a registered agent that has shadowed its name since takes
//     it over (an AgentDef shadow still fails it).
//   - Registered agents (dynamic_agents) are not carried by snapshots, so a
//     paused run of one restored on another instance fails unless the same
//     registration exists there, as stored.
//   - A run that was IDLE when paused (its conversation ends on an assistant
//     turn, not a pending user/tool_result) cannot re-enter the loop directly —
//     that would send the provider a trailing assistant turn. It is restored to
//     what it was doing instead: an interactive run waiting for input parks
//     again, a run held for review is held again, and a run waiting for its
//     background children waits for them again. An idle non-interactive run
//     that was none of these has nobody to wait for and is flagged failed.
//   - A run's poll-mode background children are rebuilt from its ledger
//     (resume_background.go); a restored child that is still running is
//     waited for wherever it runs. A child's timeout_ms is re-armed from its
//     run: the deadline the live clock would have reached (neither its
//     review holds nor the pauses it parked for count, the downtime before
//     its re-dispatch included).
//   - A RESIDENT child (Agent op=open) resumes as one — parked between sends,
//     or finishing its turn — filed in this instance's resident registry, so
//     its parent, resumed here with it, sends to it, polls and closes it by its
//     run id. Its idle TTL is the operator's: the one it was opened with is not
//     recorded. Paused runs resume children first, so a parent's first turn
//     finds its resident child registered.
//   - A TEAM WALK the run started in poll mode does not resume: it runs no
//     loop and lives on the instance that started it. One that ended before
//     the pause is read from its parent's ledger; one still running reads
//     failed as interrupted, and a row it left running is closed so.
//   - A sub-run whose PARENT has ended (or whose team walk is not here) is not
//     resumed into a run nobody reads: it ends cancelled, naming the parent's
//     end. The pass checks again once every run is resumed, for a parent that
//     ended meanwhile. A detached walk's members are the walk's, not its
//     starter's, and outlive that starter. A walk of any mode whose row a
//     restart left running is not here: its row is closed as interrupted.
//     (Mid-execution runs — the F42 repro — end on a clean tool_result boundary
//     and resume cleanly.)

// ResumePausedRuns re-dispatches every pause_state='paused' run found in the
// store. Returns the count successfully re-dispatched and any per-run warnings
// (a run whose agent no longer resolves, or that isn't auto-resumable, is
// flagged failed and counted as a warning, not a hard error). Safe to call when
// the store is nil (no-op) and idempotent: a run that is already live is left
// alone and is neither counted nor warned about (see resumePausedRunsReport).
func (s *Server) ResumePausedRuns(ctx context.Context) (int, []string) {
	r := s.resumePausedRunsReport(ctx)
	return r.Resumed, r.Warnings
}

// goDetached runs fn on a goroutine counted in s.detached (WaitDetached).
func (s *Server) goDetached(fn func()) {
	s.detached.Add(1)
	go func() {
		defer s.detached.Done()
		fn()
	}()
}

// WaitDetached waits until every goroutine counted in s.detached has
// returned, or ctx ends (its error is returned then). It does not stop them:
// a run that waits for input or a slot is ended through the cancel registry
// first.
func (s *Server) WaitDetached(ctx context.Context) error {
	done := make(chan struct{})
	safego.Go(ctx, "resume.wait_detached", func() {
		s.detached.Wait()
		close(done)
	})
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// resumeReport is what one resume pass did with the paused rows it found.
type resumeReport struct {
	Resumed int
	// AlreadyLive counts rows left untouched because a live loop still owns
	// them: in this process, or on another replica that is alive. Not a
	// failure — nothing was wrong with them — and not a warning.
	AlreadyLive int
	Warnings    []string
}

// errRunAlreadyLive is resumePausedRun's answer for a run a live loop still
// owns. It is returned before anything about the run is written.
var errRunAlreadyLive = errors.New("run is already live")

// resumeLivenessProbeTimeout bounds the replicas-table read that decides
// whether a run's owner is alive. The resume runs on a context with no
// deadline, and a hung database must not hang boot's resume pass.
const resumeLivenessProbeTimeout = 5 * time.Second

func (s *Server) resumePausedRunsReport(ctx context.Context) resumeReport {
	var r resumeReport
	if s.store == nil {
		return r
	}
	paused, err := s.store.ListPausedRuns(ctx)
	if err != nil {
		r.Warnings = []string{fmt.Sprintf("list paused runs: %v", err)}
		return r
	}
	var resumedChildren, refusedChildren []store.Run
	live := map[string]bool{} // resumed here, or found live
	for _, run := range childrenFirst(paused) {
		if err := s.resumePausedRun(run); err != nil {
			if errors.Is(err, errRunAlreadyLive) {
				r.AlreadyLive++
				live[run.ID] = true
				continue
			}
			r.Warnings = append(r.Warnings, fmt.Sprintf("run %s (%s): %v", run.ID, run.Agent, err))
			// A damaged volume reads the same on every try.
			if run.ParentRunID != "" && !errors.Is(err, store.ErrVolumeCorrupt) {
				refusedChildren = append(refusedChildren, run)
			}
			continue
		}
		r.Resumed++
		live[run.ID] = true
		if run.ParentRunID != "" {
			resumedChildren = append(resumedChildren, run)
		}
	}
	// A child is resumed before its parent, and checked against its parent as
	// it is (resumePausedRun). A parent that ended after that — cancelled
	// meanwhile, or a walk its own resume found interrupted — would leave the
	// child running for nobody; it is cancelled now.
	for _, run := range resumedChildren {
		if reason, orphaned := s.orphanedBy(ctx, run); orphaned {
			s.cancelReg.Cancel(run.AgentID, "cancelled on resume: "+reason)
		}
	}
	// A child refused by a store fault (its volume, its owner, its caller's
	// rules) stays paused for the next pass, but its parent may be running
	// again already and wait for it, and on one replica the boot pass is the
	// only one. So it is tried again here. Parents first: a refused child is
	// itself waited for by its own. The parent may be going because another
	// pass took it: that pass found this child claimed here, and leaves it to
	// this one. A refused run nobody waits for is left to the next pass.
	for _, run := range slices.Backward(refusedChildren) {
		if _, retrying := s.resumeRetries.Load(run.ParentRunID); retrying || live[run.ParentRunID] || s.runIsGoing(ctx, run.ParentRunID) {
			s.retryResume(run.ID)
		}
	}
	if r.Resumed > 0 || r.AlreadyLive > 0 || len(r.Warnings) > 0 {
		slog.Info("resume: re-dispatched paused runs", "resumed", r.Resumed, "already_live", r.AlreadyLive, "flagged", len(r.Warnings))
	}
	return r
}

// runIsGoing reports whether a run is running and not paused. A row that cannot
// be read counts as going: the caller then retries a child, which costs little,
// where the other mistake leaves a parent waiting for nothing.
func (s *Server) runIsGoing(ctx context.Context, runID string) bool {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		var nf *store.ErrNotFound
		return !errors.As(err, &nf)
	}
	return run.Status == store.RunRunning && run.PauseState != store.PauseStatePaused
}

// orphanedBy reports whether a sub-run's parent can no longer read or cancel
// it, and why: the parent's run has ended — or the parent is the team walk
// the run is a member of and its run is not here, which for a walk means it
// is gone (a walk's run never travels in a snapshot). Any other missing parent
// leaves the run to resume as it always did, as does a store fault.
//
// Only the DIRECT parent counts: a detached walk's members have the walk as
// their parent, not the run that started it, and outlive that starter as
// they did live. A row that has itself ended is not a run that would go on
// for nobody, and is left as it is.
//
// A walk whose row is still running but that is not live in this process is
// gone too — a restart on the same database leaves its row running, with no
// walk behind it, whatever mode it ran in — and its row is closed as
// interrupted. That holds because a walk's members run in the walk's own
// process: a member that reached this check is held by no live loop here
// and by no live replica (resumePausedRun asks pausedRunIsLive first, and the
// pass re-checks only runs it resumed itself), so neither is its walk. The
// walk row's own replica need not be asked: its members run where it runs.
func (s *Server) orphanedBy(ctx context.Context, run store.Run) (string, bool) {
	if run.ParentRunID == "" || isTerminalRunStatus(run.Status) {
		return "", false
	}
	isWalkMember := run.IsWalkMember()
	if isWalkMember {
		if _, live := s.walks.get(run.ParentRunID); live {
			return "", false
		}
	}
	walkGone := fmt.Sprintf("its team walk %s is not here: a walk does not survive a restart or move to another instance", run.ParentRunID)
	parent, err := s.store.GetRun(ctx, run.ParentRunID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			if isWalkMember {
				return walkGone, true
			}
			return "", false
		}
		slog.Warn("resume: read the run's parent failed", "run_id", run.ID, "parent_run_id", run.ParentRunID, "err", err)
		return "", false
	}
	if !isTerminalRunStatus(parent.Status) {
		if !isWalkMember {
			return "", false
		}
		s.finishRunFailedReason(parent.ID, walkLost, runStateMeta{
			RunID: parent.ID, AgentID: parent.AgentID, Agent: parent.Agent, UserID: parent.UserID,
			TenantID: parent.TenantID, ParentRunID: parent.ParentRunID, ParentContext: parent.ParentContext,
		})
		return walkGone, true
	}
	return fmt.Sprintf("its parent run %s ended (%s) before it was resumed", parent.ID, parent.Status), true
}

// cancelOrphanedRun ends a run row that has no loop behind it — a paused
// child not resumed because its parent is gone, or a row a cancel found
// nothing holding: cancelled with the reason, and no longer paused, so a
// later pass does not find it again.
//
// No loop will report this run's end, so its run_end hooks are fired here,
// once: by the caller that moved the row out of running, and by no other. The
// store ends only a running row but does not say whether a call was the one
// that did, so one canceller in this process ends a row at a time and reads
// it first; one that finds it already ended reports nothing.
func (s *Server) cancelOrphanedRun(run store.Run, reason string) {
	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	if _, taken := s.orphanEnds.LoadOrStore(run.ID, struct{}{}); taken {
		return // another canceller here is ending this row, with its reason
	}
	defer s.orphanEnds.Delete(run.ID)
	now, err := s.store.GetRun(ctx, run.ID)
	ended := err == nil && now.Status == store.RunRunning
	if err := s.store.FinishRun(ctx, run.ID, store.RunCancelled, reason, store.Usage{}, ""); err != nil {
		slog.Warn("resume: cancel orphaned run failed", "run_id", run.ID, "err", err)
		ended = false
	}
	if err := s.store.SetRunPauseState(ctx, run.ID, store.PauseStateRunning); err != nil {
		slog.Warn("resume: clear orphaned run's pause failed", "run_id", run.ID, "err", err)
	}
	meta := runStateMeta{
		RunID: run.ID, AgentID: run.AgentID, Agent: run.Agent, UserID: run.UserID, TenantID: run.TenantID,
		ParentAgentID: run.ParentAgentID, ParentRunID: run.ParentRunID, ParentContext: run.ParentContext,
	}
	s.publishRunState(meta, string(store.RunCancelled), reason, "")
	if ended {
		s.loadUnloopedRunHooks(run)
		s.observeRunEnd(meta, store.RunCancelled, reason, "", "")
	}
}

// loadUnloopedRunHooks resolves the hooks a run started with, from its
// record, for a run_end fired with no loop behind the run: a run's hooks are
// kept in memory only while its loop runs, and without them its end would be
// reported to nobody. They resolve as a resume resolves them — the versions
// the run pinned, under the same tenant rules — and observeRunEnd forgets them
// again.
//
// A run that pinned nothing (it carried no hooks, or predates the pins) fires
// none, rather than whatever its definitions say today. One whose definition
// or pinned hooks are gone fires none either, and says so.
func (s *Server) loadUnloopedRunHooks(run store.Run) {
	if s.hookDispatcher == nil || s.runHookSet(run.ID) != nil {
		return
	}
	rec, ok := decodeRunConfig(run.RunConfig)
	if !ok || rec.PinnedHooks == nil {
		return
	}
	ctx := rec.withTeamScope(context.Background())
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{UserID: run.UserID, AgentID: run.AgentID, TenantID: run.TenantID})
	def, _, err := s.resumedAgentDef(ctx, run, rec.AgentVersion)
	if err != nil {
		slog.Warn("hooks: run ended with no loop; its run_end hooks are not fired", "run_id", run.ID, "err", err)
		return
	}
	if added := rec.additions(); !added.Empty() {
		ctx = hooks.WithAdditions(ctx, added)
	}
	s.withResumedRunHooks(ctx, run, def, rec.PinnedHooks)
	if err := s.runHookSet(run.ID).Err(); err != nil {
		slog.Warn("hooks: run ended with no loop; its run_end hooks are not fired", "run_id", run.ID, "err", err)
	}
}

// childrenFirst orders paused runs so that a run comes after every paused
// descendant of it, otherwise keeping their order. A resumed parent may
// address its resident child by id at its first turn, which finds the child
// only once the child's own resume has registered it.
func childrenFirst(runs []store.Run) []store.Run {
	parentOf := make(map[string]string, len(runs))
	for _, r := range runs {
		parentOf[r.ID] = r.ParentRunID
	}
	// A run's depth counts its ancestors in the list. Bounded by the list's
	// length, so a cycle in corrupt rows cannot loop forever.
	depth := make(map[string]int, len(runs))
	for _, r := range runs {
		d := 0
		for p := r.ParentRunID; d < len(runs); p = parentOf[p] {
			if _, ok := parentOf[p]; !ok {
				break
			}
			d++
		}
		depth[r.ID] = d
	}
	out := slices.Clone(runs)
	slices.SortStableFunc(out, func(a, b store.Run) int { return depth[b.ID] - depth[a.ID] })
	return out
}

// pausedRunIsLive reports whether a live loop still owns a paused row, so the
// resume must not touch it. A row says pause_state='paused' both when it is
// restored data with no goroutine behind it and when its loop is alive and
// parked at a runtime pause; only the second is live. It is live when:
//   - this process holds it: its agent_id is in the cancel registry, or its
//     loop is registered with the pause manager; or
//   - its replica_id names ANOTHER replica whose heartbeat is fresh (by the
//     coordinators' own cutoff). Resuming it here would run the conversation
//     twice, once on each replica.
//
// A row naming this replica but held by nothing here, naming no replica, or
// naming a replica that is gone or stale is the crash-recovery case and is not
// live. Without a replicas table (single instance) only this process counts.
// A failed liveness read is an error, not "dead": resuming on a guess could
// start the second copy, while leaving the row paused costs only a later pass.
//
// An agent_id held here by a DIFFERENT run is neither: the row cannot be
// resumed under an id already in use, and it is refused before it is touched.
func (s *Server) pausedRunIsLive(ctx context.Context, run store.Run) (bool, error) {
	if live, err := s.heldInCancelRegistry(run); live || err != nil {
		return live, err
	}
	if s.pauseMgr.HoldsRun(run.ID) {
		return true, nil
	}
	if s.replicaStore == nil || run.ReplicaID == "" || run.ReplicaID == s.replicaID {
		return false, nil
	}
	probeCtx, stop := context.WithTimeout(ctx, resumeLivenessProbeTimeout)
	defer stop()
	alive, err := s.replicaStore.IsReplicaAlive(probeCtx, run.ReplicaID, coord.StaleReplicaThreshold)
	if err != nil {
		return false, fmt.Errorf("owning replica %q liveness: %w", run.ReplicaID, err)
	}
	return alive, nil
}

// heldInCancelRegistry reports whether this process's cancel registry holds
// the run's loop, and errors when its agent_id is held by some other run.
func (s *Server) heldInCancelRegistry(run store.Run) (bool, error) {
	e, ok := s.cancelReg.Get(run.AgentID)
	if !ok {
		return false, nil
	}
	if e.RunID != run.ID {
		return false, fmt.Errorf("agent_id %q is held by another live run (%s)", run.AgentID, e.RunID)
	}
	return true, nil
}

// releaseStoppedOwnersSlot gives back the shared per-user slot the stopped
// process that parked run took for it, once (RFC ES C4). The row records
// whether its admission took one; TakeRunUserSlot reports it to one caller
// only, so two passes, or two parks, never give back more than was taken —
// in particular nothing for a run admitted while the per-user cap was off,
// where a release would take back another run's slot. A row that records
// nothing (parked by an older binary) keeps the earlier rule: a top-level
// run a cluster process admitted (it carries that replica's id; a restored
// row does not). A single replica's counts went with its process, and
// ReleaseUserSlot does nothing there.
func (s *Server) releaseStoppedOwnersSlot(run store.Run) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	took, err := s.store.TakeRunUserSlot(ctx, run.ID)
	if err != nil {
		slog.Warn("resume: read the run's per-user slot failed; not giving it back", "run_id", run.ID, "err", err)
		return
	}
	switch took {
	case store.RunUserSlotHeld:
	case store.RunUserSlotUnrecorded:
		if run.ParentRunID != "" || run.ReplicaID == "" {
			return
		}
	default:
		return
	}
	s.sem.ReleaseUserSlot(ctx, run.TenantID, run.UserID)
}

// resumePausedRun re-dispatches ONE paused run under its EXISTING run_id (no
// CreateRun — the row already exists). It mirrors handleRuns' dispatch but
// seeds the conversation from the transcript (PriorMessages) instead of a fresh
// prompt, re-derives provider/model/tools/system-prompt from the agent def it
// started on (resumedAgentDef), and runs the loop in a detached background
// goroutine (no HTTP request backs it).
//
// It takes no context from its caller, on purpose. A restore resumes runs on
// the restore request's context, which carries the restoring operator's
// auth.Principal — and the principal readers (the def tools' admin bypass,
// tenantFromCtx, Context op=self) prefer that principal over the run's own
// identity, so each tenant's resumed run, and every sub-agent it spawned, acted
// as the operator. A resumed run is the run its row records, not whoever
// triggered the resume: it starts from an empty context, the one a boot resume
// has always had, and gets its identity, tenant, isolation, operator-key
// restriction and policies only from the row and its definition, stamped
// below. Nothing it needs comes from the caller — the boot path, which passes
// no values, is proof of that.
//
// The steps (resume_steps.go) run in this order, and the order is a rule:
//   - claim: the liveness check and the claim come before any store write. A
//     row a live loop owns is not ours, and a write to it corrupts what its
//     loop and the next snapshot read; the claim makes one pass the winner.
//   - endIfOrphaned: a child whose parent has ended is ended, not resumed.
//   - restoreRecord, stampConditions: the run's own record, and the facts a
//     condition reads, are on ctx before the first question that reads them —
//     the model the run resolves to is asked of the caller's rules.
//   - loadAgentDef, replayHistory, resolveRoute: the definition the run
//     started on, then its conversation, then the provider — an image in the
//     conversation needs a provider that can take it.
//   - defaultRunConfig, buildToolset, buildPrompt: the ACL removes tools
//     before the system prompt is built from them; the caller's host list
//     narrows only what the ACL left.
//   - restoreChildren, detectFanout, decideStart, armReview, systemSegments:
//     how the run comes back; every refusal that can fail the run is here,
//     before its session is taken and its row restamped.
//   - takeSession, then restampRow, openRunContext, registerCancel: the run
//     goes live only once nothing before it can refuse; registerCancel is the
//     last refusal (another copy here holds it).
//   - goLive onwards (runIdentity, recordingEmit, loopContext,
//     buildRunOptions, armResident, launch): the run is settled, wired and
//     handed to its goroutine. The owner's slot moves just before the launch.
//
// The two defers stay here, so they run when resumePausedRun returns: the
// first gives an unsettled row back as paused (or moves the owner's slot),
// the second releases the session unless the run's goroutine took it.
func (s *Server) resumePausedRun(run store.Run) error {
	// The starting request's client is re-stamped from the run's record with
	// its caller's set (recordedCallerACLFor, RFC FY Part E).
	// The tenant's policy as it is now: tightened during the pause, it binds.
	run.OperatorKeyRestricted = run.OperatorKeyRestricted || s.tenantDeniesOperatorKey(context.Background(), run.TenantID)
	r := &resumeAttempt{s: s, run: run, ctx: context.Background()}
	if err := r.claim(); err != nil {
		return err
	}
	defer func() {
		if !r.settled {
			s.unclaimPausedRun(run.ID)
			return
		}
		r.moveOwnerSlot()
	}()
	if err := r.endIfOrphaned(); err != nil {
		return err
	}
	r.restoreRecord()
	r.stampConditions()
	if err := r.loadAgentDef(); err != nil {
		return err
	}
	if err := r.replayHistory(); err != nil {
		return err
	}
	if err := r.resolveRoute(); err != nil {
		return err
	}
	r.defaultRunConfig()
	if err := r.resolveVolumes(); err != nil {
		return err
	}
	r.buildToolset()
	r.buildPrompt()
	r.restoreChildren()
	if err := r.detectFanout(); err != nil {
		return err
	}
	if err := r.decideStart(); err != nil {
		return err
	}
	r.armReview()
	r.systemSegments()
	if err := r.takeSession(); err != nil {
		return err
	}
	defer func() {
		if !r.handedOff {
			r.hold.release()
		}
	}()
	r.restampRow()
	r.openRunContext()
	if err := r.registerCancel(); err != nil {
		return err
	}
	r.goLive()
	r.runIdentity()
	r.recordingEmit()
	r.loopContext()
	r.buildRunOptions()
	r.armResident()
	r.launch()
	return nil
}

// resumedLaunch is what a resumed run's goroutine needs (runResumed).
type resumedLaunch struct {
	run       store.Run
	meta      runStateMeta
	runCtx    context.Context
	loopCtx   context.Context
	opts      loop.RunOptions
	emit      func(providers.Event)
	done      func(state string, capped *builtin.ChildCappedError) // a resident child's end; a no-op otherwise
	teardown  func()
	fanout    *fanoutParkInfo // a parked fan-out parent's; nil otherwise
	runEvents []store.Event
	stateful  bool
	slot      *concurrency.RunSlot
	hold      *sessionHold // a top-level run's session; nil for a sub-run
	route     resumedRoute
}

// sessionThroughRun is a session's transcript as a continuation of runID read
// it, with the run's own events: history is every event before the run's
// first, then the run's own — what RunOnce replayed at its start plus what the
// run did since — and stops there, so a later run of the session is not part
// of it. A run with no events of its own has no start to cut at: its history
// is empty, as it was before.
func sessionThroughRun(events []store.Event, runID string) (history, own []store.Event) {
	started := false
	for _, e := range events {
		switch {
		case e.RunID == runID:
			started = true
			own = append(own, e)
			history = append(history, e)
		case !started:
			history = append(history, e)
		}
	}
	if !started {
		return nil, nil
	}
	return history, own
}

// resumedStatefulSeed is a resumed stateful run's seed. A run that recorded a
// Σ of its own resumes from it. One that paused before its first Σ is seeded
// as RunOnce seeded it at its start (statefulContinuationSeed): from the
// session before the run, with the run's own messages as the fresh input —
// read as one history instead, a Σ an earlier run left mid-action took that
// action's result as the observation and lost the run's message. A session
// with no Σ either seeds from the run's own events, as before.
func resumedStatefulSeed(history, own []store.Event, cx *config.Context, local, interactive bool) statefulSeed {
	if seed := statefulSeedFromEvents(own, nil, interactive); seed.HasState {
		return seed
	}
	before := history[:len(history)-len(own)]
	if seed, ok := statefulContinuationSeed(before, cx, local, interactive, userInputSegments(own)); ok {
		return seed
	}
	return statefulSeedFromEvents(own, nil, interactive)
}

// userInputSegments is the prompt segments of a run's user_input events.
func userInputSegments(events []store.Event) []loop.PromptSegment {
	var segs []loop.PromptSegment
	for _, ev := range events {
		if ev.Type != "user_input" {
			continue
		}
		var s []loop.PromptSegment
		if err := json.Unmarshal(ev.Payload, &s); err == nil {
			segs = append(segs, s...)
		}
	}
	return segs
}

// runResumed runs a resumed run's loop, on its own goroutine: it reconciles a
// parked fan-out parent, takes a run slot, re-picks a queue-aware run's
// provider after waiting for it, asks the token budget, and runs the loop to
// its end.
func (s *Server) runResumed(l resumedLaunch) {
	run, meta, runCtx, emit := l.run, l.meta, l.runCtx, l.emit
	runOpts := l.opts
	// Panic-safe teardown: a panic must not crash the process (no
	// recoveryMiddleware wraps this detached goroutine) nor leak the run in
	// the cancel / steer / pause-barrier registries (a leaked pause entry
	// never parks, so every future Pause times out on a ghost).
	// While it waits — for a parked fan-out's children, for a run slot — a
	// top-level run lets its session's cluster lock go, as a queued
	// continuation does, and beats meanwhile so other replicas still count it
	// live (sessionAway).
	away := &sessionAway{s: s, hold: l.hold, runID: run.ID}
	requeue := false // its session stayed busy: back to paused, once torn down
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("resumed run panicked", "run_id", run.ID, "panic", rec)
			s.finishRunFailedReason(run.ID, fmt.Sprintf("panic: %v", rec), meta)
		}
		away.stopBeating()
		l.teardown()
		// After the teardown: a retry that ran before it would find the run
		// still registered (errRunAlreadyLive) and give up.
		if requeue {
			s.unclaimPausedRun(run.ID)
			s.runPhase("resume.requeue")
			s.retryResume(run.ID)
		}
	}()
	// RFC X Phase 3: reconcile a parked fan-out parent BEFORE acquiring a run
	// slot. The reconcile awaits this parent's children (which acquire their
	// OWN per-user slots when ResumePausedRuns re-dispatches them) — holding a
	// slot here while awaiting could deadlock the per-user semaphore. The
	// synthesized parallel_spawn tool_result is appended to PriorMessages so
	// loop.Run continues past the dangling tool_use. It runs on the loop's
	// context, which carries the parent's hooks and identity: a child that
	// finishes during the reconcile goes through the parent's
	// subagent_stop hooks there.
	if l.fanout != nil {
		// Its children may take long: the cluster lock is not held through
		// them. The local lock is, so no request on this replica takes the
		// session meanwhile; on another, the row's heartbeat refuses it.
		away.leave()
		toolResult, rerr := s.reconcileFanoutParent(l.loopCtx, run, l.runEvents, *l.fanout, emit)
		if rerr != nil {
			s.finishRunFailedReason(run.ID, "resume: reconcile fan-out parent: "+rerr.Error(), meta)
			return
		}
		if l.stateful {
			// The envelope IS the parked action's result, so it is the
			// observation — the stateful loop reads nothing else.
			runOpts.InitialObservation = toolResultText(toolResult)
		} else {
			runOpts.PriorMessages = append(runOpts.PriorMessages, toolResult)
		}
	}

	// A capped provider is not waited for here: each model call the resumed
	// loop makes takes its own slot in the provider's call lane, and waits
	// there for as long as the lane is full.

	// Respect the global run cap so a boot that resumes many runs doesn't
	// blow past MAX_CONCURRENT_RUNS. Acquired inside the goroutine so the
	// caller's resume loop never blocks. Wait, not AcquireForUser: the run
	// was admitted before its pause, so a full queue, the queue timeout or
	// the per-user cap must not turn it into a failed run — it queues
	// until a slot frees or it is cancelled. A top-level run is counted
	// against its user while it runs (WaitForUser), as it was before the
	// pause, without being refused at the cap; a sub-run never is.
	//
	// Its session's cluster lock is let go while it waits, as a queued
	// continuation's is (a queue of them would each pin a pool connection),
	// and taken back once it has its slot.
	s.runPhase("resume.slot")
	var release func()
	var aerr error
	sharedCount, waited := false, false
	if run.ParentRunID == "" {
		release, sharedCount, waited, aerr = s.sem.WaitForUser(runCtx, run.TenantID, run.UserID, l.slot, away.leave)
	} else if s.subRunsCapped() {
		// A slot of its own, as a live sub-run has; its parent's run takes the
		// tree's global one once it has its children's results.
		release, waited, aerr = s.subRuns.WaitSubRun(runCtx, l.slot, run.TenantID, run.UserID, away.leave)
	} else {
		release, waited, aerr = s.sem.Wait(runCtx, l.slot, away.leave)
	}
	if aerr != nil {
		if cancel.WasRequested(context.Cause(runCtx)) {
			s.finishRunWithCancel(context.WithoutCancel(runCtx), runCtx, run.ID, loop.RunResult{}, aerr, meta)
			return
		}
		s.finishRunFailedReason(run.ID, "resume: acquire run slot: "+aerr.Error(), meta)
		return
	}
	defer release()
	// Its session back before anything records the run as holding a slot:
	// still busy, the run goes back to paused, its slot is given back by the
	// release above, and a later pass resumes it — as a continuation that
	// finds the session busy is refused and tries again.
	if err := away.back(runCtx, run.SessionID); err != nil {
		slog.Warn("resume: the session is busy after the run waited; it goes back to paused", "run_id", run.ID, "err", err)
		requeue = true
		return
	}
	if sharedCount {
		// The row says the run holds a slot again, so a resume after this
		// process stops gives this one back (RFC ES C4). Unwritten, the
		// slot leaks rather than a later resume taking back another's.
		if err := s.store.MarkRunUserSlot(context.WithoutCancel(runCtx), run.ID); err != nil {
			slog.Warn("resume: record the run's per-user slot failed", "run_id", run.ID, "err", err)
		}
	}
	if waited {
		s.runPhase("resume.reresolve")
		s.repickAfterWait(&runOpts, l.route, run, l.stateful)
	}

	// The token budget, asked as a fresh run's start asks it: a run whose
	// (tenant, user) crossed a hard ceiling while it was paused, or while it
	// waited here, ends at the budget as the loop's own check ends one — and
	// a soft crossing is said once at its start.
	s.runPhase("resume.budget")
	var loopRes loop.RunResult
	var runErr error
	// The loop emits its own error event for most failures; the failure is
	// recorded again only when it adds something, as a detached run's is
	// (startDetachedLoop). Recorded unconditionally, a failed resume showed
	// the same failure twice where a fresh run shows it once.
	var loopErr lastErrorEvent
	runOpts.OnEvent = loopErr.watch(runOpts.OnEvent)
	if dec := s.limits.Check(run.TenantID, run.UserID); !dec.Allowed {
		loopRes, runErr = loop.RunResult{StopReason: loop.StopReasonTokenLimit}, &tokenLimitError{info: dec.Refusal}
	} else {
		for _, info := range dec.Soft {
			emit(providers.Event{Type: providers.EventLimit, Limit: &info})
		}
		s.runPhase("resume.loop")
		loopRes, runErr = s.runLoop(l.loopCtx, runOpts)
	}
	if runErr != nil {
		if ev := runErrorEvent(runErr); ev.ErrorInfo != nil || !loopErr.is(ev.Error) {
			emit(ev)
		}
	}
	s.finishRunWithCancel(context.WithoutCancel(runCtx), runCtx, run.ID, loopRes, runErr, meta)
	if runErr == nil {
		// A resident child that ended at its iteration limit hands its
		// last turn back as that error, as it does when it never paused.
		var capped *builtin.ChildCappedError
		if loopRes.StopReason == loop.StopReasonMaxIterations {
			capped = &builtin.ChildCappedError{Name: run.Agent, Limit: iterationLimitOf(runOpts), RunID: run.ID}
		}
		l.done("completed", capped)
	}
}

// repickAfterWait re-picks a queue-aware run's provider once it has waited for
// its run slot, as RunOnce re-picks a run that queued (resolveAfterQueue): the
// lane estimates it was routed on are stale by then. A new pick that would
// change whether the run is stateful is not taken: its history was rebuilt
// for the mode it had.
func (s *Server) repickAfterWait(opts *loop.RunOptions, r resumedRoute, run store.Run, stateful bool) {
	pid, p, m, e, ok := s.resolveAfterQueue(r.startCtx, r.def, run.TenantID, run.UserID, run.Agent, run.UserTier, run.OperatorKeyRestricted)
	if !ok || loop.StatefulMode(opts.Context, p.Capabilities().Local, run.Interactive) != stateful {
		return
	}
	opts.Provider, opts.Model, opts.Effort = p, m, e
	// The row names the model the run runs on, as RunOnce's start rewrites a
	// queued row's: a later resume restores the model the row names.
	if err := s.store.SetRunModel(context.Background(), run.ID, pid, m); err != nil {
		slog.Warn("resume: the run moved to another model but its row still names the old one", "run_id", run.ID, "model", m, "err", err)
	}
}

// sessionAway lets a resumed run's cluster session lock go while the run
// waits, and takes it back after. While it is let go the run's row beats a
// heartbeat: a row that waits without one goes stale, and the next request
// on the session from another replica would then find no live run and take
// a second turn. A nil hold (a sub-run, which holds no session) does nothing.
type sessionAway struct {
	s     *Server
	hold  *sessionHold
	runID string
	stop  func() // the heartbeat; nil while the lock is held
}

// leave lets the cluster lock go and starts beating. Idempotent.
func (a *sessionAway) leave() {
	if a.hold == nil || a.stop != nil {
		return
	}
	a.hold.releaseCluster()
	ctx, cancel := context.WithCancel(context.Background())
	a.stop = cancel
	beat := a.s.makeHeartbeat(a.runID)
	every := a.s.heartbeatStaleAfter() / 3
	safego.Go(ctx, "resume.session_away_heartbeat", func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if beat != nil {
					beat()
				}
			}
		}
	})
}

func (a *sessionAway) stopBeating() {
	if a.stop != nil {
		a.stop()
		a.stop = nil
	}
}

// back takes the cluster lock back, if it was let go, trying again through
// resumeBackoff as a parked run's next turn does (parkLock.resume): a
// contender holding it is usually a request about to be refused. The
// session's other runs are judged as a resume judges them.
func (a *sessionAway) back(ctx context.Context, sessionID string) error {
	if a.stop == nil {
		return nil
	}
	a.stopBeating()
	for i := 0; ; i++ {
		err := a.s.retakeSession(ctx, a.hold, sessionID, a.s.sessionLiveForResume, a.runID)
		if err == nil || !errors.Is(err, runner.ErrSessionBusy) || i == len(resumeBackoff) {
			return err
		}
		t := time.NewTimer(resumeBackoff[i])
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return err
		}
	}
}

// resumeRetryBackoff is how long a paused run whose resume was refused waits
// before each new try, about 16 minutes in all: a busy session is a turn in
// progress, which ends, and a store fault passes. The whole of it is within
// fanoutChildAwaitTimeout, which a waiting parent allows its child.
var resumeRetryBackoff = []time.Duration{500 * time.Millisecond, time.Second, 2 * time.Second, 5 * time.Second,
	15 * time.Second, 30 * time.Second, 60 * time.Second, 120 * time.Second, 120 * time.Second,
	120 * time.Second, 120 * time.Second, 120 * time.Second, 120 * time.Second, 120 * time.Second}

// retryIfBusy schedules retryResume when err is a busy session, and returns
// err.
func (s *Server) retryIfBusy(runID string, err error) error {
	if errors.Is(err, runner.ErrSessionBusy) {
		s.retryResume(runID)
	}
	return err
}

// retryResume tries again, in this process, to resume a run whose resume was
// refused and left it paused: its session was busy, or a store fault refused a
// child its parent waits for. Nothing else would on a single replica: the
// boot pass has run, the periodic pass needs a cluster, and /v1/_resume
// resumes the runtime, not paused rows. One retry per run at a time. It
// stops with the server (lifetime), when the run resumes, when it is no
// longer paused (another pass took it, or it ended) or gone, when its volume
// turns out to be damaged, or at the cap — the last two said loudly, since the
// row then stays paused until the next restart. A try whose read of the run
// fails is a try spent: the store is what was failing. While the runtime is
// paused (an operator's pause, or this process's shutdown) it claims nothing
// and waits, as the periodic pass does: a run started then would only park
// again, or be cut off.
func (s *Server) retryResume(runID string) {
	if _, pending := s.resumeRetries.LoadOrStore(runID, true); pending {
		return
	}
	life := s.lifetime()
	safego.Go(life, "resume.retry", func() {
		defer s.resumeRetries.Delete(runID)
		for i := 0; i < len(resumeRetryBackoff); {
			t := time.NewTimer(resumeRetryBackoff[i])
			select {
			case <-life.Done():
				t.Stop()
				return
			case <-t.C:
			}
			if s.pauseMgr.State() != pause.StateRunning {
				continue // the same wait again, not counted against the cap
			}
			i++
			run, err := s.store.GetRun(life, runID)
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return
			}
			if err != nil {
				slog.Warn("resume: reading a run to resume it again failed", "run_id", runID, "try", i, "err", err)
				continue
			}
			if run.Status != store.RunRunning || run.PauseState != store.PauseStatePaused {
				return
			}
			err = s.resumePausedRun(run)
			if err == nil || errors.Is(err, errRunAlreadyLive) {
				return
			}
			if errors.Is(err, store.ErrVolumeCorrupt) {
				slog.Error("resume: a paused run's volume is damaged; it stays paused until the volume is repaired and a later resume pass runs", "run_id", runID)
				return
			}
			// Refused again: the next try finds a run this one failed or
			// cancelled no longer paused, and stops. The error's text is not
			// logged, since a resolve failure can name provider configuration;
			// a run left paused has no reason on its row either.
			slog.Warn("resume: a paused run was refused again", "run_id", runID, "try", i, "session_busy", errors.Is(err, runner.ErrSessionBusy))
		}
		slog.Error("resume: a paused run was refused on every try; it stays paused until the next restart or resume pass", "run_id", runID)
	})
}

// resumedRoute is where a resumed run's model calls go, and the context and
// definition it was resolved with (resumeRoute).
type resumedRoute struct {
	ctx      context.Context // ctx with the recorded caller's client stamped
	startCtx context.Context // the resolve's: the ACL, the run-start and image marks
	acl      *authz.Effective
	def      config.AgentDef // the effective definition
	provider providers.Provider

	providerID, model, effort string
}

// resumeRoute compiles the caller's access-control rules the run started
// under and resolves the provider and model it resumes on. refusal, when not
// empty, is why the run is failed; an error without one leaves it paused.
func (s *Server) resumeRoute(ctx context.Context, run store.Run, runCfg runConfigRecord, agentDef config.AgentDef, prior []providers.Message) (r resumedRoute, refusal string, err error) {
	// RFC EY: the access-control rules that bound the run at its start — its
	// caller's, or the originating caller's a sub-run inherited — compiled
	// again now and applied as its start applied them. A set the record
	// names but that cannot be compiled leaves the run paused: resuming it on
	// its agent's full grants is the widening this exists to prevent. Compiled
	// before the run's model is resolved, so a `use model:` or `use tier:`
	// deny bound during the pause refuses the resume (RFC FY Part E).
	s.runPhase("resume.acl")
	ctx, acl, aerr := s.resumedACL(ctx, run, runCfg)
	if aerr != nil {
		return r, "", aerr
	}
	resolveCtx := ctx
	if acl != nil {
		resolveCtx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.ACL = acl })
	}
	// Resolved as a run start, with the replayed history's images marked, as
	// RunOnce resolves a continuation (runStartCtx): queue-aware routing reads
	// the lanes as they are now, and does not pass a run with an image to a
	// provider that cannot take it.
	resolveCtx = runStartCtx(resolveCtx, nil, prior)
	s.runPhase("resume.provider")
	// ONE effective definition, restored from the run's own record. A record the
	// definition no longer permits — a model withdrawn, a fan-out ceiling
	// lowered since the run started — falls back to the definition and says so
	// rather than failing the resume: refusing is a heavier answer than
	// resolving normally, and the run is otherwise fine.
	//
	// Note the direction on the fan-out ceiling: a stale record can only ever
	// have asked for LESS width than the definition allows, so the fallback is
	// the WIDER of the two, which is why it is reported.
	if ed, oerr := s.effectiveDef(ctx, run.TenantID, agentDef, runOverrides{
		Routing: runCfg.Routing, Resources: runCfg.Resources, Tuning: runCfg.Tuning,
	}); oerr == nil {
		agentDef = ed
	} else if errors.Is(oerr, modelconfig.ErrUnavailable) {
		return r, "", fmt.Errorf("resolve agent: %w", oerr)
	} else {
		slog.Warn("resume: the run had an override the definition no longer permits; resolving from the definition", "run_id", run.ID, "err", oerr)
	}
	providerID, model, effort, rerr := s.resolveAgentDef(resolveCtx, agentDef, run.TenantID, run.UserID, run.Agent, run.UserTier, run.OperatorKeyRestricted)
	if errors.Is(rerr, modelconfig.ErrUnavailable) {
		// Nothing is wrong with the run: it stays paused, to be tried again.
		return r, "", fmt.Errorf("resolve agent: %w", rerr)
	}
	if rerr != nil {
		return r, fmt.Sprintf("resolve provider/model: %v", rerr), fmt.Errorf("resolve agent: %w", rerr)
	}
	// RFC DD Gap 5: prefer the model the RUN was started with over whatever the
	// definition resolves to now. The row records it at CreateRun, and a
	// definition can be promoted, a pin can change, or tier availability can
	// move between pause and restore — so re-deriving silently routes a resumed
	// run somewhere the original never went, with nothing in the transcript
	// saying it moved.
	//
	// Re-validated, never merely trusted: the restored model must still be one
	// the CURRENT definition resolves to, so a promotion that dropped a model
	// cannot carry it back in through a snapshot. Falling back to the re-derived
	// value keeps legacy rows (no model recorded) working unchanged.
	//
	// SCOPE: run.Model is written once, at CreateRun. A mid-run provider
	// fallback emits EventProviderFallback but does not update the row, so this
	// restores the run's own STARTING model, not a fallback target. Recording
	// fallbacks on the row is a hot-path write and a separate decision.
	if run.Model != "" && run.Model != model {
		if pid, ok := s.providerForModel(ctx, agentDef, run.TenantID, run.UserID, run.Agent, run.UserTier, run.OperatorKeyRestricted, run.Model); ok {
			// The restored model is the one the run calls: asked of the
			// caller's current rules like any other (RFC FY Part E).
			if err := s.askPinnedModelUse(resolveCtx, run.Model); err != nil {
				return r, fmt.Sprintf("resolve provider/model: %v", err), fmt.Errorf("resolve agent: %w", err)
			}
			slog.Info("resume: restoring the run's started model", "run_id", run.ID, "model", run.Model, "definition_model", model)
			providerID, model = pid, run.Model
		} else {
			slog.Warn("resume: the run started on a model the definition no longer permits; using the definition's", "run_id", run.ID, "started_model", run.Model, "model", model)
		}
	}
	provider, perr := s.providerFor(ctx, run.TenantID, providerID)
	if perr != nil {
		return r, fmt.Sprintf("provider %q unavailable: %v", providerID, perr), fmt.Errorf("provider %q: %w", providerID, perr)
	}
	return resumedRoute{ctx: ctx, startCtx: resolveCtx, acl: acl, def: agentDef, provider: provider,
		providerID: providerID, model: model, effort: effort}, "", nil
}

// resumedAgentDef is the definition a paused run continues on: the one it
// started on, not the one its agent name resolves to now. A version promoted,
// forked or retired while the run was paused does not change it — a newer
// version may offer wider tools, a different prompt or different policies, and
// a pause is not a moment at which a run's capabilities may change.
//
//   - A team's own agent is read from the team version the run recorded
//     (its team scope), retired or not; a version deleted since fails the run.
//   - A recorded version is read by its id, retired or not (the rule a pinned
//     HookDef follows, see pinnedLookup).
//   - A record marking the operator's static configuration reads the static
//     definition again, by name but past the tiers that shadow it — a
//     registered agent or a tenant's AgentDef of the same name that appeared
//     since did not start the run. Static definitions are the operator's yaml,
//     which only the operator changes and every run of it follows; one removed
//     since fails the run.
//   - Any other record naming no version started on a registered agent — or on
//     the operator's yaml, recorded before the static marker was. It resolves
//     by name — unless the name now resolves to an AgentDef version, which is
//     not the definition it started on but one that has shadowed it since, or
//     the run started on a registered agent whose row has changed or gone
//     since (its recorded digest no longer matches).
//   - A run recorded before versions were resolves by name, as it always did.
//
// A child its parent pinned by def_id (runs.agent_def_id) ran on that version
// laid over its base, as the live spawn builds it; resume lays it over the same
// base.
//
// gone reports that the definition is not there to resume on — the run should
// be marked failed. A store fault is not that: the run stays paused, to be
// tried again.
func (s *Server) resumedAgentDef(ctx context.Context, run store.Run, ver *agentVersionRecord) (config.AgentDef, bool, error) {
	var def config.AgentDef
	if ver != nil && ver.TeamDefID != "" {
		// A team's own agent: read from the team version the run recorded, and
		// from nowhere else. Never by name — a global agent may have taken the
		// same full name since the team was deleted, and it is not the
		// definition this run started on.
		sc, ok := store.TeamScopeFromContext(ctx)
		local, isMember := strings.CutPrefix(run.Agent, sc.Team+"/")
		if !ok || sc.DefID != ver.TeamDefID || !isMember {
			return config.AgentDef{}, true, fmt.Errorf("agent %q: the run started on a team's own agent but does not record that team (version %s)", run.Agent, ver.TeamDefID)
		}
		d, found, err := s.teamLocalAgent(ctx, run.TenantID, sc, local)
		if err != nil {
			var gone *teamVersionGoneError
			return config.AgentDef{}, errors.As(err, &gone), err
		}
		if !found {
			return config.AgentDef{}, true, fmt.Errorf("agent %q: team %q version %s does not declare it", run.Agent, sc.Team, sc.DefID)
		}
		// A global agent that took the name while the run was paused: new
		// runs of the local one are refused (refuseSharedName); this one has
		// already run, so it finishes, and says so.
		//
		// A store fault here is not "no such agent": the run stays paused, to
		// be tried again, rather than resuming on an answer nobody read.
		held, herr := s.globalNameHeld(ctx, run.TenantID, run.Agent)
		if herr != nil {
			return config.AgentDef{}, false, fmt.Errorf("agent %q: could not check that no other agent holds its name: %w", run.Agent, herr)
		}
		if held {
			slog.Warn("resume: the run is a team's own agent and a global agent of that name exists now; they share agent-scoped state until one is renamed", "run_id", run.ID, "team", sc.Team, "agent", run.Agent)
		}
		def = d
	} else if ver != nil && ver.DefID != "" {
		row, gone, err := s.agentVersionRow(ctx, run, ver.DefID)
		if err != nil {
			return config.AgentDef{}, gone, err
		}
		d, ok := lookup.AgentFromDefRow(row)
		if !ok {
			return config.AgentDef{}, true, fmt.Errorf("agent %q: the version it started on (%s) is unreadable", run.Agent, ver.DefID)
		}
		def = d
	} else if ver != nil && ver.Static {
		d, ok := lookup.StaticAgent(s.cfg(), run.Agent)
		if !ok {
			return config.AgentDef{}, true, fmt.Errorf("agent %q: the static agent the run started on was removed from the configuration since it started", run.Agent)
		}
		def = d
	} else {
		d, ok := s.lookupAgent(ctx, run.TenantID, run.Agent)
		if !ok {
			return config.AgentDef{}, true, fmt.Errorf("agent %q no longer exists", run.Agent)
		}
		if ver != nil && d.DefID != "" {
			return config.AgentDef{}, true, fmt.Errorf("agent %q now resolves to AgentDef version %s, not the definition the run started on", run.Agent, d.DefID)
		}
		// A registered agent is re-registered in place, so its name resolving
		// is not enough: the row must still be the one the run started on. A
		// run recorded before the digest was carries none and is not checked.
		if ver != nil && ver.RegisteredSHA256 != "" && d.RegisteredSHA256 != ver.RegisteredSHA256 {
			return config.AgentDef{}, true, fmt.Errorf("agent %q: the registered agent the run started on was changed or removed since it started", run.Agent)
		}
		def = d
	}
	if run.AgentDefID != "" {
		row, gone, err := s.agentVersionRow(ctx, run, run.AgentDefID)
		if err != nil {
			return config.AgentDef{}, gone, err
		}
		def = pinnedSubAgentDef(def, row.Definition)
	}
	return def, false, nil
}

// agentVersionRow reads one AgentDef version of the run's agent by id, retired
// or not. It must be a version of the run's agent in the run's tenant or the
// shared one: the only rows its name can have resolved to. The bool is
// resumedAgentDef's gone.
func (s *Server) agentVersionRow(ctx context.Context, run store.Run, defID string) (store.AgentDefRow, bool, error) {
	if s.store == nil {
		return store.AgentDefRow{}, false, fmt.Errorf("agent %q: no store to read the version it started on", run.Agent)
	}
	row, err := s.store.AgentDefGet(ctx, defID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return store.AgentDefRow{}, true, fmt.Errorf("agent %q: the version it started on (%s) no longer exists", run.Agent, defID)
		}
		return store.AgentDefRow{}, false, fmt.Errorf("agent %q: read the version it started on (%s): %w", run.Agent, defID, err)
	}
	if row.Name != run.Agent || (row.TenantID != run.TenantID && row.TenantID != "") {
		return store.AgentDefRow{}, true, fmt.Errorf("agent %q: the version it recorded (%s) is not one of this agent's in the run's tenant", run.Agent, defID)
	}
	return row, false, nil
}

// resumedIdleTimeout is how long a resumed run waits parked for its operator
// before it ends (InteractiveIdleTimeout): as long as a live top-level run
// does, counted from its resume. A sub-run, a resident child among them,
// keeps its own lifecycle and waits as it always has.
func (s *Server) resumedIdleTimeout(run store.Run) time.Duration {
	if isSubRun(run) {
		return 0
	}
	return s.cfg().Env.InteractiveIdleTimeout
}

// resumedIdleExtend is a resumed run's IdleExtend (RFC HI D4, RFC HL B16): a
// top-level run's, as for a live one; a sub-run, which has no idle timeout,
// has none.
func (s *Server) resumedIdleExtend(run store.Run, stateful bool) func(context.Context, time.Time) time.Time {
	if isSubRun(run) {
		return nil
	}
	return laterIdleExtend(s.idleExtendFor(run.ID), s.workspaceHoldFor(run.ID, stateful))
}

// isSubRun reports whether a row is a spawned child. Every sub-run row carries
// parent_agent_id; parent_run_id came later, so either one marks it.
func isSubRun(run store.Run) bool {
	return run.ParentAgentID != "" || run.ParentRunID != ""
}

// resumedVolumePolicy is the volume confinement a resumed run gets back: the
// agent's own for a top-level run, and for a sub-run the same narrowing
// against its parent's policy it had live (childVolumePolicy), with the
// parent's policy rebuilt from the sub-run's record.
//
// A sub-run with no recorded ceiling (spawned before the record existed) fails
// CLOSED: confined to no volume at all. Its parent's bindings are unknown, and
// its definition's are exactly the widening this guards against. The empty
// policy is Active, not the zero value, so any child it spawns is narrowed to
// nothing too rather than resolved as if its parent were unconfined.
func (s *Server) resumedVolumePolicy(ctx context.Context, run store.Run, rec *spawnRecord, def config.AgentDef) (tools.VolumePolicyValue, error) {
	if !isSubRun(run) {
		return s.volumePolicyForAgent(ctx, def)
	}
	if rec == nil {
		slog.Warn("resume: sub-run has no recorded volume ceiling; its parent's volumes are unknown, so it resumes with none", "run_id", run.ID)
		return tools.VolumePolicyValue{Active: true}, nil
	}
	parent, err := s.recordedParentVolumes(ctx, rec.Volumes)
	if err != nil {
		return tools.VolumePolicyValue{}, err
	}
	return s.childVolumePolicy(ctx, parent, def)
}

// resumedCryptoPolicy is the Crypto grant a resumed run gets back: its
// agent's own for a top-level run, and for a sub-run the same narrowing against
// its parent's key scopes it had live, read from the spawn record.
//
// A sub-run with no record fails CLOSED with no key scope: its parent's grant
// is unknown, and its own definition's is exactly the widening the narrowing
// exists to prevent.
func resumedCryptoPolicy(run store.Run, rec *spawnRecord, def config.AgentDef) tools.CryptoPolicyValue {
	if !isSubRun(run) {
		return cryptoPolicyForAgent(def)
	}
	if rec == nil {
		return tools.CryptoPolicyValue{}
	}
	return subAgentCryptoPolicy(tools.CryptoPolicyValue{Scopes: rec.CryptoScopes}, def)
}

// resumedRestorePolicy is resumedCryptoPolicy for the restore grant (RFC HW): a
// sub-run with no spawn record fails closed with none.
func resumedRestorePolicy(run store.Run, rec *spawnRecord, def config.AgentDef) tools.RestorePolicyValue {
	if !isSubRun(run) {
		return restorePolicyForAgent(def)
	}
	if rec == nil {
		return tools.RestorePolicyValue{}
	}
	return tools.RestorePolicyValue{Scopes: tools.NarrowRestoreScopes(rec.RestoreScopes, def.RestoreScopes)}
}

// resumedReleasePolicy is resumedRestorePolicy for the document release grant
// (RFC IB): a sub-run with no spawn record fails closed with none.
func resumedReleasePolicy(run store.Run, rec *spawnRecord, def config.AgentDef) tools.ReleasePolicyValue {
	if !isSubRun(run) {
		return releasePolicyForAgent(def)
	}
	if rec == nil {
		return tools.ReleasePolicyValue{}
	}
	return tools.ReleasePolicyValue{Scopes: tools.NarrowReleaseScopes(rec.ReleaseScopes, def.ReleaseScopes)}
}

// resumedDocumentSyncPolicy is resumedReleasePolicy for the Document sync
// grant (RFC IC): a sub-run with no spawn record fails closed with none.
func resumedDocumentSyncPolicy(run store.Run, rec *spawnRecord, def config.AgentDef) tools.DocumentSyncPolicyValue {
	if !isSubRun(run) {
		return documentSyncPolicyForAgent(def)
	}
	if rec == nil {
		return tools.DocumentSyncPolicyValue{}
	}
	return tools.NarrowDocumentSync(tools.DocumentSyncFor(rec.DocumentSync), tools.DocumentSyncFor(def.DocumentSync))
}

// resumedToolModes is the tool modes a resumed run gets back: a top-level
// run's are its definition's; a sub-run's are its definition's with the read
// modes its parent held at spawn added again (tools.NarrowToolModes). A
// sub-run with no record holds every tool that can take a mode in its
// strictest mode: its parent's modes are unknown, and its own definition's
// alone is exactly the widening the sticky rule prevents.
func resumedToolModes(run store.Run, rec *spawnRecord, def config.AgentDef) map[string]string {
	if !isSubRun(run) {
		return def.ToolModes
	}
	if rec == nil {
		all := make(map[string]string, len(config.ToolModeTools))
		for tool := range config.ToolModeTools {
			all[tool] = config.StrictestToolMode(tool)
		}
		return tools.NarrowToolModes(all, def.ToolModes)
	}
	return tools.NarrowToolModes(rec.ToolModes, def.ToolModes)
}

// resumedGitRemote is the Git network grant a resumed run gets back (RFC FB):
// a top-level run its definition's (nil: agentRunPolicy reads it), and a
// sub-run its definition's narrowed again to its recorded parent's, as
// Inherit narrowed it live. A sub-run with no record fails CLOSED with no
// network, as resumedCryptoPolicy does: its parent's grant is unknown, and its
// own definition's is exactly the widening the narrowing exists to prevent.
func resumedGitRemote(run store.Run, rec *spawnRecord, def config.AgentDef) *tools.GitRemotePolicyValue {
	if !isSubRun(run) {
		return nil
	}
	v := tools.GitRemotePolicyValue{}
	if rec != nil {
		v = tools.NarrowGitRemote(tools.GitRemoteFor(rec.GitRemote), tools.GitRemoteFor(def.GitRemote))
	}
	return &v
}

// resumedWorkspace is the workspace grant a resumed run gets back (RFC GW):
// a top-level run its definition's (nil: agentRunPolicy reads it), and a
// sub-run its definition's narrowed again to its recorded parent's, as
// Inherit narrowed it live. A sub-run with no record fails CLOSED with no
// workspace access, as resumedGitRemote does: its parent's grant is unknown,
// and its own definition's is exactly the widening the narrowing prevents.
func resumedWorkspace(run store.Run, rec *spawnRecord, def config.AgentDef) *tools.WorkspacePolicyValue {
	if !isSubRun(run) {
		return nil
	}
	v := tools.WorkspacePolicyValue{}
	if rec != nil {
		v = tools.NarrowWorkspace(tools.WorkspaceFor(rec.Workspace), tools.WorkspaceFor(def.Workspace))
	}
	return &v
}

// resumedWebhooks is the outbound webhook grant a resumed run gets back (RFC
// HX): a top-level run its definition's (nil: agentRunPolicy reads it), and a
// sub-run its definition's narrowed again to its recorded parent's, as Inherit
// narrowed it live. A sub-run with no record fails CLOSED with no webhook, as
// resumedGitRemote does: its parent's grant is unknown, and its own
// definition's is exactly the widening the narrowing prevents.
func resumedWebhooks(run store.Run, rec *spawnRecord, def config.AgentDef) *tools.WebhookGrant {
	if !isSubRun(run) {
		return nil
	}
	v := tools.WebhookGrant{}
	if rec != nil {
		v = tools.NarrowWebhookGrant(tools.WebhookGrant{Names: rec.Webhooks}, tools.WebhookGrant{Names: def.Webhooks})
	}
	return &v
}

// recordedParentVolumes rebuilds the parent's volume policy a sub-run was
// spawned under. Names, modes and defaults come from the record; each root is
// resolved now, by the same lookup a fresh run uses, so the record can never
// introduce a path. A name that no longer resolves is dropped (narrower), and a
// volume that has since become read-only stays read-only.
func (s *Server) recordedParentVolumes(ctx context.Context, rec volumeCeilingRecord) (tools.VolumePolicyValue, error) {
	if !rec.Active {
		return tools.VolumePolicyValue{}, nil
	}
	out := tools.VolumePolicyValue{Active: true}
	if len(rec.Bindings) == 0 {
		// Not handed to volumePolicyForAgent: an empty list there means
		// "undeclared", which binds the operator's default volume.
		return out, nil
	}
	names := make([]string, 0, len(rec.Bindings))
	for _, b := range rec.Bindings {
		names = append(names, b.Name)
	}
	now := make(map[string]tools.VolumeBinding, len(names))
	held, err := s.volumePolicyForAgent(ctx, config.AgentDef{Volumes: names})
	if err != nil {
		return tools.VolumePolicyValue{}, err
	}
	for _, b := range held.Bindings {
		now[b.Name] = b
	}
	for _, b := range rec.Bindings {
		cur, ok := now[b.Name]
		if !ok {
			continue
		}
		out.Bindings = append(out.Bindings, tools.VolumeBinding{
			Name: b.Name, Root: cur.Root, ReadOnly: b.ReadOnly || cur.ReadOnly, Default: b.Default,
			Fence: cur.Fence,
		})
	}
	return out, nil
}

// flagRunUnresumable marks a paused run terminal so a restored-but-unresumable
// run isn't a permanent "running" zombie (the F42 symptom). Best-effort.
//
// RFC DD §2: refuse LOUDLY, with a category. The terminal status and the reason
// on the run row are only half of it — they are visible to someone already
// looking at the runs list. The person who cares is the one RE-ATTACHING to a
// conversation, and they read the transcript, which said nothing at all about
// why the run stopped. So the refusal is also written there as a classified
// error event.
//
// Every refusal is business / not retryable, and that is not a shortcut: none
// of them resolves by waiting or by asking again. A missing agent, a withdrawn
// provider, a fan-out that cannot be reconstructed, a run with no pending turn
// — each needs an operator, and an agent or a supervisor loop that retries them
// is burning attempts against a wall.
func (s *Server) flagRunUnresumable(run store.Run, reason string) {
	meta := runStateMeta{
		RunID:         run.ID,
		AgentID:       run.AgentID,
		Agent:         run.Agent,
		UserID:        run.UserID,
		TenantID:      run.TenantID,
		ParentAgentID: run.ParentAgentID,
		ParentRunID:   run.ParentRunID,
		ParentContext: run.ParentContext,
	}
	s.appendResumeRefusal(run, reason)
	// FinishRun also ends the row's pause, so no later pass finds it.
	s.finishRunFailedReason(run.ID, "resume failed: "+reason, meta)
}

// unclaimPausedRun gives a claimed row back as paused, for a resume that
// stopped before it dispatched or ended the run: a later pass tries it again.
// Compare-and-set: a run that ended meanwhile (a cancel) is left ended.
func (s *Server) unclaimPausedRun(runID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.store.UnclaimPausedRun(ctx, runID); err != nil {
		slog.Error("resume: give the run back as paused failed — it stays running with no loop until the stale-run sweeper ends it", "run_id", runID, "err", err)
	}
}

// appendResumeRefusal writes the refusal onto the run's own transcript, so it
// is there for whoever re-attaches. Best-effort by design: a store fault here
// must not stop the run being marked terminal, which is the part that keeps it
// out of the zombie state.
func (s *Server) appendResumeRefusal(run store.Run, reason string) {
	if s.store == nil || run.ID == "" {
		return
	}
	ev := providers.Event{
		Type:  providers.EventError,
		Error: "resume refused: " + reason,
		ErrorInfo: &errkind.Info{
			Category:  errkind.CategoryBusiness,
			Retryable: false,
			Description: "This run could not be restored and has been marked failed. " +
				"Re-running the resume will refuse again for the same reason; an operator has to act on it.",
		},
	}
	payload, err := json.Marshal(ev)
	if err != nil {
		return
	}
	bg, cancelFn := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFn()
	if aerr := s.store.AppendEvent(bg, run.ID, string(providers.EventError), payload); aerr != nil {
		slog.Warn("resume: could not record the refusal on the run's transcript", "run_id", run.ID, "err", aerr)
	}
}

// endsWithPendingTurn reports whether the reconstructed conversation ends on a
// turn the model is expected to answer (a user / tool_result message). A clean
// pause boundary (mid-tool-cycle) ends here; an idle-awaiting-input run ends on
// an assistant turn and is not auto-resumable.
func endsWithPendingTurn(msgs []providers.Message) bool {
	if len(msgs) == 0 {
		return false
	}
	return msgs[len(msgs)-1].Role == "user"
}

// --- RFC X Phase 3: parked fan-out parent reconcile ---------------------------

// fanoutParkInfo describes a detected parked fan-out parent: the parallel_spawn
// tool_use that never received a tool_result, plus its raw input (the
// authoritative spawn list, so the reconcile knows the full child count even
// when a child past the concurrency cap never started and thus has no ledger).
type fanoutParkInfo struct {
	toolUseID string
	input     json.RawMessage
}

// detectFanoutParent scans one run's transcript events for a parked fan-out
// parent: an Agent parallel_spawn tool_use that (a) has at least one
// spawn_child_started ledger event (so it IS a fan-out, not some other tool)
// and (b) has no matching tool_result (so the Phase-3 watcher parked it
// mid-wg.Wait before the envelope was emitted). Returns the dangling
// tool_use_id + its tool_call input. At most one tool_use can be unanswered at a
// pause boundary (the loop answers every tool_use within an iteration before
// the next), so the first unanswered ledger-backed id is the parked parent.
func detectFanoutParent(runEvents []store.Event) (fanoutParkInfo, bool) {
	answered := map[string]bool{}         // tool_use_id → has a tool_result
	hasLedger := map[string]bool{}        // tool_use_id → has ≥1 spawn_child_started
	input := map[string]json.RawMessage{} // tool_use_id → tool_call input
	for _, ev := range runEvents {
		switch ev.Type {
		case "tool_call":
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.ToolUse != nil {
				input[pe.ToolUse.ID] = pe.ToolUse.Input
			}
		case "tool_result":
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.ToolUse != nil {
				answered[pe.ToolUse.ID] = true
			}
		case string(providers.EventSpawnChildStarted):
			var pe providers.Event
			// A poll-mode child's call answered with its handle, so its spawn
			// is no parked fan-out.
			if err := json.Unmarshal(ev.Payload, &pe); err == nil && pe.SpawnChild != nil && pe.SpawnChild.Mode != "poll" {
				hasLedger[pe.SpawnChild.ToolUseID] = true
			}
		}
	}
	for tuID := range hasLedger {
		if !answered[tuID] {
			return fanoutParkInfo{toolUseID: tuID, input: input[tuID]}, true
		}
	}
	return fanoutParkInfo{}, false
}

// lastTurnIsSoleToolUse confirms the reconstructed conversation ends on an
// assistant turn whose ONLY tool_use is the fan-out tool_use_id. A turn with
// other tool_use blocks means the fan-out shared its iteration with sibling
// tools (also dangling) — not auto-reconcilable, see the caller.
func lastTurnIsSoleToolUse(msgs []providers.Message, toolUseID string) bool {
	if len(msgs) == 0 {
		return false
	}
	last := msgs[len(msgs)-1]
	if last.Role != "assistant" {
		return false
	}
	n, match := 0, false
	for _, c := range last.Content {
		if c.Type == "tool_use" {
			n++
			if c.ToolUseID == toolUseID {
				match = true
			}
		}
	}
	return n == 1 && match
}

// parseSpawnNames reads the authoritative child count + names from a
// parallel_spawn tool_call input. Used so the reconcile can produce a result
// entry even for a child that was never dispatched (blocked past the
// concurrency cap when the pause hit, so it has no ledger entry). Returns
// (0, nil) on any unmarshal problem — the caller falls back to the ledger count.
func parseSpawnNames(input json.RawMessage) (int, []string) {
	if len(input) == 0 {
		return 0, nil
	}
	var in struct {
		Spawns []struct {
			Name string `json:"name"`
		} `json:"spawns"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return 0, nil
	}
	names := make([]string, len(in.Spawns))
	for i, sp := range in.Spawns {
		names[i] = sp.Name
	}
	return len(in.Spawns), names
}

// reconcileFanoutParent reconstructs the parallel_spawn tool_result for a
// restored fan-out parent and returns it as a user(tool_result) Message to
// append to PriorMessages so the loop continues past the dangling tool_use.
//
// Per child index it prefers the durable spawn_child_result ledger event (a
// child that completed BEFORE the snapshot — whose run row isn't captured);
// otherwise it awaits the child run (re-dispatched independently by
// ResumePausedRuns) to terminal and reads its result. A child with no ledger
// entry (never dispatched — blocked past the concurrency cap when the pause
// hit) or one that can't be recovered becomes an error result the parent's
// model can choose to re-issue. The synthesized envelope matches
// executeParallelSpawn's exact JSON shape, and is also appended to the parent's
// transcript via emit so a re-attaching operator and any future re-snapshot
// see a complete tool cycle.
func (s *Server) reconcileFanoutParent(ctx context.Context, run store.Run, runEvents []store.Event, fanout fanoutParkInfo, emit func(providers.Event)) (providers.Message, error) {
	// Keep the parent's heartbeat fresh during the (possibly long) child await:
	// the parent's own loop heartbeat doesn't start until this returns, and the
	// stale-run sweeper (default 10m) would otherwise reap the parent
	// mid-reconcile if a child legitimately runs longer than the cutoff.
	hbStop := make(chan struct{})
	beat := s.makeHeartbeat(run.ID)
	safego.Go(ctx, "resume.fanout_heartbeat", func() {
		t := time.NewTicker(fanoutHeartbeatInterval)
		defer t.Stop()
		for {
			select {
			case <-hbStop:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				// One pulse at a time: a pulse that panicked must not stop
				// the rest, or the sweeper reaps the parent mid-reconcile.
				safego.Run(ctx, "resume.fanout_heartbeat", beat)
			}
		}
	})
	defer close(hbStop)

	// Gather the ledger keyed by child index.
	type childLedger struct {
		runID     string
		agent     string
		timeoutMs int
		result    *providers.SpawnChildEventInfo
	}
	children := map[int]*childLedger{}
	get := func(idx int) *childLedger {
		if c := children[idx]; c != nil {
			return c
		}
		c := &childLedger{}
		children[idx] = c
		return c
	}
	for _, ev := range runEvents {
		switch ev.Type {
		case string(providers.EventSpawnChildStarted):
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.SpawnChild == nil || pe.SpawnChild.ToolUseID != fanout.toolUseID {
				continue
			}
			c := get(pe.SpawnChild.Index)
			c.runID = pe.SpawnChild.RunID
			c.agent = pe.SpawnChild.Agent
			c.timeoutMs = pe.SpawnChild.TimeoutMs
		case string(providers.EventSpawnChildResult):
			var pe providers.Event
			if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.SpawnChild == nil || pe.SpawnChild.ToolUseID != fanout.toolUseID {
				continue
			}
			c := get(pe.SpawnChild.Index)
			scCopy := *pe.SpawnChild
			c.result = &scCopy
			if c.agent == "" {
				c.agent = pe.SpawnChild.Agent
			}
		}
	}

	// Child count must span every index we have a ledger row for — derive it
	// from the HIGHEST observed index, not len(children): the dispatched set can
	// be sparse (a child past the concurrency cap never emitted a started event,
	// and goroutine scheduling means the dispatched indices aren't a contiguous
	// prefix), so len(children) could be < maxIndex+1 and the loop below would
	// silently drop the highest-index child's real result. parseSpawnNames then
	// widens it further to the authoritative input count (covers a never-
	// dispatched tail) when the persisted tool_call input is still parseable.
	count := 0
	for idx := range children {
		if idx+1 > count {
			count = idx + 1
		}
	}
	var names []string
	if n, nm := parseSpawnNames(fanout.input); n > count {
		count = n
		names = nm
	}
	if count == 0 {
		return providers.Message{}, fmt.Errorf("fan-out tool_use %s has no children to reconcile", fanout.toolUseID)
	}

	results := make([]builtin.ParallelSpawnResult, count)
	for i := 0; i < count; i++ {
		c := children[i]
		name := ""
		if c != nil {
			name = c.agent
		}
		if name == "" && i < len(names) {
			name = names[i]
		}
		switch {
		case c != nil && c.result != nil:
			// Completed before the snapshot — durable result in the ledger.
			results[i] = builtin.ParallelSpawnResult{Index: i, Agent: c.result.Agent, Ok: c.result.Ok, Output: c.result.Output, Error: c.result.Error, State: c.result.State, RunID: c.result.RunID, Status: c.result.Status}
		case c != nil && c.runID != "":
			// Still running (parked) at snapshot → re-dispatched independently
			// by ResumePausedRuns. Await it + read its result, which has not
			// yet been through the parent's subagent_stop hooks. Its
			// timeout_ms, which lived only on the parent's lost goroutine, is
			// re-armed from its run.
			results[i] = s.resumedChildThroughStop(ctx, s.awaitChildResult(ctx, i, name, c.runID, c.timeoutMs), c.runID)
		default:
			results[i] = builtin.ParallelSpawnResult{Index: i, Agent: name, Ok: false,
				Error: "child was not dispatched before the snapshot; re-issue if its result is required"}
		}
	}

	envelope := struct {
		Results []builtin.ParallelSpawnResult `json:"results"`
	}{Results: results}
	body, err := json.Marshal(envelope)
	if err != nil {
		return providers.Message{}, fmt.Errorf("marshal parallel_spawn envelope: %w", err)
	}

	// Persist the synthesized tool_result to the parent's transcript so a
	// re-attaching operator AND any future re-snapshot see a complete cycle.
	// makeRecordingEmit stores it under the parent's run id (mutex-guarded).
	//
	// The envelope is marked not captured: whether a child's agent never
	// captures content was known on the parent's lost goroutine only, so a
	// resumed envelope is held to the stricter rule rather than risk handing
	// a never child's answer to the parent's captured input.
	emit(providers.Event{
		Type:               providers.EventToolResult,
		ToolUse:            &providers.ToolUse{ID: fanout.toolUseID},
		Text:               string(body),
		ContentNotCaptured: true,
	})

	return providers.Message{
		Role: "user",
		Content: []providers.ContentBlock{{
			Type:        "tool_result",
			ToolUseID:   fanout.toolUseID,
			Text:        string(body),
			NotCaptured: true,
		}},
	}, nil
}

// resumedChildThroughStop passes the result of a child that finished after the
// snapshot through the parent's subagent_stop hooks, as parallel_spawn would
// have: it records a child's result only once the hooks have seen it, so a
// ledger result is already through them and this one is not. A refusal
// replaces the result with the reason, as a live refusal does.
func (s *Server) resumedChildThroughStop(ctx context.Context, r builtin.ParallelSpawnResult, childRunID string) builtin.ParallelSpawnResult {
	status := string(store.RunCompleted)
	var runErr error
	if !r.Ok {
		status, runErr = string(store.RunFailed), errors.New(r.Error)
	}
	out, err := s.subagentStop(ctx, r.Agent, childRunID, status, r.Output, runErr)
	switch {
	case err == nil:
		r.Output = out
	case err != runErr:
		r = builtin.ParallelSpawnResult{Index: r.Index, Agent: r.Agent, Ok: false, Error: err.Error(), RunID: r.RunID}
	}
	return r
}

// fanoutChildPollInterval / fanoutChildAwaitTimeout bound the reconcile's wait
// for a re-dispatched child to reach terminal. The timeout is a backstop: a
// model-driven child has no run timeout of its own (only a code-js child has
// a run_timeout budget), so this bounds the parent's wait on a child that
// never finishes; the stale-run sweeper reaps a child whose heartbeat stops.
// Generous so a long-running solver child still resolves to a real result
// rather than a timeout error.
const (
	fanoutChildPollInterval = 500 * time.Millisecond
	fanoutChildAwaitTimeout = 30 * time.Minute
	// fanoutChildMaxErrPolls bounds how long a persistent NON-ErrNotFound store
	// error (DB outage) is retried before awaitChildTerminal surfaces it — ~10s
	// at the 500ms poll interval, vs silently burning the full 30m backstop.
	fanoutChildMaxErrPolls = 20
	// fanoutHeartbeatInterval keeps the parent's last_heartbeat_at fresh during
	// the await. Well under the sweeper's default 10m StaleAfter; matches the
	// cadence the loop itself would heartbeat at once it starts.
	fanoutHeartbeatInterval = 30 * time.Second
)

// awaitChildResult awaits one re-dispatched child to terminal and maps it to a
// builtin.ParallelSpawnResult: completed → ok + the child's final text (prefixed exactly like
// runSubAgent so it reads identically to a live collection); failed/cancelled →
// an error result. A child whose row was never captured (the narrow race where
// it completed in the instant before the snapshot, so pause_state never flipped
// to 'paused') resolves to an error result via awaitChildTerminal's fast-fail.
//
// A child started with timeout_ms > 0 is held to it again: past the bound it
// is cancelled and answered as timed out, the row the live call would have
// written.
func (s *Server) awaitChildResult(ctx context.Context, index int, name, childRunID string, timeoutMs int) builtin.ParallelSpawnResult {
	var clk *resumedChildClock
	if timeoutMs > 0 {
		clk = &resumedChildClock{bound: time.Duration(timeoutMs) * time.Millisecond}
	}
	child, err := s.awaitChildTerminal(ctx, childRunID, clk)
	if errors.Is(err, errResumedChildTimedOut) {
		if name == "" {
			name = child.Agent
		}
		// Its row too when no live loop holds it, so the child the parent is
		// told timed out is not resumed later.
		s.cancelRunWherever(ctx, child, cancel.ReasonFromCause(builtin.ChildTimeoutCause(timeoutMs)))
		return builtin.ParallelSpawnResult{Index: index, Agent: name, Ok: false,
			Error: builtin.ChildTimedOutMessage(name, timeoutMs, childRunID), RunID: childRunID, Status: "timeout"}
	}
	if err != nil {
		return builtin.ParallelSpawnResult{Index: index, Agent: name, Ok: false,
			Error: fmt.Sprintf("await child run %s: %v", childRunID, err), RunID: childRunID}
	}
	if name == "" {
		name = child.Agent
	}
	switch child.Status {
	case store.RunCompleted:
		out := s.childFinalText(ctx, child)
		if out == "" {
			out = fmt.Sprintf("(sub-agent %q completed with no final text)", name)
		}
		if child.StopReason == loop.StopReasonMaxIterations {
			return builtin.ParallelSpawnResult{Index: index, Agent: name, Ok: false, Error: builtin.ChildCappedMessage(name, recordedIterationLimit(child), childRunID),
				Output: formatSubAgentOutput(child.AgentID, childRunID, out), RunID: childRunID, Status: builtin.ChildStatusMaxIterations}
		}
		if builtin.UnfinishedStop(child.StopReason) {
			return builtin.ParallelSpawnResult{Index: index, Agent: name, Ok: false, Error: builtin.ChildStopMessage(name, childRunID, child.StopReason),
				Output: formatSubAgentOutput(child.AgentID, childRunID, out), RunID: childRunID, Status: tools.ChildCancelled}
		}
		return builtin.ParallelSpawnResult{Index: index, Agent: name, Ok: true,
			Output: formatSubAgentOutput(child.AgentID, childRunID, out), RunID: childRunID}
	default:
		msg := child.ErrorMsg
		if msg == "" {
			msg = string(child.Status)
		}
		return builtin.ParallelSpawnResult{Index: index, Agent: name, Ok: false, Error: msg, RunID: childRunID}
	}
}

// errResumedChildTimedOut is awaitChildTerminal's answer for a child whose
// re-armed timeout_ms ran out before it ended.
var errResumedChildTimedOut = errors.New("the child's timeout_ms ran out")

// resumedChildClock is a re-dispatched child's timeout_ms, re-armed from its
// run: the bound runs from the run's start, and neither the time the run
// spent held for a verdict nor the time it spent paused is counted. Its
// transcript says when each hold began and ended; its record says when each
// pause did (runConfigRecord.Pauses). A hold and a pause that overlap are
// left out once. The deadline is the instant the live clock would have
// reached.
type resumedChildClock struct {
	bound     time.Duration
	seq       int64            // the run's events read so far
	holds     []stopSpan       // the holds that have ended
	heldSince time.Time        // the start of the hold still open, or zero
	pauses    []runPauseRecord // the run's pauses, as its record last read
	folded    *runPauseFold    // the pauses folded out of them, likewise
}

// stopSpan is a stretch the clock was stopped; to is zero while it lasts.
type stopSpan struct{ from, to time.Time }

// resumedChildClockPage bounds one read of a bounded child's events.
const resumedChildClockPage = 500

// stoppedClockRecheckMin is the least a stopped clock waits before it is
// read again (nextCheck).
const stoppedClockRecheckMin = time.Second

// expired brings the clock up to date from the child's row and events and
// reports whether its bound has run out: never while a hold or a pause is
// open. A read that fails leaves the clock running on what it has read.
func (c *resumedChildClock) expired(ctx context.Context, st store.Store, child store.Run, now time.Time) bool {
	if child.StartedAt.IsZero() {
		return false
	}
	c.readPauses(child.RunConfig)
	if err := c.readEvents(ctx, st, child.ID); err != nil && ctx.Err() == nil {
		slog.Warn("resume: read fan-out child's events failed", "run_id", child.ID, "err", err)
	}
	at, stopped := c.deadline(child.StartedAt)
	return !stopped && !now.Before(at)
}

// readEvents reads the run's events the clock has not read yet. On a failed
// read the clock keeps what it read before it.
func (c *resumedChildClock) readEvents(ctx context.Context, st store.Store, runID string) error {
	for {
		page, err := st.GetRunEventsSince(ctx, runID, c.seq, resumedChildClockPage)
		if err != nil {
			return err
		}
		c.observe(page)
		if len(page) < resumedChildClockPage {
			return nil
		}
	}
}

// readPauses takes the run's pauses from its record as it reads now. A run
// without a readable record has none recorded.
func (c *resumedChildClock) readPauses(raw json.RawMessage) {
	if len(raw) == 0 {
		return
	}
	if rec, ok := decodeRunConfig(raw); ok {
		c.pauses, c.folded = rec.Pauses, rec.PausesFolded
	}
}

// deadline is when the bound runs out for a run started at start, and
// whether a hold or a pause is open — the clock is stopped then, and the
// deadline moves on by the stop's length once it ends.
func (c *resumedChildClock) deadline(start time.Time) (time.Time, bool) {
	stopped, openSince := c.stopped(start)
	return start.Add(c.bound + stopped), !openSince.IsZero()
}

// nextCheck is when the clock should next be read: its deadline while it
// runs. While it is stopped, the earliest instant it could run out if the
// stop ended now — the time it had left when the stop began, from now — so
// the end of a pause, which nothing announces, is still read before the
// deadline it moves to.
func (c *resumedChildClock) nextCheck(start, now time.Time) time.Time {
	stopped, openSince := c.stopped(start)
	at := start.Add(c.bound + stopped)
	if openSince.IsZero() {
		return at
	}
	return now.Add(max(at.Sub(openSince), stoppedClockRecheckMin))
}

// stopped merges the holds and the pauses — none counted before start, an
// overlap counted once — into the time they stopped the clock that has
// ended, and when the stop still open began (zero when none is). What was
// folded out of the record's pauses is counted as folded, and nothing else
// before the fold's end.
func (c *resumedChildClock) stopped(start time.Time) (ended time.Duration, openSince time.Time) {
	if c.folded == nil {
		return mergedStops(c.spans(), start, time.Time{})
	}
	ended, openSince = mergedStops(c.spans(), maxTime(start, c.folded.Until), time.Time{})
	return ended + time.Duration(c.folded.StoppedNs), openSince
}

// spans is every stretch the clock was stopped for that it knows of: its
// holds, the one still open, and its pauses.
func (c *resumedChildClock) spans() []stopSpan {
	spans := append([]stopSpan(nil), c.holds...)
	if !c.heldSince.IsZero() {
		spans = append(spans, stopSpan{from: c.heldSince})
	}
	for _, p := range c.pauses {
		sp := stopSpan{from: p.Since}
		if p.Until != nil {
			sp.to = *p.Until
		}
		spans = append(spans, sp)
	}
	return spans
}

// mergedStops merges spans within [from, to) — to zero for no end, and an
// open span ending at to when there is one — an overlap counted once, into
// the time they cover that has ended and when the stretch still open began.
func mergedStops(spans []stopSpan, from, to time.Time) (ended time.Duration, openSince time.Time) {
	for i := range spans {
		if spans[i].from.Before(from) {
			spans[i].from = from
		}
		if !to.IsZero() && (spans[i].to.IsZero() || spans[i].to.After(to)) {
			spans[i].to = to
		}
	}
	slices.SortFunc(spans, func(a, b stopSpan) int { return a.from.Compare(b.from) })
	var cur *stopSpan
	for i := range spans {
		sp := spans[i]
		if !sp.to.IsZero() && !sp.to.After(sp.from) {
			continue // outside [from, to), or empty
		}
		if cur != nil && (cur.to.IsZero() || !sp.from.After(cur.to)) {
			if !cur.to.IsZero() && (sp.to.IsZero() || sp.to.After(cur.to)) {
				cur.to = sp.to // overlaps: extends the stretch
			}
			continue
		}
		if cur != nil {
			ended += cur.to.Sub(cur.from)
		}
		cur = &sp
	}
	if cur != nil {
		if cur.to.IsZero() {
			return ended, cur.from
		}
		ended += cur.to.Sub(cur.from)
	}
	return ended, time.Time{}
}

// observe reads more of the run's events: an awaiting_review opens a hold,
// whatever leaves it (the verdict's feedback turn, the end) closes it.
func (c *resumedChildClock) observe(events []store.Event) {
	for _, ev := range events {
		c.seq = max(c.seq, ev.Seq)
		switch {
		case ev.Type == string(providers.EventAwaitingReview):
			if c.heldSince.IsZero() {
				c.heldSince = ev.Timestamp
			}
		case !c.heldSince.IsZero() && slices.Contains(awaited.HoldEndingEvents, ev.Type):
			c.holds = append(c.holds, stopSpan{from: c.heldSince, to: ev.Timestamp})
			c.heldSince = time.Time{}
		}
	}
}

// awaitChildTerminal polls a child run row until it reaches a terminal status
// or a backstop deadline elapses, returning early on:
//   - a persistent ErrNotFound (the row wasn't captured in the snapshot — the
//     narrow race where the child completed in the instant before capture);
//   - a persistent NON-ErrNotFound store error (a DB outage shouldn't burn the
//     whole backstop silently — surface it after a short streak).
//
// A child that a CONCURRENT pause re-parks (pause_state set, Status still
// 'running') is alive, not wedged: while the runtime is paused its presence
// RESETS the deadline so a long second pause doesn't turn a healthy parked
// child into a spurious timeout error. ctx (the parent's runCtx) cancellation —
// operator cancel — always wins.
// clk, when set, is the child's own timeout_ms: past it the child's row is
// returned with errResumedChildTimedOut.
func (s *Server) awaitChildTerminal(ctx context.Context, childRunID string, clk *resumedChildClock) (store.Run, error) {
	tick := time.NewTicker(fanoutChildPollInterval)
	defer tick.Stop()
	backstop := fanoutChildAwaitTimeout
	if s.childAwaitBackstop > 0 {
		backstop = s.childAwaitBackstop
	}
	deadline := time.Now().Add(backstop)
	notFoundStreak, errStreak := 0, 0
	for {
		run, err := s.store.GetRun(ctx, childRunID)
		switch {
		case err == nil:
			notFoundStreak, errStreak = 0, 0
			if isTerminalRunStatus(run.Status) {
				return run, nil
			}
			// Nothing is cut while the runtime is paused: a child that
			// recorded no pause is counted, but only once it runs again.
			if clk != nil && !s.runtimePaused() && clk.expired(ctx, s.store, run, time.Now()) {
				return run, errResumedChildTimedOut
			}
			// Re-parked by a concurrent pause → don't penalize parked time. A
			// child paused while the runtime runs is one whose resume was
			// refused, and its wait counts: nothing may ever resume it.
			if s.runtimePaused() && (run.PauseState == store.PauseStatePaused || run.PauseState == store.PauseStatePausing) {
				deadline = time.Now().Add(backstop)
			}
		default:
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				notFoundStreak++
				if notFoundStreak >= 3 {
					return store.Run{}, fmt.Errorf("child run not found (not captured in snapshot)")
				}
			} else if errStreak++; errStreak >= fanoutChildMaxErrPolls {
				return store.Run{}, fmt.Errorf("get child run: %w", err)
			}
		}
		if time.Now().After(deadline) {
			return store.Run{}, fmt.Errorf("child run %s did not reach terminal within %s", childRunID, backstop)
		}
		select {
		case <-ctx.Done():
			return store.Run{}, ctx.Err()
		case <-tick.C:
		}
	}
}

// formatSubAgentOutput wraps a sub-agent's final text with the parseable
// "[sub-agent agent_id=... run_id=...]" header the parent agent's model reads
// to attribute child output — and, from run_id, to address the child's run
// afterwards. run_id sits inside the same bracket so every reader that strips
// the header ("[sub-agent" up to the first "]") keeps working. Shared by the
// live collection path (runSubAgent) and the cross-instance reconcile
// (awaitChildResult) so the wire contract can't drift.
func formatSubAgentOutput(agentID, runID, finalText string) string {
	if runID == "" {
		return fmt.Sprintf("[sub-agent agent_id=%s]\n%s", agentID, finalText)
	}
	return fmt.Sprintf("[sub-agent agent_id=%s run_id=%s]\n%s", agentID, runID, finalText)
}

// runInputFromEvents rebuilds a run's untrusted input, and its trusted text,
// from the user_input event it was started with, which holds the caller's
// blocks unflattened. A resumed loop has only a system segment to read, so
// without this a code-js script would see input.untrusted or
// input.trusted_prompt change from what it read before the pause (and diverge
// on replay), and a forwarded reference would resolve to nothing.
//
// The FIRST user_input is the one: that is the turn the loop was given when
// the run began, which is what the value is taken from on a run that was
// never paused. Later ones are messages sent to it while it ran.
//
// The untrusted list is never nil: nil would tell the loop to read both values
// from its segments. An unreadable event yields no trusted text rather than
// any text read from the flattened conversation, which holds the untrusted
// blocks too.
func runInputFromEvents(runEvents []store.Event) ([]tools.UntrustedInput, string) {
	for _, ev := range runEvents {
		if ev.Type != "user_input" {
			continue
		}
		var segs []loop.PromptSegment
		if err := json.Unmarshal(ev.Payload, &segs); err != nil {
			break
		}
		return loop.UntrustedOf(segs), loop.TrustedTextOf(segs)
	}
	return []tools.UntrustedInput{}, ""
}

// childFinalText reads a completed child's final assistant text from its
// transcript — the same last-assistant-text that runSubAgent surfaces via
// loop.RunResult.FinalText. Returns "" if the transcript is unreadable or has
// no assistant text (the caller substitutes a "no final text" placeholder).
func (s *Server) childFinalText(ctx context.Context, child store.Run) string {
	return s.runFinalText(ctx, child)
}

// runFinalText is the text of the run's last assistant turn, "" when there is
// none. Compactions are left out of the replay: they rewrite what the model is
// sent, not what it answered, and one made while the run is held or parked
// would otherwise put its own acknowledgement in the answer's place.
func (s *Server) runFinalText(ctx context.Context, run store.Run) string {
	if run.SessionID == "" {
		return ""
	}
	events, err := s.store.GetTranscript(ctx, run.SessionID)
	if err != nil {
		return ""
	}
	runEvents := make([]store.Event, 0, len(events))
	for _, e := range events {
		if e.RunID == run.ID && e.Type != string(providers.EventContextCompaction) {
			runEvents = append(runEvents, e)
		}
	}
	msgs := replayTranscript(runEvents)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].Role != "assistant" {
			continue
		}
		var b strings.Builder
		for _, c := range msgs[i].Content {
			if c.Type == "text" {
				b.WriteString(c.Text)
			}
		}
		return b.String()
	}
	return ""
}

// providerForModel reports which provider serves `want` for this agent AS THE
// DEFINITION STANDS NOW, or false when the definition no longer offers it.
//
// It exists for RFC DD Gap 5: a resumed run should come back on the model it
// started with, but "the model it started with" is a value read off a row that
// was written before the pause — possibly before a definition was promoted, a
// tier re-pointed, or a provider withdrawn. Restoring it unchecked would let a
// snapshot reintroduce a model the operator has since removed.
//
// So the restored value is re-validated against the SAME resolution path that
// would pick a model today: the agent's own tier request, run through
// resolver.Cascade. Reusing Cascade rather than matching against config means
// this cannot drift from what Resolve would actually do — the same reason
// GET /v1/_routing uses it.
//
// Returns false for a PINNED agent (no tier ⇒ no cascade): a pin means the
// definition names the model outright, so the re-derived value already is the
// definition's answer and there is nothing to restore. A definition carrying a
// pin beside a tier is pinned too (routesByTier), as resolveAgentDef routes it.
func (s *Server) providerForModel(ctx context.Context, def config.AgentDef, tenantID, userID, agentName, userTier string, restricted bool, want string) (string, bool) {
	if s.resolver == nil || !routesByTier(def) || want == "" {
		return "", false
	}
	models, err := s.tenantModels(ctx, tenantID)
	if err != nil || brokenRoute(models, def, userTier) != nil {
		return "", false
	}
	req := s.tierRequest(models, def, agentName, userTier)
	// Mirror resolveAgentDef: a restricted run only sees providers the tenant
	// can key, so a restored model on an un-keyable provider is refused here
	// rather than reaching the driver backstop as a run-time failure.
	if restricted {
		req.KeyableProviders = s.keyableProvidersFor(ctx, req, tenantID, agentName, userID)
	}
	req.KeyOwners = s.keyOwners(&runKeys{ctx: ctx, tenantID: tenantID, agentName: agentName, userID: userID}, req)
	for _, c := range s.resolver.Cascade(req) {
		if c.Model == want {
			return c.Provider, true
		}
	}
	return "", false
}

// toolResultText is the text of a synthesised tool_result message.
func toolResultText(m providers.Message) string {
	var b strings.Builder
	for _, c := range m.Content {
		if c.Type == "tool_result" {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// resumedACL is the RFC EY set that binds a resumed run, and ctx carrying the
// rollout mode and the transport it is evaluated under: the set of the subject
// its record names (runConfigRecord.ACLOrigin), compiled again now, so a rule
// revoked or added while the run was paused holds — as its definition is read
// again rather than restored. The mode is the operator's current one, as a
// fresh request's is; the transport is the one the run's request arrived on,
// which a rule's condition may name.
//
// No record: the run started with no caller to hold it to (open mode, a
// trigger with no owner), or before the record existed. It resumes
// unnarrowed, as every resumed run did before — so a run paused before this
// was recorded comes back on its agent's full grants one last time. A caller
// whose rules could not be read at the start IS recorded (aclOriginOf).
//
// A record whose set cannot be compiled — a store fault — is an error, never
// no set: the caller leaves the run paused, and the refusal is logged and
// audited as acl_unavailable, in every mode. No resolver wired is not that:
// access control is not configured, and the run resumes with no set, as a
// fresh request would start (recordedCallerACL).
func (s *Server) resumedACL(ctx context.Context, run store.Run, runCfg runConfigRecord) (context.Context, *authz.Effective, error) {
	if runCfg.ACLOrigin == nil {
		// No recorded caller, no set: decided as compat, the mode such a run
		// always resumed under, stamped so no question reaches ModeOf's floor.
		return authz.WithMode(ctx, authz.ModeCompat), nil, nil
	}
	ctx, eff, err := s.recordedCallerACL(ctx, runCfg.ACLOrigin, run.Agent)
	if err != nil {
		return ctx, nil, fmt.Errorf("acl_unavailable: the access-control rules of the caller that started run %s could not be read (%v); it stays paused rather than resume with its agent's full grants", run.ID, err)
	}
	return ctx, eff, nil
}

// recordedCallerACL compiles the CURRENT set of the caller o records, for a
// run that outlived its request (a resume, a queued run started after a
// restart, a trigger's fire), and returns ctx carrying the operator's current
// rollout mode and the transport the request arrived on. A set that cannot be
// compiled (a store fault) is an error, never no set; it is logged and
// audited as acl_unavailable against `run agent:<agent>`.
//
// No resolver wired: no set and no error. Access control is not configured,
// so a live request carries no set either (enrichPrincipal) — refusing here
// would leave a resumed or restarted run held on an error nothing clears.
// Every boot wires a resolver.
func (s *Server) recordedCallerACL(ctx context.Context, o *aclOriginRecord, agent string) (context.Context, *authz.Effective, error) {
	return s.recordedCallerACLFor(ctx, o, authz.Surface{Action: "run", Type: "agent", Name: agent})
}

// recordedCallerACLFor is recordedCallerACL for a start that is asked
// another question than `run agent:` (a trigger's team walk): an unreadable
// set is audited against surface.
func (s *Server) recordedCallerACLFor(ctx context.Context, o *aclOriginRecord, surface authz.Surface) (context.Context, *authz.Effective, error) {
	ctx = authz.WithMode(ctx, authz.StrictestMode(s.ACLModeFor, o.TenantID, o.HeldTo))
	if o.Transport != "" {
		ctx = authz.WithTransport(ctx, o.Transport)
	}
	ctx = o.withOriginClient(ctx)
	if s.aclResolver == nil {
		return ctx, nil, nil
	}
	eff, err := authz.ResolveHeld(ctx, s.aclResolver.ResolveSubject, o.subject(), o.HeldTo)
	if err != nil {
		s.recordACLEvent(ctx, o.principal(), "acl_unavailable", surface, authz.Decision{})
		return ctx, nil, err
	}
	return ctx, eff, nil
}

// resumedPolicySource is what a resumed run's policy is rebuilt from beyond its
// definition: its row and its configuration record, which kept what it
// inherited when it started. The caller adds its tool set and core blocks,
// re-derived from the definition like its prompt. volumes is what
// resumedVolumePolicy read, taken as a parameter because that read can fail
// and no caller may leave it out. A sub-run's policy built
// from this matches the one Inherit gave it live
// (TestResume_SubRunPolicyMatchesItsLiveSpawn).
func (s *Server) resumedPolicySource(ctx context.Context, run store.Run, runCfg runConfigRecord, agentDef config.AgentDef, volumes tools.VolumePolicyValue) runPolicySource {
	// RFC DC P2: the resumed run's fan-out width, so its children are as narrow
	// as the original's were. A sub-run's is the one its spawn recorded — what
	// it ran with live — narrowed by its definition again, as Inherit narrows
	// it, so a record written before the child's own cap was applied cannot
	// hand it its parent's wider one.
	//
	// A sub-run with no record of it (spawned before the record existed) fails
	// closed to serial, as its volumes and hosts do: the width its ancestors
	// allowed is unknown, and its definition's is exactly the widening the
	// record guards against.
	fanoutCap := agentDef.MaxConcurrentChildren
	switch {
	case runCfg.Spawn != nil:
		fanoutCap = tools.NarrowFanoutCap(runCfg.Spawn.FanoutCap, agentDef.MaxConcurrentChildren)
	case isSubRun(run):
		slog.Warn("resume: sub-run has no recorded fan-out width; its ancestors' width is unknown, so it resumes serial", "run_id", run.ID)
		fanoutCap = 1
	}
	// RFC DC P5: the offer this run makes its children. A sub-run's is the one
	// its spawn recorded — its parent's, as it held it live; a top-level run,
	// or a sub-run recorded before the offer was, offers its own record. Only
	// a child of the offer's definition takes it.
	offer := tools.RunOverridesValue{Record: runCfg.marshal(), DefID: run.AgentDefID, AgentName: run.Agent, RunID: run.ID}
	if runCfg.Spawn != nil && runCfg.Spawn.OfferedOverrides != nil {
		offer = runCfg.Spawn.OfferedOverrides.value()
	}
	return runPolicySource{
		// RFC DD Gap 2: the run's own narrowing, so the resumed run's sub-agents
		// inherit the same reach the original's did. Zero value (no record)
		// leaves the operator floor as the only bound, exactly as before.
		Hosts: runCfg.hostPolicy(),
		// Volume confinement (RFC AH attach-gap fix): without it a volume-bound
		// agent would resume with no volume policy at all.
		Volumes: volumes,
		// Read-only ephemeral volumes: what the run started with, read from its
		// record, or what its definition says now. Either is enough, so a
		// definition that gained the setting during the pause applies, and one
		// that lost it does not hand write access back. A sub-run with no spawn
		// record at all cannot say what it started with, so it resumes
		// read-only, as it resumes confined to no volume.
		EphemeralReadOnly: runCfg.EphemeralReadOnly || (runCfg.Spawn == nil && isSubRun(run)),
		Crypto:            resumedCryptoPolicy(run, runCfg.Spawn, agentDef),
		Restore:           resumedRestorePolicy(run, runCfg.Spawn, agentDef),
		Release:           resumedReleasePolicy(run, runCfg.Spawn, agentDef),
		DocumentSync:      resumedDocumentSyncPolicy(run, runCfg.Spawn, agentDef),
		GitRemote:         resumedGitRemote(run, runCfg.Spawn, agentDef),
		Webhooks:          resumedWebhooks(run, runCfg.Spawn, agentDef),
		Workspace:         resumedWorkspace(run, runCfg.Spawn, agentDef),
		// A sub-run's parent read modes again, so it and the children it
		// spawns are held to them after a resume as they were live.
		ToolModes: resumedToolModes(run, runCfg.Spawn, agentDef),
		// Restored from the run's own record, for sub-agent inheritance. The
		// context policy too: every non-resume run path stamps it, so without
		// it a resumed run's children inherited a different retention mode
		// from the original's children.
		Compaction:  runCfg.Compaction,
		PromptCache: runCfg.PromptCache,
		Context:     runCfg.Context,
		FanoutCap:   fanoutCap,
		Overrides:   offer,
		// From the run's record, which a retune may have changed since it
		// started — an autonomous run that never parked adopts a retune here.
		Interruption: runCfg.Interruption,
	}
}

// recordedSpawnDepth is a run's spawn depth read from its rows: one per
// ancestor, as the Agent tool counted them when it spawned it. Bounded by
// the depth cap, so corrupt rows cannot loop. A parent that is not a run row
// (a team walk) or cannot be read still counts as the hop it is, and ends the
// walk.
func (s *Server) recordedSpawnDepth(ctx context.Context, run store.Run) int {
	d := 0
	for p := run.ParentRunID; p != "" && d <= s.maxAgentDepth(); d++ {
		parent, err := s.store.GetRun(ctx, p)
		if err != nil {
			return d + 1
		}
		p = parent.ParentRunID
	}
	return d
}
