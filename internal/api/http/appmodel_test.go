package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/usageest"
)

// RFC IO PR8: a program's model calls, spent from its binding's model_budget.

// appModelProvider is the run's provider. A request with tools is one of the
// run's own turns: the first calls Probe, the next ends the run. A request
// with none is a program's Llm chat: recorded, and answered "hello" with
// chatUsage.
type appModelProvider struct {
	mu        sync.Mutex
	turns     int
	chatReqs  []providers.Request
	chatUsage providers.Usage
}

func (p *appModelProvider) ID() string                  { return "scripted" }
func (p *appModelProvider) Probe(context.Context) error { return nil }
func (p *appModelProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}
func (p *appModelProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}

func (p *appModelProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	var evs []providers.Event
	switch {
	case len(req.Tools) == 0:
		p.chatReqs = append(p.chatReqs, req)
		u := p.chatUsage
		evs = []providers.Event{{Type: providers.EventText, Text: "hello"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &u}}
	case p.turns == 0:
		p.turns++
		evs = []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_1", Name: "Probe", Input: json.RawMessage(`{}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
		}
	default:
		p.turns++
		evs = []providers.Event{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}}
	}
	ch := make(chan providers.Event, len(evs))
	for _, ev := range evs {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func (p *appModelProvider) chats() []providers.Request {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]providers.Request(nil), p.chatReqs...)
}

// appSpendTool is a builtin whose call spends what spend charges, through
// the server's own usage paths, as Decision, a rerank or an embedder does.
type appSpendTool struct {
	name  string
	ran   atomic.Int32
	spend func(ctx context.Context)
	// answer, when set, is what the call returns in place of success.
	answer atomic.Pointer[tools.Result]
}

func (a *appSpendTool) Name() string                 { return a.name }
func (a *appSpendTool) Description() string          { return "" }
func (a *appSpendTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a *appSpendTool) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	a.ran.Add(1)
	if a.spend != nil {
		a.spend(ctx)
	}
	if res := a.answer.Load(); res != nil {
		return *res, nil
	}
	return tools.Result{Text: `{"ok":true}`}, nil
}

// appModelRun is one run of agent "prog" whose Probe call hands the test the
// server, the run id and a binding, and what the run left behind.
type appModelRun struct {
	srv    *Server
	st     *storesqlite.Store
	prov   *appModelProvider
	runID  string
	key    AppBindingKey
	tools  map[string]*appSpendTool
	limits []providers.LimitInfo
	usage  []store.TokenUsageRow
}

func (r *appModelRun) call(tool, input string) tools.Result {
	return r.srv.CallApp(context.Background(), r.key, tool, json.RawMessage(input))
}

