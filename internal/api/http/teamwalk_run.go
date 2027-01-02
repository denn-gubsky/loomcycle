package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/tools/inbox"
)

// A team walk is a RUN.
//
// Everything that makes a walk observable or controllable from outside is
// addressed by run id — the breakpoint set, the Interruption ask a pause is
// answered through, cancel, the event stream. A walk that had no run had no
// handle, so none of them could reach it. That was not a gap in any one of
// them; it was the walk not being a first-class unit of work.
//
// The concrete failure this fixes: loomboard drives loomcycle through the TS
// adapter over `POST /v1/_teamdef {op:"run"}`, which dispatches under
// the substrate admin ctx — no run id, no Interruption policy. A breakpoint armed
// there could not be answered, and a pause that cannot be answered fails safe
// to ABORT, so arming one killed the walk instead of pausing it.

// teamWalkAgentPrefix names the synthetic agent a walk's run is filed under, so
// the runs list shows `team:triage` rather than a bare id. It is a run's
// `agent` label, never a resolvable AgentDef — the walk spawns its members
// through their own defs.
const teamWalkAgentPrefix = store.TeamWalkAgentPrefix

// openTeamWalkRun gives one op=run walk its own run. Wired into the TeamDef
// tool by SetTeamDefTool.
//
// detach decides the ctx's lifetime, not the run's identity: a detached walk
// keeps the request's ctx VALUES (auth principal, tenant, admission) but is not
// cancelled when the handler returns, mirroring how an interactive run survives
// the client navigating away.
//
// spec is recorded on the row as its run_config `team` by the same CreateRun
// that makes it, so there is no moment at which a live walk lacks it.
func (s *Server) openTeamWalkRun(ctx context.Context, spec builtin.WalkRunSpec) (context.Context, string, func(builtin.WalkEnd), error) {
	if s.store == nil {
		return ctx, "", func(builtin.WalkEnd) {}, fmt.Errorf("run tracking requires a store")
	}
	// The starter's access-control set binds the walk's members, wherever the
	// walk was started from; before, only an enclosing run carried one.
	ctx = stampWalkStarterACL(ctx)
	ident := tools.RunIdentity(ctx)
	// A label is shown to everyone who can read the walk and copied onto every
	// run in it, so a value holding a secret is refused rather than masked: a
	// masked one would file the walk under a name nobody asked for.
	for name, v := range spec.Labels {
		if s.redactor.String(v) != v {
			return ctx, "", func(builtin.WalkEnd) {}, fmt.Errorf("the value of label %q holds a secret, or what looks like one: label the walk with something else", name)
		}
	}
	agent := teamWalkAgentPrefix + spec.Name
	detach := spec.Detach
	// The walk is a run and carries the definition's own hooks. Resolved before
	// the run exists, so a walk whose hooks cannot be resolved never starts: a
	// gate its definition names must not quietly be missing.
	walkSet, err := s.walkHookSet(ctx, agent, teamrun.WalkHooksFrom(ctx))
	if err != nil {
		return ctx, "", func(builtin.WalkEnd) {}, err
	}
	// The walk's parent is the run whose TeamDef call started it — none when
	// it arrives on the substrate plane, which carries no run id. Its members
	// record the walk itself: they spawn under walkCtx, whose run id is the
	// walk's.
	parentRunID := tools.RunID(ctx)
	rowContext := store.StampWalkLineage(ctx, nil)
	if len(spec.Labels) > 0 || spec.ParentContext != nil {
		if rowContext == nil {
			rowContext = &store.ParentContext{}
		}
		// Every run in the walk copies its starter's lineage, so the labels and
		// the caller's own fields go on the identity the members spawn under,
		// as well as on the walk's row.
		pc := ident.ParentContext.Clone()
		if pc == nil {
			pc = &store.ParentContext{}
		}
		for _, to := range []*store.ParentContext{rowContext, pc} {
			if own := spec.ParentContext; own != nil {
				to.RootAgentRunID, to.FunctionKey, to.TierAtRun = own.RootAgentRunID, own.FunctionKey, own.TierAtRun
			}
			if len(spec.Labels) > 0 {
				to.Labels = maps.Clone(spec.Labels)
			}
		}
		ident.ParentContext = pc
		ctx = tools.WithRunIdentity(ctx, ident)
	}
	// The walk's row carries the confinement its members run under: admission
	// (admitTeamRun) has already put the caller's, or a subscription's
	// promoter's, on ident. Without them the walk's own row read as
	// unrestricted to anything that reads runs by their row.
	identity := store.RunIdentity{
		AgentID:               agent,
		ParentRunID:           parentRunID,
		UserID:                ident.UserID,
		TenantID:              ident.TenantID,
		OperatorKeyRestricted: ident.OperatorKeyRestricted,
		Isolated:              ident.Isolated,
		// A triggered walk's: resume rebuilds the walk from this row.
		CredentialsNoUserScope: ident.NoUserScope(),
		// The replica running the walk, as every run row names its own: a
		// cluster finds a run's owner by it.
		ReplicaID: s.replicaID,
		RunConfig: runConfigRecord{Team: teamWalkRecordOf(s.redactor, spec)}.marshal(),
		// A poll-mode walk was handed to its caller under this id before its
		// run existed; "" (sync and detach) lets the store mint one.
		ID: spec.RunID,
		// A walk a member of another walk started is that member's descendant,
		// like any run the member starts, so the outer walk's listing and
		// stream show it. Its own members carry this walk, not the outer one.
		ParentContext: rowContext,
	}
	// A walk a webhook delivery started carries that delivery's dedup keys, as
	// a spawned run does, so a redelivery finds this row instead of starting a
	// second walk.
	trigger := triggerWalkStartFrom(ctx)
	if trigger != nil {
		identity.IdempotencyKey, identity.DeliveryAltKey = trigger.idempotencyKey, trigger.deliveryAltKey
	}
	// A caller's own key, for a start it made itself. A delivery's walk keeps
	// the delivery's keys: op=run refuses a caller's key nowhere a trigger
	// starts a walk, since a trigger sends none.
	clientKey := spec.IdempotencyKey != "" && trigger == nil
	if clientKey {
		identity.IdempotencyKey = clientWalkKey(ident.TenantID, ident.UserID, spec.IdempotencyKey)
	}
	// The walk's row says running before s.walks.add below holds the walk. A
	// cancel that comes between the two is kept and takes effect there, so the
	// id is chosen and announced before the row exists.
	if identity.ID == "" {
		identity.ID = store.NewRunID()
	}
	s.walks.begin(identity.ID)
	opened := false
	defer func() {
		if cause := s.walks.begun(identity.ID); cause != nil && !opened {
			s.cancelUnstartedWalk(ctx, identity.ID, cancel.ReasonFromCause(cause))
		}
	}()
	var sessionID, runID string
	switch {
	case spec.Turn:
		// Its row exists, with its keys; it waited for this.
		var run store.Run
		run, err = s.startPlacedWalk(ctx, spec.RunID, identity)
		sessionID, runID = run.SessionID, run.ID
	case spec.Place != nil:
		var run store.Run
		run, err = s.placeTeamWalk(ctx, spec, identity)
		sessionID, runID = run.SessionID, run.ID
	default:
		sessionID, runID, err = s.openOrCreateSessionAndRun(ctx, "", agent, ident.TenantID, ident.UserID, identity)
	}
	if clientKey && errors.Is(err, store.ErrDuplicateIdempotencyKey) {
		// Another start with this key created its run first. (CreateSession
		// ran before the refused CreateRun and leaves a session with no run,
		// as a run's lost race does: it holds nothing and is never returned.)
		return ctx, "", func(builtin.WalkEnd) {}, builtin.ErrWalkKeyHeld
	}
	if err != nil {
		if trigger != nil {
			trigger.openErr = err
		}
		return ctx, "", func(builtin.WalkEnd) {}, err
	}
	// A walk is a run, and its transitions reach the run-state stream like
	// one's: without these a stream watching the walk saw its members come and
	// go and never the walk itself.
	meta := runStateMeta{RunID: runID, AgentID: agent, Agent: agent, UserID: ident.UserID, TenantID: ident.TenantID, ParentRunID: parentRunID,
		ParentContext: identity.ParentContext}

	// The outer walk stops here: every run this walk starts is its own
	// member and carries this walk.
	walkCtx := store.WithWalkLineage(ctx, store.WalkTask{})
	if detach {
		walkCtx = context.WithoutCancel(ctx)
		// A detached walk is its own root, not a child of the agent that
		// started it. Members register in the cancel registry under the
		// identity's agent id, and cancelling an agent cascades to every entry
		// naming it as parent — so with the starter's id here, cancelling the
		// starter killed the walk's members though the walk's ctx survived it.
		// Only the agent id changes: the walk keeps the starter's tenant, user,
		// credentials and confinement bits, and its row still records the
		// starter's run as its parent. It stops through its own run id.
		walkIdent := ident
		walkIdent.AgentID = agent
		walkCtx = tools.WithRunIdentity(walkCtx, walkIdent)
	}
	// The root run id is kept too, so the walk's members use the starter
	// tree's ephemeral volumes — which the tree's top-level run would tear down
	// when it ends, possibly with this walk still running. The walk holds the
	// tree until its own run closes. So does a poll-mode walk: its starter's
	// end cancels it without waiting for its members to unwind.
	heldRoot := ""
	if (detach || spec.Poll) && ident.RootRunID != "" {
		heldRoot = ident.RootRunID
		s.runTrees.hold(heldRoot)
	}
	// A walk no run tree started (over HTTP or MCP, by a schedule, a webhook or
	// a subscription) is the root of its own, as a top-level run is: its
	// members share ephemeral volumes, the file inbox and run-scope SQL Memory,
	// and an MCP server's ${run.root_run_id} names the walk (RFC JC, L13).
	// Without it they had no tree at all. finish tears the tree down.
	ownsTree := ident.RootRunID == ""
	if ownsTree {
		walkCtx = s.withOwnRunTree(walkCtx, runID)
	}
	if trigger != nil {
		// The keys name THIS row. A walk a member of this one starts is its
		// own run and must not claim them again.
		walkCtx = context.WithValue(walkCtx, triggerWalkStartKey{}, (*triggerWalkStart)(nil))
	}
	// The walk's own cancel. Every member run spawns under walkCtx, so firing
	// it stops them too; before this nothing could stop a running walk short
	// of a breakpoint's `abort` answer — the run-id cancel route refused it as
	// not interactive, and the agents route cannot address `team:<name>`.
	walkCtx, cancelWalk := context.WithCancelCause(walkCtx)
	opened = true
	s.walks.add(runID, sessionID, meta, cancelWalk)
	s.publishRunState(meta, "running", "", "")
	stopHeartbeat := s.heartbeatWalk(walkCtx, runID)
	walkCtx = tools.WithRunID(walkCtx, runID)
	if walkSet != nil {
		s.runHookSets.Store(runID, walkSet) // fired by the walk's run_end
	}
	// The pause machinery is the Interruption tool's `ask`, which is gated on
	// the CALLING AGENT's policy. A walk has no AgentDef to carry one, so the
	// grant is made here, narrowed to the one kind a breakpoint uses: a
	// question. Without it every pause errors, and a pause that cannot be
	// answered aborts the walk.
	walkCtx = tools.UpdateRunPolicy(walkCtx, func(p *tools.RunPolicy) {
		p.Interruption = tools.NewInterruptionPolicyHolder(tools.InterruptionPolicyValue{
			Enabled: true,
			Kinds:   []string{"question"},
		})
		// Nothing above this walk to narrow its members by: each holds its own
		// definition's grants, as a run of that agent started the same way
		// would, still bound by the starter's ACL. Without it every member lost
		// its workspace, Git, crypto, webhook and document grants whenever a
		// person, a schedule or a webhook pressed start.
		//
		// A channel subscription's walk is started by any run that may publish
		// to the channel, which may hold less than the members do. A person who
		// promoted the team accepted that; with nobody to answer for it, the
		// members hold none of these grants.
		p.NoStarter = parentRunID == "" && ownsTree && !isUngrantedWalk(ctx)
	})

	inGroup := spec.Turn || spec.Place != nil
	finish := func(end builtin.WalkEnd) {
		s.walks.remove(runID)
		stopHeartbeat()
		status, stopReason, msg := store.RunCompleted, "", ""
		if cause := context.Cause(walkCtx); errors.Is(cause, cancel.ErrCancelledByAPI) {
			// Cancelled on purpose: recorded as cancelled, with the operator's
			// reason, the way an agent run's API cancel is.
			status, stopReason = store.RunCancelled, cancel.ReasonFromCause(cause)
			if stopReason == "" {
				stopReason = "cancelled by api"
			}
		} else if end.Err != nil {
			status, msg = store.RunFailed, end.Err.Error()
		}
		// writeRunEnd does not use the walk's ctx: the run row must be closed
		// even when the walk failed because that ctx was cancelled, or a
		// cancelled walk would sit in the runs list as running forever.
		// The walk's answer is its last state's output (RFC DI) — what a caller
		// holding only the walk's run id wants to read once it is over — and
		// the end state it reached, which tells two endings apart. Only a
		// completed walk reached one: a cancel that lands after the walk
		// entered its terminal still records the walk as cancelled, and the
		// result must not contradict the status.
		terminal := ""
		if status == store.RunCompleted {
			terminal = end.Terminal
		}
		usage := store.Usage{Result: walkResultJSON(s.redactor, end.FinalText, terminal)}
		s.writeRunEnd(runEnd{runID: runID, status: status, stopReason: stopReason, usage: usage, errMsg: msg})
		if inGroup {
			s.walkQueue.kick() // its place is free
		}
		// A walk is a run, and ends like one.
		s.publishRunState(meta, string(status), stopReason, msg)
		s.observeRunEnd(meta, status, stopReason, msg, end.FinalText)
		cancelWalk(nil) // release the ctx; a no-op after a cancel
		// Last: every member has ended by now, so nothing of this walk still
		// uses the tree it held.
		if heldRoot != "" && s.runTrees.release(heldRoot) {
			s.purgeEphemeralVolumesForRun(heldRoot)
		}
		if ownsTree {
			// A background run a member left behind holds the tree; the purge
			// is then its to make.
			s.purgeEphemeralVolumesForRun(runID)
		}
	}
	return walkCtx, runID, finish, nil
}

