package config

import (
	"strings"
	"testing"
)

const gitRemoteYAMLHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
agents:
  coder:
    model: claude-sonnet-4-6
    tools: [Git]
`

// RFC FB: git_remote reaches the agent as declared; absent and [] both mean
// no network, so either may load as nil or empty.
func TestLoad_GitRemoteReachesTheAgent(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		want        string
	}{
		{"absent", "", ""},
		{"empty", "    git_remote: []\n", ""},
		{"fetch", "    git_remote: [fetch]\n", "fetch"},
		{"fetch and push", "    git_remote: [fetch, push]\n", "fetch,push"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := mustLoadYAML(t, gitRemoteYAMLHead+tc.field)
			if got := strings.Join(cfg.Agents["coder"].GitRemote, ","); got != tc.want {
				t.Errorf("GitRemote = %q, want %q", got, tc.want)
			}
		})
	}
}

// A list holding an unknown value, a duplicate, or push without fetch is
// refused at load, naming the agent and what is wrong.
func TestLoad_RefusesAnInvalidGitRemote(t *testing.T) {
	refuseEach(t, gitRemoteYAMLHead, []refusal{
		{"push alone", "    git_remote: [push]\n", says{`"coder"`, "push needs fetch"}},
		{"unknown value", "    git_remote: [fetch, clone]\n", says{`"coder"`, "git_remote[1]", `"clone"`}},
		{"duplicate", "    git_remote: [fetch, fetch]\n", says{`"coder"`, "git_remote[1]", "twice"}},
	})
}

func TestValidateGitRemote_RefusesUnknownRepeatedAndPushAlone(t *testing.T) {
	for _, tc := range []struct {
		in   []string
		want string // "" = accepted
	}{
		{nil, ""},
		{[]string{}, ""},
		{[]string{"fetch"}, ""},
		{[]string{"fetch", "push"}, ""},
		{[]string{"push", "fetch"}, ""},
		{[]string{"push"}, "git_remote: push needs fetch"},
		{[]string{"Fetch"}, `git_remote[0]: unknown operation "Fetch"`},
		{[]string{""}, `git_remote[0]: unknown operation ""`},
		{[]string{"push", "push", "fetch"}, `git_remote[1]: "push" is listed twice`},
	} {
		checkRefusal(t, ValidateGitRemote(tc.in), tc.want)
	}
}

// The field on an agent without the Git tool allows nothing, and a push with
// no LOOMCYCLE_GIT_PUSH_HOSTS is always refused: both advised at boot, never
// refused.
func TestGitRemoteWarnings(t *testing.T) {
	hosts := Env{GitPushHosts: []string{"github.com"}}
	for _, tc := range []struct {
		name string
		def  AgentDef
		env  Env
		want string // "" = no advisory
	}{
		{"absent", AgentDef{Tools: []string{"Git"}}, Env{}, ""},
		{"fetch with Git", AgentDef{Tools: []string{"Git"}, GitRemote: []string{"fetch"}}, Env{}, ""},
		{"push with a host list", AgentDef{Tools: []string{"Git"}, GitRemote: []string{"fetch", "push"}}, hosts, ""},
		{"no Git tool", AgentDef{Tools: []string{"Read"}, GitRemote: []string{"fetch"}}, Env{}, "neither Git nor Workspace is in tools"},
		// RFC GW P11: git_remote also governs a git workspace's network ops.
		{"fetch with Workspace", AgentDef{Tools: []string{"Workspace"}, GitRemote: []string{"fetch"}}, Env{}, ""},
		{"push without hosts", AgentDef{Tools: []string{"Git"}, GitRemote: []string{"fetch", "push"}}, Env{}, "LOOMCYCLE_GIT_PUSH_HOSTS is empty"},
	} {
		got := strings.Join(gitRemoteWarnings("a", tc.def, tc.env, false), "\n")
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: advisory = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// A yaml entry that only grants git_remote is an overlay on an existing
// agent, like the other grant-only declarations, and a yaml overlay without
// the field keeps the discovered agent's.
func TestMergeAgentDef_GitRemote(t *testing.T) {
	if !looksLikeAnOverrideOnly(AgentDef{GitRemote: []string{"fetch"}}) {
		t.Error("a git_remote-only declaration was not recognised as an override")
	}
	base := AgentDef{GitRemote: []string{"fetch", "push"}}
	if got := mergeAgentDef(base, AgentDef{GitRemote: []string{"fetch"}}).GitRemote; strings.Join(got, ",") != "fetch" {
		t.Errorf("an overlay of [fetch] gave %v", got)
	}
	if got := mergeAgentDef(base, AgentDef{}).GitRemote; strings.Join(got, ",") != "fetch,push" {
		t.Errorf("an overlay without the field gave %v, want the base's", got)
	}
}

// LOOMCYCLE_GIT_PUSH_HOSTS and LOOMCYCLE_GIT_AUTHOR_NAME/EMAIL are read.
func TestLoad_GitEnvKnobs(t *testing.T) {
	cfg := mustLoadYAML(t, gitRemoteYAMLHead)
	if len(cfg.Env.GitPushHosts) != 0 {
		t.Errorf("defaults: hosts %v", cfg.Env.GitPushHosts)
	}

	t.Setenv("LOOMCYCLE_GIT_PUSH_HOSTS", " github.com , git.example.com ,")
	t.Setenv("LOOMCYCLE_GIT_AUTHOR_NAME", "Loom Bot")
	t.Setenv("LOOMCYCLE_GIT_AUTHOR_EMAIL", "bot@example.com")
	cfg = mustLoadYAML(t, gitRemoteYAMLHead)
	if got := strings.Join(cfg.Env.GitPushHosts, ","); got != "github.com,git.example.com" {
		t.Errorf("GitPushHosts = %q", got)
	}
	if cfg.Env.GitAuthorName != "Loom Bot" || cfg.Env.GitAuthorEmail != "bot@example.com" {
		t.Errorf("author = %q <%q>", cfg.Env.GitAuthorName, cfg.Env.GitAuthorEmail)
	}
}

// RFC GW P14: a bundle's own git_remote (team/orchestrator's push for the
// team/repo skill) is not advised on while LOOMCYCLE_GIT_PUSH_HOSTS is
// empty, as a bundle's own workspace grant is not called inert (D-P14-18):
// a default install must load without an advisory. An operator's change to
// it is the operator's, and is still advised on.
func TestGitRemoteWarnings_ABundlesOwnPushIsNotAdvisedWithoutPushHosts(t *testing.T) {
	bundle := Layer{Name: "agent-teams", Embedded: true, Data: []byte(`agents:
  team/orchestrator:
    description: a team lead
    tools: [Workspace, Bashbox]
    workspace: {ops: [read, write, exec], open: true}
    git_remote: [fetch, push]
`)}
	const advisory = "LOOMCYCLE_GIT_PUSH_HOSTS is empty"
	cfg, err := LoadLayers(bundle, Layer{Name: "t.yaml", Data: []byte(plainYAML)})
	if err != nil {
		t.Fatalf("LoadLayers: %v", err)
	}
	if got := warningsSaying(cfg, advisory); len(got) != 0 {
		t.Errorf("a bundle's own git_remote was advised on: %q", got)
	}
	// An operator's own agent with push is still advised on.
	own := Layer{Name: "t.yaml", Data: []byte(plainYAML + `agents:
  my/pusher:
    description: an operator's agent
    tools: [Workspace]
    workspace: {ops: [read], open: true}
    git_remote: [fetch, push]
`)}
	cfg, err = LoadLayers(bundle, own)
	if err != nil {
		t.Fatalf("LoadLayers with an operator agent: %v", err)
	}
	if got := warningsSaying(cfg, advisory); len(got) != 1 || !strings.Contains(got[0], "my/pusher") {
		t.Errorf("an operator's own push: advisories %q, want one naming my/pusher", got)
	}
}
