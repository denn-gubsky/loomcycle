package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// callerHeaders makes one request on ctx to a server whose headers name every
// identifier of the caller, and returns the header it got:
// user|agent|run|session|walk.
func callerHeaders(t *testing.T, ctx context.Context) string {
	t.Helper()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-Caller")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	defer srv.Close()
	c, err := New(Config{URL: srv.URL, Headers: map[string]string{
		"X-Caller": "${run.user_id}|${run.agent}|${run.run_id}|${run.session_id}|${run.walk_id}",
	}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Call(ctx, "tools/call", map[string]any{}); err != nil {
		t.Fatal(err)
	}
	return got
}

func callerCtx(ident tools.RunIdentityValue) context.Context {
	ident.SessionID = "s1"
	ctx := tools.WithRunIdentity(context.Background(), ident)
	return tools.WithRunID(tools.WithAgentName(ctx, "writer"), "r1")
}

func TestCallerIDs_ReachTheServer(t *testing.T) {
	withheld := &atomic.Bool{}
	withheld.Store(true)
	alice := callerCtx(tools.RunIdentityValue{UserID: "alice"})
	inWalk := callerCtx(tools.RunIdentityValue{UserID: "alice", WalkID: "r_walk"})
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"a run":                      {alice, "alice|writer|r1|s1|"},
		"a run of a team walk":       {inWalk, "alice|writer|r1|s1|r_walk"},
		"a user nobody vouched for":  {callerCtx(tools.RunIdentityValue{UserID: "alice", CredentialsNoUserScope: true}), "|writer|r1|s1|"},
		"another person sent a turn": {callerCtx(tools.RunIdentityValue{UserID: "alice", UserScopeWithheld: withheld}), "|writer|r1|s1|"},
		"a discovery":                {tools.WithMCPDiscovery(inWalk), "||||"},
		"no run":                     {context.Background(), "||||"},
		"an unsafe name":             {callerCtx(tools.RunIdentityValue{UserID: "é%\r\nX-Admin: 1"}), "%C3%A9%25%0D%0AX-Admin: 1|writer|r1|s1|"},
		"a name that is a token":     {callerCtx(tools.RunIdentityValue{UserID: "${run.agent}"}), "${run.agent}|writer|r1|s1|"},
	} {
		if got := callerHeaders(t, tc.ctx); got != tc.want {
			t.Errorf("%s: the server got %q, want %q", name, got, tc.want)
		}
	}
}
