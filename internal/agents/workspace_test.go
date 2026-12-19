package agents

import (
	"reflect"
	"strings"
	"testing"
)

// RFC GW: a Markdown agent's frontmatter carries workspace to the agent.
func TestParseAgent_WorkspaceReachesTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name, lines string
		want        *AgentWorkspace
	}{
		{"absent", "", nil},
		{"full", "workspace:\n  ops: [read, exec]\n  open: true\n  share: true\n  connect: true\n  durable: true\n  templates: true\n  link: true\n  egress: [pypi, npm]\n  engine: host\n  toolchains: [cpp, cmake]\n",
			&AgentWorkspace{Ops: []string{"read", "exec"}, Open: true, Share: true, Connect: true, Durable: true, Templates: true, Link: true, Egress: []string{"pypi", "npm"}, Engine: "host", Toolchains: []string{"cpp", "cmake"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := parseAgent([]byte("---\nname: coder\ndescription: d\n" + tc.lines + "---\nbody\n"))
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(a.Workspace, tc.want) {
				t.Errorf("Workspace = %+v, want %+v", a.Workspace, tc.want)
			}
		})
	}
}

// An unknown key is refused in the frontmatter too, rather than dropped on
// the way to config.
func TestParseAgent_WorkspaceRefusesAnUnknownKey(t *testing.T) {
	_, err := parseAgent([]byte("---\nname: coder\ndescription: d\nworkspace:\n  ops: [read]\n  listen: true\n---\nbody\n"))
	if err == nil || !strings.Contains(err.Error(), `unknown key "listen"`) {
		t.Fatalf("err = %v, want an unknown key refusal", err)
	}
}

// workspace is authority, not authored behaviour: two agents differing only
// in it hash identically on the yaml path and the overlay path.
func TestSign_WorkspaceExcludedFromHash(t *testing.T) {
	bare := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p"})
	with := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p", Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true, Toolchains: []string{"cpp"}}})
	if Sign(bare) != Sign(with) {
		t.Error("workspace leaked into the yaml-path hash")
	}
	a, err := FromOverlay([]byte(`{"system_prompt":"p"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := FromOverlay([]byte(`{"system_prompt":"p","workspace":{"ops":["exec"],"open":true,"toolchains":["cpp"]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if Sign(a) != Sign(b) {
		t.Error("workspace leaked into the overlay-path hash")
	}
}

// RFC HL §6: workspace.link is authority too. An agent without it keeps the
// content_sha256 it had before the key existed, and adding it does not move
// the hash either, on both paths.
func TestSign_WorkspaceLinkLeavesTheHashAlone(t *testing.T) {
	plain := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p", Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true}})
	linked := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p", Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true, Link: true}})
	bare := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p"})
	if Sign(plain) != Sign(bare) || Sign(linked) != Sign(bare) {
		t.Error("workspace.link moved the yaml-path hash")
	}
	base, err := FromOverlay([]byte(`{"system_prompt":"p"}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, overlay := range []string{
		`{"system_prompt":"p","workspace":{"ops":["exec"],"open":true}}`,
		`{"system_prompt":"p","workspace":{"ops":["exec"],"open":true,"link":true}}`,
		`{"system_prompt":"p","workspace":{"ops":["exec"],"open":true,"link":false}}`,
	} {
		d, err := FromOverlay([]byte(overlay))
		if err != nil {
			t.Fatal(err)
		}
		if Sign(d) != Sign(base) {
			t.Errorf("%s: hash %s, want the bare overlay's %s", overlay, Sign(d), Sign(base))
		}
	}
}

// RFC IO §5: a Markdown agent's workspace.app reaches config, strictly.
func TestParseAgent_WorkspaceAppReachesTheAgent(t *testing.T) {
	a, err := parseAgent([]byte("---\nname: coder\ndescription: d\nworkspace:\n  open: true\n  app:\n    tools: {Document: [search]}\n    scopes: [user]\n    rate_per_s: 5\n    model_budget: {tokens: 10, usd: 1}\n    app_shared: true\n---\nbody\n"))
	if err != nil {
		t.Fatal(err)
	}
	want := &AgentWorkspaceApp{Tools: map[string][]string{"Document": {"search"}}, Scopes: []string{"user"}, RatePerS: 5, ModelBudget: &AppModelBudget{Tokens: 10, USD: 1}, AppShared: true}
	if !reflect.DeepEqual(a.Workspace.App, want) {
		t.Errorf("App = %+v, want %+v", a.Workspace.App, want)
	}
	for _, bad := range []string{"    everything: true\n", "    model_budget: {tokens: 1, eur: 1}\n"} {
		_, err := parseAgent([]byte("---\nname: coder\ndescription: d\nworkspace:\n  open: true\n  app:\n    tools: {Path: [ls]}\n" + bad + "---\nbody\n"))
		if err == nil || !strings.Contains(err.Error(), "unknown key") {
			t.Errorf("%q: err = %v, want an unknown key refusal", bad, err)
		}
	}
}

// workspace.app is authority, not content: adding it moves neither hash.
func TestAgentDefHash_WorkspaceAppDoesNotChangeTheHash(t *testing.T) {
	plain := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p", Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true}})
	withApp := FromYAMLAgent(&Agent{Name: "x", SystemPrompt: "p", Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true,
		App: &AgentWorkspaceApp{Tools: map[string][]string{"Document": {"search"}}, Scopes: []string{"user"}}}})
	if Sign(plain) != Sign(withApp) {
		t.Error("workspace.app moved the yaml-path hash")
	}
	a, err := FromOverlay([]byte(`{"system_prompt":"p","workspace":{"ops":["exec"],"open":true}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := FromOverlay([]byte(`{"system_prompt":"p","workspace":{"ops":["exec"],"open":true,"app":{"tools":{"Document":["search"]},"scopes":["user"]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if Sign(a) != Sign(b) {
		t.Error("workspace.app moved the overlay-path hash")
	}
}
