package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate/oidc/oidctest"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// linkFixture: an OIDC gate "idp" (the one being linked) and an identity gate
// "google" the user is signed in through.
func linkFixture(t *testing.T, idpMap config.AuthIdentityMap) (*oidcFixture, *http.Cookie, string) {
	t.Helper()
	f := newOIDCFixture(t, idpMap, nil)
	f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates,
		identityGateCfg("google", config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}))
	c, out := identityLoginSession(t, f.s, "900", time.Now())
	return f, c, out.Subject
}

func linkReq(c *http.Cookie, subject, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/_users/"+subject+"/identities", strings.NewReader(body))
	r.Pattern = "POST /v1/_users/{subject}/identities"
	r.SetPathValue("subject", subject)
	if c != nil {
		r.AddCookie(c)
	}
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("User-Agent", testUA)
	r.Header.Set(uiRequestHeader, "1")
	return r
}

// startLink posts the link request through the middleware.
func (f *oidcFixture) startLink(t *testing.T, r *http.Request) (*httptest.ResponseRecorder, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	f.s.authMiddleware(http.HandlerFunc(f.s.handleLinkUserIdentity)).ServeHTTP(rec, r)
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	return rec, body["redirect"]
}

// RFC FA D14: linking takes a fresh sign-in at both gates in one browser,
// and afterwards the provider account signs in as the existing user.
func TestLink_FreshReauthThroughBothGatesLinksTheAccount(t *testing.T) {
	f, c, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "acme"})
	rec, redirect := f.startLink(t, linkReq(c, subject, `{"gate":"idp"}`))
	if rec.Code != http.StatusOK || redirect == "" {
		t.Fatalf("start link = %d %s", rec.Code, rec.Body.String())
	}
	lc := cookieNamed(rec, loginCookiePlain)
	cb := f.authorize(t, redirect)
	if f.p.LastAuthorize.Get("prompt") != "login" || f.p.LastAuthorize.Get("max_age") != "0" {
		t.Fatalf("the provider was not asked to re-authenticate: %v", f.p.LastAuthorize)
	}
	done := f.complete(t, cb, lc)
	if done.Header().Get("Location") != "/ui/account?linked=idp" {
		t.Fatalf("link callback = %d %q", done.Code, done.Header().Get("Location"))
	}
	if cookieNamed(done, sessionCookiePlain) != nil {
		t.Fatal("a link callback started a new session")
	}
	id, err := f.st.UserIdentityGet(context.Background(), "idp", f.p.Issuer, "u-1")
	if err != nil || id.Subject != subject || id.TenantID != "acme" {
		t.Fatalf("linked identity = %+v %v", id, err)
	}
	// Signing in through idp now lands on the existing user.
	login, _, _ := f.login(t, "")
	_, me := meOf(t, f.s, cookieNamed(login, sessionCookiePlain))
	if me["subject"] != subject {
		t.Fatalf("idp login as %v, want %s", me["subject"], subject)
	}
	if ev := lastEvent(t, f.sink, "auth_identity_linked"); ev.TargetSubject != subject || ev.AuthGate != "idp" {
		t.Fatalf("audit = %+v", ev)
	}
}

// RFC FA §8: linking without a re-authentication is refused — a stale
// session, a provider that did not re-authenticate, a bearer instead of a
// session, or someone else's subject.
func TestLink_WithoutReauthIsRefused(t *testing.T) {
	t.Run("stale session", func(t *testing.T) {
		f := newOIDCFixture(t, config.AuthIdentityMap{Tenant: "acme"}, nil)
		f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates,
			identityGateCfg("google", config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}))
		c, out := identityLoginSession(t, f.s, "901", time.Now().Add(-time.Hour))
		rec, _ := f.startLink(t, linkReq(c, out.Subject, `{"gate":"idp"}`))
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "reauth_required") {
			t.Fatalf("stale = %d %s", rec.Code, rec.Body.String())
		}
	})
	t.Run("provider did not re-authenticate", func(t *testing.T) {
		f, c, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "acme"})
		f.p.Set(func(p *oidctest.Provider) {
			p.Mutate = func(m map[string]any) { m["auth_time"] = time.Now().Add(-3 * time.Hour).Unix() }
		})
		rec, redirect := f.startLink(t, linkReq(c, subject, `{"gate":"idp"}`))
		done := f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain))
		if loc := done.Header().Get("Location"); !strings.Contains(loc, "error=login_failed") {
			t.Fatalf("callback = %q", loc)
		}
		if _, err := f.st.UserIdentityGet(context.Background(), "idp", f.p.Issuer, "u-1"); !isNotFound(err) {
			t.Fatal("linked without a fresh provider authentication")
		}
	})
	t.Run("bearer, not a session", func(t *testing.T) {
		f, _, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "acme"})
		r := linkReq(nil, subject, `{"gate":"idp"}`)
		r.Header.Set("Authorization", "Bearer legacy")
		rec, _ := f.startLink(t, r)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("bearer = %d", rec.Code)
		}
	})
	t.Run("another user", func(t *testing.T) {
		f, c, _ := linkFixture(t, config.AuthIdentityMap{Tenant: "acme"})
		rec, _ := f.startLink(t, linkReq(c, "someone-else", `{"gate":"idp"}`))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("other subject = %d", rec.Code)
		}
	})
}

