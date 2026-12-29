package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/limits"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/safego"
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
	// AppRateLimited: the binding's rate or concurrent calls are used up, or
	// a model call found no run slot free (holdSlot). Try again.
	AppRateLimited = "rate_limited"
	// AppTooLarge: the request is over the binding's size bound.
	AppTooLarge = "too_large"
	// AppTooManyBindings: the run already has appMaxBindings bindings.
	AppTooManyBindings = "too_many_bindings"
	// AppModelUnavailable: an Llm chat call this server cannot make: the run
	// has no model to call, or no chat path is wired.
	AppModelUnavailable = "app_model_unavailable"
	// AppCallFailed: the call broke (a panic in a hook or the tool).
	AppCallFailed = "app_call_failed"
	// AppSurfaceShared: a surface on the workspace is shared with other
	// people and the grant does not set workspace.app.shared (RFC IO Q8, §7).
	AppSurfaceShared = "app_surface_shared"
)

// The per-binding bounds the grant does not set (RFC IO §4.7).
const (
	appMaxConcurrentCalls = 4
	appMaxRequestBytes    = 1 << 20 // and never above the run-ingest cap
	// appMaxBindings bounds a run's bindings: one per workspace is the use,
	// and a reopened durable workspace ends its old binding.
	appMaxBindings = 16
	// appDrainTimeout bounds how long a run's end waits for its programs'
	// calls, which it has cancelled, to return.
	appDrainTimeout = 5 * time.Second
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
	// drain is appDrainTimeout; a test shortens it.
	drain time.Duration
	// slotWait is appSlotWait; a test shortens it.
	slotWait time.Duration
	// redactJSON and redact mask secrets in a call's input and result
	// summary, as a tool call's persisted copy is (F32): redactJSON masks
	// each string of a JSON text after decoding it, so a secret JSON escaped
	// (a newline, a quote, non-ASCII) is found; redact masks the text as it
	// stands. nil leaves them as they are.
	redactJSON func([]byte) []byte
	redact     func(string) string
	// audit takes the record of each call that may have written; nil (no
	// audit sink) records none.
	audit audit.Sink
	// surfaceShared reports whether a surface on the tenant's workspace is
	// shared with other people now: a member entry in force (RFC IH). Read
	// at each call a grant without workspace.app.shared makes; nil refuses those
	// calls, as a store fault does: what cannot be read is not allowed.
	surfaceShared func(ctx context.Context, tenantID, workspaceID string) (bool, error)
	// allowShared reads the operator switch workspace.app.allow_shared, per
	// call: off, a grant's shared does not take effect. nil is off.
	allowShared func() bool
	// limitCheck is the tenant's and user's token limits (RFC AW), asked
	// before each model call (appmodel.go); nil allows.
	limitCheck func(tenantID, userID string) limits.Decision
	// llm makes a program's Llm chat call on the live run (appmodel.go);
	// nil refuses every chat call.
	llm func(ctx context.Context, l loop.LiveRun, in appLlmInput) tools.Result

	mu   sync.Mutex
	runs map[string]*appLiveRun
	// addrs are the bindings the app address made, by workspace id
	// (apprun_api.go): a workspace has at most one, of its owning run.
	addrs map[string]appAddr
	gens  atomic.Uint64
}

type appLiveRun struct {
	// live is the run as lent, its Emit replaced by emit: a call that
	// outlives the drain must not write into a run that has ended.
	live loop.LiveRun
	// callsCtx is the run's ctx, cancelled when the run ends, before the
	// drain: every call runs under it.
	callsCtx    context.Context
	cancelCalls context.CancelFunc
	calls       sync.WaitGroup

	mu       sync.Mutex
	ended    bool
	bindings map[uint64]*appBinding

	emitMu sync.Mutex
	closed bool
	emitTo func(providers.Event)
}

// enter registers a call; it refuses once the run has ended, so no call
// starts after the drain began.
func (e *appLiveRun) enter() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.ended {
		return false
	}
	e.calls.Add(1)
	return true
}

