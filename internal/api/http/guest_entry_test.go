package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IP P2: google:100 of tenant acme, signed in at home, enters cust, which
// admitted them as a guest.

const entryGuest = "guest:acme:google:100"

// newEntryFixture is an app fixture whose client opted in, with the person
// admitted to cust under guestMode.
func newEntryFixture(t *testing.T, homeMode, guestMode string) *appFixture {
	t.Helper()
	f := newAppFixture(t, homeMode)
	f.s.cfg().ResolvedAuth.Guests = config.AuthGuests{Sources: []string{"acme"}}
	f.setGuestTenants(true)
	f.admitTo(t, "cust", guestMode)
	return f
}

func (f *appFixture) setGuestTenants(on bool) {
	cs := f.s.cfg().ResolvedAuth.Clients
	for i := range cs {
		if cs[i].ID == "board" {
			cs[i].GuestTenants = on
		}
	}
}

func (f *appFixture) admitTo(t *testing.T, tenant, mode string) {
	t.Helper()
	if _, err := f.st.GuestAdmit(context.Background(), store.GuestAdmission{TenantID: tenant, HomeTenant: "acme",
		HomeSubject: "google:100", AccessMode: mode, At: time.Now().UTC(), By: "op"}); err != nil {
		t.Fatal(err)
	}
}

func inTenant(tenant string) func(url.Values) {
	return func(v url.Values) { v.Set("tenant", tenant) }
}

// enterCode runs authorize for tenant and returns the code.
func (f *appFixture) enterCode(t *testing.T, tenant string) string {
	t.Helper()
	q := appRedirect(t, f.authorize(t, appAuthorizeParams(inTenant(tenant)), true))
	if q.Get("code") == "" {
		t.Fatalf("entering %s: %v, want a code", tenant, q)
	}
	return q.Get("code")
}

// enter signs the person in to tenant and returns the access and refresh
// tokens.
func (f *appFixture) enter(t *testing.T, tenant string) (string, string) {
	t.Helper()
	rec, body := f.exchange(t, f.enterCode(t, tenant))
	if rec.Code != http.StatusOK {
		t.Fatalf("exchange = %d %s", rec.Code, rec.Body.String())
	}
	return body["access_token"].(string), body["refresh_token"].(string)
}

func (f *appFixture) entered(t *testing.T) []audit.Event {
	t.Helper()
	var out []audit.Event
	for _, e := range f.sink.events {
		if e.Action == auditGuestEntered {
			out = append(out, e)
		}
	}
	return out
}

// wantSignInOver checks that neither token of a sign-in works any more.
func (f *appFixture) wantSignInOver(t *testing.T, at, rt string) {
	t.Helper()
	if code, _ := f.bearerMe(t, at); code != http.StatusUnauthorized {
		t.Errorf("the access token = %d, want 401", code)
	}
	if rec, body := f.refresh(t, rt); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("the refresh = %d %v, want invalid_grant", rec.Code, body)
	}
}

func TestGuestEntry_TheHomeSignInGetsTheGuestsOwnTokens(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	at, rt := f.enter(t, "cust")
	code, me := f.bearerMe(t, at)
	if code != http.StatusOK || me["tenant_id"] != "cust" || me["subject"] != entryGuest || me["is_admin"] != false {
		t.Fatalf("me = %d %v", code, me)
	}
	rec, body := f.refresh(t, rt)
	if rec.Code != http.StatusOK {
		t.Fatalf("refresh = %d %v", rec.Code, body)
	}
	if code, me := f.bearerMe(t, body["access_token"].(string)); code != http.StatusOK || me["subject"] != entryGuest {
		t.Fatalf("refreshed me = %d %v", code, me)
	}

	// Each token is recorded in both tenants, and names no secret.
	evs := f.entered(t)
	if len(evs) != 4 {
		t.Fatalf("guest_entered = %+v, want two per token", evs)
	}
	for i, want := range []struct{ tenant, subject, grant string }{{"cust", entryGuest, "authorization_code"},
		{"acme", "google:100", "authorization_code"}, {"cust", entryGuest, "refresh_token"}, {"acme", "google:100", "refresh_token"}} {
		e := evs[i]
		if e.TargetTenant != want.tenant || e.TargetSubject != want.subject || e.AuthReason != want.grant || e.GuestTenant != "cust" ||
			e.GuestHomeTenant != "acme" || e.GuestHomeSubject != "google:100" || e.AuthGate != "google" || e.AuthClient != "board" {
			t.Errorf("event %d = %+v, want %v", i, e, want)
		}
	}

	// The home sign-in is a separate one, and tenant=<home> is that one.
	home := f.enterCode(t, "acme")
	rec, body = f.exchange(t, home)
	if rec.Code != http.StatusOK {
		t.Fatalf("home exchange = %d %v", rec.Code, body)
	}
	if _, me := f.bearerMe(t, body["access_token"].(string)); me["tenant_id"] != "acme" || me["subject"] != "google:100" {
		t.Fatalf("home me = %v", me)
	}
	if n := len(f.entered(t)); n != 4 {
		t.Errorf("a home sign-in was recorded as an entry (%d events)", n)
	}
}

