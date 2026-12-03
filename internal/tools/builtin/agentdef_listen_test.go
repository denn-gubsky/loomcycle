package builtin

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// RFC HL: a listen list alone is a channel ACL that was set — an overlay
// carrying only it replaces the base's ACL rather than being ignored.
func TestApplyOverlay_AListenOnlyChannelsACLIsApplied(t *testing.T) {
	d := mergedDef{Channels: config.AgentChannelACL{Subscribe: []string{"in"}}}
	d.applyOverlay(mergedDef{Channels: config.AgentChannelACL{Listen: []string{"app/events"}}})
	if !reflect.DeepEqual(d.Channels.Listen, []string{"app/events"}) {
		t.Errorf("Channels = %+v, want the overlay's listen list", d.Channels)
	}
}

// A fork that only adds a listen list is new content, and a definition
// without one hashes as it did before the field existed.
func TestSignFromMergedDef_ListenIsContent(t *testing.T) {
	sub := mergedDef{Channels: config.AgentChannelACL{Subscribe: []string{"in"}}}
	listen := mergedDef{Channels: config.AgentChannelACL{Subscribe: []string{"in"}, Listen: []string{"app/events"}}}
	if signFromMergedDef("x", sub) == signFromMergedDef("x", listen) {
		t.Error("adding channels.listen kept the hash: a listen-only fork would be deduped as its parent")
	}
	if signFromMergedDef("x", mergedDef{}) == signFromMergedDef("x", mergedDef{Channels: config.AgentChannelACL{Listen: []string{"app/events"}}}) {
		t.Error("a listen-only ACL hashed like no ACL: signFromMergedDef dropped it")
	}
	b, err := json.Marshal(sub.Channels)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"subscribe":["in"]}` {
		t.Errorf("an ACL without listen persists as %s, want it unchanged", b)
	}
}

// RFC HL §6: an agent authored by a tenant member may not set channels.listen
// — no plane holds it — though the same member may grant subscribe.
func TestAgentDefCreate_MemberMayNotSetListen(t *testing.T) {
	tool, _, cleanup := agentDefFixture(t)
	defer cleanup()
	member := tools.WithCallerTier(memberPrincipalCtx(t, "acme"), tools.TierMember)
	member = tools.WithRunIdentity(member, tools.RunIdentityValue{TenantID: "acme", UserID: "bob"})
	member = tools.UpdateRunPolicy(member, func(rp *tools.RunPolicy) {
		rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}}
		rp.Skill = tools.SkillPolicyValue{Granted: true}
		rp.Tools = []string{"*"}
		rp.ACL = narrowMemberACL(t)
	})
	const rest = `"provider":"anthropic","system_prompt":"x","tools":["Read"],"memory_scopes":["-*"],"sql_scopes":["-*"],"history_scope":["-*"],"skills":["-*"]`
	if res := agentDefOp(t, tool, member, "create", "reader", `{`+rest+`,"channels":{"subscribe":["app/events"]}}`); res.IsError {
		t.Fatalf("fixture: the member may not grant subscribe: %s", res.Text)
	}
	wantRefused(t, agentDefOp(t, tool, member, "create", "listener", `{`+rest+`,"channels":{"listen":["app/events"]}}`),
		"a member's listen", "channels.listen:")
}

// The operator plane is not narrowed: it may author a listening agent.
func TestAgentDefCreate_OperatorMaySetListen(t *testing.T) {
	tool, _ := ceilingFixture(t)
	op := operatorPlane(authz.WithMode(context.Background(), authz.ModeCompat))
	op = tools.UpdateRunPolicy(op, func(rp *tools.RunPolicy) { rp.AgentDef = tools.AgentDefPolicyValue{Scopes: []string{"any"}} })
	if res := agentDefOp(t, tool, op, "create", "sdlc/listener", `{"channels":{"listen":["app/events"]}}`); res.IsError {
		t.Fatalf("operator plane: refused: %s", res.Text)
	}
}
