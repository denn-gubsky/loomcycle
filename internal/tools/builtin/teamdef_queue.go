package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC JR: a team with a walk_limit counts its walks in a walk group of the
// tenant, shared with every team naming it. A walk over the group's limit is
// created waiting. When its turn comes it goes through op=run's own steps
// again (startTurn) — the version, the starter's rights, the budget, the
// board — and takes its place as the last of them, when its run is opened.

// WalkPlacing asks WalkRun for a place in a walk group for the walk it opens.
type WalkPlacing struct {
	Group string
	// Reject refuses a walk that cannot start now instead of queueing it.
	Reject bool
	// Start is what StartQueued starts this walk from, on any server.
	Start json.RawMessage
}

// WalkQueuedError is what WalkRun returns for a walk that has to wait: its run
// exists, queued.
type WalkQueuedError struct {
	RunID    string
	Position int
	// Stored: any server starts it, and nobody here waits for it. Otherwise the
	// caller waits, through WalkQueue.
	Stored bool
}

func (e *WalkQueuedError) Error() string {
	return fmt.Sprintf("walk %s waits at position %d of its group", e.RunID, e.Position)
}

// WalkOnChunkError is what WalkRun returns when a walk of the group is already
// on the board chunk: nothing was started. Walk.RunID is "" when the caller may
// not read that walk.
type WalkOnChunkError struct{ Walk ExistingWalk }

func (e *WalkOnChunkError) Error() string { return "a walk of the group is already on this chunk" }

var (
	// ErrWalkNotYet wraps what keeps a walk from starting now though its turn
	// came, without being a refusal: it goes on waiting, first in its queue.
	ErrWalkNotYet = errors.New("the walk cannot start yet")
	// ErrWalkGone is the end of the wait of a walk that no longer waits: it was
	// cancelled, or another server started it.
	ErrWalkGone = errors.New("the walk was ended while it waited")
)

// WalkQueue is what a waiting walk of this process waits through.
type WalkQueue interface {
	// AwaitTurn returns when the walk is the next of its group and there is
	// room, with ctx carrying its starter's rules as they are now. It returns
	// ctx's own error when ctx ends, ErrWalkGone when the walk no longer waits,
	// and a refusal when those rules no longer allow the walk.
	AwaitTurn(ctx context.Context, runID, team string) (context.Context, error)
	// LeaveQueue ends the wait. With a cause, a walk still queued is ended:
	// cancelled when its caller's ctx ended, failed otherwise.
	LeaveQueue(ctx context.Context, runID string, cause error)
}

type ctxKeyWalkTurn struct{}

// IsWalkTurn reports that ctx is a queued walk's start: what was counted when
// it was accepted (the caller's start rate, the nesting depth) is not counted
// again.
func IsWalkTurn(ctx context.Context) bool {
	v, _ := ctx.Value(ctxKeyWalkTurn{}).(bool)
	return v
}

// queuedStart is what a queued walk is started from: the op=run call, and the
// version it resolved to. ResolvedBy keeps how the caller named the team.
type queuedStart struct {
	Input      json.RawMessage `json:"input"`
	DefID      string          `json:"def_id"`
	ResolvedBy string          `json:"resolved_by"`
}

func newQueuedStart(in teamDefInput, defID string) (queuedStart, error) {
	b, err := json.Marshal(in)
	return queuedStart{Input: b, DefID: defID, ResolvedBy: resolvedBy(in)}, err
}

// walkGroupOf is the group a start of row counts in: the promoted version's,
// whichever version is started, so that starting an older one does not leave
// the group. With none promoted it is the started version's own.
func (t *TeamDef) walkGroupOf(ctx context.Context, row store.TeamDefRow, def teamgraph.Definition) (string, error) {
	active, err := t.Store.TeamDefGetActive(ctx, row.TenantID, row.Name)
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &nf):
		return def.WalkGroup(), nil
	case err != nil:
		return "", fmt.Errorf("read the team's promoted version: %w", err)
	case active.DefID == row.DefID:
		return def.WalkGroup(), nil
	}
	promoted, err := teamgraph.Parse(active.Definition)
	if err != nil {
		return "", fmt.Errorf("the team's promoted version: %w", err)
	}
	return promoted.WalkGroup(), nil
}

