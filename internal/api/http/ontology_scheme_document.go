package http

// ontology_scheme_document.go — POST /v1/_ontology/schemes/document: give an empty
// scheme a scheme document (RFC GM P1.5, plan question 3), and the connector method its
// gRPC twin goes through.
//
// The work lives in the Document (builtin.CreateSchemeDocument): it creates the empty
// document, writes `@document <id>` into the scheme's entry through update_chunk (the
// plan gate, the lock and the peer-binding refusal apply), and deletes the document
// again when that write is refused. What lives here is who may call it, in which
// tenant, and how each refusal is named — once, so the transports agree. Operator-plane
// only, like adopt: no Document op and no MCP twin.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// handleOntologySchemeDocument serves POST /v1/_ontology/schemes/document. The body is
// {scheme, title?, path?, fingerprint?}; an admin may focus another tenant with
// ?tenant=, as on GET /v1/_ontology.
func (s *Server) handleOntologySchemeDocument(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scheme      string `json:"scheme"`
		Title       string `json:"title"`
		Path        string `json:"path"`
		Fingerprint string `json:"fingerprint"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Scheme == "" {
		writeJSONError(w, http.StatusBadRequest, connector.SchemeDocInvalid,
			`expected {"scheme": "<an in-force scheme>", "title"?: "...", "path"?: "...", "fingerprint"?: "<a plan's fingerprint>"}`)
		return
	}
	res, err := s.CreateOntologySchemeDocument(r.Context(), connector.CreateOntologySchemeDocumentRequest{
		Tenant: r.URL.Query().Get("tenant"), Scheme: body.Scheme, Title: body.Title, Path: body.Path,
		PlanFingerprint: body.Fingerprint,
	})
	if err != nil {
		writeSchemeDocumentError(w, err)
		return
	}
	// The route's answer predates the connector method and carries no tenant.
	writeJSON(w, http.StatusOK, builtin.SchemeDocumentResult{
		Scheme: res.Scheme, DocumentID: res.DocumentID, Path: res.Path, ContentVersion: res.ContentVersion,
	})
}

// CreateOntologySchemeDocument implements connector.Connector. The caller is checked
// HERE, not only at the route: the scope gate admits a tenant operator, and this also
// keeps a token held to the run plane off, as the plan and the rollback do. The tenant
// is an admin's focus, else the caller's own.
func (s *Server) CreateOntologySchemeDocument(ctx context.Context, req connector.CreateOntologySchemeDocumentRequest) (connector.CreateOntologySchemeDocumentResult, error) {
	if !subjectOperator(ctx) {
		return connector.CreateOntologySchemeDocumentResult{}, &connector.OntologySchemeDocumentRefusal{
			Code: connector.SchemeDocForbidden, Message: "creating a scheme document is for an admin or a tenant operator"}
	}
	if s.store == nil || s.sqlMem == nil {
		return connector.CreateOntologySchemeDocumentResult{}, &connector.OntologySchemeDocumentRefusal{
			Code: connector.SchemeDocUnavailable, Message: "the ontology needs SQL Memory; none is configured"}
	}
	tenant := s.adminFocusedTenant(ctx, req.Tenant)
	mi := memInject{Tenant: tenant}
	s.ensureOntologyDoc(ctx, mi)
	res, err := s.ontologyDocument().CreateSchemeDocument(s.ontologyDocCtx(ctx, mi), builtin.SchemeDocumentRequest{
		Scheme: req.Scheme, Title: req.Title, Path: req.Path, PlanFingerprint: req.PlanFingerprint,
	})
	if err != nil {
		var sde *builtin.SchemeDocumentError
		if errors.As(err, &sde) {
			return connector.CreateOntologySchemeDocumentResult{Tenant: tenant}, &connector.OntologySchemeDocumentRefusal{
				Code: sde.Code, Message: sde.Message, Fingerprint: sde.Fingerprint}
		}
		// A store fault's text can carry a path or a DSN: logged, not returned.
		slog.ErrorContext(ctx, "scheme document failed", "tenant", tenant, "err", err)
		return connector.CreateOntologySchemeDocumentResult{Tenant: tenant}, err
	}
	return connector.CreateOntologySchemeDocumentResult{
		Tenant: tenant, Scheme: res.Scheme, DocumentID: res.DocumentID, Path: res.Path, ContentVersion: res.ContentVersion,
	}, nil
}

// writeSchemeDocumentError answers a refused call: 409 for the ontology's state (with
// the current fingerprint on plan_required / plan_stale, as the plan-gated routes
// answer), 404 for an unknown scheme, 400/403/422/503 by code, and 500 without its
// text for anything else.
func writeSchemeDocumentError(w http.ResponseWriter, err error) {
	var ref *connector.OntologySchemeDocumentRefusal
	if !errors.As(err, &ref) {
		writeJSONError(w, http.StatusInternalServerError, "ontology_write_failed", "the scheme document could not be made; see the server log")
		return
	}
	switch ref.Code {
	case connector.SchemeDocPlanRequired, connector.SchemeDocPlanStale:
		writeJSONErrorBody(w, http.StatusConflict, struct {
			Code        string `json:"code"`
			Error       string `json:"error"`
			Fingerprint string `json:"fingerprint"`
		}{ref.Code, ref.Message, ref.Fingerprint})
		return
	}
	status := http.StatusConflict
	switch ref.Code {
	case connector.SchemeDocInvalid:
		status = http.StatusBadRequest
	case connector.SchemeDocForbidden:
		status = http.StatusForbidden
	case connector.SchemeDocNotFound:
		status = http.StatusNotFound
	case connector.SchemeDocCreateRefused:
		status = http.StatusUnprocessableEntity
	case connector.SchemeDocUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeJSONError(w, status, ref.Code, ref.Message)
}
