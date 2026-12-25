package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/coord"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/workspace"
)

// RFC IO PR4: the core's half of a workspace program's call on its app
// address (ServeAppAddress), over the PR2 harness's live run run_p.

// appRow is workspace id, held by run, in the harness run's tenant.
func appRow(id, run string) store.WorkspaceRow {
	return store.WorkspaceRow{ID: id, TenantID: "tnt", UserID: "u1", Name: "w", WorkerID: "tenant:tnt/w1", OwnerRunID: run,
		OwnerKind: store.WorkspaceOwnerRun, State: store.WorkspaceReady}
}

// appAddrServer is a server over the harness's registry, with a store that
// holds the rows the calls name (appAddrCall puts each as the dispatcher
// just read it) and the runs a test sets.
func appAddrServer(h *appHarness) *Server {
	s := &Server{appRuns: h.r, replicaID: "r1", store: &appRunStore{runs: map[string]store.Run{}, rows: map[string]store.WorkspaceRow{}}}
	// Whether a surface is shared is read as the server reads it, from the
	// store's exposures and member entries (RFC IO Q8).
	h.r.surfaceShared = s.appSurfaceShared
	return s
}

func appStoreOf(s *Server) *appRunStore { return s.store.(*appRunStore) }

// appAddrCall is a call on row's address, row being what the store holds.
func appAddrCall(s *Server, row store.WorkspaceRow, body string) AppAddressAnswer {
	appStoreOf(s).put(row)
	return s.ServeAppAddress(context.Background(), row, workspace.ApiCallCall, []byte(body))
}

// appAddrSelf is GET /v1/self on row's address, as appAddrCall.
func appAddrSelf(s *Server, row store.WorkspaceRow) AppAddressAnswer {
	appStoreOf(s).put(row)
	return s.ServeAppAddress(context.Background(), row, workspace.ApiCallSelf, nil)
}

func wantAddrCode(t *testing.T, what string, a AppAddressAnswer, status int, code string) {
	t.Helper()
	var b struct {
		Error string `json:"error"`
	}
	_ = json.Unmarshal(a.Body, &b)
	if a.Status != status || b.Error != code {
		t.Errorf("%s = %d %s, want %d %s", what, a.Status, a.Body, status, code)
	}
}

const appAddrLs = `{"tool":"Path","input":` + appLs + `}`

// A call runs as the run that holds the workspace, through its own
// dispatcher, and answers the tool's result; a refusal answers its name
// with a status; GET self names what the binding allows.
func TestApi_ACallRunsAsTheRunThatHoldsTheWorkspace(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	a := appAddrCall(s, appRow("ws_1", "run_p"), appAddrLs)
	if a.Status != http.StatusOK || string(a.Body) != `{"ok":true}` || h.path.ran.Load() != 1 {
		t.Fatalf("a granted call = %d %s, ran %d", a.Status, a.Body, h.path.ran.Load())
	}
	wantAddrCode(t, "an op outside the grant", appAddrCall(s, appRow("ws_1", "run_p"), `{"tool":"Path","input":{"op":"rm","path":"/x","scope":"tenant"}}`), http.StatusForbidden, appgrant.RefuseOpNotGranted)
	self := appAddrSelf(s, appRow("ws_1", "run_p"))
	var got appSelf
	if err := json.Unmarshal(self.Body, &got); err != nil || self.Status != http.StatusOK {
		t.Fatalf("self = %d %s", self.Status, self.Body)
	}
	if got.RunID != "run_p" || got.Agent != "prog" || got.WorkspaceID != "ws_1" || len(got.ToolNames) != 1 || got.ToolNames[0] != "Path" || got.RatePerS != 3 || got.Protocol != workspace.ApiProtocolVersion {
		t.Errorf("self = %+v", got)
	}
	if h.path.ran.Load() != 1 {
		t.Error("a refused call or self ran the tool")
	}
}

