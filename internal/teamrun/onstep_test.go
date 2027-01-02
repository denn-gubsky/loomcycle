package teamrun

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/teamgraph"
)

// cancelRunner cancels the walk while a state runs, as a cancel of its run does.
type cancelRunner struct{ cancel context.CancelFunc }

func (r cancelRunner) RunHandler(ctx context.Context, _ teamgraph.State, _ *Task) (Outcome, error) {
	r.cancel()
	return Outcome{}, ctx.Err()
}

// Every state the walk is over with is reported once, with how it ended. A
// step is written visit state outcome edge>next limit.
func TestWalk_OnStepReportsEachStepHoweverItEnded(t *testing.T) {
	rule := func(d CapDecision, err error) Option {
		return OnCap(func(context.Context, *ErrIterationCap) (CapDecision, error) { return d, err })
	}
	ctx, cancel := context.WithCancel(context.Background())
	for name, tc := range map[string]struct {
		ctx    context.Context
		def    teamgraph.Definition
		r      Runner
		opts   []Option
		want   []string
		beyond int // steps reported that the returned trace has not
	}{
		"to the end": {def: loopDef(t, "", ""), r: &fakeRunner{},
			want: []string{"1 develop done success>review ", "2 review done success>done "}},
		"a used-up transition with a route": {def: loopDef(t, "", `,"max_takes":1,"on_exhausted":"ask"`), r: reworker(),
			want: []string{"1 develop done success>review ", "2 review done pushback:rework>develop ", "3 develop done success>review ",
				"4 review done pushback:rework>ask transition", "5 ask done success>done "}},
		"a used-up transition that ends the walk": {def: loopDef(t, "", `,"max_takes":1`), r: reworker(),
			want: []string{"1 develop done success>review ", "2 review done pushback:rework>develop ", "3 develop done success>review ",
				"4 review done pushback:rework> transition"}},
		"a used-up state with a route": {def: loopDef(t, `,"max_iterations":1,"on_exhausted":"ask"`, ""), r: reworker(),
			want: []string{"1 develop done success>review ", "2 review done pushback:rework>develop ", "0 develop skipped >ask state",
				"3 ask done success>done "}},
		"a used-up state that ends the walk": {def: loopDef(t, `,"max_iterations":1`, ""), r: reworker(), beyond: 1,
			want: []string{"1 develop done success>review ", "2 review done pushback:rework>develop ", "0 develop skipped > state"}},
		"a person sends the walk elsewhere": {def: loopDef(t, `,"max_iterations":1`, ""), r: reworker(), beyond: 1,
			opts: []Option{rule(CapDecision{Action: CapReroute, Reroute: "ask"}, nil)},
			want: []string{"1 develop done success>review ", "2 review done pushback:rework>develop ", "0 develop skipped >ask state",
				"3 ask done success>done "}},
		"a person aborts": {def: loopDef(t, `,"max_iterations":1`, ""), r: reworker(), beyond: 1,
			opts: []Option{rule(CapDecision{}, nil)},
			want: []string{"1 develop done success>review ", "2 review done pushback:rework>develop ", "0 develop skipped > state"}},
		"nobody could be asked": {def: loopDef(t, `,"max_iterations":1`, ""), r: reworker(), beyond: 1,
			opts: []Option{rule(CapDecision{}, errors.New("no inbox"))},
			want: []string{"1 develop done success>review ", "2 review done pushback:rework>develop ", "0 develop skipped > state"}},
		"an edge the state does not have": {def: loopDef(t, "", ""), beyond: 1,
			r:    &fakeRunner{outcomes: map[string]Outcome{"develop": {Edge: "nowhere"}}},
			want: []string{"1 develop failed > "}},
		"a failed member": {def: mustParse(t, cancelTeam(`{"kind":"agent","agent":"dev"}`, false)), beyond: 1,
			r:    NewAgentRunner(cancelledSpawn("dev")),
			want: []string{"1 work failed > "}},
		"a cancelled member with its transition": {def: mustParse(t, cancelTeam(`{"kind":"agent","agent":"dev"}`, true)),
			r:    NewAgentRunner(cancelledSpawn("dev")),
			want: []string{"1 work done cancelled>stopped  by r_dev"}},
		"a cancelled walk": {ctx: ctx, def: loopDef(t, "", ""), r: cancelRunner{cancel}, beyond: 1,
			want: []string{"1 develop cancelled > "}},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.ctx == nil {
				tc.ctx = context.Background()
			}
			var got []string
			var records []StepRecord
			trace, _ := Walk(tc.ctx, tc.def, &Task{}, tc.r, append(tc.opts, OnStep(func(_ context.Context, s Step) {
				line := fmt.Sprintf("%d %s %s %s>%s %s", s.Visit, s.State, s.Outcome, s.Edge, s.Next, s.Limit)
				if s.CancelledRun != "" {
					line += " by " + s.CancelledRun
				}
				got = append(got, line)
				if bad := s.Outcome == StepFailed || s.Outcome == StepCancelled; bad != (s.Err != nil) {
					t.Errorf("%s: err %v", line, s.Err)
				}
				if s.StartedAt.IsZero() || s.EndedAt.Before(s.StartedAt) {
					t.Errorf("%s: ran %v to %v", line, s.StartedAt, s.EndedAt)
				}
				records = append(records, s.StepRecord)
			}))...)
			if !slices.Equal(got, tc.want) {
				t.Errorf("steps = %q\nwant %q", got, tc.want)
			}
			if len(records)-len(trace) != tc.beyond {
				t.Errorf("%d steps reported and %d returned, want %d more", len(records), len(trace), tc.beyond)
			}
			if tc.beyond == 0 && !slices.Equal(records, trace) {
				t.Errorf("reported %+v\nreturned %+v", records, trace)
			}
		})
	}
}