// emit sends ev to the run's emit unless the run has ended.
func (e *appLiveRun) emit(ev providers.Event) { e.gated(e.emitTo)(ev) }

// gated is fn, dropping what is sent once the run has ended: a call that
// outlives the drain must not write into a run that is over.
func (e *appLiveRun) gated(fn func(providers.Event)) func(providers.Event) {
	return func(ev providers.Event) {
		e.emitMu.Lock()
		defer e.emitMu.Unlock()
		if !e.closed && fn != nil {
			fn(ev)
		}
	}
}

// finish ends the run for its programs: no call starts, the running ones
// are cancelled and waited for, at most drain, and nothing they emit after
// reaches the run.
func (e *appLiveRun) finish(drain time.Duration) {
	e.mu.Lock()
	e.ended = true
	ending := e.bindings
	e.bindings = map[uint64]*appBinding{}
	e.mu.Unlock()
	e.cancelCalls()
	waited := make(chan struct{})
	safego.Go(e.live.Ctx, "apprun.drain_wait", func() {
		e.calls.Wait()
		close(waited)
	})
	select {
	case <-waited:
	case <-time.After(drain):
		slog.Warn("workspace app calls still running past the run's end drain; they keep running, cancelled, and what they emit is dropped",
			"run_id", tools.RunID(e.live.Ctx), "drain", drain)
	}
	// What each binding counted and has not summarised goes into the
	// transcript before the emit closes, so no count is lost at the end.
	for _, b := range ending {
		b.over()
		e.emitUnrecorded(b, b.records.close())
	}
	e.emitMu.Lock()
	e.closed = true
	e.emitMu.Unlock()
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
	// standing ends with the binding (over), and with it a call's wait for a
	// run slot. A call that computes already is not cut off by it.
	standing context.Context
	over     context.CancelFunc

	mu     sync.Mutex
	tokens float64
	last   time.Time

	// records caps the binding's app_call records (apprun_reccap.go).
	records appRecordCap
	// budget is the binding's model_budget (appmodel.go); nil when the grant
	// has none. It ends with the binding: a new one starts a new budget.
	budget *appBudget
}

func newAppRuns(enabled func() bool, maxRequest func() int,
	defGrant func(loop.LiveRun) (*config.AgentWorkspaceApp, bool, error)) *appRuns {
	return &appRuns{enabled: enabled, maxRequest: maxRequest, defGrant: defGrant, now: time.Now, drain: appDrainTimeout, slotWait: appSlotWait,
		runs: map[string]*appLiveRun{}, addrs: map[string]appAddr{}}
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
	e := &appLiveRun{live: l, bindings: map[uint64]*appBinding{}, emitTo: l.Emit}
	e.live.Emit = e.emit
	e.callsCtx, e.cancelCalls = context.WithCancel(l.Ctx)
	// Tools also emit through the ctx's emitter (File copy, convert, OCR,
	// provenance); it is gated as the run's emit is.
	if tools.HasEventEmitter(l.Ctx) {
		e.callsCtx = tools.WithEventEmitter(e.callsCtx, tools.EventEmitterFunc(e.gated(tools.EventEmitter(l.Ctx))))
	}
	r.mu.Lock()
	r.runs[runID] = e
	r.mu.Unlock()
	return func() {
		r.mu.Lock()
		if r.runs[runID] == e {
			delete(r.runs, runID)
		}
		// The run's address bindings go with it: they are e's, which
		// finish ends. A resumed run under the same id binds afresh.
		for ws, a := range r.addrs {
			if a.e == e {
				delete(r.addrs, ws)
			}
		}
		r.mu.Unlock()
		e.finish(r.drain)
	}
}

func (r *appRuns) live(runID string) (*appLiveRun, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.runs[runID]
	return e, ok
}

