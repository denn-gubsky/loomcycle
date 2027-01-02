package loop_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers/codejs"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// These drive a code-js orchestrator through the REAL loop and the REAL Agent
// tool, with sub-agents that take longer than the orchestrator's whole budget.
// The budget is active time: an orchestrator blocked on its children is
// parked, so it completes with their results. Before the run clock, the time
// blocked counted, the next replay turn started over budget, and the run
// failed code_agent_timeout with the children's results discarded.

func budgetOf(d time.Duration) func(*codejs.Config, *loop.RunOptions) {
	return func(c *codejs.Config, _ *loop.RunOptions) { c.RunTimeout = d }
}

// childTaking is a sub-agent runner whose every child takes d.
func childTaking(d time.Duration) *builtin.AgentTool {
	return &builtin.AgentTool{Run: func(ctx context.Context, _, prompt, _ string) (string, error) {
		select {
		case <-time.After(d):
			return "child:" + prompt, nil
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}}
}

// slowTool is a tool that takes a while but is NOT a wait: its time counts.
type slowTool struct{ takes time.Duration }

func (s slowTool) Name() string                 { return "mcp__test__slow" }
func (s slowTool) Description() string          { return "takes a while" }
func (s slowTool) InputSchema() json.RawMessage { return json.RawMessage(`{"type":"object"}`) }
func (s slowTool) Execute(context.Context, json.RawMessage) (tools.Result, error) {
	time.Sleep(s.takes)
	return tools.Result{Text: `{"ok":true}`}, nil
}

func TestCodeJSOrchestrator_WaitingForChildrenDoesNotSpendTheBudget(t *testing.T) {
	const budget, childTakes = 2 * time.Second, 3 * time.Second // longer than the whole budget
	for _, tc := range []struct{ name, js, want string }{
		{"spawn", `return { final_text: String(Agent.spawn({name: "kid", prompt: "a"})) };`, "child:a"},
		{"parallel_spawn", `var r = Agent.spawn({op: "parallel_spawn", spawns: [{name: "kid", prompt: "a"}, {name: "kid", prompt: "b"}]});
  return { final_text: r.results.map(function (x) { return x.output; }).join(",") };`, "child:a,child:b"},
		// The spawn returns at once; the poll that waits for every child is the wait.
		{"poll", `var b = Agent.spawn({op: "parallel_spawn", mode: "poll", spawns: [{name: "kid", prompt: "a"}, {name: "kid", prompt: "b"}]});
  var p = Agent.spawn({op: "poll", batch_id: b.batch_id, wait: "all", wait_ms: 30000});
  return { final_text: p.children.map(function (x) { return x.output; }).join(",") };`, "child:a,child:b"},
		// A code agent that returns while its poll-mode children still run waits
		// for them before it completes.
		{"children still running at the end", `var c = Agent.spawn({name: "kid", prompt: "a", mode: "poll"});
  return { final_text: "started " + c.state };`, "started running"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				res, took, err := runCode(t, t.Context(), "function run() {\n  "+tc.js+"\n}", budgetOf(budget), childTaking(childTakes))
				if err != nil {
					t.Fatalf("waiting %s on children failed under a %s budget: %v", childTakes, budget, err)
				}
				if res.FinalText != tc.want || took != childTakes {
					t.Errorf("final text %q after %s, want %q once the children ended, after %s", res.FinalText, took, tc.want, childTakes)
				}
			})
		})
	}
}

// A wait pauses the budget; it does not replace it. After waiting longer than
// its whole budget, a busy loop still times out, and the message says the
// wait did not count. Real time: a busy loop does not let a bubble's clock move.
func TestCodeJSOrchestrator_BusyLoopAfterAWaitStillTimesOut(t *testing.T) {
	const budget, childTakes = time.Second, 1200 * time.Millisecond
	_, took, err := runCode(t, context.Background(), `
function run() {
  Agent.spawn({name: "kid", prompt: "a"});
  while (true) {}
}`, budgetOf(budget), childTaking(childTakes))
	if err == nil || !strings.Contains(err.Error(), "code_agent_timeout") {
		t.Fatalf("a busy loop must still time out; got %v", err)
	}
	if !strings.Contains(err.Error(), "budget of active time") || !strings.Contains(err.Error(), "which did not count") {
		t.Errorf("the timeout must say only active time counted and how long the run waited; got %q", err)
	}
	if took < childTakes+budget/2 {
		t.Errorf("the run ended after %s — it timed out before spending its active budget after the wait", took)
	}
}

// A slow tool call that is not a wait counts like any other active time.
func TestCodeJSOrchestrator_SlowNonWaitToolStillCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const budget = 2 * time.Second
		_, _, err := runCode(t, t.Context(), `
function run() {
  mcp__test__slow({});
  return { final_text: "done" };
}`, budgetOf(budget), slowTool{takes: budget + time.Millisecond})
		if err == nil || !strings.Contains(err.Error(), "code_agent_timeout") {
			t.Fatalf("a slow non-waiting tool must spend the budget and time the run out; got %v", err)
		}
	})
}

// Context op=self tells an orchestrator its budget, what it has used, what it
// has waited, and the lifetime limit, which waits DO count against.
func TestCodeJSOrchestrator_ContextSelfReportsTheRunBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		res, _, err := runCode(t, t.Context(), `
function run() {
  Agent.spawn({name: "kid", prompt: "a"});
  mcp__test__slow({});
  return { final_text: Context({op: "self"}) };
}`, budgetOf(3*time.Second), childTaking(4*time.Second), slowTool{takes: 500 * time.Millisecond}, &builtin.Context{})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		var self struct {
			RunBudget map[string]int64 `json:"run_budget"`
		}
		if err := json.Unmarshal([]byte(res.FinalText), &self); err != nil {
			t.Fatalf("op=self output %q: %v", res.FinalText, err)
		}
		for key, want := range map[string]int64{
			"budget_ms": 3000, "used_ms": 500, "remaining_ms": 2500, "waited_ms": 4000,
			"wall_limit_ms": codejs.DefaultMaxWall.Milliseconds(), "wall_elapsed_ms": 4500,
		} {
			if got, ok := self.RunBudget[key]; !ok || got != want {
				t.Errorf("%s = %d (reported %v), want %d", key, got, ok, want)
			}
		}
	})
}