// What a guest may do is the admitting tenant's to say, whatever their access
// mode at home; only a session narrower than its own user caps it.
func TestGuestEntry_ScopesAreTheMembershipsNotTheHomeUsers(t *testing.T) {
	for _, home := range []string{"tenant", "isolated"} {
		for _, guest := range []string{"tenant", "isolated"} {
			t.Run(home+" to "+guest, func(t *testing.T) {
				f := newEntryFixture(t, home, guest)
				at, _ := f.enter(t, "cust")
				_, me := f.bearerMe(t, at)
				want, _ := auth.GrantableUserScopes(guest)
				var got []string
				for _, sc := range me["scopes"].([]any) {
					got = append(got, sc.(string))
				}
				if !reflect.DeepEqual(got, want) {
					t.Errorf("scopes = %v, want %v", got, want)
				}
			})
		}
	}
	got, err := guestScopeCap([]string{auth.ScopeRunsRead}, "tenant")
	if err != nil || !reflect.DeepEqual(got, []string{auth.ScopeRunsRead}) {
		t.Errorf("a narrow session's cap = %v, %v; want what it holds", got, err)
	}
}

// A tenant that does not exist, one that never admitted the person and one
// where the membership is over are one answer.
func TestGuestEntry_IsRefusedWithoutAStandingMembership(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		tenant string
		setup  func(*testing.T, *appFixture)
	}{
		"a tenant that never admitted them": {"other", func(*testing.T, *appFixture) {}},
		"no tenant id":                      {"a:b c", func(*testing.T, *appFixture) {}},
		"an ended membership": {"cust", func(t *testing.T, f *appFixture) {
			if _, err := f.st.GuestEnd(ctx, "cust", entryGuest, "removed", time.Now()); err != nil {
				t.Fatal(err)
			}
		}},
		"an expired membership": {"cust", func(t *testing.T, f *appFixture) {
			past := time.Now().Add(-time.Second).UTC()
			if _, err := f.st.GuestUpdate(ctx, "cust", entryGuest, store.GuestPatch{ExpiresAt: &past, At: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
		}},
		"a home tenant no longer a source": {"cust", func(_ *testing.T, f *appFixture) {
			f.s.cfg().ResolvedAuth.Guests.Sources = []string{"elsewhere"}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEntryFixture(t, "tenant", "tenant")
			c.setup(t, f)
			q := appRedirect(t, f.authorize(t, appAuthorizeParams(inTenant(c.tenant)), true))
			if q.Get("code") != "" || q.Get("error") != "access_denied" || q.Get("error_description") != "tenant" || q.Get("state") != "st-1" {
				t.Fatalf("authorize = %v, want access_denied tenant", q)
			}
			if ev := lastEvent(t, f.sink, "oauth_refused"); ev.AuthReason != "guest_tenant" || ev.ActorTenant != "acme" {
				t.Errorf("audit = %+v", ev)
			}
		})
	}
}

// Without the opt-in, or with guests off, tenant= changes nothing.
func TestGuestEntry_TenantIsIgnoredForAClientThatDidNotOptIn(t *testing.T) {
	for name, off := range map[string]func(*appFixture){
		"no guest_tenants": func(f *appFixture) { f.setGuestTenants(false) },
		"guests off":       func(f *appFixture) { f.s.cfg().ResolvedAuth.Guests = config.AuthGuests{} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEntryFixture(t, "tenant", "tenant")
			off(f)
			for _, tenant := range []string{"cust", "other"} {
				at, _ := f.enter(t, tenant)
				if _, me := f.bearerMe(t, at); me["tenant_id"] != "acme" || me["subject"] != "google:100" {
					t.Errorf("tenant=%s: me = %v, want the home user", tenant, me)
				}
			}
		})
	}
}

