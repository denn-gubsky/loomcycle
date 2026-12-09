package http

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC HT P1: except_groups on a binding — the writes that hold it to a list
// that only denies (D2), the joins that ask like lifting the list (D3), and
// explain / simulate.

const (
	restrictedRules = `[{"effect":"deny","actions":["invoke"],"resources":["tool:Bash"]}]`
	mixedRules      = `[{"effect":"deny","actions":["invoke"],"resources":["tool:Bash"]},{"effect":"allow","actions":["invoke"],"resources":["tool:Read"]}]`
)

type exemptCaller func(bearer, method, path, body string) (int, string)

func exemptionServer(t *testing.T, edit func(*config.Config)) (*Server, exemptCaller, store.Store) {
	t.Helper()
	srv, ts, st := aclMgmtServerWith(t, authz.ModeCompat, edit)
	addDelegateOperator(t, st)
	return srv, func(bearer, method, path, body string) (int, string) {
		return bearerCall(t, ts, bearer, method, path, body)
	}, st
}

func mustCall(t *testing.T, call exemptCaller, bearer, method, path, body string) string {
	t.Helper()
	code, out := call(bearer, method, path, body)
	if code >= 300 {
		t.Fatalf("%s %s: %d %s", method, path, code, out)
	}
	return out
}

func TestACLBinding_CreateRefusesAnExemptionItCannotHonour(t *testing.T) {
	_, call, _ := exemptionServer(t, nil)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"mixed","rules":`+mixedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"readers"}`)
	many := `["g1","g2","g3","g4","g5","g6","g7","g8","g9","g10","g11","g12","g13","g14","g15","g16","g17"]`
	for name, c := range map[string]struct{ body, code string }{
		"a user binding":     {`{"acl":"restricted","subject_kind":"user","subject_id":"alice","except_groups":["readers"]}`, "acl_binding_invalid"},
		"a token binding":    {`{"acl":"restricted","subject_kind":"token","subject_id":"def_alice","except_groups":["readers"]}`, "acl_binding_invalid"},
		"seventeen names":    {`{"acl":"restricted","subject_kind":"tenant","except_groups":` + many + `}`, "acl_binding_invalid"},
		"an invalid name":    {`{"acl":"restricted","subject_kind":"tenant","except_groups":["not a name"]}`, "acl_binding_invalid"},
		"a list that allows": {`{"acl":"mixed","subject_kind":"tenant","except_groups":["readers"]}`, "exemption_on_allow_list"},
	} {
		if code, body := call(operatorBearer, "POST", "/v1/_aclbinding", c.body); code != 400 || !strings.Contains(body, `"`+c.code+`"`) {
			t.Errorf("%s: %d %s, want 400 %s", name, code, body, c.code)
		}
	}
	// Accepted on a deny-only list; a binding with no exemption carries no
	// except_groups on the wire.
	body := mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"restricted","subject_kind":"tenant","except_groups":["readers"]}`)
	if !strings.Contains(body, `"except_groups":["readers"]`) {
		t.Errorf("created: %s", body)
	}
	body = mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"mixed","subject_kind":"group","subject_id":"staff"}`)
	if strings.Contains(body, "except_groups") {
		t.Errorf("a binding with no exemption: %s", body)
	}
	body = mustCall(t, call, operatorBearer, "GET", "/v1/_aclbinding", "")
	if strings.Count(body, "except_groups") != 1 {
		t.Errorf("list: %s, want except_groups on the exempting binding only", body)
	}
}

