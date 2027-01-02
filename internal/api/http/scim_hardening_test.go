package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// hookStore wraps the fixture's store to count reads and to act in the
// middle of a request.
type hookStore struct {
	store.Store
	mu                sync.Mutex
	onGroupsOfSubject map[string]func() // subject → once
	failRemovalDelete bool
	failDisown        bool
	scimUserGets      atomic.Int64
	groupLists        atomic.Int64
	failIdentityOf    string // the external id whose identity cannot be read
	failGroupsOf      string // the subject whose groups cannot be read
	failGroupMembers  bool
}

func (h *hookStore) GroupMembers(ctx context.Context, tenantID, name string) ([]store.GroupMemberRow, error) {
	if h.failGroupMembers {
		return nil, errors.New("injected: reading the members failed")
	}
	return h.Store.GroupMembers(ctx, tenantID, name)
}

func (h *hookStore) UserIdentityGet(ctx context.Context, gate, issuer, externalSubject string) (store.UserIdentityRow, error) {
	if h.failIdentityOf != "" && externalSubject == h.failIdentityOf {
		return store.UserIdentityRow{}, errors.New("injected: identity read failed")
	}
	return h.Store.UserIdentityGet(ctx, gate, issuer, externalSubject)
}

func (h *hookStore) GroupsOfSubject(ctx context.Context, tenantID, subject string) ([]string, error) {
	if h.failGroupsOf != "" && subject == h.failGroupsOf {
		return nil, errors.New("injected: reading the groups failed")
	}
	h.mu.Lock()
	fn := h.onGroupsOfSubject[subject]
	delete(h.onGroupsOfSubject, subject)
	h.mu.Unlock()
	if fn != nil {
		fn()
	}
	return h.Store.GroupsOfSubject(ctx, tenantID, subject)
}

func (h *hookStore) AuthRemovalDelete(ctx context.Context, tenantID, subject string) (bool, error) {
	if h.failRemovalDelete {
		return false, errors.New("injected: removal delete failed")
	}
	return h.Store.AuthRemovalDelete(ctx, tenantID, subject)
}

func (h *hookStore) OperatorDisableUser(ctx context.Context, tenantID, subject string) (bool, error) {
	if h.failDisown {
		return false, errors.New("injected: operator disable failed")
	}
	return h.Store.OperatorDisableUser(ctx, tenantID, subject)
}

func (h *hookStore) AuthRemovalReactivate(ctx context.Context, seen store.AuthRemovalRow) (string, bool, error) {
	if h.failRemovalDelete {
		return "", false, errors.New("injected: removal delete failed")
	}
	return h.Store.AuthRemovalReactivate(ctx, seen)
}

func (h *hookStore) SCIMUserGet(ctx context.Context, gate, tenantID, scimID string) (store.SCIMUserRow, error) {
	h.scimUserGets.Add(1)
	return h.Store.SCIMUserGet(ctx, gate, tenantID, scimID)
}

func (h *hookStore) GroupList(ctx context.Context, tenantID string) ([]store.GroupRow, error) {
	h.groupLists.Add(1)
	return h.Store.GroupList(ctx, tenantID)
}

func hook(f *gateFixture) *hookStore {
	h := &hookStore{Store: f.st, onGroupsOfSubject: map[string]func(){}}
	f.srv.store = h
	return h
}

// seedOldSCIMUser makes a SCIM user the gate linked before the removal
// window, as an earlier day's sync would have.
func seedOldSCIMUser(t *testing.T, f *gateFixture, id string) string {
	t.Helper()
	ctx := context.Background()
	old := time.Now().UTC().Add(-72 * time.Hour)
	sub := "okta:" + id
	if err := f.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: sub, AccessMode: "isolated", Status: "active", CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UserIdentityCreate(ctx, store.UserIdentityRow{TenantID: "acme", Subject: sub, Gate: "okta", Issuer: "scim",
		ExternalSubject: id, CreatedAt: old}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.SCIMUserCreate(ctx, store.SCIMUserRow{Gate: "okta", TenantID: "acme", SCIMID: id, Subject: sub,
		UserName: id + "@acme.test", UserNameKey: id + "@acme.test", Attributes: `{}`, CreatedAt: old}, time.Time{}, 1<<30); err != nil {
		t.Fatal(err)
	}
	return sub
}

// A percentage removal ceiling is of the users the gate had before the
// window: users the provider creates now never raise it.
func TestSCIM_CreatesInTheWindowDoNotRaiseTheRemovalCeiling(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{authoritative: true})
	cfg := f.srv.cfg()
	for i := range cfg.ResolvedAuth.Gates {
		if cfg.ResolvedAuth.Gates[i].Name == "okta" {
			cfg.ResolvedAuth.Gates[i].SCIM.MaxSyncRemovalsPercent = 50
		}
	}
	old := []string{seedOldSCIMUser(t, f, "old1"), seedOldSCIMUser(t, f, "old2"), seedOldSCIMUser(t, f, "old3"), seedOldSCIMUser(t, f, "old4")}
	// Twenty fresh users would make a 50% ceiling 12 if they counted.
	for i := 0; i < 20; i++ {
		f.scimUser(t, bSCIMAcme, fmt.Sprintf("fresh%d@acme.test", i))
	}
	for i, sub := range old[:3] {
		want := http.StatusNoContent
		if i == 2 {
			want = http.StatusTooManyRequests // 50% of the four users before the window
		}
		if code, out := f.call(t, bSCIMAcme, "DELETE", "/scim/v2/Users/"+strings.TrimPrefix(sub, "okta:"), ""); code != want {
			t.Fatalf("removal %d = %d %v, want %d", i+1, code, out, want)
		}
	}
	if st := f.status(t, "acme", old[2]); st != "active" {
		t.Fatalf("the removal over the ceiling left the user %s", st)
	}
}

