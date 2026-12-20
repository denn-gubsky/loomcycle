package builtin

import (
	"context"
	"encoding/json"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// TestInterruption_RecommendedReachesTheRowTheEventAndTheSystemPayload pins
// RFC IQ §3: the levels an ask gives its options are stored, carried on the
// SSE event and on the _system/interrupts/pending payload. A 0.0 is the
// default, so it is dropped rather than carried.
func TestInterruption_RecommendedReachesTheRowTheEventAndTheSystemPayload(t *testing.T) {
	row, ev, payload := askAndCapture(t, `{"op":"ask","question":"Which?","options":["A","B","C"],"recommended":{"A":1.0,"B":0.7,"C":0},"timeout_ms":5000}`)
	want := map[string]float64{"A": 1, "B": 0.7}
	if !maps.Equal(row.Recommended, want) {
		t.Errorf("row Recommended = %v, want %v", row.Recommended, want)
	}
	if ev == nil || !maps.Equal(ev.Recommended, want) {
		t.Errorf("event = %+v, want Recommended %v", ev, want)
	}
	got, _ := payload["recommended"].(map[string]any)
	if len(got) != 2 || got["A"] != 1.0 || got["B"] != 0.7 {
		t.Errorf("system payload recommended = %v, want %v", payload["recommended"], want)
	}
}

// TestInterruption_NoLevelsIsTheSameAsBefore pins RFC IQ §2: an ask with no
// levels, or only 0.0 ones, carries no recommended field anywhere.
func TestInterruption_NoLevelsIsTheSameAsBefore(t *testing.T) {
	for _, in := range []string{
		`{"op":"ask","question":"Which?","options":["A","B"],"timeout_ms":5000}`,
		`{"op":"ask","question":"Which?","options":["A","B"],"recommended":{"A":0,"B":0.0},"timeout_ms":5000}`,
		`{"op":"ask","question":"Why?","recommended":{},"timeout_ms":5000}`,
	} {
		row, ev, payload := askAndCapture(t, in)
		if row.Recommended != nil || ev.Recommended != nil {
			t.Errorf("%s: row=%v event=%v, want none", in, row.Recommended, ev.Recommended)
		}
		if _, has := payload["recommended"]; has {
			t.Errorf("%s: system payload carries recommended", in)
		}
		for _, v := range []any{row, ev} {
			if b, _ := json.Marshal(v); strings.Contains(string(b), "recommended") {
				t.Errorf("%s: JSON carries recommended: %s", in, b)
			}
		}
	}
}

// TestInterruption_BadLevelsAreRefusedBeforeAnythingIsStored pins RFC IQ §3.1
// (D2): a level outside 0..1, or for text that is not an option, is an error
// the agent can correct, and no question reaches a person.
func TestInterruption_BadLevelsAreRefusedBeforeAnythingIsStored(t *testing.T) {
	cases := []struct{ name, input, want string }{
		{"above 1", `{"op":"ask","question":"Which?","options":["A","B"],"recommended":{"A":1.1}}`, `"A"`},
		{"below 0", `{"op":"ask","question":"Which?","options":["A","B"],"recommended":{"B":-0.1}}`, `"B"`},
		{"not an option", `{"op":"ask","question":"Which?","options":["A","B"],"recommended":{"a":0.5}}`, `"a"`},
		{"not an option, at 0", `{"op":"ask","question":"Which?","options":["A","B"],"recommended":{"a":0}}`, `"a"`},
		{"no options", `{"op":"ask","question":"Why?","recommended":{"A":1}}`, `"A"`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tool, ctx, _, cleanup := interruptionFixture(t)
			defer cleanup()
			// Bounded, so an ask that is wrongly accepted fails here
			// instead of waiting for an answer.
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			res, err := tool.Execute(ctx, json.RawMessage(c.input))
			if err != nil {
				t.Fatal(err)
			}
			if !res.IsError || !strings.Contains(res.Text, "recommended") || !strings.Contains(res.Text, c.want) {
				t.Errorf("result = %+v, want an error naming recommended and %s", res, c.want)
			}
			rows, err := tool.Store.InterruptListByRun(context.Background(), tools.RunID(ctx), "")
			if err != nil {
				t.Fatal(err)
			}
			if len(rows) != 0 {
				t.Errorf("stored %d interrupts, want none", len(rows))
			}
		})
	}
}

// TestInterruption_ARecommendedAnswerIsNeverGivenOnTimeout pins RFC IQ §5: a
// level is display data, so a question nobody answered still times out.
func TestInterruption_ARecommendedAnswerIsNeverGivenOnTimeout(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	res, err := tool.Execute(ctx, json.RawMessage(`{"op":"ask","question":"Delete?","options":["Yes","No"],"recommended":{"Yes":1},"timeout_ms":50}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "timed_out") {
		t.Errorf("result = %+v, want a timeout error", res)
	}
	rows, err := tool.Store.InterruptListByRun(ctx, tools.RunID(ctx), "")
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %v, err = %v, want one", rows, err)
	}
	if rows[0].Status != store.InterruptStatusTimedOut || rows[0].Answer != "" {
		t.Errorf("row = %+v, want timed_out with no answer", rows[0])
	}
}

// askTool stands in for a consumer's own question tool: it records the
// arguments it was called with and answers with one of the options.
type askTool struct{ got map[string]any }

func (a *askTool) Name() string                 { return "mcp__desk__ask" }
func (a *askTool) Description() string          { return "ask" }
func (a *askTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (a *askTool) Execute(_ context.Context, in json.RawMessage) (tools.Result, error) {
	a.got = nil
	if err := json.Unmarshal(in, &a.got); err != nil {
		return tools.Result{}, err
	}
	return tools.Result{Text: "B"}, nil
}

// TestInterruption_MCPBackendGetsTheLevels pins RFC IQ §3.2: a consumer that
// draws the question itself is sent the levels, and is sent no field when
// the ask gave none.
func TestInterruption_MCPBackendGetsTheLevels(t *testing.T) {
	tool, ctx, _, cleanup := interruptionFixture(t)
	defer cleanup()
	tool.Backend = "mcp_server:desk"
	desk := &askTool{}
	ctx = tools.WithDispatcher(ctx, tools.NewDispatcher([]tools.Tool{desk}))
	ask := func(in string) {
		t.Helper()
		res, err := tool.Execute(ctx, json.RawMessage(in))
		if err != nil || res.IsError {
			t.Fatalf("ask: %+v, %v", res, err)
		}
	}
	ask(`{"op":"ask","question":"Which?","options":["A","B"],"recommended":{"A":1,"B":0}}`)
	got, _ := desk.got["recommended"].(map[string]any)
	if len(got) != 1 || got["A"] != 1.0 {
		t.Errorf("recommended = %v, want A at 1", desk.got["recommended"])
	}
	ask(`{"op":"ask","question":"Which?","options":["A","B"]}`)
	if _, has := desk.got["recommended"]; has {
		t.Errorf("arguments carry recommended with no levels: %v", desk.got)
	}
}
