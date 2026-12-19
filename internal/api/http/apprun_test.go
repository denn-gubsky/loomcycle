package http

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IO PR2: the live-run registry and the in-process app call path.

// appFakeTool is a builtin a program calls: it records its calls, and may
// hold each until release is closed.
type appFakeTool struct {
	name    string
	ran     atomic.Int32
	release chan struct{}
}

func (a *appFakeTool) Name() string                 { return a.name }
func (a *appFakeTool) Description() string          { return "" }
func (a *appFakeTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a *appFakeTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	a.ran.Add(1)
	if a.release != nil {
		select {
		case <-a.release:
		case <-ctx.Done():
			return tools.Result{Text: "cancelled", IsError: true}, nil
		}
	}
	return tools.Result{Text: `{"ok":true}`}, nil
}

// appHarness is a registry with one live run of agent "prog", holding
// Workspace and Path, with an app grant of Path ls in scope tenant.
type appHarness struct {
	r       *appRuns
	path    *appFakeTool
	enabled atomic.Bool
	// allowShared is the operator's workspace.app.allow_shared.
	allowShared atomic.Bool
	maxIn       int
	defMu       sync.Mutex
	defApp      *config.AgentWorkspaceApp
	defErr      error
	holds       bool
	clock       time.Time
	runCtx      context.Context
	end         context.CancelFunc
	done        func()
}

func appGrant() *config.AgentWorkspaceApp {
	return &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"tenant"}, RatePerS: 3}
}

func newAppHarness(t *testing.T) *appHarness {
	t.Helper()
	h := &appHarness{path: &appFakeTool{name: "Path"}, maxIn: 1 << 20, defApp: appGrant(), holds: true, clock: time.Unix(1000, 0)}
	h.enabled.Store(true)
	h.r = newAppRuns(h.enabled.Load, func() int { return h.maxIn }, func(loop.LiveRun) (*config.AgentWorkspaceApp, bool, error) {
		h.defMu.Lock()
		defer h.defMu.Unlock()
		return h.defApp.Clone(), h.holds, h.defErr
	})
	h.r.now = func() time.Time { return h.clock }
	// No surface of the harness's workspaces is shared unless a test says.
	h.r.surfaceShared = func(context.Context, string, string) (bool, error) { return false, nil }
	// workspace.app.allow_shared is off, as by default; a test turns it on.
	h.r.allowShared = h.allowShared.Load
	// The agent id differs from the run id: the registry files a run by its
	// run id, which a binding names.
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "a_prog", UserID: "u1", TenantID: "tnt"})
	ctx = tools.WithRunID(ctx, "run_p")
	ctx = tools.UpdateRunPolicy(ctx, func(p *tools.RunPolicy) {
		p.Tools = []string{"Workspace", "Path"}
		p.Workspace = tools.WorkspacePolicyValue{Read: true, App: appGrant()}
	})
	h.runCtx, h.end = context.WithCancel(ctx)
	t.Cleanup(h.end)
	h.done = h.r.register(loop.LiveRun{Ctx: h.runCtx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path})})
	return h
}

func (h *appHarness) bind(t *testing.T) AppBindingKey {
	t.Helper()
	k, err := h.r.bind("run_p", "ws_1", "w")
	if err != nil {
		t.Fatalf("bind: %v", err)
	}
	return k
}

const appLs = `{"op":"ls","path":"/","scope":"tenant"}`

func (h *appHarness) call(k AppBindingKey, input string) tools.Result {
	return h.r.call(context.Background(), k, "Path", json.RawMessage(input))
}

func appResultCode(r tools.Result) string {
	var b struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal([]byte(r.Text), &b)
	return b.Code
}

func wantAppCode(t *testing.T, what string, r tools.Result, code string) {
	t.Helper()
	if !r.IsError || appResultCode(r) != code {
		t.Errorf("%s = %+v, want refused %s", what, r, code)
	}
}