// A SCIM gate creates at most max_sync_creates users per window.
func TestSCIM_CreatesAreHeldToTheCeiling(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{})
	cfg := f.srv.cfg()
	for i := range cfg.ResolvedAuth.Gates {
		if cfg.ResolvedAuth.Gates[i].Name == "okta" {
			cfg.ResolvedAuth.Gates[i].SCIM.MaxSyncCreates = 2
		}
	}
	f.scimUser(t, bSCIMAcme, "a@acme.test")
	f.scimUser(t, bSCIMAcme, "b@acme.test")
	code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Users", jsonBody(t, map[string]any{"userName": "c@acme.test"}))
	if code != http.StatusTooManyRequests {
		t.Fatalf("a create over the ceiling = %d %v, want 429", code, out)
	}
	if rows, _, _ := f.st.SCIMUserList(context.Background(), "okta", "acme", store.SCIMFilter{UserNameKey: "c@acme.test"}, 0, 10); len(rows) != 0 {
		t.Fatalf("the refused create left a resource: %+v", rows)
	}
	// Another tenant's ceiling is its own.
	f.scimUser(t, bSCIMOther, "c@other.test")
}

// A refused status change writes none of the request's attributes.
func TestSCIM_ARefusedStatusChangeWritesNoAttribute(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{authoritative: true, maxRemovals: 1})
	ctx := context.Background()
	// A re-enable of a user an operator disabled.
	id, sub := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	disabled := "disabled"
	if err := f.st.UserUpdate(ctx, "acme", sub, store.UserPatch{Status: &disabled}); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.call(t, bSCIMAcme, "PUT", "/scim/v2/Users/"+id, `{"userName":"renamed@acme.test","displayName":"Renamed","active":true}`); code != http.StatusForbidden {
		t.Fatalf("re-enable of an operator's disable = %d, want 403", code)
	}
	if row, _ := f.st.SCIMUserGet(ctx, "okta", "acme", id); row.UserName != "alice@acme.test" {
		t.Fatalf("a refused re-enable renamed the resource to %q", row.UserName)
	}
	if u, _ := f.st.UserGet(ctx, "acme", sub); u.DisplayName == "Renamed" {
		t.Fatal("a refused re-enable changed the display name")
	}
	// A removal over the ceiling.
	first, _ := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	if code, _ := f.call(t, bSCIMAcme, "DELETE", "/scim/v2/Users/"+first, ""); code != http.StatusNoContent {
		t.Fatalf("first removal = %d", code)
	}
	id2, _ := f.scimUser(t, bSCIMAcme, "carol@acme.test")
	if code, _ := f.call(t, bSCIMAcme, "PUT", "/scim/v2/Users/"+id2, `{"userName":"carol2@acme.test","active":false}`); code != http.StatusTooManyRequests {
		t.Fatalf("a removal over the ceiling = %d, want 429", code)
	}
	if row, _ := f.st.SCIMUserGet(ctx, "okta", "acme", id2); row.UserName != "carol@acme.test" {
		t.Fatalf("a refused removal renamed the resource to %q", row.UserName)
	}
}

// A SCIM re-enable gives the user nothing before it owns the re-enable: an
// operator who takes the removal over while the user is being reset keeps a
// disabled user that has joined no floor group.
func TestSCIM_AReEnableGivesNothingBeforeItOwnsTheUser(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{authoritative: true})
	ctx := context.Background()
	id, sub := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	off := scimPatchBody(t, map[string]any{"op": "replace", "path": "active", "value": false})
	if code, _ := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, off); code != http.StatusOK {
		t.Fatalf("remove = %d", code)
	}
	h := hook(f)
	h.onGroupsOfSubject[sub] = func() {
		now := time.Now().UTC()
		if ok, err := f.st.AuthRemovalStart(ctx, store.AuthRemovalRow{TenantID: "acme", Subject: sub, Reason: store.RemovalReasonOperator,
			DisabledAt: now, UnbindDueAt: now.Add(time.Hour), CreatedBy: "op"}); !ok || err != nil {
			t.Errorf("operator takeover: %v %v", ok, err)
		}
	}
	on := scimPatchBody(t, map[string]any{"op": "replace", "path": "active", "value": true})
	if code, _ := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, on); code != http.StatusForbidden {
		t.Fatalf("a re-enable an operator took over = %d, want 403", code)
	}
	if st := f.status(t, "acme", sub); st != "disabled" {
		t.Fatalf("status = %s", st)
	}
	if groups, _ := f.st.GroupsOfSubject(ctx, "acme", sub); slices.Contains(groups, "everyone") {
		t.Fatalf("a re-enable SCIM did not own joined the floor groups: %v", groups)
	}
}

