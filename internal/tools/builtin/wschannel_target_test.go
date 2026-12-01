package builtin

import (
	"encoding/json"
	"strings"
	"testing"
)

// RFC HL §2: a WebhookDef or ScheduleDef may not target a workspace's own
// channel, by its stored name or an "@" reference, as a delivery or as an
// on_complete channel.publish.
func TestWebhookDefTool_RefusesAWorkspaceChannelTarget(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()
	for name, overlay := range map[string]string{
		"delivery _ws":      `{"delivery":"channel","channel":"_ws/ws_1/done","auth":{"signing_secret_env":"LOOMCYCLE_S"}}`,
		"delivery _runtime": `{"delivery":"channel","channel":"_ws/ws_1/_runtime","auth":{"signing_secret_env":"LOOMCYCLE_S"}}`,
		"delivery @":        `{"delivery":"channel","channel":"@sim/done","auth":{"signing_secret_env":"LOOMCYCLE_S"}}`,
		"on_complete":       `{"delivery":"spawn","agent":"a","auth":{"signing_secret_env":"LOOMCYCLE_S"},"on_complete":[{"kind":"channel.publish","channel":"_ws/ws_1/done"}]}`,
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"wh","overlay":`+overlay+`}`))
		if !res.IsError || !strings.Contains(res.Text, "a workspace's own channels") {
			t.Errorf("%s: %s, want the workspace refusal", name, res.Text)
		}
	}
}

func TestScheduleDefTool_RefusesAWorkspaceChannelTarget(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()
	for name, overlay := range map[string]string{
		"delivery":    `{"delivery":"channel","channel":"_ws/ws_1/done","schedule":"0 * * * *"}`,
		"on_complete": `{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice","on_complete":[{"kind":"channel.publish","channel":"@sim/_runtime"}]}`,
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"sd","overlay":`+overlay+`}`))
		if !res.IsError || !strings.Contains(res.Text, "a workspace's own channels") {
			t.Errorf("%s: %s, want the workspace refusal", name, res.Text)
		}
	}
}