// runAppModel runs "prog", holding Probe, Workspace and the spend tools,
// with app grant grants and model_budget budget, and runs during inside its
// Probe call with a binding of ws_1.
func runAppModel(t *testing.T, grants map[string][]string, budget *config.AppModelBudget, spends map[string]func(*appModelRun, context.Context), during func(*appModelRun)) *appModelRun {
	t.Helper()
	run := &appModelRun{prov: &appModelProvider{chatUsage: providers.Usage{InputTokens: 30, OutputTokens: 12}}, tools: map[string]*appSpendTool{}}
	var duringErr error
	probe := &probeTool{run: func(ctx context.Context) {
		run.runID = tools.RunID(ctx)
		k, err := run.srv.BindApp(run.runID, "ws_1", "w")
		if err != nil {
			duringErr = err
			return
		}
		run.key = k
		during(run)
	}}
	toolList := []tools.Tool{probe, &appFakeTool{name: "Workspace"}}
	agentTools := []string{"Probe", "Workspace"}
	for name, spend := range spends {
		tool := &appSpendTool{name: name}
		if spend != nil {
			tool.spend = func(ctx context.Context) { spend(run, ctx) }
		}
		run.tools[name] = tool
		toolList = append(toolList, tool)
		agentTools = append(agentTools, name)
	}
	app := &config.AgentWorkspaceApp{Tools: grants, Scopes: []string{"tenant"}, RatePerS: 100, ModelBudget: budget}
	cfg := &config.Config{
		Defaults:  config.Defaults{Provider: "scripted", Model: "stub-model"},
		Workspace: config.WorkspaceConfig{App: config.WorkspaceAppConfig{Enabled: true}},
		Agents: map[string]config.AgentDef{
			"prog": {Model: "stub-model", Tools: agentTools, SystemPrompt: "p",
				Workspace: &config.AgentWorkspace{Open: true, App: app}},
		},
		Concurrency: config.Concurrency{MaxConcurrentRuns: 2, MaxQueueDepth: 2},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "appmodel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	run.st = st
	run.srv = New(cfg, &stubResolver{p: run.prov}, toolList, concurrency.New(2, 2, time.Second), st)
	ts := httptest.NewServer(run.srv.Mux())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"prog","segments":[{"role":"user","content":[{"type":"trusted-text","text":"start"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	resp.Body.Close()
	if duringErr != nil || run.runID == "" {
		t.Fatalf("bind: %v (run %q)", duringErr, run.runID)
	}
	evs, err := st.GetRunEventsSince(context.Background(), run.runID, 0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Type != string(providers.EventLimit) {
			continue
		}
		var pe providers.Event
		if err := json.Unmarshal(ev.Payload, &pe); err != nil || pe.Limit == nil {
			t.Fatalf("limit row %s: %v", ev.Payload, err)
		}
		run.limits = append(run.limits, *pe.Limit)
	}
	if run.usage, err = st.TokenUsageForRun(context.Background(), run.runID); err != nil {
		t.Fatal(err)
	}
	return run
}

// decisionSpends charges each Decision call in and out tokens, as the
// decision service's usage hook does.
func decisionSpends(in, out int) func(*appModelRun, context.Context) {
	return func(r *appModelRun, ctx context.Context) {
		r.srv.SideCallUsage(store.UsagePurposeDecision)(ctx, &providers.Usage{Provider: "scripted", Model: "decider", InputTokens: in, OutputTokens: out})
	}
}

func appBindingLimits(r *appModelRun) []providers.LimitInfo {
	var out []providers.LimitInfo
	for _, l := range r.limits {
		if l.Scope == appBindingLimitScope {
			out = append(out, l)
		}
	}
	return out
}

func TestAppModel_CallOverBudgetIsRefused(t *testing.T) {
	var results []tools.Result
	r := runAppModel(t, map[string][]string{"Decision": {"call"}, "Llm": {"chat"}}, &config.AppModelBudget{Tokens: 3000},
		map[string]func(*appModelRun, context.Context){"Decision": decisionSpends(800, 800)},
		func(r *appModelRun) {
			for range 3 {
				results = append(results, r.call("Decision", `{}`))
			}
			// The estimate alone is over what is left: refused before the model
			// is called.
			results = append(results, r.call("Llm", `{"messages":[{"role":"user","content":"hi"}],"max_tokens":100}`))
		})
	for i, res := range results[:2] {
		if res.IsError {
			t.Fatalf("call %d within the budget = %+v", i, res)
		}
	}
	wantAppCode(t, "a call once the budget is spent", results[2], AppBudgetExhausted)
	wantAppCode(t, "an Llm call whose estimate passes the budget", results[3], AppBudgetExhausted)
	if n := r.tools["Decision"].ran.Load(); n != 2 {
		t.Errorf("Decision ran %d times, want 2: the refused call must not reach the tool", n)
	}
	if n := len(r.prov.chats()); n != 0 {
		t.Errorf("the provider got %d chat requests, want none", n)
	}
}

func TestAppModel_EightyPercentWarnsOnce(t *testing.T) {
	r := runAppModel(t, map[string][]string{"Decision": {"call"}}, &config.AppModelBudget{Tokens: 10000},
		map[string]func(*appModelRun, context.Context){"Decision": decisionSpends(2050, 2050)},
		func(r *appModelRun) {
			for i := range 3 {
				if res := r.call("Decision", `{}`); res.IsError {
					t.Errorf("call %d = %+v", i, res)
				}
			}
		})
	got := appBindingLimits(r)
	if len(got) != 1 {
		t.Fatalf("app_binding limit events = %+v, want exactly one", got)
	}
	if l := got[0]; l.Severity != "soft" || l.Limit != 10000 || l.Used < 8000 || l.Used > 8200 {
		t.Errorf("the warning = %+v, want soft, limit 10000, used 8200", l)
	}
}

func TestAppModel_ChargedToTheRunWithOriginApp(t *testing.T) {
	var chat tools.Result
	r := runAppModel(t, map[string][]string{"Decision": {"call"}, "Llm": {"chat"}}, &config.AppModelBudget{Tokens: 100000},
		map[string]func(*appModelRun, context.Context){"Decision": decisionSpends(7, 3)},
		func(r *appModelRun) {
			if res := r.call("Decision", `{}`); res.IsError {
				t.Errorf("Decision = %+v", res)
			}
			chat = r.call("Llm", `{"messages":[{"role":"system","content":"be brief"},{"role":"user","content":"hi"}]}`)
		})
	if chat.IsError || !strings.Contains(chat.Text, "hello") {
		t.Fatalf("the chat = %+v", chat)
	}
	var app, own int
	for _, row := range r.usage {
		switch {
		case row.Origin == store.UsageOriginApp && row.Purpose == store.UsagePurposeDecision:
			app++
			if row.InputTokens != 7 || row.OutputTokens != 3 {
				t.Errorf("the decision row = %+v", row)
			}
		case row.Origin == store.UsageOriginApp && row.Purpose == store.UsagePurposeGateway:
			app++
			if row.InputTokens != 30 || row.OutputTokens != 12 || row.Model != "stub-model" {
				t.Errorf("the chat row = %+v", row)
			}
		case row.Origin == "" && row.Purpose == store.UsagePurposeChat:
			own++
		default:
			t.Errorf("an unexpected row %+v", row)
		}
		if row.RunID != r.runID {
			t.Errorf("row %+v is not charged to the run %s", row, r.runID)
		}
	}
	if app != 2 || own == 0 {
		t.Errorf("rows: %d of the program's (want 2), %d of the run's own (want some): %+v", app, own, r.usage)
	}
}

func TestAppModel_TenantHardLimitRefuses(t *testing.T) {
	var dec, chat tools.Result
	r := runAppModel(t, map[string][]string{"Decision": {"call"}, "Llm": {"chat"}}, &config.AppModelBudget{Tokens: 100000},
		map[string]func(*appModelRun, context.Context){"Decision": decisionSpends(1, 1)},
		func(r *appModelRun) {
			// The run's first turn has already spent 2 tokens: a hard limit of 1
			// is passed.
			hard := int64(1)
			r.srv.limits.PutLimit(store.TokenLimitRow{Scope: "operator", HardLimit: &hard})
			dec = r.call("Decision", `{}`)
			chat = r.call("Llm", `{"messages":[{"role":"user","content":"hi"}]}`)
		})
	wantAppCode(t, "a Decision call over the hard limit", dec, AppTokenLimitExceeded)
	wantAppCode(t, "an Llm call over the hard limit", chat, AppTokenLimitExceeded)
	if r.tools["Decision"].ran.Load() != 0 || len(r.prov.chats()) != 0 {
		t.Error("a call over the hard limit reached its model")
	}
}

func TestAppLlm_CannotNameAProviderOrModelTheRunCannotReach(t *testing.T) {
	var refused []tools.Result
	var plain tools.Result
	r := runAppModel(t, map[string][]string{"Llm": {"chat"}}, &config.AppModelBudget{Tokens: 100000}, nil,
		func(r *appModelRun) {
			for _, in := range []string{
				`{"provider":"anthropic","model":"big-model","messages":[{"role":"user","content":"hi"}]}`,
				`{"model":"big-model","messages":[{"role":"user","content":"hi"}]}`,
				`{"Provider":"anthropic","messages":[{"role":"user","content":"hi"}]}`,
				`{"tier":"large","messages":[{"role":"user","content":"hi"}]}`,
				`{"user_tier":"gold","messages":[{"role":"user","content":"hi"}]}`,
			} {
				refused = append(refused, r.call("Llm", in))
			}
			plain = r.call("Llm", `{"messages":[{"role":"user","content":"hi"}]}`)
		})
	for i, res := range refused {
		wantAppCode(t, "an Llm call naming its own routing #"+string(rune('0'+i)), res, appgrant.RefuseInputInvalid)
	}
	if plain.IsError {
		t.Fatalf("a plain chat = %+v", plain)
	}
	chats := r.prov.chats()
	if len(chats) != 1 || chats[0].Model != "stub-model" {
		t.Fatalf("the provider's chat requests = %+v, want one, on the run's own model", chats)
	}
}

func TestAppLlm_CarriesNoTools(t *testing.T) {
	var refused []tools.Result
	r := runAppModel(t, map[string][]string{"Llm": {"chat"}}, &config.AppModelBudget{Tokens: 100000}, nil,
		func(r *appModelRun) {
			for _, in := range []string{
				`{"tools":[{"name":"Agent","input_schema":{"type":"object"}}],"messages":[{"role":"user","content":"hi"}]}`,
				`{"messages":[{"role":"assistant","content":"","tool_calls":[{"id":"t1","name":"Agent","input":{}}]}]}`,
				`{"messages":[{"role":"tool","tool_call_id":"t1","content":"x"}]}`,
			} {
				refused = append(refused, r.call("Llm", in))
			}
			if res := r.call("Llm", `{"messages":[{"role":"user","content":"hi"}]}`); res.IsError {
				t.Errorf("a plain chat = %+v", res)
			}
		})
	for i, res := range refused {
		wantAppCode(t, "an Llm call carrying tools #"+string(rune('0'+i)), res, appgrant.RefuseInputInvalid)
	}
	chats := r.prov.chats()
	if len(chats) != 1 {
		t.Fatalf("the provider got %d chat requests, want 1", len(chats))
	}
	if len(chats[0].Tools) != 0 {
		t.Errorf("the chat request carried tools %+v", chats[0].Tools)
	}
}

func TestAppModel_NewBindingStartsANewBudget(t *testing.T) {
	var spent, fresh tools.Result
	r := runAppModel(t, map[string][]string{"Decision": {"call"}}, &config.AppModelBudget{Tokens: 2000},
		map[string]func(*appModelRun, context.Context){"Decision": decisionSpends(1500, 1500)},
		func(r *appModelRun) {
			if res := r.call("Decision", `{}`); res.IsError {
				t.Errorf("the first call = %+v", res)
			}
			spent = r.call("Decision", `{}`)
			k, err := r.srv.BindApp(r.runID, "ws_1", "w")
			if err != nil {
				t.Errorf("a new binding: %v", err)
				return
			}
			fresh = r.srv.CallApp(context.Background(), k, "Decision", json.RawMessage(`{}`))
		})
	wantAppCode(t, "a call on the spent binding", spent, AppBudgetExhausted)
	if fresh.IsError {
		t.Errorf("a call on a new binding = %+v, want it to run on a new budget", fresh)
	}
	// Each binding warns at its own 80%: the run's one-per-scope dedup does
	// not swallow the second binding's warning.
	if got := appBindingLimits(r); len(got) != 2 || got[0].ScopeID == got[1].ScopeID {
		t.Errorf("app_binding warnings = %+v, want one per binding", got)
	}
}

func TestAppModel_EmbeddingsDoNotSpendTheBudget(t *testing.T) {
	var dec tools.Result
	r := runAppModel(t, map[string][]string{"Document": {"search"}, "Decision": {"call"}}, &config.AppModelBudget{Tokens: 2000},
		map[string]func(*appModelRun, context.Context){
			"Document": func(r *appModelRun, ctx context.Context) {
				r.srv.RecordEmbedCall(ctx, providers.EmbedCall{Provider: "embedder", Model: "e", Texts: 1, Chars: 20000, InputTokens: 5000, TokensReported: true})
				r.srv.SideCallUsage(store.UsagePurposeRerank)(ctx, &providers.Usage{Provider: "scripted", Model: "reranker", InputTokens: 5000, OutputTokens: 10})
			},
			"Decision": decisionSpends(1, 1),
		},
		func(r *appModelRun) {
			for i := range 3 {
				if res := r.call("Document", `{"op":"search","scope":"tenant","query":"x"}`); res.IsError {
					t.Errorf("search %d = %+v", i, res)
				}
			}
			dec = r.call("Decision", `{}`)
		})
	if dec.IsError {
		t.Errorf("a Decision call after the searches = %+v: embeddings and reranks spent the model budget", dec)
	}
	var embeds int
	for _, row := range r.usage {
		if (row.Purpose == store.UsagePurposeEmbedding || row.Purpose == store.UsagePurposeRerank) && row.Origin == store.UsageOriginApp {
			embeds++
		}
	}
	if embeds != 6 {
		t.Errorf("embedding and rerank rows with origin app = %d, want 6 (still ledgered): %+v", embeds, r.usage)
	}
}

// Memory add with infer queues the messages for the consolidator, whose model
// call comes later and is charged to no binding: the call spends its estimate
// when it is made, and the binding's self reports what is left.
func TestAppModel_MemoryAddWithInferSpendsItsEstimate(t *testing.T) {
	var self appSelf
	runAppModel(t, map[string][]string{"Memory": {"add:infer", "add"}}, &config.AppModelBudget{Tokens: 100000},
		map[string]func(*appModelRun, context.Context){"Memory": nil},
		func(r *appModelRun) {
			if res := r.call("Memory", `{"op":"add","scope":"tenant","messages":[{"role":"user","content":"remember this"}]}`); res.IsError {
				t.Errorf("add = %+v", res)
			}
			if res := r.call("Memory", `{"op":"add","scope":"tenant","infer":false,"messages":[{"role":"user","content":"verbatim"}]}`); res.IsError {
				t.Errorf("add without infer = %+v", res)
			}
			var refusal *appgrant.Error
			self, refusal = r.srv.appRuns.self(context.Background(), r.key)
			if refusal != nil {
				t.Errorf("self: %v", refusal)
			}
		})
	b := self.ModelBudget
	if b == nil || b.Tokens != 100000 || b.TokensUsed != appModelCallReserve+appModelEstimateTokens(`{"op":"add","scope":"tenant","messages":[{"role":"user","content":"remember this"}]}`) || b.TokensLeft != b.Tokens-b.TokensUsed {
		t.Errorf("self's model budget = %+v, want only the inferring add's estimate spent", b)
	}
}

// A restricted run's chat call is made with the operator's key refused (RFC
// AX), from the run identity's mark, whatever the ctx's own stamp says.
func TestAppLlm_ARestrictedRunsChatRefusesTheOperatorKey(t *testing.T) {
	prov := &scriptedProvider{defaultS: []providers.Event{{Type: providers.EventText, Text: "hi"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}}}}
	srv := New(&config.Config{Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"}}, &stubResolver{p: prov}, nil, concurrency.New(2, 2, time.Second), nil)
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "t", UserID: "u", OperatorKeyRestricted: true})
	ctx = providers.WithOperatorKeyAllowed(ctx, true)
	in, refusal := parseAppLlm(json.RawMessage(`{"messages":[{"role":"user","content":"hi"}]}`))
	if refusal != nil {
		t.Fatal(refusal)
	}
	if res := srv.appLlmChat(ctx, loop.LiveRun{Ctx: ctx, Provider: prov, Model: "stub-model"}, in); res.IsError {
		t.Fatalf("chat = %+v", res)
	}
	if prov.lastOpKeyAllowed.Load() {
		t.Error("a restricted run's chat call was made with the operator's key allowed")
	}
}

// A model call whose usage carries no tokens spends its admission estimate:
// an STT engine billed by the second writes seconds and no tokens, and
// without the floor a plain extract of a recording would spend nothing from
// a tokens-only budget however often it ran.
func TestAppModel_ZeroTokenTranscriptionSpendsTheEstimate(t *testing.T) {
	const input = `{"op":"extract","path":"talk.mp3"}`
	var results []tools.Result
	r := runAppModel(t, map[string][]string{"File": {"extract", "transcribe"}}, &config.AppModelBudget{Tokens: 2500},
		map[string]func(*appModelRun, context.Context){"File": func(r *appModelRun, ctx context.Context) {
			if err := r.srv.RecordTranscriptionUsage(ctx, TranscriptionUsage{Purpose: store.UsagePurposeSTT,
				Provider: "openai", Model: "whisper-1", AudioSeconds: 90}); err != nil {
				t.Errorf("record: %v", err)
			}
		}},
		func(r *appModelRun) {
			for range 3 {
				results = append(results, r.call("File", input))
			}
		})
	for i, res := range results[:2] {
		if res.IsError {
			t.Fatalf("extract %d within the budget = %+v", i, res)
		}
	}
	wantAppCode(t, "an extract once two estimates are spent", results[2], AppBudgetExhausted)
	if !strings.Contains(results[2].Text, "speech-to-text") {
		t.Errorf("the refusal = %q, want it to say a plain extract may need speech-to-text", results[2].Text)
	}
	if n := r.tools["File"].ran.Load(); n != 2 {
		t.Errorf("File ran %d times, want 2", n)
	}
	var stt int
	for _, row := range r.usage {
		if row.Purpose == store.UsagePurposeSTT && row.Origin == store.UsageOriginApp {
			stt++
		}
	}
	if stt != 2 {
		t.Errorf("stt rows with origin app = %d, want 2: %+v", stt, r.usage)
	}
}

// A decision call whose provider reports no usage writes no row (the
// decision service books only tokens it is told of); it still spends its
// estimate.
func TestAppModel_DecisionReportingNoUsageSpendsTheEstimate(t *testing.T) {
	var results []tools.Result
	r := runAppModel(t, map[string][]string{"Decision": {"call"}}, &config.AppModelBudget{Tokens: 2500},
		map[string]func(*appModelRun, context.Context){"Decision": nil},
		func(r *appModelRun) {
			for range 3 {
				results = append(results, r.call("Decision", `{}`))
			}
		})
	for i, res := range results[:2] {
		if res.IsError {
			t.Fatalf("call %d within the budget = %+v", i, res)
		}
	}
	wantAppCode(t, "a call once two estimates are spent", results[2], AppBudgetExhausted)
	if n := r.tools["Decision"].ran.Load(); n != 2 {
		t.Errorf("Decision ran %d times, want 2", n)
	}
}

// A model call that fails after its tool ran spends its estimate (the
// provider may have billed); one its tool refused before any model was
// called spends nothing.
func TestAppModel_FailedCallSpendsTheEstimateARefusedOneDoesNot(t *testing.T) {
	var self appSelf
	runAppModel(t, map[string][]string{"Decision": {"call"}}, &config.AppModelBudget{Tokens: 100000},
		map[string]func(*appModelRun, context.Context){"Decision": nil},
		func(r *appModelRun) {
			dec := r.tools["Decision"]
			dec.answer.Store(&tools.Result{Text: "bad questions", IsError: true,
				Error: &tools.ErrorInfo{Category: tools.CategoryValidation}})
			if res := r.call("Decision", `{}`); !res.IsError {
				t.Errorf("a refused call = %+v", res)
			}
			dec.answer.Store(&tools.Result{Text: "the decision model failed", IsError: true,
				Error: &tools.ErrorInfo{Category: tools.CategoryTransient}})
			if res := r.call("Decision", `{}`); !res.IsError {
				t.Errorf("a failed call = %+v", res)
			}
			var refusal *appgrant.Error
			if self, refusal = r.srv.appRuns.self(context.Background(), r.key); refusal != nil {
				t.Errorf("self: %v", refusal)
			}
		})
	if b := self.ModelBudget; b == nil || b.TokensUsed != appModelCallReserve+appModelEstimateTokens(`{}`) {
		t.Errorf("self's model budget = %+v, want one estimate spent (the failed call's)", b)
	}
}

// Calls running at once each count what the others hold: four reserving
// against a budget that fits one estimate admit exactly one.
func TestAppBudget_ConcurrentReservationsAdmitOnlyWhatFits(t *testing.T) {
	b := newAppBudget(&config.AppModelBudget{Tokens: 1000}, AppBindingKey{WorkspaceID: "ws", Gen: 1})
	var (
		start   = make(chan struct{})
		wg      sync.WaitGroup
		mu      sync.Mutex
		allowed int
		holds   []func()
	)
	for range 4 {
		wg.Go(func() {
			<-start
			release, refusal := b.reserve(600)
			if refusal != nil {
				if refusal.Code != AppBudgetExhausted {
					t.Errorf("refusal = %v", refusal)
				}
				return
			}
			mu.Lock()
			allowed++
			holds = append(holds, release)
			mu.Unlock()
		})
	}
	close(start)
	wg.Wait()
	if allowed != 1 {
		t.Errorf("%d of 4 concurrent reservations allowed, want exactly 1", allowed)
	}
	for _, h := range holds {
		h()
	}
	if release, refusal := b.reserve(600); refusal != nil {
		t.Errorf("a reservation after the holder released = %v", refusal)
	} else {
		release()
	}
}

// A server with no store writes no ledger row, and the program's budget
// still counts the call.
func TestAppModel_StorelessServerStillChargesTheBudget(t *testing.T) {
	srv := New(&config.Config{Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"}}, &stubResolver{p: &appModelProvider{}}, nil, concurrency.New(2, 2, time.Second), nil)
	m := &appMeter{budget: newAppBudget(&config.AppModelBudget{Tokens: 1000}, AppBindingKey{WorkspaceID: "ws", Gen: 1})}
	srv.recordCallUsage(withAppMeter(context.Background(), m), "r", tools.RunIdentityValue{}, "", 0,
		&providers.Usage{Provider: "scripted", Model: "stub-model", InputTokens: 30, OutputTokens: 12}, store.UsagePurposeGateway)
	if got := m.budget.state().TokensUsed; got != 42 {
		t.Errorf("tokens charged = %d, want 42", got)
	}
}

// A run on a provider that runs no model (code-js, mock) has nothing to ask
// a chat call of: refused, and the provider is never called.
func TestAppLlm_ASyntheticProviderIsUnavailable(t *testing.T) {
	for _, driver := range []string{"code-js", "mock"} {
		t.Run(driver, func(t *testing.T) {
			prov := &appModelProvider{}
			cfg := &config.Config{Defaults: config.Defaults{Provider: "scripted", Model: "stub-model"},
				Providers: map[string]config.ProviderConfig{"scripted": {Driver: driver}}}
			srv := New(cfg, &stubResolver{p: prov}, nil, concurrency.New(2, 2, time.Second), nil)
			in, refusal := parseAppLlm(json.RawMessage(`{"messages":[{"role":"user","content":"hi"}]}`))
			if refusal != nil {
				t.Fatal(refusal)
			}
			ctx := context.Background()
			wantAppCode(t, "a chat on "+driver, srv.appLlmChat(ctx, loop.LiveRun{Ctx: ctx, Provider: prov, Model: "stub-model"}, in), AppModelUnavailable)
			if n := len(prov.chats()); n != 0 {
				t.Errorf("the provider got %d chat requests, want none", n)
			}
		})
	}
}

// A server with no chat path refuses a program's chat call, and the refused
// call spends nothing from the budget.
func TestAppLlm_NoChatPathIsUnavailable(t *testing.T) {
	var res tools.Result
	var self appSelf
	r := runAppModel(t, map[string][]string{"Llm": {"chat"}}, &config.AppModelBudget{Tokens: 100000}, nil,
		func(r *appModelRun) {
			r.srv.appRuns.llm = nil
			res = r.call("Llm", `{"messages":[{"role":"user","content":"hi"}]}`)
			var refusal *appgrant.Error
			if self, refusal = r.srv.appRuns.self(context.Background(), r.key); refusal != nil {
				t.Errorf("self: %v", refusal)
			}
		})
	wantAppCode(t, "a chat with no chat path", res, AppModelUnavailable)
	if n := len(r.prov.chats()); n != 0 {
		t.Errorf("the provider got %d chat requests, want none", n)
	}
	if b := self.ModelBudget; b == nil || b.TokensUsed != 0 {
		t.Errorf("self's model budget = %+v, want nothing spent", b)
	}
}

// appChatProvider answers a program's chat: callErr fails the call before a
// stream, else it answers "hi from <id>" with usage. It records each request
// and whether the operator's key was allowed on it.
type appChatProvider struct {
	id      string
	caps    providers.Capabilities
	callErr error
	usage   providers.Usage
	// onCall, when set, runs as the request arrives (a caller leaving).
	onCall func()

	mu     sync.Mutex
	reqs   []providers.Request
	opKeys []bool
}

func (p *appChatProvider) ID() string                                   { return p.id }
func (p *appChatProvider) Probe(context.Context) error                  { return nil }
func (p *appChatProvider) Capabilities() providers.Capabilities         { return p.caps }
func (p *appChatProvider) ListModels(context.Context) ([]string, error) { return nil, nil }
func (p *appChatProvider) requests() ([]providers.Request, []bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]providers.Request(nil), p.reqs...), append([]bool(nil), p.opKeys...)
}

func (p *appChatProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.opKeys = append(p.opKeys, providers.OperatorKeyAllowed(ctx))
	p.mu.Unlock()
	if p.onCall != nil {
		p.onCall()
	}
	if p.callErr != nil {
		return nil, p.callErr
	}
	u := p.usage
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: "hi from " + p.id}
	ch <- providers.Event{Type: providers.EventDone, StopReason: "end_turn", Usage: &u}
	close(ch)
	return ch, nil
}

// appChatServer is a storeless server whose providers are drivers by id.
func appChatServer(drivers map[string]string) *Server {
	cfg := &config.Config{Defaults: config.Defaults{Provider: "primary", Model: "m1"}, Providers: map[string]config.ProviderConfig{}}
	for id, d := range drivers {
		cfg.Providers[id] = config.ProviderConfig{Driver: d}
	}
	return New(cfg, &stubResolver{p: &appModelProvider{}}, nil, concurrency.New(2, 2, time.Second), nil)
}

func mustAppLlm(t *testing.T, input string) appLlmInput {
	t.Helper()
	in, refusal := parseAppLlm(json.RawMessage(input))
	if refusal != nil {
		t.Fatal(refusal)
	}
	return in
}

// A chat's temperature and output schema reach the provider: the schema on
// the request for a target that enforces it, and in the system prompt for
// one that does not show it itself.
func TestAppLlm_TemperatureAndSchemaReachTheProvider(t *testing.T) {
	const input = `{"messages":[{"role":"user","content":"hi"}],"temperature":0.7,
		"output_format":{"name":"answer","schema":{"type":"object","properties":{"ok":{"type":"boolean"}}}}}`
	for _, tc := range []struct {
		name     string
		caps     providers.Capabilities
		wantWire bool
		wantNote bool
	}{
		{"native", providers.Capabilities{Streaming: true, SupportsStructuredOutput: true, StructuredOutputNative: true}, true, false},
		{"grammar", providers.Capabilities{Streaming: true, SupportsStructuredOutput: true}, true, true},
		{"none", providers.Capabilities{Streaming: true}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prov := &appChatProvider{id: "primary", caps: tc.caps, usage: providers.Usage{InputTokens: 3, OutputTokens: 2}}
			srv := appChatServer(map[string]string{"primary": "openai"})
			ctx := context.Background()
			if res := srv.appLlmChat(ctx, loop.LiveRun{Ctx: ctx, Provider: prov, Model: "m1"}, mustAppLlm(t, input)); res.IsError {
				t.Fatalf("chat = %+v", res)
			}
			reqs, _ := prov.requests()
			if len(reqs) != 1 {
				t.Fatalf("requests = %d, want 1", len(reqs))
			}
			req := reqs[0]
			if req.Temperature == nil || *req.Temperature != 0.7 {
				t.Errorf("temperature = %v, want 0.7", req.Temperature)
			}
			if got := req.OutputFormat != nil; got != tc.wantWire {
				t.Errorf("schema on the request = %v, want %v", got, tc.wantWire)
			} else if got && (req.OutputFormat.Name != "answer" || !strings.Contains(string(req.OutputFormat.Schema), `"ok"`)) {
				t.Errorf("output format = %+v", req.OutputFormat)
			}
			var note bool
			for _, b := range req.System {
				note = note || strings.Contains(b.Text, `"ok"`)
			}
			if note != tc.wantNote {
				t.Errorf("schema in the system prompt = %v, want %v", note, tc.wantNote)
			}
		})
	}
}

// A temperature one provider takes and another does not is kept within the
// target's range: Anthropic's models take at most 1.
func TestAppLlm_TemperatureIsClampedToTheTargetsRange(t *testing.T) {
	prov := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true, MaxTemperature: 1}}
	srv := appChatServer(map[string]string{"primary": "openai"})
	ctx := context.Background()
	in := mustAppLlm(t, `{"messages":[{"role":"user","content":"hi"}],"temperature":1.6}`)
	if res := srv.appLlmChat(ctx, loop.LiveRun{Ctx: ctx, Provider: prov, Model: "m1"}, in); res.IsError {
		t.Fatalf("chat = %+v", res)
	}
	if reqs, _ := prov.requests(); len(reqs) != 1 || reqs[0].Temperature == nil || *reqs[0].Temperature != 1 {
		t.Errorf("requests = %+v, want one at temperature 1", reqs)
	}
}

