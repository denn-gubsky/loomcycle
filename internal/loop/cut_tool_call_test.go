package loop

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/steer"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// cutTurn is a turn cut at the output limit inside its second tool call.
func cutTurn(stop string) []providers.Event {
	return []providers.Event{
		{Type: providers.EventText, Text: "reading"},
		{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "t1", Name: "FakeRead", Input: json.RawMessage(`{"path":"a"}`)}},
		{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "t2", Name: "FakeRead", Input: json.RawMessage(`{"path":"b`)}},
		{Type: providers.EventDone, StopReason: stop, Usage: usage(10, 5)},
	}
}

// checkCutHistory: the turn's calls are answered in the very next message, not
// run, and everything encodes.
func checkCutHistory(t *testing.T, msgs []providers.Message) {
	t.Helper()
	if _, err := json.Marshal(msgs); err != nil {
		t.Errorf("the history does not encode: %v", err)
	}
	for i, m := range msgs {
		if m.Role != "assistant" {
			continue
		}
		if i+1 >= len(msgs) {
			t.Fatal("the cut turn's calls have no answer after them")
		}
		if missing := unansweredToolUses(m, &msgs[i+1]); len(missing) != 0 {
			t.Errorf("unanswered calls: %+v", missing)
		}
		return
	}
	t.Fatal("no assistant turn in the history")
}

// An interactive run whose answer is cut inside a tool call parks. Its next
// request must answer the calls: every provider refuses a history that does
// not, so the operator's next message failed the run.
func TestRun_AParkedChatAnswersTheCallsOfACutTurn(t *testing.T) {
	prov := &fakeProvider{responses: [][]providers.Event{
		cutTurn("max_tokens"),
		{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: usage(20, 5)}},
	}}
	tool := &fakeTool{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	q := make(chan steer.Message, 1)
	ends := 0
	_, _ = Run(ctx, RunOptions{
		Provider: prov, Model: "fake-model",
		Tools: []tools.Tool{tool}, Dispatcher: tools.NewDispatcher([]tools.Tool{tool}),
		Segments:    steerSegs(),
		Interactive: true, SteerQueue: q,
		OnTurnEnd: func(string) {
			if ends++; ends == 1 {
				q <- steer.Message{Text: "go on"}
				return
			}
			cancel()
		},
	})
	if len(prov.calls) != 2 {
		t.Fatalf("model calls = %d, want 2", len(prov.calls))
	}
	checkCutHistory(t, prov.calls[1].Messages)
	if len(tool.calls) != 0 {
		t.Errorf("a call of a cut turn ran: %v", tool.calls)
	}
}

// A run that ends on a cut turn keeps its stop reason, and its events carry an
// encodable call and an answer for each.
func TestRun_ACutTurnsCallsAreAnsweredOnTheStream(t *testing.T) {
	for _, stop := range []string{"max_tokens", "refusal"} {
		t.Run(stop, func(t *testing.T) {
			prov := &fakeProvider{responses: [][]providers.Event{cutTurn(stop)}}
			tool := &fakeTool{}
			var events []providers.Event
			res := runCapped(t, prov, tool, &events)
			if res.StopReason != stop {
				t.Errorf("stop reason = %q, want %q", res.StopReason, stop)
			}
			calls, results := 0, map[string]bool{}
			for _, ev := range events {
				if _, err := json.Marshal(ev); err != nil {
					t.Errorf("event %s does not encode: %v", ev.Type, err)
				}
				switch ev.Type {
				case providers.EventToolCall:
					calls++
				case providers.EventToolResult:
					results[ev.ToolUse.ID] = ev.IsError && ev.Text != ""
				}
			}
			if calls != 2 || !results["t1"] || !results["t2"] {
				t.Errorf("calls = %d, error results = %v; want 2 calls, each answered", calls, results)
			}
			if len(tool.calls) != 0 {
				t.Errorf("a call of a cut turn ran: %v", tool.calls)
			}
		})
	}
}

// Malformed arguments on a turn that does ask for its calls to be run still
// reach the tool as the model wrote them, so it refuses them; only what is
// stored and sent back is replaced.
func TestRun_MalformedArgumentsReachTheToolUnchanged(t *testing.T) {
	prov := &fakeProvider{responses: [][]providers.Event{
		cutTurn("tool_use"),
		{{Type: providers.EventText, Text: "done"}, {Type: providers.EventDone, StopReason: "end_turn", Usage: usage(20, 5)}},
	}}
	tool := &fakeTool{}
	var events []providers.Event
	runCapped(t, prov, tool, &events)
	seen := map[string]bool{}
	for _, c := range tool.calls {
		seen[c] = true
	}
	if !seen[`{"path":"b`] {
		t.Errorf("tool inputs = %v, want the malformed one unchanged", tool.calls)
	}
	for _, ev := range events {
		if _, err := json.Marshal(ev); err != nil {
			t.Errorf("event %s does not encode: %v", ev.Type, err)
		}
	}
	checkCutHistory(t, prov.calls[1].Messages)
}
