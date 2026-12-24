package teamrun

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// cancelledSpawn answers for every agent but the ones named in cancelled,
// which end as a member somebody cancelled does.
func cancelledSpawn(cancelled ...string) SpawnFunc {
	return func(_ context.Context, agent string, _ Prompt, _ string) (SpawnResult, error) {
		for _, c := range cancelled {
			if agent == c {
				return SpawnResult{RunID: "r_" + agent, Status: "cancelled", CancelRequested: true}, context.Canceled
			}
		}
		return SpawnResult{RunID: "r_" + agent, Status: "completed", Output: "out of " + agent, FinalText: "out of " + agent}, nil
	}
}

func cancelTeam(handler string, edge bool) string {
	on := ""
	if edge {
		on = `,{"from":"work","to":"stopped","on":"cancelled"}`
	}
	stopped := ""
	if edge {
		stopped = `,{"state":"stopped","handler":{"kind":"terminal"}}`
	}
	return `{"entry":"work","states":[{"state":"work","handler":` + handler + `},{"state":"done","handler":{"kind":"terminal"}}` + stopped +
		`],"transitions":[{"from":"work","to":"done","on":"success"}` + on + `]}`
}

// A cancelled member moves the walk along the state's `cancelled` transition,
// in every kind of state that waits for an answer, with the state's own input.
// Without the transition it fails the walk.
func TestWalk_ACancelledMemberTakesTheCancelledTransition(t *testing.T) {
	for name, tc := range map[string]struct{ handler, run string }{
		"agent":                       {`{"kind":"agent","agent":"dev"}`, "r_dev"},
		"an agent's consolidator":     {`{"kind":"agent","agent":"a","consolidator":"dev"}`, "r_dev"},
		"a parallel member":           {`{"kind":"parallel","agents":["a","dev"],"consolidator":"c"}`, "r_dev"},
		"a parallel's consolidator":   {`{"kind":"parallel","agents":["a"],"consolidator":"dev"}`, "r_dev"},
		"a standalone consolidator":   {`{"kind":"consolidator","agent":"dev"}`, "r_dev"},
		"agent, with a capture unset": {`{"kind":"agent","agent":"dev","capture":{"x":"$.x"}}`, "r_dev"},
	} {
		t.Run(name, func(t *testing.T) {
			task := &Task{Input: "the ticket"}
			trace, err := Walk(context.Background(), mustParse(t, cancelTeam(tc.handler, true)), task, NewAgentRunner(cancelledSpawn("dev")))
			if err != nil || task.State != "stopped" || task.Input != "the ticket" || len(task.Vars) != 0 {
				t.Fatalf("walk = %q, input %q, vars %v, %v; want stopped with the state's input", task.State, task.Input, task.Vars, err)
			}
			if last := trace[len(trace)-1]; last.Edge != teamgraph.OnCancelled || last.CancelledRun != tc.run {
				t.Errorf("step = %+v, want the cancelled edge naming %s", last, tc.run)
			}

			task = &Task{Input: "the ticket"}
			_, err = Walk(context.Background(), mustParse(t, cancelTeam(tc.handler, false)), task, NewAgentRunner(cancelledSpawn("dev")))
			if err == nil || !strings.Contains(err.Error(), "cancelled") {
				t.Errorf("without the transition the walk ended %q, %v; want it to fail", task.State, err)
			}
		})
	}
}

// One cancelled member ends a parallel state whatever its wait says; without
// the transition it stays one failed row among the others.
func TestWalk_ACancelledParallelMemberStopsItsSiblings(t *testing.T) {
	const handler = `{"kind":"parallel","agents":["slow","dev"],"consolidator":"c","wait":"any"}`
	started, stopped := make(chan struct{}), make(chan struct{}, 1)
	spawn := func(ctx context.Context, agent string, p Prompt, defID string) (SpawnResult, error) {
		if agent == "slow" {
			close(started)
			select {
			case <-ctx.Done():
				stopped <- struct{}{}
				return SpawnResult{RunID: "r_slow", Status: "cancelled"}, ctx.Err()
			case <-time.After(10 * time.Second):
				return SpawnResult{}, errors.New("never stopped")
			}
		}
		<-started // else the cancel may land before the sibling has begun
		return cancelledSpawn("dev")(ctx, agent, p, defID)
	}
	task := &Task{}
	if _, err := Walk(context.Background(), mustParse(t, cancelTeam(handler, true)), task, NewAgentRunner(spawn)); err != nil || task.State != "stopped" {
		t.Fatalf("walk = %q, %v; want stopped", task.State, err)
	}
	select {
	case <-stopped:
	default:
		t.Error("the sibling was not cancelled")
	}

	task = &Task{}
	any := strings.Replace(handler, "slow", "a", 1)
	if _, err := Walk(context.Background(), mustParse(t, cancelTeam(any, false)), task, NewAgentRunner(cancelledSpawn("dev"))); err != nil || task.State != "done" {
		t.Errorf("wait:any without the transition = %q, %v; want done on the other member's answer", task.State, err)
	}
}

// Only a cancel of a member takes the transition: not a failure, not a run
// recorded cancelled for another reason, not the walk's own cancel, and not an
// agent that names the edge.
func TestWalk_OnlyACancelledMemberTakesTheCancelledTransition(t *testing.T) {
	agent := cancelTeam(`{"kind":"agent","agent":"dev"}`, true)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for name, tc := range map[string]struct {
		ctx   context.Context
		team  string
		spawn SpawnFunc
	}{
		"a failure": {context.Background(), agent, func(context.Context, string, Prompt, string) (SpawnResult, error) {
			return SpawnResult{RunID: "r", Status: "failed"}, errors.New("boom")
		}},
		"recorded cancelled": {context.Background(), agent, func(context.Context, string, Prompt, string) (SpawnResult, error) {
			return SpawnResult{RunID: "r", Status: "cancelled"}, errors.New("cut")
		}},
		"the walk cancelled too": {ctx, agent, func(context.Context, string, Prompt, string) (SpawnResult, error) {
			cancel()
			return SpawnResult{RunID: "r", Status: "cancelled", CancelRequested: true}, context.Canceled
		}},
		"signalled by an agent": {context.Background(), cancelTeam(`{"kind":"consolidator","agent":"dev"}`, true),
			textSpawn(func(context.Context, string, Prompt, string) (string, error) { return "no\nsignal: cancelled", nil })},
	} {
		t.Run(name, func(t *testing.T) {
			task := &Task{}
			if _, err := Walk(tc.ctx, mustParse(t, tc.team), task, NewAgentRunner(tc.spawn)); err == nil {
				t.Errorf("the walk reached %q, want it to fail", task.State)
			}
		})
	}
}
