package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HT P2: a password gate's manager_groups — the routes (D6), the inert
// rule (D5), the floor's tolerance (D7), invites (D8) and audit (D9).

const mgPath = "/v1/_authgate/local/users/"

// managerGroupFixture is floorFixture with the local gate listing kb-editors
// (an existing, inert group) and dossier (no such group) as manager groups.
func managerGroupFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := floorFixture(t)
	if _, err := f.st.GroupPut(context.Background(), store.GroupRow{TenantID: "acme", Name: "kb-editors"}); err != nil {
		t.Fatal(err)
	}
	setManagerGroups(f.srv, "local", "kb-editors", "dossier")
	return f
}

func setManagerGroups(s *Server, gate string, groups ...string) {
	pg := s.pwGates.p.Load()
	g := pg.byName[gate]
	g.ManagerGroups = groups
	pg.byName[gate] = g
}

func (f *gateFixture) auditOf(action string) []audit.Event {
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	var out []audit.Event
	for _, e := range f.audit.evs {
		if e.Action == action {
			out = append(out, e)
		}
	}
	return out
}

func TestAuthgateManagerGroup_ManagerAddsAndRemovesAFloorUserIdempotently(t *testing.T) {
	f := managerGroupFixture(t)
	f.floorMember(t, "alice")
	url := mgPath + "alice/groups/kb-editors?tenant=acme"
	for i, want := range []bool{true, false} {
		code, body := f.call(t, bSite, "PUT", url, "")
		if code != http.StatusOK || body["changed"] != want || body["member"] != true {
			t.Fatalf("PUT #%d: %d %v, want 200 changed=%v", i+1, code, body, want)
		}
	}
	if got := f.groupsOf(t, "alice"); !reflect.DeepEqual(got, []string{"everyone", "kb-editors", "new-users"}) {
		t.Fatalf("groups after the add: %v", got)
	}
	code, body := f.call(t, bSite, "GET", mgPath+"alice/groups?tenant=acme", "")
	if code != http.StatusOK || !reflect.DeepEqual(body["groups"], []any{"kb-editors"}) {
		t.Fatalf("GET: %d %v, want only the manager group", code, body)
	}
	for i, want := range []bool{true, false} {
		code, body := f.call(t, bSite, "DELETE", url, "")
		if code != http.StatusOK || body["changed"] != want || body["member"] != false {
			t.Fatalf("DELETE #%d: %d %v, want 200 changed=%v", i+1, code, body, want)
		}
	}
	if got := f.groupsOf(t, "alice"); !reflect.DeepEqual(got, []string{"everyone", "new-users"}) {
		t.Fatalf("groups after the removal: %v", got)
	}
	// D9: one record per change, none for the no-ops, naming the gate,
	// tenant, subject, group and the website's credential.
	for _, action := range []string{"auth_manage_group_added", "auth_manage_group_removed"} {
		evs := f.auditOf(action)
		if len(evs) != 1 {
			t.Fatalf("%s: %d records, want 1", action, len(evs))
		}
		e := evs[0]
		if e.AuthGate != "local" || e.TargetTenant != "acme" || e.TargetSubject != "alice" || e.TargetName != "kb-editors" ||
			e.ActorTenant != "site" || e.ActorSubject != "site" {
			t.Errorf("%s record: %+v", action, e)
		}
	}
}

