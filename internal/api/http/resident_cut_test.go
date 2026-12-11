package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// A resident child whose turn the provider cut at the output limit hands that
// turn back marked as cut — an error naming stop_reason=max_tokens and saying
// it was cancelled, with what it wrote kept — on open, send and poll alike.
// The child stays open; a turn that ends as usual is unchanged.

// laterCutProvider answers a resident child's first instruction, then cuts
// its answer at the output limit once told to "write it all".
type laterCutProvider struct{ cutProvider }

func (p laterCutProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	if len(req.System) == 0 || !strings.Contains(req.System[0].Text, "you are cut later") {
		return p.cutProvider.Call(ctx, req)
	}
	last := req.Messages[len(req.Messages)-1]
	writeAll := false
	for _, b := range last.Content {
		writeAll = writeAll || strings.Contains(b.Text, "write it all")
	}
	events := []providers.Event{
		{Type: providers.EventText, Text: "first answer"},
		{Type: providers.EventDone, StopReason: "end_turn", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
	}
	if writeAll {
		events = []providers.Event{
			{Type: providers.EventText, Text: "half of it"},
			{Type: providers.EventDone, StopReason: "max_tokens", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 8192}},
		}
	}
	ch := make(chan providers.Event, len(events))
	for _, ev := range events {
		ch <- ev
	}
	close(ch)
	return ch, nil
}

func cutResidentServer(t *testing.T) *Server {
	t.Helper()
	cfg := makeBaseConfig()
	cfg.Agents = map[string]config.AgentDef{
		"cutpartial": {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are cut partial"},
		"cut-later":  {Model: "stub-model", Tools: []string{}, SystemPrompt: "you are cut later"},
	}
	srv, _ := makeServer(t, laterCutProvider{}, cfg)
	srv.SetSteerRegistry(steer.NewRegistry(0))
	return srv
}

func TestResidentCut_OpenWhoseTurnWasCutSaysSo(t *testing.T) {
	srv := cutResidentServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	res, err := agentToolOf(t, srv).Execute(ctx, json.RawMessage(`{"op":"open","name":"cutpartial","prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Errorf("open whose first turn was cut = %q, reads as a finished turn", res.Text)
	}
	assertCut(t, "open of a cut turn", res.Text, `{"items":[1,2`)
}

func TestResidentCut_SendWhoseTurnWasCutSaysSoAndTheChildStaysOpen(t *testing.T) {
	srv := cutResidentServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	agent := agentToolOf(t, srv)

	res, err := agent.Execute(ctx, json.RawMessage(`{"op":"open","name":"cut-later","prompt":"start"}`))
	if err != nil {
		t.Fatal(err)
	}
	var env residentEnvelope
	if res.IsError || json.Unmarshal([]byte(res.Text), &env) != nil || env.State != "awaiting_input" || env.Output != "first answer" {
		t.Fatalf("open = error:%v %q, want it parked with its first answer", res.IsError, res.Text)
	}

	res, err = agent.Execute(ctx, json.RawMessage(`{"op":"send","child_run_id":"`+env.ChildRunID+`","prompt":"write it all"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, env.ChildRunID) {
		t.Errorf("send whose turn was cut = error:%v %q, want an error naming the child", res.IsError, res.Text)
	}
	assertCut(t, "send of a cut turn", res.Text, "half of it")

	// poll with child_run_id reads the same turn the same way.
	res, err = agent.Execute(ctx, json.RawMessage(`{"op":"poll","child_run_id":"`+env.ChildRunID+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	assertCut(t, "poll of a cut turn", res.Text, "half of it")

	// The child is still open: the next send takes a turn as usual.
	res, err = agent.Execute(ctx, json.RawMessage(`{"op":"send","child_run_id":"`+env.ChildRunID+`","prompt":"shorter please"}`))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError || json.Unmarshal([]byte(res.Text), &env) != nil || env.State != "awaiting_input" || env.Output != "first answer" {
		t.Errorf("send after a cut turn = error:%v %q, want an ordinary parked turn", res.IsError, res.Text)
	}
	_, _ = agent.Execute(ctx, json.RawMessage(`{"op":"close","child_run_id":"`+env.ChildRunID+`"}`))
}

// A run-wide poll lists a resident child whose last turn was cut as
// cancelled, status max_tokens, with what it wrote.
func TestResidentCut_PollRowOfACutTurnIsCancelled(t *testing.T) {
	srv := cutResidentServer(t)
	ctx, _ := lockedParentCtx(t, srv)
	bg := tools.NewBackground(context.Background())
	defer bg.Close(nil)
	ctx = tools.WithBackground(ctx, bg)
	agent := agentToolOf(t, srv)

	res, err := agent.Execute(ctx, json.RawMessage(`{"op":"open","name":"cut-later","prompt":"start"}`))
	if err != nil {
		t.Fatal(err)
	}
	var env residentEnvelope
	if json.Unmarshal([]byte(res.Text), &env) != nil || env.ChildRunID == "" {
		t.Fatalf("open = %q", res.Text)
	}
	_, _ = agent.Execute(ctx, json.RawMessage(`{"op":"send","child_run_id":"`+env.ChildRunID+`","prompt":"write it all"}`))
	res, err = agent.Execute(ctx, json.RawMessage(`{"op":"poll","child_run_ids":["`+env.ChildRunID+`"]}`))
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		Children []struct {
			State  string `json:"state"`
			Status string `json:"status"`
			Error  string `json:"error"`
			Output string `json:"output"`
		} `json:"children"`
	}
	if err := json.Unmarshal([]byte(res.Text), &p); err != nil || len(p.Children) != 1 {
		t.Fatalf("poll = %q (%v)", res.Text, err)
	}
	r := p.Children[0]
	if r.State != tools.ChildCancelled || r.Status != "max_tokens" || !strings.Contains(r.Output, "half of it") {
		t.Errorf("row = %+v, want cancelled, status max_tokens, the partial text", r)
	}
	assertCut(t, "resident poll row error", r.Error, "")
	_, _ = agent.Execute(ctx, json.RawMessage(`{"op":"close","child_run_id":"`+env.ChildRunID+`"}`))
}
