package http

// guests.go — RFC IP P1: guest membership. A user of one tenant (the home
// user) is admitted to work in another. The guest is an ordinary user of the
// admitting tenant, subject guest:<home tenant>:<home subject>; the membership
// row says whose it is and until when.
//
// Two things end a guest's access, and either alone is enough:
//
//   - every request and run start asks whether the membership stands NOW
//     (guestPrincipalStands, ownerRemovedReasonOnce), so an expiry or a home
//     user's end holds at its own instant on every replica;
//   - endGuest writes it down: the membership ended, the user disabled, its
//     credentials revoked, its runs cancelled, the audit record.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The audit actions of a membership, in the admitting tenant's stream.
const (
	auditGuestRemoved = "guest_removed"
	auditGuestExpired = "guest_expired"
)

// Why a membership ended (guest_memberships.end_reason, the audit reason).
const (
	guestEndRemoved  = "removed"
	guestEndExpired  = "expired"
	guestEndUser     = "guest user disabled or deleted"
	guestEndHomeUser = "home user disabled or deleted"
)

// maxGuestNote bounds the admitting operator's line, in characters.
const maxGuestNote = 500

func (s *Server) guestsConfig() config.AuthGuests { return s.cfg().ResolvedAuth.Guests }

// guestMembership reads the membership of (tenant, subject), ended or not;
// false when the subject is no guest. Only a guest-shaped subject costs a
// read, so nobody else pays for the feature.
func (s *Server) guestMembership(ctx context.Context, tenant, subject string) (store.GuestRow, bool, error) {
	if s.store == nil || !store.IsGuestSubject(subject) {
		return store.GuestRow{}, false, nil
	}
	g, err := s.store.GuestGet(ctx, tenant, subject)
	if isNotFound(err) {
		return store.GuestRow{}, false, nil
	}
	return g, err == nil, err
}

// guestStands reports whether g admits its person at now. A home tenant taken
// out of auth.guests.sources suspends its guests rather than ending them:
// nothing is written, and listing it again restores them.
func (s *Server) guestStands(g store.GuestRow, now time.Time) bool {
	return g.Live(now) && s.guestsConfig().Allows(g.HomeTenant)
}

// guestPrincipalStands is the per-request check of a guest's token: its
// membership stands, and the token holds no more than a member's scopes —
// an operator token minted for the subject by hand included. True for every
// principal that is no guest. Fails closed on a store fault.
func (s *Server) guestPrincipalStands(ctx context.Context, p auth.Principal) bool {
	g, guest, err := s.guestMembership(ctx, p.TenantID, p.Subject)
	if err != nil {
		if ctx.Err() == nil {
			slog.ErrorContext(ctx, "auth: reading a guest's membership failed (refusing)", "tenant", p.TenantID, "err", err)
		}
		return false
	}
	if !guest {
		return true
	}
	if !s.guestStands(g, time.Now()) {
		return false
	}
	// The personal worker token is a person's own, though single-purpose.
	if auth.HasScope(p.Scopes, auth.ScopeTenant) || (auth.HoldsSinglePurposeScope(p.Scopes) && !p.Restrictions.WorkerPersonal) {
		slog.WarnContext(ctx, "auth: refused a guest's token that holds more than a member's scopes", "tenant", p.TenantID, "token_def", p.TokenDefID)
		return false
	}
	return true
}

// guestEvent is g's audit record.
func guestEvent(action string, g store.GuestRow, reason string) audit.Event {
	ev := audit.Event{Action: action, TargetTenant: g.TenantID, TargetSubject: g.Subject, AuthReason: reason,
		GuestHomeTenant: g.HomeTenant, GuestHomeSubject: g.HomeSubject, GuestNote: g.Note}
	if !g.ExpiresAt.IsZero() {
		ev.GuestExpiresAt = g.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return ev
}

// recordGuestEnd records a membership nobody ended through its own route: the
// sweep's, or one that went with an account. The actor is the caller, else
// the sweep.
func (s *Server) recordGuestEnd(ctx context.Context, action string, g store.GuestRow, reason string) {
	slog.InfoContext(ctx, "auth: "+action, "tenant", g.TenantID, "subject", g.Subject, "reason", reason)
	if s.tokenAudit == nil {
		return
	}
	ev := guestEvent(action, g, reason)
	ev.ActorSubject = lifecycleActor
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		ev.ActorTenant, ev.ActorSubject, ev.ActorTokenSuffix = p.TenantID, p.Subject, p.TokenSuffix
	}
	if err := s.tokenAudit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "auth: audit write failed", "err", err)
	}
}