func TestLink_RefusesAnAccountOfAnotherTenantOrAlreadyLinked(t *testing.T) {
	t.Run("other tenant", func(t *testing.T) {
		f, c, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "other"})
		rec, redirect := f.startLink(t, linkReq(c, subject, `{"gate":"idp"}`))
		done := f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain))
		if !strings.Contains(done.Header().Get("Location"), "link_error") {
			t.Fatalf("callback = %q", done.Header().Get("Location"))
		}
	})
	t.Run("already another user's", func(t *testing.T) {
		f, c, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "acme"})
		if err := f.st.UserIdentityCreate(context.Background(), store.UserIdentityRow{TenantID: "acme", Subject: "bob",
			Gate: "idp", Issuer: f.p.Issuer, ExternalSubject: "u-1"}); err != nil {
			t.Fatal(err)
		}
		rec, redirect := f.startLink(t, linkReq(c, subject, `{"gate":"idp"}`))
		done := f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain))
		if !strings.Contains(done.Header().Get("Location"), "link_error") {
			t.Fatalf("callback = %q", done.Header().Get("Location"))
		}
		if id, _ := f.st.UserIdentityGet(context.Background(), "idp", f.p.Issuer, "u-1"); id.Subject != "bob" {
			t.Fatal("the link moved bob's account")
		}
	})
	t.Run("the session ended meanwhile", func(t *testing.T) {
		f, c, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "acme"})
		rec, redirect := f.startLink(t, linkReq(c, subject, `{"gate":"idp"}`))
		out := httptest.NewRecorder()
		f.s.handleAuthLogout(out, sessionReq(http.MethodPost, "/v1/_auth/logout", c))
		done := f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain))
		if !strings.Contains(done.Header().Get("Location"), "link_error") {
			t.Fatalf("callback = %q", done.Header().Get("Location"))
		}
	})
}