// Refusal codes of a start in a walk group.
const (
	WalkLimitCode         = "walk_limit"
	WalkQueueFullCode     = "walk_queue_full"
	WalkGroupNotFoundCode = "walk_group_not_found"
)

// walkRefusalBody is such a refusal's text.
type walkRefusalBody struct {
	Code          string `json:"code"`
	Error         string `json:"error"`
	Group         string `json:"group,omitempty"`
	QueueCapacity *int   `json:"queue_capacity,omitempty"`
	QueuedNow     *int   `json:"queued_now,omitempty"`
}

// WalkRefusalCode is the code of a TeamDef result that refused a start because
// of its walk group, "" for any other result.
func WalkRefusalCode(text string) string {
	var b walkRefusalBody
	if !strings.HasPrefix(text, "{") || json.Unmarshal([]byte(text), &b) != nil {
		return ""
	}
	switch b.Code {
	case WalkLimitCode, WalkQueueFullCode, WalkGroupNotFoundCode:
		return b.Code
	}
	return ""
}

// walkGroupRefusal is the answer to a start its walk group refused; false for
// any other error.
func walkGroupRefusal(group string, err error) (tools.Result, bool) {
	var nf *store.ErrNotFound
	var full *store.WalkQueueFullError
	b := walkRefusalBody{Group: group}
	body := func() string { j, _ := json.Marshal(b); return string(j) }
	switch {
	case errors.Is(err, store.ErrWalkLimit):
		b.Code, b.Error = WalkLimitCode, fmt.Sprintf("run: walk group %q runs as many walks as it may", group)
		return errTransient(body(), "start the team again once a walk of the group has ended, or leave `admission` out to wait in the group's queue"), true
	case errors.As(err, &full):
		b.Code, b.Error = WalkQueueFullCode, fmt.Sprintf("run: walk group %q: %s", group, full)
		b.QueueCapacity, b.QueuedNow = &full.Capacity, &full.Queued
		return errTransient(body(), "start the team again once waiting walks of the group have started"), true
	case errors.As(err, &nf) && nf.Kind == "walk_group":
		b.Code, b.Error = WalkGroupNotFoundCode, fmt.Sprintf("run: the team counts its walks in walk group %q, which does not exist", group)
		return errBusiness(body(), "ask an operator to create the walk group; the team starts no walk without it"), true
	}
	return tools.Result{}, false
}

// checkStartBreakpoints is what is wrong with the breakpoints and reviews a
// start armed, "" for nothing.
func (t *TeamDef) checkStartBreakpoints(def teamgraph.Definition, team string, in teamDefInput) string {
	seed := breakpointSeed(in)
	if len(seed) == 0 {
		return ""
	}
	if err := teamrun.ValidateBreakpoints(seed); err != nil {
		return fmt.Sprintf("run: %s", err)
	}
	if err := teamrun.CheckBreakpointTargets(def, team, seed); err != nil {
		return fmt.Sprintf("run: %s", err)
	}
	// Only a debug PAUSE needs a human to ask. Review does not: its verdict
	// arrives through each member run's own review verb.
	//
	// REFUSED rather than degraded. interrupt_on_cap may silently fall back
	// to aborting because the fallback is still safe; a breakpoint's whole
	// job is to hold work back, so running at full speed because nobody can
	// be asked is the opposite of what the caller requested.
	for _, bp := range in.Breakpoints {
		if _, phase, ok := teamrun.ParseBreakpoint(bp); ok && phase != teamrun.Review && t.AskHuman == nil {
			return "run: breakpoints require the Interruption machinery, which is not wired on this server"
		}
	}
	return ""
}

// breakpointSeed is the set a start arms. review is sugar for "<state>:review"
// in it, so arming it at start and arming it live are one mechanism with one
// reader.
func breakpointSeed(in teamDefInput) []string {
	seed := append([]string(nil), in.Breakpoints...)
	for _, id := range in.Review {
		seed = append(seed, id+":"+string(teamrun.Review))
	}
	return seed
}

