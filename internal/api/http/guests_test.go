package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/aclres"
	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/loop"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/runner"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IP P1: guest membership over the API. Tenant pool is the home of
// alice, acme admits her, other is a tenant she has nothing to do with.

const (
	guestAliceSubject = "guest:pool:alice"
	guestsPath        = "/v1/_users/guests"
	guestAlicePath    = guestsPath + "/" + guestAliceSubject
	bGuest            = "guest-bearer"
)

var memberScopes = []string{auth.ScopeRunsCreate, auth.ScopeRunsRead}

func newGuestFixture(t *testing.T) *gateFixture {
	t.Helper()
	f := newGateFixture(t)
	f.srv.cfg().ResolvedAuth.Guests = config.AuthGuests{Sources: []string{"pool"}}
	f.addUser(t, "pool", "alice", "isolated")
	return f
}

// admit admits alice to acme; extra is appended to the body's fields.
func (f *gateFixture) admit(t *testing.T, extra string) map[string]any {
	t.Helper()
	code, body := f.call(t, bAcmeOp, "POST", guestsPath,
		`{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant"`+extra+`}`)
	if code != http.StatusCreated {
		t.Fatalf("admit = %d %v", code, body)
	}
	return body
}

// guestToken gives the guest a live member token, and a live run.
func (f *gateFixture) guestToken(t *testing.T) liveRun {
	t.Helper()
	seedToken(t, f.st, bGuest, "acme", guestAliceSubject, memberScopes, time.Time{})
	if code, _ := f.call(t, bGuest, "GET", "/v1/_me", ""); code != http.StatusOK {
		t.Fatalf("a live guest's token = %d, want 200", code)
	}
	return seedOwnedLiveRun(t, f.srv, f.st, "acme", guestAliceSubject, "a_guest")
}

func (f *gateFixture) guestEvents(action string) []audit.Event {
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

func (f *gateFixture) wantGuestGone(t *testing.T, run liveRun) {
	t.Helper()
	if code, _ := f.call(t, bGuest, "GET", "/v1/_me", ""); code != http.StatusUnauthorized {
		t.Errorf("the guest's token after the end = %d, want 401", code)
	}
	if reason, ok := run.cancelledWith(); !ok {
		t.Errorf("the guest's live run was not cancelled (%q)", reason)
	}
	u, err := f.st.UserGet(context.Background(), "acme", guestAliceSubject)
	if err != nil || u.Status != "disabled" {
		t.Errorf("the guest's user = %+v, %v; want kept, disabled", u, err)
	}
}

func TestGuestRoutes_AreNotFoundWhileNoSourceIsConfigured(t *testing.T) {
	f := newGuestFixture(t)
	f.srv.cfg().ResolvedAuth.Guests = config.AuthGuests{}
	for _, c := range [][2]string{{"GET", guestsPath}, {"POST", guestsPath}, {"PATCH", guestAlicePath}, {"DELETE", guestAlicePath}} {
		if code, _ := f.call(t, bAcmeOp, c[0], c[1], `{}`); code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", c[0], c[1], code)
		}
	}
	// And a local subject of that shape is still an ordinary user.
	if code, body := f.call(t, bAcmeOp, "POST", "/v1/_users", `{"subject":"guest:x"}`); code != http.StatusCreated {
		t.Errorf("creating guest:x with guests off = %d %v, want 201", code, body)
	}
	seedToken(t, f.st, "local-bearer", "acme", "guest:x", memberScopes, time.Time{})
	if code, _ := f.call(t, "local-bearer", "GET", "/v1/_me", ""); code != http.StatusOK {
		t.Errorf("a local user guest:x = %d, want 200", code)
	}
}

