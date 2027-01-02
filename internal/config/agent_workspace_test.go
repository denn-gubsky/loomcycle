package config

import (
	"encoding/json"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/agents"
)

const workspaceYAMLHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  coder:
    model: claude-sonnet-4-6
    tools: [Read]
`

// RFC GW: workspace reaches the agent as declared; absent is nil.
func TestLoad_WorkspaceReachesTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        *AgentWorkspace
	}{
		{"absent", "", nil},
		{"read only", "    workspace: {ops: [read]}\n", &AgentWorkspace{Ops: []string{"read"}}},
		{"everything", "    workspace:\n      ops: [read, write, exec]\n      open: true\n      share: true\n      templates: true\n      link: true\n      egress: [pypi, pypi-files]\n      engine: container\n      toolchains: [cpp, cmake]\n      feed_tools: [mcp__flights__status]\n",
			&AgentWorkspace{Ops: []string{"read", "write", "exec"}, Open: true, Share: true, Templates: true, Link: true, Egress: []string{"pypi", "pypi-files"}, Engine: "container", Toolchains: []string{"cpp", "cmake"}, FeedTools: []string{"mcp__flights__status"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mustLoadYAML(t, workspaceYAMLHead+tc.field)
			if got := cfg.Agents["coder"].Workspace; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("Workspace = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// An unknown or repeated operation, an unknown engine, an egress entry that
// is no route name or is repeated, a non-flag expose, and any key a later
// phase adds (connect, templates) are refused at load, naming the agent and what is wrong.
func TestLoad_RefusesAnInvalidWorkspace(t *testing.T) {
	refuseEach(t, workspaceYAMLHead, []refusal{
		{"unknown op", "    workspace: {ops: [read, run]}\n", says{`"coder"`, "workspace.ops[1]", `"run"`}},
		{"duplicate op", "    workspace: {ops: [exec, exec]}\n", says{`"coder"`, "workspace.ops[1]", "twice"}},
		{"unknown engine", "    workspace: {ops: [read], engine: vm}\n", says{`"coder"`, "workspace.engine", `"vm"`}},
		{"unknown key", "    workspace: {ops: [read], listen: true}\n", says{"workspace", `unknown key "listen"`}},
		{"connect not a flag", "    workspace: {ops: [read], connect: [8080]}\n", says{"cannot unmarshal", "bool"}},
		{"expose not a flag", "    workspace: {ops: [read], expose: [8080]}\n", says{"cannot unmarshal", "bool"}},
		{"egress not a route name", "    workspace: {ops: [read], egress: [pypi, PyPI]}\n", says{`"coder"`, "workspace.egress[1]", `"PyPI" is not a route name`}},
		{"egress repeated", "    workspace: {ops: [read], egress: [npm, npm]}\n", says{`"coder"`, "workspace.egress[1]", "twice"}},
	})
}

// Every list of the block names known, exactly written values, none twice and
// within its bound. A feed tool (RFC HR §3.5, D16) is one MCP tool, never a
// wildcard.
func TestValidateAgentWorkspace_RefusesUnknownRepeatedAndTooManyValues(t *testing.T) {
	numbered := func(format string, n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(format, i)
		}
		return out
	}
	feed := func(names ...string) *AgentWorkspace { return &AgentWorkspace{Open: true, FeedTools: names} }
	for _, tc := range []struct {
		in   *AgentWorkspace
		want string // "" = accepted
	}{
		{nil, ""},
		{&AgentWorkspace{}, ""},
		{&AgentWorkspace{Ops: []string{"read", "write", "exec"}, Open: true, Engine: "host"}, ""},
		{&AgentWorkspace{Engine: "container"}, ""},
		{&AgentWorkspace{Ops: []string{"Read"}}, `workspace.ops[0]: unknown operation "Read"`},
		{&AgentWorkspace{Ops: []string{""}}, `workspace.ops[0]: unknown operation ""`},
		{&AgentWorkspace{Ops: []string{"write", "read", "write"}}, `workspace.ops[2]: "write" is listed twice`},
		{&AgentWorkspace{Engine: "Container"}, `workspace.engine: "Container" is not one of`},

		{&AgentWorkspace{Ops: []string{"read"}, Egress: []string{"pypi", "crm-2"}}, ""},
		{&AgentWorkspace{Egress: []string{""}}, `workspace.egress[0]: "" is not a route name`},
		{&AgentWorkspace{Egress: []string{"py_pi"}}, `workspace.egress[0]: "py_pi" is not a route name`},
		{&AgentWorkspace{Egress: []string{"a", "a"}}, `workspace.egress[1]: "a" is listed twice`},

		{&AgentWorkspace{Toolchains: []string{"cpp", "c++", "go1.26"}}, ""},
		{&AgentWorkspace{Toolchains: numbered("t%d", 32)}, ""},
		{&AgentWorkspace{Toolchains: []string{"cpp", "Bad Name"}}, `workspace.toolchains[1]: "Bad Name"`},
		{&AgentWorkspace{Toolchains: []string{"go", "go"}}, `workspace.toolchains[1]: "go" is listed twice`},
		{&AgentWorkspace{Toolchains: numbered("t%d", 33)}, "workspace.toolchains: at most 32"},

		{feed("mcp__flights__status", "mcp__my_srv__get_rows"), ""},
		{feed(numbered("mcp__s__t%d", MaxFeedTools)...), ""},
		{feed("mcp__flights__*"), `workspace.feed_tools[0]: "mcp__flights__*" is not one MCP tool`},
		{feed("mcp__*"), "workspace.feed_tools[0]"},
		{feed("Read"), `workspace.feed_tools[0]: "Read"`},
		{feed("mcp__flights"), "workspace.feed_tools[0]"},
		{feed("mcp____status"), "workspace.feed_tools[0]"},
		{feed("mcp__flights__"), "workspace.feed_tools[0]"},
		{feed("mcp__flights__a b"), "workspace.feed_tools[0]"},
		{feed("mcp__a__b", "mcp__a__b"), `workspace.feed_tools[1]: "mcp__a__b" is listed twice`},
		{feed(numbered("mcp__s__t%d", MaxFeedTools+1)...), fmt.Sprintf("workspace.feed_tools: at most %d", MaxFeedTools)},
	} {
		checkRefusal(t, ValidateAgentWorkspace(tc.in), tc.want)
	}
}

// Clone never aliases a list, so narrowing a copy cannot reach the definition
// it came from.
func TestAgentWorkspace_CloneCopiesTheNameLists(t *testing.T) {
	w := &AgentWorkspace{Open: true, FeedTools: []string{"mcp__a__b"}, Toolchains: []string{"cpp"}}
	c := w.Clone()
	c.FeedTools[0], c.Toolchains[0] = "mcp__x__y", "go"
	if w.FeedTools[0] != "mcp__a__b" || w.Toolchains[0] != "cpp" {
		t.Errorf("Clone aliased a list: %+v", w)
	}
}

// The JSON shape (the AgentDef overlay, register_agent) is as strict as the
// yaml one: a key a later phase adds is refused, not dropped.
func TestAgentWorkspace_JSONRefusesUnknownKeys(t *testing.T) {
	var w AgentWorkspace
	if err := json.Unmarshal([]byte(`{"ops":["read"],"open":true,"share":true,"connect":true,"durable":true,"templates":true,"egress":["npm"],"engine":"host","toolchains":["go"],"feed_tools":["mcp__a__b"]}`), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(w, AgentWorkspace{Ops: []string{"read"}, Open: true, Share: true, Connect: true, Durable: true, Templates: true, Egress: []string{"npm"}, Engine: "host", Toolchains: []string{"go"}, FeedTools: []string{"mcp__a__b"}}) {
		t.Errorf("decoded %+v", w)
	}
	for _, in := range []string{`{"ops":["read"],"listen":true}`, `{"template":true}`} {
		var w AgentWorkspace
		if err := json.Unmarshal([]byte(in), &w); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: err = %v, want an unknown field refusal", in, err)
		}
	}
}

// A grant that allows nothing, on an agent without the Workspace tool or on a
// runtime that serves no workspaces, is advised at boot, never refused. A
// block granting nothing is no grant.
func TestWorkspaceWarnings_AdviseAGrantThatAllowsNothing(t *testing.T) {
	grant := &AgentWorkspace{Ops: []string{"exec"}, Open: true}
	for _, tc := range []struct {
		name string
		def  AgentDef
		mode string
		want string // "" = no advisory
	}{
		{"absent", AgentDef{Tools: []string{"Read"}}, WorkspaceModeRemote, ""},
		{"grants nothing", AgentDef{Tools: []string{"Read"}, Workspace: &AgentWorkspace{Engine: "host"}}, WorkspaceModeRemote, ""},
		{"with the tool", AgentDef{Tools: []string{"Workspace"}, Workspace: grant}, WorkspaceModeRemote, ""},
		{"no tool", AgentDef{Tools: []string{"Read"}, Workspace: &AgentWorkspace{Open: true}}, WorkspaceModeRemote, "Workspace is not in tools"},
		{"with the tool, mode off", AgentDef{Tools: []string{"Workspace"}, Workspace: grant}, WorkspaceModeOff, "workspace.mode is off"},
	} {
		got := strings.Join(workspaceWarnings("a", tc.def, tc.mode), "\n")
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: advisory = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The Workspace tool held with a grant of nothing is reported inert.
func TestInertToolGrants_WorkspaceWithoutAGrantIsInert(t *testing.T) {
	for _, c := range []struct {
		grant *AgentWorkspace
		want  bool
	}{
		{nil, true},
		{&AgentWorkspace{Engine: "container"}, true}, // a grant of nothing
		{&AgentWorkspace{Ops: []string{"exec"}}, false},
	} {
		inert := false
		for _, g := range InertToolGrants(AgentDef{Tools: []string{"Workspace"}, Workspace: c.grant}) {
			inert = inert || g.Tool == "Workspace"
		}
		if inert != c.want {
			t.Errorf("grant %+v: inert = %v, want %v", c.grant, inert, c.want)
		}
	}
}

// A yaml entry that only grants workspace is an overlay on an existing agent,
// and a yaml overlay without the field keeps the discovered agent's.
func TestMergeAgentDef_WorkspaceOverlayReplacesOrKeeps(t *testing.T) {
	if !looksLikeAnOverrideOnly(AgentDef{Workspace: &AgentWorkspace{Ops: []string{"read"}}}) {
		t.Error("a workspace-only declaration was not recognised as an override")
	}
	base := AgentDef{Workspace: &AgentWorkspace{Ops: []string{"read", "exec"}, Open: true}}
	got := mergeAgentDef(base, AgentDef{Workspace: &AgentWorkspace{Ops: []string{"read"}}}).Workspace
	if !reflect.DeepEqual(got, &AgentWorkspace{Ops: []string{"read"}}) {
		t.Errorf("an overlay of {ops:[read]} gave %+v", got)
	}
	if got := mergeAgentDef(base, AgentDef{}).Workspace; !reflect.DeepEqual(got, base.Workspace) {
		t.Errorf("an overlay without the field gave %+v, want the base's", got)
	}
}

// A Markdown agent's workspace reaches config through a field-by-field copy
// (workspaceFromDiscovered): every key the mirror holds must arrive, or a
// key added to both (as share was, RFC GW P8) is silently dropped.
func TestWorkspaceFromDiscovered_CarriesEveryKey(t *testing.T) {
	mirror := reflect.TypeOf(agents.AgentWorkspace{})
	own := reflect.TypeOf(AgentWorkspace{})
	if mirror.NumField() != own.NumField() {
		t.Fatalf("agents.AgentWorkspace has %d fields, config.AgentWorkspace %d: add the new key to both and to workspaceFromDiscovered", mirror.NumField(), own.NumField())
	}
	in := &agents.AgentWorkspace{Ops: []string{"read", "write"}, Open: true, Share: true, Expose: true, Connect: true, Durable: true, Templates: true, Roots: true, Link: true, Surface: true, SurfaceShare: true, SurfacePersist: true, SurfaceJoin: true, Egress: []string{"pypi"}, Engine: "container", Toolchains: []string{"cpp"}, FeedTools: []string{"mcp__flights__status"},
		App: &agents.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}, RatePerS: 5, ModelBudget: &agents.AppModelBudget{Tokens: 9, USD: 1}, Shared: true}}
	got := workspaceFromDiscovered(in)
	want := &AgentWorkspace{Ops: []string{"read", "write"}, Open: true, Share: true, Expose: true, Connect: true, Durable: true, Templates: true, Roots: true, Link: true, Surface: true, SurfaceShare: true, SurfacePersist: true, SurfaceJoin: true, Egress: []string{"pypi"}, Engine: "container", Toolchains: []string{"cpp"}, FeedTools: []string{"mcp__flights__status"},
		App: &AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}, RatePerS: 5, ModelBudget: &AppModelBudget{Tokens: 9, USD: 1}, Shared: true}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("workspaceFromDiscovered = %+v, want %+v", got, want)
	}
	// Every field of the full value is set, so a field the copy skips shows.
	v := reflect.ValueOf(*want)
	for i := 0; i < v.NumField(); i++ {
		if v.Field(i).IsZero() {
			t.Fatalf("test value leaves %s unset; set it so the copy is checked", own.Field(i).Name)
		}
	}
	// The app block is copied field by field too (appFromDiscovered).
	if m, o := reflect.TypeOf(agents.AgentWorkspaceApp{}), reflect.TypeOf(AgentWorkspaceApp{}); m.NumField() != o.NumField() {
		t.Fatalf("agents.AgentWorkspaceApp has %d fields, config.AgentWorkspaceApp %d: add the new key to both and to appFromDiscovered", m.NumField(), o.NumField())
	}
	a := reflect.ValueOf(*want.App)
	for i := 0; i < a.NumField(); i++ {
		if a.Field(i).IsZero() {
			t.Fatalf("test value leaves App.%s unset; set it so the copy is checked", a.Type().Field(i).Name)
		}
	}
}

// A grant the operator's own switches leave without effect is advised on at
// load, one warning per reason, each naming the agent; a grant that works, or
// none, is not.
func TestWorkspaceGrantWarnings_AdviseAGrantTheOperatorsBlockLeavesIdle(t *testing.T) {
	agent := func(grant string) string {
		return "agents:\n  app:\n    model: claude-sonnet-4-6\n    tools: [Workspace]\n    workspace: {" + grant + "}\n"
	}
	const (
		routes = "workspace:\n  egress:\n    routes:\n      pypi: {url: \"https://pypi.org/\"}\n"
		full   = "ops: [read], open: true, link: true, expose: true, surface: true"
		// Each below turns one more part of the surface on.
		link    = "  link: {enabled: true}\n"
		on      = "workspace:\n" + link + "  surface:\n    enabled: true\n"
		sharing = on + "    sharing: {enabled: true}\n"
		persist = on + "    persist: {enabled: true}\n"
	)
	for _, tc := range []struct {
		name, block string
		want        []string
	}{
		// A route name no operator route has, while tenants may write none, can
		// reach nothing. With tenant routes on a tenant may write it.
		{"an egress name no route has", routes + agent("ops: [read], open: true, egress: [pypi, crm]"), []string{`workspace.egress names "crm"`}},
		{"an egress name a tenant may write", routes + "    tenant_routes: true\n" + agent("ops: [read], open: true, egress: [pypi, crm]"), nil},
		// RFC HL §6: with the operator's link off the grant declares nothing.
		{"link granted, link off", agent("ops: [read, exec], open: true, link: true"), []string{"workspace.link.enabled is off"}},
		{"link granted, link on", "workspace:\n" + link + agent("ops: [read, exec], open: true, link: true"), nil},
		// RFC HM §8: opening a surface also takes open, link, expose and exec.
		{"complete surface grant, surface off", "workspace:\n" + link + agent(full), []string{"workspace.surface.enabled is off"}},
		{"complete surface grant, surface on", on + agent(full), nil},
		{"surface alone, surface on", on + agent("surface: true"), []string{"without open, link, expose,"}},
		{"no expose, surface on", on + agent("ops: [read], open: true, link: true, surface: true"), []string{"without expose,"}},
		{"surface alone, surface off", agent("surface: true"), []string{"workspace.surface.enabled is off", "without open, link, expose,"}},
		{"nothing of these granted", agent("ops: [read], open: true"), nil},
		// RFC IH: surface_share needs surface, and sharing on.
		{"share without surface", on + agent("ops: [read], open: true, surface_share: true"), []string{"surface_share is granted without workspace.surface"}},
		{"share, sharing off", on + agent(full+", surface_share: true"), []string{"workspace.surface.sharing.enabled is off"}},
		{"share, sharing on", sharing + agent(full+", surface_share: true"), nil},
		// RFC IH §6.13: surface_persist needs surface and durable, and persist on.
		{"persist without durable", on + agent(full+", surface_persist: true"), []string{"surface_persist is granted without workspace.surface and workspace.durable"}},
		{"persist, persist off", on + agent(full+", durable: true, surface_persist: true"), []string{"workspace.surface.persist.enabled is off"}},
		{"persist, persist on", persist + agent(full+", durable: true, surface_persist: true"), nil},
		// RFC IH P3: surface_join needs sharing on and the Surface tool, and no
		// workspace of its own.
		{"join, sharing off, no Surface tool", agent("surface_join: true"), []string{"surface_join is granted but workspace.surface.sharing.enabled is off", "surface_join is granted but Surface is not in tools"}},
		{"join, sharing on", sharing + "agents:\n  app:\n    model: claude-sonnet-4-6\n    tools: [Surface]\n    workspace: {surface_join: true}\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			for _, w := range mustLoadOn(t, transcriptionBase, tc.block).Warnings {
				if strings.Contains(w, "workspace.egress names") || strings.Contains(w, "workspace.link") || strings.Contains(w, "workspace.surface") {
					got = append(got, w)
				}
			}
			if len(got) != len(tc.want) {
				t.Fatalf("advisories = %q, want %d", got, len(tc.want))
			}
			for i, w := range tc.want {
				if !strings.Contains(got[i], w) || !strings.Contains(got[i], `agent "app"`) {
					t.Errorf("advisory %d = %q, want it to name agent app and say %q", i, got[i], w)
				}
			}
		})
	}
}

// The agents whose grant allows nothing are named, sorted: one without the
// tool whatever the mode, every granted one while the mode is off.
func TestInertWorkspaceGrants_NamesTheAgentsWhoseGrantAllowsNothing(t *testing.T) {
	grant := &AgentWorkspace{Ops: []string{"exec"}, Open: true}
	cfg := &Config{Agents: map[string]AgentDef{
		"zed":     {Tools: []string{"Read"}, Workspace: grant},
		"builder": {Tools: []string{"Workspace"}, Workspace: grant},
		"plain":   {Tools: []string{"Workspace"}},
	}}
	if got := strings.Join(cfg.InertWorkspaceGrants(), ","); got != "builder,zed" {
		t.Errorf("mode off: inert = %q, want builder,zed", got)
	}
	cfg.Workspace.Mode = WorkspaceModeLocal
	if got := strings.Join(cfg.InertWorkspaceGrants(), ","); got != "zed" {
		t.Errorf("mode local: inert = %q, want zed", got)
	}
}

// RFC GW P14 (owner ruling Q4 a): a bundle's agents gain the Workspace tool
// and a grant while keeping their old shell tool, so an install that has not
// turned workspaces on is not told, once per bundle agent, that the grant
// reaches nothing. What an operator changes in such a grant is the
// operator's, and is still advised on.
func TestWorkspaceWarnings_ABundlesOwnGrantIsNotCalledInertWhileWorkspacesAreOff(t *testing.T) {
	bundle := Layer{Name: "team-examples", Embedded: true, Data: []byte(`agents:
  sdlc/coder:
    tools: [Read, Bashbox, Workspace]
    workspace: {ops: [read, write, exec], open: true}