// mayCallModels reports whether the live run runID has a binding with a model
// budget: its program can make a model call at any moment.
func (r *appRuns) mayCallModels(runID string) bool {
	e, ok := r.live(runID)
	if !ok {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, b := range e.bindings {
		if b.budget != nil {
			return true
		}
	}
	return false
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
		inflight: make(chan struct{}, appMaxConcurrentCalls), tokens: float64(grant.Rate()), last: r.now(),
		budget: newAppBudget(grant.ModelBudget, k)}
	b.standing, b.over = context.WithCancel(context.Background())
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.ended:
		return AppBindingKey{}, appRefused(AppRunNotLive, "run %s is not running here", runID)
	case len(e.bindings) >= appMaxBindings:
		return AppBindingKey{}, appRefused(AppTooManyBindings, "the run already has %d bindings", appMaxBindings)
	}
	e.bindings[k.Gen] = b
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

// stands is the grant binding b was made with, refused once it does not hold as
// it did: the operator's switch, the run's grant and its definition are read
// now. The caller ends the binding on a refusal, so the switch coming back on,
// or a grant changed back, does not revive it (§4.4).
func (r *appRuns) stands(e *appLiveRun, b *appBinding) (*config.AgentWorkspaceApp, *appgrant.Error) {
	if !r.enabled() {
		return nil, appRefused(AppBindingEnded, "workspace.app.enabled is off")
	}
	grant, refusal := r.holdsNow(e, b)
	if refusal != nil {
		return nil, refusal
	}
	app, holds, err := r.defGrant(e.live)
	switch {
	case err != nil:
		return nil, appRefused(AppBindingEnded, "the run's agent definition could not be read")
	case !holds:
		return nil, appRefused(AppBindingEnded, "the run's agent definition no longer grants Workspace")
	case !sameAppGrant(app, b.defGrant):
		return nil, appRefused(AppBindingEnded, "the run's agent definition changed its app grant")
	}
	return grant, nil
}

// sameAppGrant reports whether two app grants grant the same: an empty list
// and an absent one are the same (Clone turns one into the other).
func sameAppGrant(a, b *config.AgentWorkspaceApp) bool {
	if a == nil || b == nil {
		return a == b
	}
	if len(a.Tools) != len(b.Tools) || !slices.Equal(a.Scopes, b.Scopes) || a.Rate() != b.Rate() || a.Shared != b.Shared {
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

// sharedRefusal refuses a call made while a surface on the binding's
// workspace is shared with other people, unless grant sets workspace.app.shared (RFC
// IO Q8, §7): the members' gestures reach the program, and the program acts
// with the run's authority, so others driving it is the author's opt-in.
// The binding is not ended: the grant has not changed, and unsharing the
// surface lets the next call through. Any member entry in force counts,
// a group's or an agent member's too, whoever it holds: the store cannot
// say a group or another run holds only the owner, and a guess must not
// widen.
func (r *appRuns) sharedRefusal(ctx context.Context, e *appLiveRun, key AppBindingKey, grant *config.AgentWorkspaceApp) *appgrant.Error {
	// The grant's opt-in takes effect only while the operator allows it
	// (workspace.app.allow_shared), read now, so turning it off refuses the
	// next call.
	operatorAllows := r.allowShared != nil && r.allowShared()
	if grant.Shared && operatorAllows {
		return nil
	}
	if r.surfaceShared == nil {
		return appRefused(AppSurfaceShared, "whether this workspace's surface is shared cannot be read here, and the app grant does not set workspace.app.shared")
	}
	shared, err := r.surfaceShared(ctx, tools.RunIdentity(e.live.Ctx).TenantID, key.WorkspaceID)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "workspace app call: whether the surface is shared could not be read", "run_id", key.RunID, "workspace_id", key.WorkspaceID, "err", err)
		return appRefused(AppRunNotLive, "whether this workspace's surface is shared cannot be read now; try again")
	case shared && grant.Shared:
		return appRefused(AppSurfaceShared, "a surface on this workspace is shared with other people, and the operator's workspace.app.allow_shared is off: "+
			"on this deployment a program is not called on a shared surface, whatever its grant says; the surface's owner may unshare it")
	case shared:
		return appRefused(AppSurfaceShared, "a surface on this workspace is shared with other people, and the agent's app grant does not set workspace.app.shared: "+
			"a program acts with the run's authority, so it is not called while others can drive it; the surface's owner may unshare it")
	}
	return nil
}