// D9: the record carries the caller's token suffix (the test bearers above
// have none, so the principal is set directly here).
func TestAuthgateManagerGroup_AuditNamesTheCallersTokenSuffix(t *testing.T) {
	f := managerGroupFixture(t)
	f.floorMember(t, "lee")
	ctx := auth.WithPrincipal(context.Background(), auth.Principal{TenantID: "site", Subject: "site",
		Scopes: []string{auth.ScopeAuthManage}, TokenSuffix: "abc123"})
	req := httptest.NewRequest("PUT", mgPath+"lee/groups/kb-editors?tenant=acme", nil).WithContext(ctx)
	req.SetPathValue("gate", "local")
	req.SetPathValue("subject", "lee")
	req.SetPathValue("group", "kb-editors")
	rec := httptest.NewRecorder()
	f.srv.handleAuthgateUserGroupAdd(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	evs := f.auditOf("auth_manage_group_added")
	if len(evs) != 1 || evs[0].ActorTokenSuffix != "abc123" {
		t.Fatalf("records = %+v, want one naming token suffix abc123", evs)
	}
}

// A tenant operator and an admin use the same routes; a tenant operator is
// held to its own tenant, as on every gate route.
func TestAuthgateManagerGroup_OperatorsUseTheRoutesInTheirTenant(t *testing.T) {
	f := managerGroupFixture(t)
	f.floorMember(t, "bob")
	if code, body := f.call(t, bAcmeOp, "PUT", mgPath+"bob/groups/kb-editors", ""); code != http.StatusOK || body["changed"] != true {
		t.Fatalf("tenant operator: %d %v", code, body)
	}
	if code, body := f.call(t, bAdmin, "DELETE", mgPath+"bob/groups/kb-editors?tenant=acme", ""); code != http.StatusOK || body["changed"] != true {
		t.Fatalf("admin: %d %v", code, body)
	}
	if code, body := f.call(t, bOtherOp, "PUT", mgPath+"bob/groups/kb-editors?tenant=acme", ""); code != http.StatusForbidden || body["code"] != "tenant_mismatch" {
		t.Fatalf("another tenant's operator: %d %v", code, body)
	}
}

func TestAuthgateManagerGroup_RefusesWhatTheGateDoesNotList(t *testing.T) {
	f := managerGroupFixture(t)
	f.floorMember(t, "carol")
	for _, bearer := range []string{bSite, bAcmeOp, bAdmin} {
		if code, body := f.call(t, bearer, "PUT", mgPath+"carol/groups/staff?tenant=acme", ""); code != http.StatusForbidden || body["code"] != "beyond_floor" {
			t.Errorf("%s, a group the gate does not list: %d %v, want 403 beyond_floor", bearer, code, body)
		}
	}
	// Listed on another gate is not listed on this one.
	setManagerGroups(f.srv, "staff", "staff")
	if code, body := f.call(t, bSite, "PUT", mgPath+"carol/groups/staff?tenant=acme", ""); code != http.StatusForbidden || body["code"] != "beyond_floor" {
		t.Errorf("another gate's manager group: %d %v", code, body)
	}
	if code, body := f.call(t, bSite, "PUT", mgPath+"carol/groups/dossier?tenant=acme", ""); code != http.StatusNotFound || body["code"] != "group_not_found" {
		t.Errorf("a listed group that does not exist: %d %v, want 404 group_not_found", code, body)
	}
	if code, body := f.call(t, bSite, "PUT", mgPath+"nobody/groups/kb-editors?tenant=acme", ""); code != http.StatusNotFound || body["code"] != "user_not_found" {
		t.Errorf("no such user: %d %v, want 404 user_not_found", code, body)
	}
	if got := f.groupsOf(t, "carol"); len(got) != 2 {
		t.Errorf("carol's groups changed: %v", got)
	}
}

// D5: a manager group that carries a binding, nests either way or is synced
// from a provider is refused at every grant and removal, for every caller.
func TestAuthgateManagerGroup_RefusesAGroupThatIsNotInert(t *testing.T) {
	ctx := context.Background()
	for name, spoil := range map[string]func(f *gateFixture){
		"bound": func(f *gateFixture) { f.bind(t, string(authz.SubjectGroup), "kb-editors") },
		"with a member group": func(f *gateFixture) {
			f.joinGroup(t, "kb-editors", store.GroupMemberGroup, "staff")
		},
		"inside a group": func(f *gateFixture) {
			f.joinGroup(t, "staff", store.GroupMemberGroup, "kb-editors")
		},
		"synced": func(f *gateFixture) {
			if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: "kb-editors", ExternalID: "okta:kb-editors"}); err != nil {
				t.Fatal(err)
			}
		},
	} {
		f := managerGroupFixture(t)
		f.floorMember(t, "dave")
		spoil(f)
		for _, method := range []string{"PUT", "DELETE"} {
			for _, bearer := range []string{bSite, bAdmin} {
				code, body := f.call(t, bearer, method, mgPath+"dave/groups/kb-editors?tenant=acme", "")
				if code != http.StatusConflict || body["code"] != "manager_group_not_inert" {
					t.Errorf("%s: %s as %s: %d %v, want 409 manager_group_not_inert", name, method, bearer, code, body)
				}
			}
		}
		if got := f.srv.ManagerGroupViolations(ctx); len(got) != 1 || !strings.Contains(got[0], `group "kb-editors"`) {
			t.Errorf("%s: boot violations = %q", name, got)
		}
	}
}