// endGuest ends g as a disable ends a user: the membership and the user's
// status first, so nothing new starts, then its credentials, then its live
// runs. Every step runs whatever the one before answered, and each is
// idempotent, so a retry finishes what a failed call left. It reports whether
// this call is the one that ended the membership.
func (s *Server) endGuest(ctx context.Context, g store.GuestRow, reason string) (bool, error) {
	ended, err := s.store.GuestEnd(ctx, g.TenantID, g.Subject, reason, time.Now().UTC())
	errs := []error{err}
	if _, err := s.endSubjectCredentials(ctx, g.TenantID, g.Subject, teardownDisable); err != nil {
		errs = append(errs, err)
	}
	if _, err := s.cancelRemovedOwnerRuns(ctx, g.TenantID, g.Subject, reasonOwnerGuestEnded); err != nil {
		errs = append(errs, err)
	}
	return ended, errors.Join(errs...)
}

// settleGuest is endGuest for an end nobody will retry by hand: the sweep's,
// and one that goes with a home account. The live runs go first, and a run
// that could not be cancelled leaves the membership un-ended, so the next
// sweep finds it due and tries again; meanwhile it no longer stands and
// admits nothing new. Revoking the credentials needs no such retry: an ended
// membership refuses them, and a new admission revokes them first.
func (s *Server) settleGuest(ctx context.Context, g store.GuestRow, reason string) (bool, error) {
	if _, err := s.cancelRemovedOwnerRuns(ctx, g.TenantID, g.Subject, reasonOwnerGuestEnded); err != nil {
		return false, err
	}
	return s.endGuest(ctx, g, reason)
}

// endGuestsOf ends what membership (tenant, subject)'s account carried: its
// own, when it is a guest's user, and those it has in other tenants, when it
// is a home user. Called by the teardown of an ended account, which ends the
// account's own credentials itself.
func (s *Server) endGuestsOf(ctx context.Context, tenant, subject string) error {
	var errs []error
	if g, guest, err := s.guestMembership(ctx, tenant, subject); err != nil {
		errs = append(errs, err)
	} else if guest && g.EndedAt.IsZero() {
		ended, err := s.store.GuestEnd(ctx, tenant, subject, guestEndUser, time.Now().UTC())
		if err != nil {
			errs = append(errs, err)
		}
		if ended {
			s.recordGuestEnd(ctx, auditGuestRemoved, g, guestEndUser)
		}
	}
	homes, err := s.store.GuestListByHome(ctx, tenant, subject)
	if err != nil {
		errs = append(errs, err)
	}
	for _, g := range homes {
		ended, err := s.settleGuest(ctx, g, guestEndHomeUser)
		if err != nil {
			errs = append(errs, fmt.Errorf("tenant %s: %w", g.TenantID, err))
		}
		if ended {
			s.recordGuestEnd(ctx, auditGuestRemoved, g, guestEndHomeUser)
		}
	}
	return errors.Join(errs...)
}

// sweepGuests ends the memberships that no longer stand: expired, and any an
// account's teardown could not finish. Their tokens were refused from the
// instant they lapsed; this writes the end down, revokes the credentials and
// cancels the runs.
func (s *Server) sweepGuests(ctx context.Context, now time.Time) {
	for i := 0; i < lifecycleBatches; i++ {
		due, err := s.store.GuestListDue(ctx, now, lifecycleBatch)
		if err != nil {
			slog.ErrorContext(ctx, "auth-lifecycle sweep: due guests", "err", err)
			return
		}
		progressed := 0
		for _, g := range due {
			if ended, err := s.endLapsedGuest(ctx, g, now); err != nil {
				slog.ErrorContext(ctx, "auth-lifecycle sweep: ending a guest", "tenant", g.TenantID, "subject", g.Subject, "err", err)
			} else if ended {
				progressed++
			}
		}
		if len(due) < lifecycleBatch || progressed == 0 {
			return
		}
	}
}

