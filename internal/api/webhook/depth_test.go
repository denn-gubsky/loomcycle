package webhook

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// depthRunner records the sub-agent depth a run was started at.
type depthRunner struct {
	*fakeRunner
	depth int
}

func (r *depthRunner) RunOnce(ctx context.Context, in runner.RunInput, cb runner.RunCallbacks) error {
	r.depth = builtin.AgentDepth(ctx)
	return r.fakeRunner.RunOnce(ctx, in, cb)
}

// A webhook-triggered run is a top-level run: it starts at sub-agent depth 0,
// as a run started by POST /v1/runs does.
func TestReceiver_TriggeredRunStartsAtDepthZero(t *testing.T) {
	secret := "shhh"
	body := []byte(`{"goal":"go"}`)
	wh := config.Webhook{
		Enabled:        true,
		Delivery:       "spawn",
		Agent:          "planner",
		Auth:           config.WebhookAuth{Kind: "hmac", Header: "X-Hub-Signature-256", SigningSecretEnv: "WH_SECRET"},
		PayloadMapping: map[string]string{"goal": "$.goal"},
	}
	dr := &depthRunner{fakeRunner: &fakeRunner{runID: "run-1", agentID: "agent-1"}, depth: -1}
	rec := newTestReceiver(t, map[string]config.Webhook{"gh": wh}, dr, nil,
		map[string]string{"WH_SECRET": secret}, []string{"WH_SECRET"}, time.Unix(1_700_000_000, 0))
	h := http.Header{}
	h.Set("X-Hub-Signature-256", githubSig(secret, body))
	if w := doPost(rec, "gh", body, h); w.Code != http.StatusAccepted {
		t.Fatalf("status = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if !dr.called {
		t.Fatal("runner was not invoked")
	}
	if dr.depth != 0 {
		t.Errorf("webhook run started at depth %d, want 0", dr.depth)
	}
}
