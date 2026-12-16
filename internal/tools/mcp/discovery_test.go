package mcp_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp/mcptest"
)

// storedCredentialHeaders name a stored credential beside a plain header.
var storedCredentialHeaders = map[string]string{"Authorization": "Bearer $cred:jobs", "X-Env": "prod"}

// storedJobsCredential answers $cred:jobs as a store would that holds one of
// that name for the agent, for the user and for the tenant; nobody has
// $cred:missing.
func storedJobsCredential(ctx context.Context, s, _ string) (string, []string, error) {
	if strings.Contains(s, "$cred:missing") {
		return s, []string{"missing"}, nil
	}
	who := "tenant"
	switch {
	case tools.AgentName(ctx) != "":
		who = "agent-" + tools.AgentName(ctx)
	case tools.RunIdentity(ctx).UserID != "":
		who = "user-" + tools.RunIdentity(ctx).UserID
	}
	return strings.ReplaceAll(s, "$cred:jobs", who), nil, nil
}

// jobsPool pools the server "jobs" at url with the given headers.
func jobsPool(t *testing.T, url string, headers map[string]string, anonymous bool) *mcp.Pool {
	t.Helper()
	pool := mcp.NewPool(func(_, _ string) (mcp.Caller, error) {
		return mcphttp.New(mcphttp.Config{URL: url, Headers: headers, AnonymousDiscovery: anonymous, CredSubstitute: storedJobsCredential})
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	t.Cleanup(pool.Close)
	return pool
}

// discoverStored runs the run-start discovery of tenant acme's server "jobs",
// which has no stored tools.
func discoverStored(ctx context.Context, pool *mcp.Pool, def string, timeout time.Duration, logger *slog.Logger) ([]tools.Tool, []tools.MCPDiscoveryFailure) {
	reg := mcp.NewDynamicRegistry()
	reg.Set(mcp.DynamicMCPServerSpec{TenantID: "acme", Name: "jobs", Transport: "http"})
	reader := fakeDefReader{defs: map[string]json.RawMessage{"acme/jobs": json.RawMessage(def)}}
	return mcp.DynamicToolsForRun(ctx, pool, reg, reader, "acme", map[string]bool{"jobs": true}, timeout, logger)
}

// asRun is the ctx of user alice's run of the agent drafter.
func asRun() context.Context {
	return tools.WithAgentName(tools.WithRunIdentity(context.Background(), tools.RunIdentityValue{TenantID: "acme", UserID: "alice", AgentID: "a_1"}), "drafter")
}

// A list is shown to the whole tenant, so it is asked for with the tenant's
// credential, whoever is on ctx: a top-level run's discovery (no identity
// yet) and a sub-agent's (its parent's, which would resolve to the parent's
// agent or user credential) send the same one.
func TestDynamicToolsForRun_DiscoversWithTheTenantsStoredCredential(t *testing.T) {
	for name, ctx := range map[string]context.Context{"top-level": context.Background(), "sub-agent": asRun()} {
		t.Run(name, func(t *testing.T) {
			up := mcptest.NewServer(t, mcptest.WithRequiredAuthorization("Bearer tenant"))
			out, failed := discoverStored(ctx, jobsPool(t, up.URL, storedCredentialHeaders, false), `{"transport":"http"}`, 5*time.Second, nil)
			if len(out) != 1 || len(failed) != 0 {
				auth, _ := up.AuthorizationSeen("initialize")
				t.Fatalf("tools %d, failures %v; initialize carried %q, want the tenant's credential", len(out), failed, auth)
			}
		})
	}
}

// Anonymous discovery leaves out every header that names a credential, also
// one the run could fill and one with a fallback, and sends the plain ones.
func TestDynamicToolsForRun_AnonymousDiscoverySendsOnlyPlainHeaders(t *testing.T) {
	up := mcptest.NewServer(t)
	headers := map[string]string{
		"X-Env": "prod", "X-Cred": "$cred:jobs", "X-Oauth": "Bearer $oauth:jobs", "X-Ghapp": "Bearer $ghapp:jobs",
		"X-Bearer": "${run.user_bearer}", "X-Named": "${run.credentials.jobs}", "X-Fallback": "${run.credentials.jobs:-anon}",
	}
	ctx := tools.WithMCPDiscoveryCredentials(asRun(), "b", map[string]string{"jobs": "t"})
	if out, failed := discoverStored(ctx, jobsPool(t, up.URL, headers, true), `{"transport":"http","discovery":"anonymous"}`, 5*time.Second, nil); len(out) != 1 {
		t.Fatalf("tools %d, failures %v", len(out), failed)
	}
	for _, method := range []string{"initialize", "tools/list"} {
		for _, r := range up.Requests(method) {
			if r.Header.Get("X-Env") != "prod" {
				t.Errorf("%s went without the plain header", method)
			}
			for h := range headers {
				if h != "X-Env" && r.Header.Get(h) != "" {
					t.Errorf("%s sent %s: %q", method, h, r.Header.Get(h))
				}
			}
		}
	}
}

// A server may bind a session to the identity that opened it. A tool call
// after a discovery, of either kind, must run as the run: its own credential
// on a session that credential opened.
func TestPool_ACallAfterDiscoveryRunsOnTheRunsOwnSession(t *testing.T) {
	for name, anonymous := range map[string]bool{"tenant": false, "anonymous": true} {
		t.Run(name, func(t *testing.T) {
			up := mcptest.NewServer(t, mcptest.WithIdentityBoundSessions())
			pool := jobsPool(t, up.URL, storedCredentialHeaders, anonymous)
			out, failed := discoverStored(context.Background(), pool, `{"transport":"http"}`, 5*time.Second, nil)
			if len(out) != 1 {
				t.Fatalf("discovery failed: %v", failed)
			}
			res, err := out[0].Execute(asRun(), json.RawMessage(`{"user_id":"x"}`))
			if err != nil || res.IsError {
				t.Errorf("the call was refused: %v %s", err, res.Text)
			}
			calls := up.Requests("tools/call")
			if len(calls) != 1 {
				t.Fatalf("%d tools/call requests, want 1", len(calls))
			}
			const want = "Bearer agent-drafter"
			if got := calls[0].Header.Get("Authorization"); got != want || calls[0].SessionOpener != want {
				t.Errorf("the call carried %q on a session opened with %q, want %q for both", got, calls[0].SessionOpener, want)
			}
		})
	}
}

// And the other way: the list a run's own connection fetched is that
// person's, so a later discovery for the tenant asks again as the tenant.
func TestPool_DiscoveryDoesNotShowTheTenantARunsOwnList(t *testing.T) {
	up := mcptest.NewServer(t, mcptest.WithIdentityBoundSessions())
	pool := jobsPool(t, up.URL, storedCredentialHeaders, false)
	if _, _, err := pool.Get(asRun(), "jobs"); err != nil {
		t.Fatal(err)
	}
	if out, failed := discoverStored(asRun(), pool, `{"transport":"http"}`, 5*time.Second, nil); len(out) != 1 {
		t.Fatalf("discovery failed: %v", failed)
	}
	lists := up.Requests("tools/list")
	if last := lists[len(lists)-1]; last.SessionOpener != "Bearer tenant" {
		t.Errorf("the advertised list came from %q's session, want the tenant's", last.SessionOpener)
	}
}

// A server whose requests all carry the same identity keeps one connection.
func TestPool_ASharedDiscoveryUsesTheCallsConnection(t *testing.T) {
	up := mcptest.NewServer(t)
	pool := jobsPool(t, up.URL, map[string]string{"X-Env": "prod"}, false)
	pool.SetShares(func(tenant, name string) bool { return tenant == "acme" && name == "jobs" })
	if out, failed := discoverStored(context.Background(), pool, `{"transport":"http"}`, 5*time.Second, nil); len(out) != 1 {
		t.Fatalf("discovery failed: %v", failed)
	}
	if _, _, err := pool.Get(asRun(), "jobs"); err != nil {
		t.Fatal(err)
	}
	if n := len(up.Requests("initialize")); n != 1 {
		t.Errorf("%d handshakes, want 1", n)
	}
}

// Evicting a server drops its discovery connection too, or a changed
// definition would go on advertising the old server's list.
func TestPool_EvictDropsTheDiscoveryConnection(t *testing.T) {
	up := mcptest.NewServer(t)
	pool := jobsPool(t, up.URL, storedCredentialHeaders, false)
	discoverStored(context.Background(), pool, `{"transport":"http"}`, 5*time.Second, nil)
	if !pool.Evict("acme", "jobs") {
		t.Error("Evict reported nothing evicted")
	}
	discoverStored(context.Background(), pool, `{"transport":"http"}`, 5*time.Second, nil)
	if n := len(up.Requests("initialize")); n != 2 {
		t.Errorf("%d handshakes, want 2: the second discovery reused the evicted connection", n)
	}
}

// Each way a discovery fails has its code, and the report holds none of what
// the operator log may: no URL, header, credential or word of the server's.
func TestDynamicToolsForRun_AFailureIsReportedByItsReason(t *testing.T) {
	const upstreamWords = "SECRET-UPSTREAM-WORDS"
	answer := func(status int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, upstreamWords, status) }
	}
	serve := func(h http.HandlerFunc) string {
		s := httptest.NewServer(h)
		t.Cleanup(s.Close)
		return s.URL
	}
	release := make(chan struct{})
	slow := serve(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) }) // before slow's Close, which waits for its handlers
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	refused := "http://" + ln.Addr().String()
	_ = ln.Close()

	perRun := map[string]string{"Authorization": "Bearer ${run.credentials.jobs}"}
	for _, tc := range []struct {
		name, url string
		headers   map[string]string
		timeout   time.Duration
		want      string
	}{
		{"401", serve(answer(401)), storedCredentialHeaders, 5 * time.Second, mcp.DiscoveryAuthRejected},
		{"403", serve(answer(403)), storedCredentialHeaders, 5 * time.Second, mcp.DiscoveryAuthRejected},
		{"401 after a header was dropped", serve(answer(401)), perRun, 5 * time.Second, mcp.DiscoveryCredentialUnresolved},
		{"connection refused", refused, storedCredentialHeaders, 5 * time.Second, mcp.DiscoveryUnreachable},
		{"no answer", slow, storedCredentialHeaders, 100 * time.Millisecond, mcp.DiscoveryTimeout},
		{"500", serve(answer(500)), storedCredentialHeaders, 5 * time.Second, mcp.DiscoveryProtocolError},
		{"500 after a header was dropped", serve(answer(500)), perRun, 5 * time.Second, mcp.DiscoveryProtocolError},
		{"not JSON-RPC", serve(answer(200)), storedCredentialHeaders, 5 * time.Second, mcp.DiscoveryProtocolError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logged strings.Builder
			out, failed := discoverStored(context.Background(), jobsPool(t, tc.url, tc.headers, false), `{"transport":"http"}`,
				tc.timeout, slog.New(slog.NewTextHandler(&logged, nil)))
			if len(out) != 0 || len(failed) != 1 {
				t.Fatalf("tools %d, failures %v, want one failure", len(out), failed)
			}
			f := failed[0]
			if f.Tool != "mcp__jobs__*" || !strings.Contains(f.Message, "MCP server jobs ") || !strings.Contains(f.Message, "("+tc.want+")") {
				t.Errorf("report = %+v, want reason %s", f, tc.want)
			}
			for _, leak := range []string{upstreamWords, strings.TrimPrefix(tc.url, "http://"), "Authorization", "Bearer", "X-Env"} {
				if strings.Contains(f.Message, leak) {
					t.Errorf("the report holds %q: %s", leak, f.Message)
				}
			}
			if !strings.Contains(logged.String(), "reason="+tc.want) || !strings.Contains(logged.String(), "err=") {
				t.Errorf("the operator log lacks the reason or the error: %s", logged.String())
			}
		})
	}
}

