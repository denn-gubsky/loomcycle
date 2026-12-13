package http

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// TestACLRun_SpawnDenyConditionedOnTheParentAgentHoldsOnlyForThatParent pins
// the recipe SECURITY.md and docs/CONFIGURATION.md give for finding B-2:
// `deny spawn agent:*` with `when: {agent: <parent glob>}` stops that parent's
// Agent tool from starting any child, and a rule naming another parent leaves
// the spawn alone.
func TestACLRun_SpawnDenyConditionedOnTheParentAgentHoldsOnlyForThatParent(t *testing.T) {
	spawn := []providers.Event{
		{Type: providers.EventToolCall, ToolUse: &providers.ToolUse{ID: "tu_1", Name: "Agent", Input: json.RawMessage(`{"name":"child","prompt":"work"}`)}},
		{Type: providers.EventDone, StopReason: "tool_use", Usage: &providers.Usage{InputTokens: 1, OutputTokens: 1}},
	}
	for _, c := range []struct {
		parentGlob string
		refused    bool
	}{
		{parentGlob: "work*", refused: true},
		{parentGlob: "chat/*", refused: false},
	} {
		t.Run(c.parentGlob, func(t *testing.T) {
			ts, st := aclRunFixture(t, spawn)
			ctx := context.Background()
			rules := `[{"effect":"deny","actions":["spawn"],"resources":["agent:*"],"when":{"agent":"` + c.parentGlob + `"}}]`
			if _, err := st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "parent-spawn", Rules: json.RawMessage(rules)}); err != nil {
				t.Fatal(err)
			}
			if _, err := st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "parent-spawn", SubjectKind: "tenant"}); err != nil {
				t.Fatal(err)
			}
			body := `{"agent":"worker","agent_id":"a_p1","segments":[{"role":"user","content":[{"type":"trusted-text","text":"go"}]}]}`
			if code, out := bearerCall(t, ts, workerBearer, "POST", "/v1/runs", body); code != 200 {
				t.Fatalf("status %d: %s", code, out)
			}
			evs := runEvents(t, st, "a_p1")
			if got := hasEvent(evs, "tool_result", "acl_denied"); got != c.refused {
				t.Errorf("Agent call refused=%v, want %v; events: %s", got, c.refused, aclEventTypes(evs))
			}
			parent, _ := st.GetRunByAgentID(ctx, "a_p1")
			kids, _ := st.ListRunsByParentRunID(ctx, parent.ID)
			if c.refused != (len(kids) == 0) {
				t.Errorf("children started: %d, want refused=%v", len(kids), c.refused)
			}
		})
	}
}