func TestCallApp_AGrantedCallRunsInTheLiveRun(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	if r := h.call(k, appLs); r.IsError || h.path.ran.Load() != 1 {
		t.Fatalf("a granted call = %+v, ran %d", r, h.path.ran.Load())
	}
	wantAppCode(t, "an op outside the grant", h.call(k, `{"op":"rm","path":"/x","scope":"tenant"}`), appgrant.RefuseOpNotGranted)
	if h.path.ran.Load() != 1 {
		t.Error("a refused call ran the tool")
	}
}

func TestCallApp_RunNotLiveIsRefused(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	wantAppCode(t, "a call to another run", h.r.call(context.Background(), AppBindingKey{WorkspaceID: "ws_1", RunID: "run_other", Gen: k.Gen}, "Path", json.RawMessage(appLs)), AppRunNotLive)
	h.done()
	wantAppCode(t, "a call after the loop exited", h.call(k, appLs), AppRunNotLive)
	if _, err := h.r.bind("run_p", "ws_1", "w"); AppRefusalCode(err) != AppRunNotLive {
		t.Errorf("bind after the loop exited: %v", err)
	}
	if h.path.ran.Load() != 0 {
		t.Error("the tool ran")
	}
}

func TestCallApp_GrantChangedEndsTheBinding(t *testing.T) {
	for what, change := range map[string]func(h *appHarness){
		"the definition's grant":         func(h *appHarness) { h.defApp.Tools["Path"] = []string{"ls", "cat"} },
		"the definition drops Workspace": func(h *appHarness) { h.holds = false },
		"the definition cannot be read":  func(h *appHarness) { h.defErr = errors.New("store down") },
	} {
		t.Run(what, func(t *testing.T) {
			h := newAppHarness(t)
			k := h.bind(t)
			h.defMu.Lock()
			change(h)
			h.defMu.Unlock()
			wantAppCode(t, "a call after the change", h.call(k, appLs), AppBindingEnded)
			// Ended for good: changing back does not bring the binding back.
			h.defMu.Lock()
			h.defApp, h.holds, h.defErr = appGrant(), true, nil
			h.defMu.Unlock()
			wantAppCode(t, "a call after changing back", h.call(k, appLs), AppBindingEnded)
			if h.path.ran.Load() != 0 {
				t.Error("the tool ran")
			}
		})
	}
	// The run's own grant changing (a policy holder updated mid-run) ends it too.
	h := newAppHarness(t)
	k := h.bind(t)
	e, _ := h.r.live("run_p")
	e.live.Ctx = tools.UpdateRunPolicy(e.live.Ctx, func(p *tools.RunPolicy) { p.Tools = []string{"Path"} })
	wantAppCode(t, "a call after the run lost Workspace", h.call(k, appLs), AppBindingEnded)
}

func TestCallApp_SwitchOffRefuses(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	h.enabled.Store(false)
	wantAppCode(t, "a call with the switch off", h.call(k, appLs), AppBindingEnded)
	if _, err := h.r.bind("run_p", "ws_2", "w"); AppRefusalCode(err) != AppBindingEnded {
		t.Errorf("bind with the switch off: %v", err)
	}
	if h.path.ran.Load() != 0 {
		t.Error("the tool ran")
	}
}

func TestCallApp_RateIsTheGrantsPerSecond(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	for i := range 3 {
		if r := h.call(k, appLs); r.IsError {
			t.Fatalf("call %d within the rate: %s", i, r.Text)
		}
	}
	wantAppCode(t, "the fourth call in the same second", h.call(k, appLs), AppRateLimited)
	h.clock = h.clock.Add(time.Second)
	if r := h.call(k, appLs); r.IsError {
		t.Errorf("a call a second later: %s", r.Text)
	}
	// Bindings are counted apart.
	if r := h.call(h.bind(t), appLs); r.IsError {
		t.Errorf("another binding's call: %s", r.Text)
	}
}

