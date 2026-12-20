package http

// users_crud.go — RFC BX P2a: create / update / delete for the tenant-owned
// first-class `users` table. The GET list (handleListUsers) + per-subject
// inspect (handleInspectUser) live in users.go / directory.go.
//
// Trust boundary: the tenant a row belongs to is ALWAYS derived server-side
// from the principal (tenantFromCtx), NEVER from the request body or the URL.
// A tenant operator therefore manages ONLY its own tenant's users; a
// cross-tenant update/delete is an opaque 404, never an existence oracle.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/wsspec"
)

// createUserRequest is the wire body of POST /v1/_users. `tenant` is
// deliberately NOT a field — the tenant is server-derived.
type createUserRequest struct {
	Subject     string `json:"subject"`
	DisplayName string `json:"display_name"`
	AccessMode  string `json:"access_mode"`
	Status      string `json:"status"`
}

// updateUserRequest is the wire body of PATCH /v1/_users/{subject}. Pointer
// fields so an omitted key leaves the column unchanged; a present key (even
// the empty string) is applied.
type updateUserRequest struct {
	DisplayName *string `json:"display_name"`
	AccessMode  *string `json:"access_mode"`
	Status      *string `json:"status"`
}

// wireUserRecord is the response shape of a single first-class user row.
type wireUserRecord struct {
	TenantID    string    `json:"tenant_id"`
	Subject     string    `json:"subject"`
	DisplayName string    `json:"display_name"`
	AccessMode  string    `json:"access_mode"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"created_at"`
	CreatedBy   string    `json:"created_by"`
	// ErasedAt marks an erasure's tombstone: it cannot be re-enabled, changed
	// or deleted (409 user_erased). Absent for every other user.
	ErasedAt *time.Time `json:"erased_at,omitempty"`
	// RunsCancelled is how many of the user's live runs a disable ended
	// (owner removed: user disabled). Only on the answer to a PATCH that
	// disables the user.
	RunsCancelled *int `json:"runs_cancelled,omitempty"`
}

