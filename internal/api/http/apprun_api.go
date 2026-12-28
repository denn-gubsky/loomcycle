package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"sort"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// The app address (RFC IO §4.1, §4.2, PR4): the core's half of a workspace
// program's call. The worker carries the call on an Api stream naming the
// workspace it arrived on; the dispatcher reads that workspace's row; this
// file resolves the run the call acts as from the row (its OwnerRunID), makes
// or finds the workspace's binding to that run, and runs the call through
// CallApp. Nothing of the call names a run, a tenant, a user or a scope.
//
// A workspace has at most one binding here, of the run that holds it now. It
// ends with the run (appRuns.register's withdraw), with the workspace's
// release or park (EndAppWorkspace), when the workspace passes to another run
// (a reopened durable workspace: the next call finds a binding of another run
// and ends it), and at a call that finds its grant changed. A binding that
// ended at a call stays recorded, so the address answers binding_ended until
// the workspace is released, parked or taken by another run: a grant changed
// and changed back does not bring it back.

// appAddr is a workspace's binding and the run registration that made it: a
// resumed run, registered afresh under the same id, makes its own.
type appAddr struct {
	key AppBindingKey
	e   *appLiveRun
}

// appMaxResultBytes bounds a call's result as the address answers it (RFC IO
// §4.7): 8 MiB.
const appMaxResultBytes = 8 << 20

// appMaxToolName bounds the tool a program names before anything reads it.
const appMaxToolName = appToolNameMax

// AppAddressAnswer is the answer to one call on a workspace's app address.
type AppAddressAnswer struct {
	Status     int
	Body       []byte
	RetryAfter int
	// WrongReplica names the replica that runs the call's run, when it is
	// not this one; the worker sends the call there.
	WrongReplica string
}

// appAnswer is a refusal in the shape the address answers one.
func appAnswer(status int, code, detail string) AppAddressAnswer {
	b, _ := json.Marshal(map[string]string{"error": code, "detail": detail})
	a := AppAddressAnswer{Status: status, Body: b}
	if status == http.StatusTooManyRequests {
		a.RetryAfter = 1
	}
	return a
}

// appRefusalStatus is the HTTP status a named refusal is answered with.
func appRefusalStatus(code string) int {
	switch code {
	case AppRunNotLive:
		return http.StatusServiceUnavailable
	case AppBindingEnded:
		return http.StatusGone
	case AppRateLimited, AppTooManyBindings:
		return http.StatusTooManyRequests
	case AppTooLarge:
		return http.StatusRequestEntityTooLarge
	case AppCallFailed:
		return http.StatusInternalServerError
	case appgrant.RefuseInputInvalid, appgrant.RefuseSQLUnclassifiable:
		return http.StatusBadRequest
	}
	return http.StatusForbidden
}

// validAppTool reports whether a program-named tool is fit to reach the call
// path: 1 to appMaxToolName bytes of ASCII letters, digits and '_'. No tool a
// program may call has another name; the bound holds before a log line, a
// record or a lookup reads it.
func validAppTool(t string) bool {
	if t == "" || len(t) > appMaxToolName {
		return false
	}
	for i := 0; i < len(t); i++ {
		c := t[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_') {
			return false
		}
	}
	return true
}

// appRowNow re-reads a workspace's row as it stands now: errAppNotHeld
// when it is gone, errAppRowUnread on a store fault (which ends nothing and
// binds nothing).
type appRowNow func() (store.WorkspaceRow, error)

// heldBy reports whether cur is a ready workspace the run runID holds.
func heldBy(cur store.WorkspaceRow, runID string) bool {
	return cur.State == store.WorkspaceReady && cur.OwnerRunID == runID &&
		(cur.OwnerKind == "" || cur.OwnerKind == store.WorkspaceOwnerRun)
}

// heldNow is nil when the row read now is ready and runID's; otherwise the
// refusal: binding_ended when it is not, run_not_live when it cannot be
// read, which the program may try again.
func heldNow(now appRowNow, runID string) error {
	cur, err := now()
	if err != nil {
		return err
	}
	if !heldBy(cur, runID) {
		return errAppNotHeld
	}
	return nil
}