// endLapsedGuest ends a membership that stopped standing by itself, recorded
// as what it was.
func (s *Server) endLapsedGuest(ctx context.Context, g store.GuestRow, now time.Time) (bool, error) {
	action, reason := auditGuestRemoved, guestEndHomeUser
	switch {
	case g.Expired(now):
		action, reason = auditGuestExpired, guestEndExpired
	case g.Status != "active":
		reason = guestEndUser
	}
	ended, err := s.settleGuest(ctx, g, reason)
	if ended {
		s.recordGuestEnd(ctx, action, g, reason)
	}
	return ended, err
}

// ---- the routes ----

type admitGuestRequest struct {
	HomeTenant  string     `json:"home_tenant"`
	HomeSubject string     `json:"home_subject"`
	AccessMode  string     `json:"access_mode"`
	Groups      []string   `json:"groups"`
	ExpiresAt   *time.Time `json:"expires_at"`
	Note        string     `json:"note"`
}

// updateGuestRequest is PATCH's body; an absent field is left as it is.
type updateGuestRequest struct {
	Groups *[]string `json:"groups"`
	// ExpiresAt is a time, or null to remove the expiry.
	ExpiresAt json.RawMessage `json:"expires_at"`
	Note      *string         `json:"note"`
}

type wireGuest struct {
	TenantID    string     `json:"tenant_id"`
	Subject     string     `json:"subject"`
	HomeTenant  string     `json:"home_tenant"`
	HomeSubject string     `json:"home_subject"`
	DisplayName string     `json:"display_name"`
	AccessMode  string     `json:"access_mode"`
	Groups      []string   `json:"groups"`
	ExpiresAt   *time.Time `json:"expires_at,omitempty"`
	Note        string     `json:"note"`
	CreatedAt   time.Time  `json:"created_at"`
	CreatedBy   string     `json:"created_by"`
	// Live is false while the membership has lapsed (expired, its home user
	// gone, its home tenant no longer a source) and is not ended yet.
	Live bool `json:"live"`
}

func (s *Server) toWireGuest(ctx context.Context, g store.GuestRow) (wireGuest, error) {
	groups, err := s.store.GroupsOfSubject(ctx, g.TenantID, g.Subject)
	if err != nil {
		return wireGuest{}, err
	}
	return wireGuest{TenantID: g.TenantID, Subject: g.Subject, HomeTenant: g.HomeTenant, HomeSubject: g.HomeSubject,
		DisplayName: g.DisplayName, AccessMode: g.AccessMode, Groups: groups, ExpiresAt: wireErasedAt(g.ExpiresAt),
		Note: g.Note, CreatedAt: g.CreatedAt.UTC(), CreatedBy: g.CreatedBy, Live: s.guestStands(g, time.Now())}, nil
}

// guestTenant is the start every guest route shares: 404 while no tenant is a
// source, and the admitting tenant the caller manages.
func (s *Server) guestTenant(w http.ResponseWriter, r *http.Request) (string, bool) {
	if !s.guestsConfig().Enabled() {
		http.NotFound(w, r)
		return "", false
	}
	if !s.requireStore(w) {
		return "", false
	}
	tenant, _, ok := s.manageTenant(w, r.Context(), r.URL.Query().Get("tenant"))
	if !ok {
		return "", false
	}
	if tenant == "" {
		writeJSONError(w, http.StatusBadRequest, "tenant_required", "a guest is admitted to a named tenant, not to the shared one")
		return "", false
	}
	return tenant, true
}

// handleListGuests serves GET /v1/_users/guests: the tenant's memberships
// that were not ended.
func (s *Server) handleListGuests(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.guestTenant(w, r)
	if !ok {
		return
	}
	rows, err := s.store.GuestList(r.Context(), tenant)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "guest_list_failed", err.Error())
		return
	}
	out := make([]wireGuest, 0, len(rows))
	for _, g := range rows {
		wg, err := s.toWireGuest(r.Context(), g)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "guest_list_failed", err.Error())
			return
		}
		out = append(out, wg)
	}
	writeJSON(w, http.StatusOK, map[string]any{"guests": out})
}

