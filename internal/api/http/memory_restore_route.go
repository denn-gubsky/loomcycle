package http

// memory_restore_route.go — a Memory key's one previous value over the key
// routes (RFC HW P4b). HTTP has no single Memory tool route, unlike Document's
// POST /v1/_document, so the previous value gets the two routes the rest of
// the family's shape calls for: GET …/keys/{key}?previous=true and
// POST …/restore/{key}. Each authorises {scope_id} as its siblings do
// (memoryRouteCtx: the browse rule, the opaque not-found, the access-control
// verb), then applies the Memory tool's own key rules.

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// memoryPreviousResponse is a key's previous value: the entry it held, when it
// was set aside, and whether a delete did it.
type memoryPreviousResponse struct {
	Scope      string            `json:"scope"`
	ScopeID    string            `json:"scope_id"`
	Entry      store.MemoryEntry `json:"entry"`
	ReplacedAt time.Time         `json:"replaced_at"`
	Deleted    bool              `json:"deleted"`
}

// memoryRestoreResponse acknowledges a restore. Like PUT's answer it carries
// no value: the route is a write, and a caller may hold write without read.
// Read the restored value with GET.
type memoryRestoreResponse struct {
	Scope     string     `json:"scope"`
	ScopeID   string     `json:"scope_id"`
	Key       string     `json:"key"`
	Restored  bool       `json:"restored"`
	UpdatedAt time.Time  `json:"updated_at"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
}

// writeNoPrevious answers a key with no previous value as the tool does: a
// clear not-found, never a fault.
func writeNoPrevious(w http.ResponseWriter, scope, scopeID, key string) {
	writeJSONError(w, http.StatusNotFound, "no_previous",
		"key "+scope+"/"+scopeID+"/"+key+" has no previous value (never overwritten or deleted, or past the operator's window or its own expiry)")
}

// writeDocumentBodyNoPrevious refuses a document body key: it keeps no
// previous value, it follows its chunk.
func writeDocumentBodyNoPrevious(w http.ResponseWriter) {
	writeJSONError(w, http.StatusBadRequest, "document_row",
		"a document body keeps no previous value; it follows its chunk. Restore the document with POST /v1/_document (restore_document).")
}

// serveMemoryPrevious answers GET …/keys/{key}?previous=true, after the GET
// route's own checks.
func (s *Server) serveMemoryPrevious(w http.ResponseWriter, r *http.Request, scope, scopeID, key string) {
	if !builtin.MemoryKeepsPrevious(key) {
		writeDocumentBodyNoPrevious(w)
		return
	}
	storeScopeID := adminMemoryStoreScopeID(scope, scopeID)
	prev, err := s.store.MemoryPreviousGet(r.Context(), s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant")),
		store.MemoryScope(scope), storeScopeID, key)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		writeNoPrevious(w, scope, scopeID, key)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	writeJSON(w, http.StatusOK, memoryPreviousResponse{
		Scope: scope, ScopeID: storeScopeID, Entry: prev.MemoryEntry, ReplacedAt: prev.ReplacedAt, Deleted: prev.Deleted,
	})
}

// handleRestoreMemoryEntry serves POST /v1/_memory/scopes/{scope}/{scope_id}/restore/{key...}:
// the key's previous value becomes the entry again, and the value it replaces
// the previous one. A write, held to what PUT and DELETE of the key are: the
// write verb, the core-block rule, the Memory tool's key rules.
func (s *Server) handleRestoreMemoryEntry(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; Memory admin requires a persistent store")
		return
	}
	scope, scopeID, key := r.PathValue("scope"), r.PathValue("scope_id"), r.PathValue("key")
	if !validAdminMemoryScope(scope) {
		writeJSONError(w, http.StatusBadRequest, "invalid_scope", "scope must be one of: agent, user, tenant")
		return
	}
	if (adminMemoryScopeIDRequired(scope) && strings.TrimSpace(scopeID) == "") || strings.TrimSpace(key) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_path", "scope_id and key are required")
		return
	}
	// The body carries nothing; an empty one or a JSON object is accepted.
	raw, err := io.ReadAll(io.LimitReader(r.Body, 4096))
	if err != nil {
		writeJSONError(w, http.StatusBadRequest, "bad_request", "read body: "+err.Error())
		return
	}
	if body := strings.TrimSpace(string(raw)); body != "" {
		var obj map[string]any
		if json.Unmarshal([]byte(body), &obj) != nil {
			writeJSONError(w, http.StatusBadRequest, "bad_request", "body must be empty or a JSON object")
			return
		}
	}
	if _, ok := s.memoryRouteCtx(w, r, scope, scopeID, "write"); !ok {
		return
	}
	if refuseMemberCoreKey(w, r, key) {
		return
	}
	if !builtin.MemoryKeepsPrevious(key) {
		writeDocumentBodyNoPrevious(w)
		return
	}
	tenantID := s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant"))
	storeScopeID := adminMemoryStoreScopeID(scope, scopeID)
	prev, err := s.store.MemoryPreviousGet(r.Context(), tenantID, store.MemoryScope(scope), storeScopeID, key)
	var nf *store.ErrNotFound
	if errors.As(err, &nf) {
		writeNoPrevious(w, scope, scopeID, key)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	// The key's namespace rules, as for a set of the value it brings back.
	if res, refused := builtin.MemorySetRefusal(r.Context(), "restore", store.MemoryScope(scope), key, len(prev.Value)); refused {
		if !writeKeyRuleRefusal(w, key, res) {
			writeJSONError(w, http.StatusInternalServerError, "internal", res.Text)
		}
		return
	}
	entry, err := s.store.MemoryRestorePrevious(r.Context(), tenantID, store.MemoryScope(scope), storeScopeID, key)
	if errors.As(err, &nf) {
		writeNoPrevious(w, scope, scopeID, key)
		return
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	resp := memoryRestoreResponse{Scope: scope, ScopeID: storeScopeID, Key: key, Restored: true, UpdatedAt: entry.UpdatedAt}
	if !entry.ExpiresAt.IsZero() {
		resp.ExpiresAt = &entry.ExpiresAt
	}
	writeJSON(w, http.StatusOK, resp)
}
