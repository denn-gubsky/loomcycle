// Package http — Connector interface implementation.
//
// The HTTP Server is the canonical connector.Connector implementation.
// Other wire transports (MCP, gRPC, future CLI) CONSUME the Connector
// rather than re-implementing business logic.
//
// Methods in this file are organised by Connector method group:
//   1. Run lifecycle: SpawnRun, CancelRun, GetRun, ListRuns
//   2. Agent management: RegisterAgent, UnregisterAgent, ListAgents
//   3. Builtin tool wrappers: Memory, Channel, AgentDef, SkillDef, Evaluation, Context
//   4. Pause/Resume/Snapshot: real impls (v0.8.18; wire shapes locked in v0.8.15)
//   5. Interruption (v0.8.16)

package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/agents"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/awaited"
	"github.com/denn-gubsky/loomcycle/internal/channels"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/errclassify"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/pause"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/safego"
	"github.com/denn-gubsky/loomcycle/internal/snapshot"
	"github.com/denn-gubsky/loomcycle/internal/snapshot/migrations"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
	"github.com/denn-gubsky/loomcycle/internal/walkaccess"
)

// Compile-time assertion that *Server satisfies connector.Connector.
// Adding new methods to the Connector interface forces a compile
// failure here until they're implemented — exactly the signal we want.
var _ connector.Connector = (*Server)(nil)

// --- 1. Run lifecycle ---

// SpawnRun translates a connector.SpawnRunRequest into a runner.RunInput
// and drives RunOnce. The blocking shape matches the Connector contract;
// transports that want streaming (MCP notifications, gRPC stream) hold a
// runner.Runner field separately and use it directly for that path.
func (s *Server) SpawnRun(ctx context.Context, req connector.SpawnRunRequest) (connector.SpawnRunResult, error) {
	// RunOnce strips the run's copy; this strips the ECHO, so a runs:batch
	// caller is not told its run carries a walk it was never placed in.
	req.ParentContext = connector.StripRuntimeParentContext(req.ParentContext)
	return s.runBlocking(ctx, connector.SpawnRequestToRunInput(req), req.ParentContext)
}

// runBlocking drives one run to completion and folds its events into a
// SpawnRunResult — the blocking half of SpawnRun, shared with the start of a
// configured run. parentContext is echoed back to the caller.
func (s *Server) runBlocking(ctx context.Context, in runner.RunInput, parentContext *store.ParentContext) (connector.SpawnRunResult, error) {
	return s.runBlockingObserved(ctx, in, parentContext, nil)
}

// runBlockingObserved is runBlocking that also tells observe the run's ids
// when it is registered, for a caller that may stop waiting before the run
// ends (a batch join at the server's bound). nil = no observer.
func (s *Server) runBlockingObserved(ctx context.Context, in runner.RunInput, parentContext *store.ParentContext, observe func(agentID, runID, sessionID string)) (connector.SpawnRunResult, error) {

	// Capture: the OnRegistered callback gives us the resolved IDs;
	// OnEvent accumulates text deltas + the final usage/stop_reason.
	var (
		regAgentID, regRunID, regSessionID string
		finalText                          loop.AnswerText
		runUsage                           connector.RunUsage
		finalStopReason                    string
		lastErrorMsg                       string
		limitCrossings                     []providers.LimitInfo
	)
	cb := runner.RunCallbacks{
		OnRegistered: func(agentID, runID, sessionID, _ string) {
			regAgentID, regRunID, regSessionID = agentID, runID, sessionID
			if observe != nil {
				observe(agentID, runID, sessionID)
			}
		},
		OnEvent: func(ev providers.Event) {
			finalText.Observe(ev)
			runUsage.Observe(ev)
			switch ev.Type {
			case providers.EventLimit:
				// RFC AW: surface any token-budget crossing on the BLOCKING
				// spawn result too — this path serves the non-streaming caller
				// (spawn_run/spawn_runs without run-event notifications), the
				// exact consumer SpawnRunResult.Limits exists for.
				if ev.Limit != nil {
					limitCrossings = append(limitCrossings, *ev.Limit)
				}
			case providers.EventDone:
				finalStopReason = ev.StopReason
			case providers.EventError:
				if ev.Error != "" {
					lastErrorMsg = ev.Error
				}
			}
		},
	}

	runErr := s.RunOnce(ctx, in, cb)
	if dup := (*runner.DuplicateRunError)(nil); errors.As(runErr, &dup) {
		// The key was already held: nothing started. Join the run that holds it.
		return s.existingRunResult(ctx, dup, true, parentContext), nil
	}

	result := connector.SpawnRunResult{
		AgentID:       regAgentID,
		RunID:         regRunID,
		SessionID:     regSessionID,
		Status:        string(terminalStatusOf(nil, loop.RunResult{StopReason: finalStopReason}, nil)),
		StopReason:    finalStopReason,
		FinalText:     finalText.String(),
		Usage:         runUsage.Usage(),
		Limits:        limitCrossings, // RFC AW: budget crossings, omitempty
		ParentContext: parentContext,  // v0.12.x: echo the lineage back to the caller
	}
	switch {
	case runErr != nil && errors.Is(runErr, context.Canceled):
		result.Status = string(store.RunCancelled)
		result.Error = runErr.Error()
	case runErr != nil:
		// Classify HERE, not in the MCP handler: this is the last point the
		// typed error exists. The line below flattens it to a string, and a
		// string is not something errors.Is can match.
		if info, ok := errclassify.CategoryOf(runErr); ok {
			result.ErrorInfo = &info
		}
		result.NoteQueueBound(runErr)
		result.Status = string(store.RunFailed)
		result.Error = runErr.Error()
	case lastErrorMsg != "" && loop.EndsRejected(finalStopReason):
		// A rejected run can say why (a hold nothing could rule on, feedback
		// with no iteration left to answer it) without having failed.
		result.Error = lastErrorMsg
	case lastErrorMsg != "":
		// Loop emitted an error event but didn't return a Go error
		// (rare — current loop returns errors via the err path; this
		// is belt-and-suspenders for any future event-only error path).
		result.Status = string(store.RunFailed)
		result.Error = lastErrorMsg
	}
	// The run's row has the last word on how it ended. The status above is
	// worked out from what this call saw — a Go error, the events — and a run
	// ended from outside leaves neither: cancelled by cancel_run or by its
	// own max_wall_seconds, RunOnce returns nil and no event says so, which
	// read here as "completed". The row was written by the same code that
	// ended the run, before RunOnce returned.
	if regRunID != "" && s.store != nil {
		if run, err := s.store.GetRun(context.WithoutCancel(ctx), regRunID); err == nil {
			result.UserID = run.UserID
			if store.IsTerminalRunStatus(run.Status) && string(run.Status) != result.Status {
				result.Status = string(run.Status)
				if run.StopReason != "" {
					result.StopReason = run.StopReason
				}
				if result.Error == "" {
					result.Error = run.ErrorMsg
				}
			}
		}
	}
	return result, nil
}

// userOfRun is the user a started run belongs to, read from its row: what the
// run's admission decided, not what the request asked for. "" when it cannot
// be read.
func (s *Server) userOfRun(ctx context.Context, runID string) string {
	if s.store == nil || runID == "" {
		return ""
	}
	run, err := s.store.GetRun(context.WithoutCancel(ctx), runID)
	if err != nil {
		return ""
	}
	return run.UserID
}