// wireErasedAt is UserRow.ErasedAt on the wire: nil (omitted) for a live user.
func wireErasedAt(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// wireUserStatus is the status a caller may set through the users CRUD:
// active or disabled. "pending" is the store's too, but only an auth gate
// provisions a user into it and only the approval route takes one out, so it
// is refused here rather than settable as a status that answers nothing.
func wireUserStatus(status string) bool {
	return status == "active" || status == "disabled"
}

func toWireUserRecord(r store.UserRow) wireUserRecord {
	return wireUserRecord{
		TenantID:    r.TenantID,
		Subject:     r.Subject,
		DisplayName: r.DisplayName,
		AccessMode:  r.AccessMode,
		Status:      r.Status,
		CreatedAt:   r.CreatedAt,
		CreatedBy:   r.CreatedBy,
		ErasedAt:    wireErasedAt(r.ErasedAt),
	}
}

// handleCreateUser serves POST /v1/_users. Registers a first-class user in
// the caller's own tenant. 409 on a duplicate (tenant, subject); 400 on a
// missing subject or a bad access_mode / status.
func (s *Server) handleCreateUser(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; user management requires a persistent store")
		return
	}
	var req createUserRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_body", "invalid request body: "+err.Error())
		return
	}
	subject := strings.TrimSpace(req.Subject)
	if subject == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_subject", "subject is required")
		return
	}
	if wsspec.IsReservedSubject(subject) {
		writeJSONError(w, http.StatusBadRequest, "reserved_subject", "subject "+strconv.Quote(subject)+" is reserved for a workspace's application")
		return
	}
	if auth.IsReservedSubject(subject) {
		writeJSONError(w, http.StatusBadRequest, "reserved_subject", reservedSubjectMessage(subject))
		return
	}
	// With guests on, the prefix says "a person of another tenant", and only
	// the guest routes make one. Off, the subject is free as it always was.
	if store.IsGuestSubject(subject) && s.guestsConfig().Enabled() {
		writeJSONError(w, http.StatusBadRequest, "reserved_subject", "a subject starting with "+
			strconv.Quote(store.GuestSubjectPrefix)+" names a guest; admit one with POST /v1/_users/guests")
		return
	}
	tenant, caller, ok := s.userCrudTenant(w, r)
	if !ok {
		return
	}
	// Apply the RFC BX defaults BEFORE validating so an omitted dial means
	// "full whole-tenant collaboration" (today's behaviour), not a rejection.
	accessMode := strings.TrimSpace(req.AccessMode)
	if accessMode == "" {
		accessMode = "tenant"
		// A website's credential provisions at the floor unless it says
		// otherwise (and may say otherwise only for an empty tenant).
		if caller == gateCallerManager {
			accessMode = "isolated"
		}
	}
	status := strings.TrimSpace(req.Status)
	if status == "" {
		status = "active"
	}
	if !store.ValidUserAccessMode(accessMode) {
		writeJSONError(w, http.StatusBadRequest, "invalid_access_mode",
			"access_mode must be one of tenant|isolated")
		return
	}
	if !wireUserStatus(status) {
		writeJSONError(w, http.StatusBadRequest, "invalid_status",
			"status must be one of active|disabled")
		return
	}
	if caller == gateCallerManager && accessMode == "tenant" && !s.managerMayCreateOwner(w, r, tenant) {
		return
	}
	row := store.UserRow{
		TenantID:    tenant, // the principal's, or the one an admin / auth:manage named
		Subject:     subject,
		DisplayName: strings.TrimSpace(req.DisplayName),
		AccessMode:  accessMode,
		Status:      status,
		CreatedAt:   time.Now().UTC(),
		CreatedBy:   principalSubject(r.Context()),
	}
	// A website's bootstrap create makes the tenant's owner: the user and its
	// tenant-operator binding go in one transaction, which re-checks that the
	// tenant never had a user (owner decision, Q6).
	owner := caller == gateCallerManager && accessMode == "tenant"
	ev, err := s.recordIntent(r.Context(), audit.Event{Action: "user_created", TargetTenant: tenant, TargetSubject: subject,
		AuthTargetAccessMode: accessMode, UserStatus: status})
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	created := false
	defer func() {
		if created {
			s.recordDone(r.Context(), ev)
		} else {
			s.recordFailed(r.Context(), ev)
		}
	}()
	var ownerRow *store.AclBindingRow
	if owner {
		b := ownerBinding(row.TenantID, row.Subject, "bootstrap:"+principalSubject(r.Context()))
		ownerRow = &b
	}
	switch budget := s.floorNewUserBudget(); {
	case budget != nil:
		// The deployment's new_user budget goes in with the user, in the
		// create's transaction: a create the store refuses (a taken
		// subject, a lost race, a tenant that is not empty) writes none, a
		// limit an operator set for the subject first is kept, and the user
		// never exists without one.
		err = s.store.UserCreateBudgeted(r.Context(), row, ownerRow, store.TokenLimitRow{
			SoftLimit: budget.SoftLimit, HardLimit: budget.HardLimit, UpdatedAt: row.CreatedAt, UpdatedBy: principalSubject(r.Context())})
	case ownerRow != nil:
		err = s.store.UserCreateOwner(r.Context(), row, *ownerRow)
	default:
		err = s.store.UserCreate(r.Context(), row)
	}
	if err != nil {
		var conflict *store.ErrConflict
		if errors.As(err, &conflict) && conflict.Kind == "tenant_not_empty" {
			writeJSONError(w, http.StatusForbidden, "tenant_not_empty",
				"an "+auth.ScopeAuthManage+" token may create an access_mode tenant user only in a tenant that never had a user")
			return
		}
		if errors.As(err, &conflict) {
			writeJSONError(w, http.StatusConflict, "user_exists",
				"a user with that subject already exists in this tenant")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "user_create_failed", err.Error())
		return
	}
	created = true
	if s.floorNewUserBudget() != nil {
		s.loadUserLimit(r.Context(), tenant, subject)
	}
	if owner {
		s.aclChanged(r.Context(), row.TenantID, "auth_owner_bound", row.Subject)
	}
	// A USER COMING INTO EXISTENCE IS THE ESTABLISHMENT MOMENT, and this is where it
	// happens — not at token mint. Provisioning was originally hooked only to the
	// OperatorTokenDef substrate tool, so a user created through this surface (which is
	// what the Web UI drives) got no profile at all: the template that the Identity
	// section lives in never appeared, so nobody could declare their own names, so
	// placement could not tell a fact about them from a fact about a colleague.
	//
	// Best-effort and after the row lands: creating the user is the operation that must
	// succeed, and a template document is a convenience.
	s.ProvisionIdentityDocs(r.Context(), row.TenantID, row.Subject)
	writeJSON(w, http.StatusCreated, toWireUserRecord(row))
}