// walkInfoOf is what a walk's run_end says about the walk, or nil for any
// other run. Read from the row, not from the live walk: a walk nothing holds
// any more is ended by a cancel or a resume pass, which have only the row.
func walkInfoOf(run store.Run) *hooks.WalkInfo {
	team := store.WalkTeam(run.AgentID)
	if team == "" {
		return nil
	}
	info := &hooks.WalkInfo{Team: team, Started: true, Terminal: connector.WalkTerminal(run.Result)}
	if run.ParentContext != nil {
		info.Labels = run.ParentContext.Labels
	}
	if rec, ok := decodeRunConfig(run.RunConfig); ok && rec.Team != nil {
		info.DefID = rec.Team.DefID
		if b := rec.Team.Board; b != nil {
			info.BoardChunkID, info.BoardScope = b.ChunkID, b.Scope
		}
	}
	return info
}

// withOwnRunTree makes runID the root of the run tree started under ctx, with
// the state a top-level run gives its tree: one ephemeral volume set and one
// file inbox, shared by every run below it. A walk is never interactive, so its
// inbox is the tree's own and not a chat's. The caller purges the tree when the
// run ends (purgeEphemeralVolumesForRun).
func (s *Server) withOwnRunTree(ctx context.Context, runID string) context.Context {
	ident := tools.RunIdentity(ctx)
	ident.RootRunID = runID
	ctx = tools.WithRunIdentity(ctx, ident)
	set, _ := s.treeSets.acquire(runID) // dropped with the tree's purge
	ctx = tools.WithEphemeralVolumes(ctx, set)
	ctx = inbox.With(ctx, s.inboxService(), s.treeInbox(ctx, runID, ""))
	// A walk has no AgentDef to make its tree's volumes read-only, and the
	// request it came from is no run, so its policy says nothing about them.
	// Left at that, members inherited "read-only" for the volumes they make.
	// An agent whose definition says `ephemeral_volumes: ro` still has them so.
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) { p.EphemeralWritable = true })
	return s.withEphemeralRecord(ctx, runID)
}