func TestGuestAdmit_MakesAUserOfTheAdmittingTenantOnly(t *testing.T) {
	f := newGuestFixture(t)
	if _, err := f.st.GroupPut(context.Background(), store.GroupRow{TenantID: "acme", Name: "readers"}); err != nil {
		t.Fatal(err)
	}
	expires := time.Now().Add(48 * time.Hour).UTC().Truncate(time.Second)
	got := f.admit(t, `,"groups":["readers","readers"],"note":"release week","expires_at":"`+expires.Format(time.RFC3339)+`"`)
	if got["subject"] != guestAliceSubject || got["tenant_id"] != "acme" || got["home_tenant"] != "pool" || got["home_subject"] != "alice" ||
		got["access_mode"] != "tenant" || got["created_by"] != "acme-op" || got["live"] != true || got["note"] != "release week" ||
		got["expires_at"] != expires.Format(time.RFC3339) || !reflect.DeepEqual(got["groups"], []any{"readers"}) {
		t.Fatalf("admitted = %v", got)
	}
	code, list := f.call(t, bAcmeOp, "GET", guestsPath, "")
	if rows, _ := list["guests"].([]any); code != http.StatusOK || len(rows) != 1 || !reflect.DeepEqual(rows[0], any(got)) {
		t.Fatalf("list = %d %v", code, list)
	}
	if code, list := f.call(t, bOtherOp, "GET", guestsPath, ""); code != http.StatusOK || len(list["guests"].([]any)) != 0 {
		t.Fatalf("another tenant's list = %d %v, want empty", code, list)
	}

	// The guest's token is of acme, and answers for no other tenant.
	f.addUser(t, "other", "oscar", "tenant")
	f.guestToken(t)
	if code, me := f.call(t, bGuest, "GET", "/v1/_me", ""); code != http.StatusOK || me["tenant_id"] != "acme" || me["subject"] != guestAliceSubject {
		t.Fatalf("whoami = %d %v", code, me)
	}
	for _, tenant := range []string{"pool", "other"} {
		if code, body := f.call(t, bGuest, "GET", "/v1/_users?tenant="+tenant, ""); code == http.StatusOK {
			for _, u := range body["users"].([]any) {
				if id := u.(map[string]any)["user_id"]; id == "alice" || id == "oscar" {
					t.Errorf("the guest's token read a user of %s: %v", tenant, u)
				}
			}
		}
	}

	evs := f.guestEvents("guest_admitted")
	if len(evs) != 1 || evs[0].TargetTenant != "acme" || evs[0].TargetSubject != guestAliceSubject || evs[0].GuestHomeTenant != "pool" ||
		evs[0].GuestHomeSubject != "alice" || evs[0].ActorSubject != "acme-op" || evs[0].GuestNote != "release week" ||
		!reflect.DeepEqual(evs[0].AuthGroupsAdded, []string{"readers"}) {
		t.Fatalf("audit = %+v", evs)
	}
}

