package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	loommcp "github.com/denn-gubsky/loomcycle/internal/tools/mcp"
	mcphttp "github.com/denn-gubsky/loomcycle/internal/tools/mcp/http"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp/mcptest"
)

// serveMCP gives srv a dynamic MCP server of the shared tenant per entry of
// urls, none with stored tools, discovered as production does it.
func serveMCP(t *testing.T, srv *Server, urls map[string]string) {
	t.Helper()
	headers := map[string]string{"Authorization": "Bearer $cred:jobs"}
	pool := loommcp.NewPool(func(_, name string) (loommcp.Caller, error) {
		return mcphttp.New(mcphttp.Config{URL: urls[name], Headers: headers, CredSubstitute: func(ctx context.Context, s, _ string) (string, []string, error) {
			who := "tenant"
			if tools.RunIdentity(ctx).UserID != "" || tools.AgentName(ctx) != "" {
				who = "caller"
			}
			return strings.ReplaceAll(s, "$cred:jobs", who), nil, nil
		}})
	}, nil, func(ctx context.Context) string { return tools.RunIdentity(ctx).TenantID })
	t.Cleanup(pool.Close)
	reg := loommcp.NewDynamicRegistry()
	for name, url := range urls {
		reg.Set(loommcp.DynamicMCPServerSpec{Name: name, Transport: "http", URL: url, Headers: headers})
	}
	reader := activeDefReaderFunc(func(context.Context, string, string) (json.RawMessage, bool) {
		return json.RawMessage(`{"transport":"http"}`), true
	})
	srv.SetDynamicToolEnumerator(func(ctx context.Context, tenant string, want map[string]bool) ([]tools.Tool, []tools.MCPDiscoveryFailure) {
		return loommcp.DynamicToolsForRun(ctx, pool, reg, reader, tenant, want, 5*time.Second, nil)
	})
}

// A run is told, once at its start, of each MCP server its agent names whose
// tools could not be listed — a fresh run, a sub-agent and a resumed run
// alike — and starts with its other tools.
func TestRun_ReportsTheMCPServersItCouldNotList(t *testing.T) {
	refusing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "SECRET-UPSTREAM-WORDS", http.StatusUnauthorized)
	}))
	t.Cleanup(refusing.Close)
	good := mcptest.NewServer(t, mcptest.WithToolName("getAgentContext"))

	e := aclResumeFixture(t, false, map[string][][]providers.Event{
		"worker": {toolCallTurn("tu_child", "Agent", `{"name":"child","prompt":"work"}`), endTurn(), endTurn()},
		"child":  {endTurn()},
	})
	for _, name := range []string{"worker", "child"} {
		e.srv.cfg().Agents[name] = config.AgentDef{Model: "stub-model", SystemPrompt: "role:" + name + ".", Tools: []string{"Agent", "mcp__jobs__*", "mcp__good__*"}}
	}
	serveMCP(t, e.srv, map[string]string{"jobs": refusing.URL, "good": good.URL, "unnamed": refusing.URL})

	reports := func(run store.Run) []string {
		var out []string
		for _, ev := range eventsOf(t, e.st, run, string(providers.EventCapabilityInert)) {
			if strings.Contains(ev, `"gate":"mcp_discovery"`) {
				out = append(out, ev)
			}
		}
		return out
	}
	check := func(which string, run store.Run, want int) {
		t.Helper()
		got := reports(run)
		if len(got) != want {
			t.Fatalf("%s: %d report(s), want %d: %v", which, len(got), want, got)
		}
		last := got[len(got)-1]
		if !strings.Contains(last, `"tool":"mcp__jobs__*"`) || !strings.Contains(last, "(auth_rejected)") {
			t.Errorf("%s: report = %s", which, last)
		}
		for _, leak := range []string{"SECRET-UPSTREAM-WORDS", strings.TrimPrefix(refusing.URL, "http://"), "Authorization", "Bearer"} {
			if strings.Contains(last, leak) {
				t.Errorf("%s: the report holds %q: %s", which, leak, last)
			}
		}
	}

	run := e.startAs(t, "worker", "a_discovery")
	check("fresh run", run, 1)
	kids, err := e.st.ListRunsByParentAgentID(context.Background(), "a_discovery")
	if err != nil || len(kids) != 1 {
		t.Fatalf("children: %d, %v", len(kids), err)
	}
	check("sub-agent", kids[0], 1)

	parkForResume(t, e.srv, run.ID)
	resumeOne(t, e.srv)
	waitLoopGone(t, e.srv, run)
	check("resumed run", run, 2)

	for _, role := range []string{"worker", "child"} {
		for i, names := range e.prov.toolsOf(role) {
			if !slices.Contains(names, "mcp__good__getAgentContext") || !slices.Contains(names, "Agent") {
				t.Errorf("%s call %d was offered %v, want its other tools", role, i, names)
			}
		}
	}
	// The sub-agent ran on its parent's ctx, the user's: all the same the
	// tenant's credential listed the tools.
	for _, r := range good.Requests("initialize") {
		if got := r.Header.Get("Authorization"); got != "Bearer tenant" {
			t.Errorf("a discovery carried %q, want the tenant's credential", got)
		}
	}
}

// A server looked at twice, as a yaml name a tenant's own server shadows is,
// is reported once, and not at all when either look listed its tools.
func TestUnlistedServers_OneReportPerServerWithoutTools(t *testing.T) {
	failed := []tools.MCPDiscoveryFailure{{Tool: "mcp__a__*"}, {Tool: "mcp__b__*", Message: "first"}, {Tool: "mcp__b__*", Message: "second"}}
	got := unlistedServers(failed, []tools.Tool{namedTool{"mcp__a__x"}})
	if len(got) != 1 || got[0].Message != "first" {
		t.Errorf("unlistedServers = %+v, want b's first failure only", got)
	}
}
