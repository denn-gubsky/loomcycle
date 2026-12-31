package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/retentionmode"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC IO PR3: a program's call is recorded in its run's transcript, and one
// that may write is audited with transport app.

// appEchoTool answers with its own input, so a secret in the input is in
// the result too.
type appEchoTool struct{ name string }

func (a appEchoTool) Name() string               { return a.name }
func (appEchoTool) Description() string          { return "" }
func (appEchoTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (appEchoTool) Execute(_ context.Context, in json.RawMessage) (tools.Result, error) {
	return tools.Result{Text: string(in)}, nil
}

// appProgramRun is what runAppProgram saw: the live stream, the call's
// result, and the run's app_call rows as stored and decoded.
type appProgramRun struct {
	body    string
	res     tools.Result
	payload []string
	calls   []providers.AppCallInfo
}

// runAppProgram runs agent "prog" through POST /v1/runs, whose one tool call
// binds a workspace and makes one program call of tool (an echo) with input,
// under a grant of tool's ops. The server masks secrets (F32).
func runAppProgram(t *testing.T, tool string, ops []string, input string) appProgramRun {
	t.Helper()
	var srv *Server
	var out appProgramRun
	var callErr error
	var runID string
	probe := &probeTool{run: func(ctx context.Context) {
		runID = tools.RunID(ctx)
		k, err := srv.BindApp(runID, "ws_1", "w")
		if err != nil {
			callErr = err
			return
		}
		out.res = srv.CallApp(context.Background(), k, tool, json.RawMessage(input))
	}}
	prov := &scriptedProvider{scripts: [][]providers.Event{
		{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_1", Name: "Probe", Input: json.RawMessage(`{}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		},
		{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}},
	}}
	app := &config.AgentWorkspaceApp{Tools: map[string][]string{tool: ops}, Scopes: []string{"tenant"}, RatePerS: 3}
	cfg := &config.Config{
		Defaults:  config.Defaults{Provider: "scripted", Model: "stub-model"},
		Workspace: config.WorkspaceConfig{App: config.WorkspaceAppConfig{Enabled: true}},
		Agents: map[string]config.AgentDef{
			"prog": {Model: "stub-model", Tools: []string{"Probe", "Workspace", tool}, SystemPrompt: "p",
				Workspace: &config.AgentWorkspace{Open: true, App: app}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 2, MaxQueueDepth: 2},
		Env:         config.Env{RedactSecrets: true},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "appcall.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv = New(cfg, &stubResolver{p: prov}, []tools.Tool{probe, appEchoTool{name: tool}, &appFakeTool{name: "Workspace"}}, concurrency.New(2, 2, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"prog","segments":[{"role":"user","content":[{"type":"trusted-text","text":"start"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	out.body = string(b)
	if callErr != nil || out.res.IsError {
		t.Fatalf("the program's call: bind %v, result %+v", callErr, out.res)
	}
	evs, err := st.GetRunEventsSince(context.Background(), runID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type != string(providers.EventAppCall) {
			continue
		}
		var pe providers.Event
		if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.AppCall == nil {
			t.Fatalf("app_call row %s: %v", ev.Payload, err)
		}
		out.payload = append(out.payload, string(ev.Payload))
		out.calls = append(out.calls, *pe.AppCall)
	}
	return out
}

// A program's call made while its run runs is an app_call row in the run's
// transcript: the tool, the op, the outcome and the sizes, with the secret
// in its input and result masked. A run-level server test, so the row is
// the one the run's recording emit persists.
func TestAppCall_RecordedInTheTranscriptRedacted(t *testing.T) {
	const secret = "sk-app-test-0123456789abcdefghij"
	t.Setenv("LOOMCYCLE_TEST_APP_API_KEY", secret)
	input := `{"op":"ls","path":"/` + secret + `","scope":"tenant"}`
	run := runAppProgram(t, "Path", []string{"ls"}, input)
	if !strings.Contains(run.body, "event: app_call") {
		t.Errorf("the live stream carries no app_call frame:\n%s", run.body)
	}
	if strings.Contains(run.body, secret) || strings.Contains(strings.Join(run.payload, ""), secret) {
		t.Errorf("the app_call frame or row holds the secret: %v", run.payload)
	}
	if len(run.calls) != 1 {
		t.Fatalf("app_call rows = %d, want 1", len(run.calls))
	}
	a := run.calls[0]
	if a.WorkspaceID != "ws_1" || a.Workspace != "w" || a.Binding == 0 || a.Seq != 1 || a.Tool != "Path" ||
		a.Op != "ls" || a.Outcome != "ok" || a.Code != "" || a.RequestBytes != len(input) || a.ResultBytes != len(run.res.Text) {
		t.Errorf("app_call = %+v", a)
	}
	if !strings.Contains(a.Input, `"op":"ls"`) || a.Result == "" {
		t.Errorf("app_call input %q / result %q, want masked summaries", a.Input, a.Result)
	}
}

// A secret holding a newline and a quote (a PEM key, a service-account
// JSON) is JSON-escaped in the call's input, so a mask over the raw text
// misses it: the summary is masked as a tool call's input is, each string
// decoded first. It appears in neither the live frame nor the stored row,
// escaped or not.
func TestAppCall_ASecretTheJSONEscapesIsMaskedInTheRecord(t *testing.T) {
	secret := "-----BEGIN TEST KEY-----\nMIIBOgIBAAJBAKj34GkxFhD90vcNLYLInFEX6Ppy1tPf9Cnzj4p4WGeKLs1Pt8Qu\"quoted\"\n-----END TEST KEY-----"
	t.Setenv("LOOMCYCLE_TEST_APP_PEM_KEY", secret)
	in, _ := json.Marshal(map[string]any{"op": "set", "scope": "tenant", "key": "k", "value": secret})
	run := runAppProgram(t, "Memory", []string{"set"}, string(in))
	escaped, _ := json.Marshal(secret)
	inner := string(escaped[1 : len(escaped)-1])
	stored := strings.Join(run.payload, "")
	for _, form := range []string{secret, inner, "MIIBOgIBAAJBAKj34GkxFhD90vcNLYLInFEX6Ppy1tPf9Cnzj4p4WGeKLs1Pt8Qu"} {
		if strings.Contains(run.body, form) || strings.Contains(stored, form) {
			t.Errorf("the secret (as %q) is in the live frame or the stored row: %s", form, stored)
		}
	}
	if len(run.calls) != 1 || run.calls[0].Input == "" || run.calls[0].Result == "" {
		t.Errorf("app_call = %+v, want masked summaries", run.calls)
	}
}

// recordingAudit keeps every event recorded.
type recordingAudit struct {
	mu  sync.Mutex
	evs []audit.Event
}

func (r *recordingAudit) Record(ev audit.Event) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, ev)
	return nil
}

func (r *recordingAudit) events() []audit.Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]audit.Event(nil), r.evs...)
}

