package http

// ontology_lens_map.go — POST /v1/_ontology/lenses/refit, and the connector method
// every transport's lens map refit goes through (RFC HU P6).
//
// The map lives in the Document (builtin.RefitLensMap, the projection sweeper's pass
// for one lens with the fit forced). What lives here is who may ask for it and in
// which tenant — once, so the gRPC and MCP twins cannot differ from HTTP in either.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/connector"
)

// handleOntologyLensRefit serves POST /v1/_ontology/lenses/refit. The body
// {"lens": "<name>"} is required; an admin may focus another tenant with ?tenant=. A
// missing or empty lens is 400 invalid_body, as a malformed body is; the connector
// refuses it (after its operator check), so every transport does.
func (s *Server) handleOntologyLensRefit(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Lens string `json:"lens"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil && !errors.Is(err, io.EOF) {
		writeJSONError(w, http.StatusBadRequest, "invalid_body", `expected {"lens": "<a lens's name>"}`)
		return
	}
	res, err := s.RefitLensMap(r.Context(), connector.RefitLensMapRequest{Tenant: r.URL.Query().Get("tenant"), Lens: body.Lens})
	if err != nil {
		writeLensMapError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writeLensMapError maps a refit refusal onto its HTTP status, with the shared code as
// the error code. lens_unavailable is 409: the lens exists in the request but not in
// a state a map can be fitted in (undeclared, retired, out of force, no basis yet).
// Anything else is an internal failure; its text is not returned, since a store
// fault's text can carry a path or a DSN (the connector has logged it).
func writeLensMapError(w http.ResponseWriter, err error) {
	code := connector.LensMapCode(err)
	switch {
	case errors.Is(err, connector.ErrLensMapForbidden):
		writeJSONError(w, http.StatusForbidden, code, err.Error())
	case errors.Is(err, connector.ErrLensUnavailable):
		writeJSONError(w, http.StatusConflict, code, err.Error())
	case errors.Is(err, connector.ErrLensMapUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, code, err.Error())
	case errors.Is(err, connector.ErrLensMapLensRequired):
		// HTTP's one code for a request it cannot act on, as for a malformed body.
		writeJSONError(w, http.StatusBadRequest, "invalid_body", err.Error())
	default:
		writeJSONError(w, http.StatusInternalServerError, "refit_failed", "the lens map could not be refitted; see the server log")
	}
}

// RefitLensMap implements connector.Connector. A refit rewrites the tenant's map of
// its documents, so it is an admin's or a tenant operator's (substrate:tenant, not
// held to the run plane), never a member's — checked HERE, not only at the route. The
// tenant is the caller's own unless an admin names another.
func (s *Server) RefitLensMap(ctx context.Context, req connector.RefitLensMapRequest) (connector.RefitLensMapResult, error) {
	if !subjectOperator(ctx) {
		return connector.RefitLensMapResult{}, connector.WithMessage(connector.ErrLensMapForbidden,
			"a lens map refit is for an admin or a tenant operator")
	}
	if s.store == nil || s.sqlMem == nil {
		return connector.RefitLensMapResult{}, connector.WithMessage(connector.ErrLensMapUnavailable,
			"lens maps need SQL Memory; none is configured")
	}
	tenant := s.adminFocusedTenant(ctx, req.Tenant)
	doc := s.ontologyDocument()
	doc.Cfg, doc.Embedder = s.cfg(), s.embedder
	// The map places only the documents every member may read (RFC GM C8), as the
	// sweeper's does: the access-control resolver answers which. A nil resolver is
	// left out, never stored as a typed nil.
	if s.aclResolver != nil {
		doc.Audience = s.aclResolver
	}
	res, err := doc.RefitLensMap(s.ontologyDocCtx(ctx, memInject{Tenant: tenant}), req.Lens)
	res.Tenant = tenant
	if err != nil && connector.LensMapCode(err) == "" {
		slog.ErrorContext(ctx, "lens map refit failed", "tenant", tenant, "lens", req.Lens, "err", err)
	}
	return res, err
}
