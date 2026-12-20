package http

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// RFC IP P4: the Web UI session of google:100 of tenant acme works in cust.

// ui sends a request of the Web UI through the real mux, with the session
// cookie and the tenant cookie (nil for none).
func (f *appFixture) ui(t *testing.T, method, path, body string, tenant *http.Cookie, opts ...loginOpt) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.AddCookie(f.cookie)
	if tenant != nil {
		r.AddCookie(tenant)
	}
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("User-Agent", testUA)
	r.Header.Set(uiRequestHeader, "1")
	for _, o := range opts {
		o(r)
	}
	rec := httptest.NewRecorder()
	f.s.Mux().ServeHTTP(rec, r)
	out := map[string]any{}
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec, out
}

func (f *appFixture) switchTo(t *testing.T, tenant string, cur *http.Cookie) (*httptest.ResponseRecorder, *http.Cookie) {
	t.Helper()
	rec, _ := f.ui(t, http.MethodPost, "/v1/_me/tenant", `{"tenant_id":"`+tenant+`"}`, cur)
	for _, name := range []string{guestTenantCookieSecure, guestTenantCookiePlain} {
		if c := cookieNamed(rec, name); c != nil && c.Value != "" {
			return rec, c
		}
	}
	return rec, nil
}

func (f *appFixture) mustSwitch(t *testing.T, tenant string) *http.Cookie {
	t.Helper()
	rec, c := f.switchTo(t, tenant, nil)
	if rec.Code != http.StatusOK || c == nil {
		t.Fatalf("entering %s = %d %s, cookie %v", tenant, rec.Code, rec.Body.String(), c)
	}
	return c
}

func (f *appFixture) wantMe(t *testing.T, tenantCookie *http.Cookie, tenant, subject string) map[string]any {
	t.Helper()
	rec, me := f.ui(t, http.MethodGet, "/v1/_me", "", tenantCookie)
	if rec.Code != http.StatusOK || me["tenant_id"] != tenant || me["subject"] != subject {
		t.Fatalf("me = %d %v, want %s of %s", rec.Code, me, subject, tenant)
	}
	return me
}

func TestWebUITenant_TheSessionActsAsTheGuestAndGoesHome(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	c := f.mustSwitch(t, "cust")
	if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Path != "/" {
		t.Errorf("cookie = %+v, want HttpOnly, SameSite=Strict, Path=/", c)
	}
	me := f.wantMe(t, c, "cust", entryGuest)
	if a, _ := me["auth"].(map[string]any); a["home_tenant"] != "acme" || a["gate"] != "google" {
		t.Errorf("auth = %v, want the home tenant and gate", me["auth"])
	}
	evs := f.entered(t)
	if len(evs) != 2 || evs[0].TargetTenant != "cust" || evs[1].TargetTenant != "acme" || evs[0].AuthReason != guestGrantWebUI ||
		evs[0].GuestHomeSubject != "google:100" || evs[0].AuthGate != "google" {
		t.Errorf("guest_entered = %+v, want one per tenant", evs)
	}
	// The picker still lists every tenant of the person.
	rec, body := f.ui(t, http.MethodGet, "/v1/_me/tenants", "", c)
	if ts, _ := body["tenants"].([]any); rec.Code != http.StatusOK || len(ts) != 2 {
		t.Errorf("tenants from cust = %d %v, want home and cust", rec.Code, body)
	}
	// An app asking for the plain sign-in still gets the home user.
	if rec, _ := f.ui(t, http.MethodGet, "/v1/_oauth/authorize?"+appAuthorizeParams().Encode(), "", c); rec.Code != http.StatusSeeOther {
		t.Errorf("authorize = %d", rec.Code)
	} else if _, body := f.exchange(t, appRedirect(t, rec).Get("code")); body["access_token"] == nil {
		t.Errorf("exchange = %v", body)
	} else if _, me := f.bearerMe(t, body["access_token"].(string)); me["tenant_id"] != "acme" {
		t.Errorf("the app's tenant = %v, want acme", me["tenant_id"])
	}

	rec, _ = f.switchTo(t, "acme", c)
	gone := cookieNamed(rec, c.Name)
	if rec.Code != http.StatusOK || gone == nil || gone.MaxAge >= 0 {
		t.Fatalf("going home = %d, cookie %v, want it deleted", rec.Code, gone)
	}
	f.wantMe(t, nil, "acme", "google:100")
}

func TestWebUITenant_ScopesAreTheMembershipsNeverAnOperators(t *testing.T) {
	for _, mode := range []string{"tenant", "isolated"} {
		t.Run(mode, func(t *testing.T) {
			f := newEntryFixture(t, "isolated", mode)
			// An owner binding makes an ordinary user its tenant's operator.
			if _, err := f.st.AclBindingPut(context.Background(), ownerBinding("cust", entryGuest, "op")); err != nil {
				t.Fatal(err)
			}
			me := f.wantMe(t, f.mustSwitch(t, "cust"), "cust", entryGuest)
			want, _ := auth.GrantableUserScopes(mode)
			var got []string
			for _, sc := range me["scopes"].([]any) {
				got = append(got, sc.(string))
			}
			if strings.Join(got, " ") != strings.Join(want, " ") || me["is_admin"] != false {
				t.Errorf("scopes = %v admin=%v, want %v", got, me["is_admin"], want)
			}
		})
	}
}

