package http

import (
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
)

// The /v1/_walk_groups calls (RFC JR): the tenant's walk groups and how many
// walks each runs at once. Confined as /v1/_limits: an admin reaches every
// tenant and names one with ?tenant= (or `tenant`), anybody else gets its own,
// and only an operator may write.

type walkGroupResponse struct {
	Tenant     string `json:"tenant"`
	Name       string `json:"name"`
	MaxRunning int    `json:"max_running"`
	// Running and Queued count the group's walks now.
	Running   int    `json:"running"`
	Queued    int    `json:"queued"`
	UpdatedAt string `json:"updated_at,omitempty"`
	UpdatedBy string `json:"updated_by,omitempty"`
}

func walkGroupToResponse(g store.WalkGroupUse) walkGroupResponse {
	out := walkGroupResponse{Tenant: g.TenantID, Name: g.Name, MaxRunning: g.MaxRunning,
		Running: g.Running, Queued: g.Queued, UpdatedBy: g.UpdatedBy}
	if !g.UpdatedAt.IsZero() {
		out.UpdatedAt = g.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return out
}

func (s *Server) walkGroupsStore(w http.ResponseWriter) bool {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", "store not configured; walk groups require a persistent store")
		return false
	}
	return true
}

// handleWalkGroupsList serves GET /v1/_walk_groups.
func (s *Server) handleWalkGroupsList(w http.ResponseWriter, r *http.Request) {
	if !s.walkGroupsStore(w) {
		return
	}
	tenant, all := s.principalTenantScope(r.Context(), r.URL.Query().Get("tenant"))
	rows, err := s.store.WalkGroupList(r.Context(), tenant, all)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := make([]walkGroupResponse, 0, len(rows))
	for _, g := range rows {
		out = append(out, walkGroupToResponse(g))
	}
	writeWalkGroupJSON(w, map[string]any{"groups": out})
}

// handleWalkGroupPut serves PUT /v1/_walk_groups: create a group or change its
// number. The number takes effect at once: a higher one starts waiting walks,
// a lower one stops none and holds new ones back.
func (s *Server) handleWalkGroupPut(w http.ResponseWriter, r *http.Request) {
	if !s.walkGroupsStore(w) {
		return
	}
	var body struct {
		Tenant     *string `json:"tenant"`
		Name       string  `json:"name"`
		MaxRunning int     `json:"max_running"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return
	}
	tenant, ok := walkGroupWriteTenant(w, r, deref(body.Tenant))
	if !ok {
		return
	}
	row := store.WalkGroupRow{TenantID: tenant, Name: body.Name, MaxRunning: body.MaxRunning,
		UpdatedAt: time.Now().UTC(), UpdatedBy: principalSubject(r.Context())}
	if err := row.Validate(); err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if err := s.store.WalkGroupPut(r.Context(), row); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.walkQueue.kick()
	g, err := s.store.WalkGroupGet(r.Context(), tenant, body.Name)
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeWalkGroupJSON(w, walkGroupToResponse(g))
}

// handleWalkGroupDelete serves DELETE /v1/_walk_groups?name=.
func (s *Server) handleWalkGroupDelete(w http.ResponseWriter, r *http.Request) {
	if !s.walkGroupsStore(w) {
		return
	}
	name := r.URL.Query().Get("name")
	if name == "" {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "name is required")
		return
	}
	tenant, ok := walkGroupWriteTenant(w, r, r.URL.Query().Get("tenant"))
	if !ok {
		return
	}
	err := s.store.WalkGroupDelete(r.Context(), tenant, name)
	switch {
	case errors.Is(err, store.ErrWalkGroupInUse):
		writeJSONError(w, http.StatusConflict, "walk_group_in_use", "walks of this group are running or waiting; cancel them or let them end first")
	case isNotFound(err):
		writeJSONError(w, http.StatusNotFound, "walk_group_not_found", "no walk group of that name")
	case err != nil:
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// walkGroupWriteTenant is the tenant a write is for: the one the caller names
// when it may reach every tenant, else its own. Naming another is refused
// rather than written to the caller's own.
func walkGroupWriteTenant(w http.ResponseWriter, r *http.Request, wire string) (string, bool) {
	own, all := tenantScopeFromCtx(r.Context())
	switch {
	case all && wire != "":
		return wire, true
	case all:
		return tenantFromCtx(r.Context()), true
	case wire != "" && wire != own:
		writeJSONError(w, http.StatusForbidden, "forbidden", "a walk group of another tenant is written by an admin")
		return "", false
	}
	return own, true
}

func writeWalkGroupJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
