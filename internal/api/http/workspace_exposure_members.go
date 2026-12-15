package http

// workspace_exposure_members.go — a FluidUI surface's members over HTTP (RFC
// IH §6.2, §8): GET, PUT and DELETE /v1/workspaces/exposure-members/{id},
// beside the lease and frame routes for the reason they are (not under
// exposures/{id}/, where they would shadow the page's own paths).
//
//   - The owner person (the surface's user, by their own bearer) lists,
//     adds, replaces and removes entries.
//   - A tenant operator of the surface's tenant lists and removes them, and
//     adds none (D3).
//   - A member removes only their own direct entry: leaving.
//   - Everyone else gets the 404 an unknown id gets. The tenant is always
//     the caller's principal's, never the request's.

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/workspace/lifecycle"
)

// surfaceSharing is what the member routes and the surface's own handler
// need of the workspace bookkeeping (lifecycle.Manager).
type surfaceSharing interface {
	SharingLimits() lifecycle.SharingLimits
	SurfaceShared(ctx context.Context, e store.WorkspaceExposure) (bool, error)
	ShareSurface(ctx context.Context, tenantID, id string, by lifecycle.MemberGrantor, entries []lifecycle.MemberEntry, replace, withFeeds bool) ([]lifecycle.MemberOutcome, error)
	UnshareSurface(ctx context.Context, tenantID, id string, by lifecycle.MemberGrantor, keys []store.WorkspaceExposureMemberKey) ([]store.WorkspaceExposureMember, error)
	LeaveSurface(ctx context.Context, tenantID, subject, id string) error
	SurfaceMembers(ctx context.Context, tenantID, id string) ([]store.WorkspaceExposureMember, error)
	OwnedSurface(ctx context.Context, tenantID, userID, id string) (store.WorkspaceExposure, error)
	TenantSurface(ctx context.Context, tenantID, id string) (store.WorkspaceExposure, error)
	SharedExposures(ctx context.Context, tenantID, subject string) ([]lifecycle.SharedSurface, error)
}

// exposureMembersBody bounds a member request's body: max_members entries
// of short ids fit easily.
const exposureMembersBody = 256 << 10