// end removes a binding: a call that found it changed ends it for good, so a
// grant changed and changed back does not bring the binding back. It reports
// whether this call removed it.
func (e *appLiveRun) end(gen uint64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	b, ok := e.bindings[gen]
	delete(e.bindings, gen)
	if ok {
		b.over()
	}
	return ok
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
	res, _ := r.callCoded(ctx, key, tool, input)
	return res
}

// callCoded is call and, for a call refused or broken before its tool
// answered, the named refusal ("" for a call its tool answered).
func (r *appRuns) callCoded(ctx context.Context, key AppBindingKey, tool string, input json.RawMessage) (tools.Result, string) {
	start := r.now()
	res, rec := r.callChecked(ctx, key, tool, input, start)
	if !rec.noted {
		r.noteCall(key, tool, input, res, rec, r.now().Sub(start))
	}
	return res, rec.code
}

// appCallRecord is what callChecked learned of one call, for noteCall.
type appCallRecord struct {
	// e is the live run the call came to; nil when there was none.
	e *appLiveRun
	// b is the call's binding, set whenever record is.
	b *appBinding
	// endedBinding: the call's refusal ended its binding.
	endedBinding bool
	// record: the call goes in the run's transcript. Only a call that spent
	// a rate token, or whose refusal ended its binding, is recorded, so a
	// program cannot write rows faster than its grant's rate; the other
	// refusals are logged at debug only.
	record bool
	// ran: the call reached the run's hooks and its tool.
	ran               bool
	workspace         string
	seq               uint64
	names             []string
	op, outcome, code string
	// noted: callChecked recorded the call itself, before it released the
	// run's call count.
	noted bool
}

