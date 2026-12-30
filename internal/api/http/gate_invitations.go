package http

// gate_invitations.go — RFC IV P1: an invitation for an identity gate. An
// operator invites a person by address before their first sign-in. The first
// sign-in the provider vouches for that address at finds the invitation and
// binds the provider's own id to the invited user; from then on only that id
// counts and the address is never asked again.
//
// An invitation adds a way in for one named person. It weakens no refusal the
// gate makes for another reason, and why one did not match is told to the
// audit stream, never to the browser.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authgate"
	"github.com/denn-gubsky/loomcycle/internal/authgate/identity"
	"github.com/denn-gubsky/loomcycle/internal/authgate/password"
	"github.com/denn-gubsky/loomcycle/internal/authguard"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

const (
	auditInviteCreated  = "auth_invite_created"
	auditInviteEnded    = "auth_invite_ended"
	auditInviteExpired  = "auth_invite_expired"
	auditInviteRedeemed = "auth_invite_redeemed"

	defaultInvitationTTL = 7 * 24 * time.Hour
	maxInvitationTTL     = 30 * 24 * time.Hour

	// spentInvitationRetention is how long a used or ended invitation, and the
	// address in it, is kept for ?all=1.
	spentInvitationRetention = 30 * 24 * time.Hour

	// An operator token that leaked must not claim addresses in bulk.
	invitationWindow = time.Hour
	invitationLimit  = 60

	// maxEmail is the longest address SMTP can carry (RFC 5321: 64 + 1 + 255).
	maxEmail = 320
)

// normalEmail is the form an address is stored and looked up in: trimmed and
// lower-cased. ASCII only, because Unicode folding makes some different
// letters equal (the Kelvin sign folds to "k"), and two addresses must never
// become one. false when it is not an address.
func normalEmail(s string) (string, bool) {
	s = strings.TrimSpace(s)
	local, domain, ok := strings.Cut(s, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") || len(s) > maxEmail {
		return "", false
	}
	for _, r := range s {
		if r <= ' ' || r == 0x7f {
			return "", false
		}
	}
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s), true
}

// invitationEvent is r's audit record. The address goes in as its hash: the
// audit stream is read more widely than the user console.
func invitationEvent(action string, r store.GateInvitationRow, reason string) audit.Event {
	sum := sha256.Sum256([]byte(r.EmailNorm))
	return audit.Event{Action: action, AuthGate: r.Gate, AuthRecordID: r.ID, AuthReason: reason,
		TargetTenant: r.TenantID, TargetSubject: r.Subject, AuthEmailSHA256: hex.EncodeToString(sum[:])}
}

// ---- the sign-in ----