// Whatever ends the membership refuses the next request, and never turns it
// into one of the home tenant's.
func TestWebUITenant_AnEndedMembershipRefusesAndNeverFallsBackHome(t *testing.T) {
	ctx := context.Background()
	for name, end := range map[string]func(t *testing.T, f *appFixture){
		"removed": func(t *testing.T, f *appFixture) {
			if _, err := f.st.GuestEnd(ctx, "cust", entryGuest, guestEndRemoved, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
		},
		"expired": func(t *testing.T, f *appFixture) {
			past := time.Now().Add(-time.Second).UTC()
			if _, err := f.st.GuestUpdate(ctx, "cust", entryGuest, store.GuestPatch{ExpiresAt: &past, At: time.Now().UTC()}); err != nil {
				t.Fatal(err)
			}
		},
		"source delisted": func(_ *testing.T, f *appFixture) {
			f.s.cfg().ResolvedAuth.Guests = config.AuthGuests{Sources: []string{"other"}}
		},
		"guests off": func(_ *testing.T, f *appFixture) { f.s.cfg().ResolvedAuth.Guests = config.AuthGuests{} },
	} {
		t.Run(name, func(t *testing.T) {
			f := newEntryFixture(t, "tenant", "tenant")
			c := f.mustSwitch(t, "cust")
			end(t, f)
			for _, path := range []string{"/v1/_me", "/v1/_users"} {
				rec, body := f.ui(t, http.MethodGet, path, "", c)
				if rec.Code != http.StatusForbidden || body["code"] != tenantRefusedEnded || rec.Header().Get(uiTenantRefusedHeader) != tenantRefusedEnded {
					t.Errorf("GET %s = %d %v, want 403 %s", path, rec.Code, body, tenantRefusedEnded)
				}
			}
			if rec, _ := f.switchTo(t, "cust", c); rec.Code != http.StatusForbidden {
				t.Errorf("entering again = %d, want 403", rec.Code)
			}
			if rec, _ := f.switchTo(t, "", c); rec.Code != http.StatusOK {
				t.Errorf("going home = %d, want 200", rec.Code)
			}
			f.wantMe(t, nil, "acme", "google:100")
		})
	}
}

func TestWebUITenant_AnEndedSessionEndsTheGuestToo(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	c := f.mustSwitch(t, "cust")
	if _, err := f.st.UISessionRevokeSubject(context.Background(), "acme", "google:100", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if rec, _ := f.ui(t, http.MethodGet, "/v1/_me", "", c); rec.Code != http.StatusUnauthorized {
		t.Errorf("after the session ended = %d, want 401", rec.Code)
	}
}

func TestWebUITenant_TheTenantsGatePolicyHolds(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	c := f.mustSwitch(t, "cust")
	f.s.cfg().ResolvedAuth.TenantPolicies = map[string][]string{"cust": {"entra"}}
	f.s.tenantPolicyCache.flush() // as the reload that brings a new policy does
	if rec, _ := f.ui(t, http.MethodGet, "/v1/_me", "", c); rec.Code != http.StatusForbidden {
		t.Errorf("under a policy without the home gate = %d, want 403", rec.Code)
	}
	if rec, _ := f.switchTo(t, "cust", nil); rec.Code != http.StatusForbidden {
		t.Errorf("entering under it = %d, want 403", rec.Code)
	}
}

func TestWebUITenant_RefusesATenantThatDidNotAdmitThePerson(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	f.s.cfg().ResolvedAuth.Guests = config.AuthGuests{Sources: []string{"acme"}}
	for _, tenant := range []string{"other", "nowhere"} {
		rec, c := f.switchTo(t, tenant, nil)
		if rec.Code != http.StatusForbidden || c != nil || !strings.Contains(rec.Body.String(), "guest_entry_refused") {
			t.Errorf("entering %s = %d %s, cookie %v", tenant, rec.Code, rec.Body.String(), c)
		}
	}
}

// The cookie is bound to the session it was chosen in: a planted or edited one
// is no choice at all.
func TestWebUITenant_ACookieOfAnotherSessionIsIgnored(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	c := f.mustSwitch(t, "cust")
	other, _ := identityLoginSession(t, f.s, "100", time.Now())
	f.cookie = other
	f.wantMe(t, c, "acme", "google:100")
	forged := *c
	forged.Value = "cust." + strings.Repeat("0", 64)
	f.wantMe(t, &forged, "acme", "google:100")
}

func TestWebUITenant_ATabOfAnotherTenantIsRefused(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	c := f.mustSwitch(t, "cust")
	shown := func(tenant string) loginOpt {
		return func(r *http.Request) { r.Header.Set(uiTenantHeader, tenant) }
	}
	for _, tc := range []struct {
		cookie *http.Cookie
		shown  string
		want   int
	}{{c, "cust", 200}, {c, "acme", 409}, {nil, "acme", 200}, {nil, "cust", 409}} {
		rec, _ := f.ui(t, http.MethodGet, "/v1/_me", "", tc.cookie, shown(tc.shown))
		if rec.Code != tc.want || (tc.want == 409 && rec.Header().Get(uiTenantRefusedHeader) != tenantRefusedSwitched) {
			t.Errorf("entered=%v, page shows %s: %d, want %d", tc.cookie != nil, tc.shown, rec.Code, tc.want)
		}
	}
	// The switch itself works from any tab.
	if rec, _ := f.ui(t, http.MethodPost, "/v1/_me/tenant", `{"tenant_id":"acme"}`, c, shown("acme")); rec.Code != http.StatusOK {
		t.Errorf("switch from a stale tab = %d, want 200", rec.Code)
	}
}

// What acts on the person's own sign-in is not reachable from another tenant.
func TestWebUITenant_TheHomeAccountIsNotManagedFromAGuestTenant(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	f.s.cfg().ResolvedAuth.Passkeys = &config.AuthPasskeyRP{}
	c := f.mustSwitch(t, "cust")
	for _, rt := range [][2]string{{"GET", "/v1/_auth/account"}, {"POST", "/v1/_auth/password"}, {"GET", "/v1/_auth/passkeys"},
		{"POST", "/v1/_users/" + entryGuest + "/identities"}} {
		if rec, body := f.ui(t, rt[0], rt[1], `{}`, c); rec.Code != http.StatusForbidden || body["code"] != "home_tenant_required" {
			t.Errorf("%s %s = %d %s, want 403", rt[0], rt[1], rec.Code, rec.Body.String())
		}
	}
}

func TestWebUITenant_OnlyAWebUISessionSwitches(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	at, _ := f.signIn(t)
	r := httptest.NewRequest(http.MethodPost, "/v1/_me/tenant", strings.NewReader(`{"tenant_id":"cust"}`))
	r.Header.Set("Authorization", "Bearer "+at)
	rec := httptest.NewRecorder()
	f.s.Mux().ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Errorf("a bearer = %d, cookies %v, want 403 and none", rec.Code, rec.Result().Cookies())
	}
	rec, _ = f.ui(t, http.MethodPost, "/v1/_me/tenant", `{"tenant_id":"cust"}`, nil, func(r *http.Request) { r.Header.Del(uiRequestHeader) })
	if rec.Code != http.StatusForbidden || len(rec.Result().Cookies()) != 0 {
		t.Errorf("without the CSRF header = %d, want 403", rec.Code)
	}
}

func TestWebUITenant_ATicketIsTheGuestsAndEndsWithTheMembership(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	c := f.mustSwitch(t, "cust")
	r := sessionReq(http.MethodPost, clientToolsTicketPath, f.cookie)
	r.AddCookie(c)
	p, ui, ok := f.s.authenticateRequest(r)
	if !ok || p.TenantID != "cust" {
		t.Fatalf("principal = %+v %v", p, ok)
	}
	claims, err := f.s.ticketBinding(r.WithContext(withUIAuth(r.Context(), *ui)), p)
	if err != nil {
		t.Fatal(err)
	}
	if got, reason := f.s.ticketHolder(r, claims); reason != "" || got.TenantID != "cust" || got.Subject != entryGuest {
		t.Errorf("holder = %s of %s (%s), want the guest", got.Subject, got.TenantID, reason)
	}
	if _, err := f.st.GuestEnd(context.Background(), "cust", entryGuest, guestEndRemoved, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, reason := f.s.ticketHolder(r, claims); reason != "guest_access_ended" {
		t.Errorf("after the end = %q, want guest_access_ended", reason)
	}
}

// A stream opened as the guest asks again who its request is. Once the
// membership is over that is nobody, never the home user.
func TestWebUITenant_AnOpenFeedEndsWithTheMembership(t *testing.T) {
	f := newEntryFixture(t, "tenant", "tenant")
	c := f.mustSwitch(t, "cust")
	r := sessionReq(http.MethodGet, "/v1/_document/feed", f.cookie)
	r = r.WithContext(authz.WithMode(r.Context(), authz.ModeCompat)) // as authMiddleware does
	r.AddCookie(c)
	if p, err := f.s.reauthenticateFeed(r); err != nil || p.TenantID != "cust" {
		t.Fatalf("while the membership stands = %s, %v, want cust", p.TenantID, err)
	}
	if _, err := f.st.GuestEnd(context.Background(), "cust", entryGuest, guestEndRemoved, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if p, err := f.s.reauthenticateFeed(r); err == nil {
		t.Errorf("after its end the feed goes on as %s of %s", p.Subject, p.TenantID)
	}
	if p, ui, ok := f.s.authenticateRequest(r); !ok || ui.refused != tenantRefusedEnded || p.Subject != "" || len(p.Scopes) != 0 {
		t.Errorf("a refused request carries %s of %s %v (refused %q)", p.Subject, p.TenantID, p.Scopes, ui.refused)
	}
}