func (r *appRuns) callChecked(ctx context.Context, key AppBindingKey, tool string, input json.RawMessage, start time.Time) (res tools.Result, rec appCallRecord) {
	refuse := func(e *appgrant.Error) (tools.Result, appCallRecord) {
		rec.outcome, rec.code = "refused", e.Code
		return tools.AppRefusal(e), rec
	}
	e, ok := r.live(key.RunID)
	if !ok || e.live.Ctx.Err() != nil || !e.enter() {
		return refuse(appRefused(AppRunNotLive, "run %s is not running here", key.RunID))
	}
	defer e.calls.Done()
	rec.e = e
	// Recorded before the call count is released (deferred after Done, so it
	// runs first): the run's end waits for that count before it closes the
	// emit, so a call that ran while the run was live is in its transcript
	// as it is in the audit stream.
	defer func() {
		r.noteCall(key, tool, input, res, rec, r.now().Sub(start))
		rec.noted = true
	}()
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
	rec.workspace, rec.b = b.workspace, b
	if n := r.maxRequest(); len(input) > n {
		return refuse(appRefused(AppTooLarge, "the request is %d bytes, over the %d a call may carry", len(input), n))
	}
	grant, refusal := r.stands(e, b)
	if refusal != nil {
		rec.record = e.end(key.Gen)
		rec.endedBinding = rec.record
		return refuse(refusal)
	}
	// The concurrency cap first: a call it refuses spends no rate token.
	select {
	case b.inflight <- struct{}{}:
		defer func() { <-b.inflight }()
	default:
		return refuse(appRefused(AppRateLimited, "the binding already has %d calls running", appMaxConcurrentCalls))
	}
	if !b.take(r.now(), grant.Rate()) {
		return refuse(appRefused(AppRateLimited, "over the binding's %d calls per second", grant.Rate()))
	}
	rec.record = true
	// After the rate, so the store read it costs is bounded by the grant's
	// rate, and the refusal is in the transcript like the grant's own.
	if refusal := r.sharedRefusal(ctx, e, key, grant); refusal != nil {
		return refuse(refusal)
	}
	g := tools.AppGrantOf(grant)
	g.Workspace, g.WorkspaceID = b.workspace, key.WorkspaceID
	// §6 and the grant before the run's hooks see the call; ExecuteApp asks
	// again on the input the hooks leave.
	d := appgrant.Check(g, tool, input)
	rec.names, rec.op = d.Names, d.Name
	if d.Refusal != nil {
		return refuse(d.Refusal)
	}
	var llm appLlmInput
	if tool == appgrant.LlmToolName {
		in, refusal := parseAppLlm(input)
		if refusal != nil {
			return refuse(refusal)
		}
		llm = in
	}
	callCtx, cancel := context.WithCancel(e.callsCtx)
	defer cancel()
	defer context.AfterFunc(ctx, cancel)()
	// Every model call made under the call spends from the binding, a model
	// op's or not (a plain extract that transcribes): the meter rides on
	// the call's ctx to wherever its usage is recorded.
	var meter *appMeter
	if b.budget != nil {
		meter = &appMeter{budget: b.budget, emit: e.emit}
		callCtx = withAppMeter(callCtx, meter)
	}
	// Admission is decided on the program's input, before the run's
	// pre-hooks see it. A hook that rewrites a plain call into a model call
	// gets no admission check and no floor (its usage rows are still
	// metered); one that rewrites a model call into a plain call is still
	// charged its floor. A known gap: hooks are the operator's own code.
	var est int64
	if appSpendsModel(tool, d) {
		var (
			release func()
			refusal *appgrant.Error
		)
		est, release, refusal = r.admitModel(e, b, tool, input, llm)
		if refusal != nil {
			if !d.Model && refusal.Code == AppBudgetExhausted {
				// The program asked for no model and may not see why it
				// is charged for one.
				refusal.Detail += "; a plain File extract is admitted against the model budget, as the file may be a recording that needs speech-to-text"
			}
			return refuse(refusal)
		}
		defer release()
		letGo, waited, refusal := r.holdSlot(callCtx, e, b)
		if refusal != nil {
			return refuse(refusal)
		}
		defer letGo()
		if waited {
			// What was checked before the wait may have changed in it.
			if _, refusal := r.stands(e, b); refusal != nil {
				rec.endedBinding = e.end(key.Gen)
				return refuse(refusal)
			}
			if refusal := r.sharedRefusal(ctx, e, key, grant); refusal != nil {
				return refuse(refusal)
			}
		}
	}
	rec.seq = b.calls.Add(1)
	id := fmt.Sprintf("app:%d:%d", key.Gen, rec.seq)
	res, broke, reached := r.callLive(callCtx, e, id, tool, input, g, llm.MaxTokens)
	rec.ran, rec.outcome = true, "ok"
	switch {
	case broke:
		rec.outcome, rec.code = "error", AppCallFailed
	case res.IsError:
		rec.outcome = "error"
	}
	// An admitted model call that reached its tool spends at least its
	// estimate, failed or not: a provider that answered with an error may
	// have billed. A call that only may run a model spends it only when it
	// did (spendFloor). Llm chat is floored here only when it panicked:
	// appLlmChat charges each attempt itself, and none that this server
	// refused before the provider, but a panic may cut an attempt off after
	// the provider got it and before it was charged.
	if meter != nil && reached && (tool != appgrant.LlmToolName || broke) {
		meter.spendFloor(est, d.Model)
	}
	return res, rec
}

