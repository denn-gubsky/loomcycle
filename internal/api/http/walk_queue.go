package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/cancel"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/hooks"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// The queue of a walk group (RFC JR). The store decides who has a place, under
// one lock per group. What runs here is the other half: noticing that the
// first waiting walk of a group has room, and getting it started.
//
// A waiting walk is one of two kinds. A STORED one carries on its row all it is
// started from, belongs to no server, and is started by whichever one sees the
// room first. A WAITED one is waited for by a goroutine of the server that took
// the call: its caller, or a request holding what must not be stored.

const (
	// walkQueueInterval is how often the queues are looked at without being
	// told to: it is what lets a place freed on one replica reach another.
	walkQueueInterval = 2 * time.Second
	// walkQueueMaxRetry bounds the wait between tries of a walk whose turn
	// came and which could not start, with its rules unreadable for example.
	walkQueueMaxRetry = time.Minute

	stopReasonQueueLost = "queue_lost"
	queueLostMsg        = "the server this walk waited on stopped before its turn came; no member ran"
)

// walkQueue is this server's side of the queues. The zero value works.
type walkQueue struct {
	mu       sync.Mutex
	waiting  map[string]*walkWaiter // by run id: the walks waited for here
	starting map[string]bool        // stored walks being started here
	tries    map[string]walkTry
	wake     chan struct{}
}

// walkTry is when a walk whose turn did not start it is tried again.
type walkTry struct {
	n  int
	at time.Time
}

type walkWaiter struct {
	turn chan struct{} // cap 1: its turn came
	gone chan struct{} // closed: it no longer waits
	once sync.Once
	// placed is set once the walk's row exists; before that, its absence from
	// the store's queue says nothing.
	placed bool
	// heldRoot is the run tree the walk keeps alive while it waits, "" = none.
	heldRoot string
}

// wakeCh is the channel a kick is sent on. Callers hold q.mu.
func (q *walkQueue) wakeCh() chan struct{} {
	if q.wake == nil {
		q.wake = make(chan struct{}, 1)
	}
	return q.wake
}

// kick has the queues looked at now.
func (q *walkQueue) kick() {
	q.mu.Lock()
	ch := q.wakeCh()
	q.mu.Unlock()
	select {
	case ch <- struct{}{}:
	default: // one is pending already
	}
}

func (q *walkQueue) add(runID, heldRoot string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waiting == nil {
		q.waiting = map[string]*walkWaiter{}
	}
	q.waiting[runID] = &walkWaiter{turn: make(chan struct{}, 1), gone: make(chan struct{}), heldRoot: heldRoot}
}

func (q *walkQueue) markPlaced(runID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if w := q.waiting[runID]; w != nil {
		w.placed = true
	}
}

func (q *walkQueue) get(runID string) *walkWaiter {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.waiting[runID]
}

func (q *walkQueue) remove(runID string) *walkWaiter {
	q.mu.Lock()
	defer q.mu.Unlock()
	w := q.waiting[runID]
	delete(q.waiting, runID)
	delete(q.tries, runID)
	return w
}

// placedIDs lists the walks waited for here whose rows exist.
func (q *walkQueue) placedIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	var ids []string
	for id, w := range q.waiting {
		if w.placed {
			ids = append(ids, id)
		}
	}
	return ids
}

// endWait tells whoever waits here for runID that it no longer waits.
func (q *walkQueue) endWait(runID string) {
	if w := q.get(runID); w != nil {
		w.once.Do(func() { close(w.gone) })
	}
}

// try reports whether runID may be tried now, and if so when it may be again.
func (q *walkQueue) try(runID string, now time.Time) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	t := q.tries[runID]
	if now.Before(t.at) {
		return false
	}
	// The first retry is immediate: another replica taking the place first is
	// the common reason, and no fault.
	wait := time.Duration(0)
	if t.n > 0 {
		if wait = walkQueueInterval << (t.n - 1); t.n > 5 || wait > walkQueueMaxRetry {
			wait = walkQueueMaxRetry
		}
	}
	if q.tries == nil {
		q.tries = map[string]walkTry{}
	}
	q.tries[runID] = walkTry{n: t.n + 1, at: now.Add(wait)}
	return true
}