// A config-declared list resolves before any stored one, so a stored binding
// of a yaml list that allows is refused an exemption too.
func TestACLBinding_AConfigListThatAllowsTakesNoExemption(t *testing.T) {
	_, call, _ := exemptionServer(t, func(c *config.Config) {
		c.ResolvedACL = &authz.Static{ACLs: map[string]authz.ACL{"corp-mixed": {Name: "corp-mixed", Rules: []authz.Rule{
			{Effect: authz.Allow, Actions: []string{"invoke"}, Resources: []string{"tool:Read"}},
		}}}}
	})
	code, body := call(operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"corp-mixed","subject_kind":"tenant","except_groups":["readers"]}`)
	if code != 400 || !strings.Contains(body, `"exemption_on_allow_list"`) {
		t.Errorf("an exemption on a yaml list that allows: %d %s, want 400 exemption_on_allow_list", code, body)
	}
}

func TestACLDef_AListBoundWithAnExemptionGainsNoAllow(t *testing.T) {
	_, call, _ := exemptionServer(t, nil)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"readers"}`)
	created := mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"restricted","subject_kind":"tenant","except_groups":["readers"]}`)
	for _, op := range []string{"create", "update", "put"} {
		code, body := call(operatorBearer, "POST", "/v1/_acldef", `{"op":"`+op+`","name":"restricted","rules":`+mixedRules+`}`)
		if code != 409 || !strings.Contains(body, `"list_has_exemptions"`) {
			t.Errorf("%s with an allow: %d %s, want 409 list_has_exemptions", op, code, body)
		}
	}
	// Deny rules may still change.
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"update","name":"restricted","rules":[{"effect":"deny","actions":["invoke"],"resources":["tool:Write"]}]}`)
	// With the exempting binding retired, the allow is accepted.
	id, _ := jsonField(t, created, "binding_id").(string)
	mustCall(t, call, operatorBearer, "DELETE", "/v1/_aclbinding/"+id, "")
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"update","name":"restricted","rules":`+mixedRules+`}`)
}

// A yaml binding with an exemption that names a list only the store has
// holds the stored list to deny rules as a stored binding does.
func TestACLDef_AYamlExemptionHoldsAStoredListToDenies(t *testing.T) {
	_, call, _ := exemptionServer(t, func(c *config.Config) {
		c.ResolvedACL = &authz.Static{ACLs: map[string]authz.ACL{}, Bindings: []authz.StaticBinding{{Tenant: "acme",
			Binding: authz.Binding{ACL: "stored-only", SubjectKind: authz.SubjectTenant, ExceptGroups: []string{"readers"}}}}}
	})
	code, body := call(operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"stored-only","rules":`+mixedRules+`}`)
	if code != 409 || !strings.Contains(body, `"list_has_exemptions"`) || !strings.Contains(body, "config") {
		t.Errorf("create with an allow under a yaml exemption: %d %s, want 409 list_has_exemptions naming config", code, body)
	}
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"stored-only","rules":`+restrictedRules+`}`)
}

// A shared-tenant list is reached by every tenant's bindings: an admin's
// write of it is held to an exemption in any tenant.
func TestACLDef_ASharedListBoundWithAnExemptionInATenantGainsNoAllow(t *testing.T) {
	const rootBearer = "lct_root"
	_, call, _ := exemptionServer(t, func(c *config.Config) {
		c.ResolvedPrincipals = []auth.DeclaredPrincipal{{Secret: rootBearer, Principal: auth.Principal{Subject: "root", Scopes: []string{auth.ScopeAdmin}}}}
	})
	mustCall(t, call, rootBearer, "POST", "/v1/_acldef", `{"op":"create","name":"shared-deny","rules":`+restrictedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"readers"}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_aclbinding", `{"acl":"shared-deny","subject_kind":"tenant","except_groups":["readers"]}`)
	code, body := call(rootBearer, "POST", "/v1/_acldef", `{"op":"update","name":"shared-deny","rules":`+mixedRules+`}`)
	if code != 409 || !strings.Contains(body, `"list_has_exemptions"`) {
		t.Errorf("an admin gives the shared list an allow: %d %s, want 409 list_has_exemptions", code, body)
	}
}

// joinFixture: the lock list admin-deny (deny-only, it denies retiring
// itself) bound to the delegate, and bound tenant-wide except group readers,
// which contains group team. Group plain carries nothing.
func joinFixture(t *testing.T) (*Server, exemptCaller, store.Store) {
	t.Helper()
	srv, call, st := exemptionServer(t, nil)
	admin := func(method, path, body string) {
		t.Helper()
		mustCall(t, call, legacyAdminBearer, method, path+"?tenant=acme", body)
	}
	admin("POST", "/v1/_acldef", `{"op":"create","name":"admin-deny","rules":`+adminLockRules+`}`)
	for _, g := range []string{"readers", "team", "plain", "outsiders"} {
		admin("POST", "/v1/_groups", `{"name":"`+g+`"}`)
	}
	admin("POST", "/v1/_groups/readers/members", `{"kind":"group","id":"team"}`)
	for _, u := range []string{"delegate", "victim"} {
		admin("POST", "/v1/_users", `{"subject":"`+u+`"}`)
	}
	admin("POST", "/v1/_aclbinding", `{"acl":"admin-deny","subject_kind":"user","subject_id":"delegate"}`)
	admin("POST", "/v1/_aclbinding", `{"acl":"admin-deny","subject_kind":"tenant","except_groups":["readers"]}`)
	return srv, call, st
}

func TestACLGroup_JoiningAnExemptGroupAsksToRetireTheList(t *testing.T) {
	_, call, st := joinFixture(t)
	for name, c := range map[string]struct{ group, body string }{
		"a user into the exempt group":        {"readers", `{"kind":"user","id":"victim"}`},
		"a user into a group nested under it": {"team", `{"kind":"user","id":"victim"}`},
		"a group into the exempt group":       {"readers", `{"kind":"group","id":"outsiders"}`},
	} {
		if code, body := call(delegateBearer, "POST", "/v1/_groups/"+c.group+"/members", c.body); code != 403 || !strings.Contains(body, `"acl_denied"`) {
			t.Errorf("delegate adds %s: %d %s, want 403 acl_denied", name, code, body)
		}
	}
	if groups, _ := st.GroupsOfSubject(context.Background(), "acme", "victim"); len(groups) != 0 {
		t.Errorf("victim's groups after the refusals: %v", groups)
	}
	// A tenant-wide lock binds the tenant's operators as well, so ops (not
	// in readers) is refused too. A group no exemption names is not locked,
	// and an admin, whom the tenant's lock does not bind, may add.
	if code, body := call(operatorBearer, "POST", "/v1/_groups/readers/members", `{"kind":"user","id":"victim"}`); code != 403 {
		t.Errorf("an operator under the tenant-wide lock adds to readers: %d %s, want 403", code, body)
	}
	mustCall(t, call, delegateBearer, "POST", "/v1/_groups/plain/members", `{"kind":"user","id":"victim"}`)
	mustCall(t, call, legacyAdminBearer, "POST", "/v1/_groups/readers/members?tenant=acme", `{"kind":"user","id":"victim"}`)
}

// Handing an exempt group to an identity provider lets its sync add members:
// it asks as a join does.
func TestACLGroup_HandingAnExemptGroupToAnIdentityProviderAsksToRetireTheList(t *testing.T) {
	_, call, _ := joinFixture(t)
	if code, body := call(delegateBearer, "POST", "/v1/_groups", `{"name":"team","external_id":"okta:team"}`); code != 403 || !strings.Contains(body, `"acl_denied"`) {
		t.Errorf("delegate hands the nested exempt group to an IdP: %d %s, want 403 acl_denied", code, body)
	}
	mustCall(t, call, delegateBearer, "POST", "/v1/_groups", `{"name":"plain","external_id":"okta:plain"}`)
}

// An identity provider's sync has no operator behind it: it leaves a user out
// of a group an exemption from a LOCKED list names (as a removal keeps a
// locked membership in), and adds one whose list nobody locked.
func TestAuthGateSync_LeavesAUserOutOfAGroupExemptFromALockedList(t *testing.T) {
	srv, call, st := joinFixture(t)
	ctx := context.Background()
	sink := &lockedSink{}
	srv.SetTokenAudit(sink)
	mustCall(t, call, legacyAdminBearer, "POST", "/v1/_acldef?tenant=acme", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	for _, g := range []store.GroupRow{
		{TenantID: "acme", Name: "idp-readers", ExternalID: "okta:idp-readers"},
		{TenantID: "acme", Name: "idp-open", ExternalID: "okta:idp-open"},
	} {
		if _, err := st.GroupPut(ctx, g); err != nil {
			t.Fatal(err)
		}
	}
	mustCall(t, call, legacyAdminBearer, "POST", "/v1/_groups/readers/members?tenant=acme", `{"kind":"group","id":"idp-readers"}`)
	mustCall(t, call, legacyAdminBearer, "POST", "/v1/_aclbinding?tenant=acme", `{"acl":"restricted","subject_kind":"tenant","except_groups":["idp-open"]}`)
	gate := config.AuthGate{Name: "okta", Identity: &config.AuthIdentityMap{SyncGroups: true, Trusted: true}}
	added, _, err := srv.syncGroups(ctx, gate, "acme", "victim", []string{"idp-readers", "idp-open"})
	if err != nil {
		t.Fatal(err)
	}
	groups, _ := st.GroupsOfSubject(ctx, "acme", "victim")
	if strings.Join(groups, ",") != "idp-open" || strings.Join(added, ",") != "idp-open" {
		t.Errorf("victim's groups after a sync asserting both: %v (added %v), want idp-open only", groups, added)
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	found := false
	for _, ev := range sink.events {
		found = found || (ev.Action == "auth_join_kept_out_locked" && ev.TargetSubject == "victim" && ev.TargetName == "def:acl/admin-deny")
	}
	if !found {
		t.Error("no auth_join_kept_out_locked audit for the join the sync left out")
	}
}

func TestAuthzExplain_ShowsTheBindingAnExemptionSkipped(t *testing.T) {
	_, call, st := exemptionServer(t, nil)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"readers"}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups/readers/members", `{"kind":"user","id":"alice"}`)
	// A dangling name (here ghost) is refused on the route; a binding written
	// before that rule, or whose group was deleted since, still holds one.
	if _, err := st.AclBindingPut(context.Background(), store.AclBindingRow{TenantID: "acme", ACLName: "restricted", SubjectKind: "tenant",
		ExceptGroups: []string{"readers", "ghost"}}); err != nil {
		t.Fatal(err)
	}
	ask := `{"action":{"name":"invoke"},"resource":{"type":"tool","id":"Bash"}`
	// alice is exempt: not denied, and she, who may not read lists, sees
	// neither the exemption nor the dangling note.
	body := mustCall(t, call, aliceBearer, "POST", "/v1/_authz/explain", ask+`}`)
	if strings.Contains(body, `"outcome":"deny"`) || strings.Contains(body, "exempted_bindings") || strings.Contains(body, "dangling_exemptions") {
		t.Errorf("explain for an exempt member: %s", body)
	}
	// The operator explaining alice sees the binding skipped, naming readers.
	body = mustCall(t, call, operatorBearer, "POST", "/v1/_authz/explain", `{"subject":{"id":"alice"},`+ask[1:]+`}`)
	if !strings.Contains(body, `"exempted_bindings":[{"binding":{`) || !strings.Contains(body, `"group":"readers"`) || strings.Contains(body, `"outcome":"deny"`) {
		t.Errorf("explain of alice for the operator: %s", body)
	}
	// The operator is not exempt: denied, and the dangling name is flagged.
	body = mustCall(t, call, operatorBearer, "POST", "/v1/_authz/explain", ask+`}`)
	if !strings.Contains(body, `"outcome":"deny"`) || strings.Contains(body, "exempted_bindings") ||
		!strings.Contains(body, `"dangling_exemptions":[{"acl":"restricted","binding_id":"`) || !strings.Contains(body, `"group":"ghost"`) {
		t.Errorf("explain for the operator: %s", body)
	}
}

func TestAuthzSimulate_TakesADraftExemptionHeldToTheWriteRules(t *testing.T) {
	_, call, _ := exemptionServer(t, nil)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"restricted","rules":`+restrictedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_acldef", `{"op":"create","name":"mixed","rules":`+mixedRules+`}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups", `{"name":"readers"}`)
	mustCall(t, call, operatorBearer, "POST", "/v1/_groups/readers/members", `{"kind":"user","id":"alice"}`)
	req := `"requests":[{"action":{"name":"invoke"},"resource":{"type":"tool","id":"Bash"}}]`
	draft := `"bindings":[{"acl":"restricted","subject_kind":"tenant","except_groups":["readers"]}]`
	body := mustCall(t, call, operatorBearer, "POST", "/v1/_authz/simulate", `{"subject":{"id":"alice"},`+draft+`,`+req+`}`)
	if strings.Contains(body, `"outcome":"deny"`) {
		t.Errorf("alice, exempt in the draft: %s", body)
	}
	body = mustCall(t, call, operatorBearer, "POST", "/v1/_authz/simulate", `{`+draft+`,`+req+`}`)
	if !strings.Contains(body, `"with_draft":{"decision":false,"outcome":"deny"`) {
		t.Errorf("the operator, not exempt in the draft: %s", body)
	}
	code, body := call(operatorBearer, "POST", "/v1/_authz/simulate", `{"bindings":[{"acl":"mixed","subject_kind":"tenant","except_groups":["readers"]}],`+req+`}`)
	if code != 400 || !strings.Contains(body, `"exemption_on_allow_list"`) {
		t.Errorf("a draft exemption on a list that allows: %d %s", code, body)
	}
	code, body = call(operatorBearer, "POST", "/v1/_authz/simulate", `{"acls":[{"name":"restricted","rules":`+mixedRules+`}],`+draft+`,`+req+`}`)
	if code != 400 || !strings.Contains(body, `"exemption_on_allow_list"`) {
		t.Errorf("a draft exemption on a draft list that allows: %d %s", code, body)
	}
	code, body = call(operatorBearer, "POST", "/v1/_authz/simulate", `{"bindings":[{"acl":"restricted","subject_kind":"user","subject_id":"alice","except_groups":["readers"]}],`+req+`}`)
	if code != 400 || !strings.Contains(body, `"acl_binding_invalid"`) {
		t.Errorf("a draft exemption on a user binding: %d %s", code, body)
	}
}

// A SCIM group push runs the gate's group sync for each member: a group an
// exemption from a locked list names is left out the same way, one whose
// list nobody locked is joined, and a group no one made under a name an
// exemption lists is never provisioned.
func TestSCIM_AGroupPushLeavesAUserOutOfAGroupExemptFromALockedList(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	ctx := context.Background()
	for name, rules := range map[string]string{"admin-deny": adminLockRules, "restricted": restrictedRules} {
		if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: name, Rules: json.RawMessage(rules)}); err != nil {
			t.Fatal(err)
		}
	}
	for _, g := range []string{"sales-emea", "sales-apac"} {
		if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: g, ExternalID: "okta:" + g}); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range []struct{ list, group string }{{"admin-deny", "sales-emea"}, {"restricted", "sales-apac"}, {"restricted", "sales-latam"}} {
		if _, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: b.list, SubjectKind: "tenant", ExceptGroups: []string{b.group}}); err != nil {
			t.Fatal(err)
		}
	}
	aliceID, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	for _, name := range []string{"Sales EMEA", "Sales APAC", "Sales LATAM"} {
		if code, body := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", jsonBody(t, map[string]any{"displayName": name,
			"members": []map[string]string{{"value": aliceID}}})); code != http.StatusCreated {
			t.Fatalf("create %s: %d %v", name, code, body)
		}
	}
	groups, _ := f.st.GroupsOfSubject(ctx, "acme", alice)
	if slices.Contains(groups, "sales-emea") || !slices.Contains(groups, "sales-apac") || slices.Contains(groups, "sales-latam") {
		t.Errorf("alice's groups after the pushes: %v, want sales-apac and neither sales-emea nor sales-latam", groups)
	}
	if _, err := f.st.GroupGet(ctx, "acme", "sales-latam"); !isNotFound(err) {
		t.Errorf("the push provisioned sales-latam, a name an exemption lists (err %v)", err)
	}
}

// aboveFloor needs nothing for exemptions: a group an exemption names is a
// group like any other. Membership of an exempt group outside the floor puts
// a user above it (it is authority a new user lacks); an exemption naming a
// floor group exempts every new user, so a floor member stays at the floor.
func TestAboveFloor_AnExemptGroupCountsAsAnyGroupDoes(t *testing.T) {
	f := floorFixture(t)
	ctx := context.Background()
	if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: "restricted-readers"}); err != nil {
		t.Fatal(err)
	}
	for _, g := range []string{"restricted-readers", "everyone"} {
		if _, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "restricted", SubjectKind: "tenant", ExceptGroups: []string{g}}); err != nil {
			t.Fatal(err)
		}
	}
	f.floorMember(t, "fresh")
	if f.above(t, "fresh") {
		t.Error("a floor member exempt through the floor group everyone reads as above the floor")
	}
	f.floorMember(t, "reader")
	f.joinGroup(t, "restricted-readers", store.GroupMemberUser, "reader")
	if !f.above(t, "reader") {
		t.Error("a member of an exempt group outside the floor reads as at the floor")
	}
}
