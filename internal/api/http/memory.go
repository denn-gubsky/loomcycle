package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
	"github.com/denn-gubsky/loomcycle/internal/tools/builtin"
)

// Memory admin endpoints — drive the v0.8.0 Web UI Memory page. All
// three are read-only operator views; the /v1/_memory namespace
// matches the existing /v1/_users / /v1/_resolver convention for
// admin / introspection routes.
//
// Wire shape mirrors the store types directly. Bearer auth is
// applied at the mux layer (recoveryMiddleware → authMiddleware).
//
// Routes:
//   GET /v1/_memory/scopes
//     → list scope kinds the operator can browse (constant set —
//       agent + user; forward-compatible for new scope kinds when
//       they ship).
//   GET /v1/_memory/scopes/{scope}
//     → list scope_ids under one scope, with summary stats.
//   GET /v1/_memory/scopes/{scope}/{scope_id}/keys?prefix=&limit=
//     → list keys + values for one (scope, scope_id) tuple.
//   GET /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}
//     → one entry. (Used by the UI's deep-link / refresh path; the
//       list response already includes the value, so this is mostly
//       for direct API consumers.)

type memoryScopesResponse struct {
	Scopes []memoryScopeKind `json:"scopes"`
}

type memoryScopeKind struct {
	Name        string `json:"name"`
	Description string `json:"description"`
}

type memoryScopeIDsResponse struct {
	Scope    string                       `json:"scope"`
	ScopeIDs []store.MemoryScopeIDSummary `json:"scope_ids"`
}

type memoryEntriesResponse struct {
	Scope     string              `json:"scope"`
	ScopeID   string              `json:"scope_id"`
	Entries   []store.MemoryEntry `json:"entries"`
	Truncated bool                `json:"truncated"`
	// NextAfter is the `after` that reads the next page; set only when
	// Truncated. It can be past the last entry shown, when rows the caller may
	// not read were left out of this page.
	NextAfter string `json:"next_after,omitempty"`
	// EmbeddingMetadata is populated only when the request sets
	// ?include_embedding_metadata=true (RFC I MR-6 / Decision 4). It is a
	// per-key map (key → {provider, model, dimension}) so the /ui/memory
	// introspection view can show which rows are embedded + under which
	// model, without a second round-trip per row. Absent keys simply have
	// no entry (the row has no embedding).
	EmbeddingMetadata map[string]memoryEmbedMeta `json:"embedding_metadata,omitempty"`
}

// memoryEmbedMeta is the per-key embedding metadata surfaced to the
// introspection UI. It deliberately EXCLUDES the vector itself — operators
// triage shape (model/dimension), not raw float arrays.
type memoryEmbedMeta struct {
	Provider  string `json:"provider"`
	Model     string `json:"model"`
	Dimension int    `json:"dimension"`
}

type memoryEntryResponse struct {
	Scope   string            `json:"scope"`
	ScopeID string            `json:"scope_id"`
	Entry   store.MemoryEntry `json:"entry"`
}

