package builtin

import (
	"encoding/json"
	"testing"
)

func TestAgentDefTool_ForkSameOverlayProducesSameHash(t *testing.T) {
	// Different rows (different def_id, version) but identical content
	// MUST hash identically. This is the "operator's bundle == deployed"
	// invariant: same input bytes always yield the same hash.
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	overlay := `{"op":"fork","name":"researcher","overlay":{"system_prompt":"same","tools":["Read"]}}`

	res1, _ := tool.Execute(ctx, json.RawMessage(overlay))
	if res1.IsError {
		t.Fatalf("fork 1: %s", res1.Text)
	}
	res2, _ := tool.Execute(ctx, json.RawMessage(overlay))
	if res2.IsError {
		t.Fatalf("fork 2: %s", res2.Text)
	}

	h1, _ := decodeResult(t, res1.Text)["content_sha256"].(string)
	h2, _ := decodeResult(t, res2.Text)["content_sha256"].(string)
	if h1 == "" || h2 == "" {
		t.Fatalf("missing hashes: h1=%q h2=%q", h1, h2)
	}
	if h1 != h2 {
		t.Errorf("identical content yielded different hashes: %s vs %s", h1, h2)
	}
}

// TestAgentDefTool_ForkInteractiveConfigMovesHash is the F14 regression: a
// fork that changes ONLY channels / interruption / evaluation_scopes must
// move the content hash. Pre-F14 those fields were excluded from the hash,
// so such a fork produced an IDENTICAL content_sha256 to its parent and the
// execCreate/dedup path treated it as a no-op duplicate — silently dropping
// a real ACL change. Each sub-fork below must differ from the baseline.
func TestAgentDefTool_ForkInteractiveConfigMovesHash(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	// The forks grant channels and interruptions, which only an operator may
	// hand out to an agent that does not already hold them.
	ctx = operatorPlane(ctx)

	base, _ := tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1"}}`))
	if base.IsError {
		t.Fatalf("base fork: %s", base.Text)
	}
	baseHash := decodeResult(t, base.Text)["content_sha256"].(string)

	cases := map[string]string{
		"channels":          `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","channels":{"publish":["alerts"]}}}`,
		"evaluation_scopes": `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","evaluation_scopes":["submit_self"]}}`,
		"interruption":      `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","interruption":{"enabled":true,"max_pending":2}}}`,
		// inject_tool_guide is behaviour-bearing (it changes what every run of the
		// def is told), so a fork that flips it must mint a distinct content hash.
		"inject_tool_guide":  `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","inject_tool_guide":true}}`,
		"max_context_tokens": `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","max_context_tokens":65536}}`,
		// RFC CR: the context / retention block is behaviour-bearing (it changes how
		// every run's history is distilled), so a fork setting it must move the hash.
		"context": `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","context":{"mode":"recap"}}}`,
		// RFC CR L2: the state_schema map is content-identifying too — easy to drop
		// from the hash since it's a map, not a scalar pointer.
		"context_state_schema": `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","context":{"mode":"stateful","state_schema":{"type":"object","properties":{"count":{"type":"integer"}}}}}}`,
		// The empty block is the grant to evict, so it alone must move the hash.
		"context_evict": `{"op":"fork","name":"researcher","overlay":{"system_prompt":"v1","context":{"evict":{}}}}`,
	}
	for field, overlay := range cases {
		res, _ := tool.Execute(ctx, json.RawMessage(overlay))
		if res.IsError {
			t.Fatalf("%s fork: %s", field, res.Text)
		}
		h := decodeResult(t, res.Text)["content_sha256"].(string)
		if h == baseHash {
			t.Errorf("%s-only fork did NOT move the content hash (still %s) — would be wrongly deduped (F14)", field, baseHash)
		}
	}
}