// The tool a program names is held to a plain bounded name, and the call to
// its envelope, before anything reads them: an over-long or unprintable
// name, an unknown field, a non-object input and trailing data are refused,
// and no binding is made for them.
func TestApi_AProgramsToolNameIsBoundedAtTheTransport(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	for what, body := range map[string]string{
		"a long name":      `{"tool":"` + strings.Repeat("P", appMaxToolName+1) + `","input":{}}`,
		"a control byte":   `{"tool":"Pa\u0007th","input":{}}`,
		"a newline":        `{"tool":"Path\nX","input":{}}`,
		"a non-ascii name": `{"tool":"Päth","input":{}}`,
		"no tool":          `{"input":{}}`,
		"a run_id field":   `{"tool":"Path","input":{},"run_id":"run_q"}`,
		"an array input":   `{"tool":"Path","input":[1]}`,
		"no input":         `{"tool":"Path"}`,
		"trailing data":    `{"tool":"Path","input":{}} {}`,
		"not json":         `tool=Path`,
	} {
		wantAddrCode(t, what, appAddrCall(s, appRow("ws_1", "run_p"), body), http.StatusBadRequest, appgrant.RefuseInputInvalid)
	}
	if n := len(h.r.addrs); n != 0 || h.path.ran.Load() != 0 {
		t.Fatalf("refused envelopes made %d bindings and ran the tool %d times", n, h.path.ran.Load())
	}
}

// Release and park end the workspace's binding: the next call makes a new
// one only if the run still holds the workspace; a binding ended at a call
// (the grant changed) stays ended at the address until the workspace goes.
func TestApi_AddressAfterReleaseOrParkAnswersBindingEnded(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	row := appRow("ws_1", "run_p")
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("first call = %d %s", a.Status, a.Body)
	}
	first := h.r.addrs["ws_1"].key
	s.EndAppWorkspace(row)
	if _, ok := h.r.addrs["ws_1"]; ok {
		t.Fatal("the release left the workspace's binding")
	}
	e, _ := h.r.live("run_p")
	e.mu.Lock()
	_, still := e.bindings[first.Gen]
	e.mu.Unlock()
	if still {
		t.Fatal("the release left the binding on the run")
	}
	// The ended key is refused as binding_ended on the run's own path.
	wantAppCode(t, "the released binding", h.call(first, appLs), AppBindingEnded)
	// A parked workspace's row names no run: the dispatcher never asks
	// (TestApi_AddressOfAnotherWorkspaceIsRefused); a row of another run is
	// run_not_live here.
	wantAddrCode(t, "a row of a run that is not live", appAddrCall(s, appRow("ws_1", "run_gone"), appAddrLs), http.StatusServiceUnavailable, AppRunNotLive)

	// Grant changed: a binding made since ends at the call, and stays
	// ended at the address.
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call after the release = %d %s", a.Status, a.Body)
	}
	h.defMu.Lock()
	h.holds = false
	h.defMu.Unlock()
	wantAddrCode(t, "a call after the grant changed", appAddrCall(s, row, appAddrLs), http.StatusGone, AppBindingEnded)
	h.defMu.Lock()
	h.holds = true
	h.defMu.Unlock()
	wantAddrCode(t, "a call after changing back", appAddrCall(s, row, appAddrLs), http.StatusGone, AppBindingEnded)
	// Released, it may be bound again by the run that holds it.
	s.EndAppWorkspace(row)
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call after the release and a re-pin = %d %s", a.Status, a.Body)
	}
}

// A workspace that passes to another run (a durable workspace reopened by
// a new run) is that run's: the old run's binding ends, with its
// unrecorded calls summarised, and the new run's is made. A run's
// identity in another tenant than the row's never acts for it.
func TestApi_AWorkspaceTakenByAnotherRunEndsTheOldBinding(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	if a := appAddrCall(s, appRow("ws_1", "run_p"), appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("first call = %d %s", a.Status, a.Body)
	}
	old := h.r.addrs["ws_1"].key
	// A second live run, run_q, takes the workspace.
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_q", UserID: "u1", TenantID: "tnt"})
	ctx = tools.WithRunID(ctx, "run_q")
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Path"}
		p.Workspace = tools.WorkspacePolicyValue{Read: true, App: appGrant()}
	})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path})})
	defer done()
	if a := appAddrCall(s, appRow("ws_1", "run_q"), appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("the new run's call = %d %s", a.Status, a.Body)
	}
	if got := h.r.addrs["ws_1"].key; got.RunID != "run_q" || got == old {
		t.Fatalf("the workspace's binding is %+v", got)
	}
	wantAppCode(t, "the old run's binding", h.call(old, appLs), AppBindingEnded)

	other := appRow("ws_2", "run_p")
	other.TenantID = "other"
	wantAddrCode(t, "a row of another tenant", appAddrCall(s, other, appAddrLs), http.StatusGone, AppBindingEnded)
}