// userCrudTenant is the tenant a user create / update / delete acts on. Before
// RFC FA it was always the principal's own; an admin and an auth:manage
// credential may now name another with ?tenant= (auth:manage must). A tenant
// operator's ?tenant= is still ignored, as it always was.
func (s *Server) userCrudTenant(w http.ResponseWriter, r *http.Request) (string, gateCaller, bool) {
	ctx := r.Context()
	switch caller := callerOf(ctx); caller {
	case gateCallerManager, gateCallerAdmin:
		return s.manageTenant(w, ctx, r.URL.Query().Get("tenant"))
	default:
		return tenantFromCtx(ctx), caller, true
	}
}

// managerMayCreateOwner admits an auth:manage credential's access_mode
// tenant user only as the first user of a tenant that never had one, with no
// live owner invite (the same bootstrap rule as an invite: D16). Operator
// tokens alone do not bootstrap a tenant — legacy cloud tenants have them and
// no users row, and their owner is created this way, once.
func (s *Server) managerMayCreateOwner(w http.ResponseWriter, r *http.Request, tenant string) bool {
	has, err := s.tenantBootstrapped(r.Context(), tenant)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return false
	}
	if has {
		writeJSONError(w, http.StatusForbidden, "tenant_not_empty",
			"an "+auth.ScopeAuthManage+" token may create an access_mode tenant user only in a tenant that never had a user")
		return false
	}
	live, err := s.store.AuthInviteLiveBootstrap(r.Context(), tenant, time.Now())
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return false
	}
	if live {
		writeJSONError(w, http.StatusConflict, "bootstrap_invite_live",
			"this tenant has a live owner invite; revoke it or let it be redeemed")
		return false
	}
	return true
}