// The advice points at the credential that was used, or missing: the tenant's
// stored one is not to blame for a value the run was started with.
func TestDynamicToolsForRun_TheAdviceNamesTheCredentialAtFault(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) }))
	t.Cleanup(up.Close)
	with := tools.WithMCPDiscoveryCredentials(context.Background(), "b", map[string]string{"jobs": "t"})
	const stored, perRun = "Bearer $cred:jobs", "Bearer ${run.user_bearer}"
	for name, tc := range map[string]struct {
		ctx       context.Context
		headers   map[string]string
		anonymous bool
		want      string
	}{
		"stored, refused":      {with, map[string]string{"Authorization": stored}, false, "(auth_rejected): the server refused to list its tools; discovery signs in with the tenant's stored credential, never a user's or an agent's, so check that one. "},
		"per-run, refused":     {with, map[string]string{"Authorization": perRun}, false, "(auth_rejected): the server refused to list its tools with the value the run was started with (its bearer or one of its credentials), so check that one. "},
		"both, refused":        {with, map[string]string{"Authorization": stored, "X-Run": "${run.credentials.jobs}"}, false, "(auth_rejected): the server refused to list its tools; its headers carried the tenant's stored credential and a value the run was started with, so check both. "},
		"none, refused":        {with, map[string]string{"X-Env": "prod"}, false, "(auth_rejected): the server refused to list its tools, and no header of its definition names a credential. "},
		"anonymous, refused":   {with, map[string]string{"Authorization": stored}, true, "(auth_rejected): the server does not list its tools without sign-in; set discovery: tenant on it. "},
		"stored, missing":      {with, map[string]string{"Authorization": "$cred:missing", "X-Run": perRun}, false, "(credential_unresolved): a stored credential the server's headers name did not resolve for discovery, which uses only the tenant's; store it for the tenant. "},
		"per-run, missing":     {context.Background(), map[string]string{"Authorization": stored, "X-Run": "${run.credentials.jobs}"}, false, "(credential_unresolved): the server's headers name a per-run value (the run's bearer or one of its credentials) that this discovery did not have; only a run started with it can list the tools. "},
		"bearer's own missing": {tools.WithMCPDiscoveryCredentials(context.Background(), "$cred:missing", nil), map[string]string{"Authorization": perRun}, false, "(credential_unresolved): the run's bearer is a stored credential that did not resolve; check that the tenant has it. "},
	} {
		t.Run(name, func(t *testing.T) {
			_, failed := discoverStored(tc.ctx, jobsPool(t, up.URL, tc.headers, tc.anonymous), map[bool]string{
				true: `{"transport":"http","discovery":"anonymous"}`, false: `{"transport":"http"}`}[tc.anonymous], 5*time.Second, nil)
			if len(failed) != 1 || !strings.Contains(failed[0].Message, tc.want) {
				t.Errorf("report = %+v, want %q", failed, tc.want)
			}
		})
	}
}

// A yaml server skipped at boot reports as a dynamic one does; one the agent
// does not name is neither asked nor reported.
func TestStaticToolsForRun_ReportsOnlyTheServersTheAgentNames(t *testing.T) {
	var asked atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		asked.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(up.Close)
	servers := map[string]config.MCPServer{"jobs": {Transport: "http", URL: up.URL}}
	discover := func(want map[string]bool) []tools.MCPDiscoveryFailure {
		_, failed := mcp.StaticToolsForRun(context.Background(), jobsPool(t, up.URL, storedCredentialHeaders, false),
			servers, map[string]bool{"jobs": true}, "acme", want, 5*time.Second, nil)
		return failed
	}
	if failed := discover(map[string]bool{"other": true}); len(failed) != 0 || asked.Load() != 0 {
		t.Errorf("a server the agent does not name: %v after %d requests", failed, asked.Load())
	}
	if failed := discover(map[string]bool{"jobs": true}); len(failed) != 1 || !strings.Contains(failed[0].Message, "(auth_rejected)") {
		t.Errorf("failures = %v, want auth_rejected", failed)
	}
}