// heartbeatWalk pulses the walk run's heartbeat until the returned stop is
// called (or ctx ends). A walk runs no loop of its own, so nothing else
// heartbeats its row, and a walk waiting on members held for review can wait
// far past the stale-run sweeper's window: it was failed as heartbeat_timeout
// while still live, and its real finish could not correct the row.
func (s *Server) heartbeatWalk(ctx context.Context, runID string) (stop func()) {
	hb := s.makeHeartbeat(runID)
	if hb == nil {
		return func() {}
	}
	every := s.walkHeartbeatEvery
	if every <= 0 {
		every = loop.HeartbeatInterval()
	}
	done := make(chan struct{})
	safego.Go(ctx, "team.walk_heartbeat", func() {
		t := time.NewTicker(every)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-ctx.Done():
				return
			case <-t.C:
				// One pulse at a time: a pulse that panicked must not stop the
				// rest, or the sweeper fails a live walk as heartbeat_timeout.
				safego.Run(ctx, "team.walk_heartbeat", hb)
			}
		}
	})
	var once sync.Once
	return func() { once.Do(func() { close(done) }) }
}

// walkCancels is the live-walk cancel table. In-process only: a run-id cancel
// for a walk on another replica is routed to that replica, whose turn-cancel
// registry reaches its own table (stopLocalWalk).
type walkCancels struct {
	mu sync.Mutex
	m  map[string]walkCancel
	// starting holds the walks between begin and begun, which may be running
	// by their row and not yet in m.
	starting map[string]*walkStarting
}