// redeemInvitation makes a sign-in nobody is linked to the invited user's,
// when a live invitation names its address. ok is false when there is nothing
// to redeem, and the gate's ordinary rule then decides.
func (s *Server) redeemInvitation(ctx context.Context, g config.AuthGate, a authgate.Assertion, source string) (tgt identity.Target, ok bool, err error) {
	email, valid := normalEmail(a.Email)
	// The claim itself, and only the JSON true: a.EmailVerified also takes the
	// string "true" some providers send, which is not enough to become
	// somebody on.
	verified, _ := a.Claims["email_verified"].(bool)
	if !valid || !verified {
		return identity.Target{}, false, nil
	}
	inv, err := s.store.GateInvitationOpen(ctx, g.Name, email)
	if isNotFound(err) {
		return identity.Target{}, false, nil
	}
	if err != nil {
		return identity.Target{}, false, fmt.Errorf("reading the invitation: %w", err)
	}
	now := time.Now().UTC()
	if !inv.Live(now) {
		return identity.Target{}, false, nil
	}
	refuse := func(reason string) (identity.Target, bool, error) {
		ev := invitationEvent("auth_login_failed", inv, reason)
		ev.SourceAddr = source
		s.recordAuthEvent(ev)
		return identity.Target{}, false, nil
	}
	if !sameIssuer(inv.Issuer, a.Issuer) {
		return refuse("invite_wrong_issuer")
	}
	if !authoritativeAddress(g, a, email) {
		return refuse("invite_address_not_authoritative")
	}
	// The identity map decides the tenant, as at every sign-in.
	if _, err := identity.Subject(g.Name, g.Identity, a); err != nil || !identity.MayLandIn(g.Identity, a, inv.TenantID) {
		return refuse("invite_wrong_tenant")
	}
	if inv.IssuedByManager {
		above, _, err := s.aboveFloor(ctx, inv.TenantID, inv.Subject, nil)
		if err != nil && !isNotFound(err) {
			return identity.Target{}, false, fmt.Errorf("checking the invited user: %w", err)
		}
		if above {
			return refuse("invite_user_above_floor")
		}
	}
	ext, err := identity.ExternalSubject(a)
	if err != nil {
		return identity.Target{}, false, nil
	}
	// For the records below; the redemption asks again, in its transaction.
	gone, unlinked, err := s.store.UserIdentityUnlinked(ctx, inv.TenantID, g.Name, a.Issuer, ext)
	if err != nil {
		return identity.Target{}, false, err
	}
	// An unlink at a gate whose links this one adopts is asked the same.
	older, err := s.unlinkedAtOlderGates(ctx, g.Identity, a.Issuer, ext)
	if err != nil {
		return identity.Target{}, false, err
	}
	for _, u := range older {
		if u.TenantID == inv.TenantID && !inv.BringsBack(u) {
			return refuse("invite_does_not_lift_unlink")
		}
	}
	ended, redeemed, err := s.store.GateInvitationRedeem(ctx, inv.ID, store.UserIdentityRow{TenantID: inv.TenantID, Subject: inv.Subject,
		Gate: g.Name, Issuer: a.Issuer, ExternalSubject: ext, Email: a.Email, EmailVerified: true, CreatedAt: now,
		LandedBy: landedBy(g.Identity, a, store.IdentityLandedByInvitation)})
	if err != nil {
		return identity.Target{}, false, err
	}
	if !redeemed && unlinked && !inv.BringsBack(gone) {
		return refuse("invite_does_not_lift_unlink")
	}
	if !redeemed {
		// Its user was disabled or linked here since, or another sign-in
		// took it a moment ago.
		return refuse("invite_user_unavailable")
	}
	lifted := ""
	if unlinked {
		lifted = broughtBack(gone)
	}
	ev := invitationEvent(auditInviteRedeemed, inv, lifted)
	ev.ActorTenant, ev.ActorSubject, ev.SourceAddr = inv.TenantID, inv.Subject, source
	s.recordAuthEvent(ev)
	for _, o := range ended {
		ev := invitationEvent(auditInviteEnded, o, "the user signed in with another invitation")
		ev.ActorTenant, ev.ActorSubject, ev.SourceAddr = inv.TenantID, inv.Subject, source
		s.recordAuthEvent(ev)
	}
	return identity.Target{TenantID: inv.TenantID, Subject: inv.Subject}, true, nil
}

// authoritativeAddress reports whether the provider itself controls the
// address it calls verified.
//
// Google verifies an account made on somebody else's domain once, when it is
// made, and goes on calling the address verified after the domain gave it to
// another person; only for its own domains and for a Workspace's (the hd
// claim) does it know who holds it now. That is asked of every token Google
// issued, whatever the preset: config refuses Google under another one, and
// this must not rest on that alone.
//
// Any other provider may vouch for an address it has no authority over (a
// broker passes on what somebody else told it), so it is believed for the
// domains the operator listed and no other.
func authoritativeAddress(g config.AuthGate, a authgate.Assertion, email string) bool {
	google := g.OIDC != nil && g.OIDC.Preset == config.OIDCPresetGoogle
	if !google && !trustedInvitationDomain(g, email) {
		return false
	}
	if !google && !isGoogleIssuer(a.Issuer) {
		return true
	}
	domain := emailDomain(email)
	if domain == "gmail.com" || domain == "googlemail.com" {
		return true
	}
	hd, _ := a.Claims["hd"].(string)
	return strings.ToLower(hd) == domain
}

