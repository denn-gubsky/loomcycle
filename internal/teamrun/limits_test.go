package teamrun

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// loopDef is develop → review, which always sends the work back. ask is where
// a route leads.
func loopDef(t *testing.T, state, edge string) teamgraph.Definition {
	t.Helper()
	d := mustParse(t, strings.NewReplacer("STATE", state, "EDGE", edge).Replace(`{"entry":"develop","states":[
	 {"state":"develop","handler":{"kind":"agent","agent":"dev"}STATE},
	 {"state":"review","handler":{"kind":"agent","agent":"rev"}},
	 {"state":"ask","handler":{"kind":"agent","agent":"lead"}},
	 {"state":"done","handler":{"kind":"terminal"}}],
	 "transitions":[
	 {"from":"develop","to":"review","on":"success"},
	 {"from":"review","to":"develop","on":"pushback:rework"EDGE},
	 {"from":"review","to":"done","on":"success"},
	 {"from":"review","to":"ask","on":"pushback:unsure"},
	 {"from":"ask","to":"done","on":"success"}]}`))
	return d
}

func reworker() *fakeRunner {
	return &fakeRunner{outcomes: map[string]Outcome{"review": {Output: "needs work", Edge: "pushback:rework"}}}
}

func times(calls []string, state string) (n int) {
	for _, c := range calls {
		if c == state {
			n++
		}
	}
	return n
}

func TestWalk_UsedUpTransitionGoesToItsRoute(t *testing.T) {
	d := loopDef(t, "", `,"max_takes":2,"on_exhausted":"ask"`)
	r, task := reworker(), &Task{}
	asked := false
	trace, err := Walk(context.Background(), d, task, r, OnCap(func(context.Context, *ErrIterationCap) (CapDecision, error) {
		asked = true
		return CapDecision{}, nil
	}))
	if err != nil || task.State != "done" || asked {
		t.Fatalf("state %q, asked %v, err %v; want done by the declared route, nobody asked", task.State, asked, err)
	}
	// The first round and two rounds of rework.
	if n := times(r.calls, "develop"); n != 3 {
		t.Errorf("develop ran %d times, want 3", n)
	}
	i := slices.IndexFunc(trace, func(s StepRecord) bool { return s.Limit != "" })
	if i < 0 || trace[i].State != "review" || trace[i].Edge != "pushback:rework" || trace[i].Next != "ask" ||
		trace[i].Limit != LimitTransition || trace[i].Output != "needs work" {
		t.Errorf("trace = %+v, want review's last step sent to ask by its transition's limit", trace)
	}
}

func TestWalk_UsedUpTransitionWithoutARouteEndsTheWalk(t *testing.T) {
	d := loopDef(t, "", `,"max_takes":2`)
	trace, err := Walk(context.Background(), d, &Task{}, reworker())
	var c *ErrIterationCap
	if !errors.As(err, &c) || !c.IsTransition() || c.State != "review" || c.To != "develop" || c.On != "pushback:rework" || c.Count != 3 || c.Max != 2 {
		t.Fatalf("err = %#v, want review's pushback used up at 2", err)
	}
	if last := trace[len(trace)-1]; last.State != "review" || last.Output != "needs work" || last.Next != "" {
		t.Errorf("last step = %+v, want the review that selected the transition, with its output", last)
	}
}

func TestWalk_ContinueTakesAUsedUpTransitionOnce(t *testing.T) {
	d := loopDef(t, "", `,"max_takes":2`)
	r, asks := reworker(), 0
	_, err := Walk(context.Background(), d, &Task{}, r, OnCap(func(context.Context, *ErrIterationCap) (CapDecision, error) {
		if asks++; asks <= 2 {
			return CapDecision{Action: CapContinue}, nil
		}
		return CapDecision{Action: CapReroute, Reroute: "ask"}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	// Three rounds within the limit, one per continue, then rerouted.
	if n := times(r.calls, "develop"); n != 5 || asks != 3 || times(r.calls, "ask") != 1 {
		t.Errorf("develop ran %d times over %d asks, calls %v; want 5 over 3, then ask", n, asks, r.calls)
	}
}

func TestWalk_AStatesOwnCapReplacesTheTeams(t *testing.T) {
	d := loopDef(t, `,"max_iterations":2,"on_exhausted":"ask"`, "")
	r, task := reworker(), &Task{}
	trace, err := Walk(context.Background(), d, task, r)
	if err != nil || task.State != "done" || times(r.calls, "develop") != 2 || times(r.calls, "ask") != 1 {
		t.Fatalf("state %q, calls %v, err %v; want develop twice, then ask", task.State, r.calls, err)
	}
	if !slices.ContainsFunc(trace, func(s StepRecord) bool {
		return s.State == "develop" && s.Limit == LimitState && s.Next == "ask" && s.Output == ""
	}) {
		t.Errorf("trace = %+v, want a step for the entry the limit refused", trace)
	}
}

// Two used-up states whose routes lead to each other run nothing, so nothing
// would ever end the walk.
func TestWalk_ARingOfRoutesEndsTheWalk(t *testing.T) {
	d := mustParse(t, `{"entry":"a","states":[
	 {"state":"a","handler":{"kind":"agent","agent":"a"},"max_iterations":1,"on_exhausted":"b"},
	 {"state":"b","handler":{"kind":"agent","agent":"b"},"max_iterations":1,"on_exhausted":"a"}],
	 "transitions":[{"from":"a","to":"b","on":"success"},{"from":"b","to":"a","on":"success"}]}`)
	r := &fakeRunner{}
	_, err := Walk(context.Background(), d, &Task{}, r)
	var c *ErrIterationCap
	if !errors.As(err, &c) || len(r.calls) != 2 {
		t.Fatalf("calls %v, err %v; want each state once, then the cap", r.calls, err)
	}
}

// roundsRunner expands a prompt in every state, as the real runner does.
type roundsRunner struct {
	*fakeRunner
	inner *agentRunner
	said  []string
}

func (r *roundsRunner) RunHandler(ctx context.Context, st teamgraph.State, task *Task) (Outcome, error) {
	const tmpl = "${team.iteration}/${team.iteration_limit}, ${team.iterations_left} left, takes ${team.takes_left}"
	env := r.inner.envFor(st, task)
	got, _ := Expand(tmpl, env)
	v := env.Values()
	if also := v["team.iteration"] + "/" + v["team.iteration_limit"] + ", " + v["team.iterations_left"] + " left, takes " + v["team.takes_left"]; also != got {
		got += " but a prompt says " + also
	}
	r.said = append(r.said, st.ID+" "+got)
	return r.fakeRunner.RunHandler(ctx, st, task)
}

func TestWalk_AStatesPromptSaysWhichRoundItIs(t *testing.T) {
	d := loopDef(t, `,"max_iterations":5`, `,"max_takes":1,"on_exhausted":"ask"`)
	r := &roundsRunner{fakeRunner: reworker(), inner: &agentRunner{}}
	if _, err := Walk(context.Background(), d, &Task{}, r); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"develop 1/5, 4 left, takes 1", "review 1/10, 9 left, takes 1",
		"develop 2/5, 3 left, takes 0", "review 2/10, 8 left, takes 0",
		"ask 1/10, 9 left, takes ",
	}
	if !slices.Equal(r.said, want) {
		t.Errorf("prompts said\n%q\nwant\n%q", r.said, want)
	}
}