// A temperature no provider takes, and a schema over the bound, are refused.
func TestAppLlm_OutOfRangeTemperatureAndOversizedSchemaAreRefused(t *testing.T) {
	big := `{"type":"object","description":"` + strings.Repeat("x", appLlmMaxSchemaBytes) + `"}`
	for name, input := range map[string]string{
		"temperature above 2":  `{"messages":[{"role":"user","content":"hi"}],"temperature":2.5}`,
		"negative temperature": `{"messages":[{"role":"user","content":"hi"}],"temperature":-0.1}`,
		"oversized schema":     `{"messages":[{"role":"user","content":"hi"}],"output_format":{"schema":` + big + `}}`,
		"schema not an object": `{"messages":[{"role":"user","content":"hi"}],"output_format":{"schema":{"type":"array"}}}`,
	} {
		if _, refusal := parseAppLlm(json.RawMessage(input)); refusal == nil || refusal.Code != appgrant.RefuseInputInvalid {
			t.Errorf("%s: refusal = %v, want %s", name, refusal, appgrant.RefuseInputInvalid)
		}
	}
}

// appFallbackRun is a live run on primary whose cascade moves to next.
func appFallbackRun(primary providers.Provider, next providers.Provider, ctx context.Context) loop.LiveRun {
	return loop.LiveRun{Ctx: ctx, Provider: primary, Model: "m1",
		FallbackPolicy: loop.FallbackPolicy{Enabled: true},
		ReResolve: func(context.Context, string, string, error) (providers.Provider, string, string, error) {
			return next, "m2", "", nil
		}}
}