// A held interactive run (parked awaiting input, or held for review) is
// still live: it keeps its binding across calls, and only its own end, the
// workspace's release or a grant change ends it.
func TestApi_HeldInteractiveRunKeepsItsBinding(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	row := appRow("ws_1", "run_p")
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("first call = %d %s", a.Status, a.Body)
	}
	k := h.r.addrs["ws_1"].key
	// The run parks: nothing ends; time passes past the rate window.
	h.clock = h.clock.Add(time.Hour)
	s.EndAppWorkspace(appRow("ws_other", "run_p"))
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call while the run is held = %d %s", a.Status, a.Body)
	}
	if got := h.r.addrs["ws_1"].key; got != k {
		t.Fatalf("the held run's binding changed: %+v, was %+v", got, k)
	}
	// Its loop ends: the binding goes with it.
	h.done()
	if _, ok := h.r.addrs["ws_1"]; ok {
		t.Fatal("the run's end left the workspace's binding")
	}
	wantAddrCode(t, "a call after the run ended", appAddrCall(s, row, appAddrLs), http.StatusServiceUnavailable, AppRunNotLive)
}

// appRunStore answers GetRun from runs and WorkspaceGet from rows; nothing
// else. onGet, when set, runs at each WorkspaceGet.
type appRunStore struct {
	store.Store
	mu    sync.Mutex
	runs  map[string]store.Run
	rows  map[string]store.WorkspaceRow
	onGet func()
	// getErr, when set, is every WorkspaceGet's answer: a store fault.
	getErr error
	// exposures are the live surfaces by workspace id, and members their
	// entries by exposure id; exposureErr, when set, answers every list.
	exposures   map[string][]store.WorkspaceExposure
	members     map[string][]store.WorkspaceExposureMember
	exposureErr error
}

func (a *appRunStore) WorkspaceExposureListByWorkspace(_ context.Context, tenant, workspaceID string) ([]store.WorkspaceExposure, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.exposureErr != nil {
		return nil, a.exposureErr
	}
	var out []store.WorkspaceExposure
	for _, e := range a.exposures[workspaceID] {
		if e.TenantID == tenant {
			out = append(out, e)
		}
	}
	return out, nil
}

func (a *appRunStore) WorkspaceExposureMemberList(_ context.Context, tenant, exposureID string) ([]store.WorkspaceExposureMember, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []store.WorkspaceExposureMember
	for _, m := range a.members[exposureID] {
		if m.TenantID == tenant {
			out = append(out, m)
		}
	}
	return out, nil
}

func (a *appRunStore) put(row store.WorkspaceRow) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rows[row.ID] = row
}

func (a *appRunStore) WorkspaceGet(_ context.Context, tenant, id string) (store.WorkspaceRow, error) {
	a.mu.Lock()
	row, ok := a.rows[id]
	hook, fault := a.onGet, a.getErr
	a.mu.Unlock()
	if hook != nil {
		hook()
	}
	if fault != nil {
		return store.WorkspaceRow{}, fault
	}
	if !ok || row.TenantID != tenant {
		return store.WorkspaceRow{}, &store.ErrNotFound{Kind: "workspace", ID: id}
	}
	return row, nil
}

func (a *appRunStore) GetRun(_ context.Context, id string) (store.Run, error) {
	r, ok := a.runs[id]
	if !ok {
		return store.Run{}, &store.ErrNotFound{Kind: "run", ID: id}
	}
	return r, nil
}

// appReplicas says which replicas are alive.
type appReplicas struct{ alive map[string]bool }