func TestCallApp_ConcurrentCallsAreCapped(t *testing.T) {
	h := newAppHarness(t)
	h.defApp.RatePerS = 100
	h.r.runs["run_p"].live.Ctx = tools.UpdateRunPolicy(h.runCtx, func(p *tools.RunPolicy) {
		p.Workspace.App = h.defApp.Clone()
	})
	k := h.bind(t)
	h.path.release = make(chan struct{})
	var wg sync.WaitGroup
	for range appMaxConcurrentCalls {
		wg.Go(func() { _ = h.call(k, appLs) })
	}
	for deadline := time.Now().Add(5 * time.Second); h.path.ran.Load() < appMaxConcurrentCalls; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d of %d calls under the cap started", h.path.ran.Load(), appMaxConcurrentCalls)
		}
	}
	// Over the cap the call is refused at once; one that ran instead would
	// wait on release, so it is given a deadline rather than hang the test.
	over := make(chan tools.Result, 1)
	go func() { over <- h.call(k, appLs) }()
	select {
	case r := <-over:
		wantAppCode(t, "a call over the concurrent cap", r, AppRateLimited)
	case <-time.After(5 * time.Second):
		t.Error("a call over the concurrent cap ran instead of being refused")
	}
	close(h.path.release)
	wg.Wait()
	if r := h.call(k, appLs); r.IsError {
		t.Errorf("a call once the others finished: %s", r.Text)
	}
}

func TestCallApp_InputOverTheBoundIsRefused(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	h.maxIn = len(appLs) - 1
	wantAppCode(t, "an input over the bound", h.call(k, appLs), AppTooLarge)
	if h.path.ran.Load() != 0 {
		t.Error("the tool ran")
	}
}

// The bound is 1 MiB, or the run-ingest cap when that is smaller.
func TestCallApp_InputBoundIsAtMostTheRunIngestCap(t *testing.T) {
	s := &Server{cfgHolder: config.NewHolder(&config.Config{})}
	if got := s.appMaxRequest(); got != appMaxRequestBytes {
		t.Errorf("default bound = %d, want %d", got, appMaxRequestBytes)
	}
	c := &config.Config{}
	c.Env.MaxRequestBytes = 4096
	s = &Server{cfgHolder: config.NewHolder(c)}
	if got := s.appMaxRequest(); got != 4096 {
		t.Errorf("bound under a 4096-byte ingest cap = %d", got)
	}
}

// The transport's ctx ending cancels a call it is running; the run ending does too.
func TestCallApp_RunOrCallerEndingCancelsTheCall(t *testing.T) {
	for what, end := range map[string]func(h *appHarness, cancelCaller context.CancelFunc){
		"the caller went away": func(_ *appHarness, c context.CancelFunc) { c() },
		"the run ended":        func(h *appHarness, _ context.CancelFunc) { h.end() },
	} {
		t.Run(what, func(t *testing.T) {
			h := newAppHarness(t)
			k := h.bind(t)
			h.path.release = make(chan struct{})
			defer close(h.path.release)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			got := make(chan tools.Result, 1)
			go func() { got <- h.r.call(ctx, k, "Path", json.RawMessage(appLs)) }()
			for h.path.ran.Load() < 1 {
				time.Sleep(time.Millisecond)
			}
			end(h, cancel)
			select {
			case r := <-got:
				if !r.IsError || r.Text != "cancelled" {
					t.Errorf("the call = %+v, want it cancelled", r)
				}
			case <-time.After(5 * time.Second):
				t.Error("the call was not cancelled")
			}
		})
	}
}

