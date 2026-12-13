package a2a

import (
	"context"
	"testing"
	"time"

	a2asdk "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/a2aproject/a2a-go/v2/a2asrv"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// A run an A2A peer starts is a top-level run: it starts at sub-agent depth 0,
// as a run started by POST /v1/runs does.
func TestExecutor_PeerRunStartsAtDepthZero(t *testing.T) {
	br := &blockingRunner{gotCtx: make(chan context.Context, 1), release: make(chan struct{})}
	defer close(br.release)
	ex := NewExecutor(br, &fakeConnector{}, &fakeRuns{byAgentID: map[string]store.Run{}}, "planner")
	execCtx := &a2asrv.ExecutorContext{
		TaskID:  "task-depth",
		Message: a2asdk.NewMessage(a2asdk.MessageRoleUser, a2asdk.NewTextPart("hi")),
	}
	go collect(ex.Execute(context.Background(), execCtx))
	select {
	case runCtx := <-br.gotCtx:
		if d := builtin.AgentDepth(runCtx); d != 0 {
			t.Errorf("A2A run started at depth %d, want 0", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runner never started")
	}
}