// A chat whose model fails with an error the loop cascades on moves down the
// run's cascade, and every attempt is charged to the binding: the failed one
// by its size, the answered one by its usage.
func TestAppLlm_AFailingModelFallsBackAndEachAttemptIsCharged(t *testing.T) {
	primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: errors.New("primary 503: overloaded")}
	next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}, usage: providers.Usage{InputTokens: 30, OutputTokens: 12}}
	srv := appChatServer(map[string]string{"primary": "openai", "next": "gemini"})
	m := &appMeter{budget: newAppBudget(&config.AppModelBudget{Tokens: 100000}, AppBindingKey{WorkspaceID: "ws", Gen: 1})}
	ctx := withAppMeter(context.Background(), m)
	in := mustAppLlm(t, `{"messages":[{"role":"user","content":"hi"}]}`)
	res := srv.appLlmChat(ctx, appFallbackRun(primary, next, ctx), in)
	if res.IsError || !strings.Contains(res.Text, "hi from next") || !strings.Contains(res.Text, `"model":"m2"`) {
		t.Fatalf("chat = %+v, want next's answer on m2", res)
	}
	reqs, _ := primary.requests()
	if len(reqs) != 1 {
		t.Fatalf("primary requests = %d, want 1", len(reqs))
	}
	failed := usageest.Tokens(usageest.RequestBytes(reqs[0]))
	if failed <= 0 {
		t.Fatalf("the failed attempt's estimate = %d", failed)
	}
	if got := m.budget.state().TokensUsed; got != failed+42 {
		t.Errorf("tokens charged = %d, want %d (the failed attempt) + 42 (the answered one)", got, failed)
	}
}

