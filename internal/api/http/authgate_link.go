package http

// authgate_link.go — RFC FA §3.7d / D14: explicit account linking.
//
//	GET    /v1/_users/{subject}/identities          the user's sign-in identities (self, or a tenant operator / admin)
//	POST   /v1/_users/{subject}/identities {gate}    start linking a provider account (the user itself, from a Web UI session),
//	                                                 or link an unlinked one again (a tenant operator / admin)
//	DELETE /v1/_users/{subject}/identities/{gate}    unlink (self, or a tenant operator / admin)
//
// Linking is never inferred (an e-mail match is how accounts get taken
// over). It takes two fresh authentications in one browser session: the
// session that asks must have authenticated within auth.session.reauth_window
// (the first gate), and the provider of the gate being linked is asked to
// authenticate the person again (prompt=login, max_age=0) and must report an
// auth_time inside this login (the second gate). The link state is bound to
// the asking session and to this browser's login cookie; the new identity
// must also map, through the gate's identity map, to the user's own tenant.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/identity"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

type wireUserIdentity struct {
	Gate            string     `json:"gate"`
	Issuer          string     `json:"issuer,omitempty"`
	ExternalSubject string     `json:"external_subject"`
	Email           string     `json:"email,omitempty"`
	EmailVerified   bool       `json:"email_verified"`
	CreatedAt       time.Time  `json:"created_at"`
	LastLoginAt     *time.Time `json:"last_login_at,omitempty"`
	// OperatorOnlyUnlink: the account's gate is a SCIM gate, so its user
	// cannot unlink it themselves.
	OperatorOnlyUnlink bool `json:"operator_only_unlink,omitempty"`
}

// ownIdentityPatterns are the identity routes' mux patterns.
var ownIdentityPatterns = map[string]bool{
	"GET /v1/_users/{subject}/identities":           true,
	"POST /v1/_users/{subject}/identities":          true,
	"DELETE /v1/_users/{subject}/identities/{gate}": true,
}

// ownIdentityRequest reports whether the request is about the caller's OWN
// sign-in identities, decided AFTER routing from the pattern the mux matched
// and its {subject} value — never by re-reading the decoded path, where an
// encoded '/' in a segment can make "<self>/identities" out of a request the
// mux routes elsewhere. Only a user principal (not the legacy secret, not
// auth:manage, not a scim:provision, metrics:read or workers:attach
// credential) qualifies. It is the only self-service admission of these
// routes, at the scope gate and past the route's ACL question; the handlers
// then require, for a link or an unlink, the person's own Web UI session
// after a recent sign-in.
func ownIdentityRequest(p auth.Principal, r *http.Request) bool {
	if p.Subject == "" || p.Legacy || auth.IsAuthManager(p) || auth.IsSCIMProvisioner(p) || auth.IsMetricsReader(p) || auth.IsWorkerAttacher(p) || !ownIdentityPatterns[r.Pattern] {
		return false
	}
	return r.PathValue("subject") == p.Subject
}

// userCredentialSession reports whether a session's credential IS its user:
// a password-gate, identity-gate or passkey-gate session, whose principal is
// the user's own reach. A token-gate session stands for a pasted bearer, which may be
// narrower than its user (restricted, fewer scopes); linking from it would
// hand the user's full reach to every later sign-in through the linked
// identity — a restricted credential widening itself.
func userCredentialSession(row *store.UISessionRow) bool {
	return row != nil && (row.CredKind == credKindPassword || row.CredKind == credKindIdentity || row.CredKind == credKindPasskey)
}

// principalIsTheUser is the belt to userCredentialSession's braces: the
// session's principal carries no restriction and at least the scopes the
// user's access_mode grants.
func principalIsTheUser(p auth.Principal, u store.UserRow) bool {
	if !p.Restrictions.IsZero() {
		return false
	}
	want, err := auth.GrantableUserScopes(u.AccessMode)
	if err != nil {
		return false
	}
	for _, sc := range want {
		if !auth.HasScope(p.Scopes, sc) {
			return false
		}
	}
	return true
}