// isGoogleIssuer knows both spellings Google puts in iss.
func isGoogleIssuer(iss string) bool {
	return iss == config.GoogleIssuer || "https://"+iss == config.GoogleIssuer
}

func sameIssuer(a, b string) bool {
	return a == b || (isGoogleIssuer(a) && isGoogleIssuer(b))
}

// invitationIssuer is the one issuer whose tokens g accepts, "" when it has
// none (config loads no such gate with invitations on).
func invitationIssuer(g config.AuthGate) string {
	if g.OIDC == nil || g.OIDC.IssuerTemplate {
		return ""
	}
	return g.OIDC.Issuer
}

func trustedInvitationDomain(g config.AuthGate, email string) bool {
	return g.Identity != nil && slices.Contains(g.Identity.InvitationDomains, emailDomain(email))
}

// emailDomain is the domain of an address normalEmail returned.
func emailDomain(email string) string {
	_, domain, _ := strings.Cut(email, "@")
	return domain
}

// ---- the sweep ----

// sweepInvitations ends the invitations that expired. They matched nothing
// from that instant; this frees their addresses and writes the end down.
func (s *Server) sweepInvitations(ctx context.Context, now time.Time) {
	for i := 0; i < lifecycleBatches; i++ {
		due, err := s.store.GateInvitationListExpired(ctx, now, lifecycleBatch)
		if err != nil {
			slog.ErrorContext(ctx, "auth-lifecycle sweep: expired invitations", "err", err)
			return
		}
		progressed := false
		for _, r := range due {
			if err := s.endExpiredInvitation(ctx, r, now); err != nil {
				slog.ErrorContext(ctx, "auth-lifecycle sweep: ending an invitation", "tenant", r.TenantID, "id", r.ID, "err", err)
				continue
			}
			progressed = true
		}
		if len(due) < lifecycleBatch || !progressed {
			return
		}
	}
}

// deleteSpentInvitations drops the invitations used or ended long enough ago:
// the audit stream says what became of them, and nothing else needs the
// address any more.
func (s *Server) deleteSpentInvitations(ctx context.Context, now time.Time) {
	n, err := s.store.GateInvitationDeleteSpent(ctx, now.Add(-spentInvitationRetention))
	if err != nil {
		slog.ErrorContext(ctx, "auth-lifecycle sweep: spent invitations", "err", err)
	} else if n > 0 {
		slog.InfoContext(ctx, "auth-lifecycle sweep: deleted spent invitations", "rows", n)
	}
}

func (s *Server) endExpiredInvitation(ctx context.Context, r store.GateInvitationRow, now time.Time) error {
	ended, err := s.store.GateInvitationEnd(ctx, r.TenantID, r.ID, now)
	if ended {
		ev := invitationEvent(auditInviteExpired, r, "")
		ev.ActorSubject = lifecycleActor
		s.recordAuthAudit(ev)
	}
	return err
}

// ---- the routes ----

type createInvitationRequest struct {
	Gate      string                `json:"gate"`
	Email     string                `json:"email"`
	Subject   string                `json:"subject"`
	Create    *createInvitationUser `json:"create"`
	ExpiresAt *time.Time            `json:"expires_at"`
	Note      string                `json:"note"`
}

type createInvitationUser struct {
	Subject    string   `json:"subject"`
	AccessMode string   `json:"access_mode"`
	Groups     []string `json:"groups"`
}