// Without a session the login page takes the whole request, tenant included,
// rather than a gate hint's login that would lose it.
func TestGuestEntry_WithoutASessionTheLoginPageKeepsTheTenant(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	rec := f.authorize(t, appAuthorizeParams(inTenant("cust"), func(v url.Values) { v.Set("gate", "google") }), false)
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil || loc.Path != "/ui/login" {
		t.Fatalf("authorize = %d %q, want the login page", rec.Code, rec.Header().Get("Location"))
	}
	if back, _ := url.ParseQuery(loc.Query().Get("oauth")); back.Get("tenant") != "cust" {
		t.Fatalf("the login page's request = %v, want tenant=cust", back)
	}
}

// The gate policy asked is that of the tenant entered, at every step.
func TestGuestEntry_TheTenantsGatePolicyHolds(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	code := f.enterCode(t, "cust")
	_, rt := f.enter(t, "cust")
	f.s.cfg().ResolvedAuth.TenantPolicies = map[string][]string{"cust": {"entra"}}
	if q := appRedirect(t, f.authorize(t, appAuthorizeParams(inTenant("cust")), true)); q.Get("error") != "access_denied" || q.Get("error_description") != "gate" {
		t.Errorf("authorize = %v, want access_denied gate", q)
	}
	if rec, body := f.exchange(t, code); body["error"] != "invalid_grant" {
		t.Errorf("exchange = %d %v, want invalid_grant", rec.Code, body)
	}
	if rec, body := f.refresh(t, rt); body["error"] != "invalid_grant" {
		t.Errorf("refresh = %d %v, want invalid_grant", rec.Code, body)
	}
}

// What stops a guest's sign-in, at the exchange and after it.
func TestGuestEntry_StopsWith(t *testing.T) {
	ctx := context.Background()
	for name, c := range map[string]struct {
		do func(*testing.T, *appFixture)
		// accessStands: the cut reaches the refresh only.
		accessStands bool
	}{
		"the membership's end": {do: func(t *testing.T, f *appFixture) {
			g, err := f.st.GuestGet(ctx, "cust", entryGuest)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.endGuest(ctx, g, guestEndRemoved); err != nil {
				t.Fatal(err)
			}
		}},
		"the home user's disable": {do: func(t *testing.T, f *appFixture) {
			off := "disabled"
			if err := f.st.UserUpdate(ctx, "acme", "google:100", store.UserPatch{Status: &off}); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.endSubjectCredentials(ctx, "acme", "google:100", teardownDisable); err != nil {
				t.Fatal(err)
			}
		}},
		"a home credential change": {do: func(t *testing.T, f *appFixture) {
			if _, err := f.s.endSubjectCredentials(ctx, "acme", "google:100", teardownPasswordReset); err != nil {
				t.Fatal(err)
			}
		}},
		"the gate's unlink at home": {do: func(t *testing.T, f *appFixture) {
			g, _ := f.s.identityGate("google")
			if err := f.s.unlinkThroughGate(ctx, g, "acme", "google:100", "test"); err != nil {
				t.Fatal(err)
			}
		}},
		"the client's opt-in withdrawn": {accessStands: true, do: func(_ *testing.T, f *appFixture) { f.setGuestTenants(false) }},
	} {
		t.Run(name, func(t *testing.T) {
			f := newEntryFixture(t, "tenant", "tenant")
			code := f.enterCode(t, "cust")
			at, rt := f.enter(t, "cust")
			c.do(t, f)
			if rec, body := f.exchange(t, code); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
				t.Errorf("a code from before = %d %v, want invalid_grant", rec.Code, body)
			}
			if c.accessStands {
				if rec, body := f.refresh(t, rt); body["error"] != "invalid_grant" {
					t.Errorf("refresh = %d %v, want invalid_grant", rec.Code, body)
				}
				return
			}
			f.wantSignInOver(t, at, rt)
		})
	}
}