// A program's call that may write is audited as an app_call with transport
// app, naming the run, the workspace, the tool and the op; a read is not,
// nor is a call refused before it ran. Every recorded call is in the
// transcript, a refusal included.
func TestAppWrite_AuditedWithTransportApp(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	sink := &recordingAudit{}
	h.r.audit = sink
	var mu sync.Mutex
	var emitted []providers.AppCallInfo
	app := &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls", "mkdir"}}, Scopes: []string{"tenant"}, RatePerS: 10}
	h.defApp = app
	ctx := tools.UpdateRunPolicy(h.runCtx, func(p *tools.RunPolicy) { p.Workspace.App = app.Clone() })
	h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path}), Emit: func(ev providers.Event) {
		if ev.Type == providers.EventAppCall {
			mu.Lock()
			emitted = append(emitted, *ev.AppCall)
			mu.Unlock()
		}
	}})
	k := h.bind(t)
	if r := h.call(k, appLs); r.IsError {
		t.Fatalf("ls: %+v", r)
	}
	if r := h.call(k, `{"op":"mkdir","path":"/d","scope":"tenant"}`); r.IsError {
		t.Fatalf("mkdir: %+v", r)
	}
	wantAppCode(t, "rm", h.call(k, `{"op":"rm","path":"/d","scope":"tenant"}`), "app_op_not_granted")

	evs := sink.events()
	if len(evs) != 1 {
		t.Fatalf("audited %d calls, want only the mkdir: %+v", len(evs), evs)
	}
	ev := evs[0]
	if ev.Action != "app_call" || ev.Transport != "app" || ev.AppRunID != "run_p" || ev.AppWorkspaceID != "ws_1" ||
		ev.AppTool != "Path" || ev.AppOp != "mkdir" || ev.AppOutcome != "ok" ||
		ev.ActorTenant != "tnt" || ev.TargetTenant != "tnt" || ev.ActorSubject != "u1" {
		t.Errorf("audit event = %+v", ev)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(emitted) != 3 || emitted[0].Op != "ls" || emitted[1].Op != "mkdir" ||
		emitted[2].Outcome != "refused" || emitted[2].Code != "app_op_not_granted" || emitted[2].Seq != 0 {
		t.Errorf("app_call events = %+v, want ls, mkdir and the refused rm", emitted)
	}
}