// An error the loop does not cascade on (a bad request) fails the chat where
// it is; so does any error when the run has no fallback policy.
func TestAppLlm_NoFallbackOnAPermanentErrorOrWithoutAPolicy(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		policy bool
	}{
		"permanent error": {errors.New("primary 400: invalid_request_error"), true},
		"no policy":       {errors.New("primary 503: overloaded"), false},
	} {
		primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: tc.err}
		next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}}
		srv := appChatServer(map[string]string{"primary": "openai", "next": "gemini"})
		ctx := context.Background()
		l := appFallbackRun(primary, next, ctx)
		l.FallbackPolicy.Enabled = tc.policy
		if res := srv.appLlmChat(ctx, l, mustAppLlm(t, `{"messages":[{"role":"user","content":"hi"}]}`)); !res.IsError {
			t.Errorf("%s: chat = %+v, want the failure", name, res)
		}
		if reqs, _ := next.requests(); len(reqs) != 0 {
			t.Errorf("%s: the fallback target got %d requests, want none", name, len(reqs))
		}
	}
}

// A restricted run's chat that falls back is made with the operator's key
// refused on the fallback target too, and a target the run's calls may not
// be made on (a provider that runs no model) ends the cascade unreached.
func TestAppLlm_FallbackTargetsKeepTheRunsRestrictions(t *testing.T) {
	t.Run("operator key", func(t *testing.T) {
		primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: errors.New("primary 503: overloaded")}
		next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}, usage: providers.Usage{InputTokens: 1, OutputTokens: 1}}
		srv := appChatServer(map[string]string{"primary": "openai", "next": "gemini"})
		ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "t", UserID: "u", OperatorKeyRestricted: true})
		ctx = providers.WithOperatorKeyAllowed(ctx, true)
		if res := srv.appLlmChat(ctx, appFallbackRun(primary, next, ctx), mustAppLlm(t, `{"messages":[{"role":"user","content":"hi"}]}`)); res.IsError {
			t.Fatalf("chat = %+v", res)
		}
		for name, p := range map[string]*appChatProvider{"primary": primary, "fallback": next} {
			if _, keys := p.requests(); len(keys) != 1 || keys[0] {
				t.Errorf("%s: operator key allowed per call = %v, want one call with it refused", name, keys)
			}
		}
	})
	t.Run("synthetic target", func(t *testing.T) {
		primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: errors.New("primary 503: overloaded")}
		next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}}
		srv := appChatServer(map[string]string{"primary": "openai", "next": "mock"})
		ctx := context.Background()
		res := srv.appLlmChat(ctx, appFallbackRun(primary, next, ctx), mustAppLlm(t, `{"messages":[{"role":"user","content":"hi"}]}`))
		if !res.IsError || !strings.Contains(res.Text, "fallback to next/m2 is refused") {
			t.Errorf("chat = %+v, want the failure with the refused fallback", res)
		}
		if reqs, _ := next.requests(); len(reqs) != 0 {
			t.Errorf("the refused target got %d requests, want none", len(reqs))
		}
	})
}

