package http

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/store"
)

// A tenant's walk groups (RFC JR) and how many walks each runs at once.
// Confined as the token budgets are: an admin reaches every tenant and names
// one, anybody else gets its own, and only an operator may write.

func walkGroupView(g store.WalkGroupUse) connector.WalkGroup {
	out := connector.WalkGroup{Tenant: g.TenantID, Name: g.Name, MaxRunning: g.MaxRunning,
		Running: g.Running, Queued: g.Queued, UpdatedBy: g.UpdatedBy}
	if !g.UpdatedAt.IsZero() {
		out.UpdatedAt = g.UpdatedAt.UTC().Format(time.RFC3339)
	}
	return out
}

// WalkGroup implements connector.Connector: the one implementation of list,
// set and delete, behind HTTP, gRPC and MCP alike.
func (s *Server) WalkGroup(ctx context.Context, req connector.WalkGroupRequest) (connector.WalkGroupResult, error) {
	none := connector.WalkGroupResult{Groups: []connector.WalkGroup{}}
	switch req.Op {
	case "list", "set", "delete":
	default:
		return none, connector.WithMessage(connector.ErrWalkGroupInvalid, fmt.Sprintf("op must be one of: list, set, delete (got %q)", req.Op))
	}
	if s.store == nil {
		return none, connector.WithMessage(connector.ErrWalkGroupStoreUnavailable, "store not configured; walk groups require a persistent store")
	}
	if req.Op == "list" {
		tenant, all := s.principalTenantScope(ctx, req.Tenant)
		rows, err := s.store.WalkGroupList(ctx, tenant, all)
		if err != nil {
			return none, err
		}
		for _, g := range rows {
			none.Groups = append(none.Groups, walkGroupView(g))
		}
		return none, nil
	}

	// Asked here as well as at each transport's gate, so one that read the op
	// wrongly cannot let a member write.
	if p, ok := auth.PrincipalFromContext(ctx); ok && (!auth.HasScope(p.Scopes, auth.ScopeTenant) || p.Restrictions.RunPlaneOnly()) {
		return none, connector.WithMessage(connector.ErrWalkGroupForbidden, "walk groups are written by an admin or a tenant operator")
	}
	if err := s.connectorAsk(ctx, authz.Surface{Action: "manage", Type: "runtime", Name: "limits"}); err != nil {
		return none, err
	}
	tenant, err := walkGroupWriteTenant(ctx, req.Tenant)
	if err != nil {
		return none, err
	}
	if req.Op == "delete" {
		if req.Name == "" {
			return none, connector.WithMessage(connector.ErrWalkGroupInvalid, "name is required")
		}
		err := s.store.WalkGroupDelete(ctx, tenant, req.Name)
		switch {
		case errors.Is(err, store.ErrWalkGroupInUse):
			return none, connector.WithMessage(connector.ErrWalkGroupInUse, "walks of this group are running or waiting; cancel them or let them end first")
		case isNotFound(err):
			return none, connector.WithMessage(connector.ErrWalkGroupNotFound, "no walk group of that name")
		}
		return none, err
	}

	row := store.WalkGroupRow{TenantID: tenant, Name: req.Name, MaxRunning: req.MaxRunning,
		UpdatedAt: time.Now().UTC(), UpdatedBy: principalSubject(ctx)}
	if err := row.Validate(); err != nil {
		return none, connector.WithMessage(connector.ErrWalkGroupInvalid, err.Error())
	}
	if err := s.store.WalkGroupPut(ctx, row); err != nil {
		return none, err
	}
	// A higher number starts waiting walks at once; a lower one stops none and
	// holds new ones back.
	s.walkQueue.kick()
	g, err := s.store.WalkGroupGet(ctx, tenant, req.Name)
	if err != nil {
		return none, err
	}
	return connector.WalkGroupResult{Groups: []connector.WalkGroup{walkGroupView(g)}}, nil
}

// walkGroupWriteTenant is the tenant a write is for: the one the caller names
// when it may reach every tenant, else its own. Naming another is refused
// rather than written to the caller's own.
func walkGroupWriteTenant(ctx context.Context, wire string) (string, error) {
	own, all := tenantScopeFromCtx(ctx)
	switch {
	case all && wire != "":
		return wire, nil
	case all:
		return tenantFromCtx(ctx), nil
	case wire != "" && wire != own:
		return "", connector.WithMessage(connector.ErrWalkGroupForbidden, "a walk group of another tenant is written by an admin")
	}
	return own, nil
}

// handleWalkGroupsList serves GET /v1/_walk_groups.
func (s *Server) handleWalkGroupsList(w http.ResponseWriter, r *http.Request) {
	res, err := s.WalkGroup(r.Context(), connector.WalkGroupRequest{Op: "list", Tenant: r.URL.Query().Get("tenant")})
	if err != nil {
		writeWalkGroupError(w, err)
		return
	}
	writeWalkGroupJSON(w, res)
}

// handleWalkGroupPut serves PUT /v1/_walk_groups: create a group or change its
// number.
func (s *Server) handleWalkGroupPut(w http.ResponseWriter, r *http.Request) {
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
	res, err := s.WalkGroup(r.Context(), connector.WalkGroupRequest{Op: "set", Tenant: deref(body.Tenant), Name: body.Name, MaxRunning: body.MaxRunning})
	if err != nil {
		writeWalkGroupError(w, err)
		return
	}
	writeWalkGroupJSON(w, res.Groups[0])
}

// handleWalkGroupDelete serves DELETE /v1/_walk_groups?name=.
func (s *Server) handleWalkGroupDelete(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if _, err := s.WalkGroup(r.Context(), connector.WalkGroupRequest{Op: "delete", Tenant: q.Get("tenant"), Name: q.Get("name")}); err != nil {
		writeWalkGroupError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeWalkGroupError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, connector.ErrWalkGroupInvalid):
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.Is(err, connector.ErrWalkGroupForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, connector.ErrWalkGroupNotFound):
		writeJSONError(w, http.StatusNotFound, "walk_group_not_found", err.Error())
	case errors.Is(err, connector.ErrWalkGroupInUse):
		writeJSONError(w, http.StatusConflict, "walk_group_in_use", err.Error())
	case errors.Is(err, connector.ErrWalkGroupStoreUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
	}
}

func writeWalkGroupJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}