type walkStarting struct {
	// A walk just queued can get its turn while the call that queued it has
	// not returned, so two starts may hold one id.
	starts int
	cause  error // the cancel that came meanwhile
}

type walkCancel struct {
	sessionID string
	// meta is the walk run's identity on the run-state stream, for the frames
	// its pauses publish (walkAwareAsk).
	meta   runStateMeta
	cancel context.CancelCauseFunc
}

func (w *walkCancels) add(runID, sessionID string, meta runStateMeta, fn context.CancelCauseFunc) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.m == nil {
		w.m = map[string]walkCancel{}
	}
	w.m[runID] = walkCancel{sessionID: sessionID, meta: meta, cancel: fn}
	if b := w.starting[runID]; b != nil && b.cause != nil {
		fn(b.cause)
	}
}

// begin announces that runID is about to start: until begun, a stop of it is
// kept for add.
func (w *walkCancels) begin(runID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.starting == nil {
		w.starting = map[string]*walkStarting{}
	}
	if w.starting[runID] == nil {
		w.starting[runID] = &walkStarting{}
	}
	w.starting[runID].starts++
}

// begun ends what begin announced, and returns the cause of a stop that came
// in between, which add has passed on if it was called.
func (w *walkCancels) begun(runID string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	b := w.starting[runID]
	if b.starts--; b.starts == 0 {
		delete(w.starting, runID)
	}
	return b.cause
}

