package config

import (
	"github.com/denn-gubsky/loomcycle/internal/agents"

	"encoding/json"
	"reflect"
	"strings"
	"testing"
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
		{"everything", "    workspace:\n      ops: [read, write, exec]\n      open: true\n      share: true\n      templates: true\n      link: true\n      egress: [pypi, pypi-files]\n      engine: container\n",
			&AgentWorkspace{Ops: []string{"read", "write", "exec"}, Open: true, Share: true, Templates: true, Link: true, Egress: []string{"pypi", "pypi-files"}, Engine: "container"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadYAMLString(t, workspaceYAMLHead+tc.field)
			if err != nil {
				t.Fatal(err)
			}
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
	for _, tc := range []struct {
		name, field string
		want        []string
	}{
		{"unknown op", "    workspace: {ops: [read, run]}\n", []string{`"coder"`, "workspace.ops[1]", `"run"`}},
		{"duplicate op", "    workspace: {ops: [exec, exec]}\n", []string{`"coder"`, "workspace.ops[1]", "twice"}},
		{"unknown engine", "    workspace: {ops: [read], engine: vm}\n", []string{`"coder"`, "workspace.engine", `"vm"`}},
		{"unknown key", "    workspace: {ops: [read], listen: true}\n", []string{"workspace", `unknown key "listen"`}},
		{"connect not a flag", "    workspace: {ops: [read], connect: [8080]}\n", []string{"cannot unmarshal", "bool"}},
		{"expose not a flag", "    workspace: {ops: [read], expose: [8080]}\n", []string{"cannot unmarshal", "bool"}},
		{"egress not a route name", "    workspace: {ops: [read], egress: [pypi, PyPI]}\n", []string{`"coder"`, "workspace.egress[1]", `"PyPI" is not a route name`}},
		{"egress repeated", "    workspace: {ops: [read], egress: [npm, npm]}\n", []string{`"coder"`, "workspace.egress[1]", "twice"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadYAMLString(t, workspaceYAMLHead+tc.field)
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("error does not mention %q: %v", w, err)
				}
			}
		})
	}
}

func TestValidateAgentWorkspace_RefusesUnknownAndRepeatedValues(t *testing.T) {
	for _, tc := range []struct {
		in *AgentWorkspace
		ok bool
	}{
		{nil, true},
		{&AgentWorkspace{}, true},
		{&AgentWorkspace{Ops: []string{"read", "write", "exec"}, Open: true, Engine: "host"}, true},
		{&AgentWorkspace{Engine: "container"}, true},
		{&AgentWorkspace{Ops: []string{"Read"}}, false},
		{&AgentWorkspace{Ops: []string{""}}, false},
		{&AgentWorkspace{Ops: []string{"write", "read", "write"}}, false},
		{&AgentWorkspace{Engine: "Container"}, false},
		{&AgentWorkspace{Ops: []string{"read"}, Egress: []string{"pypi", "crm-2"}}, true},
		{&AgentWorkspace{Egress: []string{""}}, false},
		{&AgentWorkspace{Egress: []string{"py_pi"}}, false},
		{&AgentWorkspace{Egress: []string{"a", "a"}}, false},
	} {
		if err := ValidateAgentWorkspace(tc.in); (err == nil) != tc.ok {
			t.Errorf("ValidateAgentWorkspace(%+v) = %v, want ok=%v", tc.in, err, tc.ok)
		}
	}
}

// The JSON shape (the AgentDef overlay, register_agent) is as strict as the
// yaml one: a key a later phase adds is refused, not dropped.
func TestAgentWorkspace_JSONRefusesUnknownKeys(t *testing.T) {
	var w AgentWorkspace
	if err := json.Unmarshal([]byte(`{"ops":["read"],"open":true,"share":true,"connect":true,"durable":true,"templates":true,"egress":["npm"],"engine":"host"}`), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(w, AgentWorkspace{Ops: []string{"read"}, Open: true, Share: true, Connect: true, Durable: true, Templates: true, Egress: []string{"npm"}, Engine: "host"}) {
		t.Errorf("decoded %+v", w)
	}
	for _, in := range []string{`{"ops":["read"],"listen":true}`, `{"template":true}`} {
		var w AgentWorkspace
		if err := json.Unmarshal([]byte(in), &w); err == nil || !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: err = %v, want an unknown field refusal", in, err)
		}
	}
}