// SpawnRunBatch implements the RFC Y external fan-out (mode "join"): spawn every
// child concurrently via SpawnRun and join them. Each child flows through the
// SAME per-user admission gate as a lone SpawnRun (RunOnce → sem.AcquireForUser),
// so there is deliberately NO wrapper semaphore here — admission back-pressure
// and per-user fairness are already enforced one level down, and adding a second
// gate would only double-count. The batch caller's ctx (carrying the
// authoritative principal/tenant from the auth middleware) is passed to every
// child, so children inherit the caller's tenant via the normal WithRunIdentity
// path — no manual tenant threading. Per-child failures are captured in that
// child's SpawnRunResult; the batch itself errors only on a malformed request
// (over-cap / unsupported mode).
//
// Mode "detach" returns once every child has started or been refused, with
// each started child's handle (status "running"); the runs go on after the
// call returns (spawnDetached).
func (s *Server) SpawnRunBatch(ctx context.Context, req connector.BatchSpawnRequest) (connector.BatchSpawnResult, error) {
	n := len(req.Spawns)
	if n == 0 {
		return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: no spawns supplied")
	}
	if n > connector.MaxBatchSpawns {
		return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: %d spawns exceeds the per-batch cap of %d", n, connector.MaxBatchSpawns)
	}
	// Every child is a FRESH run, so every child needs a prompt. A run with no
	// user turn reaches the model as a null turn: it gets the system prompt and
	// nothing to act on, answers whatever that implies, and COMPLETES — so the
	// caller reads a green envelope and the emptiness is visible only in the
	// thinking trace. handleSpawnRun has refused this since F47 and handleRuns
	// since before that; the two batch surfaces never did, so the identical
	// mistake was a 422 on one path and a silently-empty run on another.
	//
	// The guard lives HERE rather than in each handler because there are two of
	// them — the MCP tool and POST /v1/runs:batch — and the HTTP one performs no
	// per-child validation at all. One place, or it is a coin flip which surface
	// a caller happens to use.
	//
	// It fails the BATCH rather than the child, matching how a missing `agent` is
	// already treated: a malformed spec is a caller error, not a run outcome.
	for i := range req.Spawns {
		if len(req.Spawns[i].Segments) == 0 {
			return connector.BatchSpawnResult{}, fmt.Errorf(
				`spawn_runs: spawns[%d].segments is required — a run with no user turn sends the model an empty prompt and completes anyway. Pass segments: [{"role":"user","content":[{"type":"trusted-text","text":"..."}]}]`, i)
		}
		// So is a block type nobody knows. RunOnce refuses it too, but as one
		// failed child in a green envelope; here it fails the batch, on
		// runs:batch, gRPC and MCP alike.
		if err := loop.ValidateSegmentTypes(req.Spawns[i].Segments); err != nil {
			return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: spawns[%d]: %v", i, err)
		}
		// An over-long parent_context field is the same kind of malformed spec,
		// and the MCP tool already refuses the batch for it with this message.
		// RunOnce would catch it too, but as one failed child in an otherwise
		// green envelope — a different answer on runs:batch and gRPC than on MCP.
		if msg, ok := connector.ValidateParentContext(req.Spawns[i].ParentContext); !ok {
			return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: spawns[%d]: %s", i, msg)
		}
		// A key is one run. Two children sharing one would race for it, and
		// which of them ran would be chance — almost certainly a mistake in
		// how the caller built its keys.
		if msg, ok := connector.ValidateMaxWallSeconds(req.Spawns[i].MaxWallSeconds); !ok {
			return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: spawns[%d]: %s", i, msg)
		}
		key := req.Spawns[i].IdempotencyKey
		if msg, ok := connector.ValidateIdempotencyKey(key); !ok {
			return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: spawns[%d]: %s", i, msg)
		}
		for j := 0; key != "" && j < i; j++ {
			if req.Spawns[j].IdempotencyKey == key {
				return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: spawns[%d] and spawns[%d] carry the same idempotency_key", j, i)
			}
		}
	}

	mode := req.Mode
	if mode == "" {
		mode = "join"
	}
	switch mode {
	case "join":
	case "detach":
		// timeout_ms bounds how long the CALL waits for its children. A
		// detached batch does not wait, so there is nothing for it to bound,
		// and reading it as a per-run deadline instead would invent a timeout
		// model-driven runs do not have anywhere else. Refused rather than
		// ignored, so a caller relying on it learns it has no effect.
		if req.TimeoutMS > 0 {
			return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: timeout_ms cannot be combined with mode %q: a detached run outlives the call, so there is no join to bound; bound the run itself with max_wall_seconds on each spawn, or stop it with cancel_run", "detach")
		}
	default:
		return connector.BatchSpawnResult{}, fmt.Errorf("spawn_runs: mode %q not supported (want %q or %q)", mode, "join", "detach")
	}

	// The join's deadline, so that it ends even when its caller never does (a
	// gRPC call with no deadline once waited for ever on a child keyed to
	// someone else's run that never ended). A detached batch does not wait.
	//
	// The request's timeout_ms is the caller's deadline on its runs: a fresh
	// child still going when it passes is cancelled — its RunOnce ctx derives
	// from this one. Without it the server's LOOMCYCLE_BATCH_JOIN_TIMEOUT only
	// ends the wait: each child still going is reported with its ids and goes
	// on (joinChildUntil). A child joined to an existing run by idempotency_key
	// is never cancelled by either: that run belongs to another request.
	var timeoutMS, serverBound time.Duration
	if mode == "join" {
		if req.TimeoutMS > 0 {
			timeoutMS = time.Duration(req.TimeoutMS) * time.Millisecond
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeoutCause(ctx, timeoutMS, errBatchJoinTimedOut)
			defer cancel()
		} else if c := s.cfg(); c != nil {
			serverBound = c.Env.BatchJoinTimeout
		}
	}
	waitCtx := ctx
	if serverBound > 0 {
		var stop context.CancelFunc
		waitCtx, stop = context.WithTimeoutCause(ctx, serverBound, errBatchJoinWaitEnded)
		defer stop()
	}

	results := make([]connector.SpawnRunResult, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := range req.Spawns {
		safego.Go(ctx, "runs.batch_child", func() {
			defer wg.Done()
			// A child whose goroutine panicked still has its row in the
			// index-aligned envelope: a failed one.
			filled := false
			defer func() {
				if !filled {
					results[i] = connector.SpawnRunResult{Status: string(store.RunFailed),
						ParentContext: req.Spawns[i].ParentContext, Error: errRunGoroutinePanicked.Error()}
				}
				if req.OnChildSettled != nil { // before wg.Done: never after the call returns
					req.OnChildSettled(i, results[i])
				}
			}()
			spawn := req.Spawns[i]
			// Batch children are always fresh runs — a per-spawn session_id
			// would continue an existing session, which the fan-out shape never
			// intends. ParentContext is the caller's own opaque lineage (cost
			// attribution); preserve it verbatim — the caller groups a batch by
			// setting a shared root_agent_run_id across its spawns.
			spawn.SessionID = ""
			if mode == "detach" {
				results[i] = s.spawnDetached(ctx, spawn)
				filled = true
				return
			}
			if serverBound > 0 {
				results[i] = s.joinChildUntil(ctx, waitCtx, serverBound, spawn)
				filled = true
				return
			}
			res := batchChildResult(s.SpawnRun(ctx, spawn))
			markJoinTimedOut(ctx, timeoutMS, &res)
			results[i] = res
			filled = true
		})
	}
	wg.Wait()

	return connector.BatchSpawnResult{Results: results, Spawned: n}, nil
}

// errBatchJoinTimedOut is the cause a request's timeout_ms carries. The run
// end reads it on a child's ctx to record the child cancelled, and a child's
// slot reads it to say why.
var errBatchJoinTimedOut = errors.New("batch join timed out")

// errBatchJoinWaitEnded is the cause the server's join bound carries. It is on
// the wait only, never on a child's run ctx, so no run is ended by it.
var errBatchJoinWaitEnded = errors.New("batch join stopped waiting")

// batchChildResult folds a child's dispatch error into its own slot.
func batchChildResult(res connector.SpawnRunResult, err error) connector.SpawnRunResult {
	if err == nil {
		return res
	}
	// SpawnRun captures run failures in-result and returns a nil error; a
	// non-nil error here is an unexpected dispatch failure. Surface it in THIS
	// child's envelope, never fail the batch.
	res.Status = string(store.RunFailed)
	if res.Error == "" {
		res.Error = err.Error()
	}
	// Batch children are a fourth writer of failure state; classify here too
	// so a child refused by admission is as legible as a single spawn_run
	// refused the same way.
	if res.ErrorInfo == nil {
		if info, ok := errclassify.CategoryOf(err); ok {
			res.ErrorInfo = &info
		}
	}
	if res.QueueCapacity == 0 {
		res.NoteQueueBound(err)
	}
	return res
}

// joinChildUntil runs one join child under the server's bound: it waits for
// the child until waitCtx ends, and when the bound is what ended it, stops
// waiting without ending the run.
//
// The run's ctx follows the caller's (followCtx) — values, and cancellation
// while the join waits — so a caller that leaves or whose deadline passes
// ends the child exactly as it did before the bound existed. At the bound a
// registered run is cut loose from the caller and reported with its ids, and
// goes on after the call returns, holding its admission slot until it ends,
// like a detached child: the transport's ctx ending with the call must not
// end it. A child not registered by then (still being admitted, or joined to
// an existing run by idempotency_key, which registers nothing) is withdrawn
// instead, so no run starts that the caller holds no id for; withdrawing a
// joined child only ends the wait, never the run another request started.
func (s *Server) joinChildUntil(ctx, waitCtx context.Context, bound time.Duration, spawn connector.SpawnRunRequest) connector.SpawnRunResult {
	spawn.ParentContext = connector.StripRuntimeParentContext(spawn.ParentContext)
	runCtx := newFollowCtx(ctx)
	defer runCtx.release() // a child that ended needs its watcher no more

	var (
		mu                        sync.Mutex
		registered, withdrawn     bool
		agentID, runID, sessionID string
	)
	observe := func(a, r, ses string) {
		mu.Lock()
		defer mu.Unlock()
		registered, agentID, runID, sessionID = true, a, r, ses
	}
	ended := make(chan connector.SpawnRunResult, 1)
	safego.Go(runCtx, "runs.batch_join_child", func() {
		// Sent on a panic too: every path below waits for it.
		res := connector.SpawnRunResult{Status: string(store.RunFailed), ParentContext: spawn.ParentContext, Error: errRunGoroutinePanicked.Error()}
		defer func() { ended <- res }()
		res = batchChildResult(s.runBlockingObserved(runCtx, connector.SpawnRequestToRunInput(spawn), spawn.ParentContext, observe))
	})

	select {
	case res := <-ended:
		return res
	case <-waitCtx.Done():
	}
	if !errors.Is(context.Cause(waitCtx), errBatchJoinWaitEnded) {
		// The caller left first. Its departure reaches the run through
		// runCtx, which ends it as before; report what that leaves.
		return <-ended
	}
	mu.Lock()
	if registered {
		runCtx.release()
	} else {
		withdrawn = true
		runCtx.abort()
	}
	mu.Unlock()
	if withdrawn {
		res := <-ended
		switch {
		case res.Deduplicated:
			if !store.IsTerminalRunStatus(store.RunStatus(res.Status)) {
				res.Error = fmt.Sprintf("join timed out after %s; the run goes on (another request with this idempotency_key started it): read it by run_id", bound)
			}
		case res.RunID == "":
			res.Status = string(store.RunCancelled)
			res.Error = fmt.Sprintf("join timed out after %s before the run was admitted; it was not started", bound)
		default:
			// Registered in the instant after the withdrawal: it was ended
			// as it started, by the abort.
			res.Status = string(store.RunCancelled)
			res.Error = fmt.Sprintf("join timed out after %s as the run was being admitted; it was withdrawn", bound)
		}
		return res
	}
	select {
	case res := <-ended: // it ended as the bound passed
		return res
	default:
	}
	res := connector.SpawnRunResult{
		AgentID: agentID, RunID: runID, SessionID: sessionID,
		Status:        string(store.RunRunning),
		ParentContext: spawn.ParentContext,
		Error:         fmt.Sprintf("join timed out after %s; the run goes on: read it by run_id", bound),
	}
	if s.store != nil {
		if run, err := s.store.GetRun(context.WithoutCancel(ctx), runID); err == nil {
			res.Status = string(run.Status) // queued while it waits for a run slot
			res.UserID = run.UserID
		}
	}
	return res
}

// followCtx is a run ctx that carries its parent's values and follows its
// parent's cancellation until released, and after that ends only through what
// derives from it (the cancel registry). Until release, Err and Cause are the
// parent's own, so a run its caller ended is recorded exactly as one whose ctx
// was the caller's. It reports no deadline, so nothing below it copies the
// caller's deadline into a bound that would outlive the release.
type followCtx struct {
	context.Context // context.WithoutCancel(parent): values only
	done            chan struct{}
	stop            chan struct{}
	stopOnce        sync.Once
	doneOnce        sync.Once
	mu              sync.Mutex
	err             error
}

func newFollowCtx(parent context.Context) *followCtx {
	c := &followCtx{Context: context.WithoutCancel(parent), done: make(chan struct{}), stop: make(chan struct{})}
	safego.Go(parent, "runs.follow_ctx", func() {
		select {
		case <-parent.Done():
			c.end(parent.Err())
		case <-c.stop:
		}
	})
	return c
}

func (c *followCtx) Done() <-chan struct{} { return c.done }

func (c *followCtx) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

func (c *followCtx) end(err error) {
	c.doneOnce.Do(func() {
		c.mu.Lock()
		c.err = err
		c.mu.Unlock()
		close(c.done)
	})
}

// release stops following the parent; the ctx ends no more of itself.
func (c *followCtx) release() { c.stopOnce.Do(func() { close(c.stop) }) }

// abort ends the ctx now, as a cancel would.
func (c *followCtx) abort() {
	c.release()
	c.end(context.Canceled)
}

// markJoinTimedOut says, in a child's own slot, that the request's timeout_ms
// came before the child's end. A run another request started keeps the status
// its row has — running, as a rule — and its ids, so the caller can read or
// stream it by run_id. This batch's own run was cut off by the deadline, so it
// reads cancelled whatever the cut left behind: the loop takes a stream closed
// by a cancelled ctx for a finished turn, and the run comes back "completed"
// with whatever partial text it had. Only that deadline is reported: a caller
// that left is not there to read the envelope.
//
// It is called as the child's call returns, so a child marked here was still
// going when the deadline fired, short of one that ended in the instant before.
func markJoinTimedOut(joinCtx context.Context, bound time.Duration, res *connector.SpawnRunResult) {
	if !errors.Is(context.Cause(joinCtx), errBatchJoinTimedOut) {
		return
	}
	switch {
	case res.Deduplicated:
		if !store.IsTerminalRunStatus(store.RunStatus(res.Status)) {
			res.Error = fmt.Sprintf("join timed out after %s; the run goes on (another request with this idempotency_key started it): read it by run_id", bound)
		}
	case res.RunID == "":
		res.Status = string(store.RunCancelled)
		res.Error = fmt.Sprintf("join timed out after %s before the run was admitted; it was not started", bound)
	default:
		res.Status = string(store.RunCancelled)
		res.Error = fmt.Sprintf("join timed out after %s; the run was cancelled", bound)
	}
}

// CancelRun looks up the run by agent_id and triggers cancellation
// via the in-memory cancel registry. The registry's Cancel handles
// the BFS cascade to sub-agents internally.
func (s *Server) CancelRun(ctx context.Context, agentID, reason string) (connector.CancelRunResult, error) {
	if agentID == "" {
		return connector.CancelRunResult{}, fmt.Errorf("agent_id required")
	}
	// The cancel goes ahead; a typed reason from a caller whose words are
	// no-trace does not go with it, and neither does one for a no-trace run
	// (below, once the run is read).
	if principalIsNoTrace(ctx) {
		reason = ""
	}
	// Tenant ownership gate (RFC L/N): this method backs gRPC CancelAgent + the
	// MCP cancel_run tool, both of which dispatch with a principal-bearing ctx.
	// A cancel keyed only by agent_id must not reach another tenant's run (ids
	// are not secret; cluster cancel broadcasts). tenantStore folds a
	// cross-tenant/missing run into an opaque ErrNotFound; open/legacy/admin see
	// all tenants so behaviour is unchanged for them. A member is
	// confined to its own runs, as on HTTP: another user's run is the same
	// ErrNotFound, never a cancel and never an AlreadyEnded answer.
	if s.store != nil {
		run, err := s.tenantStore(ctx).GetRunByAgentID(ctx, agentID)
		if err != nil {
			return connector.CancelRunResult{}, err
		}
		if !runOwnershipOK(ctx, run) || !s.allowlistReachesRun(ctx, run.ID) {
			return connector.CancelRunResult{}, &store.ErrNotFound{Kind: "run", ID: agentID}
		}
		// MCP cancel_run can name a walk by its agent id (team:<name>).
		if err := s.authorizeWalkCancel(ctx, agentID); err != nil {
			return connector.CancelRunResult{}, err
		}
		// The cancel is broadcast to every replica with its reason.
		if run.Retention == retentionmode.None {
			reason = ""
		}
	}
	res, ok := s.cancelReg.Cancel(agentID, reason)
	if !ok {
		// Run may already have completed. Check the store to
		// distinguish "never existed" from "already ended".
		if s.store != nil {
			if run, err := s.store.GetRunByAgentID(ctx, agentID); err == nil {
				// Still running on its row with no live loop behind it: the
				// cancel ends the row.
				if s.finishUnheldRun(ctx, run, reason) {
					return connector.CancelRunResult{Cancelled: true}, nil
				}
				return connector.CancelRunResult{AlreadyEnded: true}, nil
			}
		}
		return connector.CancelRunResult{}, &store.ErrNotFound{Kind: "run", ID: agentID}
	}
	return connector.CancelRunResult{
		Cancelled:    res.Cancelled,
		CascadeCount: len(res.Cascaded),
	}, nil
}

// GetRun returns a status snapshot for one tracked agent_id. Maps the
// store's persistence-layer Run shape onto the connector's wire shape.
func (s *Server) GetRun(ctx context.Context, agentID string) (connector.Run, error) {
	if s.store == nil {
		return connector.Run{}, fmt.Errorf("get_run requires persistence (no Store configured)")
	}
	// Tenant-gated like every other run read (HTTP handleGetAgent, gRPC
	// GetAgent): agent ids are not secret, and this is what MCP get_run — a
	// tenant-reachable tool since per-tenant MCP sessions — answers from. A
	// cross-tenant run folds into the same opaque not-found a missing one gets.
	r, err := s.tenantStore(ctx).GetRunByAgentID(ctx, agentID)
	if err != nil {
		return connector.Run{}, err
	}
	view := walkaccess.Of(ctx, r)
	if view == walkaccess.Hidden || !s.allowlistReachesRow(ctx, r) {
		return connector.Run{}, &store.ErrNotFound{Kind: "run", ID: agentID}
	}
	out := s.singleRunToConnector(ctx, r)
	switch view {
	case walkaccess.Row:
		out.Withhold()
	case walkaccess.Open:
		if err := s.RecordWalkOpened(ctx, r, "run"); err != nil {
			return connector.Run{}, err
		}
	}
	return out, nil
}

// GetRunByRunID is GetRun addressed by run id — the connector side of GET
// /v1/runs/{run_id}, with the same tenant and isolated-member gates.
func (s *Server) GetRunByRunID(ctx context.Context, runID string) (connector.Run, error) {
	if s.store == nil {
		return connector.Run{}, fmt.Errorf("get_run requires persistence (no Store configured)")
	}
	if !validIdent(runID) {
		return connector.Run{}, fmt.Errorf("run_id must match [A-Za-z0-9_-]{1,128}")
	}
	r, err := s.tenantStore(ctx).GetRun(ctx, runID)
	if err != nil {
		return connector.Run{}, err
	}
	view := walkaccess.Of(ctx, r)
	if view == walkaccess.Hidden || !s.allowlistReachesRow(ctx, r) {
		return connector.Run{}, &store.ErrNotFound{Kind: "run", ID: runID}
	}
	out := s.singleRunToConnector(ctx, r)
	switch view {
	case walkaccess.Row:
		out.Withhold()
	case walkaccess.Open:
		if err := s.RecordWalkOpened(ctx, r, "run"); err != nil {
			return connector.Run{}, err
		}
	}
	return out, nil
}

// singleRunToConnector adds what only a single-run read reports — the answer,
// the spec, a configured run's draft and a running run's awaited state — so
// both GetRun paths answer alike, and like singleRunResponse on HTTP.
func (s *Server) singleRunToConnector(ctx context.Context, r store.Run) connector.Run {
	out := storeRunToConnector(r)
	out.RootRunID = store.ServedRootRunID(ctx, s.store.GetRun, r)
	out.Result = r.Result
	out.Spec = connector.ServedRunSpec(r.RunConfig)
	out.TeamProgress = s.TeamProgress(ctx, r)
	out.NeedsPerson = awaited.PersonNeededBy(ctx, s.store, r)[r.ID]
	if r.Status == store.RunConfigured {
		if d, err := s.store.GetRunDraft(ctx, r.ID); err == nil {
			out.Draft = d
		}
	}
	if r.Status == store.RunRunning {
		out.AwaitedState, out.AwaitedOn = awaited.ForRun(ctx, s.store, r.ID)
		out.HeldReview = s.HeldReview(ctx, r)
	}
	if r.Status == store.RunQueued {
		if pos, ok := s.walkQueuePosition(ctx, r); ok {
			out.QueuePosition, out.QueueReason = pos, connector.QueueReasonWalkLimit
		} else if q, ok := s.queuePositionOf(r.AgentID); ok {
			out.QueuePosition, out.QueueReason = q.Position, q.Reason
		}
	}
	return out
}

// ListRuns enumerates runs. Today only the UserID filter has an
// optimised store path (ListActiveRunsByUser); other combinations
// fall through to a broader query that the storetest contract suite
// already exercises.
func (s *Server) ListRuns(ctx context.Context, filter connector.ListRunsFilter) ([]connector.Run, error) {
	if s.store == nil {
		return nil, fmt.Errorf("list_runs requires persistence (no Store configured)")
	}
	limit := filter.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	// A member (isolated or not) sees only its OWN runs: another user id is an
	// empty list, the same answer HTTP GET /v1/users/{user_id}/agents gives, so
	// the listing is no cross-user enumeration.
	if filter.UserID != "" && s.otherUsersRuns(ctx, filter.UserID) {
		return []connector.Run{}, nil
	}
	// User ids are only unique within a tenant, so the tenant goes into the
	// query: a tenant session asking about a user id that also exists in
	// another tenant sees only its own runs, and the other tenant's rows
	// cannot use up the store's row bound. "" = every tenant.
	ts := s.tenantStore(ctx)
	queryTenant := ts.tenantID
	if ts.allTenants {
		queryTenant = ""
	}
	var rows []store.Run
	tree := s.runTree(ctx)
	switch {
	case filter.UserID != "" && tree.Restricted():
		// A token limited to certain agents lists only the runs in trees it
		// could have started, and its page is filled past the rows it may not
		// see rather than cut short by them.
		keep := func(r store.Run) bool { return ts.visible(r.TenantID) && tree.ReachesKnown(runLink(r)) }
		rs, _, err := store.CollectRunsByUser(ctx, s.store, queryTenant, filter.UserID, []store.RunStatus{store.RunStatus(filter.Status)}, keep, 0, limit)
		if err != nil {
			return nil, err
		}
		rows = rs
	case filter.UserID != "":
		rs, err := s.store.ListActiveRunsByUser(ctx, queryTenant, filter.UserID, store.RunStatus(filter.Status))
		if err != nil {
			return nil, err
		}
		rows = rs
	default:
		// No optimised non-user query exists today; fall through to a
		// scan via storetest semantics. For v0.8.15 we require a UserID
		// filter; callers omitting it get an explicit error so they
		// don't accidentally walk the entire runs table.
		return nil, fmt.Errorf("list_runs without user_id is not supported in v0.8.15; supply user_id in filter")
	}
	// Still needed: the store reads tenant "" as "all tenants", so a
	// non-admin principal whose tenant is "" gets every tenant's rows back
	// and must be narrowed here.
	out := make([]connector.Run, 0, len(rows))
	for _, r := range rows {
		if len(out) >= limit {
			break
		}
		if !ts.visible(r.TenantID) {
			continue
		}
		out = append(out, storeRunToConnector(r))
	}
	return out, nil
}

// ListWalkRuns is the connector side of GET /v1/runs?walk_id=, through the
// same walkRuns gate. Running rows carry their awaited state and the walk's
// own row its result, as on HTTP.
func (s *Server) ListWalkRuns(ctx context.Context, walkID string, limit int, cursor string) (connector.WalkRuns, error) {
	if s.store == nil {
		return connector.WalkRuns{}, fmt.Errorf("list_runs requires persistence (no Store configured)")
	}
	runs, next, err := s.walkRuns(ctx, walkID, limit, cursor)
	if err != nil {
		return connector.WalkRuns{}, err
	}
	out := make([]connector.Run, 0, len(runs))
	for _, r := range runs {
		c := storeRunToConnector(r)
		if r.Status == store.RunRunning {
			c.AwaitedState, c.AwaitedOn = awaited.ForRun(ctx, s.store, r.ID)
		}
		if r.ID == walkID {
			c.Result = r.Result
		}
		if walkaccess.Of(ctx, r) != walkaccess.Full {
			c.Withhold()
		}
		out = append(out, c)
	}
	return connector.WalkRuns{Runs: out, NextCursor: next}, nil
}

// ListChildRuns is the connector side of GET /v1/runs?parent_run_id=, through
// the same childRuns gate. Running rows carry their awaited state, as on HTTP.
func (s *Server) ListChildRuns(ctx context.Context, parentRunID string, limit int, cursor string) (connector.WalkRuns, error) {
	if s.store == nil {
		return connector.WalkRuns{}, fmt.Errorf("list_runs requires persistence (no Store configured)")
	}
	runs, next, err := s.childRuns(ctx, parentRunID, limit, cursor)
	if err != nil {
		return connector.WalkRuns{}, err
	}
	out := make([]connector.Run, 0, len(runs))
	for _, r := range runs {
		c := storeRunToConnector(r)
		if r.Status == store.RunRunning {
			c.AwaitedState, c.AwaitedOn = awaited.ForRun(ctx, s.store, r.ID)
		}
		out = append(out, c)
	}
	return connector.WalkRuns{Runs: out, NextCursor: next}, nil
}

func storeRunToConnector(r store.Run) connector.Run {
	usage := &providers.Usage{
		InputTokens:         r.InputTokens,
		OutputTokens:        r.OutputTokens,
		CacheCreationTokens: r.CacheCreationTokens,
		CacheReadTokens:     r.CacheReadTokens,
		CacheCreationLong:   r.CacheWriteLongTokens,
		Model:               r.Model,
	}
	// The run row keeps only the total and the long part; the rest is 5m,
	// so the split still sums to CacheCreationTokens.
	usage.CacheCreation5m = max(usage.CacheCreationTokens-usage.CacheCreationLong, 0)
	if usage.InputTokens == 0 && usage.OutputTokens == 0 && usage.Model == "" {
		usage = nil
	}
	out := connector.Run{
		AgentID:       r.AgentID,
		RunID:         r.ID,
		SessionID:     r.SessionID,
		UserID:        r.UserID,
		Agent:         r.Agent,
		ParentAgentID: r.ParentAgentID,
		ParentRunID:   r.ParentRunID,
		Status:        string(r.Status),
		StartedAt:     r.StartedAt,
		StopReason:    r.StopReason,
		Retention:     r.Retention,
		TraceID:       r.TraceID,
		Usage:         usage,
		Error:         r.ErrorMsg,
		ParentContext: r.ParentContext,
		Interactive:   r.Interactive,
		ReplicaID:     r.ReplicaID,
	}
	if !r.CompletedAt.IsZero() {
		ct := r.CompletedAt
		out.CompletedAt = &ct
	}
	return out
}

// --- 2. Agent management ---

// RegisterAgent persists a dynamic agent in store.dynamic_agents.
// Privileged tools (Write/Edit/Workspace) are stripped unless the operator
// has set LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS=1. Collisions with
// static agents (from yaml / discovery) are rejected.
func (s *Server) RegisterAgent(ctx context.Context, req connector.RegisterAgentRequest) (connector.AgentDescriptor, error) {
	if err := agents.ValidateName(req.Name); err != nil {
		return connector.AgentDescriptor{}, fmt.Errorf("invalid agent name: %w", err)
	}
	if req.SystemPrompt == "" {
		return connector.AgentDescriptor{}, fmt.Errorf("system_prompt required")
	}
	if len(req.SystemPrompt) > 64*1024 {
		return connector.AgentDescriptor{}, fmt.Errorf("system_prompt exceeds 64KB cap")
	}
	if err := config.ValidateToolRemovals(req.Tools); err != nil {
		return connector.AgentDescriptor{}, err
	}
	// A new registration naming a removed tool is refused with the line to
	// change (RFC GW P15 Q1). A removed field never reaches here: the
	// request type has none, so each transport asks its raw request.
	if err := config.RefuseRemovedAuthoring(req.Tools, nil); err != nil {
		return connector.AgentDescriptor{}, err
	}
	// A "-Name" removal alone grants nothing, so it is the empty list here.
	if grants, _ := config.SplitTools(req.Tools); len(grants) == 0 {
		return connector.AgentDescriptor{}, fmt.Errorf("tools required (default-deny model)")
	}
	// The same rule operator yaml and AgentDef create/fork apply: a stored
	// row with both resolves to the pin, so the tier would be silently dead.
	if err := config.ValidateRoutingMode(req.Provider, req.Model, req.Tier); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateCryptoScopes(req.CryptoScopes); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateRestoreScopes(req.RestoreScopes); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateReleaseScopes(req.ReleaseScopes); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateGitRemote(req.GitRemote); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateDocumentSync(req.DocumentSync); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateAgentWorkspace(req.Workspace); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateAgentWebhooks(req.Webhooks); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if err := config.ValidateStatementMethods(req.Provider, req.StatementMethods); err != nil {
		return connector.AgentDescriptor{}, err
	}
	if _, collides := s.cfg().Agents[req.Name]; collides {
		return connector.AgentDescriptor{}, errRegisterNameUnavailable(req.Name)
	}
	if s.store == nil {
		return connector.AgentDescriptor{}, fmt.Errorf("register_agent requires persistence (no Store configured)")
	}
	// A team's own agent runs as "<team>/<name>"; a registered agent of that
	// name would share its agent-scoped state. AgentDef create refuses the
	// same, naming the team's agent; register_agent has no per-name grant, so
	// its refusal is the one any unavailable name gets and does not tell the
	// caller what a team declares.
	if declared, err := builtin.TeamDeclaresLocalAgent(ctx, s.store, tenantFromCtx(ctx), req.Name); err != nil {
		return connector.AgentDescriptor{}, err
	} else if declared {
		return connector.AgentDescriptor{}, errRegisterNameUnavailable(req.Name)
	}

	allowedTools := stripPrivilegedTools(req.Tools, s.cfg().Env.MCPAllowPrivilegedTools)
	// Judged against the tools the agent is actually registered with.
	if err := config.ValidateToolModes(req.ToolModes, allowedTools); err != nil {
		return connector.AgentDescriptor{}, err
	}
	// RFC FY Part B: what an AgentDef create is held to, for a non-operator
	// caller — the member ceiling, and no name a definition holds.
	if err := builtin.CheckRegisteredAgent(ctx, s.cfg(), s.store, req, allowedTools); err != nil {
		return connector.AgentDescriptor{}, err
	}
	// A registered agent has no sql_scopes: its app grant is held to the
	// default (RFC IO §5).
	if err := s.cfg().CheckAgentWorkspaceApp(req.Workspace, allowedTools, req.MemoryScopes, nil); err != nil {
		return connector.AgentDescriptor{}, err
	}

	def := config.AgentDef{
		SystemPrompt:     req.SystemPrompt,
		Tools:            allowedTools,
		Tier:             req.Tier,
		Provider:         req.Provider,
		Model:            req.Model,
		Effort:           req.Effort,
		MaxTokens:        req.MaxTokens,
		MemoryScopes:     req.MemoryScopes,
		MaxIterations:    req.MaxIterations,
		Channels:         req.Channels,
		EvaluationScopes: req.EvaluationScopes,
		Interruption:     req.Interruption,
		CryptoScopes:     req.CryptoScopes,
		RestoreScopes:    req.RestoreScopes,
		ReleaseScopes:    req.ReleaseScopes,
		ToolModes:        req.ToolModes,
		GitRemote:        req.GitRemote,
		DocumentSync:     req.DocumentSync,
		Workspace:        req.Workspace.Clone(),
		StatementMethods: req.StatementMethods,
		Webhooks:         req.Webhooks,
	}
	defJSON, err := json.Marshal(def)
	if err != nil {
		return connector.AgentDescriptor{}, fmt.Errorf("marshal agent def: %w", err)
	}

	createdAt := time.Now().UTC()
	expiresAt := computeExpiresAt(createdAt, req.TTLSeconds, dynamicAgentDefaultTTLSeconds)

	row := store.DynamicAgent{
		Creator:     builtin.AgentRegistrant(ctx, tenantFromCtx(ctx)),
		Name:        req.Name,
		Definition:  defJSON,
		CreatedAt:   createdAt,
		ExpiresAt:   expiresAt,
		Description: req.Description,
		// RFC N: stamp the tenant from the authoritative principal in ctx
		// (RegisterAgentRequest carries no tenant — never trust the wire).
		// "" = shared/legacy tenant. Scopes the dynamic registration to
		// the registering principal's tenant so it can't clobber another
		// tenant's same-named agent.
		TenantID: tenantFromCtx(ctx),
	}
	err = s.changeRegistration(ctx, row.TenantID, row.Name, func(live *store.DynamicAgent) (bool, error) {
		var seen time.Time
		if live != nil {
			seen = live.CreatedAt
		}
		return s.store.DynamicAgentPut(ctx, row, seen)
	})
	if errors.Is(err, builtin.ErrRegistrationHeld) {
		err = errRegisterNameUnavailable(req.Name)
	}
	if err != nil {
		return connector.AgentDescriptor{}, err
	}

	desc := connector.AgentDescriptor{
		Name:           req.Name,
		Source:         "dynamic",
		Tools:          allowedTools,
		EffectiveTools: effectiveAgentTools(def),
		Tier:           req.Tier,
		Provider:       req.Provider,
		Model:          req.Model,
		Description:    req.Description,
		CreatedAt:      &createdAt,
	}
	if !expiresAt.IsZero() {
		desc.ExpiresAt = &expiresAt
	}
	return desc, nil
}

// errRegisterNameUnavailable is register_agent's one refusal for a name it
// cannot take, whatever holds it, so the refusal never says which.
func errRegisterNameUnavailable(name string) error {
	return fmt.Errorf("agent name %q is not available; choose a different name", name)
}

// changeRegistration judges the live registration of name for the caller
// (builtin.JudgeRegistration) and applies write to the one judged. write
// answers false when another call changed the registration in between; that
// one is then judged in its turn.
func (s *Server) changeRegistration(ctx context.Context, tenantID, name string, write func(live *store.DynamicAgent) (bool, error)) error {
	for range 20 {
		live, err := builtin.JudgeRegistration(ctx, s.store, tenantID, name)
		if err != nil {
			return err
		}
		if done, err := write(live); err != nil || done {
			return err
		}
	}
	return fmt.Errorf("agent %q: %w", name, store.ErrDynamicAgentBusy)
}

// UnregisterAgent removes a dynamic agent. Refuses to operate on
// static (yaml-defined) agents — those need a yaml edit and restart — and, for
// a member, on a registration it did not make. Removing a name nobody
// registered is no error.
func (s *Server) UnregisterAgent(ctx context.Context, name string) error {
	if _, isStatic := s.cfg().Agents[name]; isStatic {
		return fmt.Errorf("agent %q is statically defined in yaml; cannot unregister", name)
	}
	if s.store == nil {
		return fmt.Errorf("unregister_agent requires persistence (no Store configured)")
	}
	// RFC N: delete scoped to the registering principal's tenant — mirrors
	// RegisterAgent's tenantFromCtx stamping so one tenant can't unregister
	// another tenant's same-named agent (exp7 C1).
	tenantID := tenantFromCtx(ctx)
	err := s.changeRegistration(ctx, tenantID, name, func(live *store.DynamicAgent) (bool, error) {
		if live == nil {
			return true, nil
		}
		return s.store.DynamicAgentDelete(ctx, tenantID, name, live.CreatedAt)
	})
	if errors.Is(err, builtin.ErrRegistrationHeld) {
		return fmt.Errorf("unregister agent %q: %w", name, err)
	}
	return err
}

// ListAgents merges static (cfg.Agents) and dynamic (store) agent
// descriptors. includeDynamic=false omits the dynamic set entirely. A tenant
// caller is shown its own tenant's registrations and the shared tier's, which
// its runs resolve too; an admin, or a server with no sign-in, all of them.
func (s *Server) ListAgents(ctx context.Context, includeDynamic bool) ([]connector.AgentDescriptor, error) {
	out := make([]connector.AgentDescriptor, 0, len(s.cfg().Agents)+8)
	for name, def := range s.cfg().Agents {
		out = append(out, connector.AgentDescriptor{
			Name:           name,
			Source:         "static",
			Tools:          append([]string(nil), def.Tools...),
			EffectiveTools: effectiveAgentTools(def),
			Tier:           def.Tier,
			Provider:       def.Provider,
			Model:          def.Model,
		})
	}
	if includeDynamic && s.store != nil {
		tenantID, all := s.principalTenantScope(ctx, "")
		dyn, err := s.store.DynamicAgentList(ctx, tenantID, all)
		if err != nil {
			return nil, err
		}
		for _, row := range dyn {
			var def config.AgentDef
			_ = json.Unmarshal(row.Definition, &def) // best-effort; we still surface name/description on parse failure
			desc := connector.AgentDescriptor{
				Name:           row.Name,
				Source:         "dynamic",
				Tools:          def.Tools,
				EffectiveTools: effectiveAgentTools(def),
				Tier:           def.Tier,
				Provider:       def.Provider,
				Model:          def.Model,
				Description:    row.Description,
			}
			c := row.CreatedAt
			desc.CreatedAt = &c
			if !row.ExpiresAt.IsZero() {
				e := row.ExpiresAt
				desc.ExpiresAt = &e
			}
			out = append(out, desc)
		}
	}
	return out, nil
}

// effectiveAgentTools is the tools list a run of def resolves to, for a
// listing: the Context default a runtime definition gets when it is read (a
// no-op on a loaded static one, which has it already) and the resolution-time
// defaults filterTools adds. def is a copy; neither add writes through.
func effectiveAgentTools(def config.AgentDef) []string {
	config.AddContextToolDefault(&def)
	return config.EffectiveTools(def.Tools)
}

// --- 3. Builtin tool wrappers ---

func (s *Server) Memory(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if q := memoryOpQuestion(input); q != nil {
		if res, refused := refusalResult(s.connectorAsk(ctx, *q)); refused {
			return res, nil
		}
	}
	return s.dispatchBuiltin(ctx, "Memory", input)
}

func (s *Server) Channel(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	qs, err := channelOpQuestions(input)
	if err != nil {
		return aclToolResult(aclFail(400, "unknown_op", err.Error())), nil
	}
	for _, q := range qs {
		if res, refused := refusalResult(s.connectorAsk(ctx, q)); refused {
			return res, nil
		}
	}
	return s.dispatchBuiltin(ctx, "Channel", input)
}

func (s *Server) AgentDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "AgentDef", input)
}