// handleUpdateUser serves PATCH /v1/_users/{subject}. Patches mutable fields
// on a user in the caller's own tenant. A cross-tenant target is an opaque
// 404 (no existence oracle); a bad access_mode / status is a 400.
func (s *Server) handleUpdateUser(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; user management requires a persistent store")
		return
	}
	subject := strings.TrimSpace(r.PathValue("subject"))
	if subject == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_subject", "subject is required")
		return
	}
	var req updateUserRequest
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	if r.ContentLength != 0 {
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_body", "invalid request body: "+err.Error())
			return
		}
	}
	if req.AccessMode != nil && !store.ValidUserAccessMode(*req.AccessMode) {
		writeJSONError(w, http.StatusBadRequest, "invalid_access_mode",
			"access_mode must be one of tenant|isolated")
		return
	}
	if req.Status != nil && !wireUserStatus(*req.Status) {
		writeJSONError(w, http.StatusBadRequest, "invalid_status",
			"status must be one of active|disabled")
		return
	}
	tenant, caller, ok := s.userCrudTenant(w, r)
	if !ok {
		return
	}
	// RFC FA D16: auth:manage acts only on users at the floor — it may not
	// re-mode, disable or re-enable a user above it (display_name stays its
	// to fix) — and never promotes. Raising a user's access_mode is the
	// tenant's own operator's call.
	if caller == gateCallerManager && (req.AccessMode != nil || req.Status != nil) {
		if _, ok := s.holdManagerToFloorTarget(w, r.Context(), caller, nil, tenant, subject, "update", false); !ok {
			return
		}
	}
	if caller == gateCallerManager && req.AccessMode != nil {
		cur, err := s.store.UserGet(r.Context(), tenant, subject)
		if err != nil {
			if isNotFound(err) {
				writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
			} else {
				writeJSONError(w, http.StatusInternalServerError, "user_update_failed", err.Error())
			}
			return
		}
		if accessRank(*req.AccessMode) > accessRank(cur.AccessMode) {
			writeJSONError(w, http.StatusForbidden, "promotion_refused",
				"an "+auth.ScopeAuthManage+" token cannot raise a user's access_mode")
			return
		}
	}
	// After the floor checks, so an auth:manage caller is told about an
	// erased user only where it may act on that user at all.
	if s.refuseErasedUser(w, r.Context(), tenant, subject) {
		return
	}
	// An ended guest comes back through a new admission, which checks the home
	// user again; the status alone would make a user nobody vouches for.
	if req.Status != nil && *req.Status == "active" {
		g, guest, err := s.guestMembership(r.Context(), tenant, subject)
		if err != nil {
			writeJSONError(w, http.StatusInternalServerError, "user_update_failed", err.Error())
			return
		}
		if guest && !s.guestStands(g, time.Now()) {
			writeJSONError(w, http.StatusConflict, "guest_membership_ended",
				"this user is a guest whose membership has ended; admit the person again with POST /v1/_users/guests")
			return
		}
	}
	if req.Status != nil && *req.Status == "active" {
		cur, err := s.store.UserGet(r.Context(), tenant, subject)
		if err == nil && cur.Status == store.UserStatusPending {
			writeJSONError(w, http.StatusConflict, "use_approve",
				"this user is awaiting approval; approve it with POST /v1/_users/{subject}/approve")
			return
		}
	}
	// Recorded before anything below changes; a change the audit trail
	// cannot show is refused. Any error reply after this point is recorded
	// as failed (some of the change may have applied: a disable ends access
	// even when the status write fails).
	// A disable that changes nothing else that could widen access only takes
	// access away, so it goes ahead in an audit outage; anything else may
	// grant and is refused unrecorded (audit.ChangeKindOf).
	want := audit.Event{Action: "user_updated", TargetTenant: tenant, TargetSubject: subject}
	if s.patchOnlyDisables(r.Context(), tenant, subject, req) {
		want.Action = "user_disabled"
	}
	if req.AccessMode != nil {
		want.AuthTargetAccessMode = *req.AccessMode
	}
	if req.Status != nil {
		want.UserStatus = *req.Status
	}
	ev, err := s.recordIntent(r.Context(), want)
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	updateDone := false
	defer func() {
		if !updateDone {
			s.recordFailed(r.Context(), ev)
		}
	}()
	var runsCancelled *int // set by a disable
	// RFC FA §3.7c: re-enabling a user the removal policy disabled re-enters
	// it at the new-user defaults, never at its old groups; the rest of the
	// patch then applies as asked.
	if req.Status != nil && *req.Status == "active" {
		by := ""
		if p, ok := auth.PrincipalFromContext(r.Context()); ok {
			by = p.Subject
		}
		if err := s.endAppSignInsBeforeReEnable(r.Context(), tenant, subject); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "app_sign_in_revoke_failed", err.Error())
			return
		}
		var locked *aclLockedError
		switch err := s.reactivateRemoved(r.Context(), tenant, subject, by); {
		case err == nil:
			req.Status = nil
		case errors.As(err, &locked):
			writeACLReply(w, locked.reply)
			return
		case errors.Is(err, errRemovalBusy):
			writeJSONError(w, http.StatusConflict, "removal_in_progress", err.Error())
			return
		case errors.Is(err, errNoRemoval):
		case isNotFound(err):
			writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
			return
		default:
			writeJSONError(w, http.StatusInternalServerError, "user_reactivate_failed", err.Error())
			return
		}
	}
	// Disabling a user must revoke its live bearer(s) — the auth path is
	// token-only and never checks users.status, so a status flip alone would
	// leave existing tokens working. Its app sign-ins (refresh families) end
	// too. (Re-enabling restores neither: the operator re-mints, and the
	// person signs in to each app again.)
	if req.Status != nil && *req.Status == "disabled" {
		ctx := r.Context()
		// The status write and the end of any SCIM removal's ownership are
		// one store transaction: the operator owns the disable, and there is
		// no state in which the user is disabled here while its identity
		// provider could still re-enable it.
		_, disableErr := s.store.OperatorDisableUser(ctx, tenant, subject)
		// A pending user's rejection runs as a removal, which ends the user's
		// runs itself: rejected says so, pendingRuns is how many it ended.
		rejected, pendingRuns := false, 0
		var pendingRunsErr error
		if isNotFound(disableErr) {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
			return
		}
		if errors.Is(disableErr, store.ErrUserPending) {
			// Disabling a pending user is its rejection. A plain disable
			// would drop the approval it owes (a later re-enable would make
			// it active unapproved), so it runs as a removal, which records
			// the pending status and takes over a pending SCIM removal: a
			// re-enable brings the user back pending.
			by := ""
			if p, ok := auth.PrincipalFromContext(ctx); ok {
				by = p.Subject
			}
			// The removal it starts will unbind the user: the caller's
			// lock is asked now, while the caller is here to answer to it.
			if refusal := s.aclSubjectLockForCaller(ctx, tenant, subject); refusal != nil {
				writeACLReply(w, *refusal)
				return
			}
			rejected = true
			pendingRuns, disableErr = s.startRemovalWith(ctx, s.removalPolicy(), tenant, subject, "", store.RemovalReasonOperator, by)
			if errors.Is(disableErr, errRunsNotEnded) {
				// The removal and its revocation happened; only some runs
				// did not end. Reported below as a run-cancel failure.
				pendingRunsErr, disableErr = disableErr, nil
			}
		}
		// Revocation always runs, the disable's failure included: the
		// operator asked for the user's access to end, and an error is
		// reported only once it has.
		_, endErr := s.endSubjectCredentials(ctx, tenant, subject, teardownDisable)
		if disableErr == nil && endErr != nil {
			// The user is disabled; ending its credentials did not finish.
			// Recorded "partial", not "failed": the disable happened.
			s.recordStopped(ctx, ev, map[string]int{"disabled": 1})
			updateDone = true
		}
		switch {
		case disableErr != nil:
			writeJSONError(w, http.StatusInternalServerError, "user_update_failed", disableErr.Error())
			return
		case errors.Is(endErr, errRetireTokens):
			writeJSONError(w, http.StatusInternalServerError, "token_retire_failed", endErr.Error())
			return
		case errors.Is(endErr, errEndSessions):
			writeJSONError(w, http.StatusInternalServerError, "session_revoke_failed", endErr.Error())
			return
		case endErr != nil:
			writeJSONError(w, http.StatusInternalServerError, "app_sign_in_revoke_failed", endErr.Error())
			return
		}
		// Its live runs end too, now the disable is written: a run must not
		// go on acting as a user who can no longer sign in. A rejection's
		// removal ended them already: a second pass would find its runs still
		// unwinding, and report nothing new.
		n, cancelErr := pendingRuns, pendingRunsErr
		if !rejected {
			n, cancelErr = s.cancelRemovedOwnerRuns(ctx, tenant, subject, reasonOwnerDisabled)
		}
		if cancelErr != nil {
			s.recordStopped(ctx, ev, map[string]int{"disabled": 1})
			updateDone = true
			writeJSONError(w, http.StatusInternalServerError, "run_cancel_failed", cancelErr.Error())
			return
		}
		runsCancelled = &n
		req.Status = nil
	}
	patch := store.UserPatch{
		DisplayName: req.DisplayName,
		AccessMode:  req.AccessMode,
		Status:      req.Status,
	}
	if err := s.store.UserUpdate(r.Context(), tenant, subject, patch); err != nil {
		if errors.Is(err, store.ErrUserErased) {
			writeUserErased(w)
			return
		}
		var notFound *store.ErrNotFound
		if errors.As(err, &notFound) {
			writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "user_update_failed", err.Error())
		return
	}
	updateDone = true
	s.recordDone(r.Context(), ev)
	// Re-read so the response reflects the post-patch state.
	updated, err := s.store.UserGet(r.Context(), tenant, subject)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "user_reread_failed", err.Error())
		return
	}
	out := toWireUserRecord(updated)
	out.RunsCancelled = runsCancelled
	writeJSON(w, http.StatusOK, out)
}