func (a *appReplicas) ListReplicas(context.Context) ([]coord.Replica, error) { return nil, nil }
func (a *appReplicas) IsReplicaAlive(_ context.Context, id string, _ time.Duration) (bool, error) {
	return a.alive[id], nil
}

// A call whose run runs on another live replica is answered with that
// replica's id alone (RFC IO Q-A); one on a dead replica, this one, an
// ended run or a run of another tenant is run_not_live.
func TestApi_WrongReplicaNamesTheLiveOwner(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	appStoreOf(s).runs = map[string]store.Run{
		"run_r2":    {ID: "run_r2", TenantID: "tnt", Status: store.RunRunning, ReplicaID: "r2"},
		"run_dead":  {ID: "run_dead", TenantID: "tnt", Status: store.RunRunning, ReplicaID: "r3"},
		"run_here":  {ID: "run_here", TenantID: "tnt", Status: store.RunRunning, ReplicaID: "r1"},
		"run_ended": {ID: "run_ended", TenantID: "tnt", Status: store.RunCompleted, ReplicaID: "r2"},
		"run_other": {ID: "run_other", TenantID: "other", Status: store.RunRunning, ReplicaID: "r2"},
	}
	s.replicaStore = &appReplicas{alive: map[string]bool{"r1": true, "r2": true}}
	a := appAddrCall(s, appRow("ws_1", "run_r2"), appAddrLs)
	if a.WrongReplica != "r2" || len(a.Body) != 0 {
		t.Fatalf("a call of a run on r2 = %+v", a)
	}
	for _, run := range []string{"run_dead", "run_here", "run_ended", "run_other", "run_unknown"} {
		wantAddrCode(t, run, appAddrCall(s, appRow("ws_1", run), appAddrLs), http.StatusServiceUnavailable, AppRunNotLive)
	}
}

// Nothing of the app address is a credential on the core's own surfaces:
// the address's secret, sent as a bearer or as the path, is refused before
// any handler. (The core never learns a secret: the worker makes it, and
// the Api stream names only the workspace.)
func TestApi_TokenOrAddressNeverABearerOnCoreSurfaces(t *testing.T) {
	s := authedTestServer(t, "the-operator-token")
	var reached bool
	mw := s.authMiddleware(passthroughHandler(&reached))
	secret := strings.Repeat("ab", 32)
	for name, req := range map[string]*http.Request{
		"secret as a bearer": func() *http.Request {
			r := httptest.NewRequest(http.MethodPost, "/v1/runs", nil)
			r.Header.Set("Authorization", "Bearer "+secret)
			return r
		}(),
		"secret as the path": httptest.NewRequest(http.MethodPost, "/"+secret+"/v1/call", strings.NewReader(appAddrLs)),
		"app path on the core": func() *http.Request {
			r := httptest.NewRequest(http.MethodGet, "/v1/self", nil)
			r.Header.Set("Authorization", "Bearer "+secret)
			return r
		}(),
	} {
		reached = false
		rec := httptest.NewRecorder()
		mw.ServeHTTP(rec, req)
		if reached || rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d, reached %v; want 401 before any handler", name, rec.Code, reached)
		}
	}
}

// The core decides every call afresh, whatever OpStart.api said when the
// process started: the switch going off, the run losing Workspace or its
// app grant, each ends a binding the address already made, at the next
// call, and the tool does not run.
func TestApi_EveryCallRechecksTheSwitchAndTheRunsGrant(t *testing.T) {
	for what, change := range map[string]func(h *appHarness){
		"the switch goes off": func(h *appHarness) { h.enabled.Store(false) },
		"the run loses Workspace": func(h *appHarness) {
			e, _ := h.r.live("run_p")
			e.live.Ctx = tools.UpdateRunPolicy(e.live.Ctx, func(p *tools.RunPolicy) { p.Tools = []string{"Path"} })
		},
		"the run loses its app grant": func(h *appHarness) {
			e, _ := h.r.live("run_p")
			e.live.Ctx = tools.UpdateRunPolicy(e.live.Ctx, func(p *tools.RunPolicy) { p.Workspace.App = nil })
		},
		"the definition drops its grant": func(h *appHarness) {
			h.defMu.Lock()
			h.defApp = nil
			h.defMu.Unlock()
		},
	} {
		t.Run(what, func(t *testing.T) {
			h := newAppHarness(t)
			s := appAddrServer(h)
			row := appRow("ws_1", "run_p")
			if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
				t.Fatalf("first call = %d %s", a.Status, a.Body)
			}
			change(h)
			a := appAddrCall(s, row, appAddrLs)
			if a.Status == http.StatusOK || h.path.ran.Load() != 1 {
				t.Fatalf("a call after %s = %d %s, ran %d", what, a.Status, a.Body, h.path.ran.Load())
			}
			self := appAddrSelf(s, row)
			if self.Status == http.StatusOK {
				t.Errorf("self after %s = %d %s", what, self.Status, self.Body)
			}
		})
	}
}