// identitiesTarget resolves whose identities a request is about: the caller
// itself (any authenticated principal with that subject), or another user of
// the tenant for a tenant operator or an admin. Writes the refusal.
func (s *Server) identitiesTarget(w http.ResponseWriter, r *http.Request) (tenant, subject string, self, ok bool) {
	subject = strings.TrimSpace(r.PathValue("subject"))
	if subject == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_subject", "subject is required")
		return "", "", false, false
	}
	p, has := auth.PrincipalFromContext(r.Context())
	if has && !p.Legacy && p.Subject == subject && !auth.IsAuthManager(p) && !auth.IsSCIMProvisioner(p) && !auth.IsMetricsReader(p) && !auth.IsWorkerAttacher(p) {
		return p.TenantID, subject, true, true
	}
	switch callerOf(r.Context()) {
	case gateCallerAdmin, gateCallerTenant:
		t, _, ok := s.userCrudTenant(w, r)
		return t, subject, false, ok
	}
	writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
	return "", "", false, false
}

// handleListUserIdentities serves GET /v1/_users/{subject}/identities.
func (s *Server) handleListUserIdentities(w http.ResponseWriter, r *http.Request) {
	if !s.requireStore(w) {
		return
	}
	tenant, subject, _, ok := s.identitiesTarget(w, r)
	if !ok {
		return
	}
	if _, err := s.store.UserGet(r.Context(), tenant, subject); err != nil {
		if isNotFound(err) {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "user_lookup_failed", err.Error())
		return
	}
	ids, err := s.store.UserIdentityListSubject(r.Context(), tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "identity_list_failed", err.Error())
		return
	}
	out := make([]wireUserIdentity, 0, len(ids))
	for _, id := range ids {
		wi := wireUserIdentity{Gate: id.Gate, Issuer: id.Issuer, ExternalSubject: id.ExternalSubject, Email: id.Email,
			EmailVerified: id.EmailVerified, CreatedAt: id.CreatedAt.UTC(), OperatorOnlyUnlink: s.isSCIMGate(id.Gate)}
		if !id.LastLoginAt.IsZero() {
			t := id.LastLoginAt.UTC()
			wi.LastLoginAt = &t
		}
		out = append(out, wi)
	}
	gone, err := s.store.UserIdentityUnlinkListSubject(r.Context(), tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "identity_list_failed", err.Error())
		return
	}
	unlinked := make([]wireUnlinkedAccount, 0, len(gone))
	for _, u := range gone {
		unlinked = append(unlinked, wireUnlinkedAccount{Gate: u.Gate, Issuer: u.Issuer, ExternalSubject: u.ExternalSubject,
			UnlinkedAt: u.UnlinkedAt.UTC(), ByOperator: u.ByOperator})
	}
	writeJSON(w, http.StatusOK, map[string]any{"subject": subject, "identities": out, "unlinked": unlinked})
}

// wireUnlinkedAccount is an account that was unlinked from the user: its gate
// does not link it again by itself.
type wireUnlinkedAccount struct {
	Gate            string    `json:"gate"`
	Issuer          string    `json:"issuer,omitempty"`
	ExternalSubject string    `json:"external_subject"`
	UnlinkedAt      time.Time `json:"unlinked_at"`
	// ByOperator: an operator unlinked it, so the user cannot link it again.
	ByOperator bool `json:"by_operator,omitempty"`
}

// broughtBack is the audit reason of a link that ended an unlink. It names the
// user the account was unlinked from, and not the account.
func broughtBack(u store.UserIdentityUnlinkRow) string {
	by := "by the user"
	if u.ByOperator {
		by = "by an operator"
	}
	return fmt.Sprintf("the account had been unlinked from %q %s", u.Subject, by)
}

type linkIdentityRequest struct {
	Gate string `json:"gate"`
	// ExternalSubject says which of several accounts unlinked from the user an
	// operator links again. A person's own link takes the account their
	// provider signs them in as, so there it is refused.
	ExternalSubject string `json:"external_subject"`
}