// A no-trace run stores no content: its app_call record keeps the call's
// shape and sizes, never its input or result.
func TestAppCall_ANoTraceRunsRecordKeepsNoContent(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	var got []providers.AppCallInfo
	ctx := tools.WithRunIdentity(h.runCtx, tools.RunIdentityValue{AgentID: "a_prog", UserID: "u1", TenantID: "tnt", Retention: retentionmode.None})
	h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path}), Emit: func(ev providers.Event) {
		if ev.Type == providers.EventAppCall {
			got = append(got, *ev.AppCall)
		}
	}})
	if r := h.call(h.bind(t), appLs); r.IsError {
		t.Fatalf("ls: %+v", r)
	}
	if len(got) != 1 || got[0].Input != "" || got[0].Result != "" || got[0].RequestBytes != len(appLs) || got[0].Op != "ls" {
		t.Errorf("app_call = %+v, want the shape without content", got)
	}
}

// summaryRuns is a registry whose summaries are masked as the server's are,
// for a secret named LOOMCYCLE_TEST_APP_API_KEY.
func summaryRuns(secret string) *appRuns {
	red := newAtRestRedactor([]string{"LOOMCYCLE_TEST_APP_API_KEY=" + secret})
	return &appRuns{redactJSON: red.ToolInput, redact: red.String}
}

// A long input is masked whole before it is cut: cut first, its JSON no
// longer decodes and a JSON-escaped secret near its start goes unmasked.
func TestAppCallSummary_ALongInputIsMaskedBeforeTheCut(t *testing.T) {
	secret := "line-one-of-a-test-key-0123456789\n\"line-two-of-a-test-key\""
	r := summaryRuns(secret)
	in, _ := json.Marshal(map[string]string{"a": secret, "z": strings.Repeat("x", 40<<10)})
	got := r.summary(in)
	if strings.Contains(got, "line-one-of-a-test-key-0123456789") || len(got) > appSummaryKeep+len("…") {
		t.Errorf("summary of a %d-byte input = %d bytes, holding the secret: %.200q", len(in), len(got), got)
	}
}

// A secret straddling the summary's cut is masked whole, so no piece of it
// is kept on the near side of the cut.
func TestAppCallSummary_ASecretStraddlingTheCutLeavesNoPiece(t *testing.T) {
	secret := "straddling-test-secret-0123456789abcdef"
	r := summaryRuns(secret)
	text := strings.Repeat("y", appSummaryKeep-10) + secret + strings.Repeat("y", 100)
	got := r.summary([]byte(text))
	if strings.Contains(got, secret[:10]) {
		t.Errorf("the summary keeps the secret's first 10 bytes: %q", got[len(got)-40:])
	}
}

// appFlagTool notes that it ran.
type appFlagTool struct{ ran atomic.Bool }

func (a *appFlagTool) Name() string                 { return "Path" }
func (a *appFlagTool) Description() string          { return "" }
func (a *appFlagTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a *appFlagTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	a.ran.Store(true)
	return tools.Result{Text: `{"ok":true}`}, nil
}