// GET /v1/self spends the binding's rate as a call does: a program cannot
// make the core read its definition without bound.
func TestApi_SelfSpendsTheBindingsRate(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	row := appRow("ws_1", "run_p")
	// The harness clock stands still: the grant's 3 per second, then none.
	for i := range 3 {
		if a := appAddrSelf(s, row); a.Status != http.StatusOK {
			t.Fatalf("self %d = %d %s", i, a.Status, a.Body)
		}
	}
	wantAddrCode(t, "self past the rate", appAddrSelf(s, row), http.StatusTooManyRequests, AppRateLimited)
	wantAddrCode(t, "a call past the rate", appAddrCall(s, row, appAddrLs), http.StatusTooManyRequests, AppRateLimited)
}

// The worker's per-address bound sits above the most a grant may allow, so
// it never cuts a binding's granted rate.
func TestApi_TheAddressBoundIsAboveTheGrantCeiling(t *testing.T) {
	if workspace.ApiMaxCallsPerS <= config.MaxAppRatePerS {
		t.Fatalf("ApiMaxCallsPerS %d is not above MaxAppRatePerS %d", workspace.ApiMaxCallsPerS, config.MaxAppRatePerS)
	}
}

// appBindingsOf is the bindings run runID holds.
func appBindingsOf(h *appHarness, runID string) int {
	e, ok := h.r.live(runID)
	if !ok {
		return 0
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.bindings)
}

// Turning workspace.app off ends a binding, not only refuses it: turned on
// again, the address still answers binding_ended until the workspace is
// released, and the run's in-process path refuses the old key too.
func TestApi_SwitchOffThenOnDoesNotReviveTheBinding(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	row := appRow("ws_1", "run_p")
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("first call = %d %s", a.Status, a.Body)
	}
	k := h.r.addrs["ws_1"].key
	h.enabled.Store(false)
	wantAddrCode(t, "a call with the switch off", appAddrCall(s, row, appAddrLs), http.StatusGone, AppBindingEnded)
	if n := appBindingsOf(h, "run_p"); n != 0 {
		t.Fatalf("the switch going off left %d bindings", n)
	}
	h.enabled.Store(true)
	wantAddrCode(t, "a call after the switch came back", appAddrCall(s, row, appAddrLs), http.StatusGone, AppBindingEnded)
	wantAddrCode(t, "self after the switch came back", appAddrSelf(s, row), http.StatusGone, AppBindingEnded)
	wantAppCode(t, "the old key in process", h.call(k, appLs), AppBindingEnded)
	if h.path.ran.Load() != 1 {
		t.Errorf("the tool ran %d times, want only the first call", h.path.ran.Load())
	}
	// Released, the workspace may be bound again.
	s.EndAppWorkspace(row)
	if a := appAddrCall(s, row, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("a call after a release = %d %s", a.Status, a.Body)
	}
}

// The in-process path ends the binding at the switch going off too.
func TestCallApp_SwitchOffEndsTheBindingForGood(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	h.enabled.Store(false)
	wantAppCode(t, "a call with the switch off", h.call(k, appLs), AppBindingEnded)
	h.enabled.Store(true)
	wantAppCode(t, "a call after the switch came back", h.call(k, appLs), AppBindingEnded)
	if h.path.ran.Load() != 0 {
		t.Error("the tool ran")
	}
}

