package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// liveVersions returns the def_ids of the live (not retired) versions of
// name in tenant.
func liveVersions(t *testing.T, tool *AgentDef, tenant, name string) []string {
	t.Helper()
	rows, err := tool.Store.AgentDefListByName(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range rows {
		if r.TenantID == tenant && !r.Retired {
			out = append(out, r.DefID)
		}
	}
	return out
}

func createDef(t *testing.T, tool *AgentDef, ctx context.Context, body string) map[string]any {
	t.Helper()
	res, _ := tool.Execute(ctx, json.RawMessage(body))
	if res.IsError {
		t.Fatalf("%s: %s", body, res.Text)
	}
	return decodeResult(t, res.Text)
}

// RFC HO D6: create with retire_others leaves the name exactly one live
// version in the caller's tenant, and it is the active one; another tenant's
// versions of the same name are untouched.
func TestAgentDefTool_CreateRetireOthers_LeavesOneLiveActiveVersion(t *testing.T) {
	tool, baseCtx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctxA := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "tenant-a"})
	ctxB := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "tenant-b"})

	createDef(t, tool, ctxA, `{"op":"create","name":"collector","overlay":{"system_prompt":"v1"}}`)
	createDef(t, tool, ctxA, `{"op":"create","name":"collector","overlay":{"system_prompt":"v2"}}`)
	bOut := createDef(t, tool, ctxB, `{"op":"create","name":"collector","overlay":{"system_prompt":"b1"}}`)
	createDef(t, tool, ctxB, `{"op":"create","name":"collector","overlay":{"system_prompt":"b2"}}`)
	if got := len(liveVersions(t, tool, "tenant-a", "collector")); got != 2 {
		t.Fatalf("tenant-a live before = %d, want 2", got)
	}

	out := createDef(t, tool, ctxA, `{"op":"create","name":"collector","overlay":{"system_prompt":"v3"},"retire_others":true}`)
	newID := out["def_id"].(string)
	if retired, _ := out["retired_others"].([]any); len(retired) != 2 {
		t.Errorf("retired_others = %v, want the two earlier versions", out["retired_others"])
	}

	live := liveVersions(t, tool, "tenant-a", "collector")
	if len(live) != 1 || live[0] != newID {
		t.Errorf("tenant-a live = %v, want exactly [%s]", live, newID)
	}
	active, err := tool.Store.AgentDefGetActive(context.Background(), "tenant-a", "collector")
	if err != nil || active.DefID != newID {
		t.Errorf("tenant-a active = %q (%v), want %s", active.DefID, err, newID)
	}
	if got := len(liveVersions(t, tool, "tenant-b", "collector")); got != 2 {
		t.Errorf("tenant-b live = %d, want 2 (another tenant's versions must stay)", got)
	}
	if row, _ := tool.Store.AgentDefGet(context.Background(), bOut["def_id"].(string)); row.Retired {
		t.Error("tenant-b's first version was retired by tenant-a's retire_others")
	}
}

// Re-creating the active content dedups to the same def_id; with
// retire_others it still retires the other live versions.
func TestAgentDefTool_CreateRetireOthers_DedupStillRetiresOthers(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	createDef(t, tool, ctx, `{"op":"create","name":"dd","overlay":{"system_prompt":"old"}}`)
	first := createDef(t, tool, ctx, `{"op":"create","name":"dd","overlay":{"system_prompt":"same"}}`)
	again := createDef(t, tool, ctx, `{"op":"create","name":"dd","overlay":{"system_prompt":"same"},"retire_others":true}`)
	if again["def_id"] != first["def_id"] || again["deduplicated"] != true {
		t.Fatalf("identical content: got def_id=%v deduplicated=%v, want %v and true", again["def_id"], again["deduplicated"], first["def_id"])
	}
	live := liveVersions(t, tool, "", "dd")
	if len(live) != 1 || live[0] != first["def_id"] {
		t.Errorf("live = %v, want exactly [%v]", live, first["def_id"])
	}
}

// promote with retire_others moves the pointer to the named version and
// retires the rest — including the version that was active.
func TestAgentDefTool_PromoteRetireOthers_RetiresPreviouslyActive(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	old := createDef(t, tool, ctx, `{"op":"create","name":"pr","overlay":{"system_prompt":"a"}}`)
	cand := createDef(t, tool, ctx, `{"op":"create","name":"pr","overlay":{"system_prompt":"b"},"promote":false}`)
	out := createDef(t, tool, ctx, `{"op":"promote","def_id":"`+cand["def_id"].(string)+`","retire_others":true}`)
	if out["promoted"] != true {
		t.Fatalf("promote: %v", out)
	}
	live := liveVersions(t, tool, "", "pr")
	if len(live) != 1 || live[0] != cand["def_id"] {
		t.Errorf("live = %v, want exactly [%v]", live, cand["def_id"])
	}
	if row, _ := tool.Store.AgentDefGet(context.Background(), old["def_id"].(string)); !row.Retired {
		t.Error("the previously active version is still live")
	}
}

// retire_others with promote:false would leave the name with no runnable
// version; it is refused and nothing is written. Ops that move no pointer
// refuse it too, rather than ignoring it.
func TestAgentDefTool_RetireOthers_RefusedWithoutPromotion(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	first := createDef(t, tool, ctx, `{"op":"create","name":"np","overlay":{"system_prompt":"a"}}`)
	res, _ := tool.Execute(ctx, json.RawMessage(`{"op":"create","name":"np","overlay":{"system_prompt":"b"},"promote":false,"retire_others":true}`))
	if !res.IsError || !strings.Contains(res.Text, "promote: false") {
		t.Fatalf("create promote:false retire_others: want a refusal naming promote: false, got %s", res.Text)
	}
	live := liveVersions(t, tool, "", "np")
	if len(live) != 1 || live[0] != first["def_id"] {
		t.Errorf("after refusal live = %v, want only [%v] (nothing written)", live, first["def_id"])
	}

	res, _ = tool.Execute(ctx, json.RawMessage(`{"op":"fork","name":"np","overlay":{"system_prompt":"c"},"retire_others":true}`))
	if !res.IsError || !strings.Contains(res.Text, "retire_others") {
		t.Errorf("fork retire_others: want a refusal, got %s", res.Text)
	}
}

// A member's off-run call may not retire an operator's version, so it may not
// do so through retire_others either: the operator's version stays live and
// active.
func TestAgentDefTool_RetireOthers_MemberCannotRetireOperatorVersion(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	op := createDef(t, tool, asOperator(ctx), `{"op":"create","name":"opheld","overlay":{"system_prompt":"op"}}`)
	member := tools.WithCallerTier(ctx, tools.TierMember)
	res, _ := tool.Execute(member, json.RawMessage(`{"op":"create","name":"opheld","overlay":{"system_prompt":"mine"},"retire_others":true}`))
	if !res.IsError {
		t.Fatalf("member retire_others over an operator's version: want a refusal, got %s", res.Text)
	}
	if row, _ := tool.Store.AgentDefGet(context.Background(), op["def_id"].(string)); row.Retired {
		t.Error("the operator's version was retired by a member")
	}
	if active, _ := tool.Store.AgentDefGetActive(context.Background(), "", "opheld"); active.DefID != op["def_id"] {
		t.Errorf("active = %q, want the operator's %v", active.DefID, op["def_id"])
	}
}
