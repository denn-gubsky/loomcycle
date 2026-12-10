package http

// ontology_placements.go — POST /v1/_ontology/placements: add, remove and move
// documents' placements under a scheme's concepts in bulk (RFC HU P3), and the connector
// method its MCP and gRPC twins go through.
//
// The changes live in the Document (builtin.OntologyPlacements): each one checked and
// made, or refused, on its own. What lives here is who may place and in which tenant,
// the audit record, and how a refused call is named — once, so the transports agree.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// placementsBodyMax bounds the request body: 500 changes of a document id and two
// concept tags fit many times over.
const placementsBodyMax = 512 << 10

// handleOntologyPlacements serves POST /v1/_ontology/placements. The body is {scheme,
// changes: [{document_id, add?, remove?}], dry_run?}; an admin may focus another tenant
// with ?tenant=.
func (s *Server) handleOntologyPlacements(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scheme  string                              `json:"scheme"`
		Changes []connector.OntologyPlacementChange `json:"changes"`
		DryRun  bool                                `json:"dry_run"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, placementsBodyMax))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_body",
			`expected {"scheme": "<scheme name>", "changes": [{"document_id": "<id>", "add": "<concept chunk id or tag>", "remove": "<concept chunk id or tag>"}], "dry_run": false}`)
		return
	}
	res, err := s.OntologyPlacements(r.Context(), connector.OntologyPlacementsRequest{
		Tenant: r.URL.Query().Get("tenant"), Scheme: body.Scheme, Changes: body.Changes, DryRun: body.DryRun,
	})
	if err != nil {
		writeOntologyPlacementsError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writeOntologyPlacementsError answers a refused call by its code, and anything else
// with 500 without its text.
func writeOntologyPlacementsError(w http.ResponseWriter, err error) {
	var ref *connector.OntologyPlacementsRefusal
	if !errors.As(err, &ref) {
		writeJSONError(w, http.StatusInternalServerError, "ontology_write_failed", "the placements could not be changed; see the server log")
		return
	}
	status := http.StatusServiceUnavailable
	switch ref.Code {
	case connector.PlacementsInvalid:
		status = http.StatusBadRequest
	case connector.PlacementsForbidden:
		status = http.StatusForbidden
	case connector.PlacementsSchemeNotFound:
		status = http.StatusNotFound
	}
	writeJSONError(w, status, ref.Code, ref.Message)
}

// OntologyPlacements implements connector.Connector. The caller is checked HERE, not
// only at the route: gRPC and MCP reach this method past their own gates, and a
// placement is the operator's ruling on the tenant's documents — an admin or a tenant
// operator, never a token held to the run plane. The tenant is an admin's focus, else
// the caller's own. A call that wrote is audited here, so every transport's is.
func (s *Server) OntologyPlacements(ctx context.Context, req connector.OntologyPlacementsRequest) (connector.OntologyPlacementsResult, error) {
	refuse := func(tenant, code, msg string) (connector.OntologyPlacementsResult, error) {
		return connector.OntologyPlacementsResult{Tenant: tenant}, &connector.OntologyPlacementsRefusal{Code: code, Message: msg}
	}
	if !subjectOperator(ctx) {
		return refuse("", connector.PlacementsForbidden, "placing documents under a scheme's concepts is for an admin or a tenant operator")
	}
	if s.store == nil || s.sqlMem == nil {
		return refuse("", connector.PlacementsUnavailable, "the ontology needs SQL Memory; none is configured")
	}
	tenant := s.adminFocusedTenant(ctx, req.Tenant)
	p, err := s.ontologyDocument().OntologyPlacements(s.ontologyDocCtx(ctx, memInject{Tenant: tenant}), builtin.PlacementsRequest{
		Scheme: req.Scheme, Changes: req.Changes, DryRun: req.DryRun,
	})
	if err == nil {
		s.recordOntologyPlacements(ctx, tenant, p)
		return connector.OntologyPlacementsResult{Tenant: tenant, OntologyPlacements: p}, nil
	}
	switch {
	case errors.Is(err, builtin.ErrPlacementsInvalid):
		return refuse(tenant, connector.PlacementsInvalid, err.Error())
	case errors.Is(err, builtin.ErrPlacementsForbidden):
		return refuse(tenant, connector.PlacementsForbidden, err.Error())
	case errors.Is(err, builtin.ErrSchemeNotInForce):
		return refuse(tenant, connector.PlacementsSchemeNotFound, "no scheme "+strconv.Quote(req.Scheme)+" is in force")
	case errors.Is(err, builtin.ErrSchemeReadPartial):
		return refuse(tenant, connector.PlacementsUnavailable, "the tenant ontology could not be read completely; retry")
	}
	// A store fault's text can carry a path or a DSN: logged, not returned. Changes
	// made before it stay made; the caller sees the failure and reads the tree again.
	slog.ErrorContext(ctx, "ontology placements failed", "tenant", tenant, "scheme", req.Scheme, "err", err)
	return connector.OntologyPlacementsResult{Tenant: tenant}, err
}

// recordOntologyPlacements writes one placement_changed record for a call that wrote:
// the scheme and the counts by outcome, never a title.
func (s *Server) recordOntologyPlacements(ctx context.Context, tenant string, p connector.OntologyPlacements) {
	if !p.Wrote() {
		return
	}
	slog.InfoContext(ctx, "ontology placements changed", "tenant", tenant, "scheme", p.Scheme, "counts", p.Counts)
	if s.reviewAudit == nil {
		return
	}
	ev := audit.Event{Action: "placement_changed", TargetTenant: tenant, PlacementScheme: p.Scheme, PlacementCounts: p.Counts}
	if pr, ok := auth.PrincipalFromContext(ctx); ok {
		ev.ActorTenant, ev.ActorSubject, ev.ActorTokenSuffix = pr.TenantID, pr.Subject, pr.TokenSuffix
	}
	if err := s.reviewAudit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "audit: placement record failed", "scheme", p.Scheme, "err", err)
	}
}
