package http

// ontology_scheme_tree.go — GET /v1/_ontology/schemes/tree: one level of a taxonomy as
// a document tree (RFC HU P1), and the connector method its MCP twin goes through.
//
// The read lives in the Document (builtin.SchemeTree): the scheme, the counts and the
// rows, all over the documents the caller may read. What lives here is which tenant,
// and how each refusal is named — once, so the transports agree. Unlike the scheme
// move it writes nothing and is open to members, as GET /v1/_ontology is.

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strconv"

	"github.com/denn-gubsky/loomcycle/internal/connector"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// handleOntologySchemeTree serves GET /v1/_ontology/schemes/tree?scheme=<name>
// &node=<concept chunk id or tag, or (unplaced)>&after=<cursor>&limit=<1..500>
// &include_proposed=true; an admin may focus another tenant with ?tenant=.
func (s *Server) handleOntologySchemeTree(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	req := connector.OntologySchemeTreeRequest{
		Tenant: q.Get("tenant"), Scheme: q.Get("scheme"), Node: q.Get("node"), After: q.Get("after"),
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, connector.SchemeTreeInvalidLimit, builtin.ErrSchemeTreeLimit.Error())
			return
		}
		req.Limit = n
		if n == 0 {
			// 0 is the default on the connector; on the wire it is a limit out of range.
			req.Limit = -1
		}
	}
	if v := q.Get("include_proposed"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_include_proposed", "include_proposed must be true or false")
			return
		}
		req.IncludeProposed = b
	}
	if req.Scheme == "" {
		writeJSONError(w, http.StatusBadRequest, "invalid_scheme", "scheme is required: a scheme's name from GET /v1/_ontology")
		return
	}
	res, err := s.OntologySchemeTree(r.Context(), req)
	if err != nil {
		writeOntologySchemeTreeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// writeOntologySchemeTreeError answers a refused read by its code, and anything else
// with 500 without its text.
func writeOntologySchemeTreeError(w http.ResponseWriter, err error) {
	var ref *connector.OntologySchemeTreeRefusal
	if !errors.As(err, &ref) {
		writeJSONError(w, http.StatusInternalServerError, "ontology_read_failed", "the scheme tree could not be read; see the server log")
		return
	}
	status := http.StatusServiceUnavailable
	switch ref.Code {
	case connector.SchemeTreeInvalidLimit:
		status = http.StatusBadRequest
	case connector.SchemeTreeForbidden:
		status = http.StatusForbidden
	case connector.SchemeTreeSchemeNotFound, connector.SchemeTreeNodeNotFound:
		status = http.StatusNotFound
	}
	writeJSONError(w, status, ref.Code, ref.Message)
}

// OntologySchemeTree implements connector.Connector. No operator check: the tree is a
// read of what the caller may read, behind the same route gate as GET /v1/_ontology;
// the Document checks the read verb on the ontology document and the caller's rules on
// every document. The tenant is an admin's focus, else the caller's own.
func (s *Server) OntologySchemeTree(ctx context.Context, req connector.OntologySchemeTreeRequest) (connector.OntologySchemeTreeResult, error) {
	if s.store == nil || s.sqlMem == nil {
		return connector.OntologySchemeTreeResult{}, &connector.OntologySchemeTreeRefusal{
			Code: connector.SchemeTreeUnavailable, Message: "the ontology needs SQL Memory; none is configured"}
	}
	tenant := s.adminFocusedTenant(ctx, req.Tenant)
	tree, err := s.ontologyDocument().SchemeTree(s.ontologyDocCtx(ctx, memInject{Tenant: tenant}), builtin.SchemeTreeRequest{
		Scheme: req.Scheme, Node: req.Node, After: req.After, Limit: req.Limit, IncludeProposed: req.IncludeProposed,
	})
	out := connector.OntologySchemeTreeResult{Tenant: tenant, OntologySchemeTree: tree}
	if err == nil {
		return out, nil
	}
	refuse := func(code string, msg string) (connector.OntologySchemeTreeResult, error) {
		return connector.OntologySchemeTreeResult{Tenant: tenant}, &connector.OntologySchemeTreeRefusal{Code: code, Message: msg}
	}
	switch {
	case errors.Is(err, builtin.ErrSchemeTreeLimit):
		return refuse(connector.SchemeTreeInvalidLimit, err.Error())
	case errors.Is(err, builtin.ErrSchemeTreeForbidden):
		return refuse(connector.SchemeTreeForbidden, err.Error())
	case errors.Is(err, builtin.ErrSchemeNotInForce):
		return refuse(connector.SchemeTreeSchemeNotFound, "no scheme "+strconv.Quote(req.Scheme)+" is in force")
	case errors.Is(err, builtin.ErrSchemeTreeNodeNotFound):
		return refuse(connector.SchemeTreeNodeNotFound, "node "+strconv.Quote(req.Node)+" names no concept of scheme "+strconv.Quote(req.Scheme))
	case errors.Is(err, builtin.ErrSchemeReadPartial):
		return refuse(connector.SchemeTreeUnavailable, "the tenant ontology could not be read completely; retry")
	}
	// A store fault's text can carry a path or a DSN: logged, not returned.
	slog.ErrorContext(ctx, "ontology scheme tree failed", "tenant", tenant, "scheme", req.Scheme, "err", err)
	return connector.OntologySchemeTreeResult{Tenant: tenant}, err
}