func TestGuestAdmit_Refusals(t *testing.T) {
	f := newGuestFixture(t)
	f.srv.cfg().ResolvedAuth.Guests.Sources = []string{"pool", "acme"}
	f.srv.cfg().ResolvedAuth.Guests.MaxTTL = 24 * time.Hour
	f.addUser(t, "staff", "sam", "tenant")
	f.addUser(t, "acme", "anna", "tenant")
	f.addUser(t, "pool", "gone", "tenant")
	off := "disabled"
	if err := f.st.UserUpdate(context.Background(), "pool", "gone", store.UserPatch{Status: &off}); err != nil {
		t.Fatal(err)
	}
	f.addUser(t, "acme", "guest:pool:taken", "tenant")
	f.addUser(t, "pool", "taken", "tenant")
	past, late := time.Now().Add(-time.Minute).UTC().Format(time.RFC3339), time.Now().Add(25*time.Hour).UTC().Format(time.RFC3339)
	for name, c := range map[string]struct {
		bearer, body, code string
		status             int
	}{
		"a tenant not listed":     {bAcmeOp, `{"home_tenant":"staff","home_subject":"sam","access_mode":"tenant"}`, "guest_source_not_allowed", 403},
		"its own tenant":          {bAcmeOp, `{"home_tenant":"acme","home_subject":"anna","access_mode":"tenant"}`, "guest_of_own_tenant", 400},
		"no such home user":       {bAcmeOp, `{"home_tenant":"pool","home_subject":"nobody","access_mode":"tenant"}`, "home_user_not_found", 404},
		"a disabled home user":    {bAcmeOp, `{"home_tenant":"pool","home_subject":"gone","access_mode":"tenant"}`, "home_user_not_found", 404},
		"no access mode":          {bAcmeOp, `{"home_tenant":"pool","home_subject":"alice"}`, "invalid_access_mode", 400},
		"a group that is not":     {bAcmeOp, `{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant","groups":["nope"]}`, "unknown_group", 400},
		"an expiry that passed":   {bAcmeOp, `{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant","expires_at":"` + past + `"}`, "invalid_expires_at", 400},
		"an expiry past max_ttl":  {bAcmeOp, `{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant","expires_at":"` + late + `"}`, "expires_at_beyond_max_ttl", 400},
		"a note of two lines":     {bAcmeOp, `{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant","note":"a\nb"}`, "invalid_note", 400},
		"a subject with a slash":  {bAcmeOp, `{"home_tenant":"pool","home_subject":"a/b","access_mode":"tenant"}`, "invalid_home_subject", 400},
		"a subject already taken": {bAcmeOp, `{"home_tenant":"pool","home_subject":"taken","access_mode":"tenant"}`, "user_exists", 409},
		"an unknown field":        {bAcmeOp, `{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant","status":"active"}`, "invalid_body", 400},
	} {
		if code, body := f.call(t, c.bearer, "POST", guestsPath, c.body); code != c.status || body["code"] != c.code {
			t.Errorf("%s: %d %v, want %d %s", name, code, body, c.status, c.code)
		}
	}
	if rows, err := f.st.GuestList(context.Background(), "acme"); err != nil || len(rows) != 0 {
		t.Fatalf("guests after refusals = %v, %v", rows, err)
	}

	f.admit(t, "")
	if code, body := f.call(t, bAcmeOp, "POST", guestsPath, `{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant"}`); code != 409 || body["code"] != "guest_exists" {
		t.Errorf("a second admission = %d %v", code, body)
	}
	// The plain user route makes no guest.
	if code, body := f.call(t, bAcmeOp, "POST", "/v1/_users", `{"subject":"guest:pool:bob"}`); code != 400 || body["code"] != "reserved_subject" {
		t.Errorf("a guest by POST /v1/_users = %d %v", code, body)
	}
}

// Only a tenant operator or an admin admits: a member, a guest and a
// website's auth:manage credential do not.
func TestGuestRoutes_NeedATenantOperator(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	f.guestToken(t)
	seedToken(t, f.st, "member-bearer", "acme", "anna", memberScopes, time.Time{})
	for _, bearer := range []string{bGuest, "member-bearer", bSite} {
		for _, c := range [][2]string{{"GET", guestsPath}, {"POST", guestsPath}, {"PATCH", guestAlicePath}, {"DELETE", guestAlicePath}} {
			if code, _ := f.call(t, bearer, c[0], c[1]+"?tenant=acme", `{}`); code != http.StatusForbidden {
				t.Errorf("%s %s %s = %d, want 403", bearer, c[0], c[1], code)
			}
		}
	}
	if code, _ := f.call(t, bOtherOp, "DELETE", guestAlicePath+"?tenant=acme", ""); code != http.StatusForbidden {
		t.Errorf("another tenant's operator = %d, want 403", code)
	}
	if code, _ := f.call(t, bOtherOp, "DELETE", guestAlicePath, ""); code != http.StatusNotFound {
		t.Errorf("a guest another tenant does not have = %d, want 404", code)
	}
	if code, _ := f.call(t, bAdmin, "DELETE", guestAlicePath+"?tenant=acme", ""); code != http.StatusNoContent {
		t.Errorf("the admin = %d, want 204", code)
	}
}