// The grant on an agent without the Workspace tool allows nothing: advised
// at boot, never refused. A block granting nothing is no grant.
func TestWorkspaceWarnings_AdviseAGrantWithoutTheTool(t *testing.T) {
	for _, tc := range []struct {
		name string
		def  AgentDef
		want string // "" = no advisory
	}{
		{"absent", AgentDef{Tools: []string{"Read"}}, ""},
		{"grants nothing", AgentDef{Tools: []string{"Read"}, Workspace: &AgentWorkspace{Engine: "host"}}, ""},
		{"with the tool", AgentDef{Tools: []string{"Workspace"}, Workspace: &AgentWorkspace{Ops: []string{"read"}}}, ""},
		{"no tool", AgentDef{Tools: []string{"Read"}, Workspace: &AgentWorkspace{Open: true}}, "Workspace is not in tools"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.Join(workspaceWarnings("a", tc.def, WorkspaceModeRemote), "\n")
			if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("advisory = %q, want %q", got, tc.want)
			}
		})
	}
}

// The Workspace tool held with a grant of nothing is reported inert.
func TestInertToolGrants_WorkspaceWithoutAGrantIsInert(t *testing.T) {
	inert := func(a AgentDef) bool {
		for _, g := range InertToolGrants(a) {
			if g.Tool == "Workspace" {
				return true
			}
		}
		return false
	}
	if !inert(AgentDef{Tools: []string{"Workspace"}}) {
		t.Error("Workspace with no grant was not reported inert")
	}
	if !inert(AgentDef{Tools: []string{"Workspace"}, Workspace: &AgentWorkspace{Engine: "container"}}) {
		t.Error("Workspace with a grant of nothing was not reported inert")
	}
	if inert(AgentDef{Tools: []string{"Workspace"}, Workspace: &AgentWorkspace{Ops: []string{"exec"}}}) {
		t.Error("Workspace with ops was reported inert")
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
		App: &agents.AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}, RatePerS: 5, ModelBudget: &agents.AppModelBudget{Tokens: 9, USD: 1}, AppShared: true}}
	got := workspaceFromDiscovered(in)
	want := &AgentWorkspace{Ops: []string{"read", "write"}, Open: true, Share: true, Expose: true, Connect: true, Durable: true, Templates: true, Roots: true, Link: true, Surface: true, SurfaceShare: true, SurfacePersist: true, SurfaceJoin: true, Egress: []string{"pypi"}, Engine: "container", Toolchains: []string{"cpp"}, FeedTools: []string{"mcp__flights__status"},
		App: &AgentWorkspaceApp{Tools: map[string][]string{"Path": {"ls"}}, Scopes: []string{"user"}, RatePerS: 5, ModelBudget: &AppModelBudget{Tokens: 9, USD: 1}, AppShared: true}}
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

// A route name no operator route has, while tenants may write none, can
// reach nothing: advised at load, never refused. With tenant routes on, a
// tenant may write it, so nothing is said.
func TestWorkspaceEgressWarnings_AdviseANameNoRouteCanHave(t *testing.T) {
	head := "workspace:\n  egress:\n    routes:\n      pypi: {url: \"https://pypi.org/\"}\n"
	agent := "agents:\n  data:\n    model: claude-sonnet-4-6\n    tools: [Workspace]\n    workspace: {ops: [read], open: true, egress: [pypi, crm]}\n"
	for _, tc := range []struct {
		name, block string
		want        bool
	}{
		{"tenant routes off", head, true},
		{"tenant routes on", head + "    tenant_routes: true\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConversion(t, tc.block+agent)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "workspace.egress names") {
					got = append(got, w)
				}
			}
			if tc.want && (len(got) != 1 || !strings.Contains(got[0], `"crm"`) || !strings.Contains(got[0], `agent "data"`)) {
				t.Errorf("advisories = %q, want one naming crm on agent data", got)
			}
			if !tc.want && len(got) != 0 {
				t.Errorf("advisories = %q, want none", got)
			}
		})
	}
}