// An operator's plain disable takes the user from SCIM: a SCIM removal row
// behind it goes, so the identity provider cannot re-enable the user.
func TestSCIM_AnOperatorsDisableTakesTheUserFromSCIM(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{authoritative: true})
	id, sub := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	off := scimPatchBody(t, map[string]any{"op": "replace", "path": "active", "value": false})
	if code, _ := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, off); code != http.StatusOK {
		t.Fatalf("remove = %d", code)
	}
	if code, out := f.call(t, bAcmeOp, "PATCH", "/v1/_users/"+sub, `{"status":"disabled"}`); code != http.StatusOK {
		t.Fatalf("operator disable = %d %v", code, out)
	}
	on := scimPatchBody(t, map[string]any{"op": "replace", "path": "active", "value": true})
	if code, _ := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Users/"+id, on); code != http.StatusForbidden {
		t.Fatalf("SCIM re-enable after an operator's disable = %d, want 403", code)
	}
	if st := f.status(t, "acme", sub); st != "disabled" {
		t.Fatalf("status = %s", st)
	}
}

// An operator's re-enable that cannot end the removal leaves the user
// disabled: an active user behind a SCIM removal row is one the provider
// could later re-enable over an operator's next disable.
func TestUsers_AReactivationThatCannotEndTheRemovalLeavesTheUserDisabled(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{authoritative: true})
	id, sub := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	if code, _ := f.call(t, bSCIMAcme, "DELETE", "/scim/v2/Users/"+id, ""); code != http.StatusNoContent {
		t.Fatalf("remove = %d", code)
	}
	h := hook(f)
	h.failRemovalDelete = true
	if code, _ := f.call(t, bAcmeOp, "PATCH", "/v1/_users/"+sub, `{"status":"active"}`); code != http.StatusInternalServerError {
		t.Fatalf("a re-enable whose removal row stays = %d, want 500", code)
	}
	if st := f.status(t, "acme", sub); st != "disabled" {
		t.Fatalf("status = %s, want disabled", st)
	}
}

// An operator's disable retires the user's delegated tokens even when the
// disable's store write (which also takes the user from SCIM) fails: the
// revocation never waits on it.
func TestUsers_ADisableRetiresTokensEvenWhenSCIMDisownFails(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{})
	ctx := context.Background()
	if err := f.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: "bob", AccessMode: "isolated", Status: "active"}); err != nil {
		t.Fatal(err)
	}
	seedToken(t, f.st, "bob-bearer", "acme", "bob", []string{"runs:create"}, time.Time{})
	h := hook(f)
	h.failDisown = true
	if code, _ := f.call(t, bAcmeOp, "PATCH", "/v1/_users/bob", `{"status":"disabled"}`); code != http.StatusInternalServerError {
		t.Fatalf("a disable whose disown failed = %d, want 500", code)
	}
	row, err := f.st.OperatorTokenDefGet(ctx, "def_bob")
	if err != nil {
		t.Fatal(err)
	}
	if row.RetiredAt.IsZero() {
		t.Fatal("the disabled user's token stayed live after the disown failed")
	}
}

// A group delete needs group sync like every other group write.
func TestSCIM_AGroupDeleteNeedsGroupSync(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{})
	ctx := context.Background()
	if err := f.st.SCIMGroupCreate(ctx, store.SCIMGroupRow{Gate: "okta", TenantID: "acme", SCIMID: "g1", DisplayName: "Admins", DisplayKey: "admins"}); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.call(t, bSCIMAcme, "DELETE", "/scim/v2/Groups/g1", ""); code != http.StatusForbidden {
		t.Fatalf("group delete on a gate without group sync = %d, want 403", code)
	}
	if _, err := f.st.SCIMGroupGet(ctx, "okta", "acme", "g1"); err != nil {
		t.Fatalf("the group went: %v", err)
	}
}

// One request resolves at most scimMaxGroupMembers member references,
// across all of its operations.
func TestSCIM_APatchIsHeldToOneMemberBudget(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	aliceID, _ := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	code, body := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", `{"displayName":"Sales"}`)
	if code != http.StatusCreated {
		t.Fatalf("create group: %d %v", code, body)
	}
	half := make([]map[string]string, scimMaxGroupMembers/2+1)
	for i := range half {
		half[i] = map[string]string{"value": aliceID}
	}
	op := map[string]any{"op": "add", "path": "members", "value": half}
	if code, _ := f.call(t, bSCIMAcme, "PATCH", "/scim/v2/Groups/"+body["id"].(string), scimPatchBody(t, op, op)); code != http.StatusBadRequest {
		t.Fatalf("a PATCH over the member budget = %d, want 400", code)
	}
}

