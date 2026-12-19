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
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/appgrant"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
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