func (s *Server) SkillDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "SkillDef", input)
}

// TeamDef dispatches to the RFC AP TeamDef substrate tool (team-workflow
// graphs). NOT in the per-agent dispatcher (s.tools) — it's authored via the
// route + MCP meta-tool, not attached to agents — so it uses the dedicated
// teamDefTool slot like MCPServerDef/ScheduleDef. See SetTeamDefTool for wiring.
func (s *Server) TeamDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.teamDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("TeamDef: not configured (no tool wired via SetTeamDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.teamDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// HookDef dispatches to the reusable-hook-definition substrate tool. NOT in
// the per-agent dispatcher (s.tools): no agent may author a hook, so it has a
// dedicated slot like TeamDef. See SetHookDefTool for wiring.
func (s *Server) HookDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.hookDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("HookDef: not configured (no tool wired via SetHookDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.hookDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// VolumeDef dispatches to the RFC AH Phase 2a dynamic-volume substrate
// tool. Unlike MCPServerDef (operator-admin-only) the VolumeDef tool IS in
// the per-agent dispatcher (s.tools) with a default-deny volume_def_scopes
// gate, so it routes through dispatchBuiltin like AgentDef/SkillDef — this
// connector method is what the POST /v1/_volumedef admin endpoint calls.
// (No gRPC/MCP-meta parity in Phase 2a — the tool is already reachable
// in-loop + over the MCP server; a gRPC RPC is a follow-up.)
func (s *Server) VolumeDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "VolumeDef", input)
}