type wireGateInvitation struct {
	ID        string    `json:"id"`
	TenantID  string    `json:"tenant_id"`
	Gate      string    `json:"gate"`
	Email     string    `json:"email"`
	Subject   string    `json:"subject"`
	Note      string    `json:"note"`
	CreatedAt time.Time `json:"created_at"`
	CreatedBy string    `json:"created_by"`
	ExpiresAt time.Time `json:"expires_at"`
	// UsedAt and UsedSubject say which provider account used it.
	UsedAt      *time.Time `json:"used_at,omitempty"`
	UsedSubject string     `json:"used_subject,omitempty"`
	EndedAt     *time.Time `json:"ended_at,omitempty"`
	// Live is whether a sign-in can still use it.
	Live bool `json:"live"`
}

func toWireInvitation(r store.GateInvitationRow, now time.Time) wireGateInvitation {
	return wireGateInvitation{ID: r.ID, TenantID: r.TenantID, Gate: r.Gate, Email: r.EmailNorm, Subject: r.Subject, Note: r.Note,
		CreatedAt: r.CreatedAt.UTC(), CreatedBy: r.CreatedBy, ExpiresAt: r.ExpiresAt.UTC(), UsedAt: wireErasedAt(r.UsedAt),
		UsedSubject: r.UsedSubject, EndedAt: wireErasedAt(r.EndedAt), Live: r.Live(now)}
}

// handleListGateInvitations serves GET /v1/_users/invitations: those neither
// used nor ended, and with ?all=1 the rest too. Like the delete it does not
// ask for the gate's option: turning that off leaves the rows, and an operator
// must still see and end them.
//
// An auth:manage credential is shown those it could itself end and no other:
// the rest are addresses of people it has no say over.
func (s *Server) handleListGateInvitations(w http.ResponseWriter, r *http.Request) {
	if !s.requireStore(w) {
		return
	}
	tenant, caller, ok := s.manageTenant(w, r.Context(), r.URL.Query().Get("tenant"))
	if !ok {
		return
	}
	rows, err := s.store.GateInvitationList(r.Context(), tenant, r.URL.Query().Get("all") == "1")
	if err == nil && caller == gateCallerManager {
		rows, err = s.invitationsManagerMayEnd(r.Context(), tenant, rows)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "invitation_list_failed", err.Error())
		return
	}
	now := time.Now()
	out := make([]wireGateInvitation, 0, len(rows))
	for _, row := range rows {
		out = append(out, toWireInvitation(row, now))
	}
	writeJSON(w, http.StatusOK, map[string]any{"invitations": out})
}

// invitationsManagerMayEnd keeps the rows whose user the calling auth:manage
// credential could end an invitation for: the two questions
// handleEndGateInvitation asks, without the refusal records an attempt leaves.
// A question that cannot be answered fails the list rather than shortening it.
func (s *Server) invitationsManagerMayEnd(ctx context.Context, tenant string, rows []store.GateInvitationRow) ([]store.GateInvitationRow, error) {
	p, _ := auth.PrincipalFromContext(ctx)
	may := map[string]bool{} // by subject: one user may hold several
	out := make([]store.GateInvitationRow, 0, len(rows))
	for _, r := range rows {
		ok, asked := may[r.Subject]
		if !asked {
			res := authz.EvaluateSurface(ctx, p.Effective, manageUser(r.Subject), true)
			if res.Unavailable {
				return nil, errors.New("access control could not be evaluated; retry")
			}
			above, _, err := s.aboveFloor(ctx, tenant, r.Subject, nil)
			if err != nil && !isNotFound(err) {
				return nil, fmt.Errorf("checking an invited user: %w", err)
			}
			ok = res.Allowed && !above
			may[r.Subject] = ok
		}
		if ok {
			out = append(out, r)
		}
	}
	return out, nil
}