`)}
	const off = "workspace.mode is off"
	cfg, err := LoadLayers(bundle, Layer{Name: "t.yaml", Data: []byte(plainYAML)})
	if err != nil {
		t.Fatalf("LoadLayers: %v", err)
	}
	if got := warningsSaying(cfg, off); len(got) != 0 {
		t.Errorf("a bundle's own grant was called inert: %q", got)
	}
	if got := cfg.InertWorkspaceGrants(); len(got) != 0 {
		t.Errorf("InertWorkspaceGrants = %v, want none for a bundle's own grant", got)
	}

	overlay := Layer{Name: "t.yaml", Data: []byte(plainYAML + `agents:
  sdlc/coder:
    workspace: {egress: [pypi]}
`)}
	cfg, err = LoadLayers(bundle, overlay)
	if err != nil {
		t.Fatalf("LoadLayers: %v", err)
	}
	if got := warningsSaying(cfg, off); len(got) != 1 || !strings.Contains(got[0], `"sdlc/coder"`) {
		t.Errorf("an operator's change to the grant: inert advisories = %q, want one naming sdlc/coder", got)
	}
	if got := cfg.InertWorkspaceGrants(); !reflect.DeepEqual(got, []string{"sdlc/coder"}) {
		t.Errorf("InertWorkspaceGrants = %v, want sdlc/coder", got)
	}
}
