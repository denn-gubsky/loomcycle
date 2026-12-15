package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// retire with name retires every live version of the name in the caller's
// tenant, answers their def_ids, clears the active pointer, and leaves another
// tenant's versions of the same name live and active. A create afterwards
// takes the name again.
func TestAgentDefTool_RetireByName_RetiresEveryLiveVersionInOwnTenantAndFreesName(t *testing.T) {
	tool, baseCtx, cleanup := agentDefFixture(t)
	defer cleanup()
	ctxA := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "tenant-a"})
	ctxB := tools.WithRunIdentity(baseCtx, tools.RunIdentityValue{AgentID: "a_test", TenantID: "tenant-b"})

	a1 := createDef(t, tool, ctxA, `{"op":"create","name":"collector","overlay":{"system_prompt":"v1"}}`)
	a2 := createDef(t, tool, ctxA, `{"op":"create","name":"collector","overlay":{"system_prompt":"v2"},"promote":false}`)
	a3 := createDef(t, tool, ctxA, `{"op":"create","name":"collector","overlay":{"system_prompt":"v3"}}`)
	b1 := createDef(t, tool, ctxB, `{"op":"create","name":"collector","overlay":{"system_prompt":"b1"}}`)

	out := createDef(t, tool, ctxA, `{"op":"retire","name":"collector"}`)
	if out["count"] != float64(3) {
		t.Errorf("count = %v, want 3", out["count"])
	}
	var got []string
	for _, v := range out["retired"].([]any) {
		got = append(got, v.(string))
	}
	want := []string{a1["def_id"].(string), a2["def_id"].(string), a3["def_id"].(string)}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("retired = %v, want %v", got, want)
	}
	if live := liveVersions(t, tool, "tenant-a", "collector"); len(live) != 0 {
		t.Errorf("tenant-a live after retire by name = %v, want none", live)
	}
	if _, err := tool.Store.AgentDefGetActive(context.Background(), "tenant-a", "collector"); !isNotFound(err) {
		t.Errorf("tenant-a active pointer: err = %v, want not found", err)
	}
	if live := liveVersions(t, tool, "tenant-b", "collector"); len(live) != 1 || live[0] != b1["def_id"] {
		t.Errorf("tenant-b live = %v, want [%v] (another tenant's versions must stay)", live, b1["def_id"])
	}
	if active, err := tool.Store.AgentDefGetActive(context.Background(), "tenant-b", "collector"); err != nil || active.DefID != b1["def_id"] {
		t.Errorf("tenant-b active = %q (%v), want %v", active.DefID, err, b1["def_id"])
	}

	// Nothing live is left: not found, consistent with retire by def_id.
	res, _ := tool.Execute(ctxA, json.RawMessage(`{"op":"retire","name":"collector"}`))
	if !res.IsError || !strings.Contains(res.Text, "no live version") {
		t.Errorf("second retire by name: want a not-found refusal, got %s", res.Text)
	}

	// The name is free: create makes a new active version.
	fresh := createDef(t, tool, ctxA, `{"op":"create","name":"collector","overlay":{"system_prompt":"v1"}}`)
	if fresh["deduplicated"] == true {
		t.Fatalf("create after retire by name deduplicated onto a retired version: %v", fresh)
	}
	if active, err := tool.Store.AgentDefGetActive(context.Background(), "tenant-a", "collector"); err != nil || active.DefID != fresh["def_id"] {
		t.Errorf("tenant-a active after create = %q (%v), want %v", active.DefID, err, fresh["def_id"])
	}
}

