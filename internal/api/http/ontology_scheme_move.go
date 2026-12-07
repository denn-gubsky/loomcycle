package http

// ontology_scheme_move.go — POST /v1/_ontology/schemes/move: move a scheme's concepts
// into a scheme document, or back into the ontology document, keeping every chunk id
// (RFC GM P1.5 PR7), and the connector method its MCP twin goes through.
//
// The move lives in the Document (builtin.MoveOntologyScheme): it plans {op:
// move_scheme} again under the accept lock and refuses a missing or stale fingerprint
// with that plan. What lives here is who may move a scheme and in which tenant, the
// audit record, and how each refusal is named — once, so the transports agree.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// handleOntologySchemeMove serves POST /v1/_ontology/schemes/move. The body is {scheme,
// to, document_id?, fingerprint?}; an admin may focus another tenant with ?tenant=.
func (s *Server) handleOntologySchemeMove(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Scheme      string `json:"scheme"`
		To          string `json:"to"`
		DocumentID  string `json:"document_id"`
		Fingerprint string `json:"fingerprint"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_body",
			`expected {"scheme": "<scheme chunk id or name>", "to": "document" | "inline", "document_id": "<empty tenant document, to document only>", "fingerprint": "<the plan's fingerprint>"}`)
		return
	}
	res, err := s.MoveOntologyScheme(r.Context(), connector.MoveOntologySchemeRequest{
		Tenant: r.URL.Query().Get("tenant"), Scheme: body.Scheme, To: body.To, DocumentID: body.DocumentID,
		PlanFingerprint: body.Fingerprint,
	})
	if err != nil {
		writeOntologySchemeMoveError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writeOntologySchemeMoveError answers a move that wrote nothing: 409 with the current
// plan for a missing or stale fingerprint, 422 for the request's shape, 409
// scheme_move_refused for the state of the scheme or its target, the plan's own
// refusals as the plan route answers them, and 500 without its text for anything else.
func writeOntologySchemeMoveError(w http.ResponseWriter, err error) {
	var ref *connector.OntologySchemeMoveRefusal
	switch {
	case errors.As(err, &ref) && ref.Plan != nil:
		writeJSONErrorBody(w, http.StatusConflict, struct {
			Code        string                       `json:"code"`
			Error       string                       `json:"error"`
			Fingerprint string                       `json:"fingerprint"`
			Plan        connector.PlanOntologyResult `json:"plan"`
		}{ref.Code, ref.Message, ref.Plan.Fingerprint, *ref.Plan})
	case errors.As(err, &ref) && ref.Code == connector.SchemeMoveInvalid:
		writeJSONError(w, http.StatusUnprocessableEntity, ref.Code, ref.Message)
	case errors.As(err, &ref):
		writeJSONError(w, http.StatusConflict, ref.Code, ref.Message)
	case connector.OntologyPlanCode(err) != "":
		writeOntologyPlanError(w, err)
	default:
		writeJSONError(w, http.StatusInternalServerError, "ontology_write_failed", "the scheme could not be moved; see the server log")
	}
}

// MoveOntologyScheme implements connector.Connector. The caller is checked HERE, not
// only at the route: a move rewrites where the tenant's vocabulary lives, the
// operator's decision as a rollback is. An applied move is audited here, so every
// transport's is.
func (s *Server) MoveOntologyScheme(ctx context.Context, req connector.MoveOntologySchemeRequest) (connector.MoveOntologySchemeResult, error) {
	if !subjectOperator(ctx) {
		return connector.MoveOntologySchemeResult{}, connector.WithMessage(connector.ErrOntologyPlanForbidden, "moving a scheme is for an admin or a tenant operator")
	}
	if s.store == nil || s.sqlMem == nil {
		return connector.MoveOntologySchemeResult{}, connector.WithMessage(connector.ErrOntologyPlanUnavailable, "moving a scheme needs SQL Memory; none is configured")
	}
	tenant := s.adminFocusedTenant(ctx, req.Tenant)
	rep, err := s.ontologyDocument().MoveOntologyScheme(s.ontologyDocCtx(ctx, memInject{Tenant: tenant}), req)
	out := connector.MoveOntologySchemeResult{Tenant: tenant, Move: rep}
	if err != nil {
		var ref *connector.OntologySchemeMoveRefusal
		switch {
		case errors.Is(err, builtin.ErrSchemeMoveRefused):
			// The state of the scheme or its target: one connector refusal, so no
			// transport needs the Document's sentinel.
			return out, &connector.OntologySchemeMoveRefusal{Code: connector.SchemeMoveRefused, Message: err.Error()}
		case errors.As(err, &ref), connector.OntologyPlanCode(err) != "":
		default:
			// A store fault's text can carry a path or a DSN: logged, not returned.
			slog.ErrorContext(ctx, "ontology scheme move failed", "tenant", tenant, "scheme", req.Scheme, "err", err)
		}
		return out, err
	}
	s.recordOntologySchemeMove(ctx, tenant, rep)
	return out, nil
}

// recordOntologySchemeMove logs an applied move and writes its audit record, as an
// applied change is recorded (op move_scheme).
func (s *Server) recordOntologySchemeMove(ctx context.Context, tenant string, rep connector.OntologySchemeMoveReport) {
	slog.InfoContext(ctx, "ontology scheme moved", "tenant", tenant, "scheme", rep.Scheme.ChunkID, "to", rep.To,
		"from_document", rep.FromDocument, "to_document", rep.ToDocument, "chunks", rep.Chunks)
	if s.reviewAudit == nil {
		return
	}
	ev := audit.Event{Action: "ontology_change_applied", TargetTenant: tenant, OntologyOp: connector.OntologyPlanMoveScheme,
		OntologyApplied:  []string{connector.OntologyPlanMoveScheme + " " + rep.Scheme.ChunkID + " " + rep.FromDocument + " -> " + rep.ToDocument},
		OntologyPlanRisk: connector.OntologyRiskNone, TargetName: rep.Scheme.Name}
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		ev.ActorTenant, ev.ActorSubject, ev.ActorTokenSuffix = p.TenantID, p.Subject, p.TokenSuffix
	}
	if err := s.reviewAudit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "audit: ontology scheme move record failed", "scheme", rep.Scheme.ChunkID, "err", err)
	}
}