// runQueued answers a start whose walk waits. A stored one is left to the
// queue; any other is waited for here: by the call itself, or behind it.
func (t *TeamDef) runQueued(ctx context.Context, in teamDefInput, w *teamWalk) (tools.Result, error) {
	q, row, start := w.queued, w.row, w.start
	out := map[string]any{"name": row.Name, "def_id": row.DefID, "run_id": q.RunID, "queue_position": q.Position}
	switch {
	case w.pm.poll:
		// Its state in the caller's table stays queued until its turn.
		base := providers.WithRunClock(w.walkCtx, nil)
		recordPollWalk(ctx, w, q.RunID)
		safego.Go(base, "teamdef.queued_poll_walk", func() {
			finishPollWalk(w.bg, q.RunID, w.releaseLive, func() walkEnding {
				next, refusal := t.takeTurn(base, start, w, q.RunID)
				if next == nil {
					if base.Err() != nil || w.gone {
						return walkEnding{state: tools.ChildCancelled, res: tools.ChildResult{Error: "run: the walk was ended while it waited for a place in its walk group"}}
					}
					return walkEnding{state: tools.ChildFailed, res: tools.ChildResult{Error: refusal.Text}}
				}
				w.bg.SetState(q.RunID, tools.ChildRunning)
				next.walkCtx = providers.WithRunClock(next.walkCtx, nil)
				return next.pollEnding(in)
			})
		})
		out["state"] = tools.ChildQueued
		return okJSON(out)
	case w.detach:
		if !q.Stored {
			base := providers.WithRunClock(context.WithoutCancel(w.walkCtx), nil)
			safego.Go(base, "teamdef.queued_walk", func() { t.walkTurn(base, start, w, q.RunID) })
		}
		out["status"] = string(store.RunQueued)
		return okJSON(out)
	}
	endWait := providers.BeginWait(ctx) // the caller's run is parked while the walk waits
	next, refusal := t.takeTurn(w.walkCtx, start, w, q.RunID)
	endWait()
	if next == nil {
		return refusal, nil
	}
	return t.runWalk(ctx, in, next)
}

// StartQueued starts the stored walk runID, whose turn came, and walks it to
// its end. start is the WalkPlacing.Start it was queued with; ctx carries its
// starter.
func (t *TeamDef) StartQueued(ctx context.Context, runID string, start json.RawMessage) {
	var s queuedStart
	if err := json.Unmarshal(start, &s); err != nil {
		t.WalkQueue.LeaveQueue(ctx, runID, fmt.Errorf("the stored request of the walk could not be read: %w", err))
		return
	}
	next, _, err := t.startTurn(ctx, s, nil, runID)
	if err != nil {
		if !errors.Is(err, ErrWalkNotYet) {
			t.WalkQueue.LeaveQueue(ctx, runID, err)
		}
		return
	}
	next.walkBehind(runID)
}

// walkTurn waits for a detached walk's turn and walks it.
func (t *TeamDef) walkTurn(ctx context.Context, start queuedStart, w *teamWalk, runID string) {
	if next, _ := t.takeTurn(ctx, start, w, runID); next != nil {
		next.walkBehind(runID)
	}
}

// walkBehind walks a detached walk, off its caller's clock.
func (w *teamWalk) walkBehind(runID string) {
	w.walkCtx = providers.WithRunClock(w.walkCtx, nil)
	if _, werr := w.walk(); werr != nil {
		// No error text: it can carry provider configuration, and
		// walk() has already recorded it on the run.
		slog.Warn("teamdef: detached walk failed", "team", w.row.Name, "run_id", runID)
	}
}

