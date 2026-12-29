package http

// guest_entry.go — RFC IP P2: a person enters a tenant that admitted them as a
// guest, with the sign-in they already have at home.
//
// An app asks authorize for tenant=<id>. The home session vouches for the
// person; the code, the refresh family and every token are the guest user's,
// in the tenant entered. The membership is asked again at the exchange and at
// each refresh, and by every request the token makes (guestPrincipalStands).

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// auditGuestEntered is one token issued to a guest's app sign-in, recorded in
// the tenant entered and in the guest's home tenant.
const auditGuestEntered = "guest_entered"

// Why a guest's sign-in is refused: the OAuth error_description at authorize,
// the audit reason at the token endpoint.
const (
	guestRefusedTenant = "tenant" // no standing membership there, or no such tenant
	guestRefusedGate   = "gate"   // the tenant entered does not take the home gate
	guestRefusedClient = "client" // the app no longer has guest_tenants
)

// guestTenantAsked is the tenant an authorize request asks to enter, "" for a
// plain sign-in. A client that did not opt in has the parameter ignored, so a
// crafted link cannot steer an app into a tenant it never expected.
func (s *Server) guestTenantAsked(client config.AppClient, q map[string]string) string {
	if !client.GuestTenants || !s.guestsConfig().Enabled() {
		return ""
	}
	return q["tenant"]
}

// guestEntry resolves the membership the signed-in home user enters tenant
// with. A non-empty reason refuses; an unknown tenant and one that never
// admitted the person get the same one.
func (s *Server) guestEntry(ctx context.Context, client config.AppClient, sess store.UISessionRow, tenant string) (store.GuestRow, string, error) {
	g, guest, err := s.guestMembership(ctx, tenant, store.GuestSubject(sess.TenantID, sess.Subject))
	if err != nil {
		return store.GuestRow{}, "", err
	}
	if !guest || g.HomeTenant != sess.TenantID || g.HomeSubject != sess.Subject || !s.guestStands(g, time.Now()) || !client.ServesTenant(tenant) {
		return store.GuestRow{}, guestRefusedTenant, nil
	}
	reason, err := s.guestGateRefusal(ctx, tenant, sess.Gate)
	return g, reason, err
}

// guestGateRefusal asks the gate policy of the tenant entered about the gate
// the person used at home.
func (s *Server) guestGateRefusal(ctx context.Context, tenant, gate string) (string, error) {
	err := s.tenantGateAllowed(ctx, tenant, gate)
	if errors.Is(err, errTenantGatePolicy) {
		return guestRefusedGate, nil
	}
	return "", err
}

// guestSignInRefusal asks whether an app sign-in held by (tenant, subject) may
// still be used, when it is a guest's: the client still opts in, the
// membership stands, the gate is still taken. "" for everybody else.
func (s *Server) guestSignInRefusal(ctx context.Context, client config.AppClient, tenant, subject, gate string) (string, error) {
	g, guest, err := s.guestMembership(ctx, tenant, subject)
	switch {
	case err != nil || !guest:
		return "", err
	case !client.GuestTenants:
		return guestRefusedClient, nil
	case !s.guestStands(g, time.Now()):
		return guestRefusedTenant, nil
	}
	return s.guestGateRefusal(ctx, tenant, gate)
}

// guestScopeCap is the scope cap of a guest's app sign-in. An ordinary one is
// capped by the session's scopes, but those are the home user's access_mode,
// and what a guest may do is the admitting tenant's to say: the two modes
// share almost no scope, so the plain cap would refuse an isolated guest
// whose home is a tenant user. A session that holds all its own user may is
// therefore capped at a member's scopes; one that is narrower than its user
// (opened with a pasted narrow token) still caps the guest at what it holds.
func guestScopeCap(session []string, homeAccessMode string) ([]string, error) {
	home, err := auth.GrantableUserScopes(homeAccessMode)
	if err != nil {
		return nil, err
	}
	for _, sc := range home {
		if !auth.HasScope(session, sc) {
			return append([]string{}, session...), nil
		}
	}
	var full []string
	for _, mode := range []string{"tenant", "isolated"} {
		scopes, err := auth.GrantableUserScopes(mode)
		if err != nil {
			return nil, err
		}
		full = append(full, scopes...)
	}
	return full, nil
}

// codeApprovedBy reports whether the session row belongs to the person code
// was issued for: the same user, or for a guest's code the home user.
func (s *Server) codeApprovedBy(ctx context.Context, row store.UISessionRow, code store.OAuthCodeRow) bool {
	if row.TenantID == code.TenantID && row.Subject == code.Subject {
		return true
	}
	g, guest, err := s.guestMembership(ctx, code.TenantID, code.Subject)
	return err == nil && guest && s.guestStands(g, time.Now()) && row.TenantID == g.HomeTenant && row.Subject == g.HomeSubject
}