// A group write resolves its members in one read and lists the tenant's
// groups once for the whole re-sync, not once per member.
func TestSCIM_AGroupWriteReadsMembersAndGroupsOnce(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	var members []map[string]string
	for i := 0; i < 5; i++ {
		id, _ := f.scimUser(t, bSCIMAcme, fmt.Sprintf("u%d@acme.test", i))
		members = append(members, map[string]string{"value": id})
	}
	code, body := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", `{"displayName":"Sales"}`)
	if code != http.StatusCreated {
		t.Fatalf("create group: %d %v", code, body)
	}
	h := hook(f)
	if code, out := f.call(t, bSCIMAcme, "PUT", "/scim/v2/Groups/"+body["id"].(string), jsonBody(t, map[string]any{
		"displayName": "Sales", "members": members})); code != http.StatusOK {
		t.Fatalf("replace group: %d %v", code, out)
	}
	if n := h.scimUserGets.Load(); n != 0 {
		t.Fatalf("the members were read one by one: %d reads", n)
	}
	// The first member's sync creates the group: one listing before it, one
	// after, then none.
	if n := h.groupLists.Load(); n > 2 {
		t.Fatalf("the tenant's groups were listed %d times for 5 members", n)
	}
}

// A group change stores the SCIM members before it syncs access, so the repeat
// of one that failed between the two finds the members as asked. It must still
// finish the sync, of whoever left and whoever joined, and touch nobody whom
// the gate did not put in the group.
func TestSCIM_ARepeatFinishesAGroupChangeThatFailedPartWay(t *testing.T) {
	type ids struct{ gone, stays, joins string }
	members := func(ids ...string) []map[string]string {
		out := []map[string]string{}
		for _, id := range ids {
			out = append(out, map[string]string{"value": id})
		}
		return out
	}
	put := func(name string, ids ...string) map[string]any {
		return map[string]any{"displayName": name, "members": members(ids...)}
	}
	patch := func(op map[string]any) map[string]any {
		return map[string]any{"schemas": []string{"urn:ietf:params:scim:api:messages:2.0:PatchOp"}, "Operations": []any{op}}
	}
	for _, tc := range []struct {
		name, method string
		body         func(ids) map[string]any
		joinFails    bool // the one whose sync fails is joins, else gone
		done         int
		stays, joins string // the group each is in at the end
	}{
		{"PATCH removes one", "PATCH", func(i ids) map[string]any {
			return patch(map[string]any{"op": "remove", "path": `members[value eq "` + i.gone + `"]`})
		}, false, http.StatusOK, "sales", ""},
		{"PUT leaves one out", "PUT", func(i ids) map[string]any { return put("Sales", i.stays) }, false, http.StatusOK, "sales", ""},
		{"PUT also renames", "PUT", func(i ids) map[string]any { return put("Vendite", i.stays) }, false, http.StatusOK, "vendite", ""},
		{"PATCH adds one", "PATCH", func(i ids) map[string]any {
			return patch(map[string]any{"op": "add", "path": "members", "value": members(i.joins)})
		}, true, http.StatusOK, "sales", "sales"},
		{"DELETE", "DELETE", nil, false, http.StatusNoContent, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
			ctx := context.Background()
			var id, sub ids
			id.gone, sub.gone = f.scimUser(t, bSCIMAcme, "gone@acme.test")
			id.stays, sub.stays = f.scimUser(t, bSCIMAcme, "stays@acme.test")
			id.joins, sub.joins = f.scimUser(t, bSCIMAcme, "joins@acme.test")
			in := func(tenant, subject string) []string {
				t.Helper()
				groups, err := f.st.GroupsOfSubject(ctx, tenant, subject)
				if err != nil {
					t.Fatal(err)
				}
				return slices.DeleteFunc(groups, func(g string) bool { return g == "everyone" })
			}
			code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", jsonBody(t, put("Sales", id.gone, id.stays)))
			if code != http.StatusCreated {
				t.Fatalf("create group: %d %v", code, out)
			}
			path := "/scim/v2/Groups/" + out["id"].(string)
			// A member the operator added, and the same group in another tenant.
			if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "sales",
				MemberKind: store.GroupMemberUser, MemberID: "by-hand", AddedBy: "acme-op"}); err != nil {
				t.Fatal(err)
			}
			otherID, other := f.scimUser(t, bSCIMOther, "other@other.test")
			if code, out := f.call(t, bSCIMOther, "POST", "/scim/v2/Groups", jsonBody(t, put("Sales", otherID))); code != http.StatusCreated {
				t.Fatalf("create the other tenant's group: %d %v", code, out)
			}

			body := ""
			if tc.body != nil {
				body = jsonBody(t, tc.body(id))
			}
			h := hook(f)
			h.failGroupsOf = sub.gone
			if tc.joinFails {
				h.failGroupsOf = sub.joins
			}
			if code, out := f.call(t, bSCIMAcme, tc.method, path, body); code != http.StatusInternalServerError {
				t.Fatalf("with a sync that fails = %d %v, want 500", code, out)
			}
			h.failGroupsOf = ""
			if code, out := f.call(t, bSCIMAcme, tc.method, path, body); code != tc.done {
				t.Fatalf("the repeat = %d %v, want %d", code, out, tc.done)
			}

			want := func(who string, got []string, group string) {
				t.Helper()
				if (group == "" && len(got) != 0) || (group != "" && !slices.Equal(got, []string{group})) {
					t.Errorf("after the repeat %s is in %v, want %q", who, got, group)
				}
			}
			gone := ""
			if tc.joinFails {
				gone = "sales" // nobody leaves in this case
			}
			want("the one who left", in("acme", sub.gone), gone)
			want("the one who stays", in("acme", sub.stays), tc.stays)
			want("the one who joins", in("acme", sub.joins), tc.joins)
			want("the member added by hand", in("acme", "by-hand"), "sales")
			want("the other tenant's member", in("other", other), "sales")
		})
	}
}