func TestGuestUpdate_ChangesGroupsExpiryAndNote(t *testing.T) {
	f := newGuestFixture(t)
	ctx := context.Background()
	for _, g := range []string{"readers", "writers"} {
		if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "acme", Name: g}); err != nil {
			t.Fatal(err)
		}
	}
	f.admit(t, `,"groups":["readers"],"note":"first","expires_at":"`+time.Now().Add(time.Hour).UTC().Format(time.RFC3339)+`"`)
	code, got := f.call(t, bAcmeOp, "PATCH", guestAlicePath, `{"groups":["writers"],"expires_at":null}`)
	if code != http.StatusOK || !reflect.DeepEqual(got["groups"], []any{"writers"}) || got["expires_at"] != nil || got["note"] != "first" {
		t.Fatalf("patch = %d %v", code, got)
	}
	evs := f.guestEvents("guest_changed")
	if len(evs) != 1 || !reflect.DeepEqual(evs[0].AuthGroupsAdded, []string{"writers"}) || !reflect.DeepEqual(evs[0].AuthGroupsRemoved, []string{"readers"}) ||
		evs[0].GuestExpiresAt != "" {
		t.Fatalf("audit = %+v", evs)
	}
	if code, got := f.call(t, bAcmeOp, "PATCH", guestAlicePath, `{"note":"second"}`); code != http.StatusOK || got["note"] != "second" ||
		!reflect.DeepEqual(got["groups"], []any{"writers"}) {
		t.Fatalf("note only = %d %v", code, got)
	}
	if code, body := f.call(t, bAcmeOp, "PATCH", guestAlicePath, `{"access_mode":"isolated"}`); code != http.StatusBadRequest {
		t.Fatalf("access_mode by PATCH = %d %v, want 400", code, body)
	}
}

// max_ttl caps the whole life: no expiry becomes the cap, and PATCH cannot
// push past it or remove it.
func TestGuestExpiry_IsHeldToMaxTTLFromTheAdmission(t *testing.T) {
	f := newGuestFixture(t)
	f.srv.cfg().ResolvedAuth.Guests.MaxTTL = 24 * time.Hour
	got := f.admit(t, "")
	created, _ := time.Parse(time.RFC3339Nano, got["created_at"].(string))
	first := got["expires_at"]
	end, err := time.Parse(time.RFC3339Nano, first.(string))
	if err != nil || end.Sub(created) != 24*time.Hour {
		t.Fatalf("created %v expires %v (%v), want 24h apart", created, end, err)
	}
	if code, body := f.call(t, bAcmeOp, "PATCH", guestAlicePath, `{"expires_at":"`+created.Add(25*time.Hour).Format(time.RFC3339)+`"}`); code != 400 || body["code"] != "expires_at_beyond_max_ttl" {
		t.Fatalf("past the cap = %d %v", code, body)
	}
	if code, body := f.call(t, bAcmeOp, "PATCH", guestAlicePath, `{"expires_at":null}`); code != 200 || body["expires_at"] != first {
		t.Fatalf("clearing the expiry = %d %v, want the cap %v", code, body, first)
	}
}

func TestGuestRemove_EndsTheTokenAndTheRunsAndKeepsTheUser(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	run := f.guestToken(t)
	if code, body := f.call(t, bAcmeOp, "DELETE", guestAlicePath, ""); code != http.StatusNoContent {
		t.Fatalf("delete = %d %v", code, body)
	}
	f.wantGuestGone(t, run)
	if reason, _ := run.cancelledWith(); reason != reasonOwnerGuestEnded {
		t.Errorf("run reason = %q", reason)
	}
	evs := f.guestEvents("guest_removed")
	if len(evs) != 1 || evs[0].ActorSubject != "acme-op" || evs[0].GuestHomeSubject != "alice" || evs[0].AuthReason != guestEndRemoved {
		t.Fatalf("audit = %+v", evs)
	}
	if code, list := f.call(t, bAcmeOp, "GET", guestsPath, ""); code != 200 || len(list["guests"].([]any)) != 0 {
		t.Fatalf("list = %d %v", code, list)
	}
	// A repeat is a retry, not an error.
	if code, _ := f.call(t, bAcmeOp, "DELETE", guestAlicePath, ""); code != http.StatusNoContent {
		t.Errorf("repeated delete = %d, want 204", code)
	}
	if code, _ := f.call(t, bAcmeOp, "PATCH", guestAlicePath, `{"note":"x"}`); code != http.StatusNotFound {
		t.Errorf("patch of an ended guest = %d, want 404", code)
	}
	// The status alone does not bring the guest back; a new admission does,
	// as the same user, and not the old token.
	if code, body := f.call(t, bAcmeOp, "PATCH", "/v1/_users/"+guestAliceSubject, `{"status":"active"}`); code != 409 || body["code"] != "guest_membership_ended" {
		t.Errorf("re-enable = %d %v", code, body)
	}
	f.admit(t, "")
	if u, err := f.st.UserGet(context.Background(), "acme", guestAliceSubject); err != nil || u.Status != "active" {
		t.Errorf("re-admitted user = %+v, %v", u, err)
	}
	if code, _ := f.call(t, bGuest, "GET", "/v1/_me", ""); code != http.StatusUnauthorized {
		t.Errorf("the old token after re-admission = %d, want 401", code)
	}
}