// EgressRouteDef dispatches to the RFC GW P4 tenant egress-route tool. NOT in
// the per-agent dispatcher (s.tools): no agent may write a route, so it has a
// dedicated slot like HookDef. See SetEgressRouteDefTool for wiring.
func (s *Server) EgressRouteDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.egressRouteDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("EgressRouteDef: not configured (no tool wired via SetEgressRouteDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.egressRouteDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// DesignSystemDef dispatches to the RFC HM Amendment 4 §A4.9 stored-design
// tool. In the per-agent dispatcher (s.tools) like VolumeDef: an agent with
// design_def_scopes writes designs in-run; this is what POST
// /v1/_designsystemdef, the gRPC RPC and the MCP meta-tool reach.
func (s *Server) DesignSystemDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "DesignSystemDef", input)
}

// FontDef dispatches to the RFC HM Amendment 5 §A5.1 tenant font tool. NOT in
// the per-agent dispatcher (s.tools): no agent may upload a font (D25), so it
// has a dedicated slot like EgressRouteDef. See SetFontDefTool for wiring.
func (s *Server) FontDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.fontDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("FontDef: not configured (no tool wired via SetFontDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.fontDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// OutboundWebhookDef dispatches to the RFC HX P1 outbound webhook definition
// tool. NOT in the per-agent dispatcher (s.tools): a definition says where a
// stored credential is sent, so it has a dedicated slot like EgressRouteDef.
func (s *Server) OutboundWebhookDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.outboundWebhookDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("OutboundWebhookDef: not configured (no tool wired via SetOutboundWebhookDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.outboundWebhookDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// CredentialDef dispatches to the RFC AR secure credential store tool. In the
// per-agent dispatcher (s.tools), so it routes through dispatchBuiltin; what the
// MCP `credentialdef` meta-tool + in-band calls reach. Tenant/user identity comes
// from the operator-trust ctx the transport stamped, never the wire.
func (s *Server) CredentialDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "CredentialDef", input)
}

