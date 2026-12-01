package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// RFC HL §2: a webhook or schedule may not deliver to, or publish on
// completion to, a workspace's own channel ("_ws/<id>/<name>", its _runtime
// notices included) or an "@" reference. ChannelWriteDef answers a stored
// workspace name with the zero definition, so the refusal is at authoring.
func TestValidateStaticWebhook_RefusesAWorkspaceChannelTarget(t *testing.T) {
	const auth = "auth: { kind: hmac, header: X-Sig, signing_secret_env: LOOMCYCLE_S }\n"
	for _, c := range []struct{ name, src string }{
		{"delivery _ws", "delivery: channel\nchannel: _ws/ws_1/done\n" + auth},
		{"delivery _runtime", "delivery: channel\nchannel: _ws/ws_1/_runtime\n" + auth},
		{"delivery @", "delivery: channel\nchannel: \"@sim/done\"\n" + auth},
		{"on_complete", "delivery: spawn\nagent: a\non_complete: [{kind: channel.publish, channel: _ws/ws_1/done}]\n" + auth},
	} {
		var w Webhook
		if err := yaml.Unmarshal([]byte(c.src), &w); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if err := validateStaticWebhook("gh", w); err == nil || !strings.Contains(err.Error(), "a workspace's own channels") {
			t.Errorf("%s: err = %v, want the workspace refusal", c.name, err)
		}
	}
	var ok Webhook
	if err := yaml.Unmarshal([]byte("delivery: channel\nchannel: inbox\n"+auth), &ok); err != nil {
		t.Fatal(err)
	}
	if err := validateStaticWebhook("gh", ok); err != nil {
		t.Errorf("an ordinary channel: %v", err)
	}
}

func TestScheduledRuns_RefusesAWorkspaceChannelTarget(t *testing.T) {
	for name, entry := range map[string]string{
		"delivery": `
    delivery: channel
    channel: _ws/ws_1/done
    schedule: "0 6 * * *"
`,
		"on_complete": `
    agent: demo
    schedule: "0 6 * * *"
    prompt: [{role: user, content: [{type: trusted-text, text: "go"}]}]
    user_id: alice
    on_complete: [{kind: channel.publish, channel: "@sim/done"}]
`,
	} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		if err := os.WriteFile(p, []byte(`
defaults: { provider: anthropic, model: x }
agents: {demo: {provider: anthropic, model: x}}
scheduled_runs:
  daily:`+entry), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "a workspace's own channels") {
			t.Errorf("%s: err = %v, want the workspace refusal", name, err)
		}
	}
}