// handleLinkUserIdentity serves POST /v1/_users/{subject}/identities: the
// user, signed in through one gate within the re-authentication window,
// starts a fresh login through another to attach it. Answers
// {"redirect": <provider URL>}; the page navigates there. An operator who names
// another user links an account of that user's again (relinkByOperator).
func (s *Server) handleLinkUserIdentity(w http.ResponseWriter, r *http.Request) {
	if !s.requireStore(w) {
		return
	}
	if refusedAwayFromHome(w, r) {
		return
	}
	ctx := r.Context()
	ua, fromSession := uiAuthFrom(ctx)
	p, _ := auth.PrincipalFromContext(ctx)
	subject := strings.TrimSpace(r.PathValue("subject"))
	if c := callerOf(ctx); p.Subject != subject && (c == gateCallerAdmin || c == gateCallerTenant) {
		s.relinkByOperator(w, r)
		return
	}
	// Only the person, in a browser session of their own: an operator cannot
	// authenticate as them at two gates, and a bearer proves no re-auth.
	if !fromSession || ua.session == nil || ua.pending || p.Subject != subject || p.TenantID != ua.session.TenantID {
		writeJSONError(w, http.StatusForbidden, "link_needs_own_session", "link an account from your own signed-in Web UI session")
		return
	}
	if !s.linkingSessionOK(ctx, ua.session, p) {
		writeJSONError(w, http.StatusForbidden, "link_needs_user_session",
			"link an account from a session you signed in to with your password or an identity provider, not with a pasted token")
		return
	}
	var req linkIdentityRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if req.ExternalSubject != "" {
		writeJSONError(w, http.StatusBadRequest, "external_subject_refused",
			"external_subject is for an operator's link; your provider says which account is yours")
		return
	}
	gate, cfg, ok := s.redirectGateNamed(strings.TrimSpace(req.Gate))
	if !ok {
		writeJSONError(w, http.StatusNotFound, "gate_not_found", "no sign-in gate of that name to link")
		return
	}
	if cfg.Name == ua.session.Gate {
		writeJSONError(w, http.StatusConflict, "same_gate", "you are signed in through that gate already")
		return
	}
	window := s.cfg().ResolvedAuth.ReauthWindow
	if window <= 0 {
		window = config.DefaultSessionReauthWindow
	}
	if ua.session.AuthTime.IsZero() || time.Since(ua.session.AuthTime) > window {
		writeJSONError(w, http.StatusForbidden, "reauth_required",
			"sign in again first: linking an account needs a recent sign-in through the gate you are using")
		return
	}
	if existing, err := s.sessionIdentityRow(ctx, p.TenantID, subject, cfg.Name); err == nil && existing.Gate != "" {
		writeJSONError(w, http.StatusConflict, "already_linked", "an account of that gate is linked already; unlink it first")
		return
	} else if err != nil && !isNotFound(err) {
		writeJSONError(w, http.StatusInternalServerError, "identity_lookup_failed", err.Error())
		return
	}
	if !s.loginStartAllowed(ctx, r) {
		writeJSONError(w, http.StatusTooManyRequests, "too_many_attempts", "too many sign-in attempts; wait and try again")
		return
	}
	u, err := s.beginRedirectLogin(w, r, cfg, gate, loginStart{purpose: store.LoginPurposeLink, returnTo: "/ui/account",
		reauth: true, linkTenant: p.TenantID, linkSubject: subject, linkSession: ua.session.SessionHash})
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "gate_unavailable", "that sign-in method is unavailable right now")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"redirect": u})
}