func (s *Server) Evaluation(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "Evaluation", input)
}

func (s *Server) Context(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "Context", input)
}

// Path dispatches to the RFC AL Path VFS tool. Like VolumeDef it IS in the
// per-agent dispatcher (s.tools), so it routes through dispatchBuiltin; this
// connector method is what POST /v1/_path, the gRPC Path RPC, and the MCP
// `path` meta-tool call. Scope/tenant come from the operator-trust ctx the
// caller's transport stamped (substrateAdminCtx / substrateGRPCCtx /
// operatorCtx), never from the wire.
func (s *Server) Path(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "Path", input)
}

// Document dispatches to the RFC AK Document tool. Same posture as Path —
// in-dispatcher tool reached via dispatchBuiltin; what POST /v1/_document,
// the gRPC Document RPC, and the MCP `document` meta-tool call.
func (s *Server) Document(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "Document", input)
}

// History dispatches to the RFC BE History tool. Same posture as Document —
// in-dispatcher tool reached via dispatchBuiltin; what POST /v1/_history and
// the MCP `history` meta-tool call. Scope/tenant/user come from the
// operator-trust ctx the caller's transport stamped (substrateAdminUserCtx /
// mcpPrincipalCtx), never from the wire; the ctx history policy admin-gates the
// cross-tenant `global` scope.
func (s *Server) History(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "History", input)
}

// Identity dispatches to the Identity tool, the read-only tenant directory.
// What the MCP meta-tool `identity` calls, on the ctx mcpPrincipalCtx stamps:
// the tenant from the principal, and the principal's compiled set as the
// grants the tool's locks ask.
func (s *Server) Identity(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	return s.dispatchBuiltin(ctx, "Identity", input)
}