// Unlinking ends the sessions made through that identity, and the list
// shows what is linked.
func TestUnlink_EndsTheIdentitysSessions(t *testing.T) {
	f := newOIDCFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	login, _, _ := f.login(t, "")
	sc := cookieNamed(login, sessionCookiePlain)
	list := httptest.NewRecorder()
	lr := sessionReq(http.MethodGet, "/v1/_users/idp:u-1/identities", sc)
	lr.SetPathValue("subject", "idp:u-1")
	lr.Pattern = "GET /v1/_users/{subject}/identities"
	f.s.authMiddleware(http.HandlerFunc(f.s.handleListUserIdentities)).ServeHTTP(list, lr)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"gate":"idp"`) {
		t.Fatalf("list = %d %s", list.Code, list.Body.String())
	}
	del := httptest.NewRecorder()
	dr := sessionReq(http.MethodDelete, "/v1/_users/idp:u-1/identities/idp", sc)
	dr.SetPathValue("subject", "idp:u-1")
	dr.SetPathValue("gate", "idp")
	dr.Pattern = "DELETE /v1/_users/{subject}/identities/{gate}"
	f.s.authMiddleware(http.HandlerFunc(f.s.handleUnlinkUserIdentity)).ServeHTTP(del, dr)
	if del.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", del.Code, del.Body.String())
	}
	if code, _ := meOf(t, f.s, sc); code != http.StatusUnauthorized {
		t.Fatalf("session after unlink = %d", code)
	}
}

// Unlinking also ends what was signed in through the identity outside the Web
// UI: an app's access and refresh tokens, a device login's token (issued with
// the approving session's gate, as issueDeviceToken does) and a code not yet
// exchanged. Sign-ins through another gate stand, and naming a gate the user
// has no identity at ends nothing.
func TestUnlink_EndsTheAppAndDeviceSignInsMadeThroughTheIdentity(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := context.Background()
	unlink := func(gate string) *httptest.ResponseRecorder {
		r := sessionReq(http.MethodDelete, "/v1/_users/google:100/identities/"+gate, f.cookie)
		r.SetPathValue("subject", "google:100")
		r.SetPathValue("gate", gate)
		r.Pattern = "DELETE /v1/_users/{subject}/identities/{gate}"
		rec := httptest.NewRecorder()
		f.s.authMiddleware(http.HandlerFunc(f.s.handleUnlinkUserIdentity)).ServeHTTP(rec, r)
		return rec
	}
	access, refresh := f.signIn(t)
	deviceTok, _, err := f.s.issueGateToken(ctx, "acme", "google:100", "google", time.Hour, auth.Restrictions{})
	if err != nil {
		t.Fatal(err)
	}
	code := f.code(t)
	now := time.Now().UTC()
	if err := f.st.OAuthFamilyCreate(ctx, store.OAuthFamilyRow{FamilyID: "fam-entra", ClientID: "board", TenantID: "acme",
		Subject: "google:100", Gate: "entra", CreatedAt: now, LastUsedAt: now, IdleExpiresAt: now.Add(time.Hour),
		AbsoluteExpiresAt: now.Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	entraStands := func(when string) {
		t.Helper()
		if fam, err := f.st.OAuthFamilyGet(ctx, "fam-entra"); err != nil || !fam.RevokedAt.IsZero() {
			t.Fatalf("%s ended the sign-in made through another gate: %+v %v", when, fam, err)
		}
	}

	if rec := unlink("entra"); rec.Code != http.StatusNotFound {
		t.Fatalf("unlink of a gate with no identity = %d %s, want 404", rec.Code, rec.Body.String())
	}
	entraStands("a 404")
	for name, tok := range map[string]string{"app": access, "device": deviceTok} {
		if code, _ := f.bearerMe(t, tok); code != http.StatusOK {
			t.Fatalf("the %s token before the unlink = %d", name, code)
		}
	}

	if rec := unlink("google"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	for name, tok := range map[string]string{"app": access, "device": deviceTok} {
		if code, _ := f.bearerMe(t, tok); code != http.StatusUnauthorized {
			t.Errorf("the %s token after the unlink = %d, want 401", name, code)
		}
	}
	if rec, body := f.refresh(t, refresh); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("refresh after the unlink = %d %v, want invalid_grant", rec.Code, body)
	}
	if rec, body := f.exchange(t, code); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("a code from before the unlink = %d %v, want invalid_grant", rec.Code, body)
	}
	entraStands("the unlink")
	if u, err := f.st.UserGet(ctx, "acme", "google:100"); err != nil || u.Status != "active" {
		t.Errorf("the user after the unlink = %+v %v, want active", u, err)
	}
	if ev := lastEvent(t, f.sink, "auth_identity_unlinked"); ev.AuthGate != "google" || ev.ActorSubject != "google:100" {
		t.Errorf("audit = %+v", ev)
	}
}

func TestIdentityRoutes_AreSelfServiceButNotOtherUsers(t *testing.T) {
	alice := auth.Principal{TenantID: "acme", Subject: "a", Scopes: []string{auth.ScopeRunsRead}}
	req := func(pattern, subject string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.Pattern = pattern
		r.SetPathValue("subject", subject)
		return r
	}
	for p := range ownIdentityPatterns {
		if !ownIdentityRequest(alice, req(p, "a")) {
			t.Errorf("%s not self-service for its own subject", p)
		}
		if ownIdentityRequest(alice, req(p, "b")) {
			t.Errorf("%s self-service for another subject", p)
		}
	}
	legacy := alice
	legacy.Legacy = true
	if ownIdentityRequest(alice, req("DELETE /v1/_users/{subject}", "a")) || ownIdentityRequest(legacy, req("GET /v1/_users/{subject}/identities", "a")) {
		t.Error("self-service reaches too far")
	}
	// A member listing another user's identities is an opaque miss.
	f := newOIDCFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}, nil)
	login, _, _ := f.login(t, "")
	r := sessionReq(http.MethodGet, "/v1/_users/bob/identities", cookieNamed(login, sessionCookiePlain))
	r.SetPathValue("subject", "bob")
	r.Pattern = "GET /v1/_users/{subject}/identities"
	rec := httptest.NewRecorder()
	f.s.authMiddleware(http.HandlerFunc(f.s.handleListUserIdentities)).ServeHTTP(rec, r)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusNotFound {
		t.Fatalf("other user's identities = %d", rec.Code)
	}
}

// RFC HD: a user whose name is in a gate's own namespace ("idp:<value>")
// links at that gate only the provider account its name is made from, since
// same_subject_as reads the name's value as the person's id there. Linking
// another person's account into it is refused; the matching one links.
func TestLink_ASubjectInTheGatesNamespaceTakesOnlyTheAccountItNames(t *testing.T) {
	for name, tc := range map[string]struct {
		subject string
		linked  bool
	}{
		"another person's account": {"idp:someone-else", false},
		"the account it names":     {"idp:u-1", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOIDCFixture(t, config.AuthIdentityMap{Tenant: "acme"}, nil)
			f.s.cfg().ResolvedAuth.Gates = append(f.s.cfg().ResolvedAuth.Gates,
				identityGateCfg("google", config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto}))
			ctx := context.Background()
			if err := f.st.UserCreate(ctx, store.UserRow{TenantID: "acme", Subject: tc.subject, AccessMode: "isolated",
				Status: "active", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			if err := f.st.UserIdentityCreate(ctx, store.UserIdentityRow{TenantID: "acme", Subject: tc.subject,
				Gate: "google", Issuer: testIssuer, ExternalSubject: "902", CreatedAt: time.Now()}); err != nil {
				t.Fatal(err)
			}
			c, out := identityLoginSession(t, f.s, "902", time.Now())
			if out.Subject != tc.subject {
				t.Fatalf("signed in as %q, want %q", out.Subject, tc.subject)
			}
			rec, redirect := f.startLink(t, linkReq(c, tc.subject, `{"gate":"idp"}`))
			if rec.Code != http.StatusOK {
				t.Fatalf("start link = %d %s", rec.Code, rec.Body.String())
			}
			f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain))
			_, err := f.st.UserIdentityGet(ctx, "idp", f.p.Issuer, "u-1")
			if linked := err == nil; linked != tc.linked {
				t.Fatalf("linked = %v (%v), want %v", linked, err, tc.linked)
			}
		})
	}
}

// unlinkAsOperator is a tenant operator's DELETE of a user's google identity.
func (f *appFixture) unlinkAsOperator(t *testing.T, subject string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodDelete, "/v1/_users/"+subject+"/identities/google", nil)
	r.SetPathValue("subject", subject)
	r.SetPathValue("gate", "google")
	r.Pattern = "DELETE /v1/_users/{subject}/identities/{gate}"
	r = r.WithContext(auth.WithPrincipal(r.Context(), auth.Principal{TenantID: "acme", Subject: "ops", TokenDefID: "t-ops",
		Scopes: []string{auth.ScopeTenant}}))
	rec := httptest.NewRecorder()
	f.s.handleUnlinkUserIdentity(rec, r)
	return rec
}

// An operator unlinks another user: that user's sign-ins end, and the same
// subject name in another tenant, who is someone else, keeps theirs.
func TestUnlink_ByAnOperatorEndsThatTenantsUserOnly(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := context.Background()
	access, refresh := f.signIn(t)
	now := time.Now().UTC()
	if err := f.st.OAuthFamilyCreate(ctx, store.OAuthFamilyRow{FamilyID: "fam-globex", ClientID: "board", TenantID: "globex",
		Subject: "google:100", Gate: "google", CreatedAt: now, LastUsedAt: now, IdleExpiresAt: now.Add(time.Hour),
		AbsoluteExpiresAt: now.Add(24 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	if code, _ := f.bearerMe(t, access); code != http.StatusUnauthorized {
		t.Errorf("the app token after the unlink = %d, want 401", code)
	}
	if rec, _ := f.refresh(t, refresh); rec.Code != http.StatusBadRequest {
		t.Errorf("refresh after the unlink = %d, want 400", rec.Code)
	}
	if fam, err := f.st.OAuthFamilyGet(ctx, "fam-globex"); err != nil || !fam.RevokedAt.IsZero() {
		t.Errorf("the other tenant's user of that name lost their sign-in: %+v %v", fam, err)
	}
	if ev := lastEvent(t, f.sink, "auth_identity_unlinked"); ev.ActorSubject != "ops" || ev.TargetSubject != "google:100" || ev.DeleteCounts["app_sign_ins"] != 1 {
		t.Errorf("audit = %+v", ev)
	}
}

// signInError signs in through the google gate and returns the refusal.
func (f *appFixture) signInError(sub string) error {
	g, _ := f.s.identityGate("google")
	_, err := f.s.provisionOrRefuse(context.Background(), g, assertion(sub, nil), "")
	return err
}

// relinkAs is an operator's POST that links google:100's google account again.
func (f *appFixture) relinkAs(p auth.Principal, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/v1/_users/google:100/identities", strings.NewReader(body))
	r.SetPathValue("subject", "google:100")
	r.Pattern = "POST /v1/_users/{subject}/identities"
	r = r.WithContext(auth.WithPrincipal(r.Context(), p))
	rec := httptest.NewRecorder()
	f.s.handleLinkUserIdentity(rec, r)
	return rec
}

func opsOf(tenant string) auth.Principal {
	return auth.Principal{TenantID: tenant, Subject: "ops", TokenDefID: "t-ops", Scopes: []string{auth.ScopeTenant}}
}

// The gate names this same user for the account, and would link it again: an
// unlinked account stays out until an operator says otherwise. Other accounts
// of the gate are not touched.
func TestUnlink_TheAccountStaysOutUntilAnOperatorLinksItAgain(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := context.Background()
	if rec := f.relinkAs(opsOf("acme"), `{"gate":"google"}`); rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "link_needs_own_session") {
		t.Fatalf("an operator's link of an account never unlinked = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	if err := f.signInError("100"); !errors.Is(err, errAccountUnlinked) || !errors.Is(err, errIdentityRefused) {
		t.Fatalf("the next sign-in = %v, want it refused as unlinked", err)
	}
	if ids, err := f.st.UserIdentityListSubject(ctx, "acme", "google:100"); err != nil || len(ids) != 0 {
		t.Fatalf("%d identities (%v), want none", len(ids), err)
	}
	if err := f.signInError("101"); err != nil {
		t.Fatalf("another account of the gate = %v", err)
	}

	list := httptest.NewRecorder()
	lr := httptest.NewRequest(http.MethodGet, "/v1/_users/google:100/identities", nil)
	lr.SetPathValue("subject", "google:100")
	f.s.handleListUserIdentities(list, lr.WithContext(auth.WithPrincipal(ctx, opsOf("acme"))))
	if !strings.Contains(list.Body.String(), `"unlinked":[{"gate":"google"`) || !strings.Contains(list.Body.String(), `"external_subject":"100"`) {
		t.Errorf("list = %d %s, want the unlinked account in it", list.Code, list.Body.String())
	}

	// Another tenant's operator has no such user; a member is no operator.
	if rec := f.relinkAs(opsOf("globex"), `{"gate":"google"}`); rec.Code != http.StatusForbidden {
		t.Errorf("another tenant's operator = %d %s, want 403", rec.Code, rec.Body.String())
	}
	member := auth.Principal{TenantID: "acme", Subject: "bob", Scopes: []string{auth.ScopeRunsRead}}
	if rec := f.relinkAs(member, `{"gate":"google"}`); rec.Code != http.StatusForbidden {
		t.Errorf("a member = %d %s, want 403", rec.Code, rec.Body.String())
	}
	if err := f.signInError("100"); !errors.Is(err, errAccountUnlinked) {
		t.Fatalf("after the refused links = %v, want still unlinked", err)
	}

	rec := f.relinkAs(opsOf("acme"), `{"gate":"google"}`)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"external_subject":"100"`) {
		t.Fatalf("link again = %d %s", rec.Code, rec.Body.String())
	}
	if ev := lastEvent(t, f.sink, "auth_identity_linked"); ev.ActorSubject != "ops" || ev.TargetSubject != "google:100" || ev.AuthGate != "google" {
		t.Errorf("audit = %+v", ev)
	}
	if _, out := identityLoginSession(t, f.s, "100", time.Now()); out.Subject != "google:100" || out.TenantID != "acme" {
		t.Errorf("the sign-in after the link = %+v", out)
	}
}

// Letting the account back in is a grant: with the audit store down it is
// refused and the account stays out.
func TestRelink_IsRefusedWhenItsAuditRecordCannotBeWritten(t *testing.T) {
	f := newAppFixture(t, "tenant")
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	f.s.tokenAudit = failingSink{errAuditDown}
	rec := f.relinkAs(opsOf("acme"), `{"gate":"google"}`)
	wantAuditUnavailable(t, "linking an account again", rec.Code, rec.Body.String())
	if err := f.signInError("100"); !errors.Is(err, errAccountUnlinked) {
		t.Errorf("the sign-in after the refused link = %v, want still unlinked", err)
	}
}

// Two accounts of the gate were unlinked from the user: the request cannot say
// which one to let in, so neither is.
func TestRelink_SeveralUnlinkedAccountsAreRefused(t *testing.T) {
	f := newAppFixture(t, "tenant")
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	if err := f.st.UserIdentityLink(context.Background(), store.UserIdentityRow{TenantID: "acme", Subject: "google:100", Gate: "google",
		Issuer: testIssuer, ExternalSubject: "666", CreatedAt: time.Now()}, true); err != nil {
		t.Fatal(err)
	}
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("second unlink = %d %s", rec.Code, rec.Body.String())
	}
	if rec := f.relinkAs(opsOf("acme"), `{"gate":"google"}`); rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "several_unlinked_accounts") {
		t.Errorf("link again = %d %s, want 409", rec.Code, rec.Body.String())
	}
}