func (q *walkQueue) beginStart(runID string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.starting[runID] {
		return false
	}
	if q.starting == nil {
		q.starting = map[string]bool{}
	}
	q.starting[runID] = true
	return true
}

func (q *walkQueue) endStart(runID string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	delete(q.starting, runID)
}

// keepTries forgets the tries of walks that are at the head of no queue.
func (q *walkQueue) keepTries(heads map[string]bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for id := range q.tries {
		if !heads[id] {
			delete(q.tries, id)
		}
	}
}

// RunWalkQueue starts waiting walks as their groups get room, until ctx ends.
func (s *Server) RunWalkQueue(ctx context.Context) {
	if s.store == nil {
		return
	}
	s.walkQueue.mu.Lock()
	wake := s.walkQueue.wakeCh()
	s.walkQueue.mu.Unlock()
	tick := time.NewTicker(walkQueueInterval)
	defer tick.Stop()
	for {
		safego.Run(ctx, "team.walk_queue", func() {
			if err := s.runWalkQueueOnce(ctx); err != nil && ctx.Err() == nil {
				slog.WarnContext(ctx, "walk queue: a pass failed; the next one tries again", "err", err)
			}
		})
		select {
		case <-ctx.Done():
			return
		case <-wake:
		case <-tick.C:
		}
	}
}

// runWalkQueueOnce gives each group's first waiting walk its turn when the
// group has room, and wakes the walks waited for here that wait no longer.
func (s *Server) runWalkQueueOnce(ctx context.Context) error {
	if ids := s.walkQueue.placedIDs(); len(ids) > 0 {
		pos, err := s.store.WalkQueuePositions(ctx, ids)
		if err != nil {
			return err
		}
		for _, id := range ids {
			if pos[id] == 0 {
				s.walkQueue.endWait(id)
			}
		}
	}
	if s.pausedRunErr() != nil {
		return nil
	}
	heads, err := s.store.WalkQueueHeads(ctx)
	if err != nil {
		return err
	}
	atHead := make(map[string]bool, len(heads))
	for _, h := range heads {
		atHead[h.RunID] = true
	}
	s.walkQueue.keepTries(atHead)
	for _, h := range heads {
		if w := s.walkQueue.get(h.RunID); w != nil {
			if s.walkQueue.try(h.RunID, time.Now()) {
				select {
				case w.turn <- struct{}{}:
				default:
				}
			}
			continue
		}
		if h.Waited {
			s.endLostWalk(ctx, h.RunID)
			continue
		}
		if !s.walkQueue.beginStart(h.RunID) {
			continue
		}
		if !s.walkQueue.try(h.RunID, time.Now()) {
			s.walkQueue.endStart(h.RunID)
			continue
		}
		// Not under ctx: a walk outlives the pass that started it, and ends
		// with its own cancel or the process, as any detached walk does.
		safego.Go(context.WithoutCancel(ctx), "team.queued_walk", func() {
			defer s.walkQueue.endStart(h.RunID)
			s.startStoredWalk(context.WithoutCancel(ctx), h)
		})
	}
	return nil
}

// endLostWalk ends a walk somebody waited for on this server, which nobody
// does any more: it was queued before the server last stopped. One that waits
// on another replica is that replica's, or the dead-replica sweep's.
func (s *Server) endLostWalk(ctx context.Context, runID string) {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil || s.ownedByAnotherReplica(run) {
		return
	}
	// Read again after the row: a walk is registered here before its row is
	// written, so one without a waiter now has none.
	if s.walkQueue.get(runID) != nil {
		return
	}
	s.endQueuedWalk(ctx, run, store.RunFailed, stopReasonQueueLost, queueLostMsg)
}