// A call carrying a stale row (run A's, read before the workspace passed to
// run B) never ends B's newer binding: the row read now names B, so the
// stale call is refused and B's program keeps calling.
func TestApi_AStaleRowNeverEndsAnotherRunsNewerBinding(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_q", UserID: "u1", TenantID: "tnt"})
	ctx = tools.WithRunID(ctx, "run_q")
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Path"}
		p.Workspace = tools.WorkspacePolicyValue{Read: true, App: appGrant()}
	})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path})})
	defer done()
	b := appRow("ws_1", "run_q")
	if a := appAddrCall(s, b, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("run_q's call = %d %s", a.Status, a.Body)
	}
	newer := h.r.addrs["ws_1"].key
	// The dispatcher's read named run_p; the store says run_q.
	stale := appRow("ws_1", "run_p")
	a := s.ServeAppAddress(context.Background(), stale, workspace.ApiCallCall, []byte(appAddrLs))
	wantAddrCode(t, "a stale row's call", a, http.StatusGone, AppBindingEnded)
	if got := h.r.addrs["ws_1"].key; got != newer {
		t.Fatalf("the workspace's binding is %+v, want run_q's %+v", got, newer)
	}
	if n := appBindingsOf(h, "run_q"); n != 1 {
		t.Fatalf("run_q holds %d bindings, want its one", n)
	}
	if n := appBindingsOf(h, "run_p"); n != 0 {
		t.Fatalf("the stale call left run_p %d bindings", n)
	}
	h.clock = h.clock.Add(time.Second)
	if a := appAddrCall(s, b, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("run_q's next call = %d %s", a.Status, a.Body)
	}
}

// A late end for the run that held the workspace before (a lost unpin
// CAS, a slow park) never ends the binding of the run that holds it now.
func TestApi_ALateEndForTheOldRunKeepsTheNewRunsBinding(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_q", UserID: "u1", TenantID: "tnt"})
	ctx = tools.WithRunID(ctx, "run_q")
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Path"}
		p.Workspace = tools.WorkspacePolicyValue{Read: true, App: appGrant()}
	})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path})})
	defer done()
	b := appRow("ws_1", "run_q")
	if a := appAddrCall(s, b, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("run_q's call = %d %s", a.Status, a.Body)
	}
	s.EndAppWorkspace(appRow("ws_1", "run_p"))
	if n := appBindingsOf(h, "run_q"); n != 1 {
		t.Fatalf("run_p's late end left run_q %d bindings, want its one", n)
	}
	h.clock = h.clock.Add(time.Second)
	if a := appAddrCall(s, b, appAddrLs); a.Status != http.StatusOK {
		t.Fatalf("run_q's call after run_p's late end = %d %s", a.Status, a.Body)
	}
	s.EndAppWorkspace(b)
	if n := appBindingsOf(h, "run_q"); n != 0 {
		t.Fatalf("run_q's own end left %d bindings", n)
	}
}

// A store fault while a call re-reads its workspace answers run_not_live,
// which the program may try again, never binding_ended, which reads as
// for good; and it binds nothing.
func TestApi_AStoreFaultAtTheReReadIsRunNotLive(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	st := appStoreOf(s)
	b := appRow("ws_1", "run_p")
	st.put(b)
	st.mu.Lock()
	st.getErr = errors.New("database is locked")
	st.mu.Unlock()
	a := s.ServeAppAddress(context.Background(), b, workspace.ApiCallCall, []byte(appAddrLs))
	wantAddrCode(t, "a call whose re-read faults", a, http.StatusServiceUnavailable, AppRunNotLive)
	if n := appBindingsOf(h, "run_p"); n != 0 {
		t.Fatalf("a faulted re-read left %d bindings", n)
	}
	st.mu.Lock()
	st.getErr = nil
	st.mu.Unlock()
	if a := s.ServeAppAddress(context.Background(), b, workspace.ApiCallCall, []byte(appAddrLs)); a.Status != http.StatusOK {
		t.Fatalf("the call once the store answers = %d %s", a.Status, a.Body)
	}
}