// retire takes exactly one of def_id and name, retired:false only with def_id,
// and refuses a static agent; none of these refusals writes anything.
func TestAgentDefTool_RetireByName_RefusalsWriteNothing(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()
	v1 := createDef(t, tool, ctx, `{"op":"create","name":"keep","overlay":{"system_prompt":"a"}}`)
	id := v1["def_id"].(string)

	for _, tc := range []struct{ input, want string }{
		{`{"op":"retire","retired":true}`, "exactly one of def_id"},
		{`{"op":"retire","name":"keep","def_id":"` + id + `","retired":true}`, "exactly one of def_id"},
		{`{"op":"retire","name":"keep","retired":false}`, "retired: false"},
		{`{"op":"retire","name":"researcher"}`, "static agent"},
	} {
		res, _ := tool.Execute(ctx, json.RawMessage(tc.input))
		if !res.IsError || !strings.Contains(res.Text, tc.want) {
			t.Errorf("%s: want a refusal containing %q, got %s", tc.input, tc.want, res.Text)
		}
	}
	if live := liveVersions(t, tool, "", "keep"); len(live) != 1 || live[0] != id {
		t.Errorf("after refusals live = %v, want [%s]", live, id)
	}
}

// A member's off-run call may not retire an operator's version by name either:
// the whole call is refused and the operator's version stays live and active.
func TestAgentDefTool_RetireByName_MemberCannotRetireOperatorVersion(t *testing.T) {
	tool, ctx, cleanup := agentDefFixture(t)
	defer cleanup()

	op := createDef(t, tool, asOperator(ctx), `{"op":"create","name":"opheld","overlay":{"system_prompt":"op"}}`)
	member := tools.WithCallerTier(ctx, tools.TierMember)
	res, _ := tool.Execute(member, json.RawMessage(`{"op":"retire","name":"opheld"}`))
	if !res.IsError {
		t.Fatalf("member retire by name over an operator's version: want a refusal, got %s", res.Text)
	}
	if row, _ := tool.Store.AgentDefGet(context.Background(), op["def_id"].(string)); row.Retired {
		t.Error("the operator's version was retired by a member")
	}
	if active, _ := tool.Store.AgentDefGetActive(context.Background(), "", "opheld"); active.DefID != op["def_id"] {
		t.Errorf("active = %q, want the operator's %v", active.DefID, op["def_id"])
	}
}

// The store-side refusal, reached past the active-version guard: a member's
// off-run call holds the active version of its own name, so the guard admits
// it, but an operator's non-active version of the name is still live. Retire
// by name must refuse the whole call in the store's transaction, retiring
// nothing and leaving the pointer on the member's version.
func TestAgentDefTool_RetireByName_MemberRefusedOverOperatorsInactiveVersion(t *testing.T) {
	tool, _, cleanup := agentDefFixture(t)
	defer cleanup()
	base := localAuthorCtx("acme", []string{"any"}, []string{"*"})
	dev := signIn(base, tools.TierMember, "dev", []string{auth.ScopeRunsCreate})
	ops := signIn(base, tools.TierOperatorPlane, "ops", []string{auth.ScopeTenant})

	mine := createDef(t, tool, dev, `{"op":"create","name":"shared-name","overlay":{"system_prompt":"mine","tools":["Read"]}}`)
	opv := createDef(t, tool, ops, `{"op":"create","name":"shared-name","promote":false,"overlay":{"system_prompt":"op","tools":["Read"]}}`)
	if row, _ := tool.Store.AgentDefGet(context.Background(), opv["def_id"].(string)); !row.OperatorAuthored {
		t.Fatalf("fixture: the operator's version is not operator-authored")
	}
	if active, _ := tool.Store.AgentDefGetActive(context.Background(), "acme", "shared-name"); active.DefID != mine["def_id"] {
		t.Fatalf("fixture: active = %q, want the member's %v", active.DefID, mine["def_id"])
	}

	res, _ := tool.Execute(dev, json.RawMessage(`{"op":"retire","name":"shared-name"}`))
	if !res.IsError || !strings.Contains(res.Text, "an operator retires it") {
		t.Fatalf("member retire by name over an operator's live version: want the operator refusal, got %s", res.Text)
	}
	if live := liveVersions(t, tool, "acme", "shared-name"); len(live) != 2 {
		t.Errorf("after refusal live = %v, want both versions (nothing retired)", live)
	}
	if active, _ := tool.Store.AgentDefGetActive(context.Background(), "acme", "shared-name"); active.DefID != mine["def_id"] {
		t.Errorf("after refusal active = %q, want the member's %v (pointer unchanged)", active.DefID, mine["def_id"])
	}
}