// At the provider sign-in the person is told why, and is let in again once
// they link the account themselves, signed in another way.
func TestUnlink_TheLoginPageSaysSoAndThePersonsOwnLinkEndsIt(t *testing.T) {
	f, c, subject := linkFixture(t, config.AuthIdentityMap{Tenant: "acme", Provision: config.ProvisionAuto})
	ctx := context.Background()
	link := func() string {
		t.Helper()
		rec, redirect := f.startLink(t, linkReq(c, subject, `{"gate":"idp"}`))
		return f.complete(t, f.authorize(t, redirect), cookieNamed(rec, loginCookiePlain)).Header().Get("Location")
	}
	if loc := link(); loc != "/ui/account?linked=idp" {
		t.Fatalf("link = %q", loc)
	}
	if done, err := f.s.endGateIdentityAccess(ctx, "acme", subject, "idp", unlinkedByUser); err != nil || !done.removed {
		t.Fatalf("unlink = %+v %v", done, err)
	}
	// provision: auto would make a new user for the account, too.
	login, _, _ := f.login(t, "")
	if code := loginErrorCode(t, login); code != "account_unlinked" || cookieNamed(login, sessionCookiePlain) != nil {
		t.Fatalf("sign-in with the unlinked account = %q", code)
	}
	if _, err := f.st.UserGet(ctx, "acme", "idp:u-1"); !isNotFound(err) {
		t.Fatalf("a new user was made for the unlinked account: %v", err)
	}
	if loc := link(); loc != "/ui/account?linked=idp" {
		t.Fatalf("linking it again = %q", loc)
	}
	again, _, _ := f.login(t, "")
	if _, me := meOf(t, f.s, cookieNamed(again, sessionCookiePlain)); me["subject"] != subject {
		t.Errorf("signed in as %v, want %s", me["subject"], subject)
	}
}