var (
	errAppNotHeld   = appRefused(AppBindingEnded, "the workspace is not held by this run")
	errAppRowUnread = appRefused(AppRunNotLive, "the workspace cannot be read now; try again")
)

// bindWorkspace is the binding of workspace row.ID to e, the live run that
// holds it: the one already made, or a new one. row is the dispatcher's
// read, which may be stale by the time it gets here; now reads it again.
//
//   - A binding of another run is ended only when the row read now still
//     names this run: a stale row of run A never ends run B's newer one.
//   - A binding of an earlier registration of this run is ended (a resumed
//     run binds afresh).
//   - A new binding is ended at once when the row read after it is
//     recorded is no longer ready and this run's: a release or park that
//     moved the row before the record is caught here, and one that moves it
//     after finds the record (the bookkeeping ends a workspace's binding
//     again once its row has moved). So no dead binding stays counted
//     toward the run's bound.
func (r *appRuns) bindWorkspace(e *appLiveRun, row store.WorkspaceRow, now appRowNow) (AppBindingKey, error) {
	r.mu.Lock()
	a, ok := r.addrs[row.ID]
	if ok && a.e == e && a.key.RunID == row.OwnerRunID {
		r.mu.Unlock()
		return a.key, nil
	}
	r.mu.Unlock()
	if ok && a.key.RunID != row.OwnerRunID {
		// Another run's: only if the workspace is this run's now.
		if err := heldNow(now, row.OwnerRunID); err != nil {
			return AppBindingKey{}, err
		}
	}
	if ok {
		r.mu.Lock()
		still := r.addrs[row.ID] == a
		if still {
			delete(r.addrs, row.ID)
		}
		r.mu.Unlock()
		if still {
			endAppBinding(a)
		}
	}
	k, err := r.bind(row.OwnerRunID, row.ID, row.Name)
	if err != nil {
		return AppBindingKey{}, err
	}
	mine := appAddr{key: k, e: e}
	r.mu.Lock()
	if r.runs[row.OwnerRunID] != e {
		// The run withdrew meanwhile: its finish ended k, and nothing is
		// recorded for a registration that is gone.
		r.mu.Unlock()
		return k, nil
	}
	if other, raced := r.addrs[row.ID]; raced {
		// Another call bound it meanwhile: keep that one, end this. Only a
		// binding of this run is used: another run's (a newer holder's,
		// recorded since row was read) is never this call's to act as.
		r.mu.Unlock()
		endAppBinding(mine)
		if other.key.RunID != row.OwnerRunID {
			return AppBindingKey{}, errAppNotHeld
		}
		return other.key, nil
	}
	r.addrs[row.ID] = mine
	r.mu.Unlock()
	// Recorded: a release that ends it from here on finds it; one that
	// moved the row before is seen now.
	if err := heldNow(now, row.OwnerRunID); err != nil {
		r.mu.Lock()
		if r.addrs[row.ID] == mine {
			delete(r.addrs, row.ID)
		}
		r.mu.Unlock()
		endAppBinding(mine)
		return AppBindingKey{}, err
	}
	return k, nil
}

// endWorkspace ends workspace id's binding if run holds it. A late end for
// the run that held the workspace before (a lost unpin CAS, a slow park)
// must not end the binding of the run that holds it now, nor forget one
// the switch ended for good, which would let it bind again.
func (r *appRuns) endWorkspace(id, run string) {
	r.mu.Lock()
	a, ok := r.addrs[id]
	ok = ok && a.key.RunID == run
	if ok {
		delete(r.addrs, id)
	}
	r.mu.Unlock()
	if ok {
		endAppBinding(a)
	}
}

// endWorkspaceKeeping ends workspace id's binding but keeps it recorded, so
// the address answers binding_ended for it until the workspace goes: what
// the switch going off does.
func (r *appRuns) endWorkspaceKeeping(id string) {
	r.mu.Lock()
	a, ok := r.addrs[id]
	r.mu.Unlock()
	if ok {
		endAppBinding(a)
	}
}