// takeTurn waits for the turn of a walk queued here and starts it: the walk
// with its run open, or nil and the refusal once the walk has ended instead.
func (t *TeamDef) takeTurn(ctx context.Context, start queuedStart, prior *teamWalk, runID string) (next *teamWalk, refusal tools.Result) {
	cause := errors.New("the walk's start ended on an internal error") // a panic's
	defer func() { t.WalkQueue.LeaveQueue(ctx, runID, cause) }()
	for {
		tctx, err := t.WalkQueue.AwaitTurn(ctx, runID, prior.row.Name)
		if err != nil {
			cause, prior.gone = err, errors.Is(err, ErrWalkGone)
			return nil, errResult(fmt.Sprintf("run: %s", err))
		}
		next, refusal, err = t.startTurn(tctx, start, prior, runID)
		if err == nil {
			cause = nil
			return next, tools.Result{}
		}
		if !errors.Is(err, ErrWalkNotYet) {
			cause = err
			return nil, refusal
		}
	}
}

// startTurn takes a queued walk through op=run's steps again and opens its
// run, which takes its place in the group. An error that Is ErrWalkNotYet
// leaves the walk waiting; any other is the refusal that ends it.
func (t *TeamDef) startTurn(ctx context.Context, start queuedStart, prior *teamWalk, runID string) (*teamWalk, tools.Result, error) {
	var in teamDefInput
	if err := json.Unmarshal(start.Input, &in); err != nil {
		return nil, tools.Result{}, fmt.Errorf("the request of the waiting walk could not be read: %w", err)
	}
	in.DefID = start.DefID
	// The walk was handed out under its id: a refusal ends it under that id
	// rather than withdrawing it.
	w := &teamWalk{turn: runID, resolvedBy: start.ResolvedBy, withdraw: func() {}, releaseLive: func() {}, held: func(bool) {}}
	if prior != nil {
		w.pm, w.bg, w.releaseLive, w.held = prior.pm, prior.bg, prior.releaseLive, prior.held
	}
	w.detach = in.Mode == "detach"
	ctx = context.WithValue(ctx, ctxKeyWalkTurn{}, true)
	steps := []func() (bool, tools.Result, error){
		func() (bool, tools.Result, error) { return t.runResolveTeam(ctx, in, w) },
		func() (bool, tools.Result, error) { return t.runAdmit(ctx, in, w) },
		func() (bool, tools.Result, error) { return t.runOpenWalk(ctx, in, w) },
		func() (bool, tools.Result, error) { t.runWalkOptions(in, w); return t.runBuildRunner(in, w) },
	}
	for _, step := range steps {
		if stop, r, err := step(); stop || err != nil {
			switch {
			case w.turnErr != nil:
				err = w.turnErr
			case err == nil:
				err = errors.New(strings.TrimPrefix(r.Text, "run: "))
			}
			return nil, r, err
		}
	}
	return w, tools.Result{}, nil
}

func resolvedBy(in teamDefInput) string {
	if in.DefID != "" {
		return "def_id"
	}
	return "name"
}

// recordPollWalk files a poll-mode walk in the spawn ledger, as Agent poll mode
// records a child: on the caller's transcript, so a later resume can rebuild
// its handles. Recorded once nothing can withdraw the walk.
func recordPollWalk(ctx context.Context, w *teamWalk, runID string) {
	toolUseID := tools.ToolUseID(ctx)
	if toolUseID == "" || !tools.HasEventEmitter(ctx) {
		return
	}
	tools.EventEmitter(ctx)(providers.Event{Type: providers.EventSpawnChildStarted, SpawnChild: &providers.SpawnChildEventInfo{
		ToolUseID: toolUseID, RunID: runID, Agent: teamWalkLabel + w.row.Name, Mode: "poll",
		Kind: tools.ChildKindTeam, Team: w.row.Name, DefID: w.row.DefID,
		NoNotify: !w.pm.notify, CancelOnParentEnd: w.pm.cancelOnEnd,
	}})
}

// pollEnding walks a poll-mode walk and returns how it ended for the caller's
// table.
func (w *teamWalk) pollEnding(in teamDefInput) walkEnding {
	trace, werr := w.walk()
	answer := func(trace []teamrun.StepRecord, walkErr error) (map[string]any, error) {
		return w.answer(in, trace, walkErr)
	}
	return pollWalkResult(answer, trace, werr, w.walkCancelled, context.Cause(w.walkCtx))
}
