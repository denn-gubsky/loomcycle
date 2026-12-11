package http

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/limits"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

func atDepth(ctx context.Context, d int) context.Context {
	for i := 0; i < d; i++ {
		ctx = builtin.IncrementAgentDepth(ctx)
	}
	return ctx
}

// The server's Agent tool reads LOOMCYCLE_MAX_AGENT_DEPTH from the config: a
// spawn from a run at the configured depth is refused naming that number.
func TestAgentToolWiring_UsesTheConfiguredDepthLimit(t *testing.T) {
	srv := newResidentTestServer(t)
	srv.cfg().Env.MaxAgentDepth = 2
	var agent *builtin.AgentTool
	for _, tl := range srv.tools {
		if a, ok := tl.(*builtin.AgentTool); ok {
			agent = a
		}
	}
	if agent == nil {
		t.Fatal("server has no Agent tool")
	}
	ctx := atDepth(residentParentCtx("parent-agent", ""), 2)
	res, err := agent.Execute(ctx, json.RawMessage(`{"name":"child","prompt":"go"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Text, "max sub-agent recursion depth (2) reached") {
		t.Errorf("spawn at depth 2 with limit 2: %+v, want the depth refusal naming 2", res)
	}
}

// A team walk is bounded by the same configured limit, and by the default
// when none is set.
func TestAdmitTeamRun_UsesTheConfiguredDepthLimit(t *testing.T) {
	for _, tc := range []struct {
		setting, limit int
	}{
		{0, config.MaxAgentDepthDefault},
		{2, 2},
		{9, 9},
	} {
		cfg := &config.Config{}
		cfg.Env.MaxAgentDepth = tc.setting
		s := &Server{cfgHolder: config.NewHolder(cfg), limits: limits.New(nil)}
		if _, err := s.admitTeamRun(atDepth(context.Background(), tc.limit-1)); err != nil {
			t.Errorf("setting %d: walk from depth %d refused: %v", tc.setting, tc.limit-1, err)
		}
		_, err := s.admitTeamRun(atDepth(context.Background(), tc.limit))
		if err == nil || !strings.Contains(err.Error(), "max agent depth") {
			t.Errorf("setting %d: walk from depth %d: err = %v, want the depth refusal", tc.setting, tc.limit, err)
		}
	}
}
