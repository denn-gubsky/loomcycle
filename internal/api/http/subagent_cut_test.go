package http

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// cutProvider answers three kinds of child. "you are cut empty" is stopped by
// the provider at its output limit before any text arrived; "you are cut
// partial" is stopped there part-way through its answer; "you are whole"
// finishes normally. Every turn reports its usage on the done event, as a
// real driver does.
type cutProvider struct{}

func (cutProvider) ID() string                  { return "stub" }
func (cutProvider) Probe(context.Context) error { return nil }
func (cutProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (cutProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (cutProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	system := ""
	if len(req.System) > 0 {
		system = req.System[0].Text
	}
	usage := &providers.Usage{InputTokens: 10, OutputTokens: 8192}
	var events []providers.Event
	switch {
	case strings.Contains(system, "you are the parent") && len(req.Messages) > 1:
		events = []providers.Event{
			{Type: providers.EventText, Text: "parent done"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 10, OutputTokens: 2}},
		}
	case strings.Contains(system, "you are the parent"):
		events = []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_fan", Name: "Agent", Input: json.RawMessage(
				`{"op":"parallel_spawn","spawns":[{"name":"cutpartial","prompt":"x"}]}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 10, OutputTokens: 2}},
		}
	case strings.Contains(system, "you are cut empty"):
		events = []providers.Event{{Type: providers.EventDone, StopReason: "max_tokens", Usage: usage}}
	case strings.Contains(system, "you are cut partial"):
		events = []providers.Event{
			{Type: providers.EventText, Text: `{"items":[1,2`},
			{Type: providers.EventDone, StopReason: "max_tokens", Usage: usage},
		}
	default:
		events = []providers.Event{
			{Type: providers.EventText, Text: "whole answer"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 10, OutputTokens: 2}},
		}
	}
	ch := make(chan providers.Event, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func cutServer(t *testing.T) *Server {
	t.Helper()
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{
		"cutempty":   {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are cut empty"},
		"cutpartial": {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are cut partial"},
		"whole":      {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are whole"},
	}
	srv, _ := makeServer(t, cutProvider{}, cfg)
	return srv
}

// wholeOutput is the text a normally finished child hands back, exactly: the
// attribution line and its answer, nothing else.
var wholeOutput = regexp.MustCompile(`\A\[sub-agent agent_id=a_[0-9a-f]+ run_id=r_[0-9a-f]+\]\nwhole answer\z`)

// assertCut checks what a parent is told of a child cut at max_tokens: the
// stop reason named, the answer said to be cut, the child said to be
// cancelled, and what text arrived kept.
func assertCut(t *testing.T, what, text, kept string) {
	t.Helper()
	if !strings.Contains(text, "was cancelled") || !strings.Contains(text, "stop_reason=max_tokens") ||
		!strings.Contains(text, "cut at the model's output limit") {
		t.Errorf("%s = %q, want it cancelled, the stop reason named and the answer said to be cut", what, text)
	}
	if kept != "" && !strings.Contains(text, kept) {
		t.Errorf("%s = %q, want the partial answer %q kept", what, text, kept)
	}
}

// A blocking spawn of a child cut at its output limit is an error saying the
// child was cancelled because its answer was cut, whether it wrote nothing or
// part of its answer (kept); a child that finished is handed back byte for
// byte as before.
func TestSubAgentCut_SpawnSaysTheChildWasCancelledByTheCut(t *testing.T) {
	srv := cutServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	agent := agentToolOf(t, srv)
	spawn := func(name string) tools.Result {
		t.Helper()
		res, err := agent.Execute(ctx, json.RawMessage(`{"op":"spawn","name":"`+name+`","prompt":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	res := spawn("cutempty")
	if !res.IsError {
		t.Errorf("spawn of an empty cut child = %q, reads as a success", res.Text)
	}
	assertCut(t, "spawn of an empty cut child", res.Text, "")
	res = spawn("cutpartial")
	if !res.IsError {
		t.Errorf("spawn of a partly cut child = %q, reads as a success", res.Text)
	}
	assertCut(t, "spawn of a partly cut child", res.Text, `{"items":[1,2`)

	if res := spawn("whole"); res.IsError || !wholeOutput.MatchString(res.Text) {
		t.Errorf("spawn of a finished child = error:%v %q, want exactly its attribution line and answer", res.IsError, res.Text)
	}
}

// With result "object" a cut child's status is cancelled, its stop_reason
// max_tokens, its error says it was cut, and its final_text is what it wrote
// before the cut. A finished child's object is unchanged.
func TestSubAgentCut_SpawnObjectIsCancelledWithStopReasonMaxTokens(t *testing.T) {
	srv := cutServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	agent := agentToolOf(t, srv)
	spawn := func(name string) map[string]any {
		t.Helper()
		res, err := agent.Execute(ctx, json.RawMessage(`{"op":"spawn","name":"`+name+`","prompt":"x","result":"object"}`))
		if err != nil || res.IsError {
			t.Fatalf("spawn %s = %q (%v)", name, res.Text, err)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(res.Text), &obj); err != nil {
			t.Fatalf("object %q: %v", res.Text, err)
		}
		return obj
	}
	obj := spawn("cutpartial")
	e, _ := obj["error"].(string)
	if obj["status"] != "cancelled" || obj["stop_reason"] != "max_tokens" || obj["final_text"] != `{"items":[1,2` {
		t.Errorf("cut object = %v, want status cancelled, stop_reason max_tokens, the bare partial answer", obj)
	}
	assertCut(t, "cut object's error", e, "")
	if obj := spawn("whole"); obj["status"] != "completed" || obj["error"] != nil || obj["final_text"] != "whole answer" {
		t.Errorf("finished object = %v, want completed with its answer", obj)
	}
}

// A wait-mode parallel_spawn row of a cut child is not ok, status
// cancelled, an error naming stop_reason=max_tokens saying it was cancelled by the cut, and what it wrote
// kept as output. A finished sibling's row is unchanged.
func TestSubAgentCut_ParallelSpawnRowIsNotOkAndKeepsTheText(t *testing.T) {
	srv := cutServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	res, err := agentToolOf(t, srv).Execute(ctx, json.RawMessage(
		`{"op":"parallel_spawn","spawns":[{"name":"cutempty","prompt":"x"},{"name":"cutpartial","prompt":"y"},{"name":"whole","prompt":"z"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Results []builtin.ParallelSpawnResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil || len(env.Results) != 3 {
		t.Fatalf("envelope = %s (%v)", res.Text, err)
	}
	for i, kept := range []string{"", `{"items":[1,2`} {
		r := env.Results[i]
		if r.Ok || r.Status != "cancelled" || r.RunID == "" {
			t.Errorf("cut row %d = %+v, want ok:false status cancelled", i, r)
		}
		assertCut(t, "cut row error", r.Error, "")
		if kept != "" && !strings.Contains(r.Output, kept) {
			t.Errorf("cut row %d output = %q, want %q kept", i, r.Output, kept)
		}
	}
	if w := env.Results[2]; !w.Ok || w.Status != "" || w.Error != "" || !wholeOutput.MatchString(w.Output) {
		t.Errorf("finished row = %+v, want its output exactly as before", w)
	}
}

// A poll-mode child cut at its output limit reads cancelled, status
// max_tokens, with an error saying it was cut and what it wrote kept, on
// op=poll with wait all. A finished sibling reads completed as before.
func TestSubAgentCut_PollRowIsCancelledAndKeepsTheText(t *testing.T) {
	srv := cutServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	life, end := context.WithCancel(context.Background())
	defer end()
	bg := tools.NewBackground(life)
	defer bg.Close(nil)
	ctx = tools.WithBackground(ctx, bg)
	ctx = tools.WithIterationBudget(ctx, 1, 10, false)
	agent := agentToolOf(t, srv)

	start, err := agent.Execute(ctx, json.RawMessage(
		`{"op":"parallel_spawn","mode":"poll","spawns":[{"name":"cutempty","prompt":"x"},{"name":"cutpartial","prompt":"y"},{"name":"whole","prompt":"z"}]}`))
	if err != nil || start.IsError {
		t.Fatalf("poll-mode parallel_spawn = %q (%v)", start.Text, err)
	}
	var batch struct {
		BatchID string `json:"batch_id"`
	}
	if err := json.Unmarshal([]byte(start.Text), &batch); err != nil || batch.BatchID == "" {
		t.Fatalf("batch answer = %s (%v)", start.Text, err)
	}
	type row struct {
		Index  *int   `json:"index"`
		State  string `json:"state"`
		Output string `json:"output"`
		Error  string `json:"error"`
		Status string `json:"status"`
	}
	var rows []row
	for deadline := time.Now().Add(10 * time.Second); ; {
		res, err := agent.Execute(ctx, json.RawMessage(`{"op":"poll","batch_id":"`+batch.BatchID+`","wait":"all","wait_ms":5000}`))
		if err != nil || res.IsError {
			t.Fatalf("poll = %q (%v)", res.Text, err)
		}
		var p struct {
			Children []row `json:"children"`
			Pending  int   `json:"pending"`
		}
		if err := json.Unmarshal([]byte(res.Text), &p); err != nil {
			t.Fatalf("poll answer %q: %v", res.Text, err)
		}
		if p.Pending == 0 {
			rows = p.Children
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("children still pending: %s", res.Text)
		}
	}
	if len(rows) != 3 {
		t.Fatalf("rows = %+v, want 3", rows)
	}
	for _, r := range rows {
		if r.Index == nil {
			t.Errorf("row = %+v, want an index", r)
			continue
		}
		switch *r.Index {
		case 0, 1:
			if r.State != tools.ChildCancelled || r.Status != "max_tokens" {
				t.Errorf("cut poll row = %+v, want cancelled, status max_tokens", r)
			}
			assertCut(t, "cut poll row error", r.Error, "")
			if *r.Index == 1 && !strings.Contains(r.Output, `{"items":[1,2`) {
				t.Errorf("partly cut poll row output = %q, want the partial answer kept", r.Output)
			}
		default:
			if r.State != tools.ChildCompleted || r.Status != "" || r.Error != "" || !wholeOutput.MatchString(r.Output) {
				t.Errorf("finished poll row = %+v, want completed with its output exactly as before", r)
			}
		}
	}
}

// A cut child read back from its run row after a restore — the poll-mode
// resume and the fan-out reconcile — is told cancelled by the cut, as the
// live call tells it.
func TestSubAgentCut_RestoredChildIsToldCancelledByTheCut(t *testing.T) {
	srv := cutServer(t)
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	sess, _ := srv.store.CreateSession(ctx, "", "cutpartial", "alice")
	child, err := srv.store.CreateRun(ctx, sess.ID, store.RunIdentity{AgentID: "a_cut_restored", UserID: "alice", Model: "stub-model"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.store.FinishRun(ctx, child.ID, store.RunCompleted, "max_tokens",
		store.Usage{Result: json.RawMessage(`{"final_text":"part of it"}`)}, ""); err != nil {
		t.Fatal(err)
	}
	child, err = srv.store.GetRun(ctx, child.ID)
	if err != nil {
		t.Fatal(err)
	}
	state, res := srv.restoredAgentEnding(ctx, child, tools.ChildSpec{RunID: child.ID, Agent: "cutpartial", Index: -1})
	if state != tools.ChildCancelled || res.Status != "max_tokens" || !strings.Contains(res.Output, "part of it") {
		t.Errorf("restored ending = %s %+v, want cancelled, status max_tokens, the partial answer kept", state, res)
	}
	assertCut(t, "restored poll-mode ending error", res.Error, "")
	r := srv.awaitChildResult(ctx, 0, "cutpartial", child.ID, 0)
	if r.Ok || r.Status != "cancelled" {
		t.Errorf("reconcile row = %+v, want ok:false status cancelled", r)
	}
	assertCut(t, "fan-out reconcile row error", r.Error, "")
}

// The ledger result row of a cut wait-mode parallel_spawn child records the
// row the parent was given — ok:false, status cancelled, the error and what
// it wrote — so a parent resumed from a snapshot answers it the same way.
func TestSubAgentCut_LedgerRowRecordsTheCancelledRow(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{
		"parent":     {Model: "stub-model", Tools: []string{"Agent"}, SystemPrompt: "you are the parent", MaxConcurrentChildren: 4},
		"cutpartial": {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are cut partial"},
	}
	srv, _ := makeServer(t, cutProvider{}, cfg)
	ts := httptest.NewServer(srv.Mux())
	defer ts.Close()
	resp, err := http.Post(ts.URL+"/v1/runs", "application/json", strings.NewReader(
		`{"agent":"parent","agent_id":"a_fan_cut","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "parent done") {
		t.Fatalf("status = %d, body=%s", resp.StatusCode, body)
	}
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	parent, err := srv.store.GetRunByAgentID(ctx, "a_fan_cut")
	if err != nil {
		t.Fatal(err)
	}
	events, err := srv.store.GetTranscript(ctx, parent.SessionID)
	if err != nil {
		t.Fatal(err)
	}
	var rows []providers.SpawnChildEventInfo
	for _, e := range events {
		var pe providers.Event
		if e.RunID == parent.ID && e.Type == string(providers.EventSpawnChildResult) && json.Unmarshal(e.Payload, &pe) == nil && pe.SpawnChild != nil {
			rows = append(rows, *pe.SpawnChild)
		}
	}
	if len(rows) != 1 || rows[0].Ok || rows[0].Status != "cancelled" || !strings.Contains(rows[0].Output, `{"items":[1,2`) {
		t.Fatalf("result rows = %+v, want one, ok:false status cancelled with the partial answer", rows)
	}
	assertCut(t, "ledger row error", rows[0].Error, "")
}