// endGuestAppSignIns ends the app sign-ins a home user made in the tenants
// that admitted them, when the credential behind them is reset or removed at
// home: they came from it as the home ones did. The memberships stand.
func (s *Server) endGuestAppSignIns(ctx context.Context, homeTenant, homeSubject string) error {
	rows, err := s.store.GuestListByHome(ctx, homeTenant, homeSubject)
	errs := []error{err}
	for _, g := range rows {
		_, err := s.endSubjectCredentialsOf(ctx, g.TenantID, g.Subject, teardownCredentialRemoval, credAppSignIns)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// endGuestGateSignIns is endGuestAppSignIns for an unlink at one gate: only
// the sign-ins made through it end. It says how many app sign-ins did.
func (s *Server) endGuestGateSignIns(ctx context.Context, homeTenant, homeSubject, gate string) (int, error) {
	rows, err := s.store.GuestListByHome(ctx, homeTenant, homeSubject)
	errs := []error{err}
	ended := 0
	for _, g := range rows {
		n, err := s.endGateAppSignIns(ctx, g.TenantID, g.Subject, gate)
		ended += n
		errs = append(errs, err, s.retireGateTokensBeyond(ctx, g.TenantID, g.Subject, gate, 0))
	}
	return ended, errors.Join(errs...)
}

// recordGuestEntered records a token issued to a guest's app sign-in. Nothing
// for a sign-in that is no guest's.
func (s *Server) recordGuestEntered(ctx context.Context, r *http.Request, client config.AppClient, fam store.OAuthFamilyRow, grant string) {
	g, guest, err := s.guestMembership(ctx, fam.TenantID, fam.Subject)
	if err != nil {
		slog.ErrorContext(ctx, "auth: reading a guest's membership failed; the entry is not recorded", "tenant", fam.TenantID, "err", err)
		return
	}
	if !guest {
		return
	}
	s.recordGuestEntry(r, g, guestSignIn{gate: fam.Gate, amr: fam.AMR, client: client.ID, record: fam.FamilyID, grant: grant})
}

// guestSignIn is how a guest entered: the home gate and its methods, the app
// and its sign-in (none for the Web UI), and what was granted.
type guestSignIn struct {
	gate                  string
	amr                   []string
	client, record, grant string
}

// recordGuestEntry records an entry twice: for the tenant entered, and for the
// home tenant, whose operator sees where their people work.
func (s *Server) recordGuestEntry(r *http.Request, g store.GuestRow, in guestSignIn) {
	ev := audit.Event{Action: auditGuestEntered, ActorTenant: g.HomeTenant, ActorSubject: g.HomeSubject,
		TargetTenant: g.TenantID, TargetSubject: g.Subject, GuestTenant: g.TenantID, GuestHomeTenant: g.HomeTenant,
		GuestHomeSubject: g.HomeSubject, AuthGate: in.gate, AuthAMR: in.amr, AuthClient: in.client,
		AuthRecordID: in.record, AuthReason: in.grant, SourceAddr: s.clientSource(r)}
	s.recordAuthEvent(ev)
	ev.TargetTenant, ev.TargetSubject = g.HomeTenant, g.HomeSubject
	s.recordAuthEvent(ev)
}

// wireMyTenant is a tenant the caller can work in.
type wireMyTenant struct {
	TenantID string `json:"tenant_id"`
	// Home is the caller's own tenant: an app enters it without tenant=.
	Home    bool   `json:"home"`
	Subject string `json:"subject"`
	// Groups are the caller's direct groups there.
	Groups    []string   `json:"groups"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// handleMyTenants serves GET /v1/_me/tenants: the caller's home tenant, then
// the tenants a live membership admits them to. An app builds its picker from
// it, so a token of an app that may not enter another tenant reads only the
// home one. A guest's token reads only the tenant it is for: where else the
// person works is not that tenant's to know.
func (s *Server) handleMyTenants(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if !s.guestsConfig().Enabled() {
		http.NotFound(w, r)
		return
	}
	if !s.requireStore(w) {
		return
	}
	p, ok := auth.PrincipalFromContext(ctx)
	if !ok || p.Subject == "" || p.Legacy {
		writeJSONError(w, http.StatusForbidden, "subject_required", "the tenants are a signed-in person's; this credential names none")
		return
	}
	fail := func(err error) {
		slog.ErrorContext(ctx, "auth: listing the caller's tenants failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "tenants_failed", "the tenants could not be read; try again")
	}
	self, guest, err := s.guestMembership(ctx, p.TenantID, p.Subject)
	if err != nil {
		fail(err)
		return
	}
	var memberships []store.GuestRow
	if guest {
		memberships = []store.GuestRow{self}
	} else {
		enters, err := s.mayEnterTenants(ctx, p)
		if err == nil && enters {
			memberships, err = s.store.GuestListByHome(ctx, p.TenantID, p.Subject)
		}
		if err != nil {
			fail(err)
			return
		}
	}
	out := []wireMyTenant{}
	add := func(t wireMyTenant) bool {
		groups, err := s.store.GroupsOfSubject(ctx, t.TenantID, t.Subject)
		if err != nil {
			fail(err)
			return false
		}
		t.Groups = append([]string{}, groups...)
		out = append(out, t)
		return true
	}
	if !guest && !add(wireMyTenant{TenantID: p.TenantID, Home: true, Subject: p.Subject}) {
		return
	}
	now := time.Now()
	for _, g := range memberships {
		if s.guestStands(g, now) && !add(wireMyTenant{TenantID: g.TenantID, Subject: g.Subject, ExpiresAt: wireErasedAt(g.ExpiresAt)}) {
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"tenants": out})
}

// mayEnterTenants reports whether p's credential can lead into another
// tenant: a person's own session or token, or a token of an app that opted in.
func (s *Server) mayEnterTenants(ctx context.Context, p auth.Principal) (bool, error) {
	if p.OAuthClient == "" {
		return true, nil
	}
	c, ok, err := s.appClient(ctx, p.OAuthClient)
	return ok && c.GuestTenants, err
}
