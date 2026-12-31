package builtin

import (
	"encoding/json"
	"strings"
	"testing"
)

// Operator yaml refuses an out-of-range context block at load
// (validateAgents); the authoring path must refuse the same values.
func TestAgentDef_ContextBadValueIsRefused(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	for field, overlay := range map[string]string{
		"context.autorecap_at_pct": `{"autorecap_at_pct":10}`,
		"context.mode":             `{"mode":"sideways"}`,
		"context.keep_last_n":      `{"keep_last_n":-1}`,
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"bad","overlay":{"tier":"middle","system_prompt":"s","context":`+overlay+`}}`))
		if !res.IsError || !strings.Contains(res.Text, field) {
			t.Errorf("%s: got %s, want a refusal naming the field", field, res.Text)
		}
	}
}
