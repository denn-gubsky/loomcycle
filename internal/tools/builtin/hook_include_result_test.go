package builtin

import (
	"encoding/json"
	"strings"
	"testing"
)

// include_result (RFC HR D17) on a ScheduleDef hook: kept on channel.publish
// through the stored definition, refused on another kind.
func TestScheduleDefTool_AddHookIncludeResultOnlyOnChannelPublish(t *testing.T) {
	tool, ctx, cleanup := scheduleDefFixture(t)
	defer cleanup()

	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"hook-ir","overlay":{"agent":"job-search-batch","schedule":"0 9 * * 1","user_id":"alice"}}`))
	parentDefID := decodeResult(t, res.Text)["def_id"].(string)

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"add_hook","def_id":"`+parentDefID+`","hook":{"kind":"channel.publish","channel":"board","include_result":true}}`))
	if res.IsError {
		t.Fatalf("channel.publish with include_result: %s", res.Text)
	}
	out := decodeResult(t, res.Text)
	hooks, _ := out["definition"].(map[string]any)["on_complete"].([]any)
	if len(hooks) != 1 || hooks[0].(map[string]any)["include_result"] != true {
		t.Errorf("on_complete = %v, want the hook with include_result kept", hooks)
	}

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"add_hook","def_id":"`+parentDefID+`","hook":{"kind":"memory.set","scope":"agent","key":"k","include_result":true}}`))
	if !res.IsError || !strings.Contains(res.Text, "include_result is only valid on kind channel.publish") {
		t.Errorf("memory.set with include_result: %s, want the refusal", res.Text)
	}
}

// The same on a WebhookDef: include_result is a key the definition takes as
// written, and is refused off channel.publish.
func TestWebhookDefTool_IncludeResultOnlyOnChannelPublish(t *testing.T) {
	tool, ctx, cleanup := webhookDefFixture(t)
	defer cleanup()

	ok := `{` + webhookBase + `,"on_complete":[{"kind":"channel.publish","channel":"done","include_result":true}]}`
	if text, isErr := webhookCreate(t, tool, ctx, "with-result", ok); isErr {
		t.Fatalf("channel.publish with include_result: %s", text)
	} else if !strings.Contains(text, `"include_result":true`) {
		t.Errorf("the stored definition lost include_result: %s", text)
	}

	bad := `{` + webhookBase + `,"on_complete":[{"kind":"memory.set","scope":"agent","key":"k","include_result":true}]}`
	if text, isErr := webhookCreate(t, tool, ctx, "bad-result", bad); !isErr || !strings.Contains(text, "include_result is only valid on kind channel.publish") {
		t.Errorf("memory.set with include_result: %s, want the refusal", text)
	}
}