// memberEntryJSON is one entry as the routes and the Surface tool read and
// answer it.
type memberEntryJSON struct {
	Kind      string     `json:"kind"`
	ID        string     `json:"id"`
	Role      string     `json:"role,omitempty"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// memberOutcomeJSON is one entry of a share's answer: written, or refused
// with why.
type memberOutcomeJSON struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Role    string `json:"role"`
	Status  string `json:"status"`
	Refused string `json:"error,omitempty"`
}

func memberRows(ms []store.WorkspaceExposureMember) []memberEntryJSON {
	out := make([]memberEntryJSON, 0, len(ms))
	for _, m := range ms {
		out = append(out, memberEntryJSON{Kind: m.Kind, ID: m.MemberID, Role: m.Role, ExpiresAt: m.ExpiresAt})
	}
	return out
}

// isTenantOperator reports whether p operates its own tenant: the tenant
// operator or the admin scope. Its tenant is p's own, so another tenant's
// admin reaches nothing here.
func isTenantOperator(p auth.Principal) bool {
	return auth.HasScope(p.Scopes, auth.ScopeTenant) || auth.HasScope(p.Scopes, auth.ScopeAdmin)
}

// memberCaller is the caller a member route answers: by the bearer in the
// header, naming a tenant and a user.
func (s *Server) memberCaller(w http.ResponseWriter, r *http.Request) (auth.Principal, bool) {
	w.Header().Set("Cache-Control", "no-store")
	if s.exposures == nil {
		exposureStateNotFound(w)
		return auth.Principal{}, false
	}
	return exposureLeaseHolder(w, r)
}

// writeMemberError answers a lifecycle refusal of a member route.
func writeMemberError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, lifecycle.ErrExposureNotFound):
		exposureStateNotFound(w)
	case errors.Is(err, lifecycle.ErrSharingOff):
		writeJSONError(w, http.StatusForbidden, "sharing_off", err.Error())
	case errors.Is(err, lifecycle.ErrFeedsShared):
		writeJSONError(w, http.StatusConflict, "feeds_shared", err.Error()+": pass with_feeds to share it anyway, where the operator allows it (workspace.surface.sharing.allow_with_feeds)")
	case errors.Is(err, lifecycle.ErrMemberLimit):
		writeJSONError(w, http.StatusConflict, "member_limit", err.Error())
	case errors.Is(err, lifecycle.ErrShareArgument):
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", err.Error())
	default:
		slog.WarnContext(r.Context(), "workspace exposure: cannot change the surface's members", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "the surface's members cannot be changed now")
	}
}

// handleExposureMembers serves GET /v1/workspaces/exposure-members/{id}: the
// surface's entries, to its owner or a tenant operator.
func (s *Server) handleExposureMembers(w http.ResponseWriter, r *http.Request) {
	p, ok := s.memberCaller(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if _, err := s.memberManagedSurface(r.Context(), p, id); err != nil {
		writeMemberError(w, r, err)
		return
	}
	ms, err := s.exposures.x.SurfaceMembers(r.Context(), p.TenantID, id)
	if err != nil {
		writeMemberError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exposure_id": id, "members": memberRows(ms)})
}

// memberManagedSurface is surface id when p may list and remove its
// entries: its owner, or an operator of its tenant.
func (s *Server) memberManagedSurface(ctx context.Context, p auth.Principal, id string) (store.WorkspaceExposure, error) {
	e, err := s.exposures.x.OwnedSurface(ctx, p.TenantID, p.Subject, id)
	if errors.Is(err, lifecycle.ErrExposureNotFound) && isTenantOperator(p) {
		return s.exposures.x.TenantSurface(ctx, p.TenantID, id)
	}
	return e, err
}

// handleExposureMembersPut serves PUT /v1/workspaces/exposure-members/{id}:
// {members, mode: add|replace, with_feeds?}, by the surface's owner alone.
func (s *Server) handleExposureMembersPut(w http.ResponseWriter, r *http.Request) {
	p, ok := s.memberCaller(w, r)
	if !ok {
		return
	}
	var body struct {
		Members   []memberEntryJSON `json:"members"`
		Mode      string            `json:"mode"`
		WithFeeds bool              `json:"with_feeds"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, exposureMembersBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || (body.Mode != "" && body.Mode != "add" && body.Mode != "replace") {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", `the body must be {"members": [{"kind": "user"|"group", "id", "role": "viewer"|"participant", "expires_at"?}], "mode"?: "add"|"replace", "with_feeds"?: bool}`)
		return
	}
	id := r.PathValue("id")
	// Only the owner adds (D3): an operator or a member gets the unknown
	// id's answer, so the route says nothing a GET would not.
	if _, err := s.exposures.x.OwnedSurface(r.Context(), p.TenantID, p.Subject, id); err != nil {
		writeMemberError(w, r, err)
		return
	}
	entries := make([]lifecycle.MemberEntry, 0, len(body.Members))
	for _, m := range body.Members {
		entries = append(entries, lifecycle.MemberEntry{Kind: m.Kind, ID: m.ID, Role: m.Role, ExpiresAt: m.ExpiresAt})
	}
	out, err := s.exposures.x.ShareSurface(r.Context(), p.TenantID, id, lifecycle.MemberGrantor{Kind: "person", ID: p.Subject, Subject: p.Subject},
		entries, body.Mode == "replace", body.WithFeeds)
	if err != nil {
		writeMemberError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exposure_id": id, "members": memberOutcomes(out)})
}

// memberOutcomes is a share's answer, entry by entry.
func memberOutcomes(out []lifecycle.MemberOutcome) []memberOutcomeJSON {
	res := make([]memberOutcomeJSON, 0, len(out))
	for _, o := range out {
		j := memberOutcomeJSON{Kind: o.Kind, ID: o.ID, Role: o.Role, Status: "added"}
		if o.Refused != "" {
			j.Status, j.Refused = "refused", o.Refused
		}
		res = append(res, j)
	}
	return res
}

// handleSharedExposureList serves GET /v1/workspaces/exposures?shared=true:
// the live surfaces shared with the caller, each with their role, the
// owner and the opening agent (RFC IH §6.3). It carries a weak ETag over
// which surfaces they are and the caller's role on each, so a client can
// ask cheaply with If-None-Match whether a surface was shared with them or
// taken away (304 when not); a page's idle deadline moving changes no tag.
func (s *Server) handleSharedExposureList(w http.ResponseWriter, r *http.Request, p auth.Principal) {
	list, err := s.exposures.x.SharedExposures(r.Context(), p.TenantID, p.Subject)
	if err != nil {
		slog.WarnContext(r.Context(), "workspace exposure: cannot list the pages shared with the caller", "err", err)
		writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "the pages cannot be listed now")
		return
	}
	out := make([]exposureState, 0, len(list))
	sum := sha256.New()
	for _, sh := range list {
		st := s.exposures.stateOf(sh.Exposure)
		st.Role, st.Owner, st.Agent = sh.Exposure.MemberRole, sh.Exposure.UserID, sh.Agent
		out = append(out, st)
		fmt.Fprintf(sum, "%s\x00%s\x00%s\x00%s\x00%s\n", st.ExposureID, st.Role, st.Owner, st.Agent, st.Title)
	}
	tag := `W/"` + hex.EncodeToString(sum.Sum(nil)[:16]) + `"`
	w.Header().Set("ETag", tag)
	if inm := r.Header.Get("If-None-Match"); inm != "" && (inm == tag || strings.TrimPrefix(inm, "W/") == strings.TrimPrefix(tag, "W/")) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exposures": out})
}

