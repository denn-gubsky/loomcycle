package teamrun

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// A pause armed on an agent or a parallel state stops the walk with what each
// member will be asked and nothing spawned. Continue starts them all; abort and
// a partial release start none.
func TestBreakpoint_StopsBeforeAnAgentOrParallelStateStarts(t *testing.T) {
	states := map[string]struct {
		h       teamgraph.Handler
		members []string
		runs    int // when it goes on: the members, and a parallel state's consolidator
	}{
		"agent": {teamgraph.Handler{Kind: teamgraph.HandlerAgent, Agent: "a"}, []string{"a"}, 1},
		"parallel": {teamgraph.Handler{Kind: teamgraph.HandlerParallel, Agents: []string{"a", "b"}, Consolidator: "j"},
			[]string{"a", "b"}, 3},
	}
	for name, st := range states {
		for _, tc := range []struct {
			action BreakAction
			runs   bool
		}{{BreakContinue, true}, {BreakAbort, false}, {BreakRelease, false}} {
			spawn := &countingSpawn{}
			var asked []Breakpoint
			h := st.h
			// The hand-off's own ${…} is somebody's text and stays as it is.
			h.InputTemplate = "Look at ${var.pr}: " + ThreadedOutputSlot
			r := breakRunner(t, threeMessages(), textSpawn(spawn.fn), []string{"work"},
				func(_ context.Context, bp Breakpoint) (BreakDecision, error) {
					if spawn.count() != 0 {
						t.Errorf("%s: a member ran before the pause was answered", name)
					}
					asked = append(asked, bp)
					return BreakDecision{Action: tc.action, N: 1}, nil
				})
			_, err := r.RunHandler(context.Background(), teamgraph.State{ID: "work", Handler: h},
				&Task{Input: "draft ${var.pr}", StateVisit: 3, Vars: map[string]string{"pr": "7"}})
			want := 0
			if tc.runs {
				want = st.runs
			}
			if spawn.count() != want || (err == nil) != tc.runs {
				t.Errorf("%s, action %d: %d runs, err %v; want %d", name, tc.action, spawn.count(), err, want)
			}
			if len(asked) != 1 {
				t.Fatalf("%s: asked %d times, want once", name, len(asked))
			}
			bp := asked[0]
			if !bp.Whole || bp.StateVisit != 3 || bp.Pending != len(st.members) || len(bp.Prompts) != len(st.members) {
				t.Errorf("%s: breakpoint = %+v", name, bp)
			}
			for i, p := range bp.Prompts {
				if p.Agent != st.members[i] || p.Message != "Look at 7: draft ${var.pr}" {
					t.Errorf("%s: prompt %d = %q %q", name, i, p.Agent, p.Message)
				}
			}
		}
	}
}

// The time a person takes at the pause is not the state's.
func TestBreakpoint_APauseBeforeAStateIsNotCountedInItsTimeout(t *testing.T) {
	spawn := &countingSpawn{}
	r := breakRunner(t, threeMessages(), textSpawn(spawn.fn), []string{"work"},
		func(ctx context.Context, _ Breakpoint) (BreakDecision, error) {
			select { // three times the state's timeout
			case <-time.After(600 * time.Millisecond):
			case <-ctx.Done():
			}
			return BreakDecision{Action: BreakContinue}, nil
		})
	st := teamgraph.State{ID: "work", Handler: teamgraph.Handler{Kind: teamgraph.HandlerAgent, Agent: "a", TimeoutMS: 200}}
	if _, err := r.RunHandler(context.Background(), st, &Task{Input: "go"}); err != nil || spawn.count() != 1 {
		t.Errorf("err = %v, %d runs; want the member to run after the pause", err, spawn.count())
	}
}

// A walk cancelled at the pause starts nothing, even if the answer said go on.
func TestBreakpoint_AWalkCancelledBeforeAStateStartsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	started := false
	r := breakRunner(t, threeMessages(), textSpawn(func(context.Context, string, Prompt, string) (string, error) {
		started = true
		return "", nil
	}), []string{"work"}, func(context.Context, Breakpoint) (BreakDecision, error) {
		cancel()
		return BreakDecision{Action: BreakContinue}, nil
	})
	st := teamgraph.State{ID: "work", Handler: teamgraph.Handler{Kind: teamgraph.HandlerAgent, Agent: "a"}}
	if _, err := r.RunHandler(ctx, st, &Task{}); err == nil || !strings.Contains(err.Error(), "cancel") || started {
		t.Errorf("err = %v, started = %v; want cancelled with nothing started", err, started)
	}
}