// Every run this server starts is lent to the registry while its loop runs
// and withdrawn when it exits: no file of the package calls loop.Run but
// runLoop, and a run and its sub-agent are each registered while running
// and gone once they end.
func TestRegistry_DeregistersAtLoopExitOnEveryRunPath(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	direct := regexp.MustCompile(`\bloop\.Run\(`)
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		n := len(direct.FindAllIndex(b, -1))
		if f == "apprun.go" {
			n-- // runLoop itself
		}
		if n != 0 {
			t.Errorf("%s calls loop.Run directly %d time(s); call s.runLoop so the run is lent to the live-run registry", f, n)
		}
	}

	var srv *Server
	var mu sync.Mutex
	var seen []string
	probe := &probeTool{run: func(ctx context.Context) {
		id := tools.RunID(ctx)
		if id == "" || id == tools.RunIdentity(ctx).AgentID {
			t.Errorf("the probe's run id %q is empty or equals its agent id: the census would not tell them apart", id)
		}
		e, ok := srv.appRuns.live(id)
		mu.Lock()
		defer mu.Unlock()
		if ok && e.live.Dispatcher != nil {
			seen = append(seen, id)
		}
	}}
	call := func(id, name, input string) []providers.Event {
		return []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: id, Name: name, Input: json.RawMessage(input)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}
	}
	end := []providers.Event{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}}
	prov := &scriptedProvider{scripts: [][]providers.Event{
		call("tu_1", "Probe", `{}`),
		call("tu_2", "Agent", `{"name":"child","prompt":"probe"}`),
		call("tu_3", "Probe", `{}`),
		end, // child
		end, // parent
	}}
	cfg := &config.Config{
		Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"},
		Agents: map[string]config.AgentDef{
			"parent": {Model: "stub-model", Tools: []string{"Probe", "Agent"}, SystemPrompt: "p"},
			"child":  {Model: "stub-model", Tools: []string{"Probe"}, SystemPrompt: "c"},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 4, MaxQueueDepth: 4},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "apprun.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv = New(cfg, &stubResolver{p: prov}, []tools.Tool{probe}, concurrency.New(4, 4, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"parent","segments":[{"role":"user","content":[{"type":"trusted-text","text":"start"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(body), "event: done") {
		t.Fatalf("run did not finish:\n%s", body)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] == seen[1] || slices.Contains(seen, "") {
		t.Errorf("runs found live while running = %v, want the parent and its sub-agent", seen)
	}
	srv.appRuns.mu.Lock()
	left := len(srv.appRuns.runs)
	srv.appRuns.mu.Unlock()
	if left != 0 {
		t.Errorf("%d run(s) still registered after the runs ended", left)
	}
}

type probeTool struct{ run func(context.Context) }

func (p *probeTool) Name() string                 { return "Probe" }
func (p *probeTool) Description() string          { return "probe" }
func (p *probeTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (p *probeTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	p.run(ctx)
	return tools.Result{Text: "ok"}, nil
}

// The definition read a binding is compared with: the agent's app grant as
// written, and whether its tools grant Workspace (a removal or a missing
// listing is not holding it; an unknown agent is an error).
func TestAppDefGrant_ReadsTheAgentsGrantAndWorkspace(t *testing.T) {
	app := appGrant()
	cfg := &config.Config{Agents: map[string]config.AgentDef{
		"prog":    {Tools: []string{"Workspace", "Path"}, Workspace: &config.AgentWorkspace{App: app}},
		"removed": {Tools: []string{"*", "-Workspace"}, Workspace: &config.AgentWorkspace{App: app}},
		"plain":   {Tools: []string{"Path"}},
	}}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "def.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv := New(cfg, &stubResolver{}, nil, concurrency.New(1, 1, time.Second), st)
	live := func(name string) loop.LiveRun {
		return loop.LiveRun{Ctx: tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{AgentID: "r"}), AgentName: name}
	}
	if got, holds, err := srv.appDefGrant(live("prog")); err != nil || !holds || !sameAppGrant(got, app) {
		t.Errorf("prog = %+v %v %v", got, holds, err)
	}
	if _, holds, err := srv.appDefGrant(live("removed")); err != nil || holds {
		t.Errorf("removed Workspace: holds %v, err %v", holds, err)
	}
	if got, holds, err := srv.appDefGrant(live("plain")); err != nil || holds || got != nil {
		t.Errorf("plain = %+v %v %v", got, holds, err)
	}
	if _, _, err := srv.appDefGrant(live("gone")); err == nil {
		t.Error("an unknown agent read without an error")
	}
}