// handleAdmitGuest serves POST /v1/_users/guests.
func (s *Server) handleAdmitGuest(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.guestTenant(w, r)
	if !ok {
		return
	}
	var req admitGuestRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	// In microseconds, what Postgres keeps: the admission is then the same
	// instant on both backends, and max_ttl is counted from exactly it.
	ctx, now := r.Context(), time.Now().UTC().Truncate(time.Microsecond)
	req.HomeTenant, req.HomeSubject = strings.TrimSpace(req.HomeTenant), strings.TrimSpace(req.HomeSubject)
	if !s.guestsConfig().Allows(req.HomeTenant) {
		writeJSONError(w, http.StatusForbidden, "guest_source_not_allowed",
			"users of that home_tenant may not be guests here (auth.guests.sources)")
		return
	}
	if req.HomeTenant == tenant {
		writeJSONError(w, http.StatusBadRequest, "guest_of_own_tenant", "home_tenant is the admitting tenant itself")
		return
	}
	// The prefixed subject must be one every other surface accepts; a home
	// subject it makes too long, or that holds a "/", cannot be a guest.
	subject := store.GuestSubject(req.HomeTenant, req.HomeSubject)
	if req.HomeSubject == "" || !connector.ValidUserID(subject) {
		writeJSONError(w, http.StatusBadRequest, "invalid_home_subject",
			"home_subject is empty, or cannot be part of a guest's subject (letters, digits and _-:.@| only, 320 characters with its prefix)")
		return
	}
	if !store.ValidUserAccessMode(req.AccessMode) {
		writeJSONError(w, http.StatusBadRequest, "invalid_access_mode", "access_mode must be one of tenant|isolated")
		return
	}
	note, ok := guestNote(w, req.Note)
	if !ok {
		return
	}
	var asked time.Time
	if req.ExpiresAt != nil {
		asked = *req.ExpiresAt
	}
	expires, ok := s.guestExpiry(w, asked, now, now)
	if !ok {
		return
	}
	add, remove, ok := s.guestGroupChange(w, ctx, tenant, subject, req.Groups)
	if !ok {
		return
	}
	prior, guest, err := s.guestMembership(ctx, tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "guest_admit_failed", err.Error())
		return
	}
	if guest && s.guestStands(prior, now) {
		writeGuestExists(w)
		return
	}
	ev := guestEvent("guest_admitted", store.GuestRow{TenantID: tenant, Subject: subject, HomeTenant: req.HomeTenant,
		HomeSubject: req.HomeSubject, ExpiresAt: expires, Note: note}, "")
	ev.AuthTargetAccessMode, ev.AuthGroupsAdded, ev.AuthGroupsRemoved = req.AccessMode, add, remove
	in, err := s.recordIntent(ctx, ev)
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	if guest {
		// Whatever the earlier membership left must be gone before the same
		// user is active again: a token its end could not retire would work
		// once more. One that lapsed and was not swept is ended here.
		if _, err := s.endLapsedGuest(ctx, prior, now); err != nil {
			s.recordFailed(ctx, in)
			writeJSONError(w, http.StatusInternalServerError, "guest_admit_failed", "the earlier membership could not be ended: "+err.Error())
			return
		}
	}
	admission := store.GuestAdmission{TenantID: tenant, HomeTenant: req.HomeTenant, HomeSubject: req.HomeSubject,
		AccessMode: req.AccessMode, ExpiresAt: expires, Note: note, At: now, By: principalSubject(ctx), AddGroups: add, RemoveGroups: remove}
	// The deployment's new_user budget, as a user made with POST /v1/_users.
	if b := s.floorNewUserBudget(); b != nil {
		admission.Budget = &store.TokenLimitRow{SoftLimit: b.SoftLimit, HardLimit: b.HardLimit, UpdatedBy: admission.By}
	}
	g, err := s.store.GuestAdmit(ctx, admission)
	if err != nil {
		s.recordFailed(ctx, in)
		writeGuestError(w, err, "guest_admit_failed")
		return
	}
	s.recordDone(ctx, in)
	s.aclPublished(ctx, tenant, "guest_admitted", subject)
	if admission.Budget != nil {
		s.loadUserLimit(ctx, tenant, subject)
	}
	s.ProvisionIdentityDocs(ctx, tenant, subject)
	s.writeGuest(w, ctx, http.StatusCreated, g)
}

