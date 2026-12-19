package tools

import (
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/config"
)

// RFC GW: a child holds the operations both it and its parent run hold, may
// open only when both may, and is held to the stricter engine requirement. A
// parent with no workspace access passes none on, whatever the child lists.
func TestRunPolicy_WorkspaceNarrowsForAChild(t *testing.T) {
	none := WorkspacePolicyValue{}
	all := WorkspacePolicyValue{Read: true, Write: true, Exec: true, Open: true}
	read := WorkspacePolicyValue{Read: true}
	readHost := WorkspacePolicyValue{Read: true, Engine: "host"}
	allContainer := WorkspacePolicyValue{Read: true, Write: true, Exec: true, Open: true, Engine: "container"}
	for _, c := range []struct {
		name        string
		parent, own WorkspacePolicyValue
		want        WorkspacePolicyValue
	}{
		{"neither grants", none, none, none},
		{"a parent with none passes none on", none, all, none},
		{"a child that lists none takes none", all, none, none},
		{"a read-only parent withholds exec and open", read, all, read},
		{"a read-only child gains nothing", all, read, read},
		{"the parent's engine requirement holds", allContainer, readHost, WorkspacePolicyValue{Read: true, Engine: "container"}},
		{"the child's engine requirement holds", readHost, allContainer, WorkspacePolicyValue{Read: true, Engine: "container"}},
		{"no shared op leaves nothing, engine and all", WorkspacePolicyValue{Exec: true, Engine: "host"}, read, none},
		// RFC GW P8: share passes down only when both may.
		{"share needs both sides", WorkspacePolicyValue{Read: true, Share: true}, WorkspacePolicyValue{Read: true}, read},
		{"a sharing parent and child keep share", WorkspacePolicyValue{Read: true, Share: true}, WorkspacePolicyValue{Read: true, Write: true, Share: true}, WorkspacePolicyValue{Read: true, Share: true}},
		{"a child cannot share past its parent", read, WorkspacePolicyValue{Read: true, Share: true}, read},
		{"templates needs both sides", WorkspacePolicyValue{Read: true, Templates: true}, WorkspacePolicyValue{Read: true}, read},
		// RFC HH §4, D6: the toolchains either requires, so the stricter
		// wins; a side requiring none adds none.
		{"toolchains are the union", WorkspacePolicyValue{Read: true, Toolchains: []string{"cpp", "cmake"}}, WorkspacePolicyValue{Read: true, Toolchains: []string{"go", "cpp"}},
			WorkspacePolicyValue{Read: true, Toolchains: []string{"go", "cpp", "cmake"}}},
		{"a parent's toolchains hold for a child requiring none", WorkspacePolicyValue{Read: true, Toolchains: []string{"cpp"}}, read, WorkspacePolicyValue{Read: true, Toolchains: []string{"cpp"}}},
		{"a child's toolchains hold", read, WorkspacePolicyValue{Read: true, Toolchains: []string{"go"}}, WorkspacePolicyValue{Read: true, Toolchains: []string{"go"}}},
		// RFC HL §6: link (declare workspace channels) only when both may.
		{"link needs both sides", WorkspacePolicyValue{Read: true, Open: true, Link: true}, WorkspacePolicyValue{Read: true, Open: true}, WorkspacePolicyValue{Read: true, Open: true}},
		{"a child cannot link past its parent", WorkspacePolicyValue{Read: true, Open: true}, WorkspacePolicyValue{Read: true, Open: true, Link: true}, WorkspacePolicyValue{Read: true, Open: true}},
		{"a child keeps link when both hold it", WorkspacePolicyValue{Read: true, Open: true, Link: true}, WorkspacePolicyValue{Open: true, Link: true}, WorkspacePolicyValue{Open: true, Link: true}},
		{"a child cannot open a surface past its parent", WorkspacePolicyValue{Read: true, Open: true}, WorkspacePolicyValue{Read: true, Open: true, Surface: true}, WorkspacePolicyValue{Read: true, Open: true}},
		{"a child keeps surface when both hold it", WorkspacePolicyValue{Read: true, Open: true, Surface: true}, WorkspacePolicyValue{Open: true, Surface: true}, WorkspacePolicyValue{Open: true, Surface: true}},
		// RFC IH §7: a sub-agent holds surface_share only if its parent does.
		{"a child cannot share a surface past its parent", WorkspacePolicyValue{Open: true, Surface: true}, WorkspacePolicyValue{Open: true, Surface: true, SurfaceShare: true}, WorkspacePolicyValue{Open: true, Surface: true}},
		{"a child keeps surface_share when both hold it", WorkspacePolicyValue{Open: true, Surface: true, SurfaceShare: true}, WorkspacePolicyValue{Open: true, Surface: true, SurfaceShare: true}, WorkspacePolicyValue{Open: true, Surface: true, SurfaceShare: true}},
		// RFC IH §6.13.7: a sub-agent holds surface_persist only if its
		// parent does.
		{"a child cannot keep a surface past its parent", WorkspacePolicyValue{Open: true, Surface: true}, WorkspacePolicyValue{Open: true, Surface: true, SurfacePersist: true}, WorkspacePolicyValue{Open: true, Surface: true}},
		{"a child keeps surface_persist when both hold it", WorkspacePolicyValue{Open: true, Surface: true, SurfacePersist: true}, WorkspacePolicyValue{Open: true, Surface: true, SurfacePersist: true}, WorkspacePolicyValue{Open: true, Surface: true, SurfacePersist: true}},
		{"a child keeps templates when both hold it", WorkspacePolicyValue{Read: true, Templates: true}, WorkspacePolicyValue{Read: true, Templates: true}, WorkspacePolicyValue{Read: true, Templates: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := RunPolicy{Workspace: c.parent}.Inherit(ChildGrant{Own: RunPolicy{Workspace: c.own}}).Workspace
			if !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

// WorkspaceFor reads a definition's block: nil and a block granting nothing
// both grant nothing (engine included), unknown ops grant nothing, and Ops
// and Grant report the result.
func TestWorkspaceFor_ReadsTheBlockAndGrantRoundTrips(t *testing.T) {
	for _, c := range []struct {
		name    string
		in      *config.AgentWorkspace
		want    WorkspacePolicyValue
		wantOps []string
	}{
		{"absent", nil, WorkspacePolicyValue{}, []string{}},
		{"engine only", &config.AgentWorkspace{Engine: "container"}, WorkspacePolicyValue{}, []string{}},
		{"unknown op", &config.AgentWorkspace{Ops: []string{"run"}}, WorkspacePolicyValue{}, []string{}},
		{"exec and read", &config.AgentWorkspace{Ops: []string{"exec", "read"}, Engine: "host"},
			WorkspacePolicyValue{Read: true, Exec: true, Engine: "host"}, []string{"read", "exec"}},
		{"open only", &config.AgentWorkspace{Open: true}, WorkspacePolicyValue{Open: true}, []string{}},
		{"read and share", &config.AgentWorkspace{Ops: []string{"read"}, Share: true}, WorkspacePolicyValue{Read: true, Share: true}, []string{"read"}},
		// share hands over only ops the agent holds: with none it grants nothing.
		{"share alone", &config.AgentWorkspace{Share: true}, WorkspacePolicyValue{}, []string{}},
		// RFC GW P4: egress bounds the workspaces the agent opens.
		{"open with routes", &config.AgentWorkspace{Open: true, Egress: []string{"pypi", "npm"}},
			WorkspacePolicyValue{Open: true, Egress: []string{"pypi", "npm"}}, []string{}},
		{"egress alone", &config.AgentWorkspace{Egress: []string{"pypi"}}, WorkspacePolicyValue{}, []string{}},
		// RFC HL §6: link rides the block and the spawn record.
		{"open with link", &config.AgentWorkspace{Ops: []string{"exec"}, Open: true, Link: true},
			WorkspacePolicyValue{Exec: true, Open: true, Link: true}, []string{"exec"}},
		{"link alone", &config.AgentWorkspace{Link: true}, WorkspacePolicyValue{}, []string{}},
		// RFC HH §4: the toolchains every workspace it opens must have.
		{"open with toolchains", &config.AgentWorkspace{Open: true, Toolchains: []string{"cpp", "cmake"}},
			WorkspacePolicyValue{Open: true, Toolchains: []string{"cpp", "cmake"}}, []string{}},
		// RFC IO §5: the app grant rides the block and the spawn record.
		{"open with app", &config.AgentWorkspace{Open: true, App: &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}}},
			WorkspacePolicyValue{Open: true, App: &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}}}, []string{}},
		// A program runs in a workspace: with none, the grant reaches nothing.
		{"app alone", &config.AgentWorkspace{App: &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}}}, WorkspacePolicyValue{}, []string{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := WorkspaceFor(c.in)
			if !reflect.DeepEqual(got, c.want) {
				t.Fatalf("WorkspaceFor(%+v) = %+v, want %+v", c.in, got, c.want)
			}
			if ops := got.Ops(); ops == nil || !reflect.DeepEqual(ops, c.wantOps) {
				t.Errorf("Ops() = %#v, want %#v", ops, c.wantOps)
			}
			if back := WorkspaceFor(got.Grant()); !reflect.DeepEqual(back, got) {
				t.Errorf("WorkspaceFor(Grant()) = %+v, want %+v", back, got)
			}
			if got.Grant() == nil && got.Grants() {
				t.Error("Grant() is nil for a policy that grants something")
			}
			if got.Allows("read") != got.Read || got.Allows("exec") != got.Exec || got.Allows("open") {
				t.Errorf("Allows disagrees with %+v", got)
			}
		})
	}
}

