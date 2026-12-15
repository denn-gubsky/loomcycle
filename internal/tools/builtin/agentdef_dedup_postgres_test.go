package builtin

import (
	"encoding/json"
	"testing"
)

// TestAgentDefTool_CreateDedupsUnchangedDefOnPostgres is the store-level half
// of the jsonb dedup miss: on Postgres the active definition comes back
// re-spaced and key-reordered, so re-creating an unchanged definition that
// holds an unhashed capability list minted a new identical version each time.
func TestAgentDefTool_CreateDedupsUnchangedDefOnPostgres(t *testing.T) {
	st, _ := pgVectorStoreOrSkip(t)
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	tool.Store = st
	ctx = operatorPlane(ctx)

	const create = `{"op":"create","name":"dedup-pg","promote":true,"overlay":{` +
		`"system_prompt":"stay the same",` +
		`"skills":["alpha","beta"],` +
		`"workspace":{"ops":["read","write"],"open":true,"share":true}}}`
	first, _ := tool.Execute(ctx, json.RawMessage(create))
	if first.IsError {
		t.Fatalf("first create: %s", first.Text)
	}
	var a map[string]any
	if err := json.Unmarshal([]byte(first.Text), &a); err != nil {
		t.Fatalf("decode first create: %v", err)
	}

	second, _ := tool.Execute(ctx, json.RawMessage(create))
	if second.IsError {
		t.Fatalf("second create: %s", second.Text)
	}
	var b map[string]any
	if err := json.Unmarshal([]byte(second.Text), &b); err != nil {
		t.Fatalf("decode second create: %v", err)
	}
	if b["deduplicated"] != true || b["def_id"] != a["def_id"] {
		t.Fatalf("re-creating an unchanged definition minted a new version on Postgres: first def_id=%v, second def_id=%v deduplicated=%v",
			a["def_id"], b["def_id"], b["deduplicated"])
	}
}