// RFC HL §6: an agent granted workspace.link while the operator's
// workspace.link is off declares nothing, so load advises on it; with the
// link on, or without the grant, nothing is said.
func TestWorkspaceLinkWarnings_AdviseAGrantWhileTheLinkIsOff(t *testing.T) {
	agent := func(link bool) string {
		l := ""
		if link {
			l = ", link: true"
		}
		return "agents:\n  app:\n    model: claude-sonnet-4-6\n    tools: [Workspace]\n    workspace: {ops: [read, exec], open: true" + l + "}\n"
	}
	for _, tc := range []struct {
		name, block string
		want        bool
	}{
		{"granted, link off", agent(true), true},
		{"granted, link on", "workspace:\n  link:\n    enabled: true\n" + agent(true), false},
		{"not granted, link off", agent(false), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConversion(t, tc.block)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "workspace.link") {
					got = append(got, w)
				}
			}
			if tc.want && (len(got) != 1 || !strings.Contains(got[0], `agent "app"`) || !strings.Contains(got[0], "workspace.link.enabled is off")) {
				t.Errorf("advisories = %q, want one naming agent app and workspace.link.enabled", got)
			}
			if !tc.want && len(got) != 0 {
				t.Errorf("advisories = %q, want none", got)
			}
		})
	}
}

// RFC HM §8: an agent granted workspace.surface while the operator's
// workspace.surface is off, or without what opening a surface also takes
// (open, link, expose, exec), can open none, so load advises on it; with
// all of it, or without the grant, nothing is said.
func TestWorkspaceSurfaceWarnings_AdviseAGrantThatCanOpenNoSurface(t *testing.T) {
	agent := func(grant string) string {
		return "agents:\n  app:\n    model: claude-sonnet-4-6\n    tools: [Workspace]\n    workspace: {" + grant + "}\n"
	}
	full := "ops: [read], open: true, link: true, expose: true, surface: true"
	on := "workspace:\n  surface:\n    enabled: true\n"
	for _, tc := range []struct {
		name, block string
		want        []string
	}{
		{"complete grant, surface off", agent(full), []string{"workspace.surface.enabled is off"}},
		{"complete grant, surface on", on + agent(full), nil},
		{"surface alone, surface on", on + agent("surface: true"), []string{"without open, link, expose,"}},
		{"no expose, surface on", on + agent("ops: [read], open: true, link: true, surface: true"), []string{"without expose,"}},
		{"surface alone, surface off", agent("surface: true"), []string{"workspace.surface.enabled is off", "without open, link, expose,"}},
		{"not granted", agent("ops: [read], open: true"), nil},
		// RFC IH: surface_share needs surface, and sharing on.
		{"share without surface", on + agent("ops: [read], open: true, surface_share: true"), []string{"surface_share is granted without workspace.surface"}},
		{"share, sharing off", on + agent(full+", surface_share: true"), []string{"workspace.surface.sharing.enabled is off"}},
		{"share, sharing on", "workspace:\n  surface:\n    enabled: true\n    sharing: {enabled: true}\n" + agent(full+", surface_share: true"), nil},
		// RFC IH §6.13: surface_persist needs surface and durable, and
		// persist on.
		{"persist without durable", on + agent(full+", surface_persist: true"), []string{"surface_persist is granted without workspace.surface and workspace.durable"}},
		{"persist, persist off", on + agent(full+", durable: true, surface_persist: true"), []string{"workspace.surface.persist.enabled is off"}},
		{"persist, persist on", "workspace:\n  surface:\n    enabled: true\n    persist: {enabled: true}\n" + agent(full+", durable: true, surface_persist: true"), nil},
		// RFC IH P3: surface_join needs sharing on and the Surface tool, and
		// no workspace of its own.
		{"join, sharing off, no Surface tool", agent("surface_join: true"), []string{"surface_join is granted but workspace.surface.sharing.enabled is off", "surface_join is granted but Surface is not in tools"}},
		{"join, sharing on", "workspace:\n  surface:\n    enabled: true\n    sharing: {enabled: true}\n" + "agents:\n  app:\n    model: claude-sonnet-4-6\n    tools: [Surface]\n    workspace: {surface_join: true}\n", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := loadConversion(t, tc.block)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, w := range cfg.Warnings {
				if strings.Contains(w, "workspace.surface") {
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