// stop cancels a walk live or starting on this replica, and reports whether it
// is one. The first stop of a starting walk is the one recorded.
func (w *walkCancels) stop(runID, reason string) bool {
	cause := cancel.CauseWithReason(strings.TrimSpace(reason))
	w.mu.Lock()
	defer w.mu.Unlock()
	if e, ok := w.m[runID]; ok {
		e.cancel(cause)
		return true
	}
	b := w.starting[runID]
	if b == nil {
		return false
	}
	if b.cause == nil {
		b.cause = cause
	}
	return true
}

// holds reports a walk live or starting on this replica.
func (w *walkCancels) holds(runID string) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	_, live := w.m[runID]
	return live || w.starting[runID] != nil
}

func (w *walkCancels) remove(runID string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.m, runID)
}

// runIDs lists the walks live on this replica.
func (w *walkCancels) runIDs() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	ids := make([]string, 0, len(w.m))
	for id := range w.m {
		ids = append(ids, id)
	}
	return ids
}

func (w *walkCancels) get(runID string) (walkCancel, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	e, ok := w.m[runID]
	return e, ok
}

// cancelTeamWalk stops a live walk by its run id. isWalk reports whether runID
// names a walk live on this replica; when false the caller handles the id as
// an ordinary run. A walk the caller does not own folds into the same opaque
// not-in-flight answer an unknown run gets.
func (s *Server) cancelTeamWalk(ctx context.Context, runID, reason string) (stopped, isWalk bool, err error) {
	e, ok := s.walks.get(runID)
	if !ok {
		return s.cancelUnheldWalk(ctx, runID, reason)
	}
	if e.sessionID != "" && s.store != nil {
		sess, gerr := s.store.GetSession(ctx, e.sessionID)
		if gerr != nil || !sessionOwnershipOK(ctx, sess) {
			return false, true, connector.ErrRunNotInFlight
		}
	}
	if !s.allowlistReachesRun(ctx, runID) {
		return false, true, connector.ErrRunNotInFlight
	}
	if err := s.authorizeWalkCancel(ctx, e.meta.AgentID); err != nil {
		return false, true, err
	}
	e.cancel(cancel.CauseWithReason(strings.TrimSpace(reason)))
	return true, true, nil
}