// endQueuedWalk ends a walk that never started, and reports whether it did:
// false when the walk no longer waits. Its run_end fires with started false.
func (s *Server) endQueuedWalk(ctx context.Context, run store.Run, status store.RunStatus, stopReason, msg string) bool {
	ctx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	if err := s.store.EndQueuedRun(ctx, run.ID, status, stopReason, msg); err != nil {
		if !errors.Is(err, store.ErrRunNotQueued) {
			slog.WarnContext(ctx, "walk queue: could not end a waiting walk", "run_id", run.ID, "err", err)
		}
		return false
	}
	s.walkQueue.endWait(run.ID)
	s.walkQueue.kick()
	meta := runStateMeta{RunID: run.ID, AgentID: run.AgentID, Agent: run.AgentID, UserID: run.UserID, TenantID: run.TenantID,
		ParentRunID: run.ParentRunID, ParentContext: run.ParentContext, NeverStarted: true}
	s.publishRunState(meta, string(status), stopReason, msg)
	if set := s.queuedWalkHooks(ctx, run); set != nil {
		s.runHookSets.Store(run.ID, set)
	}
	s.observeRunEnd(meta, status, stopReason, msg, "")
	return true
}

// queuedWalkHooks is the hooks of the team version a waiting walk would have
// run, for its run_end; nil when there are none or they cannot be read.
func (s *Server) queuedWalkHooks(ctx context.Context, run store.Run) *hooks.Set {
	rec, ok := decodeRunConfig(run.RunConfig)
	if !ok || rec.Team == nil {
		return nil
	}
	row, err := s.store.TeamDefGet(ctx, rec.Team.DefID)
	if err != nil {
		slog.WarnContext(ctx, "walk queue: the team of an ended walk could not be read; its run_end hooks do not fire", "run_id", run.ID, "err", err)
		return nil
	}
	def, err := teamgraph.Parse(row.Definition)
	if err != nil {
		return nil
	}
	set, err := s.walkHookSet(ctx, run.AgentID, teamrun.WalkHooks{Hooks: def.Hooks, OperatorAuthored: row.OperatorAuthored, Tenant: row.TenantID})
	if err != nil {
		slog.WarnContext(ctx, "walk queue: the hooks of an ended walk could not be read; its run_end hooks do not fire", "run_id", run.ID, "err", err)
		return nil
	}
	return set
}

// walkHookSet resolves a definition's own hooks for its walk; nil for none.
func (s *Server) walkHookSet(ctx context.Context, agent string, wh teamrun.WalkHooks) (*hooks.Set, error) {
	if len(wh.Hooks) == 0 {
		return nil, nil
	}
	set := hooks.NewSet()
	src := hooks.Source{Owner: agent, Tenant: wh.Tenant, OperatorAuthored: wh.OperatorAuthored}
	if err := hooks.Resolve(ctx, src, wh.Hooks, nil, builtin.HookDefLookup(s.store), s.hookPermits, set); err != nil {
		return nil, fmt.Errorf("the team's hooks: %w", err)
	}
	return set, nil
}