// handleExposureMembersDelete serves DELETE
// /v1/workspaces/exposure-members/{id}: {members} or {all: true} by the
// owner or a tenant operator; by a member, leaving (an empty body, or one
// naming only their own user entry).
func (s *Server) handleExposureMembersDelete(w http.ResponseWriter, r *http.Request) {
	p, ok := s.memberCaller(w, r)
	if !ok {
		return
	}
	var body struct {
		Members []memberEntryJSON `json:"members"`
		All     bool              `json:"all"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, exposureMembersBody))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid_argument", `the body must be {"members": [{"kind", "id"}]} or {"all": true}, or empty to leave`)
		return
	}
	id := r.PathValue("id")
	ctx := r.Context()
	if _, err := s.memberManagedSurface(ctx, p, id); err == nil {
		// The route admits a read token so a member can leave; an owner's
		// or operator's removal changes who may act on a run's page, so it
		// takes the scope a run is steered with, as adding does.
		if !auth.HasScope(p.Scopes, auth.ScopeRunsCreate) {
			writeJSONError(w, http.StatusForbidden, "insufficient_scope", "removing a surface's members needs the runs:create scope")
			return
		}
		// And the access-control question the PUT route asks, steer run:*,
		// in the caller's own tenant: a deny refuses the removal too.
		if res := authz.EvaluateSurface(ctx, p.Effective, authz.Surface{Action: "steer", Type: "run", Name: authz.AnyInstance}, true); !res.Allowed || res.Unavailable {
			writeJSONError(w, http.StatusForbidden, "acl_denied", "an access rule does not let you steer runs, which removing a surface's members needs")
			return
		}
		var keys []store.WorkspaceExposureMemberKey
		if !body.All {
			if len(body.Members) == 0 {
				writeJSONError(w, http.StatusBadRequest, "invalid_argument", `name the entries to remove, or pass {"all": true}`)
				return
			}
			keys = make([]store.WorkspaceExposureMemberKey, 0, len(body.Members))
			for _, m := range body.Members {
				keys = append(keys, store.WorkspaceExposureMemberKey{Kind: m.Kind, MemberID: m.ID})
			}
		}
		by := lifecycle.MemberGrantor{Kind: "person", ID: p.Subject, Subject: p.Subject}
		if e, _ := s.exposures.x.OwnedSurface(ctx, p.TenantID, p.Subject, id); e.ID == "" {
			by.Kind = "operator"
		}
		gone, err := s.exposures.x.UnshareSurface(ctx, p.TenantID, id, by, keys)
		if err != nil {
			writeMemberError(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"exposure_id": id, "removed": memberRows(gone)})
		return
	} else if !errors.Is(err, lifecycle.ErrExposureNotFound) {
		writeMemberError(w, r, err)
		return
	}
	// Not the owner nor an operator: leaving is the one change a member
	// makes, and only of its own direct entry.
	if body.All || len(body.Members) > 1 || (len(body.Members) == 1 && (body.Members[0].Kind != store.WorkspaceMemberUser || body.Members[0].ID != p.Subject)) {
		exposureStateNotFound(w)
		return
	}
	if err := s.exposures.x.LeaveSurface(ctx, p.TenantID, p.Subject, id); err != nil {
		writeMemberError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"exposure_id": id, "left": true})
}
