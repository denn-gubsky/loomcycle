package mcp_test

import (
	"context"
	"encoding/json"
	"sync"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/runident"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp/mcptest"
)

func asUser(user string) context.Context {
	return tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme", UserID: user})
}

// callJobs calls the server's tool as ctx's run; a refusal is a test error.
func callJobs(t *testing.T, pool *mcp.Pool, ctx context.Context) {
	t.Helper()
	res, err := mcp.NewTool(pool, "jobs", mcp.ToolDescriptor{Name: "check_user"}).Execute(ctx, json.RawMessage(`{"user_id":"x"}`))
	if err != nil || res.IsError {
		t.Errorf("the call was refused: %v %s", err, res.Text)
	}
}

// Two users of one server each call on a session their own credential
// opened. On one shared session a server that binds identity to it would
// refuse the second user, or serve them as the first.
func TestPool_EachUserCallsOnTheirOwnSession(t *testing.T) {
	check := func(t *testing.T, up *mcptest.Server, perUser int) {
		t.Helper()
		seen := map[string]int{}
		for _, r := range up.Requests("tools/call") {
			auth := r.Header.Get("Authorization")
			seen[auth]++
			if r.SessionOpener != auth {
				t.Errorf("a call with %q ran on the session %q opened", auth, r.SessionOpener)
			}
		}
		for _, want := range []string{"Bearer user-alice", "Bearer user-bob"} {
			if seen[want] != perUser {
				t.Errorf("%d calls with %q, want %d", seen[want], want, perUser)
			}
		}
		if n := len(up.Requests("initialize")); n != 2 {
			t.Errorf("%d sessions, want one per user", n)
		}
	}
	t.Run("sequential", func(t *testing.T) {
		up := mcptest.NewServer(t, mcptest.WithIdentityBoundSessions())
		pool := jobsPool(t, up.URL, storedCredentialHeaders, false)
		for _, user := range []string{"alice", "bob", "alice", "bob"} {
			callJobs(t, pool, asUser(user))
		}
		check(t, up, 2)
	})
	t.Run("concurrent", func(t *testing.T) {
		up := mcptest.NewServer(t, mcptest.WithIdentityBoundSessions())
		pool := jobsPool(t, up.URL, storedCredentialHeaders, false)
		var wg sync.WaitGroup
		for range 5 {
			for _, user := range []string{"alice", "bob"} {
				wg.Go(func() { callJobs(t, pool, asUser(user)) })
			}
		}
		wg.Wait()
		check(t, up, 5)
	})
}

// Everything that can change which credential a call resolves to gets its own
// session, and what cannot does not.
func TestPool_ASessionIsKeyedByWhatDecidesTheCredential(t *testing.T) {
	base := tools.RunIdentityValue{TenantID: "acme", UserID: "alice", AgentID: "a_1", UserBearer: "b1", UserCredentials: map[string]string{"x": "1", "y": "2"}}
	run := func(agent string, change func(*tools.RunIdentityValue)) context.Context {
		id := base
		if change != nil {
			change(&id)
		}
		return tools.WithAgentName(tools.WithRunIdentity(context.Background(), id), agent)
	}
	for name, tc := range map[string]struct {
		other    context.Context
		sessions int
	}{
		"another run of the same":   {run("drafter", func(id *tools.RunIdentityValue) { id.AgentID, id.RootRunID = "a_2", "r_2" }), 1},
		"another agent":             {run("critic", nil), 2},
		"another bearer":            {run("drafter", func(id *tools.RunIdentityValue) { id.UserBearer = "b2" }), 2},
		"another credential value":  {run("drafter", func(id *tools.RunIdentityValue) { id.UserCredentials = map[string]string{"x": "1", "y": "3"} }), 2},
		"values swapped":            {run("drafter", func(id *tools.RunIdentityValue) { id.UserCredentials = map[string]string{"x": "2", "y": "1"} }), 2},
		"the user's scope withheld": {run("drafter", func(id *tools.RunIdentityValue) { id.CredentialsNoUserScope = true }), 2},
		"a credential lend": {run("drafter", func(id *tools.RunIdentityValue) {
			id.CredentialLend = &runident.CredentialLend{Parent: "p", Child: "drafter", Names: []string{"x"}}
		}), 2},
		"a user named like an agent": {tools.WithAgentName(asUser("drafter"), "alice"), 2},
	} {
		t.Run(name, func(t *testing.T) {
			up := mcptest.NewServer(t)
			pool := jobsPool(t, up.URL, storedCredentialHeaders, false)
			for _, ctx := range []context.Context{run("drafter", nil), tc.other} {
				if _, _, err := pool.Get(ctx, "jobs"); err != nil {
					t.Fatal(err)
				}
			}
			if n := len(up.Requests("initialize")); n != tc.sessions {
				t.Errorf("%d sessions, want %d", n, tc.sessions)
			}
		})
	}
}