// cancelUnheldWalk is cancelTeamWalk for a walk that is not live: one waiting
// in its group, which no server holds, or one starting here. isWalk is false
// for anything else.
func (s *Server) cancelUnheldWalk(ctx context.Context, runID, reason string) (stopped, isWalk bool, err error) {
	if s.store == nil {
		return false, false, nil
	}
	run, err := s.tenantStore(ctx).GetRun(ctx, runID)
	if err != nil || store.WalkTeam(run.AgentID) == "" || (run.Status != store.RunQueued && !s.walks.holds(runID)) {
		return false, false, nil // not one this caller can see waiting or starting
	}
	if !runOwnershipOK(ctx, run) || !s.allowlistReachesRun(ctx, runID) {
		return false, true, connector.ErrRunNotInFlight
	}
	if err := s.authorizeWalkCancel(ctx, run.AgentID); err != nil {
		return false, true, err
	}
	if run.Status == store.RunQueued && s.cancelQueuedWalk(ctx, run, reason) {
		return true, true, nil
	}
	// Its turn came: here, or on another replica, which the caller's own route
	// reaches.
	stopped = s.walks.stop(runID, reason)
	return stopped, stopped, nil
}

// cancelUnstartedWalk ends a walk that was cancelled while it started and did
// not start, if its row still waits for another try.
func (s *Server) cancelUnstartedWalk(ctx context.Context, runID, reason string) {
	run, err := s.store.GetRun(context.WithoutCancel(ctx), runID)
	if err != nil {
		if !isNotFound(err) { // not found: the start failed before its row
			slog.WarnContext(ctx, "team walk: could not read a walk cancelled while it started", "run_id", runID, "err", err)
		}
		return
	}
	if run.Status == store.RunQueued {
		s.cancelQueuedWalk(ctx, run, reason)
	}
}

// cancelQueuedWalk ends a waiting walk as cancelled. Its caller has been
// allowed to.
func (s *Server) cancelQueuedWalk(ctx context.Context, run store.Run, reason string) bool {
	if reason = strings.TrimSpace(reason); reason == "" {
		reason = "cancelled by api"
	}
	return s.endQueuedWalk(ctx, run, store.RunCancelled, reason, "")
}