// relinkByOperator links an account again that was unlinked from the user, on
// an operator's word: the way back for a person who unlinked the only account
// they sign in with. It links only what this user held before; a new account
// takes the person's own sign-in at its provider. More than one unlinked
// account of the gate is refused until the request names one: after a takeover
// one of them may be the attacker's.
func (s *Server) relinkByOperator(w http.ResponseWriter, r *http.Request) {
	tenant, subject, _, ok := s.identitiesTarget(w, r)
	if !ok {
		return
	}
	var req linkIdentityRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	ctx := r.Context()
	gate := strings.TrimSpace(req.Gate)
	gone, err := s.store.UserIdentityUnlinkListSubject(ctx, tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "identity_lookup_failed", err.Error())
		return
	}
	gone = slices.DeleteFunc(gone, func(u store.UserIdentityUnlinkRow) bool {
		return u.Gate != gate || (req.ExternalSubject != "" && u.ExternalSubject != req.ExternalSubject)
	})
	switch {
	case len(gone) == 0:
		writeJSONError(w, http.StatusForbidden, "link_needs_own_session",
			"no unlinked account of that gate to link again; a new account is linked by the user, from their own signed-in Web UI session")
		return
	case len(gone) > 1:
		writeJSONError(w, http.StatusConflict, "several_unlinked_accounts",
			"several accounts of that gate were unlinked from this user; name one with external_subject (GET on this path lists them under unlinked)")
		return
	}
	if _, ok := s.identityGate(gate); !ok {
		writeJSONError(w, http.StatusNotFound, "gate_not_found", "no sign-in gate of that name to link")
		return
	}
	// It lets an account in: a grant, recorded before it is made.
	p, _ := auth.PrincipalFromContext(ctx)
	intent, err := s.recordIntent(ctx, audit.Event{Action: "auth_identity_linked", AuthGate: gate, AuthReason: "linked again by an operator: " + broughtBack(gone[0]),
		TargetTenant: tenant, TargetSubject: subject, ActorTenant: p.TenantID, ActorSubject: p.Subject,
		ActorTokenSuffix: p.TokenSuffix, SourceAddr: s.clientSource(r)})
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	// The address is not kept with an unlinked account; the next sign-in
	// writes what the provider says then.
	row := store.UserIdentityRow{TenantID: tenant, Subject: subject, Gate: gate, Issuer: gone[0].Issuer,
		ExternalSubject: gone[0].ExternalSubject, CreatedAt: time.Now().UTC(), LandedBy: store.IdentityLandedByOperator}
	if err := s.store.UserIdentityLink(ctx, row, true); err != nil {
		s.recordFailed(ctx, intent)
		var conflict *store.ErrConflict
		if errors.As(err, &conflict) {
			writeJSONError(w, http.StatusConflict, "already_linked", "the user has an account of that gate, or the account is linked to another user")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "identity_link_failed", err.Error())
		return
	}
	s.recordDone(ctx, intent)
	writeJSON(w, http.StatusOK, map[string]any{"linked": wireUserIdentity{Gate: row.Gate, Issuer: row.Issuer,
		ExternalSubject: row.ExternalSubject, CreatedAt: row.CreatedAt}})
}

// linkingSessionOK holds a link or unlink to a session whose credential is
// the user (userCredentialSession), whose principal is the user's full reach
// (principalIsTheUser), and whose user is active.
func (s *Server) linkingSessionOK(ctx context.Context, row *store.UISessionRow, p auth.Principal) bool {
	if !userCredentialSession(row) {
		return false
	}
	u, err := s.store.UserGet(ctx, row.TenantID, row.Subject)
	return err == nil && u.Status == "active" && principalIsTheUser(p, u)
}