// A bind racing the workspace's release leaves no binding behind: the
// release ends it whichever comes first, so nothing dead counts toward the
// run's bound.
func TestApi_ABindRacingAReleaseLeavesNoBinding(t *testing.T) {
	h := newAppHarness(t)
	s := appAddrServer(h)
	st := appStoreOf(s)
	row := appRow("ws_1", "run_p")
	// Released before the bind: the dispatcher read a ready row, the store
	// has moved it, and the release's end already ran.
	moved := row
	moved.State = store.WorkspaceReleasing
	st.put(moved)
	s.EndAppWorkspace(row)
	wantAddrCode(t, "a call on a row released before its bind", s.ServeAppAddress(context.Background(), row, workspace.ApiCallCall, []byte(appAddrLs)), http.StatusGone, AppBindingEnded)
	if n := appBindingsOf(h, "run_p"); n != 0 {
		t.Fatalf("a bind after the release left %d bindings", n)
	}
	// Released while it binds: the release ends the workspace's binding
	// as the bind reads the row again.
	st.put(row)
	var once sync.Once
	st.onGet = func() { once.Do(func() { s.EndAppWorkspace(row) }) }
	a := s.ServeAppAddress(context.Background(), row, workspace.ApiCallCall, []byte(appAddrLs))
	st.onGet = nil
	if a.Status == http.StatusOK {
		t.Fatalf("a call whose bind raced the release = %d %s", a.Status, a.Body)
	}
	if n := appBindingsOf(h, "run_p"); n != 0 {
		t.Fatalf("a bind racing the release left %d bindings", n)
	}
	if _, ok := h.r.addrs["ws_1"]; ok {
		t.Fatal("a bind racing the release left the workspace's record")
	}
	// Concurrently, many times: no binding outlives a release.
	for i := range 100 {
		st.put(row)
		h.clock = h.clock.Add(time.Second)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_ = s.ServeAppAddress(context.Background(), row, workspace.ApiCallCall, []byte(appAddrLs))
		}()
		go func() {
			defer wg.Done()
			st.put(moved)
			s.EndAppWorkspace(moved)
		}()
		wg.Wait()
		if n := appBindingsOf(h, "run_p"); n != 0 {
			t.Fatalf("iteration %d: %d bindings outlived the release", i, n)
		}
	}
}