// Each fallback attempt is admitted against the binding's budget as the
// first is: with room for one estimate, held by the first attempt as
// callChecked holds it, a failing primary's fallback is refused unreached
// instead of spending a second estimate on one admission.
func TestAppLlm_AFallbackAttemptMustFitTheBudget(t *testing.T) {
	const input = `{"messages":[{"role":"user","content":"hi"}],"max_tokens":100}`
	in := mustAppLlm(t, input)
	in.est = appModelEstimateTokens(input) + int64(in.MaxTokens)
	primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: errors.New("primary 503: overloaded")}
	next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}, usage: providers.Usage{InputTokens: 30, OutputTokens: 12}}
	srv := appChatServer(map[string]string{"primary": "openai", "next": "gemini"})
	m := &appMeter{budget: newAppBudget(&config.AppModelBudget{Tokens: in.est}, AppBindingKey{WorkspaceID: "ws", Gen: 1})}
	release, refusal := m.budget.reserve(in.est)
	if refusal != nil {
		t.Fatal(refusal)
	}
	defer release()
	ctx := withAppMeter(context.Background(), m)
	res := srv.appLlmChat(ctx, appFallbackRun(primary, next, ctx), in)
	wantAppCode(t, "a fallback past the budget", res, AppBudgetExhausted)
	if reqs, _ := next.requests(); len(reqs) != 0 {
		t.Errorf("the fallback target got %d requests, want none", len(reqs))
	}
}

