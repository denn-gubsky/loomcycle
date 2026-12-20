package http

// guest_webui.go — RFC IP P4: a person works in a tenant that admitted them as
// a guest from the built-in Web UI, without a second sign-in.
//
// The browser keeps its one session, the home user's. A second cookie names
// the tenant entered, and is only a choice: on every request the home session
// is checked as ever, then the membership, the admitting tenant's gate policy
// and the guest's user, and the request acts as the guest. So ending the
// session, the membership or the home user ends it at once, and nothing about
// it is stored.
//
// The session row stays out of a guest's request (uiAuth.session is nil), so
// every route that acts on the person's own sign-in — password, passkeys,
// linked accounts, device approval — refuses there as it does for a request
// with no session, rather than act on the home account from another tenant.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

const (
	// The cookie naming the tenant entered, under the session cookie's
	// transport rule.
	guestTenantCookieSecure = "__Host-lc_guest_tenant"
	guestTenantCookiePlain  = "lc_guest_tenant"

	// uiTenantHeader is the tenant a Web UI page was loaded in. Every tab
	// shares the cookie, so a tab left open in one tenant would otherwise
	// act in the one another tab entered.
	uiTenantHeader = "X-Loomcycle-Tenant"
	// uiTenantRefusedHeader says why a refused request was refused, so the
	// page's fetch reacts to it in one place without reading any body.
	uiTenantRefusedHeader = "X-Loomcycle-Tenant-Refused"

	tenantRefusedEnded    = "guest_access_ended"
	tenantRefusedSwitched = "tenant_switched"

	// guestGrantWebUI is the audit reason of an entry from the Web UI.
	guestGrantWebUI = "web_ui"
)

// errGuestEntryRefused: the person may not be in that tenant (now).
var errGuestEntryRefused = errors.New("no standing guest membership in that tenant")

func (s *Server) guestTenantCookieName(r *http.Request) string {
	if s.requestSecure(r) {
		return guestTenantCookieSecure
	}
	return guestTenantCookiePlain
}

// guestTenantMAC binds the cookie to the session it was chosen in, so it
// means nothing beside another person's session and cannot be planted.
func guestTenantMAC(id []byte, tenant string) string { return sessionMAC(id, "guest-tenant", tenant) }

// guestTenantChosen is the tenant the session id's person entered, "" for
// their own.
func (s *Server) guestTenantChosen(r *http.Request, id []byte) string {
	c, err := r.Cookie(s.guestTenantCookieName(r))
	if err != nil {
		return ""
	}
	tenant, mac, ok := strings.Cut(c.Value, ".")
	if !ok || tenant == "" || !macEqual(mac, guestTenantMAC(id, tenant)) {
		return ""
	}
	return tenant
}

// homeTenantRoute reports whether the route answers for the home user
// whichever tenant is entered: the list of tenants and the switch itself,
// which must work when the membership entered has ended.
func homeTenantRoute(r *http.Request) bool {
	return r.URL.Path == "/v1/_me/tenants" || r.URL.Path == "/v1/_me/tenant"
}

// enterChosenTenant turns a home session's request into the guest's, when the
// person entered another tenant. A membership that no longer stands refuses
// the request (ui.refused) rather than fall back to the home tenant: the page
// still shows the other one, and a write would land where nobody meant it. A
// refused request carries no principal, so a caller that missed the refusal
// acts for nobody.
func (s *Server) enterChosenTenant(r *http.Request, id []byte, p auth.Principal, ui uiAuth) (auth.Principal, uiAuth) {
	if ui.session == nil || ui.pending || homeTenantRoute(r) {
		return p, ui
	}
	if tenant := s.guestTenantChosen(r, id); tenant != "" && tenant != p.TenantID {
		gp, _, err := s.guestPrincipalOf(r.Context(), *ui.session, p, tenant)
		if err != nil {
			ui.refused = tenantRefusedEnded
			if !errors.Is(err, errGuestEntryRefused) {
				ui.refused = "guest_check_failed"
				if r.Context().Err() == nil {
					slog.ErrorContext(r.Context(), "auth: checking a guest's entry failed (refusing the request)", "tenant", tenant, "err", err)
				}
			}
			return auth.Principal{}, ui
		}
		p, ui = gp, uiAuth{home: ui.session}
	}
	if shown := r.Header.Get(uiTenantHeader); shown != "" && shown != p.TenantID {
		ui.refused = tenantRefusedSwitched
		return auth.Principal{}, ui
	}
	return p, ui
}

// writeTenantRefused answers a request enterChosenTenant refused.
func writeTenantRefused(w http.ResponseWriter, reason string) {
	status, msg := http.StatusServiceUnavailable, "your guest access could not be checked; try again"
	switch reason {
	case tenantRefusedEnded:
		status, msg = http.StatusForbidden, "your guest access to this tenant has ended; go back to your own tenant"
		w.Header().Set(uiTenantRefusedHeader, reason)
	case tenantRefusedSwitched:
		status, msg = http.StatusConflict, "another tab of this browser changed the tenant; reload the page"
		w.Header().Set(uiTenantRefusedHeader, reason)
	}
	writeJSONError(w, status, reason, msg)
}