// A rename to a name another group has is refused before the members change.
func TestSCIM_ARefusedRenameChangesNoMember(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	id, sub := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	if code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", `{"displayName":"Taken"}`); code != http.StatusCreated {
		t.Fatalf("create group: %d %v", code, out)
	}
	code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", jsonBody(t, map[string]any{"displayName": "Sales",
		"members": []map[string]string{{"value": id}}}))
	if code != http.StatusCreated {
		t.Fatalf("create group: %d %v", code, out)
	}
	gid := out["id"].(string)
	if code, out := f.call(t, bSCIMAcme, "PUT", "/scim/v2/Groups/"+gid, `{"displayName":"taken","members":[]}`); code != http.StatusConflict {
		t.Fatalf("a rename to a taken name = %d %v, want 409", code, out)
	}
	if ms, err := f.st.SCIMGroupMembers(context.Background(), "okta", "acme", gid); err != nil || !slices.Equal(ms, []string{sub}) {
		t.Errorf("after the refusal the members are %v, %v", ms, err)
	}
}

// A rename to a name that leads to no loomcycle group of the gate, whose sync
// fails for somebody who stays a member: the repeat finds the group renamed, and
// must still take the old group's access away.
func TestSCIM_ARepeatedRenameTakesTheOldGroupAway(t *testing.T) {
	for _, tc := range []struct {
		name, newName, local string
		provision            bool
	}{
		{name: "no provisioning", newName: "Former admins"},
		{name: "the new name is a local group's", newName: "Former admins", local: "former-admins", provision: true},
		{name: "the new name makes no group name", newName: "Бывшие", provision: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
			cfg := f.srv.cfg()
			for i := range cfg.ResolvedAuth.Gates {
				if cfg.ResolvedAuth.Gates[i].Name == "okta" {
					cfg.ResolvedAuth.Gates[i].Identity.GroupsProvision = tc.provision
				}
			}
			ctx := context.Background()
			if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: "admins", ExternalID: "okta:admins"}); err != nil {
				t.Fatal(err)
			}
			if tc.local != "" {
				if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: tc.local}); err != nil {
					t.Fatal(err)
				}
			}
			aliceID, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
			bobID, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
			body := func(name string) string {
				return jsonBody(t, map[string]any{"displayName": name, "members": []map[string]string{{"value": aliceID}, {"value": bobID}}})
			}
			members := func() []string {
				t.Helper()
				rows, err := f.st.GroupMembers(ctx, "acme", "admins")
				if err != nil {
					t.Fatal(err)
				}
				out := []string{}
				for _, m := range rows {
					out = append(out, m.MemberID)
				}
				slices.Sort(out)
				return out
			}
			code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", body("Admins"))
			if code != http.StatusCreated {
				t.Fatalf("create group: %d %v", code, out)
			}
			both := []string{alice, bob}
			slices.Sort(both)
			if got := members(); !slices.Equal(got, both) {
				t.Fatalf("admins before the rename = %v, want %v", got, both)
			}
			if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "admins",
				MemberKind: store.GroupMemberUser, MemberID: "by-hand", AddedBy: "acme-op"}); err != nil {
				t.Fatal(err)
			}
			path := "/scim/v2/Groups/" + out["id"].(string)
			h := hook(f)
			h.failGroupsOf = bob
			if code, out := f.call(t, bSCIMAcme, "PUT", path, body(tc.newName)); code != http.StatusInternalServerError {
				t.Fatalf("with a sync that fails = %d %v, want 500", code, out)
			}
			if !slices.Contains(members(), bob) {
				t.Fatal("bob lost the group though his sync failed: the test shows nothing")
			}
			h.failGroupsOf = ""
			if code, out := f.call(t, bSCIMAcme, "PUT", path, body(tc.newName)); code != http.StatusOK {
				t.Fatalf("the repeat = %d %v, want 200", code, out)
			}
			if got := members(); !slices.Equal(got, []string{"by-hand"}) {
				t.Errorf("admins after the repeat = %v, want only the member added by hand", got)
			}
		})
	}
}