// A run that ends just after a program's write returned from its tool still
// gets the call's app_call record, as the audit stream does: the call is
// recorded before the run's end stops waiting for it.
func TestAppCall_ARunEndingAsTheCallReturnsStillRecordsIt(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	sink := &recordingAudit{}
	h.r.audit = sink
	app := &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"mkdir"}}, Scopes: []string{"tenant"}, RatePerS: 3}
	h.defApp = app
	ctx := tools.UpdateRunPolicy(h.runCtx, func(p *tools.RunPolicy) { p.Workspace.App = app.Clone() })
	tool := &appFlagTool{}
	var recorded atomic.Int32
	done := h.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{tool}), Emit: func(ev providers.Event) {
		if ev.Type == providers.EventAppCall {
			recorded.Add(1)
		}
	}})
	e, _ := h.r.live("run_p")
	k := h.bind(t)
	// The clock is read once the tool has returned, as the call is recorded:
	// end the run there, and give its end the time to close the emit if it
	// does not wait for the call.
	var ended atomic.Bool
	h.r.now = func() time.Time {
		if tool.ran.Load() && ended.CompareAndSwap(false, true) {
			go done()
			deadline := time.Now().Add(300 * time.Millisecond)
			for time.Now().Before(deadline) {
				e.emitMu.Lock()
				closed := e.closed
				e.emitMu.Unlock()
				if closed {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
		}
		return h.clock
	}
	if r := h.call(k, `{"op":"mkdir","path":"/d","scope":"tenant"}`); r.IsError {
		t.Fatalf("mkdir: %+v", r)
	}
	if got, audited := recorded.Load(), len(sink.events()); got != 1 || audited != 1 {
		t.Errorf("app_call events %d, audit records %d: want the call in both", got, audited)
	}
}

// capHarness is a run whose program holds Path ls and mkdir at the highest
// rate, its app_call events and audit records kept.
type capHarness struct {
	*appHarness
	sink *recordingAudit
	mu   sync.Mutex
	got  []providers.AppCallInfo
	done func()
	key  AppBindingKey
}

func newCapHarness(t *testing.T) *capHarness {
	t.Helper()
	c := &capHarness{appHarness: newAppHarness(t), sink: &recordingAudit{}}
	c.appHarness.done()
	c.r.audit = c.sink
	app := &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls", "mkdir"}}, Scopes: []string{"tenant"}, RatePerS: config.MaxAppRatePerS}
	c.defApp = app
	ctx := tools.UpdateRunPolicy(c.runCtx, func(p *tools.RunPolicy) { p.Workspace.App = app.Clone() })
	c.done = c.r.register(loop.LiveRun{Ctx: ctx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{c.path}), Emit: func(ev providers.Event) {
		if ev.Type == providers.EventAppCall {
			c.mu.Lock()
			c.got = append(c.got, *ev.AppCall)
			c.mu.Unlock()
		}
	}})
	c.key = c.bind(t)
	return c
}

// burst makes n calls of input, each under the grant's rate.
func (c *capHarness) burst(n int, input string) {
	for range n {
		c.clock = c.clock.Add(20 * time.Millisecond)
		c.call(c.key, input)
	}
}

func (c *capHarness) records() []providers.AppCallInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

const (
	capMkdir = `{"op":"mkdir","path":"/d","scope":"tenant"}`
	capRm    = `{"op":"rm","path":"/d","scope":"tenant"}`
)

// A binding's app_call records are capped per minute. Past the cap, writes,
// reads and refusals are counted by tool, op, outcome and code, and the
// counts go into one summary record when the window closes; every write is
// still audited.
func TestAppCall_CallsPastTheCapAreSummarisedByToolOpAndOutcome(t *testing.T) {
	c := newCapHarness(t)
	c.burst(appRecordsPerMinute, capMkdir)
	c.burst(3, capMkdir)
	c.burst(10, appLs)
	c.burst(5, capRm)
	if got := c.records(); len(got) != appRecordsPerMinute {
		t.Fatalf("records in the first minute = %d, want the cap %d", len(got), appRecordsPerMinute)
	}
	c.clock = c.clock.Add(time.Minute)
	c.call(c.key, appLs)
	got := c.records()
	if len(got) != appRecordsPerMinute+2 {
		t.Fatalf("records = %d, want the cap, a summary and the new call", len(got))
	}
	want := []providers.AppCallCount{
		{Tool: "Path", Op: "ls", Outcome: "ok", Count: 10},
		{Tool: "Path", Op: "mkdir", Outcome: "ok", Count: 3},
		{Tool: "Path", Op: "rm", Outcome: "refused", Code: appgrant.RefuseOpNotGranted, Count: 5},
	}
	if s := got[appRecordsPerMinute]; s.Outcome != providers.AppCallUnrecorded || s.Tool != "" || !slices.Equal(s.Unrecorded, want) {
		t.Errorf("summary = %+v, want %+v", s, want)
	}
	if n := len(c.sink.events()); n != appRecordsPerMinute+3 {
		t.Errorf("audit records = %d, want every write (%d)", n, appRecordsPerMinute+3)
	}
}