// handleEndGateInvitation serves DELETE /v1/_users/invitations/{id}.
func (s *Server) handleEndGateInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.requireStore(w) {
		return
	}
	ctx := r.Context()
	tenant, caller, ok := s.manageTenant(w, ctx, r.URL.Query().Get("tenant"))
	if !ok {
		return
	}
	id := r.PathValue("id")
	inv, err := s.store.GateInvitationGet(ctx, tenant, id)
	if isNotFound(err) {
		writeJSONError(w, http.StatusNotFound, "invitation_not_found", "no such invitation in this tenant")
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "invitation_end_failed", err.Error())
		return
	}
	if !s.mayManageInvited(w, ctx, inv.Subject) {
		return
	}
	if _, ok := s.holdManagerToFloorTarget(w, ctx, caller, nil, tenant, inv.Subject, "end_gate_invitation", false); !ok {
		return
	}
	switch {
	case !inv.UsedAt.IsZero():
		writeInvitationUsed(w)
		return
	case !inv.EndedAt.IsZero():
		w.WriteHeader(http.StatusNoContent)
		return
	}
	in, err := s.recordIntent(ctx, invitationEvent(auditInviteEnded, inv, ""))
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	ended, err := s.store.GateInvitationEnd(ctx, tenant, id, time.Now().UTC())
	if err != nil {
		s.recordFailed(ctx, in)
		writeJSONError(w, http.StatusInternalServerError, "invitation_end_failed", err.Error())
		return
	}
	if !ended {
		// Used or ended since it was read. The two are not the same answer:
		// a used one let the person in.
		s.recordFailed(ctx, in)
		if inv, err = s.store.GateInvitationGet(ctx, tenant, id); err == nil && !inv.UsedAt.IsZero() {
			writeInvitationUsed(w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	s.recordDone(ctx, in)
	w.WriteHeader(http.StatusNoContent)
}

func writeInvitationUsed(w http.ResponseWriter) {
	writeJSONError(w, http.StatusConflict, "invite_used",
		"the person signed in with this invitation; remove their identity at the gate, or disable the user, to keep them out")
}

// handleCreateGateInvitation serves POST /v1/_users/invitations.
func (s *Server) handleCreateGateInvitation(w http.ResponseWriter, r *http.Request) {
	if !s.requireStore(w) {
		return
	}
	ctx := r.Context()
	tenant, caller, ok := s.manageTenant(w, ctx, r.URL.Query().Get("tenant"))
	if !ok {
		return
	}
	var req createInvitationRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	// In microseconds, what Postgres keeps.
	now := time.Now().UTC().Truncate(time.Microsecond)
	n := store.GateInvitationNew{Invitation: store.GateInvitationRow{TenantID: tenant, CreatedBy: principalSubject(ctx),
		IssuedByManager: caller == gateCallerManager, CreatedAt: now}}
	inv := &n.Invitation
	gate, ok := s.invitingGate(w, req.Gate, tenant)
	if !ok {
		return
	}
	inv.Gate, inv.Issuer = gate.Name, invitationIssuer(gate)
	if inv.EmailNorm, ok = normalEmail(req.Email); !ok {
		writeJSONError(w, http.StatusBadRequest, "invalid_email", "email must be one address")
		return
	}
	if gate.OIDC.Preset != config.OIDCPresetGoogle && !trustedInvitationDomain(gate, inv.EmailNorm) {
		writeJSONError(w, http.StatusBadRequest, "email_domain_not_allowed",
			"this gate's provider is not trusted for that address's domain (identity_map.invitation_domains)")
		return
	}
	if !gate.Identity.InvitableDomain(emailDomain(inv.EmailNorm), tenant) {
		writeJSONError(w, http.StatusBadRequest, "email_domain_not_allowed",
			"this gate takes no invitations for that address's domain in this tenant")
		return
	}
	if inv.Note, ok = guestNote(w, req.Note); !ok {
		return
	}
	if inv.ExpiresAt, ok = invitationExpiry(w, req.ExpiresAt, now); !ok {
		return
	}
	if !s.invitationAllowed(w, ctx) {
		return
	}
	req.Subject = strings.TrimSpace(req.Subject)
	switch {
	case (req.Subject == "") == (req.Create == nil):
		writeJSONError(w, http.StatusBadRequest, "invalid_body", "name the user with subject, or make one with create, not both")
		return
	case req.Create != nil:
		ok = s.invitedNewUser(w, ctx, caller, gate, *req.Create, &n)
	default:
		inv.Subject = req.Subject
		ok = s.invitableUser(w, ctx, caller, *inv)
	}
	if !ok || !s.freeInvitedAddress(w, ctx, *inv, now) {
		return
	}
	id, err := password.NewID("giv_")
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "invitation_create_failed", err.Error())
		return
	}
	inv.ID = id
	s.createInvitation(w, ctx, n)
}

