package http

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HT P1 review: the joins into an exempt group that do not go through the
// group routes (an invite, an identity provider's group provisioning), the
// must-exist rule for an exempted group, and what explain shows a member.

// lockedExemptionGateFixture is the gate fixture with a resolver wired, the
// groups readers and plain, and — when bound — the lock list admin-deny
// (deny-only, it denies retiring itself) bound tenant-wide except readers:
// acme's tenant operator is then refused every join to readers.
func lockedExemptionGateFixture(t *testing.T, bound bool) *gateFixture {
	t.Helper()
	f := newGateFixture(t)
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	ctx := context.Background()
	if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "admin-deny", Rules: json.RawMessage(adminLockRules)}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"readers", "plain"} {
		if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: g}); err != nil {
			t.Fatal(err)
		}
	}
	if bound {
		f.bindLockedExemption(t)
	}
	return f
}

func (f *gateFixture) bindLockedExemption(t *testing.T) {
	t.Helper()
	if _, err := f.st.AclBindingPut(context.Background(), store.AclBindingRow{TenantID: "acme", ACLName: "admin-deny",
		SubjectKind: "tenant", ExceptGroups: []string{"readers"}}); err != nil {
		t.Fatal(err)
	}
	f.srv.aclResolver.Invalidate("acme")
}

// An invite that names an exempt group joins the user to it at redemption:
// issuing one asks what adding the member on the group route asks (D3), so a
// tenant operator refused that route cannot get the exemption by inviting an
// account it controls.
func TestAuthgateInvite_NamingAnExemptGroupAsksToRetireTheList(t *testing.T) {
	f := lockedExemptionGateFixture(t, true)
	if code, b := f.call(t, bAcmeOp, "POST", "/v1/_groups/readers/members", `{"kind":"user","id":"someone"}`); code != http.StatusForbidden {
		t.Fatalf("the operator adds to readers on the group route: %d %v, want 403", code, b)
	}
	code, b := f.call(t, bAcmeOp, "POST", "/v1/_authgate/staff/invites", `{"groups":["readers"]}`)
	if code != http.StatusForbidden || b["code"] != "acl_denied" {
		t.Errorf("the operator invites into readers: %d %v, want 403 acl_denied", code, b)
	}
	if code, b := f.call(t, bAcmeOp, "POST", "/v1/_authgate/staff/invites", `{"groups":["plain"]}`); code != http.StatusCreated {
		t.Errorf("an invite into a group no exemption names: %d %v", code, b)
	}
	// An admin, whom the tenant's lock does not bind, may issue it.
	if code, b := f.call(t, bAdmin, "POST", "/v1/_authgate/staff/invites", `{"tenant":"acme","groups":["readers"]}`); code != http.StatusCreated {
		t.Errorf("an admin invites into readers: %d %v", code, b)
	}
}

// An exemption, or the lock on its list, may appear between an invite's issue
// and its redemption. The redemption has no operator behind it, so it treats
// the join as a sync does: a locked list keeps the user out of the group, the
// rest of the redemption goes on, and the keep-out is audited.
func TestAuthgateInvite_RedemptionLeavesTheUserOutOfAGroupMadeExemptAfterIssue(t *testing.T) {
	f := lockedExemptionGateFixture(t, false)
	inv := f.inviteCode(t, bAcmeOp, "staff", `{"groups":["readers","plain"]}`)
	f.bindLockedExemption(t)
	b := f.redeemed(t, "staff", "bob@example.com", inv)
	_, subject := b.me()
	if subject == "" {
		t.Fatal("no subject after the redemption")
	}
	groups, err := f.st.GroupsOfSubject(context.Background(), "acme", subject)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(groups, "readers") || !slices.Contains(groups, "plain") {
		t.Errorf("groups after the redemption: %v, want plain and not readers", groups)
	}
	if !f.auditHas(func(ev audit.Event) bool {
		return ev.Action == "auth_join_kept_out_locked" && ev.TargetSubject == subject && ev.TargetName == "def:acl/admin-deny"
	}) {
		t.Errorf("no auth_join_kept_out_locked audit for the redemption; got %v", f.audit.actions())
	}
}

func (f *gateFixture) auditHas(match func(audit.Event) bool) bool {
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	return slices.ContainsFunc(f.audit.evs, match)
}

