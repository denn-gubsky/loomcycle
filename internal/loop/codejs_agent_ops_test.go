package loop_test

import (
	"context"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// quickChildren answers each child at once with its prompt, reporting the
// outcome a real sub-run reports when the caller asked for the object.
func quickChildren(ctx context.Context, _ string, prompt string, _ string) (string, error) {
	if out := tools.ChildOutcomeSink(ctx); out != nil {
		out.AgentID, out.RunID, out.Status = "kid", "r_"+prompt, "completed"
	}
	return "child:" + prompt, nil
}

// RFC HO D4: every Agent op is a method of Agent in code-js. parallel_spawn
// with result "object" returns {results: [...]} whose rows carry the child's
// object in result.
func TestCodeJSOrchestrator_AgentParallelSpawnReturnsResults(t *testing.T) {
	js := `
function run() {
  var r = Agent.parallel_spawn({spawns: [{name: "kid", prompt: "a"}, {name: "kid", prompt: "b"}], result: "object"});
  return { final_text: r.results.map(function (x) { return x.result.status + ":" + x.result.final_text; }).join(",") };
}`
	res, err := runOrchestrator(t, js, orchestratorBudget, &builtin.AgentTool{Run: quickChildren})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := "completed:child:a,completed:child:b"; res.FinalText != want {
		t.Fatalf("final text = %q, want %q", res.FinalText, want)
	}
}

// The other ops reach the tool under their own name: a poll-mode batch read
// back with Agent.poll.
func TestCodeJSOrchestrator_AgentPollIsAMethod(t *testing.T) {
	js := `
function run() {
  var b = Agent.parallel_spawn({mode: "poll", spawns: [{name: "kid", prompt: "a"}, {name: "kid", prompt: "b"}]});
  var p = Agent.poll({batch_id: b.batch_id, wait: "all", wait_ms: 30000});
  return { final_text: p.children.map(function (x) { return x.output; }).join(",") };
}`
	res, err := runOrchestrator(t, js, orchestratorBudget, &builtin.AgentTool{Run: quickChildren})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := "child:a,child:b"; res.FinalText != want {
		t.Fatalf("final text = %q, want %q", res.FinalText, want)
	}
}

// Agent.spawn is unchanged: the object goes to the tool as written, so an op
// in it still wins, and without one it is a spawn.
func TestCodeJSOrchestrator_AgentSpawnKeepsItsOpFromTheObject(t *testing.T) {
	js := `
function run() {
  var r = Agent.spawn({op: "parallel_spawn", spawns: [{name: "kid", prompt: "a"}]});
  var s = Agent.spawn({name: "kid", prompt: "b", result: "object"});
  return { final_text: r.results[0].output + "|" + s.final_text };
}`
	res, err := runOrchestrator(t, js, orchestratorBudget, &builtin.AgentTool{Run: quickChildren})
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if want := "child:a|child:b"; res.FinalText != want {
		t.Fatalf("final text = %q, want %q", res.FinalText, want)
	}
}
