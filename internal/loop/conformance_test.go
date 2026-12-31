package loop_test

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/providers/conformance"
	"github.com/denn-gubsky/loomcycle/internal/tools"

	_ "github.com/denn-gubsky/loomcycle/internal/providers/anthropic"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/deepseek"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/gemini"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/llamacpp"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/ollama"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/openai"
	_ "github.com/denn-gubsky/loomcycle/internal/providers/vllm"
)

// recordedTool counts the calls of one tool the recordings name.
type recordedTool struct {
	name  string
	calls atomic.Int64
}

func (r *recordedTool) Name() string                 { return r.name }
func (r *recordedTool) Description() string          { return "a tool the recordings call" }
func (r *recordedTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (r *recordedTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	r.calls.Add(1)
	return tools.Result{Text: "sunny"}, nil
}

// TestLoops_AnswerEveryRecordedStream runs the conformance cases through the
// real drivers into both loops: a whole answer completes the run, with its
// tool run, and a call that did not finish fails it, with no tool run.
//
// A case the driver itself does not handle yet (its Gaps, which the driver's
// own test holds it to) is left out here, and comes in when the gap goes. Idle
// is the exception in the append loop, which fails a stream that closed without
// a terminal event. The stateful loop has no such check: it takes the lost
// error for a reply it cannot use, and asks the model again.
func TestLoops_AnswerEveryRecordedStream(t *testing.T) {
	stateful := config.ContextModeStateful
	for _, mode := range []struct {
		name  string
		ctx   *config.Context
		cases []conformance.Case
	}{
		{"append", nil, append(conformance.Recorded(), conformance.Failures()...)},
		// The stateful loop always forces emit_state; the other whole answers
		// are not ones it asks for.
		{"stateful", &config.Context{Mode: &stateful}, append([]conformance.Case{conformance.ForcedTool}, conformance.Failures()...)},
	} {
		for _, e := range conformance.Entries() {
			for _, c := range mode.cases {
				_, gap := e.Gaps[c]
				if c == conformance.Idle && mode.ctx == nil {
					gap = false
				}
				if gap || !e.Applies(c) {
					continue
				}
				t.Run(mode.name+"/"+e.Driver+"/"+string(c), func(t *testing.T) {
					t.Parallel()
					// The next call, after a tool's result, gets a plain answer.
					p, stop, err := e.Start(c, conformance.Text)
					if err != nil {
						t.Fatal(err)
					}
					defer stop()
					runRecorded(t, p, e.Model, c, mode.ctx)
				})
			}
		}
	}
}

func runRecorded(t *testing.T, p providers.Provider, model string, c conformance.Case, mode *config.Context) {
	action, state := &recordedTool{name: conformance.ActionTool}, &recordedTool{name: conformance.StateTool}
	ts := []tools.Tool{action}
	if mode == nil {
		ts = append(ts, state) // the stateful loop has its own
	}
	res, err := loop.Run(context.Background(), loop.RunOptions{
		Provider: p, Model: model, Context: mode, MaxIterations: 4,
		Tools: ts, Dispatcher: tools.NewDispatcher(ts),
		Segments: []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "go"}}}},
	})
	if c.Fails() {
		if err == nil {
			t.Errorf("the run completed (stop %q) on a call that did not finish", res.StopReason)
		}
		if n := action.calls.Load() + state.calls.Load(); n != 0 {
			t.Errorf("%d tools ran from a call that did not finish", n)
		}
		return
	}
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	want := map[conformance.Case]*recordedTool{
		conformance.ToolCall: action, conformance.ThinkingTool: action, conformance.ForcedTool: state,
	}[c]
	if want != nil && mode == nil && want.calls.Load() != 1 {
		t.Errorf("%s ran %d times, want 1", want.name, want.calls.Load())
	}
	if c == conformance.OutputLimit && res.StopReason != "max_tokens" {
		t.Errorf("stop reason = %q, want max_tokens", res.StopReason)
	}
}
