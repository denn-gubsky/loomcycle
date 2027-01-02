package config

import (
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/agents"
)

// RFC HL D13: absent, the block is off with the RFC's defaults; written, it
// keeps what the operator wrote.
func TestChannelListenConfig_DefaultsAndWhatIsWritten(t *testing.T) {
	for src, want := range map[string]ChannelListenConfig{
		"": {MaxWakesPerMinute: 20, MaxPerRun: 8},
		"channel_listen: { enabled: true, max_wakes_per_minute: 5, max_per_run: 2 }\n": {Enabled: true, MaxWakesPerMinute: 5, MaxPerRun: 2},
	} {
		if got := mustLoadYAML(t, yamlDefaults+src).ChannelListen.Resolved(); !reflect.DeepEqual(got, want) {
			t.Errorf("%q resolves to %+v, want %+v", src, got, want)
		}
	}
}

// A bound out of range, or a key the block does not have, fails the load
// instead of being replaced by a default.
func TestChannelListenConfig_RefusesBadBoundsAndUnknownKeys(t *testing.T) {
	for entry, want := range map[string]string{
		"max_wakes_per_minute: 601": "channel_listen.max_wakes_per_minute: 601 is out of range",
		"max_wakes_per_minute: -1":  "channel_listen.max_wakes_per_minute: -1 is out of range",
		"max_per_run: 65":           "channel_listen.max_per_run: 65 is out of range",
		"max_per_run: -1":           "channel_listen.max_per_run: -1 is out of range",
		"wake: true":                `unknown key "wake"`,
	} {
		t.Run(entry, func(t *testing.T) { refuseYAML(t, yamlDefaults+"channel_listen: { "+entry+" }\n", want) })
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
	cfg := mustLoadYAML(t, listenYAMLHead+"    channels:\n      listen: [app/events, app/*]\n")
	if got := cfg.Agents["coder"].Channels.Listen; !reflect.DeepEqual(got, []string{"app/events", "app/*"}) {
		t.Errorf("Channels.Listen = %v, want [app/events app/*]", got)
	}
	refuseYAML(t, listenYAMLHead+"    channels:\n      listen: [nowhere]\n", "channels.listen[0]")
}

// An MD-discovered agent carries its listen list into the config definition.
func TestAgentFromDiscovered_CarriesChannelsListen(t *testing.T) {
	got := agentFromDiscovered(&agents.Agent{Name: "x", Channels: agents.AgentChannelACL{Listen: []string{"app/events"}}})
	if !reflect.DeepEqual(got.Channels.Listen, []string{"app/events"}) {
		t.Errorf("Channels.Listen = %v, want [app/events]", got.Channels.Listen)
	}
}