// endAppBinding removes a's binding from its run, summarising what its
// record cap counted and has not recorded, as every binding's end must:
// otherwise those counts are lost.
func endAppBinding(a appAddr) {
	e := a.e
	e.mu.Lock()
	b := e.bindings[a.key.Gen]
	delete(e.bindings, a.key.Gen)
	e.mu.Unlock()
	if b != nil {
		b.over()
		e.emitUnrecorded(b, b.records.close())
	}
}

// appSelf is GET /v1/self: what the binding lets the program do (RFC IO
// §4.2). Keys are sorted so the answer is stable.
type appSelf struct {
	RunID       string              `json:"run_id"`
	Agent       string              `json:"agent"`
	WorkspaceID string              `json:"workspace_id"`
	Workspace   string              `json:"workspace"`
	Tools       map[string][]string `json:"tools"`
	ToolNames   []string            `json:"tool_names"`
	Scopes      []string            `json:"scopes"`
	RatePerS    int                 `json:"rate_per_s"`
	// Shared: the program may be called while a surface on its
	// workspace is shared with other people (RFC IO Q8).
	Shared   bool `json:"shared"`
	Protocol int  `json:"protocol"`
	// ModelBudget is what the binding's model budget holds and has spent;
	// absent when the grant has none (RFC IO §5.1).
	ModelBudget *appSelfBudget `json:"model_budget,omitempty"`
}

// self answers what key's binding allows, checked as a call is: the switch,
// the live run, the binding and the run's grant as it holds now.
func (r *appRuns) self(ctx context.Context, key AppBindingKey) (appSelf, *appgrant.Error) {
	if !r.enabled() {
		return appSelf{}, appRefused(AppBindingEnded, "workspace.app.enabled is off")
	}
	e, ok := r.live(key.RunID)
	if !ok || e.live.Ctx.Err() != nil {
		return appSelf{}, appRefused(AppRunNotLive, "run %s is not running here", key.RunID)
	}
	e.mu.Lock()
	b := e.bindings[key.Gen]
	e.mu.Unlock()
	if b == nil || b.key != key {
		return appSelf{}, appRefused(AppBindingEnded, "no such binding of run %s", key.RunID)
	}
	grant, refusal := r.holdsNow(e, b)
	if refusal != nil {
		return appSelf{}, refusal
	}
	// Self costs the core a definition read: it spends the binding's rate
	// as a call does.
	if !b.take(r.now(), grant.Rate()) {
		return appSelf{}, appRefused(AppRateLimited, "over the binding's %d calls per second", grant.Rate())
	}
	// Refused as a call is: a program learns its calls are refused, and
	// why, rather than an answer that says the binding allows them.
	if refusal := r.sharedRefusal(ctx, e, key, grant); refusal != nil {
		return appSelf{}, refusal
	}
	s := appSelf{RunID: key.RunID, Agent: e.live.AgentName, WorkspaceID: key.WorkspaceID, Workspace: b.workspace,
		Tools: map[string][]string{}, Scopes: append([]string{}, grant.Scopes...), RatePerS: grant.Rate(), Shared: grant.Shared, Protocol: workspace.ApiProtocolVersion,
		ModelBudget: b.budget.state()}
	for t, ops := range grant.Tools {
		s.Tools[t] = append([]string{}, ops...)
		s.ToolNames = append(s.ToolNames, t)
	}
	sort.Strings(s.ToolNames)
	return s, nil
}