// createInvitation writes n between its audit records and answers.
func (s *Server) createInvitation(w http.ResponseWriter, ctx context.Context, n store.GateInvitationNew) {
	inv := n.Invitation
	events := []audit.Event{invitationEvent(auditInviteCreated, inv, "")}
	if n.User != nil {
		events = append(events, audit.Event{Action: "user_created", TargetTenant: inv.TenantID, TargetSubject: inv.Subject,
			AuthTargetAccessMode: n.User.AccessMode, UserStatus: n.User.Status, AuthGroupsAdded: n.Groups})
	}
	var intents []changeIntent
	settle := func(record func(context.Context, changeIntent)) {
		for _, in := range intents {
			record(ctx, in)
		}
	}
	for _, ev := range events {
		in, err := s.recordIntent(ctx, ev)
		if err != nil {
			settle(s.recordFailed)
			writeAuditUnavailable(w)
			return
		}
		intents = append(intents, in)
	}
	if err := s.store.GateInvitationCreate(ctx, n); err != nil {
		settle(s.recordFailed)
		writeInvitationError(w, err)
		return
	}
	settle(s.recordDone)
	if n.User != nil {
		if len(n.Groups) > 0 {
			s.aclPublished(ctx, inv.TenantID, "user_created", inv.Subject)
		}
		if n.Budget != nil {
			s.loadUserLimit(ctx, inv.TenantID, inv.Subject)
		}
		s.ProvisionIdentityDocs(ctx, inv.TenantID, inv.Subject)
	}
	writeJSON(w, http.StatusCreated, toWireInvitation(inv, inv.CreatedAt))
}

// invitingGate checks that name is a gate that takes invitations into tenant.
// One that can land nobody there takes none for it, which also keeps "this
// address is invited already" from an operator the gate is not for.
func (s *Server) invitingGate(w http.ResponseWriter, name, tenant string) (config.AuthGate, bool) {
	name = strings.TrimSpace(name)
	g, ok := s.configuredGate(name)
	if !ok {
		writeJSONError(w, http.StatusNotFound, "unknown_gate", "no such sign-in gate")
		return config.AuthGate{}, false
	}
	if g.Identity == nil || !g.Identity.Invitations || !g.Identity.LandsIn(tenant) || invitationIssuer(g) == "" {
		writeJSONError(w, http.StatusBadRequest, "gate_takes_no_invitations",
			"this gate takes no invitations for this tenant (identity_map.invitations)")
		return config.AuthGate{}, false
	}
	return g, true
}

func invitationExpiry(w http.ResponseWriter, asked *time.Time, now time.Time) (time.Time, bool) {
	if asked == nil {
		return now.Add(defaultInvitationTTL), true
	}
	at := asked.UTC().Truncate(time.Microsecond)
	if !at.After(now) || at.After(now.Add(maxInvitationTTL)) {
		writeJSONError(w, http.StatusBadRequest, "invalid_expires_at", "expires_at must be in the future, at most 30 days ahead")
		return time.Time{}, false
	}
	return at, true
}

// invitationAllowed counts one creation for the calling operator and refuses
// past the limit. A throttle that cannot be read refuses.
func (s *Server) invitationAllowed(w http.ResponseWriter, ctx context.Context) bool {
	p, _ := auth.PrincipalFromContext(ctx)
	h, err := s.hasher()
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return false
	}
	key := "gateinvite:" + h.Hash("gate-invite\x00"+p.TenantID+"\x00"+p.Subject)
	guard := s.AuthGuard()
	_, until, err := guard.Standing(ctx, key)
	held, n := until.After(time.Now()), 0
	if err == nil && !held {
		n, err = guard.Count(ctx, key, invitationWindow, authguard.After(invitationLimit, invitationWindow))
	}
	switch {
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return false
	case held || n > invitationLimit:
		writeJSONError(w, http.StatusTooManyRequests, "too_many_invitations",
			fmt.Sprintf("an operator makes at most %d invitations an hour", invitationLimit))
		return false
	}
	return true
}