// A session opened by pasting a token stands only while the token does, for a
// code it approved too: the unlink retires the token the gate issued. An app
// sign-in already made from it ends with the unlink, found by the issuing gate
// it records, and so does one made from that sign-in's own token pasted in
// turn. Both live no longer than the first token would have, which is all that
// bounds a sign-in from before the issuing gate was recorded.
func TestUnlink_AnAppSignInFromAPastedGateTokenEndsAtOnce(t *testing.T) {
	f := newAppFixture(t, "tenant")
	tok, row, err := f.s.issueGateToken(context.Background(), "acme", "google:100", "google", time.Hour, auth.Restrictions{})
	if err != nil {
		t.Fatal(err)
	}
	pasted := &appFixture{s: f.s, st: f.st, sink: f.sink, cookie: mustSession(t, f.s, tok)}
	before, after := pasted.code(t), pasted.code(t)
	rec, body := f.exchange(t, before)
	if rec.Code != http.StatusOK {
		t.Fatalf("a code exchanged before the unlink = %d %v", rec.Code, body)
	}
	access, refresh := body["access_token"].(string), body["refresh_token"].(string)
	fams, err := f.st.OAuthFamilyList(context.Background(), "acme", "google:100", time.Now())
	if err != nil || len(fams) != 1 {
		t.Fatalf("families = %+v, %v; want one", fams, err)
	}
	if end := row.ExpiresAt; end.IsZero() || fams[0].AbsoluteExpiresAt.After(end) || fams[0].IdleExpiresAt.After(end) {
		t.Errorf("the sign-in ends at %v (idle %v), want no later than the pasted token's %v",
			fams[0].AbsoluteExpiresAt, fams[0].IdleExpiresAt, end)
	}
	if fams[0].IssuingGate != "google" || fams[0].Gate == "google" {
		t.Errorf("the sign-in records gate %q, issued by %q; want the gate it was pasted at, and google", fams[0].Gate, fams[0].IssuingGate)
	}
	chained := &appFixture{s: f.s, st: f.st, sink: f.sink, cookie: mustSession(t, f.s, access)}
	chainedAccess, chainedRefresh := chained.signIn(t)
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Fatalf("unlink = %d %s", rec.Code, rec.Body.String())
	}
	f.wantSignInOver(t, access, refresh)
	f.wantSignInOver(t, chainedAccess, chainedRefresh)
	if rec, body := f.exchange(t, after); rec.Code != http.StatusBadRequest || body["error"] != "invalid_grant" {
		t.Errorf("a code exchanged after the unlink = %d %v, want invalid_grant", rec.Code, body)
	}
}