// placeTeamWalk creates a walk of a group: its run, running, or an error that
// says what became of it instead (*builtin.WalkQueuedError, *WalkOnChunkError,
// or the store's refusal).
func (s *Server) placeTeamWalk(ctx context.Context, spec builtin.WalkRunSpec, identity store.RunIdentity) (store.Run, error) {
	ident := tools.RunIdentity(ctx)
	ancestors, insideWalk, err := s.walkAncestors(ctx, identity.ParentRunID)
	if err != nil {
		return store.Run{}, err
	}
	if identity.ID == "" {
		identity.ID = store.NewRunID()
	}
	req := store.WalkPlaceRequest{
		Group:     spec.Place.Group,
		MaxQueued: s.cfg().Concurrency.MaxQueuedWalksPerGroup,
		// A walk waiting for one it started, which waits for the place of the
		// first, would be for ever.
		StartNow:  insideWalk && !spec.Detach,
		Reject:    spec.Place.Reject,
		Ancestors: ancestors,
	}
	if spec.Board != nil {
		req.ChunkScope, req.ChunkID = spec.Board.Scope, spec.Board.ChunkID
	}
	// Stored only when its row can say all it needs: nobody waits for it, no
	// run's grants narrow its members, and it holds no secret.
	stored := spec.Detach && identity.ParentRunID == "" && !isUngrantedWalk(ctx) &&
		ident.UserBearer == "" && len(ident.UserCredentials) == 0
	heldRoot := ""
	if stored {
		if req.Input, err = s.storedWalkOf(ctx, spec); err != nil {
			return store.Run{}, err
		}
	} else {
		req.Waited = true
		if (spec.Detach || spec.Poll) && ident.RootRunID != "" {
			heldRoot = ident.RootRunID
			s.runTrees.hold(heldRoot)
		}
		s.walkQueue.add(identity.ID, heldRoot)
	}
	placed, err := s.createWalkInGroup(ctx, identity, req)
	if err == nil && placed.Holder == "" && placed.Run.Status == store.RunQueued {
		s.emitAdmissionEvent(ctx, placed.Run.ID, nil, providers.Event{Type: providers.EventQueued,
			Admission: &providers.AdmissionInfo{Reason: connector.QueueReasonWalkLimit, Position: placed.Position}})
		s.publishRunState(runStateMeta{RunID: placed.Run.ID, AgentID: identity.AgentID, Agent: identity.AgentID, UserID: identity.UserID,
			TenantID: identity.TenantID, ParentRunID: identity.ParentRunID, ParentContext: identity.ParentContext}, string(store.RunQueued), "", "")
		s.walkQueue.markPlaced(placed.Run.ID)
		// A place may have come free since the store looked.
		s.walkQueue.kick()
		return store.Run{}, &builtin.WalkQueuedError{RunID: placed.Run.ID, Position: placed.Position, Stored: stored}
	}
	if !stored {
		s.leaveWalkQueue(identity.ID)
	}
	switch {
	case err != nil:
		return store.Run{}, err
	case placed.Holder != "":
		return store.Run{}, &builtin.WalkOnChunkError{Walk: s.walkOnChunk(ctx, placed.Holder)}
	}
	return placed.Run, nil
}

// createWalkInGroup is the store's, asked again when the walk it names as on
// the chunk ended before it could be read.
func (s *Server) createWalkInGroup(ctx context.Context, identity store.RunIdentity, req store.WalkPlaceRequest) (store.WalkPlaced, error) {
	for try := 0; ; try++ {
		placed, err := s.store.CreateWalkInGroup(ctx, identity, req)
		if err != nil || placed.Holder == "" || try == 3 {
			return placed, err
		}
		run, err := s.store.GetRun(ctx, placed.Holder)
		if err == nil && !store.IsTerminalRunStatus(run.Status) {
			return placed, nil
		}
		if err != nil && !isNotFound(err) {
			return store.WalkPlaced{}, err
		}
	}
}

// walkAncestors lists the runs the run parentRunID is started from inside of,
// itself first, and whether one of them is a walk.
func (s *Server) walkAncestors(ctx context.Context, parentRunID string) (ids []string, insideWalk bool, err error) {
	seen := map[string]bool{}
	for id := parentRunID; id != "" && !seen[id]; {
		seen[id] = true
		run, err := s.store.GetRun(ctx, id)
		if isNotFound(err) {
			break // deleted since: nothing above it can be told
		}
		if err != nil {
			return nil, false, fmt.Errorf("read the run that starts the walk: %w", err)
		}
		ids = append(ids, id)
		insideWalk = insideWalk || store.WalkTeam(run.AgentID) != ""
		id = run.ParentRunID
	}
	return ids, insideWalk, nil
}

// walkOnChunk is what a caller is told of the walk already on its chunk: no
// run id for one it may not read.
func (s *Server) walkOnChunk(ctx context.Context, runID string) builtin.ExistingWalk {
	run, err := s.store.GetRun(ctx, runID)
	if err != nil {
		return builtin.ExistingWalk{Status: string(store.RunRunning)}
	}
	ident := tools.RunIdentity(ctx)
	w := s.existingWalkOf(ctx, run)
	if !runOwnershipOK(ctx, run) || !s.allowlistReachesRow(ctx, run) || (ident.Isolated && run.UserID != ident.UserID) {
		return builtin.ExistingWalk{Name: w.Name, Status: w.Status}
	}
	return w
}