// A group provisioned by an identity provider's sync is named by what the
// provider asserts, so a user who can sway the provider could claim the name
// an exemption lists before any group holds it, and be exempt. The sync never
// provisions such a group, locked list or not, and never joins the user to it.
func TestAuthGateSync_NeverProvisionsAGroupAnExemptionNames(t *testing.T) {
	srv, call, st := exemptionServer(t, nil)
	ctx := context.Background()
	sink := &lockedSink{}
	srv.SetTokenAudit(sink)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	// Written to the store directly: the route refuses an exemption naming
	// no group, but a binding written before that rule (or restored) holds one.
	if _, err := st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "restricted", SubjectKind: "tenant",
		ExceptGroups: []string{"idp-claimed"}}); err != nil {
		t.Fatal(err)
	}
	gate := config.AuthGate{Name: "okta", Identity: &config.AuthIdentityMap{SyncGroups: true, Trusted: true, GroupsProvision: true}}
	added, _, err := srv.syncGroups(ctx, gate, "acme", "victim", []string{"idp-claimed", "idp-other"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GroupGet(ctx, "acme", "idp-claimed"); !isNotFound(err) {
		t.Errorf("the sync provisioned the exempt name idp-claimed (err %v)", err)
	}
	groups, _ := st.GroupsOfSubject(ctx, "acme", "victim")
	if strings.Join(groups, ",") != "idp-other" || strings.Join(added, ",") != "idp-other" {
		t.Errorf("victim's groups: %v (added %v), want idp-other only", groups, added)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if !slices.ContainsFunc(sink.events, func(ev audit.Event) bool {
		return ev.Action == "auth_exempt_group_not_provisioned" && ev.TargetSubject == "victim" && ev.TargetName == "group:idp-claimed"
	}) {
		t.Error("no auth_exempt_group_not_provisioned audit for the group the sync left unmade")
	}
}

// An exemption names a group that must exist when the binding is written
// (stored or config-declared): a name no group holds exempts nobody today and
// whoever creates the group first decides who is exempt.
func TestACLBinding_CreateRefusesAnExemptionNamingNoGroup(t *testing.T) {
	_, call, _ := exemptionServer(t, func(c *config.Config) {
		c.ResolvedACL = &authz.Static{ACLs: map[string]authz.ACL{}, Groups: []authz.StaticGroup{{Tenant: "acme", Name: "yaml-readers"}}}
	})
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"readers"}`)
	code, body := call(operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"restricted","subject_kind":"tenant","except_groups":["readers","ghost"]}`)
	if code != http.StatusBadRequest || !strings.Contains(body, `"except_group_not_found"`) || !strings.Contains(body, "ghost") {
		t.Errorf("an exemption naming no group: %d %s, want 400 except_group_not_found naming ghost", code, body)
	}
	mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"restricted","subject_kind":"tenant","except_groups":["readers","yaml-readers"]}`)
}

// A group an exemption names may be deleted: its members go with it, and the
// name then exempts nobody. Whoever recreates it adds members only through the
// join lock, so a recreate by a caller without the retire right restores no
// exemption.
func TestACLGroup_RecreatingADeletedExemptGroupStillAsksToRetireTheList(t *testing.T) {
	_, call, st := joinFixture(t)
	mustCall(t, call, legacyAdminBearer, "POST", "/v1/_groups/readers/members?tenant=acme", `{"kind":"user","id":"victim"}`)
	mustCall(t, call, legacyAdminBearer, "DELETE", "/v1/_groups/readers?tenant=acme", "")
	mustCall(t, call, delegateBearer, "POST", "/v1/_groups", `{"name":"readers"}`)
	if code, body := call(delegateBearer, "POST", "/v1/_groups/readers/members", `{"kind":"user","id":"victim"}`); code != http.StatusForbidden || !strings.Contains(body, `"acl_denied"`) {
		t.Errorf("delegate adds victim to the recreated exempt group: %d %s, want 403 acl_denied", code, body)
	}
	if groups, _ := st.GroupsOfSubject(context.Background(), "acme", "victim"); len(groups) != 0 {
		t.Errorf("victim's groups after the recreate: %v, want none", groups)
	}
}

// Explain shows a member its own decision but not the groups that would lift
// a deny: those name who may read what the member may not, and the list-read
// gate keeps them, as it keeps the dangling-name note.
func TestAuthzExplain_HidesExemptionGroupsFromACallerWhoMayNotReadLists(t *testing.T) {
	_, call, _ := exemptionServer(t, nil)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	for _, g := range []string{"readers", "auditors"} {
		mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"`+g+`"}`)
	}
	mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"restricted","subject_kind":"tenant","except_groups":["auditors"]}`)
	ask := `{"action":{"name":"invoke"},"resource":{"type":"tool","id":"Bash"}}`
	// alice is bound (not exempt) and denied: the decision stands, the
	// exemption's group names do not show.
	body := mustCall(t, call, aliceBearer, "POST", "/v1/_authz/explain", ask)
	if !strings.Contains(body, `"outcome":"deny"`) || strings.Contains(body, "except_groups") || strings.Contains(body, "auditors") {
		t.Errorf("explain for a bound member: %s", body)
	}
	// alice joins auditors: allowed now, and still no names.
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups/auditors/members", `{"kind":"user","id":"alice"}`)
	body = mustCall(t, call, aliceBearer, "POST", "/v1/_authz/explain", ask)
	if strings.Contains(body, `"outcome":"deny"`) || strings.Contains(body, "exempted_bindings") || strings.Contains(body, "except_groups") {
		t.Errorf("explain for an exempt member: %s", body)
	}
	// The operator explaining alice passes the list-read gate and sees both.
	body = mustCall(t, call, operatorBearer, "POST", "/v1/_authz/explain", `{"subject":{"id":"alice"},"action":{"name":"invoke"},"resource":{"type":"tool","id":"Bash"}}`)
	if !strings.Contains(body, `"exempted_bindings":[{"binding":{`) || !strings.Contains(body, `"except_groups":["auditors"]`) {
		t.Errorf("explain of alice for the operator: %s", body)
	}
}

// A stored binding that exempts a group every new user joins exempts every
// user a gate provisions: the write goes ahead (a deployment may mean it) and
// is audited as the yaml load warns.
func TestACLBinding_CreateExemptingAFloorGroupIsAudited(t *testing.T) {
	srv, call, _ := exemptionServer(t, nil)
	sink := &lockedSink{}
	srv.SetTokenAudit(sink)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	for _, g := range []string{"everyone", "readers"} {
		mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"`+g+`"}`)
	}
	mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"restricted","subject_kind":"tenant","except_groups":["readers"]}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"restricted","subject_kind":"tenant","except_groups":["everyone"]}`)
	sink.mu.Lock()
	defer sink.mu.Unlock()
	var floor []audit.Event
	for _, ev := range sink.events {
		if ev.Action == "binding_exempts_floor_group" {
			floor = append(floor, ev)
		}
	}
	if len(floor) != 1 || !strings.Contains(floor[0].AuthReason, "everyone") || floor[0].TargetName != "def:acl/restricted" {
		t.Errorf("binding_exempts_floor_group events: %+v, want one naming everyone", floor)
	}
}