func TestAuthgateManagerGroup_ManagerIsHeldToAUserAtTheFloor(t *testing.T) {
	f := managerGroupFixture(t)
	f.floorMember(t, "erin")
	f.joinGroup(t, "staff", store.GroupMemberUser, "erin")
	if code, body := f.call(t, bSite, "PUT", mgPath+"erin/groups/kb-editors?tenant=acme", ""); code != http.StatusForbidden || body["code"] != "target_beyond_floor" {
		t.Fatalf("manager on a user above the floor: %d %v, want 403 target_beyond_floor", code, body)
	}
	if code, _ := f.call(t, bAcmeOp, "PUT", mgPath+"erin/groups/kb-editors", ""); code != http.StatusOK {
		t.Fatalf("a tenant operator is not held to the floor: %d", code)
	}
}

// D7: a manager group is no authority, so a user whose only extra group is
// one stays at the floor — on its gate's routes and on the gate-less
// /v1/_users ones (every gate's manager groups) — but a binding on it still
// counts, so a group that is not inert gives no cover.
func TestAboveFloor_ToleratesAManagerGroupMembershipOnly(t *testing.T) {
	f := managerGroupFixture(t)
	f.floorMember(t, "fay")
	f.joinGroup(t, "kb-editors", store.GroupMemberUser, "fay")
	ctx := context.Background()
	pg := f.srv.pwGates.p.Load()
	local, staff := pg.byName["local"], pg.byName["staff"]
	for name, c := range map[string]struct {
		g    *PasswordGateSettings
		want bool
	}{
		"its gate":       {&local, false},
		"no gate":        {nil, false},
		"another gate's": {&staff, true},
	} {
		got, _, err := f.srv.aboveFloor(ctx, "acme", "fay", c.g)
		if err != nil || got != c.want {
			t.Errorf("%s: above = %v (%v), want %v", name, got, err, c.want)
		}
	}
	f.bind(t, string(authz.SubjectGroup), "kb-editors")
	if !f.above(t, "fay") {
		t.Error("a binding on a manager group does not count")
	}
}

// The website can always undo what it gave: block, reset and delete a user
// whose only extra group is a manager group.
func TestAuthgateManagerGroup_ManagerStillManagesAUserItGaveTheGroup(t *testing.T) {
	f := managerGroupFixture(t)
	f.floorMember(t, "gus")
	f.addLogin(t, "acme", "gus", "local", "gus@example.com")
	if code, body := f.call(t, bSite, "PUT", mgPath+"gus/groups/kb-editors?tenant=acme", ""); code != http.StatusOK {
		t.Fatalf("add: %d %v", code, body)
	}
	if code, body := f.call(t, bSite, "POST", "/v1/_authgate/local/resets", `{"tenant":"acme","subject":"gus"}`); code != http.StatusCreated {
		t.Fatalf("reset: %d %v", code, body)
	}
	if code, body := f.call(t, bSite, "PATCH", "/v1/_users/gus?tenant=acme", `{"status":"disabled"}`); code != http.StatusOK {
		t.Fatalf("block: %d %v", code, body)
	}
	if code, body := f.call(t, bSite, "DELETE", "/v1/_users/gus?tenant=acme", ""); code >= 300 {
		t.Fatalf("delete: %d %v", code, body)
	}
}

// RFC HT D3 names the gate route as the sanctioned way into an exempt group:
// a manager adds a user to the group a tenant-wide deny exempts.
func TestAuthgateManagerGroup_JoinsAGroupAnExemptionNames(t *testing.T) {
	f := managerGroupFixture(t)
	ctx := context.Background()
	if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "restricted", Rules: []byte(`[{"effect":"deny","actions":["read"],"resources":["document:tenant:/kb/restricted/**"]}]`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "restricted", SubjectKind: string(authz.SubjectTenant), ExceptGroups: []string{"kb-editors"}}); err != nil {
		t.Fatal(err)
	}
	f.floorMember(t, "hal")
	if code, body := f.call(t, bSite, "PUT", mgPath+"hal/groups/kb-editors?tenant=acme", ""); code != http.StatusOK || body["changed"] != true {
		t.Fatalf("join an exempt manager group: %d %v", code, body)
	}
}