// ServeAppAddress answers one call of workspace row's program (RFC IO §4.2):
// call is workspace.ApiCallCall with body {"tool", "input"}, or
// workspace.ApiCallSelf. The row is the dispatcher's, read from the store:
// ready, on the worker that carried the call, held by a run. A call is
// answered 200 with the tool's result, 422 with the tool's error, or a
// named refusal {"error","detail"}.
func (s *Server) ServeAppAddress(ctx context.Context, row store.WorkspaceRow, call string, body []byte) AppAddressAnswer {
	r := s.appRuns
	if r == nil {
		return appAnswer(http.StatusGone, AppBindingEnded, "workspace.app.enabled is off")
	}
	if !r.enabled() {
		// Ended, not only refused: the switch coming back on does not
		// revive it.
		r.endWorkspaceKeeping(row.ID)
		return appAnswer(http.StatusGone, AppBindingEnded, "workspace.app.enabled is off")
	}
	var (
		tool  string
		input json.RawMessage
	)
	if call == workspace.ApiCallCall {
		var ok bool
		tool, input, ok = decodeAppCall(body)
		if !ok {
			return appAnswer(http.StatusBadRequest, appgrant.RefuseInputInvalid, `a call is {"tool": "<a tool's name>", "input": {…}}`)
		}
	}
	e, live := r.live(row.OwnerRunID)
	if !live || e.live.Ctx.Err() != nil {
		return s.appRunElsewhere(ctx, row)
	}
	// Only the run that holds the workspace: a run's identity must agree
	// with the row's tenant, or the row is not this run's to act on.
	if id := tools.RunIdentity(e.live.Ctx); id.TenantID != row.TenantID {
		return appAnswer(http.StatusGone, AppBindingEnded, "the workspace is not held by this run")
	}
	key, err := r.bindWorkspace(e, row, s.appRowNow(ctx, row))
	if err != nil {
		code := AppRefusalCode(err)
		if code == "" {
			code = AppBindingEnded
		}
		return appAnswer(appRefusalStatus(code), code, err.Error())
	}
	if call == workspace.ApiCallSelf {
		self, refusal := r.self(ctx, key)
		if refusal != nil {
			return appAnswer(appRefusalStatus(refusal.Code), refusal.Code, refusal.Error())
		}
		b, _ := json.Marshal(self)
		return AppAddressAnswer{Status: http.StatusOK, Body: b}
	}
	res, code := r.callCoded(ctx, key, tool, input)
	if code != "" {
		return appAnswer(appRefusalStatus(code), code, appRefusalDetail(res.Text))
	}
	if len(res.Text) > appMaxResultBytes {
		return appAnswer(http.StatusRequestEntityTooLarge, AppTooLarge, fmt.Sprintf("the result is %d bytes, over the %d a call may answer", len(res.Text), appMaxResultBytes))
	}
	status := http.StatusOK
	if res.IsError {
		status = http.StatusUnprocessableEntity
	}
	return AppAddressAnswer{Status: status, Body: []byte(res.Text)}
}

