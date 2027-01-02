package builtin

import (
	"context"
	"errors"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/teamrun"
)

// The calling run's cancel stops a poll-mode walk's member before the walk's
// own ctx hears of it. The step it ends is cancelled, as the walk's run is,
// and not failed.
func TestTeamDefStep_ACancelThatReachesTheMemberFirstIsNoFailure(t *testing.T) {
	tool, base, done := teamDefFixture(t)
	defer done()
	createTeam(t, tool, base, "rev", validTeamGraph)
	run, endRun := context.WithCancelCause(context.Background())
	tool.Spawn = func(context.Context, string, teamrun.Prompt, string) (teamrun.SpawnResult, error) {
		endRun(errors.New("the parent run was cancelled"))
		return teamrun.SpawnResult{RunID: "r_member"}, context.Canceled
	}
	tool.WalkRun = (&walkRunRecorder{}).open
	type recorded struct {
		walk string
		step teamrun.Step
	}
	steps := make(chan recorded, 4)
	tool.RecordStep = func(_ context.Context, walkRunID string, s teamrun.Step) { steps <- recorded{walkRunID, s} }
	ctx, bg := withParentRun(base, run)
	id := startPollWalk(t, tool, ctx, "")
	waitUntil(t, func() bool { v, _ := bg.Lookup(id); return v.Ended() })
	if len(steps) != 1 {
		t.Fatalf("%d steps recorded, want 1", len(steps))
	}
	if got := <-steps; got.walk != id || got.step.Outcome != teamrun.StepCancelled || got.step.Visit != 1 {
		t.Errorf("recorded %+v, want the walk's first step cancelled", got)
	}
}
