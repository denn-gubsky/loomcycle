package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// The live-run registry and the app call path (RFC IO §4.3, §4.4, §4.7; build
// plan P1 "Live-run registry", "The app call path"). A workspace program's call
// runs in the run's own dispatcher, on the replica that runs it: every run
// this server starts lends itself here while its loop runs (runLoop), and a
// binding ties one of the run's workspaces to it. The transport that brings a
// program's call here, and mints the binding when it gives the workspace its
// address, is RFC IO PR4; this file is the in-process half.

// The refusals the call path adds to appgrant's (RFC IO §4.3, §4.4, §4.7).
const (
	// AppRunNotLive: the run is not running here (ended, crashed, paused
	// for a snapshot, or on another replica).
	AppRunNotLive = "run_not_live"
	// AppBindingEnded: the binding is gone, or what it was made with changed
	// (the grant, the Workspace tool, the operator switch).
	AppBindingEnded = "binding_ended"
	// AppRateLimited: the binding's rate or concurrent calls are used up.
	AppRateLimited = "rate_limited"
	// AppTooLarge: the request is over the binding's size bound.
	AppTooLarge = "too_large"
)

// The per-binding bounds the grant does not set (RFC IO §4.7).
const (
	appMaxConcurrentCalls = 4
	appMaxRequestBytes    = 1 << 20 // and never above the run-ingest cap
)

// AppBindingKey names one binding: a workspace, the run that owns it
// (WorkspaceRow.OwnerRunID) and the binding's generation. A generation is
// never reused, so a key from an ended binding — a reopened durable
// workspace, a resumed run — never names a later one.
type AppBindingKey struct {
	WorkspaceID string
	RunID       string
	Gen         uint64
}

// appRuns is the registry: the live runs by run id, each with its bindings.
type appRuns struct {
	// enabled reads the operator switch workspace.app.enabled, per call, so
	// turning it off ends every binding at its next call.
	enabled func() bool
	// maxRequest is the request size bound.
	maxRequest func() int
	// defGrant reads the run's agent definition as it is now: its app grant
	// and whether it still holds Workspace. A change to either ends the
	// binding (§4.4). An error ends it too: what cannot be read is not held.
	defGrant func(l loop.LiveRun) (app *config.AgentWorkspaceApp, holdsWorkspace bool, err error)
	now      func() time.Time

	mu   sync.Mutex
	runs map[string]*appLiveRun
	gens atomic.Uint64
}

type appLiveRun struct {
	live loop.LiveRun

	mu       sync.Mutex
	bindings map[uint64]*appBinding
}

type appBinding struct {
	key AppBindingKey
	// grant is the run's app grant when the binding was made, and defGrant
	// its definition's; a call compares both with what holds now.
	grant, defGrant *config.AgentWorkspaceApp
	// workspace is the bound workspace's name as the run names it: a
	// program's workspace: references may name it and no other.
	workspace string
	inflight  chan struct{}
	calls     atomic.Uint64

	mu     sync.Mutex
	tokens float64
	last   time.Time
}

func newAppRuns(enabled func() bool, maxRequest func() int,
	defGrant func(loop.LiveRun) (*config.AgentWorkspaceApp, bool, error)) *appRuns {
	return &appRuns{enabled: enabled, maxRequest: maxRequest, defGrant: defGrant, now: time.Now, runs: map[string]*appLiveRun{}}
}

// register is RunOptions.OnLive: it files the run by its run id and returns
// what withdraws it. Withdrawing removes only this registration, so a run
// re-entered under the same id (a resume) is never withdrawn by the loop it
// replaced; the bindings go with it.
func (r *appRuns) register(l loop.LiveRun) func() {
	// The run's row id (WorkspaceRow.OwnerRunID), which bindings name; the
	// identity's AgentID is another id.
	runID := tools.RunID(l.Ctx)
	if runID == "" || l.Dispatcher == nil {
		return nil
	}
	e := &appLiveRun{live: l, bindings: map[uint64]*appBinding{}}
	r.mu.Lock()
	r.runs[runID] = e
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.runs[runID] == e {
			delete(r.runs, runID)
		}
		r.mu.Unlock()
	}
}

func (r *appRuns) live(runID string) (*appLiveRun, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.runs[runID]
	return e, ok
}

func appRefused(code, format string, a ...any) *appgrant.Error {
	return &appgrant.Error{Code: code, Detail: fmt.Sprintf(format, a...)}
}