// workspace.app.allow_host_engine is turned on only at boot, where it is
// checked against the live stored tokens (CheckWorkspaceAppHostEngine): a
// reload that turns it on, which config load checks with no stored tokens,
// is not applied, so an install where several people sign in never serves
// a host worker's address after a reload. The reload says so. A reload
// turning it off applies.
func TestReload_AllowHostEngineTurnsOnOnlyAtBoot(t *testing.T) {
	boot := baselineCfg()
	boot.Workspace.App.Enabled = true
	s := &Server{cfgHolder: config.NewHolder(boot)}
	s.SetAppHostEngineAtBoot(boot.Workspace.App.AllowHostEngine)
	if s.AppAllowsHostEngine() {
		t.Fatal("allowed at boot without the opt-in")
	}
	cand := baselineCfg()
	cand.Workspace.App.Enabled = true
	cand.Workspace.App.AllowHostEngine = true
	s.SetConfigReloader(func() (*config.Config, error) { return cand, nil })
	res, err := s.ReloadConfig(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	if s.AppAllowsHostEngine() {
		t.Fatal("a reload turned allow_host_engine on")
	}
	warned := false
	for _, w := range res.Warnings {
		warned = warned || strings.Contains(w, "allow_host_engine")
	}
	if !warned {
		t.Errorf("the reload did not say allow_host_engine waits for a restart: %v", res.Warnings)
	}
	// A reload turning it off applies at once.
	s2 := &Server{cfgHolder: config.NewHolder(cand)}
	s2.SetAppHostEngineAtBoot(true)
	if !s2.AppAllowsHostEngine() {
		t.Fatal("not allowed with the opt-in at boot")
	}
	off := baselineCfg()
	off.Workspace.App.Enabled = true
	s2.SetConfigReloader(func() (*config.Config, error) { return off, nil })
	if _, err := s2.ReloadConfig(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if s2.AppAllowsHostEngine() {
		t.Error("still allowed after a reload turned allow_host_engine off")
	}
}

// With allow_host_engine on and one person (one live stored token, no
// config credential), a reload that adds a config credential is refused
// (a dry run too): config load counts no stored tokens, so only the live
// count shows that two people could then sign in while the host engine's
// address stays offered.
func TestReload_AddingAPrincipalBesideAStoredTokenIsRefusedWithAllowHostEngine(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	s.cfg().Workspace.Mode = config.WorkspaceModeRemote
	s.cfg().Workspace.App = config.WorkspaceAppConfig{Enabled: true, AllowHostEngine: true}
	seedToken(t, st, "tok-alice", "acme", "alice", []string{"runs:read"}, time.Time{})
	s.SetAppHostEngineAtBoot(true)
	cand := &config.Config{}
	cand.Env.AuthToken = "legacy-x"
	cand.Env.ListenAddr = s.cfg().Env.ListenAddr
	cand.Env.OperatorTokenPepper = testTokenPepper
	cand.Workspace.Mode = config.WorkspaceModeRemote
	cand.Workspace.App = config.WorkspaceAppConfig{Enabled: true, AllowHostEngine: true}
	s.SetConfigReloader(func() (*config.Config, error) { return cand, nil })
	for _, dry := range []bool{true, false} {
		_, err := s.ReloadConfig(context.Background(), dry)
		if !errors.Is(err, config.ErrReloadInvalid) || !strings.Contains(err.Error(), "allow_host_engine") {
			t.Fatalf("reload (dry=%v) = %v, want ErrReloadInvalid naming allow_host_engine", dry, err)
		}
	}
	if s.cfg().Env.AuthToken != "" {
		t.Fatal("the refused reload was applied")
	}
	// Without the opt-in the same reload applies.
	cand.Workspace.App.AllowHostEngine = false
	if _, err := s.ReloadConfig(context.Background(), false); err != nil {
		t.Fatalf("reload without allow_host_engine = %v", err)
	}
	if s.AppAllowsHostEngine() {
		t.Fatal("allowed after a reload turned it off")
	}
}

// A reload adding a config credential and a mint adding a stored token,
// run together under allow_host_engine, never both pass: each would count
// one person alone. The reload takes the mint's posture lock around its
// count, check and swap, so it counts the token the mint stores.
func TestReload_ARaceWithAMintUnderAllowHostEngineIsRefused(t *testing.T) {
	s, st := tokenAuthServer(t, "")
	s.cfg().Workspace.Mode = config.WorkspaceModeRemote
	s.cfg().Workspace.App = config.WorkspaceAppConfig{Enabled: true, AllowHostEngine: true}
	s.SetAppHostEngineAtBoot(true)
	cand := &config.Config{}
	cand.Env.AuthToken = "legacy-x"
	cand.Env.ListenAddr = s.cfg().Env.ListenAddr
	cand.Env.OperatorTokenPepper = testTokenPepper
	cand.Workspace.Mode = config.WorkspaceModeRemote
	cand.Workspace.App = config.WorkspaceAppConfig{Enabled: true, AllowHostEngine: true}
	s.SetConfigReloader(func() (*config.Config, error) { return cand, nil })

	// A mint holds the guard: it has counted one person (its own token).
	release, err := s.AuditStreamMintGuard(context.Background(), "acme", "alice")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := s.ReloadConfig(context.Background(), false)
		done <- err
	}()
	// Without the lock the reload finishes here, having counted no token.
	finished := false
	select {
	case err = <-done:
		finished = true
	case <-time.After(200 * time.Millisecond):
	}
	seedToken(t, st, "tok-alice", "acme", "alice", []string{"runs:read"}, time.Time{})
	release()
	if !finished {
		err = <-done
	}
	if !errors.Is(err, config.ErrReloadInvalid) || !strings.Contains(err.Error(), "allow_host_engine") {
		t.Fatalf("a reload racing a mint = %v, want ErrReloadInvalid naming allow_host_engine", err)
	}
	if s.cfg().Env.AuthToken != "" {
		t.Fatal("the reload racing the mint was applied")
	}
}
