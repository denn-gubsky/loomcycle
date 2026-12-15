package http

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	storesqlite "github.com/denn-gubsky/loomcycle/internal/store/sqlite"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// waitThenAnswerProvider asks for one Context op=wait, then ends its turn,
// recording what it was sent.
type waitThenAnswerProvider struct {
	scriptedProvider
	mu   sync.Mutex
	reqs []providers.Request
}

func (p *waitThenAnswerProvider) Call(ctx context.Context, req providers.Request) (<-chan providers.Event, error) {
	p.mu.Lock()
	p.reqs = append(p.reqs, req)
	p.mu.Unlock()
	return p.scriptedProvider.Call(ctx, req)
}

// A message sent to a run blocked in Context op=wait ends the wait, and the
// run's next model call has it: the wait reads the run's own steer queue
// without taking from it (RFC II).
func TestContextWait_ASteerEndsTheWaitAndReachesTheNextCall(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Agents = map[string]config.AgentDef{"default": {Model: "stub-model", Tools: []string{"Context"}}}
	usage := &providers.Usage{InputTokens: 1, OutputTokens: 1}
	prov := &waitThenAnswerProvider{scriptedProvider: scriptedProvider{
		scripts: [][]providers.Event{{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_wait", Name: "Context", Input: json.RawMessage(`{"op":"wait","ms":20000}`)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: usage},
		}},
		defaultS: []providers.Event{
			{Type: providers.EventText, Text: "ok"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: usage},
		},
	}}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{&builtin.Context{WaitCapMs: 60_000}}, concurrency.New(8, 8, 5*time.Second), st)
	reg := steer.NewRegistry(0)
	srv.SetSteerRegistry(reg)

	var runID string
	err = srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), runner.RunInput{
		Agent:    "default",
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	}, runner.RunCallbacks{
		OnRegistered: func(_, rid, _, _ string) { runID = rid },
		OnEvent: func(ev providers.Event) {
			// The call is announced after this iteration's read of the queue
			// and before the tool runs, so the message is the wait's to see.
			if ev.Type == providers.EventToolCall {
				if ok, err := reg.Push(context.Background(), runID, steer.Message{Text: "stop waiting"}); !ok || err != nil {
					t.Errorf("push: %v %v", ok, err)
				}
			}
		},
	})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	prov.mu.Lock()
	defer prov.mu.Unlock()
	if len(prov.reqs) != 2 {
		t.Fatalf("%d model calls, want 2", len(prov.reqs))
	}
	var result, sent string
	for _, m := range prov.reqs[1].Messages {
		for _, c := range m.Content {
			switch {
			case c.Type == "tool_result":
				result = c.Text
			case m.Role == "user" && strings.Contains(c.Text, "stop waiting"):
				sent = c.Text
			}
		}
	}
	if !strings.Contains(result, `"ended_by":"steer"`) {
		t.Errorf("the wait answered %q, want ended_by steer", result)
	}
	if sent == "" {
		t.Error("the message that ended the wait never reached the model")
	}
}

// inputProbe records whether the calling run's steer signal reports input.
type inputProbe struct{ seen []bool }

func (p *inputProbe) Name() string                 { return "InputProbe" }
func (p *inputProbe) Description() string          { return "" }
func (p *inputProbe) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (p *inputProbe) Execute(ctx context.Context, _ json.RawMessage) (tools.Result, error) {
	waiting := false
	if sig := tools.SteerSignalFromContext(ctx); sig != nil {
		_, waiting = sig.InputWatch()
	}
	p.seen = append(p.seen, waiting)
	return tools.Result{Text: "ok"}, nil
}

// A sub-agent's ctx descends from its parent's, but a message waiting for the
// parent is not the child's: it must not end the child's wait.
func TestContextWait_ASubAgentDoesNotSeeItsParentsInput(t *testing.T) {
	cfg := makeBaseConfig()
	cfg.Defaults.Provider = "scripted"
	cfg.Agents = map[string]config.AgentDef{
		"parent": {Model: "stub-model", Tools: []string{"Agent"}},
		"child":  {Model: "stub-model", Tools: []string{"InputProbe"}},
	}
	usage := &providers.Usage{InputTokens: 1, OutputTokens: 1}
	call := func(name, input string) []providers.Event {
		return []providers.Event{
			{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_" + name, Name: name, Input: json.RawMessage(input)}},
			{Type: providers.EventDone, StopReason: "tool_use", Usage: usage},
		}
	}
	prov := &scriptedProvider{
		scripts: [][]providers.Event{call("Agent", `{"name":"child","prompt":"hi"}`), call("InputProbe", `{}`)},
		defaultS: []providers.Event{
			{Type: providers.EventText, Text: "ok"},
			{Type: providers.EventDone, StopReason: "end_turn", Usage: usage},
		},
	}
	st, err := storesqlite.Open(filepath.Join(t.TempDir(), "wait.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	probe := &inputProbe{}
	srv := New(cfg, &stubResolver{p: prov}, []tools.Tool{probe}, concurrency.New(8, 8, 5*time.Second), st)
	reg := steer.NewRegistry(0)
	srv.SetSteerRegistry(reg)

	var runID string
	pushed := false
	err = srv.RunOnce(authz.WithMode(context.Background(), authz.ModeCompat), runner.RunInput{
		Agent:    "parent",
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	}, runner.RunCallbacks{
		OnRegistered: func(_, rid, _, _ string) { runID = rid },
		OnEvent: func(ev providers.Event) {
			if ev.Type == providers.EventToolCall && !pushed {
				pushed = true
				if ok, err := reg.Push(context.Background(), runID, steer.Message{Text: "for the parent"}); !ok || err != nil {
					t.Errorf("push: %v %v", ok, err)
				}
			}
		},
	})
	if err != nil || !pushed {
		t.Fatalf("run: %v (pushed %v)", err, pushed)
	}
	if len(probe.seen) != 1 || probe.seen[0] {
		t.Errorf("the child's calls saw input waiting = %v, want one call that saw none", probe.seen)
	}
}