// AcceptsEngine: a workspace's engine meets the requirement when it is at
// least as isolating; an unknown engine never does.
func TestWorkspacePolicyValue_AcceptsEngineAtLeastTheRequirement(t *testing.T) {
	for _, c := range []struct {
		req, engine string
		want        bool
	}{
		{"", "host", true}, {"", "container", true},
		{"host", "host", true}, {"host", "container", true},
		{"container", "host", false}, {"container", "container", true},
		{"", "vm", false}, {"", "", false},
	} {
		if got := (WorkspacePolicyValue{Exec: true, Engine: c.req}).AcceptsEngine(c.engine); got != c.want {
			t.Errorf("requirement %q, engine %q: got %v, want %v", c.req, c.engine, got, c.want)
		}
	}
}

// RFC GW §6.3, §7: a child holds only the routes both it and its parent
// list, in the order of its own list; a side that lists none leaves the child
// none; and a child left with no workspace access keeps no routes.
func TestWorkspacePolicy_ChildEgressIsTheIntersection(t *testing.T) {
	open := func(routes ...string) WorkspacePolicyValue {
		return WorkspacePolicyValue{Read: true, Open: true, Egress: routes}
	}
	for _, c := range []struct {
		name        string
		parent, own WorkspacePolicyValue
		want        []string
	}{
		{"both list the same", open("pypi", "npm"), open("pypi", "npm"), []string{"pypi", "npm"}},
		{"the child's order", open("npm", "crm", "pypi"), open("pypi", "npm"), []string{"pypi", "npm"}},
		{"a route only the child lists is dropped", open("pypi"), open("pypi", "crm"), []string{"pypi"}},
		{"a route only the parent lists is not gained", open("pypi", "crm"), open("pypi"), []string{"pypi"}},
		{"a parent with no routes passes none on", open(), open("pypi"), nil},
		{"a child that lists none takes none", open("pypi"), open(), nil},
		{"nothing shared", open("crm"), open("pypi"), nil},
		{"no workspace access keeps no routes", WorkspacePolicyValue{Egress: []string{"pypi"}}, open("pypi"), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := NarrowWorkspace(c.parent, c.own).Egress
			if len(got) != len(c.want) || (len(got) > 0 && !reflect.DeepEqual(got, c.want)) {
				t.Errorf("egress = %#v, want %#v", got, c.want)
			}
			if len(got) > 0 && len(c.own.Egress) > 0 && &got[0] == &c.own.Egress[0] {
				t.Error("the child's list aliases its definition's")
			}
		})
	}
}

