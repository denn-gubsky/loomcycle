package builtin

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/mcp"
)

// RFC HR P4: an mcp feed calls only a tool its agent's author listed in
// workspace.feed_tools, which the agent holds, on a server its tenant sees,
// and which the server does not declare destructive (D16).

type fakeFeedTools struct {
	mu      sync.Mutex
	descs   map[string]mcp.ToolDescriptor // server + "/" + tool
	tenants []string
}

func (f *fakeFeedTools) Describe(ctx context.Context, server, tool string) (mcp.ToolDescriptor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tenants = append(f.tenants, tools.RunIdentity(ctx).TenantID)
	d, ok := f.descs[server+"/"+tool]
	if !ok {
		return mcp.ToolDescriptor{}, &mcp.FeedError{Line: "MCP server \"" + server + "\" has no tool \"" + tool + "\""}
	}
	return d, nil
}

func destructive(v bool) *mcp.ToolAnnotations { return &mcp.ToolAnnotations{DestructiveHint: &v} }

func mcpFeedFixture(t *testing.T) (*fluidFixture, *fakeFeedTools) {
	t.Helper()
	f, _ := feedFixture(t)
	ft := &fakeFeedTools{descs: map[string]mcp.ToolDescriptor{
		"flights/status": {Name: "status", Annotations: destructive(false)},
		"flights/cancel": {Name: "cancel", Annotations: destructive(true)},
		"flights/eta":    {Name: "eta"},
	}}
	f.surface.FeedTools = ft
	return f, ft
}

// mcpCtx is a run of agent "dash" holding the flights server's tools, whose
// definition lists feedTools.
func (f *fluidFixture) mcpCtx(t *testing.T, feedTools ...string) context.Context {
	t.Helper()
	ctx := tools.WithAgentName(f.feedCtx(t, "alice"), "dash")
	pol := tools.PolicyOf(ctx)
	pol.Tools = []string{"Workspace", "Surface", "mcp__flights__status", "mcp__flights__cancel", "mcp__flights__eta"}
	pol.ToolPatterns = []string{"Workspace", "Surface", "mcp__flights__*"}
	pol.Workspace.FeedTools = feedTools
	return tools.WithRunPolicy(ctx, pol)
}

const flightFeed = `{"flight": {"mcp": {"server": "flights", "tool": "status", "args": {"flight": "LH1490"}}, "every_s": 60, "pick": {"gate": "/gate"}, "into": "/flight"}}`

func TestSurface_MCPFeedStoresTheToolAndTheAgentItIsCalledAs(t *testing.T) {
	f, ft := mcpFeedFixture(t)
	ctx := f.mcpCtx(t, "mcp__flights__status")
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)

	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+flightFeed+`}`)
	s, ok := f.storedFeeds(t, ctx, "board")
	if !ok {
		t.Fatal("no feeds stored")
	}
	got := s.Feeds["flight"]
	if src := got.Source; src.Tool != "mcp__flights__status" || src.Agent != "dash" || src.ACL != nil || src.Origin == nil || src.Channel != "" || src.Route != "" || src.Isolated {
		t.Fatalf("source = %+v", got.Source)
	}
	if got.MCP == nil || got.MCP.Server != "flights" || got.MCP.Tool != "status" {
		t.Fatalf("stored mcp = %+v", got.MCP)
	}
	if len(ft.tenants) != 1 || ft.tenants[0] != "acme" {
		t.Fatalf("the tool was looked up for tenants %v, want the run's", ft.tenants)
	}
}

func TestSurface_MCPFeedRefusalsStoreNothing(t *testing.T) {
	for name, c := range map[string]struct {
		feedTools []string
		feeds     string
		class     string
		drop      bool // the run's tools leave the flights server out
	}{
		"not a feed tool": {[]string{"mcp__flights__eta"}, flightFeed, "not_granted", false},
		"no feed tools":   {nil, flightFeed, "not_granted", false},
		"not held":        {[]string{"mcp__flights__status"}, flightFeed, "not_granted", true},
		"destructive": {[]string{"mcp__flights__cancel"},
			`{"a": {"mcp": {"server": "flights", "tool": "cancel"}, "every_s": 60, "pick": "/x", "into": "/x"}}`, "destructive", false},
		"no such tool": {[]string{"mcp__flights__gone"},
			`{"a": {"mcp": {"server": "flights", "tool": "gone"}, "every_s": 60, "pick": "/x", "into": "/x"}}`, "no_tool", false},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := mcpFeedFixture(t)
			ctx := f.mcpCtx(t, c.feedTools...)
			if c.drop {
				pol := tools.PolicyOf(ctx)
				pol.Tools, pol.ToolPatterns = []string{"Workspace", "Surface"}, []string{"Workspace", "Surface"}
				ctx = tools.WithRunPolicy(ctx, pol)
			}
			f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
			f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)
			res := f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+c.feeds+`}`)
			if !res.IsError || !strings.Contains(res.Text, c.class) {
				t.Fatalf("feeds answered %s, want %s", res.Text, c.class)
			}
			if _, ok := f.storedFeeds(t, ctx, "board"); ok {
				t.Fatal("a refused feed set was stored")
			}
		})
	}
}

