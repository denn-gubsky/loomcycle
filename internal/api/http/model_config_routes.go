package http

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"

	"github.com/denn-gubsky/loomcycle/internal/concurrency"
	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/modelconfig"
	"github.com/denn-gubsky/loomcycle/internal/runner"
)

// writeModelConfigError is the HTTP form of a ModelConfig error.
func writeModelConfigError(w http.ResponseWriter, err error) {
	var (
		denied  *errACLDenied
		invalid *connector.ModelConfigInvalidError
		over    *connector.TokenLimitError
	)
	switch {
	case errors.As(err, &denied) && denied.unavailable:
		writeJSONError(w, http.StatusServiceUnavailable, "acl_unavailable", err.Error())
	case errors.As(err, &denied):
		writeACLDenied(w, denied.surface, denied.decision)
	case errors.As(err, &invalid):
		writeJSONErrorBody(w, http.StatusBadRequest, map[string]any{"code": "invalid_model_config", "error": err.Error(), "problems": invalid.Problems})
	case errors.Is(err, connector.ErrModelConfigInvalid):
		writeJSONError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.Is(err, connector.ErrModelConfigForbidden):
		writeJSONError(w, http.StatusForbidden, "forbidden", err.Error())
	case errors.Is(err, connector.ErrModelConfigNotFound):
		writeJSONError(w, http.StatusNotFound, "not_found", err.Error())
	case errors.Is(err, connector.ErrModelConfigConflict):
		writeJSONError(w, http.StatusConflict, "revision_conflict", err.Error())
	case errors.Is(err, connector.ErrModelConfigRateLimited):
		writeJSONError(w, http.StatusTooManyRequests, "rate_limited", err.Error())
	case errors.Is(err, connector.ErrModelConfigProvider):
		writeJSONError(w, http.StatusBadGateway, "provider_unavailable", err.Error())
	case errors.Is(err, connector.ErrModelConfigNoStore):
		writeJSONError(w, http.StatusServiceUnavailable, "no_store", err.Error())
	case errors.Is(err, connector.ErrModelConfigAuditUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, "audit_unavailable", err.Error())
	case errors.Is(err, modelconfig.ErrUnavailable):
		writeJSONError(w, http.StatusServiceUnavailable, "model_config_unavailable", err.Error())
	// The refusals of a model test, as any model call gets them.
	case errors.As(err, &over):
		writeTokenLimitError(w, &over.Info)
	case errors.Is(err, runner.ErrRateLimited):
		writeRateLimited(w, err)
	case concurrency.IsPerUserQuotaExhausted(err):
		writeQuotaError(w, err)
	default:
		slog.Error("model configuration request failed", "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "the model configuration request failed")
	}
}

func (s *Server) serveModelConfig(w http.ResponseWriter, r *http.Request, req connector.ModelConfigRequest) {
	res, err := s.ModelConfig(r.Context(), req)
	if err != nil {
		writeModelConfigError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// modelConfigQuery is the layer a request names in its query. A parameter the
// route does not read is refused: a dry_run in the query of a route that takes
// it in the body would otherwise be a real change.
func modelConfigQuery(w http.ResponseWriter, r *http.Request, op string, also ...string) (connector.ModelConfigRequest, bool) {
	q, err := url.ParseQuery(r.URL.RawQuery)
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "the query cannot be read: "+err.Error())
		return connector.ModelConfigRequest{}, false
	}
	for k := range q {
		if k != "scope" && k != "tenant" && !slices.Contains(also, k) {
			writeJSONError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("this request takes no query parameter %q", k))
			return connector.ModelConfigRequest{}, false
		}
	}
	return connector.ModelConfigRequest{Op: op, Scope: q.Get("scope"), Tenant: q.Get("tenant")}, true
}

// modelConfigBody reads a JSON body over what the query names. The op is the
// route's: a body that carries one is refused, so it cannot be another.
func modelConfigBody(w http.ResponseWriter, r *http.Request, op string) (connector.ModelConfigRequest, bool) {
	req, ok := modelConfigQuery(w, r, "")
	if !ok {
		return req, false
	}
	// A layer's size and room for the envelope.
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, modelconfig.MaxLayerBytes+16<<10))
	dec.DisallowUnknownFields()
	err := dec.Decode(&req)
	if err == nil {
		if _, more := dec.Token(); more != io.EOF {
			err = errors.New("more than one JSON value")
		}
	}
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "request_too_large", "the request body is larger than a configuration may be")
			return req, false
		}
		writeJSONError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error())
		return req, false
	}
	if req.Op != "" && req.Op != op {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "op is given by the route")
		return req, false
	}
	req.Op = op
	return req, true
}

func (s *Server) modelConfigWithBody(op string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if req, ok := modelConfigBody(w, r, op); ok {
			s.serveModelConfig(w, r, req)
		}
	}
}

// handleModelConfigGet serves GET /v1/_model_config?tenant=&scope=.
func (s *Server) handleModelConfigGet(w http.ResponseWriter, r *http.Request) {
	if req, ok := modelConfigQuery(w, r, connector.ModelConfigOpGet); ok {
		s.serveModelConfig(w, r, req)
	}
}

// handleModelConfigDelete serves DELETE /v1/_model_config?base_revision=&dry_run=.
func (s *Server) handleModelConfigDelete(w http.ResponseWriter, r *http.Request) {
	req, ok := modelConfigQuery(w, r, connector.ModelConfigOpDelete, "base_revision", "dry_run")
	if !ok {
		return
	}
	if n, _ := io.CopyN(io.Discard, r.Body, 1); n > 0 {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "a delete takes base_revision and dry_run in the query, and no body")
		return
	}
	if v := r.URL.Query().Get("base_revision"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "base_revision must be a number")
			return
		}
		req.BaseRevision = &n
	}
	if v := r.URL.Query().Get("dry_run"); v != "" {
		dry, err := strconv.ParseBool(v)
		if err != nil {
			// Read as false, a misspelt dry run would delete.
			writeJSONError(w, http.StatusBadRequest, "bad_request", "dry_run must be true or false")
			return
		}
		req.DryRun = dry
	}
	s.serveModelConfig(w, r, req)
}

// handleModelConfigRevisions serves GET /v1/_model_config/revisions, and one
// revision in full with ?revision=.
func (s *Server) handleModelConfigRevisions(w http.ResponseWriter, r *http.Request) {
	req, ok := modelConfigQuery(w, r, connector.ModelConfigOpRevisions, "revision")
	if !ok {
		return
	}
	if v := r.URL.Query().Get("revision"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "revision must be a positive number")
			return
		}
		req.Revision = n
	}
	s.serveModelConfig(w, r, req)
}

// handleModelConfigProviderModels serves GET /v1/_model_config/providers/{id}/models.
func (s *Server) handleModelConfigProviderModels(w http.ResponseWriter, r *http.Request) {
	if req, ok := modelConfigQuery(w, r, connector.ModelConfigOpProviderModels); ok {
		req.Provider = r.PathValue("id")
		s.serveModelConfig(w, r, req)
	}
}