// D5, the writes: while a group is a manager group, nothing may bind it,
// nest it either way or hand it to an identity provider.
func TestACL_RefusesWritesThatWouldEndAManagerGroupsInertness(t *testing.T) {
	f := managerGroupFixture(t)
	for name, c := range map[string]struct{ path, body string }{
		"a binding on it":        {"/v1/_aclbinding?tenant=acme", `{"acl":"ops","subject_kind":"group","subject_id":"kb-editors"}`},
		"an external_id":         {"/v1/_groups?tenant=acme", `{"name":"kb-editors","external_id":"okta:kb-editors"}`},
		"a member group":         {"/v1/_groups/kb-editors/members?tenant=acme", `{"kind":"group","id":"staff"}`},
		"nesting it in a group":  {"/v1/_groups/staff/members?tenant=acme", `{"kind":"group","id":"kb-editors"}`},
		"a listed missing group": {"/v1/_aclbinding?tenant=acme", `{"acl":"ops","subject_kind":"group","subject_id":"dossier"}`},
	} {
		code, body := f.call(t, bAdmin, "POST", c.path, c.body)
		if code != http.StatusConflict || body["code"] != "group_is_manager_group" {
			t.Errorf("%s: %d %v, want 409 group_is_manager_group", name, code, body)
		}
	}
	if why, err := f.srv.managerGroupViolation(context.Background(), "acme", "kb-editors"); err != nil || why != "" {
		t.Fatalf("kb-editors after the refused writes: %q %v", why, err)
	}
	// A user member, and a description edit, are fine.
	if code, body := f.call(t, bAdmin, "POST", "/v1/_groups/kb-editors/members?tenant=acme", `{"kind":"user","id":"ivy"}`); code >= 300 {
		t.Errorf("a user member: %d %v", code, body)
	}
	if code, body := f.call(t, bAdmin, "POST", "/v1/_groups?tenant=acme", `{"name":"kb-editors","description":"editors"}`); code >= 300 {
		t.Errorf("a description: %d %v", code, body)
	}
}

// An identity provider's sync does not create a group of a manager group's
// name: it would arrive with an external_id.
func TestAuthGateSync_DoesNotCreateAManagerGroup(t *testing.T) {
	f := newGateFixture(t)
	setManagerGroups(f.srv, "local", "kb-editors")
	ctx := context.Background()
	m := config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto, Trusted: true, SyncGroups: true,
		GroupsClaim: "groups", GroupsProvision: true}
	if _, err := f.srv.provisionOrRefuse(ctx, identityGateCfg("google", m), assertion("2020", map[string]any{"groups": []any{"kb-editors", "support"}}), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.GroupGet(ctx, "acme", "kb-editors"); !isNotFound(err) {
		t.Errorf("the sync created the manager group: %v", err)
	}
	if _, err := f.st.GroupGet(ctx, "acme", "support"); err != nil {
		t.Errorf("the sync did not create an ordinary group: %v", err)
	}
}

// D8: a website's invite may name its gate's manager groups beside the
// floor's, and no other group; redemption checks them again.
func TestAuthgateManagerGroup_InviteNamesAManagerGroupAndRedemptionRechecks(t *testing.T) {
	f := managerGroupFixture(t)
	if code, body := f.call(t, bSite, "POST", "/v1/_authgate/local/invites", `{"tenant":"acme","groups":["staff"]}`); code != http.StatusForbidden || body["code"] != "beyond_floor" {
		t.Fatalf("an invite naming a group the gate does not list: %d %v", code, body)
	}
	inv := f.inviteCode(t, bSite, "local", `{"tenant":"acme","groups":["kb-editors"]}`)
	_, subject := f.redeemed(t, "local", "jo@example.com", inv).me()
	if got := f.groupsOf(t, subject); !reflect.DeepEqual(got, []string{"everyone", "kb-editors", "new-users"}) {
		t.Fatalf("redeemed user's groups: %v", got)
	}

	stale := f.inviteCode(t, bSite, "local", `{"tenant":"acme","groups":["kb-editors"]}`)
	f.bind(t, string(authz.SubjectGroup), "kb-editors")
	if code, body := f.call(t, bSite, "POST", "/v1/_authgate/local/invites", `{"tenant":"acme","groups":["kb-editors"]}`); code != http.StatusConflict || body["code"] != "manager_group_not_inert" {
		t.Fatalf("an invite naming a manager group that is not inert: %d %v", code, body)
	}
	code, body := f.browser(t).do("POST", "/v1/_auth/invite", jsonBody(t, map[string]string{"code": stale, "login": "kim@example.com", "password": goodPassword}))
	if code != http.StatusNotFound || body["code"] != "link_invalid" {
		t.Fatalf("redeeming an invite whose manager group is no longer inert: %d %v, want 404 link_invalid", code, body)
	}
	refused := false
	for _, e := range f.auditOf("auth_manage_refused") {
		refused = refused || (e.AuthReason == "redeem_invite" && e.TargetName == "kb-editors")
	}
	if !refused {
		t.Error("no auth_manage_refused record for the refused redemption")
	}
}