// People an older failed delete left in the loomcycle group leave it when a SCIM
// group of that name is made again without them: all of them, more than a sweep
// takes, and an answer of 201 says it is done.
func TestSCIM_ANewGroupDoesNotInheritAnOldOnesMembers(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(h *hookStore, alice string, on bool)
	}{
		{"the sync of one fails", func(h *hookStore, alice string, on bool) {
			if h.failGroupsOf = ""; on {
				h.failGroupsOf = alice
			}
		}},
		{"they cannot be looked up", func(h *hookStore, _ string, on bool) { h.failGroupMembers = on }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
			ctx := context.Background()
			_, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
			f.strand(t, alice, "sales")
			f.strandMany(t, scimMaxStrandedChecks+1, "sales")
			h := hook(f)
			tc.fail(h, alice, true)
			if code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", `{"displayName":"Sales"}`); code != http.StatusInternalServerError {
				t.Fatalf("create = %d %v, want 500 while somebody left behind keeps the group", code, out)
			}
			tc.fail(h, alice, false)
			made, _, err := f.st.SCIMGroupList(ctx, "okta", "acme", store.SCIMFilter{}, 0, 10)
			if err != nil || len(made) != 1 {
				t.Fatalf("SCIM groups after the failed create: %v, %v; want the one made", made, err)
			}
			if code, out := f.call(t, bSCIMAcme, "PUT", "/scim/v2/Groups/"+made[0].SCIMID, `{"displayName":"Sales","members":[]}`); code != http.StatusOK {
				t.Fatalf("the repeat with PUT = %d %v", code, out)
			}
			if rows, err := f.st.GroupMembers(ctx, "acme", "sales"); err != nil || len(rows) != 0 {
				t.Errorf("%d users are left in sales (%v), want none", len(rows), err)
			}
		})
	}
	t.Run("nothing fails", func(t *testing.T) {
		f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
		f.strandMany(t, scimMaxStrandedChecks+1, "sales")
		if code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", `{"displayName":"Sales"}`); code != http.StatusCreated {
			t.Fatalf("create = %d %v, want 201", code, out)
		}
		if rows, err := f.st.GroupMembers(context.Background(), "acme", "sales"); err != nil || len(rows) != 0 {
			t.Errorf("%d users are left in sales (%v), want none", len(rows), err)
		}
	})
}

// The same for a group renamed to an older one's name: the rename answers for
// everyone that one left behind, and for nobody added by hand.
func TestSCIM_ARenameDoesNotInheritAnOldOnesMembers(t *testing.T) {
	for _, fails := range []bool{false, true} {
		t.Run(fmt.Sprintf("a sync fails: %t", fails), func(t *testing.T) {
			f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
			ctx := context.Background()
			bobID, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
			_, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
			f.strand(t, alice, "sales")
			f.strandMany(t, scimMaxStrandedChecks+1, "sales")
			if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "sales",
				MemberKind: store.GroupMemberUser, MemberID: "by-hand", AddedBy: "acme-op"}); err != nil {
				t.Fatal(err)
			}
			body := func(name string) string {
				return jsonBody(t, map[string]any{"displayName": name, "members": []map[string]string{{"value": bobID}}})
			}
			// Made in the store: a create would sweep some of those left behind.
			if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: "deals", ExternalID: "okta:deals"}); err != nil {
				t.Fatal(err)
			}
			if err := f.st.SCIMGroupCreate(ctx, store.SCIMGroupRow{Gate: "okta", TenantID: "acme", SCIMID: "deals-id",
				DisplayName: "Deals", DisplayKey: "deals"}); err != nil {
				t.Fatal(err)
			}
			h := hook(f)
			if fails {
				h.failGroupsOf = alice
				if code, out := f.call(t, bSCIMAcme, "PUT", "/scim/v2/Groups/deals-id", body("Sales")); code != http.StatusInternalServerError {
					t.Fatalf("rename = %d %v, want 500 while somebody left behind keeps the group", code, out)
				}
				h.failGroupsOf = ""
			}
			if code, out := f.call(t, bSCIMAcme, "PUT", "/scim/v2/Groups/deals-id", body("Sales")); code != http.StatusOK {
				t.Fatalf("rename = %d %v, want 200", code, out)
			}
			rows, err := f.st.GroupMembers(ctx, "acme", "sales")
			if err != nil {
				t.Fatal(err)
			}
			got := []string{}
			for _, m := range rows {
				got = append(got, m.MemberID)
			}
			slices.Sort(got)
			want := []string{bob, "by-hand"}
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("%d users are in sales after the rename, want only %v", len(got), want)
			}
		})
	}
}

// A member added while a delete syncs the others keeps the group from going.
func TestSCIM_ADeleteKeepsAGroupThatGainedAMemberMeanwhile(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	aliceID, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	_, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", jsonBody(t, map[string]any{"displayName": "Sales",
		"members": []map[string]string{{"value": aliceID}}}))
	if code != http.StatusCreated {
		t.Fatalf("create group: %d %v", code, out)
	}
	gid := out["id"].(string)
	h := hook(f)
	h.onGroupsOfSubject[alice] = func() {
		if _, err := f.st.SCIMGroupMembersAdd(ctx, "okta", "acme", gid, []string{bob}); err != nil {
			t.Error(err)
		}
	}
	for _, want := range []int{http.StatusInternalServerError, http.StatusNoContent} {
		if code, out := f.call(t, bSCIMAcme, "DELETE", "/scim/v2/Groups/"+gid, ""); code != want {
			t.Fatalf("delete = %d %v, want %d", code, out, want)
		}
	}
}