// decodeAppCall reads {"tool", "input"}: the tool's name bounded and plain,
// the input a JSON object. Nothing else is taken.
func decodeAppCall(body []byte) (string, json.RawMessage, bool) {
	var in struct {
		Tool  string          `json:"tool"`
		Input json.RawMessage `json:"input"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return "", nil, false
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return "", nil, false
	}
	in.Input = bytes.TrimSpace(in.Input)
	if !validAppTool(in.Tool) || len(in.Input) == 0 || in.Input[0] != '{' {
		return "", nil, false
	}
	return in.Tool, in.Input, true
}

// appRefusalDetail is a refusal result's message: AppRefusal writes
// {"code","error"}.
func appRefusalDetail(text string) string {
	var r struct {
		Error string `json:"error"`
	}
	if json.Unmarshal([]byte(text), &r) == nil && r.Error != "" {
		return r.Error
	}
	return "the call was refused"
}

// appRunElsewhere answers a call whose run does not run here (RFC IO Q-A):
// wrong_replica with the replica that runs it, when it is running on a live
// replica of this cluster; run_not_live otherwise (ended, crashed, paused,
// unknown, or a replica that is gone). A store or liveness fault is
// run_not_live too: the worker may try again, and a guess never sends the
// call anywhere.
func (s *Server) appRunElsewhere(ctx context.Context, row store.WorkspaceRow) AppAddressAnswer {
	notLive := appAnswer(http.StatusServiceUnavailable, AppRunNotLive, "the run that holds this workspace is not running")
	if s.replicaStore == nil || s.store == nil {
		return notLive
	}
	run, err := s.store.GetRun(ctx, row.OwnerRunID)
	if err != nil || run.TenantID != row.TenantID || run.Status != store.RunRunning || run.ReplicaID == "" || run.ReplicaID == s.replicaID {
		return notLive
	}
	probe, stop := context.WithTimeout(ctx, resumeLivenessProbeTimeout)
	defer stop()
	alive, err := s.replicaStore.IsReplicaAlive(probe, run.ReplicaID, coord.StaleReplicaThreshold)
	if err != nil {
		slog.WarnContext(ctx, "workspace app call: the owning replica's liveness could not be read", "run_id", run.ID, "replica_id", run.ReplicaID, "err", err)
		return notLive
	}
	if !alive {
		return notLive
	}
	return AppAddressAnswer{WrongReplica: run.ReplicaID}
}

// EndAppWorkspace ends the binding of workspace row's program, if it has one
// (RFC IO §4.4): the workspace was released, discarded or parked.
func (s *Server) EndAppWorkspace(row store.WorkspaceRow) {
	if s.appRuns != nil {
		s.appRuns.endWorkspace(row.ID, row.OwnerRunID)
	}
}

// GivesAppAddress reports whether a process an op starts in workspace row,
// for the run in ctx, is given the app address (OpStart.api): the switch is
// on, the run is the one that holds the workspace (a run it is shared with
// never gives its processes the owner's authority), and the run's policy
// holds Workspace and an app grant. The engine is the dispatcher's to judge
// at each call; the binding itself is made at the first call.
func (s *Server) GivesAppAddress(ctx context.Context, row store.WorkspaceRow) bool {
	if s.appRuns == nil || !s.appRuns.enabled() || row.OwnerKind != store.WorkspaceOwnerRun {
		return false
	}
	if tools.RunID(ctx) != row.OwnerRunID || tools.RunIdentity(ctx).TenantID != row.TenantID {
		return false
	}
	p := tools.PolicyOf(ctx)
	return p.Workspace.App != nil && slices.Contains(p.Tools, "Workspace")
}

// AppAllowsHostEngine reports whether the app address is offered on a
// host-engine worker that serves one person (RFC IO §4.5):
// workspace.app.allow_host_engine on both at boot, where it was checked
// against the live stored tokens, and in the config in force. A reload can
// turn it off but not on: its config load counts no stored tokens. While it
// stays on, config load refuses a second config principal and the mint
// guard a second token, so the boot's count still holds.
func (s *Server) AppAllowsHostEngine() bool {
	c := s.cfg()
	return c != nil && c.Workspace.App.Enabled && c.Workspace.App.AllowHostEngine && s.appHostEngine.Load()
}

// SetAppHostEngineAtBoot records workspace.app.allow_host_engine as the boot
// read it, after CheckWorkspaceAppHostEngine passed with the live stored
// tokens. Called once at boot.
func (s *Server) SetAppHostEngineAtBoot(on bool) { s.appHostEngine.Store(on) }

// appRowNow reads row's workspace again from the store. With no store
// nothing can be confirmed, and nothing is bound.
func (s *Server) appRowNow(ctx context.Context, row store.WorkspaceRow) appRowNow {
	return func() (store.WorkspaceRow, error) {
		if s.store == nil {
			return store.WorkspaceRow{}, errAppNotHeld
		}
		cur, err := s.store.WorkspaceGet(ctx, row.TenantID, row.ID)
		var nf *store.ErrNotFound
		switch {
		case errors.As(err, &nf):
			return store.WorkspaceRow{}, errAppNotHeld
		case err != nil:
			slog.WarnContext(ctx, "app address: reading the workspace failed", "workspace_id", row.ID, "err", err)
			return store.WorkspaceRow{}, errAppRowUnread
		}
		return cur, nil
	}
}