// callLive runs the call through the run's hooks and its tool. A panic in
// either is the call's error, not the server's: a program's input reaches
// hook and tool code that a model's input reaches only through a turn, whose
// panic the loop's recover answers. broke reports a panic. llmMax is the
// output reserved for an Llm chat call. reached reports that the call got
// past the hooks into its tool and was not refused there before a model was
// called (appRefusedBeforeModel); a panic inside the tool counts as reached.
func (r *appRuns) callLive(ctx context.Context, e *appLiveRun, id, tool string, input json.RawMessage, g appgrant.Grant, llmMax int) (res tools.Result, broke, reached bool) {
	var entered bool
	var inner tools.Result
	defer func() {
		reached = entered && !appRefusedBeforeModel(inner)
	}()
	defer func() {
		if p := recover(); p != nil {
			slog.Error("workspace app call panicked", "run_id", tools.RunID(e.live.Ctx), "tool", tool, "panic", fmt.Sprint(p))
			res, broke = tools.AppRefusal(appRefused(AppCallFailed, "the %s call failed", tool)), true
		}
	}()
	return e.live.Call(ctx, id, tool, input, func(c context.Context, in json.RawMessage) (out tools.Result) {
		// Checked again after the pre-hooks, which may have waited: a call
		// that reaches its tool after a pause began does not run. One
		// already in its tool when the pause lands may finish while the
		// snapshot is taken: Pause waits for loops to park, not for these
		// calls. Each tool write is its own transaction, so the snapshot
		// holds the write whole or not at all, as it does a write the
		// tool's own run made; what it may miss is the program's answer.
		if gate := tools.PauseGateFromContext(e.live.Ctx); gate != nil && gate.PauseRequested() {
			return tools.AppRefusal(appRefused(AppRunNotLive, "the runtime is paused"))
		}
		entered = true
		defer func() { inner = out }()
		if tool == appgrant.LlmToolName {
			// Llm is no tool: no dispatcher holds it (A1 §6).
			return r.callLlm(c, e, g, in, llmMax)
		}
		return e.live.Dispatcher.ExecuteApp(c, g, tool, in)
	}), false, false
}

// appSummaryKeep bounds a call's input and result summary in its app_call
// event.
const appSummaryKeep = 2 << 10

// noteCall records a program's call once it is answered (RFC IO §4.6): an
// app_call event through the run's emit, which persists it in the run's
// transcript, and, for a call that ran and may have written, an audit
// record with transport app.
func (r *appRuns) noteCall(key AppBindingKey, tool string, input json.RawMessage, res tools.Result, rec appCallRecord, took time.Duration) {
	// The program names the tool: a refused call's name may be anything.
	tool = appToolShown(tool)
	slog.Debug("workspace app call", "run_id", key.RunID, "workspace_id", key.WorkspaceID,
		"tool", tool, "outcome", rec.outcome, "code", rec.code, "bytes", len(input), "took", took)
	if rec.e == nil || !rec.record {
		return
	}
	op := appToolShown(rec.op)
	ok, flush := rec.b.records.admit(r.now(), !rec.endedBinding,
		providers.AppCallCount{Tool: tool, Op: op, Outcome: rec.outcome, Code: rec.code})
	rec.e.emitUnrecorded(rec.b, flush)
	if ok {
		info := providers.AppCallInfo{
			WorkspaceID: key.WorkspaceID, Workspace: rec.workspace, Binding: key.Gen, Seq: rec.seq,
			Tool: tool, Op: op, Outcome: rec.outcome, Code: rec.code, DurationMs: took.Milliseconds(),
			RequestBytes: len(input), ResultBytes: len(res.Text),
		}
		// A no-trace run stores no content: the record keeps only its shape.
		if !tools.RunIsNoTrace(rec.e.live.Ctx) {
			info.Input, info.Result = r.summary(input), r.summary([]byte(res.Text))
		}
		rec.e.emit(providers.Event{Type: providers.EventAppCall, AppCall: &info})
	}
	if rec.endedBinding {
		rec.e.emitUnrecorded(rec.b, rec.b.records.close())
	}
	if r.audit == nil || !rec.ran || appgrant.WritesNothing(tool, rec.names) {
		return
	}
	rid := tools.RunIdentity(rec.e.live.Ctx)
	// Best effort, as egress and outbound webhooks are: a sink that fails
	// does not fail the call, which has already run.
	if err := r.audit.Record(audit.Event{
		Action: "app_call", ActorTenant: rid.TenantID, ActorSubject: rid.UserID, TargetTenant: rid.TenantID,
		AppRunID: key.RunID, AppWorkspaceID: key.WorkspaceID, AppTool: tool, AppOp: op,
		AppOutcome: rec.outcome, Transport: "app",
	}); err != nil {
		slog.Warn("workspace app call: audit record failed", "run_id", key.RunID, "tool", tool, "err", err)
	}
}