// bind makes a binding of workspaceID, which the run names workspace, to the
// live run runID: the run must be running here with the switch on, hold
// Workspace and an app grant, and its definition must say the same. PR4
// calls it when it gives the workspace its address.
func (r *appRuns) bind(runID, workspaceID, workspace string) (AppBindingKey, error) {
	if !r.enabled() {
		return AppBindingKey{}, appRefused(AppBindingEnded, "workspace.app.enabled is off")
	}
	e, ok := r.live(runID)
	if !ok || e.live.Ctx.Err() != nil {
		return AppBindingKey{}, appRefused(AppRunNotLive, "run %s is not running here", runID)
	}
	grant, refusal := r.holdsNow(e, nil)
	if refusal != nil {
		return AppBindingKey{}, refusal
	}
	defGrant, holds, err := r.defGrant(e.live)
	if err != nil || !holds {
		return AppBindingKey{}, appRefused(AppBindingEnded, "the run's agent definition no longer grants Workspace")
	}
	k := AppBindingKey{WorkspaceID: workspaceID, RunID: runID, Gen: r.gens.Add(1)}
	b := &appBinding{key: k, grant: grant.Clone(), defGrant: defGrant.Clone(), workspace: workspace,
		inflight: make(chan struct{}, appMaxConcurrentCalls), tokens: float64(grant.Rate()), last: r.now()}
	e.mu.Lock()
	e.bindings[k.Gen] = b
	e.mu.Unlock()
	return k, nil
}

// holdsNow is the run's app grant as its policy holds it now (PolicyOf
// re-reads a live ACL): refused when the run no longer holds Workspace or an
// app grant, or, with a binding, when the grant is not the one it was made
// with.
func (r *appRuns) holdsNow(e *appLiveRun, b *appBinding) (*config.AgentWorkspaceApp, *appgrant.Error) {
	p := tools.PolicyOf(e.live.Ctx)
	switch {
	case !slices.Contains(p.Tools, "Workspace"):
		return nil, appRefused(AppBindingEnded, "the run no longer holds the Workspace tool")
	case p.Workspace.App == nil:
		return nil, appRefused(AppBindingEnded, "the run has no app grant")
	case b != nil && !sameAppGrant(p.Workspace.App, b.grant):
		return nil, appRefused(AppBindingEnded, "the run's app grant changed")
	}
	return p.Workspace.App, nil
}

// sameAppGrant reports whether two app grants grant the same: an empty list
// and an absent one are the same (Clone turns one into the other).
func sameAppGrant(a, b *config.AgentWorkspaceApp) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.Tools) != len(b.Tools) || !slices.Equal(a.Scopes, b.Scopes) || a.Rate() != b.Rate() {
		return false
	}
	for tool, names := range a.Tools {
		other, ok := b.Tools[tool]
		if !ok || !slices.Equal(names, other) {
			return false
		}
	}
	ab, bb := a.ModelBudget, b.ModelBudget
	return (ab == nil) == (bb == nil) && (ab == nil || *ab == *bb)
}

// end removes a binding: a call that found it changed ends it for good, so a
// grant changed and changed back does not bring the binding back.
func (e *appLiveRun) end(gen uint64) {
	e.mu.Lock()
	delete(e.bindings, gen)
	e.mu.Unlock()
}

// take spends one call of the binding's rate: a bucket of rate calls, filled
// at rate per second.
func (b *appBinding) take(now time.Time, rate int) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	// The package's own min (teamsubscriptions.go) takes ints.
	b.tokens = math.Min(float64(rate), b.tokens+now.Sub(b.last).Seconds()*float64(rate))
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// call runs one program call on the binding key names (RFC IO §4.3). Every
// refusal is a failed result with a named code; a call that ran is its
// tool's result. ctx is the transport's: when it ends, the call is
// cancelled, and when the run ends, the call is cancelled too.
func (r *appRuns) call(ctx context.Context, key AppBindingKey, tool string, input json.RawMessage) tools.Result {
	start := r.now()
	res, outcome := r.callChecked(ctx, key, tool, input)
	r.noteCall(key, tool, outcome, len(input), r.now().Sub(start))
	return res
}