// guestPrincipalOf is the principal a home session acts as in tenant: the
// guest's user, never more than the membership's access_mode grants, capped
// by the session as an app sign-in is (guestScopeCap) and under its
// restrictions. errGuestEntryRefused when the person may not be there.
func (s *Server) guestPrincipalOf(ctx context.Context, sess store.UISessionRow, home auth.Principal, tenant string) (auth.Principal, store.GuestRow, error) {
	none := func(err error) (auth.Principal, store.GuestRow, error) {
		return auth.Principal{}, store.GuestRow{}, err
	}
	if home.Legacy || !s.guestsConfig().Enabled() {
		return none(errGuestEntryRefused)
	}
	// A pasted app token opens only what its app may.
	enters, err := s.mayEnterTenants(ctx, home)
	if err != nil {
		return none(err)
	}
	if !enters {
		return none(errGuestEntryRefused)
	}
	// No app stands between the person and the tenant here, so there is no
	// client to ask: the zero one serves every tenant.
	g, reason, err := s.guestEntry(ctx, config.AppClient{}, sess, tenant)
	if err == nil && reason == "" && home.IssuedByGate != "" {
		reason, err = s.guestGateRefusal(ctx, tenant, home.IssuedByGate)
	}
	if err != nil {
		return none(err)
	}
	if reason != "" {
		return none(errGuestEntryRefused)
	}
	homeUser, err := s.activeUser(ctx, sess.TenantID, sess.Subject)
	if err != nil {
		return none(err)
	}
	guestUser, err := s.activeUser(ctx, g.TenantID, g.Subject)
	if err != nil {
		return none(err)
	}
	scopeCap, err := guestScopeCap(home.Scopes, homeUser.AccessMode)
	if err != nil {
		return none(err)
	}
	granted, err := auth.GrantableUserScopes(guestUser.AccessMode)
	if err != nil {
		return none(err)
	}
	var scopes []string
	for _, sc := range granted {
		if auth.HasScope(scopeCap, sc) {
			scopes = append(scopes, sc)
		}
	}
	if len(scopes) == 0 {
		return none(errGuestEntryRefused)
	}
	return s.enrichPrincipal(ctx, auth.Principal{TenantID: g.TenantID, Subject: g.Subject, Scopes: scopes,
		Restrictions: home.Restrictions, Login: home.Login}), g, nil
}

// activeUser reads a user a guest's entry rests on; errGuestEntryRefused when
// there is none, or it is not active.
func (s *Server) activeUser(ctx context.Context, tenant, subject string) (store.UserRow, error) {
	u, err := s.store.UserGet(ctx, tenant, subject)
	if isNotFound(err) || (err == nil && u.Status != "active") {
		return store.UserRow{}, errGuestEntryRefused
	}
	return u, err
}

// handleSwitchTenant serves POST /v1/_me/tenant {"tenant_id": "..."}: the Web
// UI session enters a tenant that admitted its person, or goes back home (its
// own tenant, or none named). It always runs as the home user (homeTenantRoute).
func (s *Server) handleSwitchTenant(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, _ := auth.PrincipalFromContext(ctx)
	ui, ok := uiAuthFrom(ctx)
	id, hasID := s.sessionIDFromCookie(r)
	if !ok || ui.session == nil || !hasID {
		writeJSONError(w, http.StatusForbidden, "session_required",
			"only a signed-in Web UI session switches tenants; an app asks for one with tenant= on its authorize request")
		return
	}
	var req struct {
		TenantID string `json:"tenant_id"`
	}
	if !decodeStrict(w, r, &req) {
		return
	}
	if req.TenantID == "" || req.TenantID == p.TenantID {
		s.clearGuestTenant(w, r)
		writeJSON(w, http.StatusOK, wireMyTenant{TenantID: p.TenantID, Home: true, Subject: p.Subject, Groups: append([]string{}, p.Groups...)})
		return
	}
	gp, g, err := s.guestPrincipalOf(ctx, *ui.session, p, req.TenantID)
	if errors.Is(err, errGuestEntryRefused) {
		// One answer for an unknown tenant, one that never admitted the
		// person, and a membership that is over.
		writeJSONError(w, http.StatusForbidden, "guest_entry_refused", "you cannot enter that tenant")
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "auth: entering a tenant as a guest failed", "tenant", req.TenantID, "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "guest_check_failed", "the tenant could not be entered; try again")
		return
	}
	http.SetCookie(w, s.transportCookie(r, s.guestTenantCookieName(r), g.TenantID+"."+guestTenantMAC(id, g.TenantID), 0))
	s.recordGuestEntry(r, g, guestSignIn{gate: ui.session.Gate, amr: ui.session.AMR, grant: guestGrantWebUI})
	writeJSON(w, http.StatusOK, wireMyTenant{TenantID: g.TenantID, Subject: g.Subject, Groups: append([]string{}, gp.Groups...), ExpiresAt: wireErasedAt(g.ExpiresAt)})
}

// refusedAwayFromHome answers a route that acts on the person's own sign-in
// when they are in another tenant as a guest, and reports whether it did:
// "sign in" would be the wrong thing to tell them.
func refusedAwayFromHome(w http.ResponseWriter, r *http.Request) bool {
	ui, ok := uiAuthFrom(r.Context())
	if !ok || ui.home == nil {
		return false
	}
	writeJSONError(w, http.StatusForbidden, "home_tenant_required",
		"you are working in another tenant as a guest; go back to your own tenant to do this")
	return true
}

func (s *Server) clearGuestTenant(w http.ResponseWriter, r *http.Request) {
	for _, name := range []string{guestTenantCookieSecure, guestTenantCookiePlain} {
		http.SetCookie(w, expiredCookie(name, s.requestSecure(r) || name == guestTenantCookieSecure))
	}
}