// patchOnlyDisables reports whether a user patch only takes access away: it
// disables the user, changes no display name, and sets an access mode no
// wider than the user's current one. A patch with any other field, or a
// current row that cannot be read, is not (and is then recorded, or
// refused, as a grant). TestUserPatch_EveryFieldIsClassified pins the
// field set this decides over.
func (s *Server) patchOnlyDisables(ctx context.Context, tenant, subject string, req updateUserRequest) bool {
	if req.Status == nil || *req.Status != "disabled" || req.DisplayName != nil {
		return false
	}
	if req.AccessMode == nil {
		return true
	}
	cur, err := s.store.UserGet(ctx, tenant, subject)
	return err == nil && accessRank(*req.AccessMode) <= accessRank(cur.AccessMode)
}

// handleDeleteUser serves DELETE /v1/_users/{subject}. Hard-deletes a user in
// the caller's own tenant; 404 if no such row. Owned data (runs / sessions /
// memory) is left intact — deleting the identity record is not erasure.
func (s *Server) handleDeleteUser(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; user management requires a persistent store")
		return
	}
	subject := strings.TrimSpace(r.PathValue("subject"))
	if subject == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_subject", "subject is required")
		return
	}
	if wsspec.IsReservedSubject(subject) {
		writeJSONError(w, http.StatusBadRequest, "reserved_subject", "subject "+strconv.Quote(subject)+" is reserved for a workspace's application")
		return
	}
	tenant, caller, ok := s.userCrudTenant(w, r)
	if !ok {
		return
	}
	if _, ok := s.holdManagerToFloorTarget(w, r.Context(), caller, nil, tenant, subject, "delete", false); !ok {
		return
	}
	if s.refuseErasedUser(w, r.Context(), tenant, subject) {
		return
	}
	// The delete retires the user's bindings and drops its memberships: a
	// list the caller is locked out of retiring keeps it (before anything
	// below changes).
	if refusal := s.aclSubjectLockForCaller(r.Context(), tenant, subject); refusal != nil {
		writeACLReply(w, *refusal)
		return
	}
	ev, err := s.recordIntent(r.Context(), audit.Event{Action: "user_deleted", TargetTenant: tenant, TargetSubject: subject})
	if err != nil {
		writeAuditUnavailable(w)
		return
	}
	deleted := false
	defer func() {
		if !deleted {
			s.recordFailed(r.Context(), ev)
		}
	}()
	// Fail-safe ordering: end the user's app sign-ins, delegated tokens and
	// sessions BEFORE removing the identity row, so a deleted user's bearer
	// can never outlive the record (the auth path is token-only). A no-op
	// when the user has none / doesn't exist; an error aborts the delete so
	// the operator retries rather than stranding live credentials under a
	// gone identity.
	if _, err := s.endSubjectCredentials(r.Context(), tenant, subject, teardownDelete); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "token_retire_failed", err.Error())
		return
	}
	// The user's logins and password go first too: a login must never map to a
	// user that no longer exists, and a later user of the same name (an
	// operator-chosen subject) must not inherit the old password.
	if err := s.store.AuthSubjectDelete(r.Context(), tenant, subject); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "user_delete_failed", err.Error())
		return
	}
	// Its pages close before the row goes (RFC IH §6.13.5, owner_gone): a
	// page must not stay reachable on an account that is no more. A close
	// that fails stops the delete, for the operator to retry. Only for a row
	// that is there: a delete that will answer 404 closes nothing, since a
	// deployment that keeps no user rows has page owners all the same.
	var nf *store.ErrNotFound
	if _, err := s.store.UserGet(r.Context(), tenant, subject); errors.As(err, &nf) {
		if err := s.endDeletedOwnerRuns(r.Context(), tenant, subject); err != nil {
			writeJSONError(w, http.StatusInternalServerError, "run_cancel_failed", err.Error())
			return
		}
		writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
		return
	} else if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "user_delete_failed", err.Error())
		return
	}
	if err := s.closeUserSurfaces(r.Context(), tenant, subject); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "user_delete_failed", "the user's pages could not be closed: "+err.Error())
		return
	}
	removed, err := s.store.UserDelete(r.Context(), tenant, subject)
	if errors.Is(err, store.ErrUserErased) {
		writeUserErased(w)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "user_delete_failed", err.Error())
		return
	}
	if !removed {
		writeJSONError(w, http.StatusNotFound, "user_not_found", "no such user in this tenant")
		return
	}
	// And again once the row and its deletion mark are written: a page a
	// still-live run of the user opened in between closes too (the mark
	// refuses any later one). A failure here is logged: the row is gone,
	// and the sweep closes what is left owner_gone.
	// The row is gone whatever the client does now: the close runs past a
	// request that hangs up, within a bound of its own.
	closeCtx, cancelClose := context.WithTimeout(context.WithoutCancel(r.Context()), userPagesCloseTimeout)
	if err := s.closeUserSurfaces(closeCtx, tenant, subject); err != nil {
		slog.WarnContext(r.Context(), "users: cannot close a deleted user's pages; the sweep closes them", "tenant", tenant, "err", err)
	}
	cancelClose()
	// Its live runs end once the row and its deletion mark are written: a
	// run admitted before the delete either is listed here or finds the
	// mark at its own owner check. Past the request's end too, as the
	// close above. A failure is logged: the row is gone, and a run left
	// standing is ended at its next resume's owner check.
	runsCtx, cancelRuns := context.WithTimeout(context.WithoutCancel(r.Context()), userPagesCloseTimeout)
	_, runsErr := s.cancelRemovedOwnerRuns(runsCtx, tenant, subject, reasonOwnerDeleted)
	cancelRuns()
	// The store retired the user's bindings and dropped its memberships with
	// the row: refresh the cached sets everywhere, and audit it.
	deleted = true
	s.recordDone(r.Context(), ev)
	s.aclChanged(r.Context(), tenant, "user_unbound", subject)
	if runsErr != nil {
		// The user is deleted; its runs could not be listed, or some did not
		// end. A retried DELETE finds no row and ends them then
		// (endDeletedOwnerRuns), and answers 404.
		writeJSONError(w, http.StatusInternalServerError, "run_cancel_failed",
			"the user is deleted, but not every one of its live runs could be ended; retry the delete (it answers 404 once they are): "+runsErr.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// endDeletedOwnerRuns ends the live runs of a subject that has no user row
// but a deletion mark: a retried delete whose first try could not end them.
// A subject that was never deleted is left alone.
func (s *Server) endDeletedOwnerRuns(ctx context.Context, tenant, subject string) error {
	reason, err := s.ownerRemovedReason(ctx, tenant, subject, time.Now())
	if err != nil || reason != reasonOwnerDeleted {
		return err
	}
	_, err = s.cancelRemovedOwnerRuns(ctx, tenant, subject, reasonOwnerDeleted)
	return err
}

// refuseErasedUser answers 409 user_erased, and reports true, when (tenant,
// subject) is an erasure's tombstone. The row is kept so the subject id is
// never registered again (RFC FY D6): re-enabling, renaming or deleting it
// would undo that. A store fault is left to the handler's own read.
func (s *Server) refuseErasedUser(w http.ResponseWriter, ctx context.Context, tenant, subject string) bool {
	u, err := s.store.UserGet(ctx, tenant, subject)
	if err != nil || u.ErasedAt.IsZero() {
		return false
	}
	writeUserErased(w)
	return true
}

func writeUserErased(w http.ResponseWriter) {
	writeJSONError(w, http.StatusConflict, "user_erased",
		"this user was erased: the account is kept as a record with no personal data, and cannot be re-enabled, changed or deleted")
}

// reservedSubjectMessage is the refusal for a user id starting with "_",
// the prefix reserved for the runtime's own names (auth.IsReservedSubject).
func reservedSubjectMessage(subject string) string {
	return "subject " + strconv.Quote(subject) + " is reserved: a subject starting with " +
		strconv.Quote(auth.ReservedSubjectPrefix) + " names the runtime itself (_system, _admin, _operator)"
}