// D3 and D8: a website's invite into a manager group is authorized by the
// gate's config, as its group route is, so neither the issue nor the
// redemption asks the retire right of a locked list that exempts the group.
// A tenant operator's invite into the same group still does.
func TestAuthgateManagerGroup_ManagerInviteIntoALockedExemptGroupIsNotAskedTheRetireRight(t *testing.T) {
	f := managerGroupFixture(t)
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	ctx := context.Background()
	if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "admin-deny", Rules: json.RawMessage(adminLockRules)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "admin-deny",
		SubjectKind: string(authz.SubjectTenant), ExceptGroups: []string{"kb-editors"}}); err != nil {
		t.Fatal(err)
	}
	f.srv.aclResolver.Invalidate("acme")

	inv := f.inviteCode(t, bSite, "local", `{"tenant":"acme","groups":["kb-editors"]}`)
	_, subject := f.redeemed(t, "local", "lee@example.com", inv).me()
	if got := f.groupsOf(t, subject); !slices.Contains(got, "kb-editors") {
		t.Fatalf("redeemed user's groups: %v, want kb-editors among them", got)
	}
	if len(f.auditOf("auth_join_kept_out_locked")) != 0 {
		t.Error("the redemption kept the user out of the gate's own manager group")
	}

	if code, body := f.call(t, bAcmeOp, "POST", "/v1/_authgate/local/invites", `{"groups":["kb-editors"]}`); code != http.StatusForbidden || body["code"] != "acl_denied" {
		t.Fatalf("a tenant operator's invite into the locked exempt group: %d %v, want 403 acl_denied", code, body)
	}
}

// The groups list and get name the gates that list a group in
// manager_groups (RFC HT P3), so the Web UI can say why a binding, nesting
// or external_id on it is refused before the operator hits the 409. A group
// no gate lists carries no field.
func TestGroupList_NamesTheGatesAGroupIsManagerOf(t *testing.T) {
	f := managerGroupFixture(t)
	setManagerGroups(f.srv, "cloud", "kb-editors")
	for _, bearer := range []string{bAdmin, bAcmeOp} {
		code, body := f.call(t, bearer, "GET", "/v1/_groups?tenant=acme", "")
		if code != http.StatusOK {
			t.Fatalf("%s: list: %d %v", bearer, code, body)
		}
		got := map[string]any{}
		for _, g := range body["groups"].([]any) {
			row := g.(map[string]any)
			got[row["name"].(string)] = row["manager_of_gates"]
		}
		if want := []any{"cloud", "local"}; !reflect.DeepEqual(got["kb-editors"], want) {
			t.Errorf("%s: kb-editors manager_of_gates = %v, want %v", bearer, got["kb-editors"], want)
		}
		if _, ok := got["staff"]; !ok || got["staff"] != nil {
			t.Errorf("%s: staff listed=%v manager_of_gates = %v, want listed with none", bearer, ok, got["staff"])
		}
	}
	code, body := f.call(t, bAdmin, "GET", "/v1/_groups/kb-editors?tenant=acme", "")
	if code != http.StatusOK {
		t.Fatalf("get: %d %v", code, body)
	}
	if g := body["group"].(map[string]any); !reflect.DeepEqual(g["manager_of_gates"], []any{"cloud", "local"}) || g["name"] != "kb-editors" {
		t.Errorf("get: %v, want name kb-editors and manager_of_gates [cloud local]", g)
	}
	code, body = f.call(t, bAdmin, "GET", "/v1/_groups/staff?tenant=acme", "")
	if code != http.StatusOK {
		t.Fatalf("get staff: %d %v", code, body)
	}
	if g := body["group"].(map[string]any); g["manager_of_gates"] != nil || g["name"] != "staff" {
		t.Errorf("get staff: %v, want name staff and no manager_of_gates", g)
	}
}