// authorizeWalkCancel asks `cancel team:<name>` of the walk agentID files
// (team:<name>) before anything stops it (RFC EZ §1.2): the question TeamDef
// cancel asks of a walk inside a run, asked of the run-plane cancels too, or a
// caller denied it there would end the walk here. Any other agent id asks
// nothing. Callers ask it AFTER their ownership gates, so a caller who cannot
// see the walk still gets the opaque not-found, not a refusal naming it.
func (s *Server) authorizeWalkCancel(ctx context.Context, agentID string) error {
	team, ok := strings.CutPrefix(agentID, teamWalkAgentPrefix)
	if !ok {
		return nil
	}
	res, refused := tools.AuthorizeTeamOp(tools.WithACLRecorder(ctx, s.recordToolACLEvent), "cancel", team)
	if !refused {
		return nil
	}
	code, _ := tools.ACLRefusalCode(res.Text, res.Error)
	msg := code
	if res.Error != nil {
		msg = res.Error.Description
	}
	return &connector.ACLRefusal{Code: code, Body: res.Text, Msg: msg}
}

// stopLocalWalk stops a walk live or starting on this replica, with no
// ownership check: it is reached through the turn-cancel registry by a cancel
// another replica routed here, and that replica checked the caller against the
// walk's row before routing it (CancelTurn), as it does for any run. A walk
// ends rather than parks, so the caller's answer comes from that row too.
func (s *Server) stopLocalWalk(runID, reason string) bool {
	return s.walks.stop(runID, reason)
}

// clientWalkKey is what a caller's idempotency_key on a team walk is stored as
// in runs.idempotency_key. Like clientRunKey it carries the tenant and user it
// belongs to, so two callers using one key hold different rows. It has its own
// prefix: a key a caller used for an agent run and uses again for a team walk
// names two different things, and a walk's start must never be answered with
// an agent run.
func clientWalkKey(tenant, user, key string) string {
	return "teamrun:" + url.QueryEscape(tenant) + ":" + url.QueryEscape(user) + ":" + key
}

// existingTeamWalk returns the walk that holds the caller's idempotency_key,
// or nil. Wired into the TeamDef tool by SetTeamDefTool.
//
// What it returns hands the caller that walk's id and answer, so the row
// passes the gate every other read of a run's content passes.
func (s *Server) existingTeamWalk(ctx context.Context, key string, lostRace bool) (*builtin.ExistingWalk, error) {
	if s.store == nil {
		return nil, errors.New("idempotency_key requires a store")
	}
	ident := tools.RunIdentity(ctx)
	stored := clientWalkKey(ident.TenantID, ident.UserID, key)
	dup, err := s.runHoldingClientKey(ctx, stored, ident.TenantID, ident.UserID, lostRace)
	if err != nil || dup == nil {
		return nil, err
	}
	run, err := s.store.GetRun(context.WithoutCancel(ctx), dup.RunID)
	if err != nil {
		return nil, fmt.Errorf("the walk holding this idempotency_key could not be read: %w", err)
	}
	w := s.existingWalkOf(ctx, run)
	return &w, nil
}

// existingWalkOf is run, a walk, as op=run reports one it did not start.
func (s *Server) existingWalkOf(ctx context.Context, run store.Run) builtin.ExistingWalk {
	w := builtin.ExistingWalk{
		RunID:  run.ID,
		Name:   strings.TrimPrefix(run.AgentID, teamWalkAgentPrefix),
		Status: string(run.Status),
	}
	if rec, ok := decodeRunConfig(run.RunConfig); ok && rec.Team != nil {
		w.Name, w.DefID = rec.Team.Name, rec.Team.DefID
	}
	if store.IsTerminalRunStatus(run.Status) {
		w.Ended, w.StopReason, w.Error = true, run.StopReason, run.ErrorMsg
		var rec runResultRecord
		if len(run.Result) > 0 && json.Unmarshal(run.Result, &rec) == nil {
			w.FinalText, w.Terminal = rec.FinalText, rec.Terminal
		}
	}
	w.QueuePosition, _ = s.walkQueuePosition(ctx, run)
	return w
}
