package http

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/teamrun"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A child the model stopped on refusal, model_context_window_exceeded or
// content_filter did not finish its answer. Its parent is told it was
// cancelled, with its own stop reason named and what it wrote kept, on the
// same paths a child cut at max_tokens is (#3457).

// abnormalStops are the stop reasons treated as an unfinished answer, beside
// max_tokens.
var abnormalStops = []string{"refusal", "model_context_window_exceeded", "content_filter",
	// Gemini's (gemini.mapStopReason), one of each kind of hint.
	"safety", "recitation", "other", "malformed_function_call", "pup_limited_disabled"}

// abnormalStopProvider ends every child's turn with the stop reason its
// system prompt names ("stop with <reason>"), after a little text.
type abnormalStopProvider struct{}

func (abnormalStopProvider) ID() string                  { return "stub" }
func (abnormalStopProvider) Probe(context.Context) error { return nil }
func (abnormalStopProvider) ListModels(context.Context) ([]string, error) {
	return []string{"stub-model"}, nil
}
func (abnormalStopProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Streaming: true}
}

func (abnormalStopProvider) Call(_ context.Context, req providers.Request) (<-chan providers.Event, error) {
	reason := "end_turn"
	if len(req.System) > 0 {
		if _, r, ok := strings.Cut(req.System[0].Text, "stop with "); ok {
			reason = r
		}
	}
	ch := make(chan providers.Event, 2)
	ch <- providers.Event{Type: providers.EventText, Text: "partial words"}
	ch <- providers.Event{Type: providers.EventDone, StopReason: reason, Usage: &providers.Usage{InputTokens: 5, OutputTokens: 2}}
	close(ch)
	return ch, nil
}

func abnormalStopServer(t *testing.T) *Server {
	t.Helper()
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{"whole": {Model: "stub-model", Tools: []string{}, SystemPrompt: "stop with end_turn"}}
	for _, r := range abnormalStops {
		cfg.Agents[r] = config.AgentDef{Model: "stub-model", Tools: []string{}, SystemPrompt: "stop with " + r}
	}
	srv, _ := makeServer(t, abnormalStopProvider{}, cfg)
	return srv
}

// assertStopped checks what a parent is told of a child the model stopped on
// reason: cancelled, the stop reason named, its text kept when kept is set.
func assertStopped(t *testing.T, what, reason, text string, kept bool) {
	t.Helper()
	if !strings.Contains(text, "was cancelled") || !strings.Contains(text, "stop_reason="+reason) {
		t.Errorf("%s = %q, want it cancelled with stop_reason=%s named", what, text, reason)
	}
	if kept && !strings.Contains(text, "partial words") {
		t.Errorf("%s = %q, want what it wrote kept", what, text)
	}
}