func (r *appRuns) callChecked(ctx context.Context, key AppBindingKey, tool string, input json.RawMessage) (tools.Result, string) {
	refuse := func(e *appgrant.Error) (tools.Result, string) { return tools.AppRefusal(e), e.Code }
	if !r.enabled() {
		return refuse(appRefused(AppBindingEnded, "workspace.app.enabled is off"))
	}
	e, ok := r.live(key.RunID)
	if !ok || e.live.Ctx.Err() != nil {
		return refuse(appRefused(AppRunNotLive, "run %s is not running here", key.RunID))
	}
	// A run parked for a runtime pause is held still for a snapshot.
	if g := tools.PauseGateFromContext(e.live.Ctx); g != nil && g.PauseRequested() {
		return refuse(appRefused(AppRunNotLive, "the runtime is paused"))
	}
	e.mu.Lock()
	b := e.bindings[key.Gen]
	e.mu.Unlock()
	if b == nil || b.key != key {
		return refuse(appRefused(AppBindingEnded, "no such binding of run %s", key.RunID))
	}
	if n := r.maxRequest(); len(input) > n {
		return refuse(appRefused(AppTooLarge, "the request is %d bytes, over the %d a call may carry", len(input), n))
	}
	grant, refusal := r.holdsNow(e, b)
	if refusal == nil {
		app, holds, err := r.defGrant(e.live)
		switch {
		case err != nil:
			refusal = appRefused(AppBindingEnded, "the run's agent definition could not be read")
		case !holds:
			refusal = appRefused(AppBindingEnded, "the run's agent definition no longer grants Workspace")
		case !sameAppGrant(app, b.defGrant):
			refusal = appRefused(AppBindingEnded, "the run's agent definition changed its app grant")
		}
	}
	if refusal != nil {
		e.end(key.Gen)
		return refuse(refusal)
	}
	if !b.take(r.now(), grant.Rate()) {
		return refuse(appRefused(AppRateLimited, "over the binding's %d calls per second", grant.Rate()))
	}
	select {
	case b.inflight <- struct{}{}:
		defer func() { <-b.inflight }()
	default:
		return refuse(appRefused(AppRateLimited, "the binding already has %d calls running", appMaxConcurrentCalls))
	}
	g := tools.AppGrantOf(grant)
	g.Workspace, g.WorkspaceID = b.workspace, key.WorkspaceID
	// §6 and the grant before the run's hooks see the call; ExecuteApp asks
	// again on the input the hooks leave.
	if d := appgrant.Check(g, tool, input); d.Refusal != nil {
		return refuse(d.Refusal)
	}
	callCtx, cancel := context.WithCancel(e.live.Ctx)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	id := fmt.Sprintf("app:%d:%d", key.Gen, b.calls.Add(1))
	res := e.live.Call(callCtx, id, tool, input, func(c context.Context, in json.RawMessage) tools.Result {
		return e.live.Dispatcher.ExecuteApp(c, g, tool, in)
	})
	outcome := "ok"
	if res.IsError {
		outcome = "error"
	}
	return res, outcome
}

// noteCall is where a program's call is recorded once it is answered. RFC IO
// PR3 emits the app_call transcript event through the run's emit here, and
// writes the audit entry; until then it is a debug log line.
func (r *appRuns) noteCall(key AppBindingKey, tool, outcome string, size int, took time.Duration) {
	slog.Debug("workspace app call", "run_id", key.RunID, "workspace_id", key.WorkspaceID,
		"tool", tool, "outcome", outcome, "bytes", size, "took", took)
}

// BindApp makes a binding of a workspace to the live run that owns it (RFC IO
// §4.4); the error is a named refusal. See appRuns.bind.
func (s *Server) BindApp(runID, workspaceID, workspace string) (AppBindingKey, error) {
	return s.appRuns.bind(runID, workspaceID, workspace)
}

// CallApp runs a workspace program's call as the run its binding names (RFC
// IO §4.3): the tool and its input as a model would send them. The result
// is the tool's, or a refusal whose text is {"code","error"}.
func (s *Server) CallApp(ctx context.Context, key AppBindingKey, tool string, input json.RawMessage) tools.Result {
	return s.appRuns.call(ctx, key, tool, input)
}

// AppRefusalCode is the named refusal an error from BindApp carries, "" for
// any other error.
func AppRefusalCode(err error) string {
	var r *appgrant.Error
	if errors.As(err, &r) {
		return r.Code
	}
	return ""
}

// runLoop is loop.Run with the run lent to the live-run registry while it
// runs. Every run this server starts goes through here (a census test holds
// it), so a program's call can reach any of them and none outlives its loop.
func (s *Server) runLoop(ctx context.Context, opts loop.RunOptions) (loop.RunResult, error) {
	if s.appRuns != nil {
		opts.OnLive = s.appRuns.register
	}
	return loop.Run(ctx, opts)
}

// appDefGrant reads the run's agent definition as a new run of it would
// resolve now: its app grant, and whether its tools grant Workspace.
func (s *Server) appDefGrant(l loop.LiveRun) (*config.AgentWorkspaceApp, bool, error) {
	def, ok := s.lookupAgent(l.Ctx, tools.RunIdentity(l.Ctx).TenantID, l.AgentName)
	if !ok {
		return nil, false, fmt.Errorf("agent %q not found", l.AgentName)
	}
	var app *config.AgentWorkspaceApp
	if def.Workspace != nil {
		app = def.Workspace.App
	}
	return app, config.HoldsTool(def.Tools, "Workspace"), nil
}

// appMaxRequest is the program call's size bound: 1 MiB, never above the
// run-ingest cap.
func (s *Server) appMaxRequest() int {
	if n := s.maxRequestBytes(); n < appMaxRequestBytes {
		return int(n)
	}
	return appMaxRequestBytes
}

// appEnabled reads workspace.app.enabled from the config in force.
func (s *Server) appEnabled() bool {
	c := s.cfg()
	return c != nil && c.Workspace.App.Enabled
}