// completeLink finishes a link login: the asking session is still live and
// its own, the provider re-authenticated the person (the gate checked
// auth_time against this login), the identity maps to the user's tenant and
// belongs to nobody yet.
func (s *Server) completeLink(w http.ResponseWriter, r *http.Request, cfg config.AuthGate, row store.AuthLoginStateRow, a authgate.Assertion) {
	ctx := r.Context()
	refuseWith := func(code, reason string) {
		s.recordAuthEvent(audit.Event{Action: "auth_link_refused", AuthGate: cfg.Name, AuthReason: reason,
			TargetTenant: row.LinkTenant, TargetSubject: row.LinkSubject, SourceAddr: s.clientSource(r)})
		http.Redirect(w, r, "/ui/account?link_error="+code, http.StatusSeeOther)
	}
	refuse := func(reason string) { refuseWith("link_failed", reason) }
	if !row.Reauth {
		refuse("link without re-authentication")
		return
	}
	sess, err := s.store.UISessionGet(ctx, row.LinkSessionHash)
	if err != nil || !sess.RevokedAt.IsZero() || !time.Now().Before(sessionExpiresAt(sess, s.cfg().ResolvedAuth)) ||
		sess.TenantID != row.LinkTenant || sess.Subject != row.LinkSubject {
		refuse("the session that asked has ended")
		return
	}
	// Re-checked here, not trusted from the start: the stored session must
	// still be one whose credential is the user.
	if !userCredentialSession(&sess) {
		refuse("the session that asked is not the user's own credential")
		return
	}
	u, err := s.store.UserGet(ctx, row.LinkTenant, row.LinkSubject)
	if err != nil || u.Status != "active" {
		refuse("the user is not active")
		return
	}
	if !identity.PersonMayLink(cfg.Identity, a, row.LinkTenant) {
		refuse("the identity does not map to the user's tenant, or a claim rule names it and does not match")
		return
	}
	ext, err := identity.ExternalSubject(a)
	if err != nil {
		refuse("no usable subject")
		return
	}
	// A subject in this gate's own namespace ("<gate>:<value>") holds at the
	// gate only the identity that names it. same_subject_as (RFC HD) reads
	// the subject's value as the person's identifier at this gate, so a
	// user an operator named "<gate>:X" must not take on person Y's account
	// here: a login for X through a linked gate would land in Y's account.
	if strings.HasPrefix(row.LinkSubject, cfg.Name+":") {
		if want, err := identity.Subject(cfg.Name, cfg.Identity, a); err != nil || want != row.LinkSubject {
			refuse("the provider account is not the one this user's name is made from")
			return
		}
	}
	gone, unlinked, err := s.store.UserIdentityUnlinked(ctx, row.LinkTenant, cfg.Name, a.Issuer, ext) // for the record
	if err != nil {
		refuse("store error")
		return
	}
	// An account taken away at a gate whose links this one adopts is no more
	// this person's to bring back here than there.
	older, err := s.unlinkedAtOlderGates(ctx, cfg.Identity, a.Issuer, ext)
	if err != nil {
		refuse("store error")
		return
	}
	for _, u := range older {
		if u.TenantID == row.LinkTenant && (u.ByOperator || u.Subject != row.LinkSubject) {
			refuseWith("account_unlinked", "the account was unlinked at gate "+u.Gate+", and is not this user's to bring back")
			return
		}
	}
	// Never as an operator, whoever the person is: this is one account of
	// theirs, on the word of one session of theirs.
	err = s.store.UserIdentityLink(ctx, store.UserIdentityRow{TenantID: row.LinkTenant, Subject: row.LinkSubject, Gate: cfg.Name,
		Issuer: a.Issuer, ExternalSubject: ext, Email: a.Email, EmailVerified: a.EmailVerified, CreatedAt: time.Now().UTC(),
		LandedBy: landedBy(cfg.Identity, a, store.IdentityLandedByPerson)}, false)
	var conflict *store.ErrConflict
	if errors.As(err, &conflict) {
		refuse("the provider account is linked to another user, or the user has one at this gate")
		return
	}
	if errors.Is(err, store.ErrIdentityUnlinked) {
		refuseWith("account_unlinked", "the account was unlinked, and is not this user's to bring back")
		return
	}
	if err != nil {
		refuse("store error")
		return
	}
	lifted := ""
	if unlinked {
		lifted = broughtBack(gone)
	}
	s.recordAuthEvent(audit.Event{Action: "auth_identity_linked", AuthGate: cfg.Name, AuthReason: lifted, TargetTenant: row.LinkTenant,
		TargetSubject: row.LinkSubject, ActorTenant: row.LinkTenant, ActorSubject: row.LinkSubject, AuthAMR: a.AMR, SourceAddr: s.clientSource(r)})
	http.Redirect(w, r, "/ui/account?linked="+cfg.Name, http.StatusSeeOther)
}

// isSCIMGate reports whether the configured gate of that name is a SCIM gate.
func (s *Server) isSCIMGate(name string) bool {
	g, ok := s.configuredGate(name)
	return ok && g.Kind == config.AuthGateKindSCIM
}