// Calc evaluates one expression with the Calc tool, outside any run. The tool
// is pure, so nothing about the caller reaches it; the caller's principal
// only pays: one unit of the token's run rate per call, as Crypto takes, so
// a client in a loop is bounded the same way on every run-less tool.
//
// Every transport (MCP, HTTP, gRPC) comes through here, so the one rule that
// differs from a run is held here too: data by reference (`from`, `to`) is
// refused, as there is no agent whose stores it would read or write.
func (s *Server) Calc(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if res, refused := calcRefuseDataByReference(input); refused {
		return res, nil
	}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		if err := s.AdmitRunRate(ctx, p); err != nil {
			return connector.ToolResult{}, err
		}
	}
	return s.dispatchBuiltin(ctx, "Calc", input)
}

// calcRefuseDataByReference refuses a Calc input naming `from` or `to`, in the
// tool's own refusal shape (code bad_request, a validation error). Keys match
// whatever their case, because encoding/json binds the tool's struct fields
// that way: an exact-key check would let {"FROM": ...} reach the tool. Input
// that is not a JSON object passes through: the tool reports it in its own
// words.
func calcRefuseDataByReference(input json.RawMessage) (connector.ToolResult, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(input, &fields) != nil {
		return connector.ToolResult{}, false
	}
	byReference := false
	for k := range fields {
		if strings.EqualFold(k, "from") || strings.EqualFold(k, "to") {
			byReference = true
			break
		}
	}
	if !byReference {
		return connector.ToolResult{}, false
	}
	const hint = "pass the data inline in `vars`, or call Calc from inside a run, where `from` and `to` reach the agent's stores"
	body, _ := json.Marshal(map[string]any{"error": "bad_request", "detail": "data by reference needs a run: `from` and `to` are refused outside one", "hint": hint})
	return connector.ToolResult{Text: string(body), IsError: true,
		ErrorInfo: &tools.ErrorInfo{Category: tools.CategoryValidation, Description: hint}}, true
}