// handleUpdateGuest serves PATCH /v1/_users/guests/{subject}: groups, expiry
// and note.
func (s *Server) handleUpdateGuest(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.guestTenant(w, r)
	if !ok {
		return
	}
	var req updateGuestRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	ctx, now := r.Context(), time.Now().UTC()
	g, guest, err := s.guestMembership(ctx, tenant, r.PathValue("subject"))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "guest_update_failed", err.Error())
		return
	}
	// A lapsed membership is not revived by a later expiry: its end has
	// held since that instant. Admitting again checks the home user again.
	if !guest || !g.Live(now) {
		writeGuestNotFound(w)
		return
	}
	patch := store.GuestPatch{At: now, By: principalSubject(ctx)}
	after := g
	if req.Note != nil {
		note, ok := guestNote(w, *req.Note)
		if !ok {
			return
		}
		patch.Note, after.Note = &note, note
	}
	if len(req.ExpiresAt) > 0 {
		var asked *time.Time
		if err := json.Unmarshal(req.ExpiresAt, &asked); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_expires_at", "expires_at must be an RFC 3339 time, or null for none")
			return
		}
		if asked == nil {
			asked = &time.Time{}
		}
		expires, ok := s.guestExpiry(w, *asked, g.CreatedAt, now)
		if !ok {
			return
		}
		patch.ExpiresAt, after.ExpiresAt = &expires, expires
	}
	if req.Groups != nil {
		if patch.AddGroups, patch.RemoveGroups, ok = s.guestGroupChange(w, ctx, tenant, g.Subject, *req.Groups); !ok {
			return
		}
	}
	ev := guestEvent("guest_changed", after, "")
	ev.AuthGroupsAdded, ev.AuthGroupsRemoved = patch.AddGroups, patch.RemoveGroups
	in, err := s.recordIntent(ctx, ev)
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	after, err = s.store.GuestUpdate(ctx, tenant, g.Subject, patch)
	if err != nil {
		s.recordFailed(ctx, in)
		writeGuestError(w, err, "guest_update_failed")
		return
	}
	s.recordDone(ctx, in)
	if len(patch.AddGroups)+len(patch.RemoveGroups) > 0 {
		s.aclPublished(ctx, tenant, "guest_changed", g.Subject)
	}
	s.writeGuest(w, ctx, http.StatusOK, after)
}

// handleRemoveGuest serves DELETE /v1/_users/guests/{subject}. The guest's
// user stays, disabled. Repeating it on an ended membership ends again
// whatever a failed call left standing.
func (s *Server) handleRemoveGuest(w http.ResponseWriter, r *http.Request) {
	tenant, ok := s.guestTenant(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	g, guest, err := s.guestMembership(ctx, tenant, r.PathValue("subject"))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "guest_remove_failed", err.Error())
		return
	}
	if !guest {
		writeGuestNotFound(w)
		return
	}
	in, err := s.recordIntent(ctx, guestEvent(auditGuestRemoved, g, guestEndRemoved))
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	if ended, err := s.endGuest(ctx, g, guestEndRemoved); err != nil {
		applied := map[string]int{}
		if ended {
			applied["ended"] = 1
		}
		s.recordStopped(ctx, in, applied)
		writeJSONError(w, http.StatusInternalServerError, "guest_remove_failed",
			"not every sign-in or run of the guest could be ended; retry the delete: "+err.Error())
		return
	}
	s.recordDone(ctx, in)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) writeGuest(w http.ResponseWriter, ctx context.Context, status int, g store.GuestRow) {
	out, err := s.toWireGuest(ctx, g)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "guest_reread_failed", err.Error())
		return
	}
	writeJSON(w, status, out)
}

func writeGuestNotFound(w http.ResponseWriter) {
	writeJSONError(w, http.StatusNotFound, "guest_not_found", "no such guest in this tenant")
}

func writeGuestExists(w http.ResponseWriter) {
	writeJSONError(w, http.StatusConflict, "guest_exists", "this person is already a guest of this tenant; change the membership with PATCH")
}