// A credential change at home ends the sign-ins, not the membership; and
// signing out of the session voids a code and leaves the app signed in, as
// for anyone (Amendment 1).
func TestGuestEntry_WhatASignOutAndACredentialChangeLeave(t *testing.T) {
	ctx := context.Background()
	f := newEntryFixture(t, "tenant", "tenant")
	code := f.enterCode(t, "cust")
	at, rt := f.enter(t, "cust")
	if _, err := f.st.UISessionRevokeSubject(ctx, "acme", "google:100", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if rec, body := f.exchange(t, code); body["error"] != "invalid_grant" {
		t.Errorf("a code of an ended session = %d %v", rec.Code, body)
	}
	if c, _ := f.bearerMe(t, at); c != http.StatusOK {
		t.Errorf("the app's token after a sign-out = %d, want 200", c)
	}
	if rec, body := f.refresh(t, rt); rec.Code != http.StatusOK {
		t.Errorf("the app's refresh after a sign-out = %d %v, want 200", rec.Code, body)
	}
	if _, err := f.s.endSubjectCredentials(ctx, "acme", "google:100", teardownPasswordChange); err != nil {
		t.Fatal(err)
	}
	if g, err := f.st.GuestGet(ctx, "cust", entryGuest); err != nil || !g.Live(time.Now()) {
		t.Errorf("the membership after a password change = %+v, %v; want it standing", g, err)
	}
}

func (f *appFixture) myTenants(t *testing.T, bearer string, cookie *http.Cookie) (int, []map[string]any) {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/v1/_me/tenants", nil)
	if cookie != nil {
		r = sessionReq(http.MethodGet, "/v1/_me/tenants", cookie)
	} else {
		r.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	f.s.authMiddleware(http.HandlerFunc(f.s.handleMyTenants)).ServeHTTP(rec, r)
	var body struct {
		Tenants []map[string]any `json:"tenants"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec.Code, body.Tenants
}

func TestMyTenants_ListsHomeAndLiveMemberships(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	ctx := context.Background()
	f.admitTo(t, "gone", "tenant")
	f.admitTo(t, "second", "tenant")
	past := time.Now().Add(-time.Second).UTC()
	if _, err := f.st.GuestUpdate(ctx, "gone", entryGuest, store.GuestPatch{ExpiresAt: &past, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.GroupPut(ctx, store.GroupRow{TenantID: "cust", Name: "devs"}); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(time.Hour).UTC().Truncate(time.Second)
	if _, err := f.st.GuestUpdate(ctx, "cust", entryGuest, store.GuestPatch{ExpiresAt: &until, AddGroups: []string{"devs"}, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	home := map[string]any{"tenant_id": "acme", "home": true, "subject": "google:100", "groups": []any{}}
	cust := map[string]any{"tenant_id": "cust", "home": false, "subject": entryGuest, "groups": []any{"devs"},
		"expires_at": until.Format(time.RFC3339)}
	second := map[string]any{"tenant_id": "second", "home": false, "subject": entryGuest, "groups": []any{}}
	homeApp, _ := f.signIn(t)
	guestApp, _ := f.enter(t, "cust")
	check := func(name string, code int, got []map[string]any, want ...map[string]any) {
		t.Helper()
		if code != http.StatusOK || !slices.EqualFunc(got, want, func(a, b map[string]any) bool { return reflect.DeepEqual(a, b) }) {
			t.Errorf("%s = %d %v, want %v", name, code, got, want)
		}
	}
	code, got := f.myTenants(t, "", f.cookie)
	check("the session", code, got, home, cust, second)
	code, got = f.myTenants(t, homeApp, nil)
	check("the app's home token", code, got, home, cust, second)
	// The tenant entered does not learn where else the person works.
	code, got = f.myTenants(t, guestApp, nil)
	check("the guest's token", code, got, cust)
	f.setGuestTenants(false)
	code, got = f.myTenants(t, homeApp, nil)
	check("an app that did not opt in", code, got, home)

	f.s.cfg().ResolvedAuth.Guests = config.AuthGuests{}
	if code, _ := f.myTenants(t, "", f.cookie); code != http.StatusNotFound {
		t.Errorf("with guests off = %d, want 404", code)
	}
}