// failNthFamilyRevoke is a store whose nth revoke of one gate's app sign-ins
// fails.
type failNthFamilyRevoke struct {
	store.Store
	n, calls int
}

func (f *failNthFamilyRevoke) OAuthFamilyRevokeSubjectGate(ctx context.Context, tenant, subject, gate, reason string, at time.Time) ([]string, error) {
	f.calls++
	if f.calls == f.n {
		return nil, errors.New("injected: family revoke failed")
	}
	return f.Store.OAuthFamilyRevokeSubjectGate(ctx, tenant, subject, gate, reason, at)
}

// One step's fault does not keep the others from running, the identity stays
// for the retry, and the audit trail says so.
func TestUnlink_AFaultInOneStepStillRunsTheOthersAndKeepsTheIdentity(t *testing.T) {
	f := newAppFixture(t, "tenant")
	ctx := context.Background()
	deviceTok, _, err := f.s.issueGateToken(ctx, "acme", "google:100", "google", time.Hour, auth.Restrictions{})
	if err != nil {
		t.Fatal(err)
	}
	f.s.store = &failNthFamilyRevoke{Store: f.st, n: 1}
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusInternalServerError {
		t.Fatalf("unlink with a fault = %d %s, want 500", rec.Code, rec.Body.String())
	}
	if code, _ := f.bearerMe(t, deviceTok); code != http.StatusUnauthorized {
		t.Errorf("the device token = %d, want 401: its step comes after the one that failed", code)
	}
	if code, _ := meOf(t, f.s, f.cookie); code != http.StatusUnauthorized {
		t.Errorf("the session = %d, want 401", code)
	}
	if ids, err := f.st.UserIdentityListSubject(ctx, "acme", "google:100"); err != nil || len(ids) != 1 {
		t.Errorf("%d identities (%v), want it kept for the retry", len(ids), err)
	}
	lastEvent(t, f.sink, "auth_identity_unlink_failed")
	if rec := f.unlinkAsOperator(t, "google:100"); rec.Code != http.StatusNoContent {
		t.Errorf("the retry = %d %s, want 204", rec.Code, rec.Body.String())
	}
}

// A fault after the identity went is said as what it is: the account is
// unlinked, and a sign-in made at the same moment may stand.
func TestUnlink_AFaultAfterTheIdentityWentIsReportedAndAudited(t *testing.T) {
	f := newAppFixture(t, "tenant")
	f.s.store = &failNthFamilyRevoke{Store: f.st, n: 2}
	rec := f.unlinkAsOperator(t, "google:100")
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "the account was unlinked") {
		t.Errorf("unlink = %d %s, want a 500 that says the account was unlinked", rec.Code, rec.Body.String())
	}
	if ids, err := f.st.UserIdentityListSubject(context.Background(), "acme", "google:100"); err != nil || len(ids) != 0 {
		t.Errorf("%d identities (%v), want none", len(ids), err)
	}
	lastEvent(t, f.sink, "auth_identity_unlinked")
}