// writeGuestError answers a store refusal. A home user that is absent,
// disabled and itself a guest read the same, so the admitting tenant learns
// nothing about the home tenant's accounts.
func writeGuestError(w http.ResponseWriter, err error, fallback string) {
	var conflict *store.ErrConflict
	var nf *store.ErrNotFound
	switch {
	case errors.Is(err, store.ErrGuestHome):
		writeJSONError(w, http.StatusNotFound, "home_user_not_found", "no active user with that home_subject can be a guest from home_tenant")
	case errors.As(err, &conflict) && conflict.Kind == "guest":
		writeGuestExists(w)
	case errors.As(err, &conflict) && conflict.Kind == "user":
		writeJSONError(w, http.StatusConflict, "user_exists", "a user of this tenant, or an erased one, already has the guest's subject "+conflict.ID)
	case errors.As(err, &conflict) && conflict.Kind == "removal":
		writeJSONError(w, http.StatusConflict, "removal_in_progress", "the guest's earlier removal is running a stage; retry")
	case errors.As(err, &nf) && nf.Kind == "guest":
		writeGuestNotFound(w)
	case errors.As(err, &nf) && nf.Kind == "group":
		writeJSONError(w, http.StatusBadRequest, "unknown_group", "no group "+nf.ID+" in this tenant")
	default:
		writeJSONError(w, http.StatusInternalServerError, fallback, err.Error())
	}
}

// guestNote checks the free line an operator leaves on a membership. It is
// shown in consoles and the audit stream, so it is one printable line.
func guestNote(w http.ResponseWriter, note string) (string, bool) {
	note = strings.TrimSpace(note)
	if len([]rune(note)) > maxGuestNote || strings.ContainsFunc(note, unicode.IsControl) {
		writeJSONError(w, http.StatusBadRequest, "invalid_note", fmt.Sprintf("note must be one line of at most %d characters", maxGuestNote))
		return "", false
	}
	return note, true
}

// guestExpiry is the expiry a membership admitted at admitted gets when asked
// is wanted (zero: none). auth.guests.max_ttl caps its whole life, so
// changing it again and again never outlives the cap: no expiry becomes the
// cap's end, and one past it is refused.
func (s *Server) guestExpiry(w http.ResponseWriter, asked, admitted, now time.Time) (time.Time, bool) {
	// The store keeps microseconds on Postgres; what is answered is what is
	// enforced.
	asked = asked.UTC().Truncate(time.Microsecond)
	if !asked.IsZero() && !asked.After(now) {
		writeJSONError(w, http.StatusBadRequest, "invalid_expires_at", "expires_at must be in the future")
		return time.Time{}, false
	}
	ttl := s.guestsConfig().MaxTTL
	if ttl <= 0 {
		return asked, true
	}
	end := admitted.Add(ttl).UTC().Truncate(time.Microsecond)
	if asked.IsZero() {
		asked = end
	}
	if asked.After(end) || !end.After(now) {
		writeJSONError(w, http.StatusBadRequest, "expires_at_beyond_max_ttl",
			"this deployment ends a membership at "+end.Format(time.RFC3339)+" at the latest (auth.guests.max_ttl); admit the person again for longer")
		return time.Time{}, false
	}
	return asked, true
}

// guestGroupChange is what must change for the guest's direct groups to be
// exactly want, asked as the group routes ask the same joins and leaves: the
// right to manage groups, no group an identity provider owns, and the locks on
// the lists a leave or a join would lift (RFC HT D3).
func (s *Server) guestGroupChange(w http.ResponseWriter, ctx context.Context, tenant, subject string, want []string) (add, remove []string, ok bool) {
	want, ok = s.existingGroups(w, ctx, tenant, want)
	if !ok {
		return nil, nil, false
	}
	have, err := s.store.GroupsOfSubject(ctx, tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return nil, nil, false
	}
	for _, g := range want {
		if !slices.Contains(have, g) {
			add = append(add, g)
		}
	}
	for _, g := range have {
		if !slices.Contains(want, g) {
			remove = append(remove, g)
		}
	}
	if len(add)+len(remove) == 0 {
		return nil, nil, true
	}
	refusal := s.aclAsk(ctx, *aclManageGroups())
	for _, g := range add {
		if refusal == nil {
			refusal = s.aclGroupExternal(ctx, tenant, g)
		}
		if refusal == nil {
			refusal = s.aclGroupJoinLock(ctx, tenant, g)
		}
	}
	for _, g := range remove {
		if refusal == nil {
			refusal = s.aclGroupExternal(ctx, tenant, g)
		}
		if refusal == nil {
			refusal = s.aclGroupLock(ctx, tenant, g)
		}
	}
	if refusal != nil {
		writeACLReply(w, *refusal)
		return nil, nil, false
	}
	return add, remove, true
}