// appToolNameMax bounds a tool name as a record shows it; no tool a program
// may call has a longer name.
const appToolNameMax = 64

// appToolShown is a program-supplied tool name fit for a log line and a
// record: at most appToolNameMax bytes, each rune that does not print
// replaced by "?".
func appToolShown(tool string) string {
	tool = cutUTF8(tool, appToolNameMax)
	return strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, tool)
}

// summary is b masked, then cut, for an app_call event. The whole text is
// masked before any cut: a cut JSON text no longer decodes (redactJSON would
// pass it through unmasked), and a secret the cut would split must still be
// found whole. The input is at most the request bound; the result is the
// tool's, which a tool_result row masks whole too.
func (r *appRuns) summary(b []byte) string {
	if r.redactJSON != nil {
		b = r.redactJSON(b)
	}
	s := string(b)
	if r.redact != nil {
		s = r.redact(s)
	}
	if len(s) <= appSummaryKeep {
		return s
	}
	return cutUTF8(s, appSummaryKeep) + "…"
}

// SetAppAudit wires the sink a workspace program's writes are recorded to
// (RFC IO §4.6). Nil (no audit sink) leaves them unrecorded there; each is
// still an app_call event in its run's transcript. Called at boot, before
// the server serves.
func (s *Server) SetAppAudit(sink audit.Sink) { s.appRuns.audit = sink }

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
	opts.SlotInUse = func() bool { return s.slotInUse(ctx) }
	return loop.Run(ctx, opts)
}

// slotInUse reports work that may start to compute under a waiting run's slot
// at any time, without the loop knowing (loop.RunOptions.SlotInUse): a resident
// sub-agent, which an operator or its parent's next turn can set to work, and a
// workspace program bound to the run with a model_budget (model calls require
// one), which calls as the run. Neither takes a slot of its own, so the run keeps its. A program
// not bound yet does not count: most chats of an agent that may start one never
// do. A model call under way holds the slot itself, and one that finds it lent
// takes it back (appRuns.holdSlot).
func (s *Server) slotInUse(ctx context.Context) bool {
	rid := tools.RunIdentity(ctx)
	if s.residentReg != nil && rid.AgentID != "" && s.residentReg.countByParent(rid.AgentID) > 0 {
		return true
	}
	return s.appRuns != nil && s.appRuns.enabled() && s.appRuns.mayCallModels(tools.RunID(ctx))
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

// appAllowShared reads workspace.app.allow_shared from the config in force.
func (s *Server) appAllowShared() bool {
	c := s.cfg()
	return c != nil && c.Workspace.App.Enabled && c.Workspace.App.AllowShared
}

// appSurfaceShared reports whether a live surface on the tenant's workspace
// has a member entry in force (RFC IH §6.1). It reads the entries page
// admission reads (memberRole), never the exposure's Shared mark, so a path
// that writes entries without the mark still refuses; an expired entry the
// sweep has not removed yet does not count. The reads are bounded by the
// grant's rate and the workspace's exposure limit. With no store there is
// no surface.
func (s *Server) appSurfaceShared(ctx context.Context, tenantID, workspaceID string) (bool, error) {
	if s.store == nil {
		return false, nil
	}
	exps, err := s.store.WorkspaceExposureListByWorkspace(ctx, tenantID, workspaceID)
	if err != nil {
		return false, err
	}
	now := time.Now()
	for _, exp := range exps {
		if !exp.Live() {
			continue
		}
		ms, err := s.store.WorkspaceExposureMemberList(ctx, tenantID, exp.ID)
		if err != nil {
			return false, err
		}
		for _, m := range ms {
			if m.Active(now) {
				return true, nil
			}
		}
	}
	return false, nil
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