// An expiry holds at its instant, before any sweep; the sweep then writes it
// down.
func TestGuestExpiry_RefusesTheTokenAtOnceAndTheSweepEndsTheRest(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	run := f.guestToken(t)
	past := time.Now().Add(-time.Second).UTC()
	if _, err := f.st.GuestUpdate(context.Background(), "acme", guestAliceSubject, store.GuestPatch{ExpiresAt: &past, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.call(t, bGuest, "GET", "/v1/_me", ""); code != http.StatusUnauthorized {
		t.Fatalf("an expired guest's token before the sweep = %d, want 401", code)
	}
	if reason, err := f.srv.ownerRemovedReasonOnce(context.Background(), "acme", guestAliceSubject, time.Now()); err != nil || reason != reasonOwnerGuestEnded {
		t.Fatalf("a run starting now: %q, %v; want %q", reason, err, reasonOwnerGuestEnded)
	}
	f.srv.AuthLifecycleSweep(context.Background(), time.Now())
	f.wantGuestGone(t, run)
	evs := f.guestEvents("guest_expired")
	if len(evs) != 1 || evs[0].ActorSubject != lifecycleActor || evs[0].GuestHomeTenant != "pool" || evs[0].TargetTenant != "acme" {
		t.Fatalf("audit = %+v", evs)
	}
	f.srv.AuthLifecycleSweep(context.Background(), time.Now())
	if n := len(f.guestEvents("guest_expired")) + len(f.guestEvents("guest_removed")); n != 1 {
		t.Errorf("%d end records after a second sweep, want 1", n)
	}
}

// However the home account or the guest's own user ends, the guest ends with
// it, in the admitting tenant.
func TestGuest_EndsWithTheHomeUserOrItsOwnUser(t *testing.T) {
	for name, c := range map[string]struct {
		method, path, body, reason string
	}{
		"home disabled":  {"PATCH", "/v1/_users/alice?tenant=pool", `{"status":"disabled"}`, guestEndHomeUser},
		"home deleted":   {"DELETE", "/v1/_users/alice?tenant=pool", "", guestEndHomeUser},
		"guest disabled": {"PATCH", "/v1/_users/" + guestAliceSubject + "?tenant=acme", `{"status":"disabled"}`, guestEndUser},
	} {
		t.Run(name, func(t *testing.T) {
			f := newGuestFixture(t)
			f.admit(t, "")
			run := f.guestToken(t)
			if code, body := f.call(t, bAdmin, c.method, c.path, c.body); code >= 300 {
				t.Fatalf("%s = %d %v", name, code, body)
			}
			f.wantGuestGone(t, run)
			evs := f.guestEvents("guest_removed")
			if len(evs) != 1 || evs[0].TargetTenant != "acme" || evs[0].AuthReason != c.reason || evs[0].GuestHomeSubject != "alice" {
				t.Fatalf("audit = %+v", evs)
			}
		})
	}
}

// The home row alone decides at request time: a home user whose end did not
// reach the guest (a replica that died between the two) is no way in.
func TestGuest_AHomeUserThatStoppedBeingActiveEndsTheTokenWithNoTeardown(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	run := f.guestToken(t)
	off := "disabled"
	if err := f.st.UserUpdate(context.Background(), "pool", "alice", store.UserPatch{Status: &off}); err != nil {
		t.Fatal(err)
	}
	if code, _ := f.call(t, bGuest, "GET", "/v1/_me", ""); code != http.StatusUnauthorized {
		t.Fatalf("token = %d, want 401", code)
	}
	f.srv.AuthLifecycleSweep(context.Background(), time.Now())
	f.wantGuestGone(t, run)
}

// Taking the home tenant out of the sources suspends its guests; listing it
// again restores them.
func TestGuest_ADelistedSourceSuspends(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	f.guestToken(t)
	for _, c := range []struct {
		sources []string
		want    int
	}{{nil, 401}, {[]string{"staff"}, 401}, {[]string{"pool"}, 200}} {
		f.srv.cfg().ResolvedAuth.Guests.Sources = c.sources
		if code, _ := f.call(t, bGuest, "GET", "/v1/_me", ""); code != c.want {
			t.Errorf("sources %v: token = %d, want %d", c.sources, code, c.want)
		}
	}
}

// "A guest never exceeds a member": an operator token somebody minted for the
// guest's subject is refused, whatever it says.
func TestGuest_ATokenAboveAMemberIsRefused(t *testing.T) {
	for _, scope := range []string{auth.ScopeTenant, auth.ScopeAdmin, auth.ScopeAuthManage} {
		f := newGuestFixture(t)
		f.admit(t, "")
		seedToken(t, f.st, bGuest, "acme", guestAliceSubject, []string{scope}, time.Time{})
		if code, _ := f.call(t, bGuest, "GET", "/v1/_users", ""); code != http.StatusUnauthorized {
			t.Errorf("a guest's %s token = %d, want 401", scope, code)
		}
	}
}

// guestReadFails is a store whose membership reads fail.
type guestReadFails struct{ store.Store }

func (guestReadFails) GuestGet(context.Context, string, string) (store.GuestRow, error) {
	return store.GuestRow{}, errors.New("store down")
}

func TestGuest_AMembershipThatCannotBeReadRefusesTheGuestOnly(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	f.guestToken(t)
	f.srv.store = guestReadFails{f.st}
	if code, _ := f.call(t, bGuest, "GET", "/v1/_me", ""); code != http.StatusUnauthorized {
		t.Errorf("guest = %d, want 401", code)
	}
	if code, _ := f.call(t, bAcmeOp, "GET", "/v1/_me", ""); code != http.StatusOK {
		t.Errorf("the operator = %d, want 200", code)
	}
}

// A guest's user takes no sign-in of its own: whatever login were attached to
// it, no session stands for it.
func TestGuest_HasNoSessionOfItsOwn(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	if _, ok, _ := f.srv.activeUserSessionPrincipal(context.Background(), "acme", guestAliceSubject); ok {
		t.Error("a session stood for the guest's user")
	}
	if _, ok, _ := f.srv.activeUserSessionPrincipal(context.Background(), "pool", "alice"); !ok {
		t.Error("the home user's session did not stand")
	}
}

// A guest's app sign-in: its refresh stops with the membership, the expiry
// included before any sweep.
func TestGuest_RefreshStopsWithTheMembership(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, f *appFixture){
		"expired, not swept": func(t *testing.T, f *appFixture) {
			past := time.Now().Add(-time.Second).UTC()
			if _, err := f.st.GuestUpdate(context.Background(), "acme", guestAliceSubject, store.GuestPatch{ExpiresAt: &past, At: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
		},
		"removed": func(t *testing.T, f *appFixture) {
			rec := httptest.NewRecorder()
			f.s.handleRemoveGuest(rec, bodyReq("DELETE", guestAlicePath, "", userOperator("acme"), "subject", guestAliceSubject))
			if rec.Code != http.StatusNoContent {
				t.Fatalf("remove = %d %s", rec.Code, rec.Body.String())
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAppFixture(t, "tenant")
			ctx, now := context.Background(), time.Now().UTC()
			f.s.cfg().ResolvedAuth.Guests = config.AuthGuests{Sources: []string{"pool"}}
			f.setGuestTenants(true)
			seedUser(t, f.st, "pool", "alice", "tenant", "active")
			if _, err := f.st.GuestAdmit(ctx, store.GuestAdmission{TenantID: "acme", HomeTenant: "pool", HomeSubject: "alice", AccessMode: "tenant", At: now, By: "op"}); err != nil {
				t.Fatal(err)
			}
			// The shape a guest's sign-in has: a family of the admitting
			// tenant and the guest's subject, through the gate it used.
			// Taken over from a real sign-in so every other check passes.
			_, rt0 := f.signIn(t)
			tok, _, err := f.st.OAuthRefreshUse(ctx, hashOAuthSecret(rt0), now)
			if err != nil {
				t.Fatal(err)
			}
			fam, err := f.st.OAuthFamilyGet(ctx, tok.FamilyID)
			if err != nil {
				t.Fatal(err)
			}
			fam.FamilyID, fam.Subject = "fam-guest", guestAliceSubject
			if err := f.st.OAuthFamilyCreate(ctx, fam); err != nil {
				t.Fatal(err)
			}
			if err := f.st.OAuthRefreshCreate(ctx, store.OAuthRefreshRow{TokenHash: hashOAuthSecret("rt-guest"), FamilyID: "fam-guest", CreatedAt: now}); err != nil {
				t.Fatal(err)
			}
			rec, body := f.refresh(t, "rt-guest")
			if rec.Code != http.StatusOK {
				t.Fatalf("a live guest's refresh = %d %s", rec.Code, rec.Body.String())
			}
			at, rt := body["access_token"].(string), body["refresh_token"].(string)
			if code, me := f.bearerMe(t, at); code != http.StatusOK || me["tenant_id"] != "acme" || me["subject"] != guestAliceSubject {
				t.Fatalf("a live guest's access token = %d %v", code, me)
			}
			end(t, f)
			if code, _ := f.bearerMe(t, at); code != http.StatusUnauthorized {
				t.Errorf("access token after the end = %d, want 401", code)
			}
			if rec, body := f.post(t, "/v1/_oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"board"}}); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
				t.Errorf("refresh after the end = %d %v, want 400 invalid_grant", rec.Code, body)
			}
		})
	}
}

// The admitting tenant's rules bind the guest as they bind its members, and
// joining or leaving a group through a membership asks what the group routes
// ask.
func TestGuest_IsLimitedByTheAdmittingTenantsRules(t *testing.T) {
	f := lockedExemptionGateFixture(t, true)
	f.srv.cfg().ResolvedAuth.Guests = config.AuthGuests{Sources: []string{"pool"}}
	f.addUser(t, "pool", "alice", "isolated")
	ctx := context.Background()
	if code, body := f.call(t, bAcmeOp, "POST", guestsPath,
		`{"home_tenant":"pool","home_subject":"alice","access_mode":"tenant","groups":["readers"]}`); code != http.StatusForbidden {
		t.Fatalf("admitting into an exempt group past a lock = %d %v, want 403", code, body)
	}
	if rows, _ := f.st.GuestList(ctx, "acme"); len(rows) != 0 {
		t.Fatalf("a refused admission left %v", rows)
	}
	f.admit(t, `,"groups":["plain"]`)
	if code, body := f.call(t, bAcmeOp, "PATCH", guestAlicePath, `{"groups":["plain","readers"]}`); code != http.StatusForbidden {
		t.Fatalf("joining it by PATCH = %d %v, want 403", code, body)
	}

	// A list bound to a group of the guest's denies it the read.
	seedToken(t, f.st, bGuest, "acme", guestAliceSubject, memberScopes, time.Time{})
	if code, _ := f.call(t, bGuest, "GET", "/v1/_users", ""); code != http.StatusOK {
		t.Fatalf("roster before the deny = %d, want 200", code)
	}
	if _, err := f.st.AclDefPut(ctx, store.AclDefRow{TenantID: "acme", Name: "no-roster",
		Rules: json.RawMessage(`[{"effect":"deny","actions":["read"],"resources":["principal:*"]}]`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.AclBindingPut(ctx, store.AclBindingRow{TenantID: "acme", ACLName: "no-roster", SubjectKind: "group", SubjectID: "plain"}); err != nil {
		t.Fatal(err)
	}
	aclres.Publish(ctx, f.srv.backplane, f.srv.aclResolver, "acme")
	if code, _ := f.call(t, bGuest, "GET", "/v1/_users", ""); code != http.StatusForbidden {
		t.Errorf("roster after the deny = %d, want 403", code)
	}
}

// A guest's run is the admitting tenant's: its usage is counted there and
// nowhere else, and one that starts after the membership ended makes no model
// call.
func TestGuest_RunsAndUsageAreTheAdmittingTenants(t *testing.T) {
	prov := &scriptedProvider{defaultS: []providers.Event{{Type: providers.EventText, Text: "answer"}, spend("end_turn", 2)}}
	srv, _ := makeServer(t, prov, noTraceConfig())
	srv.cfg().ResolvedAuth.Guests = config.AuthGuests{Sources: []string{"pool"}}
	ctx := authz.WithMode(context.Background(), authz.ModeCompat)
	seedUser(t, srv.store, "pool", "alice", "tenant", "active")
	if _, err := srv.store.GuestAdmit(ctx, store.GuestAdmission{TenantID: "acme", HomeTenant: "pool", HomeSubject: "alice", AccessMode: "tenant", At: time.Now().UTC(), By: "op"}); err != nil {
		t.Fatal(err)
	}
	run := func(agentID string) store.Run {
		segs := []loop.PromptSegment{{Role: "user", Content: []loop.PromptContentBlock{{Type: "trusted-text", Text: "hi"}}}}
		_ = srv.RunOnce(ctx, runner.RunInput{Agent: "child", AgentID: agentID, UserID: guestAliceSubject, TenantID: "acme", Segments: segs}, runner.RunCallbacks{})
		return runOfAgent(t, srv, agentID)
	}
	if r := run("a_live"); r.Status != store.RunCompleted {
		t.Fatalf("a live guest's run = %s / %q", r.Status, r.StopReason)
	}
	rows, err := srv.store.TokenUsageForRun(ctx, runOfAgent(t, srv, "a_live").ID)
	if err != nil || len(rows) == 0 {
		t.Fatalf("usage = %v, %v", rows, err)
	}
	for _, r := range rows {
		if r.TenantID != "acme" || r.UserID != guestAliceSubject {
			t.Errorf("usage landed on %s/%s", r.TenantID, r.UserID)
		}
	}
	calls := prov.calls.Load()
	past := time.Now().Add(-time.Second).UTC()
	if _, err := srv.store.GuestUpdate(ctx, "acme", guestAliceSubject, store.GuestPatch{ExpiresAt: &past, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if r := run("a_late"); r.Status != store.RunCancelled || r.StopReason != reasonOwnerGuestEnded || prov.calls.Load() != calls {
		t.Fatalf("a lapsed guest's run = %s / %q, %d more model calls", r.Status, r.StopReason, prov.calls.Load()-calls)
	}
}

// The audit trail never carries a token (RFC IP section 9).
func TestGuestAudit_CarriesNoBearer(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	f.guestToken(t)
	f.call(t, bAcmeOp, "DELETE", guestAlicePath, "")
	raw, _ := json.Marshal(f.audit.evs)
	for _, secret := range []string{bGuest, bAcmeOp, auth.HashToken(testTokenPepper, bGuest)} {
		if strings.Contains(string(raw), secret) {
			t.Error("an audit record carries a bearer or its hash")
		}
	}
}

// runListFails is a store that cannot list a user's runs.
type runListFails struct{ store.Store }

func (runListFails) ListRunsByUser(context.Context, string, string, []store.RunStatus, int, string) ([]store.Run, string, error) {
	return nil, "", errors.New("store down")
}

// A sweep that could not cancel the guest's runs leaves the membership due,
// so the next one cancels them.
func TestGuestSweep_RetriesRunsItCouldNotCancel(t *testing.T) {
	f := newGuestFixture(t)
	f.admit(t, "")
	run := f.guestToken(t)
	past := time.Now().Add(-time.Second).UTC()
	if _, err := f.st.GuestUpdate(context.Background(), "acme", guestAliceSubject, store.GuestPatch{ExpiresAt: &past, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	f.srv.store = runListFails{f.st}
	f.srv.AuthLifecycleSweep(context.Background(), time.Now())
	if _, ok := run.cancelledWith(); ok || len(f.guestEvents("guest_expired")) != 0 {
		t.Fatal("the failed sweep ended the guest")
	}
	f.srv.store = f.st
	f.srv.AuthLifecycleSweep(context.Background(), time.Now())
	f.wantGuestGone(t, run)
}