// refusesNamedSubject refuses, and reports that it did, a subject whose name already says who may sign in as
// it: the runtime's, a workspace application's, a guest's, and the gate's own
// <gate>:<id>, which is the user of that id there.
func (s *Server) refusesNamedSubject(w http.ResponseWriter, gate, subject string) bool {
	msg := ""
	switch {
	case wsspec.IsReservedSubject(subject):
		msg = "that subject is reserved for a workspace's application"
	case auth.IsReservedSubject(subject):
		msg = reservedSubjectMessage(subject)
	case store.IsGuestSubject(subject):
		msg = "a guest signs in to its home tenant; invite the home user there"
	case strings.HasPrefix(subject, gate+":"):
		msg = "a subject starting with " + gate + ": is the gate's own name for one of its accounts"
	default:
		return false
	}
	writeJSONError(w, http.StatusBadRequest, "reserved_subject", msg)
	return true
}

// mayManageInvited asks the caller's access-control set about the one user an
// invitation is for, as every /v1/_users/{subject} route does. The route gate
// could not: these paths do not name the user, so it asked about users in
// general, which a rule on one user does not answer.
func (s *Server) mayManageInvited(w http.ResponseWriter, ctx context.Context, subject string) bool {
	if refusal := s.aclAsk(ctx, manageUser(subject)); refusal != nil {
		writeACLReply(w, *refusal)
		return false
	}
	return true
}

func manageUser(subject string) authz.Surface {
	return authz.Surface{Action: "manage", Type: "principal", Name: "user:" + subject}
}

// invitableUser checks that inv's user exists and can be bound at its gate.
func (s *Server) invitableUser(w http.ResponseWriter, ctx context.Context, caller gateCaller, inv store.GateInvitationRow) bool {
	if s.refusesNamedSubject(w, inv.Gate, inv.Subject) || !s.mayManageInvited(w, ctx, inv.Subject) {
		return false
	}
	u, err := s.store.UserGet(ctx, inv.TenantID, inv.Subject)
	switch {
	case isNotFound(err):
		writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
		return false
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "invitation_create_failed", err.Error())
		return false
	case !u.ErasedAt.IsZero():
		writeUserErased(w)
		return false
	}
	if _, ok := s.holdManagerToFloorTarget(w, ctx, caller, nil, inv.TenantID, inv.Subject, "gate_invitation", false); !ok {
		return false
	}
	if u.Status == "disabled" {
		writeJSONError(w, http.StatusConflict, "user_disabled", "the user is disabled; enable it first")
		return false
	}
	ids, err := s.store.UserIdentityListSubject(ctx, inv.TenantID, inv.Subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "invitation_create_failed", err.Error())
		return false
	}
	for _, id := range ids {
		if id.Gate == inv.Gate {
			writeJSONError(w, http.StatusConflict, "identity_exists",
				"the user has an identity at this gate; remove it first to move the person to another account")
			return false
		}
	}
	return true
}

