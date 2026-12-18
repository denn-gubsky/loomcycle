package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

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

// appEchoTool is a Path that answers with its own input, so a secret in the
// input is in the result too.
type appEchoTool struct{}

func (appEchoTool) Name() string                 { return "Path" }
func (appEchoTool) Description() string          { return "" }
func (appEchoTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (appEchoTool) Execute(_ context.Context, in json.RawMessage) (tools.Result, error) {
	return tools.Result{Text: string(in)}, nil
}

// A program's call made while its run runs is an app_call row in the run's
// transcript: the tool, the op, the outcome and the sizes, with the secret
// in its input and result masked. A run-level server test, so the row is
// the one the run's recording emit persists.
func TestAppCall_RecordedInTheTranscriptRedacted(t *testing.T) {
	const secret = "sk-app-test-0123456789abcdefghij"
	t.Setenv("LOOMCYCLE_TEST_APP_API_KEY", secret)
	input := `{"op":"ls","path":"/` + secret + `","scope":"tenant"}`

	var srv *Server
	var callRes tools.Result
	var callErr error
	var runID string
	probe := &probeTool{run: func(ctx context.Context) {
		runID = tools.RunID(ctx)
		k, err := srv.BindApp(runID, "ws_1", "w")
		if err != nil {
			callErr = err
			return
		}
		callRes = srv.CallApp(context.Background(), k, "Path", json.RawMessage(input))
	}}
	prov := &scriptedProvider{scripts: [][]providers.Event{
		{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_1", Name: "Probe", Input: json.RawMessage(`{}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		},
		{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}},
	}}
	app := &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"tenant"}, RatePerS: 3}
	cfg := &config.Config{
		Defaults:  config.Defaults{Provider: "scripted", Model: "stub-model"},
		Workspace: config.WorkspaceConfig{App: config.WorkspaceAppConfig{Enabled: true}},
		Agents: map[string]config.AgentDef{
			"prog": {Model: "stub-model", Tools: []string{"Probe", "Workspace", "Path"}, SystemPrompt: "p",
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
	srv = New(cfg, &stubResolver{p: prov}, []tools.Tool{probe, appEchoTool{}, &appFakeTool{name: "Workspace"}}, concurrency.New(2, 2, time.Second), st)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"prog","segments":[{"role":"user","content":[{"type":"trusted-text","text":"start"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if callErr != nil || callRes.IsError {
		t.Fatalf("the program's call: bind %v, result %+v", callErr, callRes)
	}
	if !strings.Contains(string(body), "event: app_call") {
		t.Errorf("the live stream carries no app_call frame:\n%s", body)
	}
	evs, err := st.GetRunEventsSince(context.Background(), runID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	var got []providers.AppCallInfo
	for _, ev := range evs {
		if ev.Type != string(providers.EventAppCall) {
			continue
		}
		if strings.Contains(string(ev.Payload), secret) {
			t.Errorf("the app_call row holds the secret: %s", ev.Payload)
		}
		var pe providers.Event
		if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.AppCall == nil {
			t.Fatalf("app_call row %s: %v", ev.Payload, err)
		}
		got = append(got, *pe.AppCall)
	}
	if len(got) != 1 {
		t.Fatalf("app_call rows = %d, want 1", len(got))
	}
	a := got[0]
	if a.WorkspaceID != "ws_1" || a.Workspace != "w" || a.Binding == 0 || a.Seq != 1 || a.Tool != "Path" ||
		a.Op != "ls" || a.Outcome != "ok" || a.Code != "" || a.RequestBytes != len(input) || a.ResultBytes != len(callRes.Text) {
		t.Errorf("app_call = %+v", a)
	}
	if !strings.Contains(a.Input, `"op":"ls"`) || a.Result == "" {
		t.Errorf("app_call input %q / result %q, want masked summaries", a.Input, a.Result)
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
