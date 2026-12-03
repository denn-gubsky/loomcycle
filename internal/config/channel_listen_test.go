package config

import (
	"reflect"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/agents"
)

// RFC HL D13: absent, the block is off with the RFC's defaults; written, it
// keeps what the operator wrote.
func TestChannelListenConfig_DefaultsAndWhatIsWritten(t *testing.T) {
	cfg, err := loadYAMLString(t, workspaceYAMLHead)
	if err != nil {
		t.Fatal(err)
	}
	want := ChannelListenConfig{MaxWakesPerMinute: 20, MaxPerRun: 8}
	if got := cfg.ChannelListen.Resolved(); !reflect.DeepEqual(got, want) {
		t.Errorf("absent block resolves to %+v, want %+v", got, want)
	}
	cfg, err = loadYAMLString(t, workspaceYAMLHead+"channel_listen:\n  enabled: true\n  max_wakes_per_minute: 5\n  max_per_run: 2\n")
	if err != nil {
		t.Fatal(err)
	}
	want = ChannelListenConfig{Enabled: true, MaxWakesPerMinute: 5, MaxPerRun: 2}
	if got := cfg.ChannelListen.Resolved(); !reflect.DeepEqual(got, want) {
		t.Errorf("written block resolves to %+v, want %+v", got, want)
	}
}

// A bound out of range, or a key the block does not have, fails the load
// instead of being replaced by a default.
func TestChannelListenConfig_RefusesBadBoundsAndUnknownKeys(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"channel_listen:\n  max_wakes_per_minute: 601\n", "channel_listen.max_wakes_per_minute: 601 is out of range"},
		{"channel_listen:\n  max_wakes_per_minute: -1\n", "channel_listen.max_wakes_per_minute: -1 is out of range"},
		{"channel_listen:\n  max_per_run: 65\n", "channel_listen.max_per_run: 65 is out of range"},
		{"channel_listen:\n  max_per_run: -1\n", "channel_listen.max_per_run: -1 is out of range"},
		{"channel_listen:\n  wake: true\n", `unknown key "wake"`},
	} {
		_, err := loadYAMLString(t, workspaceYAMLHead+tc.yaml)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to contain %q", tc.yaml, err, tc.want)
		}
	}
}

const listenYAMLHead = `
defaults: { provider: anthropic, model: claude-sonnet-4-6 }
channels:
  app/events: { scope: user }
agents:
  coder:
    model: claude-sonnet-4-6
    tools: [Channel]
`

// channels.listen reaches the agent as written, and each entry must name a
// declared channel, as a publish or subscribe entry must.
func TestLoad_ChannelsListenReachesTheAgentAndIsValidated(t *testing.T) {
	cfg, err := loadYAMLString(t, listenYAMLHead+"    channels:\n      listen: [app/events, app/*]\n")
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.Agents["coder"].Channels.Listen; !reflect.DeepEqual(got, []string{"app/events", "app/*"}) {
		t.Errorf("Channels.Listen = %v, want [app/events app/*]", got)
	}
	_, err = loadYAMLString(t, listenYAMLHead+"    channels:\n      listen: [nowhere]\n")
	if err == nil || !strings.Contains(err.Error(), "channels.listen[0]") {
		t.Errorf("an undeclared listen entry: err = %v, want channels.listen[0]", err)
	}
}

// An MD-discovered agent carries its listen list into the config definition.
func TestAgentFromDiscovered_CarriesChannelsListen(t *testing.T) {
	got := agentFromDiscovered(&agents.Agent{Name: "x", Channels: agents.AgentChannelACL{Listen: []string{"app/events"}}})
	if !reflect.DeepEqual(got.Channels.Listen, []string{"app/events"}) {
		t.Errorf("Channels.Listen = %v, want [app/events]", got.Channels.Listen)
	}
}

// A Channel tool with no allowlist but a workspace.link grant is not inert:
// the agent's own workspace channels (@<workspace>/<name>) need no allowlist
// (RFC HL §2), so neither the run-start notice nor the boot advisory may say
// every Channel call is refused.
func TestInertToolGrants_ChannelWithWorkspaceLinkIsNotInert(t *testing.T) {
	a := AgentDef{Tools: []string{"Workspace", "Channel"}, Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true, Link: true}}
	for _, g := range InertToolGrants(a) {
		if g.Tool == "Channel" {
			t.Errorf("Channel reported inert: %s", g.Message)
		}
	}
	for _, w := range agentGateWarnings("app", a) {
		if strings.Contains(w, "tools includes Channel") {
			t.Errorf("Channel advised as default-deny: %s", w)
		}
	}
	// Without the link grant both stand.
	a.Workspace.Link = false
	advised := false
	for _, w := range agentGateWarnings("app", a) {
		advised = advised || strings.Contains(w, "tools includes Channel")
	}
	inert := false
	for _, g := range InertToolGrants(a) {
		inert = inert || g.Tool == "Channel"
	}
	if !advised || !inert {
		t.Errorf("Channel with neither an allowlist nor workspace.link: advised=%v inert=%v, want both", advised, inert)
	}
}

// A link grant reaches no channel when the agent cannot open a workspace of
// its own to declare them on: without the Workspace tool, or without open,
// its Channel is as dead as with no grant at all, and is still reported.
func TestInertToolGrants_ChannelWithALinkItCannotUseIsInert(t *testing.T) {
	for name, a := range map[string]AgentDef{
		"no Workspace tool": {Tools: []string{"Channel"}, Workspace: &AgentWorkspace{Ops: []string{"exec"}, Open: true, Link: true}},
		"no open":           {Tools: []string{"Workspace", "Channel"}, Workspace: &AgentWorkspace{Ops: []string{"exec"}, Link: true}},
		"link alone":        {Tools: []string{"Workspace", "Channel"}, Workspace: &AgentWorkspace{Link: true}},
	} {
		inert := false
		for _, g := range InertToolGrants(a) {
			inert = inert || g.Tool == "Channel"
		}
		advised := false
		for _, w := range agentGateWarnings("app", a) {
			advised = advised || strings.Contains(w, "tools includes Channel")
		}
		if !inert || !advised {
			t.Errorf("%s: inert=%v advised=%v, want both", name, inert, advised)
		}
	}
}

// A Channel tool with only a listen list is not an inert grant: listen is
// one of its ops.
func TestInertToolGrants_ChannelWithOnlyListenIsNotInert(t *testing.T) {
	a := AgentDef{Tools: []string{"Channel"}, Channels: AgentChannelACL{Listen: []string{"app/events"}}}
	for _, g := range InertToolGrants(a) {
		if g.Tool == "Channel" {
			t.Errorf("Channel reported inert: %s", g.Message)
		}
	}
}