// A SCIM group whose loomcycle group a sync will not make gives its members
// nothing, so a later write of it does not sync every one again, and records the
// refusal once for them all. One who leaves it is synced, and when the sync may
// make the group the next write joins those who are left.
func TestSCIM_AGroupNobodyCanJoinIsNotSyncedOnEveryWrite(t *testing.T) {
	for _, tc := range []struct {
		name    string
		refuse  func(t *testing.T, f *gateFixture) (lift func())
		records int // one refusal on the record, or none
	}{
		{"an exemption names it", func(t *testing.T, f *gateFixture) func() {
			ctx := context.Background()
			if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "restricted",
				Rules: []byte(`[{"effect":"deny","actions":["retire"],"resources":["def:acl/x"]}]`)}); err != nil {
				t.Fatal(err)
			}
			b, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "restricted",
				SubjectKind: "tenant", ExceptGroups: []string{"editors"}})
			if err != nil {
				t.Fatal(err)
			}
			return func() {
				if ok, err := f.st.AclBindingRetire(ctx, "acme", b.BindingID); err != nil || !ok {
					t.Fatalf("retire the binding: %t, %v", ok, err)
				}
			}
		}, 1},
		{"it is a manager group's name", func(_ *testing.T, f *gateFixture) func() {
			setManagerGroups(f.srv, "local", "editors")
			return func() { setManagerGroups(f.srv, "local") }
		}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
			lift := tc.refuse(t, f)
			aliceID, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
			bobID, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
			h := hook(f)
			path := ""
			// write pushes the group with these members, and checks who was
			// synced and how many refusals the write put on the record.
			write := func(what string, ids, wantSynced []string, records int) {
				t.Helper()
				synced := []string{}
				for _, sub := range []string{alice, bob} {
					h.onGroupsOfSubject[sub] = func() { synced = append(synced, sub) }
				}
				before := len(f.auditOf("auth_exempt_group_not_provisioned"))
				ms := []map[string]string{}
				for _, id := range ids {
					ms = append(ms, map[string]string{"value": id})
				}
				method, url, want := "PUT", path, http.StatusOK
				if path == "" {
					method, url, want = "POST", "/scim/v2/Groups", http.StatusCreated
				}
				code, out := f.call(t, bSCIMAcme, method, url, jsonBody(t, map[string]any{"displayName": "Editors", "members": ms}))
				if code != want {
					t.Fatalf("%s = %d %v, want %d", what, code, out, want)
				}
				path = "/scim/v2/Groups/" + out["id"].(string)
				slices.Sort(synced)
				slices.Sort(wantSynced)
				if !slices.Equal(synced, wantSynced) {
					t.Errorf("%s synced %v, want %v", what, synced, wantSynced)
				}
				if n := len(f.auditOf("auth_exempt_group_not_provisioned")) - before; n != records {
					t.Errorf("%s put %d refusals on the record, want %d", what, n, records)
				}
			}
			both := []string{aliceID, bobID}
			write("the create", both, []string{alice, bob}, 2*tc.records)
			write("an unchanged write", both, nil, tc.records)
			write("a second one", both, nil, tc.records)
			write("bob's removal", []string{aliceID}, []string{bob}, tc.records)
			lift()
			write("the write after the name is free", []string{aliceID}, []string{alice}, 0)
			if groups, err := f.st.GroupsOfSubject(context.Background(), "acme", alice); err != nil || !slices.Contains(groups, "editors") {
				t.Errorf("alice is in %v, %v; want editors once the name is free", groups, err)
			}
		})
	}
}

// A create takes out whom the gate left in the loomcycle group of its name, not
// a member somebody added by hand.
func TestSCIM_ANewGroupKeepsAMemberAddedByHand(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	_, alice := f.scimUser(t, bSCIMAcme, "alice@acme.test")
	_, carol := f.scimUser(t, bSCIMAcme, "carol@acme.test")
	f.strand(t, alice, "sales")
	if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: "sales",
		MemberKind: store.GroupMemberUser, MemberID: carol, AddedBy: "acme-op"}); err != nil {
		t.Fatal(err)
	}
	if code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", `{"displayName":"Sales"}`); code != http.StatusCreated {
		t.Fatalf("create = %d %v", code, out)
	}
	rows, err := f.st.GroupMembers(ctx, "acme", "sales")
	if err != nil || len(rows) != 1 || rows[0].MemberID != carol {
		t.Errorf("sales after the create = %v, %v; want only the member added by hand", rows, err)
	}
}

// strand puts subject in a loomcycle group, as the gate, for a provider group
// SCIM does not have.
func (f *gateFixture) strand(t *testing.T, subject, group string) {
	t.Helper()
	ctx := context.Background()
	if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: group, ExternalID: "okta:" + group}); err != nil {
		t.Fatal(err)
	}
	if err := f.st.GroupMemberAdd(ctx, store.GroupMemberRow{TenantID: "acme", GroupName: group,
		MemberKind: store.GroupMemberUser, MemberID: subject, AddedBy: "gate:okta"}); err != nil {
		t.Fatal(err)
	}
}

func (f *gateFixture) strandMany(t *testing.T, n int, group string) {
	t.Helper()
	for i := range n {
		sub := fmt.Sprintf("okta:stranded%d", i)
		if err := f.st.UserCreate(context.Background(), store.UserRow{TenantID: "acme", Subject: sub, AccessMode: "isolated", Status: "active"}); err != nil {
			t.Fatal(err)
		}
		f.strand(t, sub, group)
	}
}