// handleUnlinkUserIdentity serves DELETE /v1/_users/{subject}/identities/{gate}.
// The password gate's logins are its own routes' (DELETE
// /v1/_authgate/{gate}/credentials); this unlinks identity-gate accounts.
// The sign-ins made through the identity end with it: Web UI sessions, app
// sign-ins and the tokens issued through the gate (endGateIdentityAccess). The
// provider account is remembered with who unlinked it, and signs in to nothing
// in this tenant until somebody who may bring it back links it again: an
// operator, an invitation made since, or the user unless an operator unlinked
// it (store.UserIdentityLink, store.GateInvitationRedeem). The
// user's group memberships stay: an operator did not ask for them to go, and a
// person must not shed a group that restricts them by unlinking their own
// account. For the same reason a person does not unlink their own SCIM account:
// it would end the provider's updates of them, and an operator does it.
func (s *Server) handleUnlinkUserIdentity(w http.ResponseWriter, r *http.Request) {
	if !s.requireStore(w) {
		return
	}
	tenant, subject, self, ok := s.identitiesTarget(w, r)
	if !ok {
		return
	}
	gate := r.PathValue("gate")
	if _, pw := s.passwordGateNamed(gate); pw {
		writeJSONError(w, http.StatusConflict, "password_gate", "a password login is removed through its gate's credentials route")
		return
	}
	if self {
		// The user unlinks its own account only from its own session, with a
		// recent sign-in, like a link: the self path skips the route's ACL
		// question (ownIdentityRoute), so it must prove the person.
		if refusedAwayFromHome(w, r) {
			return
		}
		ua, ok := uiAuthFrom(r.Context())
		if !ok || ua.session == nil || ua.pending {
			writeJSONError(w, http.StatusForbidden, "link_needs_own_session", "unlink an account from your own signed-in Web UI session")
			return
		}
		if p, _ := auth.PrincipalFromContext(r.Context()); !s.linkingSessionOK(r.Context(), ua.session, p) {
			writeJSONError(w, http.StatusForbidden, "link_needs_user_session",
				"unlink an account from a session you signed in to with your password or an identity provider")
			return
		}
		// No operator is refused here: a session that is its user
		// (principalIsTheUser) never carries an operator's scopes.
		if s.isSCIMGate(gate) {
			writeJSONError(w, http.StatusForbidden, "scim_account",
				"this account is managed by your organisation's directory; an operator must unlink it")
			return
		}
		window := s.cfg().ResolvedAuth.ReauthWindow
		if window <= 0 {
			window = config.DefaultSessionReauthWindow
		}
		if ua.session.AuthTime.IsZero() || time.Since(ua.session.AuthTime) > window {
			writeJSONError(w, http.StatusForbidden, "reauth_required", "sign in again first")
			return
		}
	}
	// Asked before anything ends: a gate the user has no identity at (a token
	// gate, a mistyped name) must not lose its sign-ins to a 404.
	ids, err := s.store.UserIdentityListSubject(r.Context(), tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "identity_delete_failed", err.Error())
		return
	}
	if !slices.ContainsFunc(ids, func(id store.UserIdentityRow) bool { return id.Gate == gate }) {
		writeJSONError(w, http.StatusNotFound, "identity_not_found", "no linked account of that gate")
		return
	}
	memory := unlinkedByOperator
	if self {
		memory = unlinkedByUser
	}
	done, err := s.endGateIdentityAccess(r.Context(), tenant, subject, gate, memory)
	p, _ := auth.PrincipalFromContext(r.Context())
	s.recordIdentityUnlink(audit.Event{AuthGate: gate, TargetTenant: tenant, TargetSubject: subject,
		ActorTenant: p.TenantID, ActorSubject: p.Subject, SourceAddr: s.clientSource(r)}, done, err)
	switch {
	case err != nil && done.removed:
		writeJSONError(w, http.StatusInternalServerError, "identity_delete_failed",
			"the account was unlinked, but a sign-in made through it at the same moment may still stand; check the user's app sign-ins")
		return
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "identity_delete_failed", err.Error())
		return
	}
	if !done.removed {
		writeJSONError(w, http.StatusNotFound, "identity_not_found", "no linked account of that gate")
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