func TestSubAgentAbnormalStop_SpawnSaysTheChildWasCancelled(t *testing.T) {
	srv := abnormalStopServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	agent := agentToolOf(t, srv)
	for _, reason := range abnormalStops {
		res, err := agent.Execute(ctx, json.RawMessage(`{"op":"spawn","name":"`+reason+`","prompt":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Errorf("spawn of a child stopped on %s = %q, reads as a success", reason, res.Text)
		}
		assertStopped(t, "spawn "+reason, reason, res.Text, true)

		res, err = agent.Execute(ctx, json.RawMessage(`{"op":"spawn","name":"`+reason+`","prompt":"x","result":"object"}`))
		if err != nil || res.IsError {
			t.Fatalf("object spawn %s = %q (%v)", reason, res.Text, err)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(res.Text), &obj); err != nil {
			t.Fatal(err)
		}
		e, _ := obj["error"].(string)
		if obj["status"] != "cancelled" || obj["stop_reason"] != reason || obj["final_text"] != "partial words" {
			t.Errorf("object of a child stopped on %s = %v, want status cancelled, its stop_reason, its text", reason, obj)
		}
		assertStopped(t, "object error "+reason, reason, e, false)
	}
	if res, _ := agent.Execute(ctx, json.RawMessage(`{"op":"spawn","name":"whole","prompt":"x"}`)); res.IsError || !strings.HasSuffix(res.Text, "]\npartial words") {
		t.Errorf("spawn of a child that finished = error:%v %q, want its answer as before", res.IsError, res.Text)
	}
}

func TestSubAgentAbnormalStop_ParallelSpawnAndPollRowsAreCancelled(t *testing.T) {
	srv := abnormalStopServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	agent := agentToolOf(t, srv)
	spawns := make([]string, 0, len(abnormalStops))
	for _, r := range abnormalStops {
		spawns = append(spawns, `{"name":"`+r+`","prompt":"x"}`)
	}
	res, err := agent.Execute(ctx, json.RawMessage(`{"op":"parallel_spawn","spawns":[`+strings.Join(spawns, ",")+`]}`))
	if err != nil {
		t.Fatal(err)
	}
	var env struct {
		Results []builtin.ParallelSpawnResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(res.Text), &env); err != nil || len(env.Results) != len(abnormalStops) {
		t.Fatalf("envelope = %s (%v)", res.Text, err)
	}
	for i, r := range env.Results {
		if r.Ok || r.Status != "cancelled" || !strings.Contains(r.Output, "partial words") {
			t.Errorf("row of a child stopped on %s = %+v, want ok:false status cancelled with its text", abnormalStops[i], r)
		}
		assertStopped(t, "row error", abnormalStops[i], r.Error, false)
	}

	life, end := context.WithCancel(context.Background())
	defer end()
	bg := tools.NewBackground(life)
	defer bg.Close(nil)
	pctx := tools.WithIterationBudget(tools.WithBackground(ctx, bg), 1, 10, false)
	start, err := agent.Execute(pctx, json.RawMessage(`{"op":"parallel_spawn","mode":"poll","spawns":[`+strings.Join(spawns, ",")+`]}`))
	if err != nil || start.IsError {
		t.Fatalf("poll-mode parallel_spawn = %q (%v)", start.Text, err)
	}
	var batch struct {
		BatchID string `json:"batch_id"`
	}
	_ = json.Unmarshal([]byte(start.Text), &batch)
	type row struct {
		Index  *int   `json:"index"`
		State  string `json:"state"`
		Status string `json:"status"`
		Error  string `json:"error"`
		Output string `json:"output"`
	}
	var rows []row
	for deadline := time.Now().Add(10 * time.Second); ; {
		res, err := agent.Execute(pctx, json.RawMessage(`{"op":"poll","batch_id":"`+batch.BatchID+`","wait":"all","wait_ms":5000}`))
		if err != nil || res.IsError {
			t.Fatalf("poll = %q (%v)", res.Text, err)
		}
		var p struct {
			Children []row `json:"children"`
			Pending  int   `json:"pending"`
		}
		if err := json.Unmarshal([]byte(res.Text), &p); err != nil {
			t.Fatal(err)
		}
		if p.Pending == 0 {
			rows = p.Children
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("still pending: %s", res.Text)
		}
	}
	for _, r := range rows {
		reason := abnormalStops[*r.Index]
		if r.State != tools.ChildCancelled || r.Status != reason || !strings.Contains(r.Output, "partial words") {
			t.Errorf("poll row of a child stopped on %s = %+v, want cancelled, status %s, its text", reason, r, reason)
		}
		assertStopped(t, "poll row error", reason, r.Error, false)
	}
}

// A team member the provider stopped on one of these is a cancelled member to
// its walk, as one cut at max_tokens is (#3462), its own stop reason named.
func TestTeamMember_AnAbnormallyStoppedMemberIsCancelled(t *testing.T) {
	srv := abnormalStopServer(t)
	for _, reason := range abnormalStops {
		res, err := srv.runTeamMember(authz.WithMode(context.Background(), authz.ModeCompat), reason, teamrun.Prompt{Input: "go"}, "")
		var cut *builtin.ChildCutError
		if !errors.As(err, &cut) || res.Status != string(store.RunCancelled) || res.Output != "partial words" {
			t.Errorf("member stopped on %s = %+v, %v; want a cancelled member with its text", reason, res, err)
			continue
		}
		assertStopped(t, "member error "+reason, reason, err.Error(), false)
	}
}

// A resident child's turn the provider stopped on one of these is handed back
// marked, as a turn cut at max_tokens is (#3464), its own stop reason named.
func TestResidentAbnormalStop_OpenWhoseTurnStoppedSaysSo(t *testing.T) {
	srv := abnormalStopServer(t)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	ctx, _ := lockedParentCtx(t, srv)
	agent := agentToolOf(t, srv)
	for _, reason := range abnormalStops {
		res, err := agent.Execute(ctx, json.RawMessage(`{"op":"open","name":"`+reason+`","prompt":"x"}`))
		if err != nil {
			t.Fatal(err)
		}
		if !res.IsError {
			t.Errorf("open whose turn stopped on %s = %q, reads as a finished turn", reason, res.Text)
		}
		assertStopped(t, "open "+reason, reason, res.Text, true)
	}
}
