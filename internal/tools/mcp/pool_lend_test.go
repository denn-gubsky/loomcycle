package mcp_test

import (
	"context"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp/mcptest"
)

// lentJobsCredential answers $cred:jobs as the credential engine would for a
// lend (RFC IK): a run its parent lent "jobs" gets the parent's credential,
// any other run its agent's own.
func lentJobsCredential(ctx context.Context, s, _ string) (string, []string, error) {
	agent := tools.AgentName(ctx)
	who := "agent-" + agent
	if l := tools.RunIdentity(ctx).CredentialLend; l.Lends(agent, "jobs") {
		who = "lent-" + l.Parent
	}
	return strings.ReplaceAll(s, "$cred:jobs", who), nil, nil
}

// reviewerRun is a webhook run of x/reviewer, lent "jobs" by parent ("" for
// a run lent nothing).
func reviewerRun(parent string) context.Context {
	id := tools.RunIdentityValue{TenantID: "acme", UserID: "hook-user", AgentID: "a_" + parent, CredentialsNoUserScope: true}
	if parent != "" {
		id.CredentialLend = &runident.CredentialLend{Parent: parent, Child: "x/reviewer", Names: []string{"jobs"}}
	}
	return tools.WithAgentName(tools.WithRunIdentity(context.Background(), id), "x/reviewer")
}

// Two children of one agent, lent the same name by different parents, and a
// child lent nothing each call on a session their own credential opened. On a
// shared session a server that binds identity at its open would serve one
// parent's child with the other parent's credential.
func TestPool_ChildrenLentByDifferentParentsCallOnTheirOwnSessions(t *testing.T) {
	up := mcptest.NewServer(t, mcptest.WithIdentityBoundSessions())
	pool := mcp.NewPool(func(_, _ string) (mcp.Caller, error) {
		return mcphttp.New(mcphttp.Config{URL: up.URL, Headers: storedCredentialHeaders, CredSubstitute: lentJobsCredential})
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	t.Cleanup(pool.Close)
	for _, parent := range []string{"x/orchestrator-alpha", "x/orchestrator-beta", "", "x/orchestrator-alpha", "x/orchestrator-beta", ""} {
		callJobs(t, pool, reviewerRun(parent))
	}
	seen := map[string]int{}
	for _, r := range up.Requests("tools/call") {
		auth := r.Header.Get("Authorization")
		seen[auth]++
		if r.SessionOpener != auth {
			t.Errorf("a call with %q ran on the session %q opened", auth, r.SessionOpener)
		}
	}
	for _, want := range []string{"Bearer lent-x/orchestrator-alpha", "Bearer lent-x/orchestrator-beta", "Bearer agent-x/reviewer"} {
		if seen[want] != 2 {
			t.Errorf("%d calls with %q, want 2", seen[want], want)
		}
	}
	if n := len(up.Requests("initialize")); n != 3 {
		t.Errorf("%d sessions, want one per lend and one for the run lent nothing", n)
	}
}