// appSlowTool holds each call until its ctx ends, then takes a while more to
// return, as a tool unwinding a cancelled write does; panics when asked.
type appSlowTool struct {
	name     string
	started  chan struct{}
	unwind   time.Duration
	panics   bool
	returned atomic.Int64 // unix nanos the call returned
}

func (a *appSlowTool) Name() string                 { return a.name }
func (a *appSlowTool) Description() string          { return "" }
func (a *appSlowTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a *appSlowTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	if a.panics {
		panic("tool broke")
	}
	close(a.started)
	<-ctx.Done()
	time.Sleep(a.unwind)
	a.returned.Store(time.Now().UnixNano())
	return tools.Result{Text: "cancelled", IsError: true}, nil
}

// registerSlow registers a run whose Path tool is slow, with an emit sink.
func (h *appHarness) registerSlow(slow *appSlowTool, sink func(providers.Event)) func() {
	return h.r.register(loop.LiveRun{Ctx: h.runCtx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{slow}), Emit: sink})
}

// The run ending cancels a program's call held in its tool, waits for the
// call to return, and lets nothing the call emits reach the run after.
func TestRegistry_RunEndDrainsItsProgramsCalls(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	slow := &appSlowTool{name: "Path", started: make(chan struct{}), unwind: 50 * time.Millisecond}
	var emitted atomic.Int32
	done := h.registerSlow(slow, func(providers.Event) { emitted.Add(1) })
	e, _ := h.r.live("run_p")
	k := h.bind(t)
	got := make(chan tools.Result, 1)
	go func() { got <- h.call(k, appLs) }()
	select {
	case <-slow.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the call never reached its tool")
	}
	done()
	ended := time.Now().UnixNano()
	if r := slow.returned.Load(); r == 0 || r > ended {
		t.Errorf("done returned before the call it cancelled did (call returned %d, done %d)", r, ended)
	}
	select {
	case r := <-got:
		if !r.IsError {
			t.Errorf("the drained call = %+v, want it cancelled", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the call never answered")
	}
	before := emitted.Load()
	e.live.Emit(providers.Event{Type: providers.EventText, Text: "late"})
	if emitted.Load() != before {
		t.Error("an emit after the run ended reached the run")
	}
	wantAppCode(t, "a call after the run ended", h.call(k, appLs), AppRunNotLive)
}

// A run's end waits for its programs' calls only so long: a call that
// ignores its cancellation does not hold the run's exit.
func TestRegistry_RunEndDrainIsBounded(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	h.r.drain = 20 * time.Millisecond
	slow := &appSlowTool{name: "Path", started: make(chan struct{}), unwind: 2 * time.Second}
	done := h.registerSlow(slow, nil)
	k := h.bind(t)
	go func() { _ = h.call(k, appLs) }()
	<-slow.started
	start := time.Now()
	done()
	if took := time.Since(start); took > time.Second {
		t.Errorf("the run's end waited %v for a call that ignores cancellation", took)
	}
}

// A panic on the app path outside the tool's own guard (the dispatcher
// recovers a tool's panic itself) is the call's error, not the server's: a
// call runs on the transport's goroutine, where no loop recovers it. A nil
// dispatcher stands in for a hook that breaks; one in the tool is answered
// by the dispatcher as a model's call is.
func TestCallApp_APanicOnTheAppPathIsTheCallsError(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	h.r.runs["run_p"].live.Dispatcher = nil
	wantAppCode(t, "a call whose path panics", h.call(k, appLs), AppCallFailed)

	h = newAppHarness(t)
	h.done()
	h.registerSlow(&appSlowTool{name: "Path", started: make(chan struct{}), panics: true}, nil)
	if r := h.call(h.bind(t), appLs); !r.IsError || !strings.HasPrefix(r.Text, "tool_panicked") {
		t.Errorf("a call whose tool panics = %+v, want the dispatcher's tool_panicked", r)
	}
}

// A call the concurrency cap refuses spends none of the binding's rate.
func TestCallApp_ACallOverTheConcurrentCapSpendsNoRate(t *testing.T) {
	h := newAppHarness(t)
	k := h.bind(t)
	h.path.release = make(chan struct{})
	b := h.r.runs["run_p"].bindings[k.Gen]
	for range appMaxConcurrentCalls {
		b.inflight <- struct{}{} // the cap, held
	}
	for range 10 {
		wantAppCode(t, "a call over the concurrent cap", h.call(k, appLs), AppRateLimited)
	}
	for range appMaxConcurrentCalls {
		<-b.inflight
	}
	close(h.path.release)
	// The bucket is still full: rate (3) calls in the same instant pass.
	for i := range 3 {
		if r := h.call(k, appLs); r.IsError {
			t.Fatalf("call %d after the refused ones: %s", i, r.Text)
		}
	}
}

// A run's bindings are bounded.
func TestBind_ARunsBindingsAreCapped(t *testing.T) {
	h := newAppHarness(t)
	for range appMaxBindings {
		h.bind(t)
	}
	if _, err := h.r.bind("run_p", "ws_x", "x"); AppRefusalCode(err) != AppTooManyBindings {
		t.Errorf("binding %d = %v, want %s", appMaxBindings+1, err, AppTooManyBindings)
	}
}

// A call that would spend the model budget is refused until the binding
// counts it (RFC IO PR8), even with a model_budget granted.
func TestCallApp_AModelCallIsRefusedUntilTheBudgetIsCounted(t *testing.T) {
	h := newAppHarness(t)
	app := &config.AgentWorkspaceApp{Tools: map[string][]string{"Decision": {"call"}}, Scopes: []string{"tenant"}, RatePerS: 3,
		ModelBudget: &config.AppModelBudget{Tokens: 1000}}
	h.defApp = app
	h.r.runs["run_p"].live.Ctx = tools.UpdateRunPolicy(h.runCtx, func(p *tools.RunPolicy) {
		p.Tools = append(p.Tools, "Decision")
		p.Workspace.App = app.Clone()
	})
	k := h.bind(t)
	wantAppCode(t, "a Decision call", h.r.call(context.Background(), k, "Decision", json.RawMessage(`{"model":"m","questions":[]}`)), AppModelUnavailable)
}

// appLateEmitter holds its call until cancelled, then outlives the drain and
// emits through the ctx's emitter, as File copy and OCR do.
type appLateEmitter struct {
	started, emitted chan struct{}
	late             time.Duration
}

func (a *appLateEmitter) Name() string                 { return "Path" }
func (a *appLateEmitter) Description() string          { return "" }
func (a *appLateEmitter) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a *appLateEmitter) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	tools.EventEmitter(ctx)(providers.Event{Type: providers.EventText, Text: "while live"})
	close(a.started)
	<-ctx.Done()
	time.Sleep(a.late)
	tools.EventEmitter(ctx)(providers.Event{Type: providers.EventText, Text: "after the end"})
	close(a.emitted)
	return tools.Result{Text: "late", IsError: true}, nil
}

// A call that outlives the drain and emits through the ctx's emitter: the
// event is dropped, as one sent through the run's emit is.
func TestRegistry_ACtxEmitAfterTheDrainIsDropped(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	h.r.drain = 10 * time.Millisecond
	var mu sync.Mutex
	var got []string
	ctx := tools.WithEventEmitter(h.runCtx, func(ev providers.Event) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, ev.Text)
	})
	tool := &appLateEmitter{started: make(chan struct{}), emitted: make(chan struct{}), late: 100 * time.Millisecond}
	done := h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{tool})})
	k := h.bind(t)
	go func() { _ = h.call(k, appLs) }()
	<-tool.started
	done()
	select {
	case <-tool.emitted:
	case <-time.After(5 * time.Second):
		t.Fatal("the late call never emitted")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "while live" {
		t.Errorf("events reaching the run = %q, want only the one sent while it was live", got)
	}
}