// RFC HR §3.5: a child polls only the feed tools both its parent's and its
// own definition list, and the spawn record keeps them for a resume.
func TestWorkspacePolicy_ChildFeedToolsAreTheIntersection(t *testing.T) {
	open := func(feed ...string) WorkspacePolicyValue {
		return WorkspacePolicyValue{Read: true, Open: true, Surface: true, FeedTools: feed}
	}
	for _, c := range []struct {
		name        string
		parent, own WorkspacePolicyValue
		want        []string
	}{
		{"both list it", open("mcp__a__x", "mcp__a__y"), open("mcp__a__y"), []string{"mcp__a__y"}},
		{"only the child lists it", open("mcp__a__x"), open("mcp__a__x", "mcp__b__z"), []string{"mcp__a__x"}},
		{"only the parent lists it", open("mcp__a__x", "mcp__b__z"), open("mcp__a__x"), []string{"mcp__a__x"}},
		{"none shared", open("mcp__a__x"), open("mcp__b__z"), nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := NarrowWorkspace(c.parent, c.own).FeedTools
			if len(got) != len(c.want) || (len(got) > 0 && !reflect.DeepEqual(got, c.want)) {
				t.Errorf("feed tools = %#v, want %#v", got, c.want)
			}
		})
	}
	v := open("mcp__a__x")
	if got := WorkspaceFor(v.Grant()).FeedTools; !reflect.DeepEqual(got, []string{"mcp__a__x"}) {
		t.Errorf("the spawn record lost the feed tools: %v", got)
	}
	if got := v.Report()["feed_tools"]; !reflect.DeepEqual(got, []string{"mcp__a__x"}) {
		t.Errorf("report feed_tools = %v", got)
	}
}