// invitedNewUser fills n with the user the call makes: isolated unless asked
// otherwise, as a gate makes one. A website's credential makes nothing more.
//
// The user is active: an operator's own invitation is the approval. Not a
// website's on a gate whose new users wait for one; there it is pending, as
// its password-gate invites are (redeemedUserStatus).
func (s *Server) invitedNewUser(w http.ResponseWriter, ctx context.Context, caller gateCaller, g config.AuthGate, req createInvitationUser, n *store.GateInvitationNew) bool {
	inv := &n.Invitation
	inv.Subject = strings.TrimSpace(req.Subject)
	if inv.Subject == "" {
		id, err := password.NewID("inv-")
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "invitation_create_failed", err.Error())
			return false
		}
		inv.Subject = id
	}
	if s.refusesNamedSubject(w, inv.Gate, inv.Subject) {
		return false
	}
	if !connector.ValidUserID(inv.Subject) {
		writeJSONError(w, http.StatusBadRequest, "invalid_subject", "create.subject may hold letters, digits and _-:.@| only")
		return false
	}
	// Asked here too, unlike by POST /v1/_users: nobody makes an active user
	// this way whom they could not approve.
	if !s.mayManageInvited(w, ctx, inv.Subject) {
		return false
	}
	mode := strings.TrimSpace(req.AccessMode)
	if mode == "" {
		mode = "isolated"
	}
	if !store.ValidUserAccessMode(mode) {
		writeJSONError(w, http.StatusBadRequest, "invalid_access_mode", "access_mode must be one of tenant|isolated")
		return false
	}
	if caller == gateCallerManager && (mode != "isolated" || len(req.Groups) > 0) {
		writeJSONError(w, http.StatusForbidden, "beyond_floor",
			"an "+auth.ScopeAuthManage+" token invites a new user as isolated and in no group")
		return false
	}
	// Asked as the group routes ask the same joins.
	groups, _, ok := s.guestGroupChange(w, ctx, inv.TenantID, inv.Subject, req.Groups)
	if !ok {
		return false
	}
	n.Groups = groups
	status := "active"
	if caller == gateCallerManager && g.Identity.NewUsersWait(inv.TenantID) {
		status = store.UserStatusPending
	}
	n.User = &store.UserRow{TenantID: inv.TenantID, Subject: inv.Subject, AccessMode: mode, Status: status,
		CreatedAt: inv.CreatedAt, CreatedBy: inv.CreatedBy}
	if b := s.floorNewUserBudget(); b != nil {
		n.Budget = &store.TokenLimitRow{SoftLimit: b.SoftLimit, HardLimit: b.HardLimit, UpdatedBy: inv.CreatedBy}
	}
	return true
}

// freeInvitedAddress refuses an address invited at the gate already, and ends
// an expired invitation that still holds it.
func (s *Server) freeInvitedAddress(w http.ResponseWriter, ctx context.Context, inv store.GateInvitationRow, now time.Time) bool {
	prior, err := s.store.GateInvitationOpen(ctx, inv.Gate, inv.EmailNorm)
	if isNotFound(err) {
		return true
	}
	if err == nil && prior.Live(now) {
		writeInvitationExists(w)
		return false
	}
	if err == nil {
		err = s.endExpiredInvitation(ctx, prior, now)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "invitation_create_failed", err.Error())
	}
	return err == nil
}

func writeInvitationExists(w http.ResponseWriter) {
	writeJSONError(w, http.StatusConflict, "invite_exists", "this address has a live invitation at this gate; end it first")
}

func writeInvitationError(w http.ResponseWriter, err error) {
	var conflict *store.ErrConflict
	var nf *store.ErrNotFound
	switch {
	case errors.As(err, &conflict) && conflict.Kind == "gate_invitation":
		writeInvitationExists(w)
	case errors.As(err, &conflict) && conflict.Kind == "user":
		writeJSONError(w, http.StatusConflict, "user_exists", "a user with that subject already exists in this tenant")
	case errors.As(err, &nf) && nf.Kind == "group":
		writeJSONError(w, http.StatusBadRequest, "unknown_group", "no group "+nf.ID+" in this tenant")
	case errors.As(err, &nf) && nf.Kind == "user":
		// It passed every check a moment ago.
		writeJSONError(w, http.StatusConflict, "user_changed", "the user was deleted, disabled or linked at the gate meanwhile")
	default:
		writeJSONError(w, http.StatusInternalServerError, "invitation_create_failed", err.Error())
	}
}