// Members a locked list keeps in the group of a deleted SCIM group stay there,
// and no later group write syncs them again or records them again, the create of
// a new SCIM group of that name included.
func TestSCIM_MembersALockKeepsAreNotSyncedOnEveryGroupWrite(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	f.srv.SetACLResolver(aclres.New(f.st, authz.ModeCompat, 0))
	ctx := context.Background()
	f.bindGroup(t, "restricted", `[{"effect":"deny","actions":["retire"],"resources":["def:acl/restricted-list"]}]`)
	var kept []string
	var members []map[string]string
	for i := range 3 {
		id, sub := f.scimUser(t, bSCIMAcme, fmt.Sprintf("kept%d@acme.test", i))
		kept, members = append(kept, sub), append(members, map[string]string{"value": id})
	}
	bobID, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	create := func(name string, ms []map[string]string) string {
		t.Helper()
		code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", jsonBody(t, map[string]any{"displayName": name, "members": ms}))
		if code != http.StatusCreated {
			t.Fatalf("create %s: %d %v", name, code, out)
		}
		return "/scim/v2/Groups/" + out["id"].(string)
	}
	restricted := create("Restricted", members)
	sales := create("Sales", []map[string]string{{"value": bobID}})
	if code, out := f.call(t, bSCIMAcme, "DELETE", restricted, ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d %v", code, out)
	}
	recorded := len(f.auditOf("auth_unbind_kept_locked"))
	if recorded != len(kept) {
		t.Fatalf("%d kept memberships on the record after the delete, want %d", recorded, len(kept))
	}
	for _, body := range []string{`{"displayName":"Sales","members":[]}`, `{"displayName":"Sales 2","members":[]}`} {
		if code, out := f.call(t, bSCIMAcme, "PUT", sales, body); code != http.StatusOK {
			t.Fatalf("an unrelated write = %d %v, want 200", code, out)
		}
	}
	create("Restricted", nil)
	if groups, err := f.st.GroupsOfSubject(ctx, "acme", bob); err != nil || slices.Contains(groups, "sales") {
		t.Errorf("the one removed is in %v, %v; want sales gone", groups, err)
	}
	if n := len(f.auditOf("auth_unbind_kept_locked")); n != recorded {
		t.Errorf("the later writes recorded %d kept memberships again", n-recorded)
	}
	for _, sub := range kept {
		if groups, err := f.st.GroupsOfSubject(ctx, "acme", sub); err != nil || !slices.Contains(groups, "restricted") {
			t.Errorf("%s is in %v, %v; want the locked group kept", sub, groups, err)
		}
	}
}

// Somebody an earlier change left behind, whose sync fails, stands in the way of
// no other group's write, and is synced after that write's own members.
func TestSCIM_AStrandedUserHoldsNoOtherGroupUp(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	_, carol := f.scimUser(t, bSCIMAcme, "carol@acme.test")
	bobID, bob := f.scimUser(t, bSCIMAcme, "bob@acme.test")
	f.strand(t, carol, "gone")
	in := func(subject, group string) bool {
		t.Helper()
		groups, err := f.st.GroupsOfSubject(ctx, "acme", subject)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(groups, group)
	}
	withBob := func(name string) string {
		return jsonBody(t, map[string]any{"displayName": name, "members": []map[string]string{{"value": bobID}}})
	}
	h := hook(f)
	h.failGroupsOf = carol
	code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", withBob("Sales"))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v, want 201", code, out)
	}
	sales := "/scim/v2/Groups/" + out["id"].(string)
	if code, out := f.call(t, bSCIMAcme, "PUT", sales, withBob("Vendite")); code != http.StatusOK || !in(bob, "vendite") || in(bob, "sales") {
		t.Fatalf("rename = %d %v, want 200 and bob moved", code, out)
	}
	code, out = f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", withBob("Other"))
	if code != http.StatusCreated {
		t.Fatalf("create = %d %v, want 201", code, out)
	}
	if code, out := f.call(t, bSCIMAcme, "DELETE", "/scim/v2/Groups/"+out["id"].(string), ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d %v, want 204", code, out)
	}
	if !in(carol, "gone") {
		t.Fatal("carol left though her sync failed: the test shows nothing")
	}

	h.failGroupsOf = ""
	bobFirst := false
	h.onGroupsOfSubject[carol] = func() { bobFirst = !in(bob, "vendite") }
	if code, out := f.call(t, bSCIMAcme, "PUT", sales, `{"displayName":"Vendite","members":[]}`); code != http.StatusOK {
		t.Fatalf("remove bob = %d %v", code, out)
	}
	if in(carol, "gone") {
		t.Error("the next write did not take the stranded user out")
	}
	if !bobFirst {
		t.Error("the stranded user was synced before the request's own member")
	}
}

// One write looks at a bounded number of those left behind, and later ones at
// the rest.
func TestSCIM_TheSweepOfStrandedUsersIsBounded(t *testing.T) {
	f := newSCIMFixture(t, scimOpts{trusted: true, groups: true})
	ctx := context.Background()
	const over = 3
	f.strandMany(t, scimMaxStrandedChecks+over, "gone")
	for i, left := range []int{over, 0} {
		if code, out := f.call(t, bSCIMAcme, "POST", "/scim/v2/Groups", fmt.Sprintf(`{"displayName":"G%d"}`, i)); code != http.StatusCreated {
			t.Fatalf("create = %d %v", code, out)
		}
		rows, err := f.st.GroupMembers(ctx, "acme", "gone")
		if err != nil || len(rows) != left {
			t.Fatalf("after write %d, %d users are left (%v), want %d", i+1, len(rows), err, left)
		}
	}
}
