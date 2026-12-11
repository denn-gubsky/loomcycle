package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
)

// depthCtx is a calling run at depth d.
func depthCtx(d int) context.Context {
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	for i := 0; i < d; i++ {
		ctx = IncrementAgentDepth(ctx)
	}
	return ctx
}

// depthOps are the three Agent ops that start a deeper child, each with a
// tool whose runners record whether a child was started.
var depthOps = []struct {
	op    string
	input string
}{
	{"spawn", `{"name":"worker","prompt":"go"}`},
	{"parallel_spawn", `{"op":"parallel_spawn","spawns":[{"name":"worker","prompt":"go"}]}`},
	{"open", `{"op":"open","name":"worker","prompt":"go"}`},
}

func depthTool(started *bool, maxDepth func() int) *AgentTool {
	return &AgentTool{
		Run: func(context.Context, string, string, string) (string, error) {
			*started = true
			return "ok", nil
		},
		OpenChild: func(context.Context, string, string, string, int, int) (string, string, string, error) {
			*started = true
			return "run_child", "done", "awaiting_input", nil
		},
		MaxDepth: maxDepth,
	}
}

// startsAt reports whether op started a child from a run at depth d, and the
// refusal text when it did not.
func startsAt(t *testing.T, op, input string, d int, maxDepth func() int) (bool, string) {
	t.Helper()
	started := false
	res, err := depthTool(&started, maxDepth).Execute(depthCtx(d), json.RawMessage(input))
	if err != nil {
		t.Fatalf("%s at depth %d: %v", op, d, err)
	}
	return started, res.Text
}

// With no setting, a chain is five sub-agents deep: a run at depth 4 still
// starts its child (depth 5), a run at depth 5 is refused, and the refusal
// names the limit.
func TestAgentTool_DefaultDepthLimitIsFive(t *testing.T) {
	if config.MaxAgentDepthDefault != 5 {
		t.Fatalf("MaxAgentDepthDefault = %d, want 5", config.MaxAgentDepthDefault)
	}
	for _, o := range depthOps {
		for _, d := range []int{3, 4} {
			if ok, text := startsAt(t, o.op, o.input, d, nil); !ok {
				t.Errorf("%s from depth %d: refused (%q), want a child at depth %d", o.op, d, text, d+1)
			}
		}
		ok, text := startsAt(t, o.op, o.input, 5, nil)
		if ok {
			t.Errorf("%s from depth 5: started a child at depth 6, want a refusal", o.op)
		}
		if !strings.Contains(text, "max sub-agent recursion depth (5) reached") {
			t.Errorf("%s from depth 5: refusal %q does not name the limit 5", o.op, text)
		}
	}
}

// The operator's limit moves the boundary both ways on every op: a lower one
// refuses a chain the default allows, a higher one allows a chain the default
// refuses, and the refusal prints the configured number.
func TestAgentTool_ConfiguredDepthLimitMovesTheBoundary(t *testing.T) {
	for _, limit := range []int{2, 8} {
		maxDepth := func() int { return limit }
		for _, o := range depthOps {
			if ok, text := startsAt(t, o.op, o.input, limit-1, maxDepth); !ok {
				t.Errorf("limit %d, %s from depth %d: refused (%q)", limit, o.op, limit-1, text)
			}
			ok, text := startsAt(t, o.op, o.input, limit, maxDepth)
			if ok {
				t.Errorf("limit %d, %s from depth %d: started a child past the limit", limit, o.op, limit)
			}
			if want := fmt.Sprintf("max sub-agent recursion depth (%d) reached", limit); !strings.Contains(text, want) {
				t.Errorf("limit %d, %s: refusal %q does not contain %q", limit, o.op, text, want)
			}
		}
	}
}

// A limit that reads as zero (an unset value) falls back to the default
// rather than refusing every spawn.
func TestAgentTool_ZeroDepthLimitMeansTheDefault(t *testing.T) {
	zero := func() int { return 0 }
	if ok, text := startsAt(t, "spawn", depthOps[0].input, config.MaxAgentDepthDefault-1, zero); !ok {
		t.Errorf("zero limit refused a spawn below the default: %q", text)
	}
	if ok, _ := startsAt(t, "spawn", depthOps[0].input, config.MaxAgentDepthDefault, zero); ok {
		t.Error("zero limit allowed a spawn at the default")
	}
}

// chainReaches drives a chain of named agents, each spawning the next through
// the Agent tool, starting from a top-level run (depth 0). It returns how
// many agents ran and the refusal that stopped it, if any.
func chainReaches(t *testing.T, names []string, maxDepth func() int) (int, string) {
	t.Helper()
	ran := 1 // names[0] is the top-level run
	var refusal string
	var a *AgentTool
	a = &AgentTool{MaxDepth: maxDepth}
	a.Run = func(ctx context.Context, _, _, _ string) (string, error) {
		ran++
		if ran == len(names) {
			return "done", nil
		}
		next := names[ran]
		res, err := a.Execute(ctx, json.RawMessage(fmt.Sprintf(`{"name":%q,"prompt":"go"}`, next)))
		if err != nil {
			return "", err
		}
		if res.IsError {
			refusal = res.Text
		}
		return res.Text, nil
	}
	res, err := a.Execute(depthCtx(0), json.RawMessage(fmt.Sprintf(`{"name":%q,"prompt":"go"}`, names[1])))
	if err != nil {
		t.Fatal(err)
	}
	if res.IsError {
		refusal = res.Text
	}
	return ran, refusal
}

// A chain of five agents — depths 0 to 4, the fifth spawned from depth 3 — is
// refused at a limit of 3 (a run at depth 3 starts no child) and runs whole at
// the default of 5.
func TestAgentTool_FiveAgentChainRunsAtTheDefaultLimit(t *testing.T) {
	names := []string{"planner", "collector", "runner", "worker", "analyst"}

	ran, refusal := chainReaches(t, names, func() int { return 3 })
	if ran != 4 || !strings.Contains(refusal, `max sub-agent recursion depth (3) reached at agent "analyst"`) {
		t.Errorf("limit 3: ran %d agents, refusal %q; want 4 agents and the fifth refused", ran, refusal)
	}

	ran, refusal = chainReaches(t, names, nil)
	if ran != len(names) || refusal != "" {
		t.Errorf("default limit: ran %d agents, refusal %q; want all %d", ran, refusal, len(names))
	}
}