func TestSurface_MCPFeedRefusedWithNoFeedTools(t *testing.T) {
	f, _ := mcpFeedFixture(t)
	f.surface.FeedTools = nil
	ctx := f.mcpCtx(t, "mcp__flights__status")
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)
	if res := f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+flightFeed+`}`); !res.IsError || !strings.Contains(res.Text, "feeds_off") {
		t.Fatalf("feeds answered %s", res.Text)
	}
}

// The caller's rules the run was held to: a tool they removed is not a feed
// tool, and the subject they were compiled for goes with the feed, so the
// runner reads them again before each call.
func TestSurface_MCPFeedHeldToTheCallersRules(t *testing.T) {
	deny := func(t *testing.T) *authz.Effective {
		eff, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "acme", ID: "alice", Groups: []string{"ops"}},
			Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
			ACLs: map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: []authz.Rule{
				{Effect: authz.Deny, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}},
			}}}}, Now: time.Now()})
		if err != nil {
			t.Fatal(err)
		}
		return eff
	}
	for name, setup := range map[string]func(*testing.T, *tools.RunPolicy){
		"removed by the rules": func(_ *testing.T, p *tools.RunPolicy) { p.ACLRemovedTools = []string{"mcp__flights__status"} },
		"denied by the rules":  func(t *testing.T, p *tools.RunPolicy) { p.ACL = deny(t) },
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := mcpFeedFixture(t)
			ctx := f.mcpCtx(t, "mcp__flights__status")
			pol := tools.PolicyOf(ctx)
			setup(t, &pol)
			ctx = tools.WithRunPolicy(ctx, pol)
			f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
			f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)
			res := f.surfaceCall(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+flightFeed+`}`)
			if !res.IsError || !strings.Contains(res.Text, "not_granted") {
				t.Fatalf("feeds answered %s", res.Text)
			}
		})
	}

	f, _ := mcpFeedFixture(t)
	ctx := f.mcpCtx(t, "mcp__flights__status")
	allow, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "acme", ID: "alice", Groups: []string{"ops"}, Class: "user"},
		Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: []authz.Rule{
			{Effect: authz.Allow, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}},
		}}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	pol := tools.PolicyOf(ctx)
	pol.ACL = allow
	ctx = tools.WithRunPolicy(ctx, pol)
	f.mustOK(t, ctx, `{"op":"open","name":"board"}`)
	f.surfaceOK(t, ctx, `{"op":"open","workspace":"board","tree":`+statTree+`}`)
	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+flightFeed+`}`)
	s, _ := f.storedFeeds(t, ctx, "board")
	got := s.Feeds["flight"].Source.ACL
	if got == nil || got.TenantID != "acme" || got.ID != "alice" || len(got.Groups) != 1 || got.Class != "user" || len(got.HeldTo) != 0 {
		t.Fatalf("stored rules subject = %+v", got)
	}

	// Held to a webhook author's rules too, the run's feed is as well.
	author, err := authz.Compile(authz.Input{Subject: authz.Subject{TenantID: "acme", ID: "ops", Class: "member"},
		Bindings: []authz.Binding{{ACL: "a", SubjectKind: authz.SubjectTenant}},
		ACLs: map[string]authz.ACLVersion{"a": {ACL: authz.ACL{Name: "a", Rules: []authz.Rule{
			{Effect: authz.Allow, Actions: []string{"invoke"}, Resources: []string{"mcp:flights/status"}},
		}}}}, Now: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	pol.ACL = allow.Within(author)
	ctx = tools.WithRunPolicy(ctx, pol)
	f.surfaceOK(t, ctx, `{"op":"feeds","workspace":"board","feeds":`+flightFeed+`}`)
	s, _ = f.storedFeeds(t, ctx, "board")
	if got := s.Feeds["flight"].Source.ACL; got == nil || got.ID != "alice" || len(got.HeldTo) != 1 || got.HeldTo[0].ID != "ops" || got.HeldTo[0].Class != "member" {
		t.Fatalf("stored rules subject of a held run = %+v", got)
	}
}