// What a binding counted is summarised when its run ends, so nothing
// counted is lost to a window that never closes.
func TestAppCall_ARunsEndSummarisesWhatItsBindingsCounted(t *testing.T) {
	c := newCapHarness(t)
	c.burst(appRecordsPerMinute+4, appLs)
	c.done()
	got := c.records()
	last := got[len(got)-1]
	if len(got) != appRecordsPerMinute+1 || last.Outcome != providers.AppCallUnrecorded ||
		!slices.Equal(last.Unrecorded, []providers.AppCallCount{{Tool: "Path", Op: "ls", Outcome: "ok", Count: 4}}) {
		t.Errorf("records = %d, last %+v: want the cap and a final summary of 4 ls", len(got), last)
	}
}

// The refusal that ends a binding is recorded whatever the cap, and the
// binding's counts are summarised with it.
func TestAppCall_ABindingEndingRefusalIsRecordedPastTheCap(t *testing.T) {
	c := newCapHarness(t)
	c.burst(appRecordsPerMinute+2, appLs)
	c.defMu.Lock()
	c.defApp = &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"tenant"}, RatePerS: 3}
	c.defMu.Unlock()
	wantAppCode(t, "a call after the definition changed", c.call(c.key, appLs), AppBindingEnded)
	got := c.records()
	if len(got) != appRecordsPerMinute+2 {
		t.Fatalf("records = %d, want the cap, the ending refusal and a summary", len(got))
	}
	if end := got[appRecordsPerMinute]; end.Outcome != "refused" || end.Code != AppBindingEnded {
		t.Errorf("record past the cap = %+v, want the binding-ending refusal", end)
	}
	if s := got[appRecordsPerMinute+1]; s.Outcome != providers.AppCallUnrecorded ||
		!slices.Equal(s.Unrecorded, []providers.AppCallCount{{Tool: "Path", Op: "ls", Outcome: "ok", Count: 2}}) {
		t.Errorf("summary = %+v", s)
	}
}

// The counts kept per window are bounded: past appUnrecordedKeys distinct
// keys, the rest are counted under tool "other".
func TestAppRecordCap_FoldsKeysPastTheBoundIntoOther(t *testing.T) {
	var c appRecordCap
	now := time.Unix(1000, 0)
	for i := range appRecordsPerMinute + appUnrecordedKeys + 5 {
		c.admit(now, true, providers.AppCallCount{Tool: "T", Op: strconv.Itoa(i), Outcome: "refused"})
	}
	got := c.close()
	if len(got) != appUnrecordedKeys+1 || got[len(got)-1] != (providers.AppCallCount{Tool: "other", Count: 5}) {
		t.Errorf("summary keys = %d, last %+v: want %d and other=5", len(got), got[len(got)-1], appUnrecordedKeys+1)
	}
}

// A tool name the program made up goes into a refusal's record bounded and
// printable, never as the program sent it.
func TestAppCall_AProgramsToolNameIsBoundedInItsRecord(t *testing.T) {
	h := newAppHarness(t)
	h.done()
	var got []providers.AppCallInfo
	h.r.register(loop.LiveRun{Ctx: h.runCtx, AgentName: "prog", Dispatcher: tools.NewDispatcher([]tools.Tool{h.path}), Emit: func(ev providers.Event) {
		if ev.Type == providers.EventAppCall {
			got = append(got, *ev.AppCall)
		}
	}})
	name := "Pa\x00th\n\x1b[31m" + strings.Repeat("A", 1000)
	if r := h.r.call(context.Background(), h.bind(t), name, json.RawMessage(appLs)); !r.IsError {
		t.Fatalf("a made-up tool = %+v, want refused", r)
	}
	if len(got) != 1 {
		t.Fatalf("records = %d, want the refusal's", len(got))
	}
	tool := got[0].Tool
	if len(tool) > appToolNameMax || strings.ContainsAny(tool, "\x00\n\x1b") || !strings.HasPrefix(tool, "Pa?th??[31m") {
		t.Errorf("recorded tool = %q, want at most %d printable bytes", tool, appToolNameMax)
	}
}