// RFC IO §5: a spawned child's app grant is what both its own definition
// and its parent's run grant: the ops both name, the scopes both name, the
// lower rate and budget. A side with no app grant leaves the child none,
// and a model op does not survive a side with no budget.
func TestNarrowWorkspace_AppIntersectsDownTheSpawnTree(t *testing.T) {
	ws := func(app *config.AgentWorkspaceApp) WorkspacePolicyValue {
		return WorkspacePolicyValue{Exec: true, Open: true, App: app}
	}
	parent := &config.AgentWorkspaceApp{
		Tools:       map[string][]string{"Document": {"get_document", "search", "update_chunk"}, "Path": {"ls"}, "Decision": {"call"}},
		Scopes:      []string{"user", "tenant"},
		RatePerS:    10,
		ModelBudget: &config.AppModelBudget{Tokens: 1000, USD: 2},
	}
	own := &config.AgentWorkspaceApp{
		Tools:       map[string][]string{"Document": {"search", "delete_chunk"}, "Memory": {"get"}, "Decision": {"call"}},
		Scopes:      []string{"tenant", "agent"},
		ModelBudget: &config.AppModelBudget{Tokens: 5000},
	}
	got := NarrowWorkspace(ws(parent), ws(own)).App
	want := &config.AgentWorkspaceApp{
		Tools:       map[string][]string{"Document": {"search"}, "Decision": {"call"}},
		Scopes:      []string{"tenant"},
		RatePerS:    10,
		ModelBudget: &config.AppModelBudget{Tokens: 1000, USD: 2},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("narrowed app = %+v, want %+v", got, want)
	}
	if parent.Tools["Document"][0] != "get_document" || own.ModelBudget.Tokens != 5000 {
		t.Error("narrowing changed its inputs")
	}

	if got := NarrowWorkspace(ws(parent), ws(nil)).App; got != nil {
		t.Errorf("own side without app: %+v, want nil", got)
	}
	if got := NarrowWorkspace(ws(nil), ws(own)).App; got != nil {
		t.Errorf("parent side without app: %+v, want nil", got)
	}
	// No budget on one side: the model op goes, the rest stays.
	noBudget := &config.AgentWorkspaceApp{Tools: map[string][]string{"Decision": {"call"}, "Document": {"search"}}, Scopes: []string{"tenant"}, RatePerS: 50}
	got = NarrowWorkspace(ws(parent), ws(noBudget)).App
	want = &config.AgentWorkspaceApp{Tools: map[string][]string{"Document": {"search"}}, Scopes: []string{"tenant"}, RatePerS: 10}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("one side without a budget = %+v, want %+v", got, want)
	}
	// Nothing in common: no grant.
	if got := NarrowWorkspace(ws(parent), ws(&config.AgentWorkspaceApp{Tools: map[string][]string{"Memory": {"get"}}})).App; got != nil {
		t.Errorf("no tool in common: %+v, want nil", got)
	}
	// The default rate is the bound when a side leaves it unset.
	got = NarrowWorkspace(ws(&config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}}), ws(&config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, RatePerS: 90})).App
	if got == nil || got.RatePerS != config.DefaultAppRatePerS {
		t.Errorf("rate with one side unset = %+v, want %d", got, config.DefaultAppRatePerS)
	}
	// A child left no workspace keeps no app grant: its program has none to
	// run in.
	if got := NarrowWorkspace(ws(parent), WorkspacePolicyValue{Read: true, App: own}); got.App != nil {
		t.Errorf("a child with no workspace kept an app grant: %+v", got.App)
	}
}

// RFC IO Q8: a child's programs are called on a shared surface only when
// both it and its parent allow it, so a sub-agent cannot widen workspace.app.shared.
func TestNarrowWorkspace_AppSharedOnlyWhenBothAllowIt(t *testing.T) {
	ws := func(shared bool) WorkspacePolicyValue {
		return WorkspacePolicyValue{Exec: true, Open: true, App: &config.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Shared: shared}}
	}
	for _, tc := range []struct{ parent, own, want bool }{
		{false, true, false}, {true, false, false}, {false, false, false}, {true, true, true},
	} {
		if got := NarrowWorkspace(ws(tc.parent), ws(tc.own)).App; got == nil || got.Shared != tc.want {
			t.Errorf("parent %v, own %v: app = %+v, want workspace.app.shared %v", tc.parent, tc.own, got, tc.want)
		}
	}
}