// MCPServerDef dispatches to the v0.9.x dynamic MCP-server-registration
// substrate tool. The tool is NOT in the per-agent dispatcher (operator-
// admin-only) — dispatchBuiltinDirect looks it up via the dedicated
// registered-but-not-attached slot. See SetMCPServerDefTool for wiring.
func (s *Server) MCPServerDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.mcpServerDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("MCPServerDef: not configured (no tool wired via SetMCPServerDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.mcpServerDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// ScheduleDef dispatches to the v1.x dynamic scheduled-runs substrate
// tool. Same operator-admin-only posture as MCPServerDef. See
// SetScheduleDefTool for wiring.
func (s *Server) ScheduleDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.scheduleDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("ScheduleDef: not configured (no tool wired via SetScheduleDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.scheduleDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// A2AServerCardDef dispatches to the v1.x RFC G A2A-server-card substrate
// tool. Same operator-admin-only posture as ScheduleDef. See
// SetA2AServerCardDefTool for wiring.
func (s *Server) A2AServerCardDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.a2aServerCardDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("A2AServerCardDef: not configured (no tool wired via SetA2AServerCardDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.a2aServerCardDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// A2AAgentDef dispatches to the v1.x RFC G A2A-agent substrate tool. Same
// operator-admin-only posture as ScheduleDef. See SetA2AAgentDefTool for
// wiring.
func (s *Server) A2AAgentDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.a2aAgentDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("A2AAgentDef: not configured (no tool wired via SetA2AAgentDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.a2aAgentDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// WebhookDef dispatches to the v1.x RFC H inbound-webhook substrate tool.
// Same operator-admin-only posture as A2AAgentDef. See SetWebhookDefTool
// for wiring.
func (s *Server) WebhookDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.webhookDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("WebhookDef: not configured (no tool wired via SetWebhookDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.webhookDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// MemoryBackendDef dispatches to the RFC I MR-3a memory-backend
// substrate tool. Same operator-admin-only posture as WebhookDef. See
// SetMemoryBackendDefTool for wiring.
func (s *Server) MemoryBackendDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.memoryBackendDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("MemoryBackendDef: not configured (no tool wired via SetMemoryBackendDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.memoryBackendDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// DocumentSourceDef dispatches to the RFC CE remote-document-source
// substrate tool. Same operator-admin-only posture as MemoryBackendDef. See
// SetDocumentSourceDefTool for wiring.
func (s *Server) DocumentSourceDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.documentSourceDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("DocumentSourceDef: not configured (no tool wired via SetDocumentSourceDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.documentSourceDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// OperatorTokenDef dispatches to the RFC L OperatorTokenDef substrate
// tool. Operator-admin-only. See SetOperatorTokenDefTool for wiring.
func (s *Server) OperatorTokenDef(ctx context.Context, input json.RawMessage) (connector.ToolResult, error) {
	if s.operatorTokenDefTool == nil {
		return connector.ToolResult{}, fmt.Errorf("OperatorTokenDef: not configured (no tool wired via SetOperatorTokenDefTool)")
	}
	res, err := s.execBuiltin(ctx, s.operatorTokenDefTool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	// RFC L Decision 11: a successful mutation flushes the auth cache
	// (locally + cross-replica) so a created/rotated token authenticates
	// and a retired one stops within one backplane round-trip. Reads
	// (get/list) don't invalidate.
	if !res.IsError && isMutatingTokenOp(input) {
		s.invalidateTokenCache(ctx)
	}
	// A successful CREATE establishes the tenant, so its root document is provisioned
	// here. Read off the RESPONSE: the tenant is optional on the wire. Best-effort and
	// after the fact: minting the token is the operation that must succeed.
	if !res.IsError && isTokenCreateOp(input) {
		if tenant, ok := createdTokenTenant(res.Text); ok {
			s.ProvisionTenantDoc(ctx, tenant)
		}
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// isTokenCreateOp is narrower than isMutatingTokenOp: rotate and retire act on a
// principal that already exists, so only create establishes one.
func isTokenCreateOp(input json.RawMessage) bool {
	var p struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(input, &p); err != nil {
		return false // unknown shape → provision nothing (unlike cache invalidation,
		// there is no safe-by-default action here, and the lazy path still covers it)
	}
	return p.Op == "create"
}

// createdTokenTenant reads the tenant a create response established.
func createdTokenTenant(body string) (tenant string, ok bool) {
	var r struct {
		TenantID      string   `json:"tenant_id"`
		AllowedScopes []string `json:"allowed_scopes"`
	}
	if err := json.Unmarshal([]byte(body), &r); err != nil {
		return "", false
	}
	// A single-purpose machine credential (a scrape, SCIM or user-management
	// token) establishes no principal of the tenant.
	if r.TenantID == "" || auth.HoldsSinglePurposeScope(r.AllowedScopes) {
		return "", false
	}
	return r.TenantID, true
}

// isMutatingTokenOp reports whether an OperatorTokenDef input is a
// create/rotate/retire (vs a read get/list) — used to decide whether to
// flush the auth cache.
func isMutatingTokenOp(input json.RawMessage) bool {
	var p struct {
		Op string `json:"op"`
	}
	if err := json.Unmarshal(input, &p); err != nil {
		return true // unknown shape → invalidate defensively
	}
	switch p.Op {
	case "create", "rotate", "retire":
		return true
	default:
		return false
	}
}

// dispatchBuiltin is the shared lookup-and-execute path for the five
// builtin wrappers. tools.Result {Text, IsError} maps directly onto
// connector.ToolResult; the transport adapter (MCP) then wraps both
// fields into its wire shape (content[].text + isError).
//
// Go-error return path is reserved for "tool not registered" /
// "internal failure" — distinct from IsError which is a normal tool
// outcome the model is allowed to see and self-correct from.
// execBuiltin runs one builtin tool for a caller outside a run — MCP, HTTP,
// gRPC — through a dispatcher, so it gets exactly what a call inside a run
// gets: the argument checks, the classification of a failure, and the correct
// call format on a failure whose shape may be the cause. It used to call the
// tool directly, so none of that reached these surfaces.
//
// A Go error the tool returns is still returned as the error: each transport
// maps it onto its own status (an HTTP code, a gRPC status), as it always has.
// The dispatcher is built per call, so the per-run repeat guards have no
// history to act on here — a one-off call is not a loop.
func (s *Server) execBuiltin(ctx context.Context, tool tools.Tool, input json.RawMessage) (tools.Result, error) {
	ts := []tools.Tool{tool}
	if h := s.helpTool(); h != nil && h.Name() != tool.Name() {
		ts = append(ts, h)
	}
	d := tools.NewDispatcher(ts)
	d.SetErrorClassifier(errclassify.CategoryOf)
	d.SetPanicCounter(s.toolPanics)
	return d.Call(tools.WithACLRecorder(ctx, s.recordToolACLEvent), tool.Name(), input)
}

// helpTool is the server's help-serving tool (Context), or nil. It is what
// lets a dispatcher check a builtin's arguments against its articles and point
// a failed call at its correct format.
func (s *Server) helpTool() tools.Tool {
	for _, t := range s.tools {
		if _, ok := t.(tools.HelpIndex); ok {
			return t
		}
	}
	return nil
}

func (s *Server) dispatchBuiltin(ctx context.Context, name string, input json.RawMessage) (connector.ToolResult, error) {
	var tool tools.Tool
	for _, t := range s.tools {
		if t.Name() == name {
			tool = t
			break
		}
	}
	if tool == nil {
		return connector.ToolResult{}, fmt.Errorf("builtin tool %q not registered (operator disabled it via tools or yaml)", name)
	}
	res, err := s.execBuiltin(ctx, tool, input)
	if err != nil {
		return connector.ToolResult{}, err
	}
	return connector.ToolResult{Text: res.Text, IsError: res.IsError, Count: res.Count, ErrorInfo: res.Error}, nil
}

// --- 4. Pause/Resume/Snapshot (real in v0.8.18; wire shapes locked v0.8.15) ---
//
// Each method delegates to the pause Manager + snapshot package + Store,
// translating typed errors from those packages into the Connector's
// typed errors (connector.Err*) so MCP / gRPC / Python transports can
// errors.Is() against a single canonical set.

// PauseRuntime delegates to pause.Manager.Pause. Returns
// connector.ErrPauseNotConfigured when the manager hasn't been wired
// (e.g. no Store backend), ErrAlreadyPausing when the runtime is
// already past Running.
func (s *Server) PauseRuntime(ctx context.Context, timeoutMS int) (connector.PauseResult, error) {
	if s.pauseMgr == nil {
		return connector.PauseResult{}, connector.ErrPauseNotConfigured
	}
	timeout := time.Duration(timeoutMS) * time.Millisecond
	res, err := s.pauseMgr.Pause(ctx, timeout)
	if err != nil {
		if errors.Is(err, pause.ErrAlreadyPausing) {
			return connector.PauseResult{Status: res.State}, connector.ErrAlreadyPausing
		}
		return connector.PauseResult{}, err
	}
	return connector.PauseResult{
		Status:              res.State,
		DurationMS:          res.DurationMs,
		ForceCancelledCount: res.ForceCancelledCount,
		PausedRunsCount:     res.PausedRunsCount,
		UnpausableRunsCount: res.UnpausableRunsCount,
		Warnings:            res.Warnings,
	}, nil
}

// ResumeRuntime delegates to pause.Manager.Resume.
func (s *Server) ResumeRuntime(ctx context.Context) (connector.ResumeResult, error) {
	if s.pauseMgr == nil {
		return connector.ResumeResult{}, connector.ErrPauseNotConfigured
	}
	res, err := s.resumeRuntime(ctx)
	if err != nil {
		if errors.Is(err, pause.ErrNotPaused) {
			return connector.ResumeResult{Status: res.State}, connector.ErrNotPaused
		}
		return connector.ResumeResult{}, err
	}
	return connector.ResumeResult{
		Status:          res.State,
		ResumedRunCount: res.ResumedRunsCount,
		Warnings:        res.Warnings,
	}, nil
}

// GetRuntimeState delegates to pause.Manager.Snapshot. Augmented with
// SnapshotsCount via a cheap COUNT against the snapshots table.
func (s *Server) GetRuntimeState(ctx context.Context) (connector.RuntimeState, error) {
	if s.pauseMgr == nil {
		return connector.RuntimeState{}, connector.ErrPauseNotConfigured
	}
	snap, err := s.pauseMgr.Snapshot(ctx)
	if err != nil {
		return connector.RuntimeState{}, err
	}
	out := connector.RuntimeState{
		Status:         snap.State,
		PausedRunCount: snap.PausedRunsCount,
	}
	// Best-effort: include the snapshots count so dashboards can
	// render it without a second round-trip. Failure here is
	// non-fatal; the state itself is still authoritative. Cap the
	// query at the same default as ListSnapshots so we don't full-
	// table-scan a large snapshots table just to surface a count;
	// dashboards consuming this value treat the cap as a saturation
	// signal ("≥ 200 snapshots"). True precise counts defer to a
	// future SnapshotCount Store method.
	if s.store != nil {
		if rows, lerr := s.store.SnapshotList(ctx, "", 200); lerr == nil {
			out.SnapshotsCount = len(rows)
		}
	}
	return out, nil
}

// CreateSnapshot delegates to snapshot.Capture + Store.SnapshotCreate.
// MaxBytes / IncludeHistory / SinceTS / Description flow through.
func (s *Server) CreateSnapshot(ctx context.Context, req connector.CreateSnapshotRequest) (connector.SnapshotDescriptor, error) {
	if s.store == nil {
		return connector.SnapshotDescriptor{}, fmt.Errorf("create_snapshot: store not configured")
	}
	opts := snapshot.CaptureOptions{
		Label:          req.Description,
		MaxBytes:       req.MaxBytes,
		IncludeHistory: req.IncludeHistory,
		Channels:       channelConfigForSnapshot(s.cfg()),
	}
	if cfg := s.cfg(); cfg != nil {
		opts.SurfaceMediaMaxBytes = int64(cfg.Workspace.Resolved().Surface.Media.MaxSnapshotMB) << 20 // RFC IR §4.11
	}
	if req.SinceTS != nil {
		opts.IncludeHistorySince = *req.SinceTS
	}
	if s.sqlMem != nil {
		opts.SqlMem = s.sqlMem                                                 // RFC AA Phase 3e
		opts.SqlMemMaxScopeBytes = s.cfg().Storage.SqlMemSnapshotMaxScopeBytes // 3f.2 per-scope cap
	}
	if !s.snapshotCreating.TryLock() {
		return connector.SnapshotDescriptor{}, connector.ErrSnapshotInProgress
	}
	defer s.snapshotCreating.Unlock()
	captured, err := snapshot.CaptureReport(ctx, s.store, opts)
	if err != nil {
		var tooLarge *snapshot.ErrSnapshotTooLarge
		if errors.As(err, &tooLarge) {
			return connector.SnapshotDescriptor{}, fmt.Errorf("%w: %s", connector.ErrSnapshotTooLarge, tooLarge.Error())
		}
		return connector.SnapshotDescriptor{}, fmt.Errorf("create_snapshot: %w", err)
	}
	intent, aerr := s.recordIntent(ctx, audit.Event{Action: "snapshot_created", TargetName: captured.Row.ID})
	if aerr != nil {
		return connector.SnapshotDescriptor{}, fmt.Errorf("create_snapshot: %w", aerr)
	}
	if err := s.snapshotStore(ctx, intent, *captured.Row); err != nil {
		return connector.SnapshotDescriptor{}, fmt.Errorf("create_snapshot persist: %w", err)
	}
	desc := snapshotRowToDescriptor(*captured.Row, req.IncludeHistory, req.SinceTS)
	desc.Warnings = captured.Warnings // the create response only; a listing cannot recompute them
	return desc, nil
}

// ListSnapshots delegates to Store.SnapshotList. Returns up to 200
// most-recent rows; transports that need more issue follow-ups (a
// pagination cursor in a future revision).
func (s *Server) ListSnapshots(ctx context.Context) ([]connector.SnapshotDescriptor, error) {
	if s.store == nil {
		return nil, fmt.Errorf("list_snapshots: store not configured")
	}
	rows, err := s.store.SnapshotList(ctx, "", 200)
	if err != nil {
		return nil, fmt.Errorf("list_snapshots: %w", err)
	}
	out := make([]connector.SnapshotDescriptor, 0, len(rows))
	for _, r := range rows {
		out = append(out, connector.SnapshotDescriptor{
			SnapshotID:    r.ID,
			CreatedAt:     r.CreatedAt,
			SizeBytes:     r.ByteSize,
			Description:   r.Label,
			FormatVersion: fmt.Sprintf("%d", r.SchemaVersion),
		})
	}
	return out, nil
}

// GetSnapshot delegates to Store.SnapshotGet and returns the full
// envelope JSON. ErrSnapshotNotFound when no row matches.
func (s *Server) GetSnapshot(ctx context.Context, snapshotID string) (connector.SnapshotEnvelope, error) {
	if s.store == nil {
		return connector.SnapshotEnvelope{}, fmt.Errorf("get_snapshot: store not configured")
	}
	row, err := s.storedSnapshot(ctx, snapshotID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return connector.SnapshotEnvelope{}, fmt.Errorf("%w: %s", connector.ErrSnapshotNotFound, snapshotID)
		}
		return connector.SnapshotEnvelope{}, fmt.Errorf("get_snapshot: %w", err)
	}
	if _, aerr := s.recordIntent(ctx, audit.Event{Action: "snapshot_read", TargetName: row.ID}); aerr != nil {
		return connector.SnapshotEnvelope{}, fmt.Errorf("get_snapshot: %w", aerr)
	}
	return connector.SnapshotEnvelope{
		SnapshotID:    row.ID,
		CreatedAt:     row.CreatedAt,
		Description:   row.Label,
		FormatVersion: fmt.Sprintf("%d", row.SchemaVersion),
		SizeBytes:     row.ByteSize,
		JSONContent:   row.JSONContent,
	}, nil
}

// ExportSnapshot returns the canonical envelope bytes for an id.
// In v0.8.18+, transports use RawJSON directly (HTTP writes it to
// the response body with a Content-Disposition; gRPC could stream
// future). FilePath / Checksum are left empty unless a transport
// chooses to materialise to disk first.
func (s *Server) ExportSnapshot(ctx context.Context, snapshotID string) (connector.ExportSnapshotResult, error) {
	if s.store == nil {
		return connector.ExportSnapshotResult{}, fmt.Errorf("export_snapshot: store not configured")
	}
	row, err := s.storedSnapshot(ctx, snapshotID)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return connector.ExportSnapshotResult{}, fmt.Errorf("%w: %s", connector.ErrSnapshotNotFound, snapshotID)
		}
		return connector.ExportSnapshotResult{}, fmt.Errorf("export_snapshot: %w", err)
	}
	if _, aerr := s.recordIntent(ctx, audit.Event{Action: "snapshot_exported", TargetName: row.ID}); aerr != nil {
		return connector.ExportSnapshotResult{}, fmt.Errorf("export_snapshot: %w", aerr)
	}
	return connector.ExportSnapshotResult{
		SnapshotID: row.ID,
		SizeBytes:  row.ByteSize,
		RawJSON:    json.RawMessage(row.JSONContent),
	}, nil
}

// RestoreSnapshot delegates to snapshot.Restore. The envelope bytes
// can come from one of three sources (mutually exclusive per request):
// RawJSON (inline), SnapshotID (fetch from this store), or FilePath
// (read from disk — operator must have placed the file at a path
// readable by the loomcycle process).
//
// When the request hits SnapshotID lookup, the store error path
// returns ErrSnapshotNotFound. Restore wraps version-skew errors as
// ErrSnapshotVersionTooNew / ErrSnapshotVersionUnknown.
//
// The resolver matrix is refreshed via ForceProbe before this
// returns, so operators can call ResumeRuntime immediately after
// without waiting for the periodic probe.
func (s *Server) RestoreSnapshot(ctx context.Context, req connector.RestoreSnapshotRequest) (connector.RestoreSnapshotResult, error) {
	if s.store == nil {
		return connector.RestoreSnapshotResult{}, fmt.Errorf("restore_snapshot: store not configured")
	}
	var rawBytes []byte
	// When the snapshot was captured, as this host recorded it: only a
	// restore by id has one (an inline envelope states its own time).
	var capturedAt time.Time
	switch {
	case len(req.RawJSON) > 0:
		rawBytes = req.RawJSON
	case req.SnapshotID != "":
		row, err := s.storedSnapshot(ctx, req.SnapshotID)
		if err != nil {
			var nf *store.ErrNotFound
			if errors.As(err, &nf) {
				return connector.RestoreSnapshotResult{}, fmt.Errorf("%w: %s", connector.ErrSnapshotNotFound, req.SnapshotID)
			}
			return connector.RestoreSnapshotResult{}, fmt.Errorf("restore_snapshot lookup: %w", err)
		}
		rawBytes = row.JSONContent
		capturedAt = row.CreatedAt
	case req.FilePath != "":
		// File-on-disk restore is intentionally not supported via
		// the Connector — it would require the loomcycle process
		// to have filesystem access to the operator's chosen path
		// and a trust model around what's permitted there. Use
		// inline RawJSON instead (CLI reads the file client-side).
		return connector.RestoreSnapshotResult{}, fmt.Errorf("restore_snapshot: FilePath restore not supported via connector — supply RawJSON inline")
	default:
		return connector.RestoreSnapshotResult{}, fmt.Errorf("restore_snapshot: one of snapshot_id, raw_json, or file_path is required")
	}

	// A restore can create users, groups, bindings and lists wholesale: a
	// grant, recorded ahead and refused when the record cannot be written.
	intent, aerr := s.recordIntent(ctx, audit.Event{Action: "snapshot_restored", TargetName: req.SnapshotID})
	if aerr != nil {
		return connector.RestoreSnapshotResult{}, fmt.Errorf("restore_snapshot: %w", aerr)
	}
	ctx = context.WithoutCancel(ctx) // see handleRestoreSnapshot
	opts := s.snapshotRestoreOptions(ctx, req.IncludeHistory)
	opts.CapturedAt = capturedAt
	result, err := snapshot.Restore(ctx, s.store, rawBytes, opts)
	if err != nil {
		s.recordStopped(ctx, intent, result.Counts())
		err = s.restoreFailed(ctx, &result, err)
		var tooNew *migrations.ErrSnapshotVersionTooNew
		var unknown *migrations.ErrUnknownSectionVersion
		switch {
		case errors.As(err, &tooNew):
			return connector.RestoreSnapshotResult{}, fmt.Errorf("%w: %s", connector.ErrSnapshotVersionTooNew, err.Error())
		case errors.As(err, &unknown):
			return connector.RestoreSnapshotResult{}, fmt.Errorf("%w: %s", connector.ErrSnapshotVersionUnknown, err.Error())
		}
		return connector.RestoreSnapshotResult{}, fmt.Errorf("restore_snapshot: %w", err)
	}
	// Refresh the caches, then resume the restored paused runs — the same step
	// the HTTP restore takes, so a restore over gRPC or MCP continues them too.
	s.finishRestore(ctx, &result)

	return connector.RestoreSnapshotResult{
		Restored:                   result.Counts(),
		AgentDefsRestored:          result.AgentDefsRestored,
		AgentDefActiveRestored:     result.AgentDefActiveRestored,
		MemoryRestored:             result.MemoryRestored,
		ChannelMessagesRestored:    result.ChannelMessagesRestored,
		ChannelCursorsRestored:     result.ChannelCursorsRestored,
		EvaluationsRestored:        result.EvaluationsRestored,
		PausedRunsRestored:         result.PausedRunsRestored,
		PausedRunsResumed:          result.PausedRunsResumed,
		SynthesizedSessions:        result.SynthesizedSessions,
		TranscriptEventsRestored:   result.TranscriptEventsRestored,
		InteractionHistoryRestored: result.InteractionHistoryRestored,
		Warnings:                   result.Warnings,
		SqlMemSkipped:              sqlMemSkippedForConnector(result.SqlMemSkipped),
		CodeDefsUnvouched:          result.CodeDefsUnvouched,
	}, nil
}

func sqlMemSkippedForConnector(in []snapshot.SqlMemSkippedRestore) []connector.SqlMemSkippedRestore {
	var out []connector.SqlMemSkippedRestore
	for _, s := range in {
		c := connector.SqlMemSkippedRestore{Tenant: s.Tenant, Scope: s.Scope, ScopeID: s.ScopeID, Reason: s.Reason, Tables: []connector.SqlMemSkippedTable{}}
		for _, t := range s.Tables {
			c.Tables = append(c.Tables, connector.SqlMemSkippedTable(t))
		}
		out = append(out, c)
	}
	return out
}

// DeleteSnapshot delegates to Store.SnapshotDelete. Idempotent —
// returns nil whether or not a row was present (mirrors the HTTP
// DELETE /v1/_snapshots/{id} = 204 contract).
func (s *Server) DeleteSnapshot(ctx context.Context, snapshotID string) error {
	if s.store == nil {
		return fmt.Errorf("delete_snapshot: store not configured")
	}
	intent, aerr := s.recordIntent(ctx, audit.Event{Action: "snapshot_deleted", TargetName: snapshotID})
	if aerr != nil {
		return fmt.Errorf("delete_snapshot: %w", aerr)
	}
	if err := s.snapshotDelete(ctx, intent, snapshotID); err != nil {
		return fmt.Errorf("delete_snapshot: %w", err)
	}
	return nil
}

// snapshotRowToDescriptor maps a stored row into the wire-facing
// SnapshotDescriptor. includesHistory + sinceTS are supplied by the
// caller (CreateSnapshot remembers them from the request; ListSnapshots
// can't reconstruct them from the row, so leaves them zero).
func snapshotRowToDescriptor(row store.SnapshotRow, includesHistory bool, sinceTS *time.Time) connector.SnapshotDescriptor {
	return connector.SnapshotDescriptor{
		SnapshotID:      row.ID,
		CreatedAt:       row.CreatedAt,
		SizeBytes:       row.ByteSize,
		IncludesHistory: includesHistory,
		SinceTS:         sinceTS,
		Description:     row.Label,
		FormatVersion:   fmt.Sprintf("%d", row.SchemaVersion),
	}
}

// --- Interruption (v0.8.16) ---

// InterruptionResolve implements connector.Connector. It mirrors the
// HTTP resolve endpoint's logic without round-tripping through HTTP:
// validate row + answer, transition status, fire bus.Notify,
// publish to _system/interrupts/resolved.
//
// Used by the LoomCycle MCP server's `interruption_resolve` meta-tool
// so external orchestrators (Claude Code, custom dashboards) can act
// as the answerer without speaking HTTP to loomcycle.
func (s *Server) InterruptionResolve(ctx context.Context, req connector.InterruptionResolveRequest) (connector.InterruptionResolveResult, error) {
	if s.store == nil {
		return connector.InterruptionResolveResult{}, fmt.Errorf("interruption_resolve: store not configured")
	}
	kind := req.Kind
	if kind == "" {
		kind = store.InterruptKindQuestion
	}
	if kind != store.InterruptKindQuestion {
		return connector.InterruptionResolveResult{}, fmt.Errorf("interruption_resolve: unsupported kind %q (v0.8.16 supports: question)", kind)
	}
	resolvedBy := req.ResolvedBy
	if resolvedBy == "" {
		resolvedBy = store.InterruptResolvedByMCP
	}

	row, err := s.store.InterruptGet(ctx, req.InterruptID)
	if err != nil {
		return connector.InterruptionResolveResult{}, err
	}
	if row.RunID != req.RunID {
		return connector.InterruptionResolveResult{}, fmt.Errorf("interruption_resolve: interrupt %q does not belong to run %q", req.InterruptID, req.RunID)
	}
	// Tenant ownership gate (RFC L/N): the run this interrupt belongs to must be
	// in the caller's tenant, else resolving it steers ANOTHER tenant's paused
	// run. Backs the MCP interruption_resolve tool (principal-bearing ctx). The
	// row.RunID==req.RunID check above only blocks retargeting within a tenant.
	// A member answers only its own runs' questions (callerOwnsRun),
	// with the opaque not-found a missing run gets.
	if owns, err := s.callerOwnsRun(ctx, row.RunID); err != nil {
		return connector.InterruptionResolveResult{}, err
	} else if !owns {
		return connector.InterruptionResolveResult{}, &store.ErrNotFound{Kind: "run", ID: row.RunID}
	}
	if row.Status != store.InterruptStatusPending {
		return connector.InterruptionResolveResult{}, fmt.Errorf("interruption_resolve: already %s", row.Status)
	}
	if !row.ExpiresAt.IsZero() && row.ExpiresAt.Before(time.Now()) {
		return connector.InterruptionResolveResult{}, fmt.Errorf("interruption_resolve: expired")
	}

	// The one answer check every resolve path shares (RFC HG §3.2).
	if req.Answer, err = connector.AnswerForInterrupt(row, req.Answer, req.InterruptAction); err != nil {
		return connector.InterruptionResolveResult{}, err
	}
	if err := connector.CheckInterruptAnswer(row, req.Answer); err != nil {
		return connector.InterruptionResolveResult{}, err
	}

	if err := s.store.InterruptResolve(ctx, req.InterruptID, req.Answer, resolvedBy, nil); err != nil {
		return connector.InterruptionResolveResult{}, err
	}
	if s.interruptionBus != nil {
		s.interruptionBus.Notify(channels.PersonAnswerKeyPrefix + req.InterruptID)
	}
	if s.systemPublisher != nil && row.UserID != "" {
		payload, _ := json.Marshal(map[string]any{
			"interrupt_id": req.InterruptID,
			"run_id":       req.RunID,
			"kind":         row.Kind,
			"status":       store.InterruptStatusResolved,
			"answer":       req.Answer,
			"resolved_by":  resolvedBy,
		})
		_, _ = s.systemPublisher.PublishNow(
			ctx,
			"_system/interrupts/resolved",
			tenantFromCtx(ctx), // RFC N: authoritative principal tenant
			store.MemoryScopeUser, row.UserID,
			payload, channels.SystemPublisherUserID, 0, 0,
		)
	}

	return connector.InterruptionResolveResult{
		InterruptID: req.InterruptID,
		Status:      store.InterruptStatusResolved,
		ResolvedAt:  time.Now().UTC().Format(time.RFC3339Nano),
	}, nil
}

// --- Helpers ---

// stripPrivilegedTools removes Write/Edit/Workspace from the requested
// tools when the operator hasn't opted into privileged-tool
// dynamic registration. Default-deny matches v0.8.7 / v0.8.8 pattern.
// Workspace runs commands on a worker's host engine, so it is a shell
// (RFC GW).
func stripPrivilegedTools(requested []string, allowPrivileged bool) []string {
	if allowPrivileged {
		return append([]string(nil), requested...)
	}
	out := make([]string, 0, len(requested))
	for _, t := range requested {
		switch t {
		case "Write", "Edit", "Workspace":
			continue
		default:
			out = append(out, t)
		}
	}
	return out
}

// dynamicAgentDefaultTTLSeconds is how long an MCP-registered agent lives
// when its request names no ttl_seconds. A day: long enough for a working
// session, short enough that a forgotten registration does not accumulate.
const dynamicAgentDefaultTTLSeconds = 86400

// computeExpiresAt resolves the effective TTL for a register_agent
// request. TTLSeconds < 0 means "no expiry" (return zero-value
// time.Time, which the store treats as 'epoch' = no expiry). 0 falls
// back to the default. Positive values are used directly.
func computeExpiresAt(now time.Time, ttlSeconds, defaultTTLSeconds int) time.Time {
	if ttlSeconds < 0 {
		return time.Time{}
	}
	if ttlSeconds == 0 {
		ttlSeconds = defaultTTLSeconds
	}
	if ttlSeconds <= 0 {
		// defaultTTLSeconds also unset or non-positive → no expiry.
		return time.Time{}
	}
	return now.Add(time.Duration(ttlSeconds) * time.Second)
}