// A plain File extract only may run a model (it transcribes a recording).
// One that ran none (a PDF) writes no row and spends nothing.
func TestAppModel_PlainExtractThatRanNoModelSpendsNothing(t *testing.T) {
	var self appSelf
	runAppModel(t, map[string][]string{"File": {"extract", "transcribe"}}, &config.AppModelBudget{Tokens: 100000},
		map[string]func(*appModelRun, context.Context){"File": nil},
		func(r *appModelRun) {
			for i := range 3 {
				if res := r.call("File", `{"op":"extract","path":"report.pdf"}`); res.IsError {
					t.Errorf("extract %d = %+v", i, res)
				}
			}
			var refusal *appgrant.Error
			if self, refusal = r.srv.appRuns.self(context.Background(), r.key); refusal != nil {
				t.Errorf("self: %v", refusal)
			}
		})
	if b := self.ModelBudget; b == nil || b.TokensUsed != 0 {
		t.Errorf("self's model budget = %+v, want nothing spent", b)
	}
}

// An attempt this server refused before asking the provider (the operator
// key barred, a full lane, the caller gone) can have billed nothing and is
// not charged; a provider's own error is.
func TestAppLlm_AnErrorRaisedHereIsNotCharged(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		err        error
		ctx        context.Context
		wantCharge bool
	}{
		"operator key forbidden": {fmt.Errorf("primary: %w", providers.ErrOperatorKeyForbidden), context.Background(), false},
		"lane full":              {&concurrency.ErrProviderConcurrencyExhausted{Provider: "primary", Cap: 1}, context.Background(), false},
		"caller gone before":     {nil, gone, false},
		"provider 503":           {errors.New("primary 503: overloaded"), context.Background(), true},
		// The provider may bill a request the caller left mid-call; a program
		// could leave every call on purpose.
		"caller gone mid-call": {context.Canceled, nil, true},
	} {
		prov := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: tc.err}
		if tc.err == nil {
			prov.callErr = errors.New("primary 503: overloaded")
		}
		srv := appChatServer(map[string]string{"primary": "openai"})
		m := &appMeter{budget: newAppBudget(&config.AppModelBudget{Tokens: 100000}, AppBindingKey{WorkspaceID: "ws", Gen: 1})}
		base := tc.ctx
		if base == nil {
			var leave context.CancelFunc
			base, leave = context.WithCancel(context.Background())
			prov.onCall = leave
		}
		ctx := withAppMeter(base, m)
		if res := srv.appLlmChat(ctx, loop.LiveRun{Ctx: ctx, Provider: prov, Model: "m1"}, mustAppLlm(t, `{"messages":[{"role":"user","content":"hi"}]}`)); !res.IsError {
			t.Errorf("%s: chat = %+v, want the failure", name, res)
		}
		if got := m.budget.state().TokensUsed > 0; got != tc.wantCharge {
			t.Errorf("%s: charged = %v, want %v", name, got, tc.wantCharge)
		}
		if reqs, _ := prov.requests(); tc.ctx == gone && len(reqs) != 0 {
			t.Errorf("%s: the provider got %d requests, want none", name, len(reqs))
		}
	}
}

// An Llm chat that panics after its attempt reached the provider, before the
// attempt was charged, still spends its admission estimate.
func TestAppLlm_APanickingChatSpendsItsEstimate(t *testing.T) {
	const input = `{"messages":[{"role":"user","content":"hi"}],"max_tokens":100}`
	var res tools.Result
	var self appSelf
	runAppModel(t, map[string][]string{"Llm": {"chat"}}, &config.AppModelBudget{Tokens: 100000}, nil,
		func(r *appModelRun) {
			r.srv.appRuns.llm = func(context.Context, loop.LiveRun, appLlmInput) tools.Result {
				panic("cut off after the provider got the request")
			}
			res = r.call("Llm", input)
			var refusal *appgrant.Error
			if self, refusal = r.srv.appRuns.self(context.Background(), r.key); refusal != nil {
				t.Errorf("self: %v", refusal)
			}
		})
	wantAppCode(t, "a panicking chat", res, AppCallFailed)
	if b := self.ModelBudget; b == nil || b.TokensUsed != appModelEstimateTokens(input)+100 {
		t.Errorf("self's model budget = %+v, want the estimate %d spent", b, appModelEstimateTokens(input)+100)
	}
}

