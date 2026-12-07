package http

// ontology_scheme_document.go — POST /v1/_ontology/schemes/document: give an empty
// scheme a scheme document (RFC GM P1.5, plan question 3).
//
// The work lives in the Document (builtin.CreateSchemeDocument): it creates the empty
// document, writes `@document <id>` into the scheme's entry through update_chunk (the
// plan gate, the lock and the peer-binding refusal apply), and deletes the document
// again when that write is refused. What lives here is who may call it, in which
// tenant, and how each refusal is answered. Operator-plane only, like adopt: an HTTP
// route, no Document op, connector method or other transport.

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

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
		writeJSONError(w, http.StatusBadRequest, builtin.SchemeDocCodeInvalid,
			`expected {"scheme": "<an in-force scheme>", "title"?: "...", "path"?: "...", "fingerprint"?: "<a plan's fingerprint>"}`)
		return
	}
	// The scope gate admits a tenant operator; this also keeps a token held to the run
	// plane off, as the plan and the rollback do.
	if !subjectOperator(r.Context()) {
		writeJSONError(w, http.StatusForbidden, builtin.SchemeDocCodeForbidden, "creating a scheme document is for an admin or a tenant operator")
		return
	}
	if s.store == nil || s.sqlMem == nil {
		writeJSONError(w, http.StatusServiceUnavailable, builtin.SchemeDocCodeUnavailable, "the ontology needs SQL Memory; none is configured")
		return
	}
	tenant := s.ontologyTenant(r)
	mi := memInject{Tenant: tenant}
	s.ensureOntologyDoc(r.Context(), mi)
	res, err := s.ontologyDocument().CreateSchemeDocument(s.ontologyDocCtx(r.Context(), mi), builtin.SchemeDocumentRequest{
		Scheme: body.Scheme, Title: body.Title, Path: body.Path, PlanFingerprint: body.Fingerprint,
	})
	if err != nil {
		writeSchemeDocumentError(w, r, tenant, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writeSchemeDocumentError answers a refused call: 409 for the ontology's state (with
// the current fingerprint on plan_required / plan_stale, as the plan-gated routes
// answer), 404 for an unknown scheme, 400/403/422/503 by code, and 500 without its
// text for anything else.
func writeSchemeDocumentError(w http.ResponseWriter, r *http.Request, tenant string, err error) {
	var sde *builtin.SchemeDocumentError
	if !errors.As(err, &sde) {
		slog.ErrorContext(r.Context(), "scheme document failed", "tenant", tenant, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "ontology_write_failed", "the scheme document could not be made; see the server log")
		return
	}
	switch sde.Code {
	case builtin.SchemeDocCodePlanRequired, builtin.SchemeDocCodePlanStale:
		writeJSONErrorBody(w, http.StatusConflict, struct {
			Code        string `json:"code"`
			Error       string `json:"error"`
			Fingerprint string `json:"fingerprint"`
		}{sde.Code, sde.Message, sde.Fingerprint})
		return
	}
	status := http.StatusConflict
	switch sde.Code {
	case builtin.SchemeDocCodeInvalid:
		status = http.StatusBadRequest
	case builtin.SchemeDocCodeForbidden:
		status = http.StatusForbidden
	case builtin.SchemeDocCodeNotFound:
		status = http.StatusNotFound
	case builtin.SchemeDocCodeCreateRefused:
		status = http.StatusUnprocessableEntity
	case builtin.SchemeDocCodeUnavailable:
		status = http.StatusServiceUnavailable
	}
	writeJSONError(w, status, sde.Code, sde.Message)
}