// walkQueuePosition is where a waiting walk stands, over its whole group.
func (s *Server) walkQueuePosition(ctx context.Context, run store.Run) (int, bool) {
	pos := s.walkQueuePositions(ctx, []store.Run{run})[run.ID]
	return pos, pos > 0
}

// walkQueuePositions is walkQueuePosition of each of runs that waits. A read
// that fails leaves the position out; the row still says queued.
func (s *Server) walkQueuePositions(ctx context.Context, runs []store.Run) map[string]int {
	var ids []string
	for _, r := range runs {
		if r.Status == store.RunQueued && store.WalkTeam(r.AgentID) != "" {
			ids = append(ids, r.ID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	pos, err := s.store.WalkQueuePositions(ctx, ids)
	if err != nil {
		slog.WarnContext(ctx, "walk queue: reading positions failed", "err", err)
	}
	return pos
}

// startPlacedWalk makes a waiting walk's run running: it takes its place.
func (s *Server) startPlacedWalk(ctx context.Context, runID string, identity store.RunIdentity) (store.Run, error) {
	if err := s.pausedRunErr(); err != nil {
		return store.Run{}, fmt.Errorf("%w: %w", builtin.ErrWalkNotYet, err)
	}
	queued, err := s.store.GetRun(ctx, runID)
	if err == nil {
		var run store.Run
		if run, err = s.store.StartWalkInGroup(ctx, runID, identity); err == nil {
			s.emitAdmissionEvent(ctx, runID, nil, providers.Event{Type: providers.EventAdmitted,
				Admission: &providers.AdmissionInfo{WaitMs: time.Since(queued.StartedAt).Milliseconds()}})
			s.walkQueue.kick() // the next one may have room too
			return run, nil
		}
	}
	if errors.Is(err, store.ErrRunNotQueued) || isNotFound(err) {
		return store.Run{}, builtin.ErrWalkGone
	}
	// The limit again (its number went down, or another walk was let in), or
	// the store failed: the walk has not started and may later.
	return store.Run{}, fmt.Errorf("%w: %w", builtin.ErrWalkNotYet, err)
}

// --- a walk waited for here (builtin.WalkQueue) ---

var _ builtin.WalkQueue = (*Server)(nil)

// AwaitTurn implements builtin.WalkQueue.
func (s *Server) AwaitTurn(ctx context.Context, runID, team string) (context.Context, error) {
	w := s.walkQueue.get(runID)
	if w == nil {
		return ctx, builtin.ErrWalkGone
	}
	for {
		select {
		case <-ctx.Done():
			return ctx, ctx.Err()
		case <-w.gone:
			return ctx, builtin.ErrWalkGone
		case <-w.turn:
		}
		turnCtx, err := s.walkTurnCtx(ctx, team)
		if errors.Is(err, builtin.ErrWalkNotYet) {
			slog.WarnContext(ctx, "walk queue: the walk stays queued", "run_id", runID, "reason", err.Error())
			continue
		}
		return turnCtx, err
	}
}

// walkTurnCtx is ctx with the starter's rules read again, which have to allow
// `run team:<team>` still.
//
// A walk started from inside a run keeps the set that run is held to, so its
// members never get more than the run had; the current rules only decide
// whether it starts.
func (s *Server) walkTurnCtx(ctx context.Context, team string) (context.Context, error) {
	set, inRun := tools.PolicyOf(ctx).ACL, tools.RunID(ctx) != ""
	if set == nil && inRun {
		return ctx, nil // the run's caller had none (stampWalkStarterACL)
	}
	if set == nil {
		set = runCallerACL(ctx)
	}
	origin := aclOriginOf(ctx, set)
	if origin == nil {
		return ctx, nil
	}
	turnCtx, eff, err := s.admitWalkStarter(ctx, origin, team)
	if err != nil || inRun {
		return ctx, err
	}
	if p, ok := auth.PrincipalFromContext(turnCtx); ok {
		p.Effective = eff
		turnCtx = auth.WithPrincipal(turnCtx, p)
	}
	return tools.UpdateRunPolicy(turnCtx, func(p *tools.RunPolicy) { p.ACL = eff }), nil
}

// admitWalkStarter compiles the current rules of the caller o records and asks
// them `run team:<team>`. Rules that cannot be read are builtin.ErrWalkNotYet.
func (s *Server) admitWalkStarter(ctx context.Context, o *aclOriginRecord, team string) (context.Context, *authz.Effective, error) {
	surface := authz.Surface{Action: "run", Type: "team", Name: team}
	ctx, eff, err := s.recordedCallerACLFor(ctx, o, surface)
	if err != nil {
		return ctx, nil, fmt.Errorf("%w: the access-control rules of its starter could not be read: %w", builtin.ErrWalkNotYet, err)
	}
	p := o.principal()
	p.Effective = eff
	return ctx, eff, s.aclAdmit(ctx, p, surface)
}

// LeaveQueue implements builtin.WalkQueue.
func (s *Server) LeaveQueue(ctx context.Context, runID string, cause error) {
	// Released last: the walk that started holds the tree itself by now.
	defer s.leaveWalkQueue(runID)
	if cause == nil {
		return
	}
	run, err := s.store.GetRun(context.WithoutCancel(ctx), runID)
	if err != nil {
		slog.WarnContext(ctx, "walk queue: could not read a walk that ends its wait", "run_id", runID, "err", err)
		return
	}
	if run.Status != store.RunQueued {
		return
	}
	if ctx.Err() != nil {
		s.endQueuedWalk(ctx, run, store.RunCancelled, cancel.ReasonFromCause(context.Cause(ctx)), "")
		return
	}
	s.endQueuedWalk(ctx, run, store.RunFailed, "", cause.Error())
}

// leaveWalkQueue forgets a walk waited for here and lets go of the run tree it
// kept.
func (s *Server) leaveWalkQueue(runID string) {
	w := s.walkQueue.remove(runID)
	if w != nil && w.heldRoot != "" && s.runTrees.release(w.heldRoot) {
		s.purgeEphemeralVolumesForRun(w.heldRoot)
	}
}

// --- a stored walk ---

// storedWalk is what a stored waiting walk is started from, kept on its row
// (runs.queued_input): the call and its starter's identity and authority. It
// holds no credential; a start that carried one is not stored.
type storedWalk struct {
	Start json.RawMessage `json:"start"`
	Team  string          `json:"team"`

	AgentID                string     `json:"agent_id,omitempty"`
	UserTier               string     `json:"user_tier,omitempty"`
	ModelTier              string     `json:"model_tier,omitempty"`
	OperatorKeyRestricted  bool       `json:"operator_key_restricted,omitempty"`
	Isolated               bool       `json:"isolated,omitempty"`
	CredentialsNoUserScope bool       `json:"credentials_no_user_scope,omitempty"`
	LendEligible           bool       `json:"lend_eligible,omitempty"`
	CallerTier             tools.Tier `json:"caller_tier,omitempty"`

	// What the walk itself does, as the board, the channels and the documents
	// of its states, it does under these.
	Memory  tools.MemoryPolicyValue  `json:"memory"`
	SqlMem  tools.SqlMemPolicyValue  `json:"sqlmem"`
	Channel tools.ChannelPolicyValue `json:"channel"`

	ACLOrigin *aclOriginRecord `json:"acl_origin,omitempty"`
}

// storedWalkInput is the queued_input envelope; the key tells it from an agent
// run's (queuedRecord).
type storedWalkInput struct {
	Walk *storedWalk `json:"walk"`
}

func (s *Server) storedWalkOf(ctx context.Context, spec builtin.WalkRunSpec) (json.RawMessage, error) {
	id, p := tools.RunIdentity(ctx), tools.PolicyOf(ctx)
	w := &storedWalk{
		Start: spec.Place.Start, Team: spec.Name,
		AgentID: id.AgentID, UserTier: id.UserTier, ModelTier: id.ModelTier,
		OperatorKeyRestricted: id.OperatorKeyRestricted, Isolated: id.Isolated,
		CredentialsNoUserScope: id.CredentialsNoUserScope, LendEligible: id.LendEligible,
		CallerTier: tools.CallerTier(ctx),
		Memory:     p.Memory, SqlMem: p.SqlMem, Channel: p.Channel,
		ACLOrigin: aclOriginOf(ctx, p.ACL),
	}
	b, err := json.Marshal(storedWalkInput{Walk: w})
	if err != nil {
		return nil, fmt.Errorf("store the waiting walk: %w", err)
	}
	return b, nil
}

// startStoredWalk starts a stored walk whose turn came and walks it. One that
// is refused is ended; one that cannot start yet is left queued.
func (s *Server) startStoredWalk(ctx context.Context, place store.WalkPlace) {
	td, ok := s.teamDefTool.(*builtin.TeamDef)
	if !ok {
		return // no team walks on this server: another may have them
	}
	q, err := s.store.GetQueuedRun(ctx, place.RunID)
	if err != nil {
		if !errors.Is(err, store.ErrRunNotQueued) && !isNotFound(err) {
			slog.WarnContext(ctx, "walk queue: the walk stays queued", "run_id", place.RunID, "reason", err.Error())
		}
		return
	}
	var in storedWalkInput
	if json.Unmarshal(q.Input, &in) != nil || in.Walk == nil {
		s.endQueuedWalk(ctx, q.Run, store.RunFailed, "", "the request of the waiting walk was not stored, or cannot be read; start it again")
		return
	}
	walkCtx, err := s.storedWalkCtx(ctx, q.Run, in.Walk)
	if errors.Is(err, builtin.ErrWalkNotYet) {
		slog.WarnContext(ctx, "walk queue: the walk stays queued", "run_id", place.RunID, "reason", err.Error())
		return
	}
	if err != nil {
		s.endQueuedWalk(ctx, q.Run, store.RunFailed, "", err.Error())
		return
	}
	td.StartQueued(walkCtx, q.Run.ID, in.Walk.Start)
}

// storedWalkCtx rebuilds what the walk's starter brought. ctx is the queue's
// own and carries no caller, and nothing here may stand in for one: what is
// not recorded is not held.
func (s *Server) storedWalkCtx(ctx context.Context, run store.Run, w *storedWalk) (context.Context, error) {
	ctx = tools.WithRunIdentity(ctx, tools.RunIdentityValue{
		// The row's: fixed when the walk was accepted.
		TenantID: run.TenantID, UserID: run.UserID,
		AgentID: w.AgentID, UserTier: w.UserTier, ModelTier: w.ModelTier,
		OperatorKeyRestricted:  w.OperatorKeyRestricted || run.OperatorKeyRestricted,
		Isolated:               w.Isolated || run.Isolated,
		CredentialsNoUserScope: w.CredentialsNoUserScope || run.CredentialsNoUserScope,
		LendEligible:           w.LendEligible,
	})
	ctx = tools.WithCallerTier(ctx, w.CallerTier)
	ctx = builtin.IncrementAgentDepth(ctx) // as its admission did
	var eff *authz.Effective
	if w.ACLOrigin == nil {
		// No recorded caller, no set: as for any run started again.
		ctx = authz.WithMode(ctx, authz.ModeCompat)
	} else {
		var err error
		if ctx, eff, err = s.admitWalkStarter(ctx, w.ACLOrigin, w.Team); err != nil {
			return ctx, err
		}
		if eff != nil {
			ctx = withRecordedCaller(ctx, *w.ACLOrigin, eff)
		}
	}
	return tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Memory, p.SqlMem, p.Channel, p.ACL = w.Memory, w.SqlMem, w.Channel, eff
	}), nil
}