// A fallback target the run's `use model:` denies is refused before it is
// called, and spends nothing: only the failed first attempt is charged.
func TestAppLlm_AFallbackTargetTheRunMayNotUseIsRefused(t *testing.T) {
	primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: errors.New("primary 503: overloaded")}
	next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}, usage: providers.Usage{InputTokens: 30, OutputTokens: 12}}
	srv := appChatServer(map[string]string{"primary": "openai", "next": "gemini"})
	m := &appMeter{budget: newAppBudget(&config.AppModelBudget{Tokens: 100000}, AppBindingKey{WorkspaceID: "ws", Gen: 1})}
	ctx := tools.WithRunPolicy(authz.WithMode(context.Background(), authz.ModeCompat), tools.RunPolicy{ACL: runACL(t,
		authz.Rule{Effect: authz.Deny, Actions: []string{"use"}, Resources: []string{"model:m2"}})})
	ctx = withAppMeter(ctx, m)
	res := srv.appLlmChat(ctx, appFallbackRun(primary, next, ctx), mustAppLlm(t, `{"messages":[{"role":"user","content":"hi"}]}`))
	if !res.IsError || !strings.Contains(res.Text, "fallback to next/m2 is refused") {
		t.Errorf("chat = %+v, want the failure with the refused fallback", res)
	}
	if reqs, _ := next.requests(); len(reqs) != 0 {
		t.Errorf("the denied target got %d requests, want none", len(reqs))
	}
	reqs, _ := primary.requests()
	if len(reqs) != 1 {
		t.Fatalf("primary requests = %d, want 1", len(reqs))
	}
	if got, want := m.budget.state().TokensUsed, usageest.Tokens(usageest.RequestBytes(reqs[0])); got != want {
		t.Errorf("tokens charged = %d, want %d (the failed first attempt only)", got, want)
	}
}

// A fallback attempt passes the tenant's and user's hard token limits as the
// first does: once the failed attempt takes the tenant past its limit, the
// fallback is refused unreached.
func TestAppLlm_AHardLimitRefusesAFallbackAttempt(t *testing.T) {
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "limits.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{Defaults: config.Defaults{Provider: "primary", Model: "m1"},
		Providers: map[string]config.ProviderConfig{"primary": {Driver: "openai"}, "next": {Driver: "gemini"}}}
	srv := New(cfg, &stubResolver{p: &appModelProvider{}}, nil, concurrency.New(2, 2, time.Second), st)
	hard := int64(10)
	srv.limits.PutLimit(store.TokenLimitRow{Scope: "operator", HardLimit: &hard})
	primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: errors.New("primary 503: overloaded")}
	next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}}
	m := &appMeter{budget: newAppBudget(&config.AppModelBudget{Tokens: 100000}, AppBindingKey{WorkspaceID: "ws", Gen: 1})}
	ctx := tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "t", UserID: "u"})
	ctx = withAppMeter(ctx, m)
	if dec := srv.limits.Check("t", "u"); !dec.Allowed {
		t.Fatal("the limit refuses before any call: the fixture tests nothing")
	}
	res := srv.appLlmChat(ctx, appFallbackRun(primary, next, ctx), mustAppLlm(t, `{"messages":[{"role":"user","content":"hello there, a longer prompt"}]}`))
	wantAppCode(t, "a fallback past the hard limit", res, AppTokenLimitExceeded)
	if reqs, _ := next.requests(); len(reqs) != 0 {
		t.Errorf("the fallback target got %d requests, want none", len(reqs))
	}
}

// appPanickingFallback runs a chat whose primary fails and whose fallback
// target panics once it has the request, and returns what the panic left:
// the meter, and the two providers.
func appPanickingFallback(t *testing.T, budget int64, in appLlmInput) (*appMeter, *appChatProvider, *appChatProvider) {
	t.Helper()
	primary := &appChatProvider{id: "primary", caps: providers.Capabilities{Streaming: true}, callErr: errors.New("primary 503: overloaded")}
	next := &appChatProvider{id: "next", caps: providers.Capabilities{Streaming: true}, onCall: func() { panic("cut off after the provider got the request") }}
	srv := appChatServer(map[string]string{"primary": "openai", "next": "gemini"})
	m := &appMeter{budget: newAppBudget(&config.AppModelBudget{Tokens: budget}, AppBindingKey{WorkspaceID: "ws", Gen: 1})}
	ctx := withAppMeter(context.Background(), m)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the fallback attempt did not panic: the fixture tests nothing")
			}
		}()
		srv.appLlmChat(ctx, appFallbackRun(primary, next, ctx), in)
	}()
	return m, primary, next
}

// A fallback attempt that panics gives its reservation back: the binding's
// budget is not left short of it for the rest of the binding's life.
func TestAppLlm_APanickingFallbackLeavesNoReservation(t *testing.T) {
	const input = `{"messages":[{"role":"user","content":"hi"}],"max_tokens":100}`
	in := mustAppLlm(t, input)
	in.est = appModelEstimateTokens(input) + int64(in.MaxTokens)
	m, _, _ := appPanickingFallback(t, 100000, in)
	left := m.budget.tokens - m.budget.state().TokensUsed
	release, refusal := m.budget.reserve(left)
	if refusal != nil {
		t.Fatalf("a reservation of all %d tokens left = %v: the panicking attempt's reservation leaked", left, refusal)
	}
	release()
}

// A fallback attempt that panics after reaching its provider is charged by
// its request's size, though the failed first attempt already charged the
// call: each attempt is settled on its own.
func TestAppLlm_APanickingFallbackAttemptIsCharged(t *testing.T) {
	const input = `{"messages":[{"role":"user","content":"hi"}],"max_tokens":100}`
	in := mustAppLlm(t, input)
	in.est = appModelEstimateTokens(input) + int64(in.MaxTokens)
	m, primary, next := appPanickingFallback(t, 100000, in)
	first, _ := primary.requests()
	second, _ := next.requests()
	if len(first) != 1 || len(second) != 1 {
		t.Fatalf("requests = %d and %d, want one each", len(first), len(second))
	}
	// The failed first attempt by its size; the panicking one by its
	// admission estimate, as it may have produced up to max_tokens.
	want := usageest.Tokens(usageest.RequestBytes(first[0])) + in.est
	if got := m.budget.state().TokensUsed; got != want {
		t.Errorf("tokens charged = %d, want %d", got, want)
	}
}
