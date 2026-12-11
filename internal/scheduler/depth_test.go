package scheduler

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// depthRunner records the sub-agent depth each run was started at.
type depthRunner struct {
	*fakeRunner
	mu     sync.Mutex
	depths []int
}

func (r *depthRunner) RunOnce(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	r.mu.Lock()
	r.depths = append(r.depths, builtin.AgentDepth(ctx))
	r.mu.Unlock()
	return r.fakeRunner.RunOnce(ctx, in, cb)
}

// A scheduled run is a top-level run: it starts at sub-agent depth 0, as a
// run started by POST /v1/runs does, so a chain it starts may go as deep as
// one started by hand.
func TestScheduler_ScheduledRunStartsAtDepthZero(t *testing.T) {
	enabled := true
	def := scheduleDef{Agent: "planner", Schedule: "0 * * * *", Enabled: &enabled}
	sched, fr, _, _, _ := schedulerFixture(t, def, time.Now().Add(-1*time.Minute))
	dr := &depthRunner{fakeRunner: fr}
	sched.runner = dr

	fireT(t, sched)

	dr.mu.Lock()
	defer dr.mu.Unlock()
	if len(dr.depths) != 1 || dr.depths[0] != 0 {
		t.Errorf("scheduled run depths = %v, want [0]", dr.depths)
	}
}