// handleListMemoryScopes serves GET /v1/_memory/scopes. Returns the
// operator-browsable scope kinds. v0.8.0 is `agent` + `user`; future
// versions extend this list.
func (s *Server) handleListMemoryScopes(w http.ResponseWriter, _ *http.Request) {
	resp := memoryScopesResponse{
		Scopes: []memoryScopeKind{
			{Name: "agent", Description: "Per-yaml-agent keyspace, shared across users"},
			{Name: "user", Description: "Per-user keyspace, shared across agents"},
			{Name: "tenant", Description: "Tenant-wide keyspace, shared by every user and agent in the tenant"},
		},
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleListMemoryScopeIDs serves GET /v1/_memory/scopes/{scope}.
func (s *Server) handleListMemoryScopeIDs(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; Memory admin requires a persistent store")
		return
	}
	scope := r.PathValue("scope")
	if !validAdminMemoryScope(scope) {
		writeJSONError(w, http.StatusBadRequest, "invalid_scope",
			"scope must be one of: agent, user, tenant")
		return
	}
	// The tenant is the authenticated principal's, except that a SUPER-ADMIN may
	// focus another with `?tenant=` — adminFocusedTenant ignores the wire value for
	// everyone else, so a tenant operator still cannot widen its own scope. Without
	// the param this is exactly tenantFromCtx, so single-tenant deployments and
	// every existing caller are unchanged.
	rows, err := s.store.MemoryListScopeIDs(r.Context(), s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant")), store.MemoryScope(scope))
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	// The list is a roster of the tenant's subjects (or agents): a caller sees
	// only those it may browse, so it is no way round the key routes'
	// refusal (RFC FY Part A).
	if scope != string(store.MemoryScopeTenant) {
		kept := rows[:0]
		for _, row := range rows {
			if _, ok := s.browseSubjectFor(r.Context(), "memory", row.ScopeID, "", false, scope); ok {
				kept = append(kept, row)
			}
		}
		rows = kept
	}
	if len(rows) == 0 {
		// JSON-encode an empty array rather than null so the UI can
		// `.map` without a guard.
		rows = []store.MemoryScopeIDSummary{}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(memoryScopeIDsResponse{Scope: scope, ScopeIDs: rows})
}

// handleListMemoryEntries serves
// GET /v1/_memory/scopes/{scope}/{scope_id}/keys?prefix=&limit=&after=.
func (s *Server) handleListMemoryEntries(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; Memory admin requires a persistent store")
		return
	}
	scope := r.PathValue("scope")
	scopeID := r.PathValue("scope_id")
	if !validAdminMemoryScope(scope) {
		writeJSONError(w, http.StatusBadRequest, "invalid_scope",
			"scope must be one of: agent, user, tenant")
		return
	}
	if adminMemoryScopeIDRequired(scope) && strings.TrimSpace(scopeID) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_scope_id", "scope_id is required")
		return
	}
	browse, ok := s.memoryRouteCtx(w, r, scope, scopeID, "read")
	if !ok {
		return
	}
	prefix := r.URL.Query().Get("prefix")
	limit := 200
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 1000 {
		limit = 1000
	}
	// Tenant from the authenticated principal, or a super-admin's `?tenant=` focus, one
	// lookup reused by the entries list + the per-key embedding-metadata probe.
	tenantID := s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant"))
	// tenant scope reads the single tenant-wide keyspace (store scope_id ""); the
	// path placeholder is dropped. agent/user keep their scope_id.
	storeScopeID := adminMemoryStoreScopeID(scope, scopeID)
	// after pages past a key (keyset, key order). Without it the listing is the
	// first page only, so a subject whose first thousand keys share one prefix
	// hid every key after them from a browser; with it a client can skip past a
	// large group or read on.
	after := r.URL.Query().Get("after")
	var (
		entries   []store.MemoryEntry
		truncated bool
		err       error
	)
	if after == "" {
		entries, truncated, err = s.store.MemoryList(r.Context(), tenantID, store.MemoryScope(scope), storeScopeID, prefix, limit)
	} else {
		entries, truncated, err = s.memoryListPage(r.Context(), tenantID, store.MemoryScope(scope), storeScopeID, prefix, after, limit)
	}
	if err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	// The last key read, taken before the filters below drop rows the caller
	// may not see, so the next page starts after it rather than repeating them.
	nextAfter := ""
	if truncated && len(entries) > 0 {
		nextAfter = entries[len(entries)-1].Key
	}
	if !browse.documents {
		kept := entries[:0]
		for _, e := range entries {
			if !builtin.IsDocumentRowKey(e.Key) {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	// Chunk bodies and their derived units share this keyspace: a document the
	// caller's access-control set denies it reading is left out of the list, as
	// Document op=search and the memory search leave it out (a listing is a
	// search). The page can come back shorter than limit; truncated still says
	// whether the store held more.
	held, err := s.unreadableDocumentKeys(browse.ctx, scope, storeScopeID, entries)
	if err != nil {
		slog.Error("memory list access check failed", "scope", scope, "scope_id", storeScopeID, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "list failed")
		return
	}
	if held != nil {
		kept := entries[:0]
		for _, e := range entries {
			if !held[e.Key] {
				kept = append(kept, e)
			}
		}
		entries = kept
	}
	if entries == nil {
		entries = []store.MemoryEntry{}
	}
	resp := memoryEntriesResponse{
		Scope:     scope,
		ScopeID:   storeScopeID,
		Entries:   entries,
		Truncated: truncated,
		NextAfter: nextAfter,
	}
	// RFC I MR-6: optional per-key embedding metadata for the /ui/memory
	// introspection view. Best-effort + non-fatal — a backend without
	// vectors (SupportsVectors()==false) or a per-key lookup error simply
	// omits that key's metadata rather than failing the list. The vector
	// itself is never included (MemoryEmbedGet's Vector is dropped here).
	if r.URL.Query().Get("include_embedding_metadata") == "true" && s.store.SupportsVectors() {
		meta := make(map[string]memoryEmbedMeta)
		for _, e := range entries {
			emb, err := s.store.MemoryEmbedGet(r.Context(), tenantID, store.MemoryScope(scope), storeScopeID, e.Key)
			if err != nil || emb.Dimension == 0 {
				continue // no embedding for this key (or a transient error) → omit
			}
			meta[e.Key] = memoryEmbedMeta{
				Provider:  emb.Provider,
				Model:     emb.Model,
				Dimension: emb.Dimension,
			}
		}
		resp.EmbeddingMetadata = meta
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleGetMemoryEntry serves
// GET /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}.
func (s *Server) handleGetMemoryEntry(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; Memory admin requires a persistent store")
		return
	}
	scope := r.PathValue("scope")
	scopeID := r.PathValue("scope_id")
	key := r.PathValue("key")
	if !validAdminMemoryScope(scope) {
		writeJSONError(w, http.StatusBadRequest, "invalid_scope",
			"scope must be one of: agent, user, tenant")
		return
	}
	if (adminMemoryScopeIDRequired(scope) && strings.TrimSpace(scopeID) == "") || strings.TrimSpace(key) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_path",
			"scope_id and key are required")
		return
	}
	// ?previous=true reads the key's previous value instead (RFC HW P4b);
	// absent or false leaves this answer as it always was.
	previous := false
	if v := r.URL.Query().Get("previous"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid_previous", "previous must be true or false")
			return
		}
		previous = b
	}
	browse, ok := s.memoryRouteCtx(w, r, scope, scopeID, "read")
	if !ok {
		return
	}
	if previous {
		s.serveMemoryPrevious(w, r, scope, scopeID, key)
		return
	}
	// A row of a document the caller may not read is answered as a missing one,
	// so the refusal does not say the row exists.
	held, err := s.unreadableDocumentKeys(browse.ctx, scope, adminMemoryStoreScopeID(scope, scopeID), []store.MemoryEntry{{Key: key}})
	if err != nil {
		slog.Error("memory get access check failed", "scope", scope, "scope_id", scopeID, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "read failed")
		return
	}
	if held[key] || (!browse.documents && builtin.IsDocumentRowKey(key)) {
		writeJSONError(w, http.StatusNotFound, "not_found",
			"no entry at "+scope+"/"+scopeID+"/"+key)
		return
	}
	entry, err := s.store.MemoryGet(r.Context(), s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant")), store.MemoryScope(scope), adminMemoryStoreScopeID(scope, scopeID), key)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			writeJSONError(w, http.StatusNotFound, "not_found",
				"no entry at "+scope+"/"+scopeID+"/"+key)
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(memoryEntryResponse{
		Scope:   scope,
		ScopeID: adminMemoryStoreScopeID(scope, scopeID),
		Entry:   entry,
	})
}

// memoryOperatorCaller reports whether the caller is one the memory maintenance
// sweeps admit: open mode, or a principal holding substrate:tenant (an admin and
// the legacy operator hold it through substrate:admin). A tenant member reaches
// the key routes on the member path without holding it.
func memoryOperatorCaller(ctx context.Context) bool {
	p, ok := auth.PrincipalFromContext(ctx)
	return !ok || auth.HasScope(p.Scopes, auth.ScopeTenant)
}

// refuseMemberCoreKey refuses a write or a removal of a core/<label> key by a
// caller that is not an operator, and reports whether it did. Such a key holds
// a core memory block, which an operator seeds and agents read through their
// prompt; the Memory tool's own rule reads the blocks a run declares, and a
// request declares none, so without this a member could rewrite every agent's
// block.
func refuseMemberCoreKey(w http.ResponseWriter, r *http.Request, key string) bool {
	if !strings.HasPrefix(key, memrank.CoreBlockKeyPrefix) || memoryOperatorCaller(r.Context()) {
		return false
	}
	writeJSONError(w, http.StatusForbidden, "permission_denied",
		key+" holds a core memory block, which an operator seeds for agents to read; only a tenant operator or an admin writes or removes one")
	return true
}

// writeKeyRuleRefusal answers a write the Memory tool's key rule refused with
// the tool's reason, and reports whether it wrote one: a refusal of no caller-
// fixable class (a row that could not be read) is the caller's to answer as a
// fault. A document row's refusal says where the write goes instead.
func writeKeyRuleRefusal(w http.ResponseWriter, key string, res tools.Result) bool {
	if res.Error == nil || (res.Error.Category != tools.CategoryValidation && res.Error.Category != tools.CategoryBusiness) {
		return false
	}
	if builtin.IsDocumentRowKey(key) {
		writeJSONError(w, http.StatusBadRequest, "document_row",
			res.Text+". Write or remove a chunk with POST /v1/_document (update_chunk, delete_chunk).")
		return true
	}
	writeJSONError(w, http.StatusBadRequest, "reserved_key", res.Text)
	return true
}

// unreadableDocumentKeys returns the keys among entries the caller may not
// read because each is a chunk body or derived unit of a document its
// access-control set denies it reading (builtin.UnreadableDocumentKeys); nil
// when nothing is held back, which is every caller whose set denies no
// document. It runs under browse, the identity memoryRouteCtx resolved for the
// route — the one the memory search checks its hits under, with a super-admin's
// ?tenant= focus carried as the rows were read in it.
func (s *Server) unreadableDocumentKeys(browse context.Context, scope, storeScopeID string, entries []store.MemoryEntry) (map[string]bool, error) {
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = e.Key
	}
	return builtin.UnreadableDocumentKeys(browse, &builtin.Document{Store: s.store, SqlMem: s.sqlMem},
		store.MemoryScope(scope), storeScopeID, keys)
}

// memoryBrowse is what a memory key route may reach: the browse ctx, and
// whether the scope's document rows (chunk bodies, facts homed in them,
// derived units) are among it.
type memoryBrowse struct {
	ctx context.Context
	// documents: the caller may browse the scope's documents too. A member
	// granted `browse memory:user` on a colleague, but not `browse
	// document:user`, reads her memory without her documents' text.
	documents bool
}

// memoryRouteCtx resolves a memory key route's {scope_id} through
// browseSubjectFor (RFC FY Part A) and asks the instance question the Memory
// tool asks in a run — verb (read or write) on memory:<scope>, owned by the
// subject on the user scope — beyond the route's type-level one. It returns
// what the route may reach, or false after writing the refusal: the opaque
// not-found for a subject the caller may not browse, the access-control
// refusal for a verb its rules deny. The tenant scope's {scope_id} is a
// placeholder the store drops, so it names nobody.
func (s *Server) memoryRouteCtx(w http.ResponseWriter, r *http.Request, scope, scopeID, verb string) (memoryBrowse, bool) {
	named := scopeID
	if scope == string(store.MemoryScopeTenant) {
		named = ""
	}
	tenant := r.URL.Query().Get("tenant")
	b, ok := s.browseSubjectFor(r.Context(), "memory", named, tenant, verb != "read", scope)
	if !ok {
		writeBrowseNotFound(w)
		return memoryBrowse{}, false
	}
	if !s.memoryInstanceAllowed(w, r, scope, scopeID, verb) {
		return memoryBrowse{}, false
	}
	_, documents := s.browseSubjectFor(r.Context(), "document", named, tenant, verb != "read", scope)
	return memoryBrowse{ctx: b.apply(r.Context()), documents: documents}, true
}

// memoryInstanceAllowed asks verb of memory:<scope>, owned by scopeID on the
// user scope, as the Memory tool does in a run; false after writing the
// refusal. Open mode asks nothing.
func (s *Server) memoryInstanceAllowed(w http.ResponseWriter, r *http.Request, scope, scopeID, verb string) bool {
	p, has := auth.PrincipalFromContext(r.Context())
	if !has {
		return true
	}
	res := authz.Resource{Type: "memory", Name: scope}
	if scope == string(store.MemoryScopeUser) {
		res.Owner = scopeID
	}
	surface := authz.Surface{Action: verb, Type: "memory", Name: scope}
	return s.applyGate(r.Context(), w, p, surface, authz.Evaluate(r.Context(), p.Effective, verb, res, true))
}

// documentRowDelete is the Memory tool's access-control rule for removing key
// (builtin.DocumentRowDelete), asked under browse — the identity
// memoryRouteCtx resolved for the route, the one unreadableDocumentKeys asks
// the reads under — so the delete and the get of one row agree.
func (s *Server) documentRowDelete(browse context.Context, scope, storeScopeID, key string) (hidden, denied bool, err error) {
	return builtin.DocumentRowDelete(browse, &builtin.Document{Store: s.store, SqlMem: s.sqlMem},
		store.MemoryScope(scope), storeScopeID, key)
}

// validAdminMemoryScope mirrors the closed scope set the runtime
// accepts. Distinct from the agent yaml allowlist (which is per-
// agent + caller-side); this is the admin-side gate so the UI can't
// poke a never-shipped scope into the store.
func validAdminMemoryScope(s string) bool {
	switch s {
	case "agent", "user", "tenant":
		return true
	}
	return false
}

// adminMemoryStoreScopeID resolves the store scope_id for an admin memory op.
// The tenant scope has ONE keyspace per tenant — the tenant_id column carries
// the partition, so its store scope_id is ALWAYS "" (mirrors the Memory tool's
// resolveScope in internal/tools/builtin/memory.go, which returns "" for the
// tenant scope on purpose). The URL/body scope_id for the tenant scope is a
// non-empty placeholder the console sends only so the {scope_id} path segment
// routes (Go's ServeMux won't match an empty segment); it carries no meaning and
// is dropped here. agent/user keep their caller-supplied scope_id.
func adminMemoryStoreScopeID(scope, scopeID string) string {
	if scope == string(store.MemoryScopeTenant) {
		return ""
	}
	return scopeID
}

// adminMemoryScopeIDRequired reports whether a non-empty scope_id must be
// supplied for the given scope. The tenant scope is exempt: it addresses a
// single tenant-wide keyspace with an empty store scope_id, so a caller may omit
// it (or send a placeholder that adminMemoryStoreScopeID drops). agent/user
// still require one — a missing user_id / agent name is a genuine error there.
func adminMemoryScopeIDRequired(scope string) bool {
	return scope != string(store.MemoryScopeTenant)
}

// memoryEntryPutBody is the wire shape for PUT
// /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}. Value is opaque
// JSON; the optional `embed` flag (also accepted as ?embed=true
// query param) triggers a synchronous embed on the configured
// embedder. ttl_seconds > 0 sets an expiry on the row; <=0 stores
// without expiry.
type memoryEntryPutBody struct {
	Value      json.RawMessage `json:"value"`
	Embed      bool            `json:"embed,omitempty"`
	TTLSeconds int             `json:"ttl_seconds,omitempty"`
	// ObservedAt (RFC3339) dates the row: when the remembered thing was SAID, as
	// distinct from now. This is the path a bulk importer uses, and a bulk importer
	// is exactly the caller that KNOWS the date — created_at would stamp the whole
	// corpus with the instant of the import, which answers no question anyone asks.
	ObservedAt string `json:"observed_at,omitempty"`
	// ValidAt / InvalidAt date when the thing was TRUE, as distinct from when it was
	// said. Half-open: omit InvalidAt for something still true.
	ValidAt   string `json:"valid_at,omitempty"`
	InvalidAt string `json:"invalid_at,omitempty"`
}

// memoryEntryPutResponse mirrors the in-band Memory tool's set ack
// so HTTP callers see a stable shape. Echoes the embed result for
// callers that opted in (or `null` when not requested).
type memoryEntryPutResponse struct {
	Scope        string `json:"scope"`
	ScopeID      string `json:"scope_id"`
	Key          string `json:"key"`
	Embedded     bool   `json:"embedded"`
	EmbedWarning string `json:"embed_warning,omitempty"`
}

// handlePutMemoryEntry serves
// PUT /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}. Idempotent
// upsert by full (scope, scope_id, key) triple. Bearer-authed.
func (s *Server) handlePutMemoryEntry(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; Memory admin requires a persistent store")
		return
	}
	scope := r.PathValue("scope")
	scopeID := r.PathValue("scope_id")
	key := r.PathValue("key")
	if !validAdminMemoryScope(scope) {
		writeJSONError(w, http.StatusBadRequest, "invalid_scope",
			"scope must be one of: agent, user, tenant")
		return
	}
	if (adminMemoryScopeIDRequired(scope) && strings.TrimSpace(scopeID) == "") || strings.TrimSpace(key) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_path",
			"scope_id and key are required")
		return
	}
	if _, ok := s.memoryRouteCtx(w, r, scope, scopeID, "write"); !ok {
		return
	}
	if refuseMemberCoreKey(w, r, key) {
		return
	}
	var body memoryEntryPutBody
	// Bound the body to the per-value limit plus JSON-envelope headroom.
	// The tool layer's MaxValueBytes / quota check remains the
	// authoritative limit.
	const maxBody = builtin.MemoryMaxValueBytes + (1 << 16)
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_body",
			"invalid request body: "+err.Error())
		return
	}
	if len(body.Value) == 0 {
		writeJSONError(w, http.StatusBadRequest, "missing_value",
			"value is required")
		return
	}
	if !json.Valid(body.Value) {
		writeJSONError(w, http.StatusBadRequest, "invalid_value",
			"value must be valid JSON")
		return
	}
	// The Memory tool's write rule for this key, the one its set applies: the
	// namespaces the server or the Document routes write are refused for every
	// caller (it is the namespace, not an access decision). The core-block rule
	// reads the blocks declared on a run, and a request is not one.
	if res, refused := builtin.MemorySetRefusal(r.Context(), "put", store.MemoryScope(scope), key, len(body.Value)); refused {
		writeKeyRuleRefusal(w, key, res)
		return
	}
	embed := body.Embed
	if r.URL.Query().Get("embed") == "true" {
		embed = true
	}
	ttl := time.Duration(0)
	if body.TTLSeconds > 0 {
		ttl = time.Duration(body.TTLSeconds) * time.Second
	}
	// tenant scope writes the single tenant-wide keyspace (store scope_id ""); the
	// path placeholder is dropped. Reused by the embed step below so the embedding
	// lands under the same (tenant, scope, scope_id) as the k/v row.
	storeScopeID := adminMemoryStoreScopeID(scope, scopeID)
	// One parse for all three times, so a malformed value on any of them refuses the
	// same way rather than one path silently accepting what another rejects.
	var times store.MemoryTimes
	for _, f := range []struct {
		name string
		raw  string
		dst  *time.Time
	}{
		{"observed_at", body.ObservedAt, &times.ObservedAt},
		{"valid_at", body.ValidAt, &times.ValidAt},
		{"invalid_at", body.InvalidAt, &times.InvalidAt},
	} {
		if t := strings.TrimSpace(f.raw); t != "" {
			parsed, perr := time.Parse(time.RFC3339, t)
			if perr != nil {
				writeJSONError(w, http.StatusBadRequest, "invalid_"+f.name,
					f.name+" must be an RFC3339 timestamp (e.g. 2023-10-01T00:00:00Z)")
				return
			}
			*f.dst = parsed
		}
	}
	if !times.ValidAt.IsZero() && !times.InvalidAt.IsZero() && !times.InvalidAt.After(times.ValidAt) {
		writeJSONError(w, http.StatusBadRequest, "invalid_interval",
			"invalid_at must be after valid_at — the interval is half-open [valid_at, invalid_at)")
		return
	}
	// RFC HW §3.5: the value this replaces stays restorable.
	if err := s.store.MemorySetTimed(builtin.KeepPreviousFor(r.Context(), key), s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant")), store.MemoryScope(scope), storeScopeID, key, body.Value, ttl, store.MemoryProvenance{}, times); err != nil {
		if errors.Is(err, store.ErrMemoryQuotaExceeded) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "memory_quota_exceeded", err.Error())
			return
		}
		if errors.Is(err, store.ErrMemoryValueTooLarge) {
			writeJSONError(w, http.StatusRequestEntityTooLarge, "memory_value_too_large", err.Error())
			return
		}
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	resp := memoryEntryPutResponse{Scope: scope, ScopeID: storeScopeID, Key: key}
	if embed {
		// Best-effort: same surface as v0.9.0's Memory.set embed —
		// transient failures surface as embedded:false + warning, the
		// k/v row stays.
		if err := s.embedMemoryEntry(r.Context(), store.MemoryScope(scope), storeScopeID, key, body.Value); err != nil {
			resp.EmbedWarning = err.Error()
		} else {
			resp.Embedded = true
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(resp)
}

// handleDeleteMemoryEntry serves
// DELETE /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}. 204 on
// success regardless of whether the row existed (idempotent delete
// matches the in-band Memory tool's semantics).
func (s *Server) handleDeleteMemoryEntry(w http.ResponseWriter, r *http.Request) {
	if s.store == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "store_unavailable",
			"store not configured; Memory admin requires a persistent store")
		return
	}
	scope := r.PathValue("scope")
	scopeID := r.PathValue("scope_id")
	key := r.PathValue("key")
	if !validAdminMemoryScope(scope) {
		writeJSONError(w, http.StatusBadRequest, "invalid_scope",
			"scope must be one of: agent, user, tenant")
		return
	}
	if (adminMemoryScopeIDRequired(scope) && strings.TrimSpace(scopeID) == "") || strings.TrimSpace(key) == "" {
		writeJSONError(w, http.StatusBadRequest, "missing_path",
			"scope_id and key are required")
		return
	}
	browse, ok := s.memoryRouteCtx(w, r, scope, scopeID, "write")
	if !ok {
		return
	}
	if refuseMemberCoreKey(w, r, key) {
		return
	}
	tenantID := s.adminFocusedTenant(r.Context(), r.URL.Query().Get("tenant"))
	// The Memory tool's access-control rule for a document row, asked first as
	// the tool asks it: a row of a document the caller may not read answers as a
	// missing key (204, nothing removed), one it may read but not delete is
	// refused.
	hidden, denied, err := s.documentRowDelete(browse.ctx, scope, adminMemoryStoreScopeID(scope, scopeID), key)
	if err != nil {
		slog.Error("memory delete could not check the document's access control", "scope", scope, "scope_id", scopeID, "key", key, "err", err)
		writeJSONError(w, http.StatusInternalServerError, "internal", "delete failed")
		return
	}
	if hidden {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// The Memory tool's delete rule for this key: a derived unit or a prose chunk
	// body is removed through the Document routes, so the chunk and its text go
	// together; a consolidated fact's body row stays deletable by its id. A row
	// that cannot be classified is not removed.
	if res, refused := builtin.MemoryDeleteRefusal(r.Context(), s.store, tenantID, store.MemoryScope(scope),
		adminMemoryStoreScopeID(scope, scopeID), "delete", key); refused {
		if !writeKeyRuleRefusal(w, key, res) {
			slog.Error("memory delete could not classify the row", "scope", scope, "scope_id", scopeID, "key", key, "err", res.Text)
			writeJSONError(w, http.StatusInternalServerError, "internal", "delete failed")
		}
		return
	}
	if denied {
		writeJSONError(w, http.StatusForbidden, "acl_denied",
			"the caller's access-control rules do not allow delete on the document holding "+key)
		return
	}
	// A consolidated fact's body row is a chunk body: the change feed files its
	// removal under the fact's document (RFC FV §1).
	storeScopeID := adminMemoryStoreScopeID(scope, scopeID)
	doc := &builtin.Document{Store: s.store, SqlMem: s.sqlMem}
	if _, err := s.store.MemoryDelete(doc.ChunkBodyChangeCtx(builtin.KeepPreviousFor(r.Context(), key), tenantID, store.MemoryScope(scope), storeScopeID, key),
		tenantID, store.MemoryScope(scope), storeScopeID, key); err != nil {
		writeJSONError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// embedMemoryEntry mirrors the in-band Memory.set embed path —
// computes an embedding from the (already-stored) value and writes
// it via MemoryEmbedUpsert. No-ops gracefully when the embedder is
// not wired or the store doesn't support vectors.
func (s *Server) embedMemoryEntry(ctx context.Context, scope store.MemoryScope, scopeID, key string, value json.RawMessage) error {
	if s.embedder == nil {
		return errEmbedderUnconfigured
	}
	if !s.store.SupportsVectors() {
		return errStoreVectorsUnsupported
	}
	// Embed the JSON-as-string. Mirrors the same input shape the in-
	// band tool uses for the default-no-embed_text path.
	text := string(value)
	vecs, err := s.embedder.Embed(ctx, []string{text})
	if err != nil {
		return err
	}
	if len(vecs) != 1 {
		return errors.New("embedder returned unexpected vector count")
	}
	// RFC BL: same tenant partition the PUT wrote the k/v row under
	// (tenantFromCtx reads the principal on the request ctx).
	//
	// Dimension is the OBSERVED width, never the embedder's advertised one: a
	// driver backed by a static (model → dim) table returns 0 for any model
	// outside it (e.g. the openai driver pointed at a self-hosted server
	// serving bge-m3), and a stored 0 alongside a real vector makes every later
	// search in this scope fail dimension_mismatch against an arbitrary probed
	// row. len(vecs[0]) is always the truth.
	return s.store.MemoryEmbedSet(ctx, tenantFromCtx(ctx), scope, scopeID, key, store.MemoryEmbedding{
		Provider:  s.embedder.Provider(),
		Model:     s.embedder.Model(),
		Dimension: len(vecs[0]),
		Vector:    vecs[0],
		EmbedText: text,
		CreatedAt: time.Now().UTC(),
	})
}

var (
	errEmbedderUnconfigured    = errors.New("embedder not configured on this loomcycle instance")
	errStoreVectorsUnsupported = errors.New("store does not support vectors (use pgvector or sqlite-vec build)")
)

// memoryListPage reads one page of live keys under prefix after the key after.
// The store's keyset listing reports no truncation, so a full page is followed
// by a one-row probe: "truncated" then means a key really follows, never just
// that the page happened to be full.
func (s *Server) memoryListPage(ctx context.Context, tenantID string, scope store.MemoryScope, scopeID, prefix, after string, limit int) ([]store.MemoryEntry, bool, error) {
	rows, err := s.store.MemoryListAfter(ctx, tenantID, scope, scopeID, prefix, after, limit)
	if err != nil || len(rows) < limit {
		return rows, false, err
	}
	more, err := s.store.MemoryListAfter(ctx, tenantID, scope, scopeID, prefix, rows[len(rows)-1].Key, 1)
	if err != nil {
		return nil, false, err
	}
	return rows, len(more) > 0, nil
}
