package builtin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/denn-gubsky/loomcycle/internal/audit"
	"github.com/denn-gubsky/loomcycle/internal/auth"
	"github.com/denn-gubsky/loomcycle/internal/authz"
	"github.com/denn-gubsky/loomcycle/internal/config"
	"github.com/denn-gubsky/loomcycle/internal/lookup"
	memrank "github.com/denn-gubsky/loomcycle/internal/memory"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/fallback"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/inprocess"
	"github.com/denn-gubsky/loomcycle/internal/memory/backends/remote"
	"github.com/denn-gubsky/loomcycle/internal/netguard"
	"github.com/denn-gubsky/loomcycle/internal/providers"
	"github.com/denn-gubsky/loomcycle/internal/redact"
	"github.com/denn-gubsky/loomcycle/internal/sqlmem"
	"github.com/denn-gubsky/loomcycle/internal/store"
	"github.com/denn-gubsky/loomcycle/internal/tools"
)

// MemoryMaxValueBytes is the cap the server puts on one Memory value. 64 KiB
// is generous for a JSON document an agent would persist and refuses the
// obvious abuse of stashing a whole transcript in one row.
const MemoryMaxValueBytes = 64 << 10

// Memory is the v0.8.0 built-in tool that exposes persistent
// agent-scoped key/value storage to the model.
//
// Five operations, discriminated by the `op` field:
//
//	get     — read one entry by key
//	set     — write/overwrite one entry, optional TTL (seconds)
//	delete  — remove one entry; returns whether it existed
//	list    — enumerate keys with an optional prefix filter
//	incr    — atomic add over a JSON-number value (counter primitive)
//
// scope_id is RESOLVED SERVER-SIDE based on the agent's run context —
// the model picks the SCOPE (agent vs user); loomcycle picks the
// SCOPE_ID:
//
//   - scope=agent → yaml agent name from tools.AgentName(ctx)
//   - scope=user  → user_id from tools.RunIdentity(ctx)
//
// This split is non-negotiable: a model-supplied scope_id would let
// one user's agent run read another user's keys.
//
// Quota enforcement happens at write time (set / incr). The agent's
// per-yaml `memory_quota_bytes` overrides the global default; both
// land via tools.PolicyOf(ctx).Memory.
type Memory struct {
	// Store is the persistence backend. Required; nil disables the
	// tool entirely (every call returns an is_error tool_result with
	// a "Memory not configured" message — operators see one clear
	// failure rather than panics).
	Store store.Store

	// MaxValueBytes caps a single write's value size (the Set / Incr
	// payload; the server sets MemoryMaxValueBytes). 0 = no per-write cap.
	MaxValueBytes int

	// DefaultQuotaBytes is the per-(scope, scope_id) byte cap when
	// the agent yaml doesn't override it. 0 = no cap. Sourced from
	// LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES.
	DefaultQuotaBytes int

	// Embedder is the v0.9.0 Vector Memory provider. Nil = vector ops
	// refuse with ErrEmbedderNotConfigured ("set memory.embedder in
	// operator yaml"); the k/v ops continue to work unchanged.
	//
	// Wired into main.go at boot from cfg.Memory.Embedder. Late-bound
	// like Store so the Memory tool can be constructed before
	// embedder construction (the order matters when operators have
	// memory.embedder unset — we don't want a nil dereference in
	// boot ordering).
	Embedder providers.Embedder

	// Backend is the RFC I (MR-2) pluggability seam. The data ops
	// (get/set/delete/list/search) route through it instead of calling
	// Store directly, so MR-3's MemoryBackendDef can select a named
	// backend here. When nil, Execute lazily defaults it to the
	// in-process backend wrapping Store + Embedder — so a tool
	// constructed with only Store + Embedder set (as the tests and any
	// pre-MR-2 caller do) behaves identically. main.go sets this
	// explicitly post-store.
	//
	// Incr, quota math, and the reducer ops (merge/append_dedupe/
	// bounded_list) stay on Store directly — they are not part of the
	// six-op Backend surface (see internal/memory/backend.go).
	Backend memrank.Backend

	// Reranker serves an agent's opt-in `memory_rerank` (the operator's
	// memory.reranker). Set on EVERY in-process backend this tool builds, not just
	// the default one: an agent routed through a named in-process memory_backend
	// would otherwise report not_configured on a server that has a reranker. nil
	// when none is declared — main.go must never store a typed-nil here.
	Reranker memrank.Ranker
	// RerankSources is the operator's memory.reranker.sources, carried to every
	// in-process backend this tool builds with the reranker. nil = documents only.
	RerankSources []memrank.Source

	// Cfg is the operator config, used to resolve a per-agent
	// memory_backend NAME to its MemoryBackendDef via lookup.MemoryBackend
	// (RFC I MR-3b). Set in main.go (memoryTool.Cfg = cfg). When nil, the
	// per-agent routing path can't resolve named backends and every agent
	// falls back to the operator-default backend — the pre-MR-3b behavior.
	Cfg *config.Config

	// PeerCredentials resolves a "$cred:<name>" api_key_env on a remote
	// memory backend, in the backend def's owning tenant. Nil = such a
	// reference resolves to nothing, so the peer call fails.
	PeerCredentials *PeerCredentials

	// SqlMem is the RFC AA SQL Memory manager backing sql_query / sql_exec.
	// Nil = the SQL ops refuse with "SQL Memory is not enabled on this
	// server" (the subsystem is off by default; main.go sets it only when
	// storage.sqlmem_enabled). The k/v ops are unaffected.
	SqlMem *sqlmem.Manager

	// SqlAudit records one append-only event per sql_query / sql_exec
	// (WHO ran WHAT op against WHICH scope; the statement is redacted, or
	// omitted in metadata mode). Nil = SQL ops are not audited (best-effort:
	// an audit failure never blocks the SQL op).
	SqlAudit audit.Sink

	// SqlAuditMode is "full" (record the redacted statement) or "metadata"
	// (record op/scope/row counts only). Empty defaults to "full".
	SqlAuditMode string

	// DocumentFilters resolves the document filters a search or recall may carry
	// (under_paths, exclude_under_paths, document_ids, exclude_document_ids) — the
	// Document tool, which owns the structure they name. Read when a search runs,
	// never copied anywhere at build: boot assigns it before the Document tool's
	// own store and SQL Memory are bound. Nil: any document filter is refused.
	DocumentFilters memrank.DocumentFilterResolver

	// Redactor masks operator infra-secrets out of an audited SQL statement
	// before it is written (full mode only). Nil-safe — a nil Redactor
	// leaves the statement unchanged (the validator already blocks the
	// dangerous statement shapes; redaction is defence for incidental
	// secret-bearing literals in agent SQL).
	Redactor *redact.Redactor

	// docGuardChecked is the set of SQL scopes whose views, triggers, rules and
	// functions were found not to reach a document table (memory_sql_doc_guard.go).
	// It lives on the tool, beside the SqlMem it describes, so it cannot outlive it.
	docGuardChecked sync.Map

	// txnOpen is SqlMem.InTxn; a test replaces it to make a transaction open
	// between two reads.
	txnOpen func(txnID string) bool
}

// backend resolves the memrank.Backend the data ops route through,
// honoring the agent's per-run memory_backend NAME (RFC I MR-3b).
//
// The backend name comes from tools.PolicyOf(ctx).Memory.Backend — which is
// stamped from the operator-resolved agent config — and is NEVER
// model/tool input. Same trust posture as MemoryScopes: the model picks
// the scope, the operator picks the backend.
//
// Resolution:
//   - "" (no per-agent backend) → the operator-default backend. This is
//     the pre-MR-3b path and stays byte-identical: m.Backend if set, else
//     a lazily-constructed in-process backend wrapping Store + Embedder.
//   - a named backend → resolved via lookup.MemoryBackend (static
//     memory_backends yaml OR a dynamic MemoryBackendDef). A name that
//     resolves to nothing degrades to the operator-default backend with a
//     log: dynamic Defs may not exist at config-load time, so a missing
//     name must NOT fail — it falls back.
//
// kind dispatch on a resolved Def:
//   - "" / "inprocess" → fresh in-process backend (cheap, stateless).
//   - anything else → unknown kind; logs and falls back to in-process.
//     This is the DEGRADE PATH for a def persisted by an older build: the
//     external `mem9` kind was removed, so a stored kind:mem9 row now lands
//     here and serves from in-process rather than failing the agent's run.
func (m *Memory) backend(ctx context.Context) memrank.Backend {
	name := tools.PolicyOf(ctx).Memory.Backend
	if name == "" {
		return m.defaultBackend()
	}
	// RFC N: resolve under the run's tenant so a tenant-private backend
	// shadows the shared base; "" tenant collapses to static→shared exactly
	// as before.
	def, prov, ok := lookup.MemoryBackend(ctx, m.Store, m.Cfg, tools.RunIdentity(ctx).TenantID, name)
	if !ok {
		slog.WarnContext(ctx, "memory: memory_backend not found — using operator-default backend", "memory_backend", name)
		return m.defaultBackend()
	}
	switch def.Kind {
	case "", "inprocess":
		return m.newInprocess()
	case "remote":
		rb, err := m.newRemoteBackend(def, prov)
		if err != nil {
			// A misconfigured remote def must not fail the agent's run: log and
			// serve locally (same degrade posture as the unknown-kind arm).
			slog.WarnContext(ctx, "memory: memory_backend is misconfigured — using in-process fallback",
				"memory_backend", name, "kind", "remote", "err", err)
			return m.defaultBackend()
		}
		// fallback_on_error: inprocess wraps the remote so an unreachable peer
		// degrades to local memory per-op instead of failing the run.
		if def.FallbackOnError == "inprocess" {
			return fallback.New(rb, m.defaultBackend(), slog.Default())
		}
		return rb
	default:
		slog.WarnContext(ctx, "memory: memory_backend has unknown kind — using in-process fallback",
			"memory_backend", name, "kind", def.Kind)
		return m.defaultBackend()
	}
}

// remoteBackendTimeout bounds each proxied call to a peer instance.
const remoteBackendTimeout = 30 * time.Second

// newRemoteBackend builds a remote memory backend from a resolved def. The
// SSRF-guarded HTTP client and the credential resolver are supplied here (the
// remote package stays free of config/os coupling); the host floor
// and the private-host allowlist depend on who authored the def
// (requireDialablePeerHost, remotePeerPrivateHosts), and a "$cred:" credential
// resolves in the tenant the def was read in (peerKeyResolver).
func (m *Memory) newRemoteBackend(def config.MemoryBackend, prov lookup.Provenance) (memrank.Backend, error) {
	if err := requireDialablePeerHost(m.Cfg, def.Config.BaseURL, prov.Origin); err != nil {
		return nil, err
	}
	client := netguard.NewGuardedClient(remoteBackendTimeout, remotePeerPrivateHosts(m.Cfg, def.Config.BaseURL, prov.Origin))
	return remote.New(remote.Options{
		BaseURL:          def.Config.BaseURL,
		APIVersion:       def.Config.APIVersion,
		DefaultAPIKeyEnv: def.Config.APIKeyEnv,
		TenancyKind:      def.TenancyStrategy.Kind,
		EnvPattern:       def.TenancyStrategy.EnvPattern,
		KeyResolver:      peerKeyResolver(m.PeerCredentials, prov.TenantID, def.Config.BaseURL),
		HTTPClient:       client,
	})
}

// remotePeerPrivateHosts is the private-host allowlist for the guarded client
// of a remote memory backend or document source — the hosts it may reach even
// when they resolve to a private / loopback / link-local address.
//
// Both send an operator credential (api_key_env) to base_url, so the answer
// depends on who wrote base_url:
//   - an operator-declared def (yaml) gets its own host: the operator chose it,
//     and a sibling replica or tailnet peer on a private network is the normal
//     case.
//   - a runtime-authored def gets only the hosts the operator vouched for in
//     LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST (the list the HTTP tool and the MCP
//     client already honour). Its own host is NOT added: that would let whoever
//     authored the def aim the operator's credential at the metadata service
//     or any internal host just by naming it.
//
// Either way each redirect hop re-dials through the guard, so a peer cannot
// bounce the call to a private address outside this list.
func remotePeerPrivateHosts(cfg *config.Config, baseURL string, origin lookup.Origin) []string {
	if origin != lookup.OriginOperator {
		if cfg == nil {
			return nil
		}
		return cfg.Env.HTTPPrivateHostAllowlist
	}
	if u, err := url.Parse(baseURL); err == nil && u.Hostname() != "" {
		// Under cidr_only a peer named by host name is not vouched for by
		// that name (it would trust the name's DNS); it gets the operator's
		// CIDR list like any other dial.
		var policy netguard.Policy
		if cfg != nil {
			policy = cfg.Env.NetPolicy()
		}
		if entry, ok := policy.VouchEntryForHost(u.Hostname()); ok {
			return []string{entry}
		}
		return cfg.Env.HTTPPrivateHostAllowlist
	}
	return nil
}

// resolveCredentialEnv resolves an env-var NAME to its value, gated by the SAME
// allowlist the def validator uses — so a remote backend can never be pointed
// at one of loomcycle's own infrastructure secrets (e.g. LOOMCYCLE_AUTH_TOKEN),
// even if a def author named one. Returns only the env-var NAME in errors,
// never the value (the fallback wrapper logs these).
func resolveCredentialEnv(name string) (string, error) {
	if !config.EnvNameCredentialSafe(name) {
		return "", fmt.Errorf("api_key_env %q is not an allowed credential env var", name)
	}
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("api_key_env %q is not set", name)
	}
	return v, nil
}

// memoryLayer resolves the MemoryLayer capability for the agent's configured
// backend (RFC K). It returns (layer, true) when the resolved backend
// implements the add/recall memory-layer paradigm, or (nil, false) when it
// does not. The caller (execAdd/execRecall) turns false into the typed
// capability_unsupported refusal — a fail-closed refusal, never a silent
// no-op that would drop the caller's messages.
//
// It reuses backend(ctx) so backend selection (the per-agent memory_backend
// Def, the unknown-kind degradation) stays in one place — the memory-layer
// view is just a capability probe over the same resolved backend. A wrapped
// backend is treated as a layer only if the WRAPPER surfaces the capability,
// so a wrapper that cannot honor a semantic add/recall degrades to "no
// layer" rather than silently routing them at a KV store.
func (m *Memory) memoryLayer(ctx context.Context) (memrank.MemoryLayer, bool) {
	return memrank.AsMemoryLayer(m.backend(ctx))
}

// defaultBackend returns the operator-default backend: the explicitly-set
// m.Backend if present, else a lazily-constructed in-process backend
// wrapping Store + Embedder. Constructed per-call so a late-bound Embedder
// is always reflected; the in-process backend is a thin stateless wrapper
// so this is cheap. This is the pre-MR-3b behavior, preserved verbatim.
func (m *Memory) defaultBackend() memrank.Backend {
	if m.Backend != nil {
		return m.Backend
	}
	return m.newInprocess()
}

// newInprocess builds an in-process backend over this tool's store, embedder
// and reranker.
func (m *Memory) newInprocess() *inprocess.Backend {
	b := inprocess.New(m.Store, m.Embedder)
	if m.Reranker != nil {
		b.SetRanker(m.Reranker)
		b.SetRerankSources(m.RerankSources)
	}
	return b
}

const memoryDescription = `Persistent storage scoped to this agent, the end-user, or the tenant. ` +
	`Survives across runs and sessions. Use for: counters, summaries, voice/preferences, ` +
	`learned facts, notes for your future self. ` +
	`Key/value operations: get, set, delete, list, incr, search, merge, append_dedupe, bounded_list, restore. ` +
	`A set over a value or a delete keeps the value it replaced as the key's ONE previous value, until the operator's window for deleted data ends: get with previous=true reads it, and restore swaps it back (the replaced value becomes the previous one, so a restore can be undone). restore from a run needs the agent's restore_scopes for that scope. Document bodies keep none: they follow their chunk. ` +
	`Scope is "agent" (this agent's keyspace, shared across users), "user" (this end-user's keyspace, shared across agents) or "tenant" (shared by every user and agent in the tenant, when granted). ` +
	`Values are JSON. Optional TTL is in seconds. ` +
	`Pass embed=true with embed_text on set to enable semantic search; use op=search with query to find rows by similarity. ` +
	`merge / append_dedupe / bounded_list are atomic reducers — use them instead of get-modify-set when concurrent updates are possible. ` +
	`add / recall: add ingests conversation messages for durable memory — on the default backend it enqueues them for background consolidation and returns status "pending" (a scheduled consolidator later distils durable facts); recall is a natural-language semantic search over stored memories and needs an embedder + a vector-capable store (otherwise it returns vector_unsupported / embedder_not_configured). A backend that is not memory-layer-capable returns capability_unsupported. Unlike set/get, add does not store value-at-key and is async — do not assume read-after-write. search / recall accept a "when" object to narrow by WHEN something was said (see the schema; give a generous window, because a remark usually follows the event it describes), and set accepts "observed_at" to date a row so "when" can find it. recall returns {"memories": [{id, memory, score, kind}]}: each item is something REMEMBERED, not something established — a "note" is a remark an agent recorded, only a "fact" has been distilled and reconciled by a consolidator. A remembered remark often carries the time it was SAID (e.g. a leading timestamp); when it refers to "yesterday" or "last week", the event happened relative to that time and is not the timestamp itself. ` +
	`placement: answers WHICH SCOPE a batch of facts belongs in, and writes nothing. Pass items:[{type,subject}] plus the scope you were going to use; each answer carries the scope to write, whether that differs from yours, and why. The scope comes from the operator's per-type declaration on the tenant ontology, never from you — an undeclared type, an unknown one, a subject that names the run's own user, a subject typed inconsistently, or a scope this agent is not granted all answer with the scope you passed in. A TENANT answer needs the tenant grant on BOTH memory_scopes and sql_scopes, because a fact's chunk mirror is a Document write — with only one of them you get your own scope back and the reason says which is missing. Ask ONCE per batch before writing: a fact stored in more than one place must have both halves in the same scope. ` +
	`SQL Memory (a DISTINCT capability of this tool, gated separately by the agent's sql_scopes — having Memory alone does NOT grant it): sql_query runs a read-only SELECT and sql_exec runs a single DDL/DML statement (CREATE/INSERT/UPDATE/DELETE) against a per-scope SQL database SEPARATE from the key/value memory above. Pass statement (one statement, no ATTACH/PRAGMA/load_extension/multiple statements) and optional positional args for placeholders: ? on the SQLite tier, $1, $2, … on the PostgreSQL tier (? is a syntax error there; on a syntax error near , or ) switch to $1). scope selects the database: agent (this agent, durable), user (this end-user, durable), run (ephemeral, dropped when the run ends), or tenant (shared across the tenant; needs the tenant grant). For atomic multi-step writes, sql_begin opens a transaction for the scope, subsequent sql_exec/sql_query run on it, and sql_commit / sql_rollback finish it (it auto-rolls-back if the run ends or it is abandoned). A second sql_begin while one is open NESTS a savepoint — sql_commit/sql_rollback then affect the innermost level (the outer transaction continues on rollback); each result reports the current depth (0 = closed). Requires sql_scopes on the agent AND the server-side subsystem enabled.`

const memoryInputSchema = `{
  "type": "object",
  "properties": {
    "op":         {"type": "string", "enum": ["get","set","delete","list","incr","search","merge","append_dedupe","bounded_list","restore","add","recall","placement","sql_query","sql_exec","sql_begin","sql_commit","sql_rollback","cursor_get","cursor_scan","cursor_lease","cursor_advance","cursor_release","supersede","pending_drain","pending_ack"], "description": "Which operation to perform. Families: key/value (get,set,delete,list,incr,merge,append_dedupe,bounded_list,search,restore); memory-layer (add,recall — add enqueues for background consolidation, recall needs the vector stack); SQL (sql_query,sql_exec,sql_begin,sql_commit,sql_rollback — a per-scope SQL database, gated separately by sql_scopes); consolidation (cursor_get,cursor_scan,cursor_lease,cursor_advance,cursor_release,supersede,pending_drain,pending_ack — background memory consolidation, gated separately by a dedicated grant)."},
    "scope":      {"type": "string", "enum": ["agent","user","tenant","run"], "description": "Which keyspace/database. ONE scope per call, and a call reads ONLY the scope you name: a user-scope search or recall does NOT see tenant knowledge, and a tenant-scope one does not see the user's. To consult both, make TWO calls and merge the results by score — that recovers exactly what one combined query would have returned. The one exception is documents: documents_scope adds another scope's documents to the same call. agent: this agent's (cross-run, cross-user). user: this end-user's (cross-agent). tenant: knowledge shared across the tenant — the place for what is true of the whole organisation rather than of one person, read by every user and agent, and never included in a user-scope recall. run: ephemeral per-run, dropped at run end — SQL ops only."},
    "key":        {"type": "string", "description": "The entry's key. Required for get / set / delete / incr / merge / append_dedupe / bounded_list / restore."},
    "previous":   {"type": "boolean", "description": "get-only: read the key's ONE previous value — what it held before its last set or delete — instead of the current one, without restoring it. Answers value null when there is none (never written over, past the operator's window, or past the key's own expiry); deleted true when a delete set it aside."},
    "path":       {"type": "string", "description": "set: also name this entry in the Path tree at this absolute path (e.g. /prefs/voice), in the same scope. get: read the entry by that path instead of by key."},
    "value":      {"description": "The value itself, placed in the call as it is: a string, number, boolean, list or object. Text is a plain string (\"value\": \"Helix\" stores Helix) — do not add quotes inside it, or they are stored too. Required for set / merge / append_dedupe / bounded_list. For merge: a JSON object whose fields overlay the existing object. For append_dedupe / bounded_list: the item to append."},
    "delta":      {"type": "integer", "description": "Increment delta for incr (default 1, may be negative)."},
    "ttl":        {"type": "integer", "description": "Optional time-to-live in seconds. Applies to write ops; 0 means no expiry (or keep existing on update)."},
    "prefix":     {"type": "string", "description": "Optional key prefix filter for list / search."},
    "items":      {"type": "array", "items": {"type": "object", "properties": {"type": {"type": "string"}, "subject": {"type": "string"}}, "required": ["type","subject"]}, "description": "placement: the {type, subject} pairs you are about to store. Ask once for the whole batch — one ontology read serves all of them."},
    "sources":    {"type": "array", "items": {"type": "string", "enum": ["facts","notes","documents","traces"]}, "description": "search / recall: which kinds of remembered thing to return. \"facts\" = memory a consolidator distilled; \"notes\" = memory an agent wrote directly; \"documents\" = Document chunk bodies, which share the memory keyspace; \"traces\" = raw conversation turns the rest were derived FROM, for when you need what was actually SAID rather than what is known. recall defaults to facts+notes (document prose is not something you were told); search defaults to everything EXCEPT traces. Each result carries a matching \"kind\". Traces must be asked for ALONE — they answer a different question and a combined query ranks a turn against the fact extracted from it. Mixing documents with only ONE of facts/notes is refused — use [facts], [notes], [facts,notes], [documents], [traces], or the first three together. Use this instead of guessing key prefixes."},
    "limit":      {"type": "integer", "description": "list: max entries returned (default 100). bounded_list: keep the N most recent items (required, >= 1). cursor_scan: max chats returned in one page (default 10, max 50)."},
    "embed":      {"type": "boolean", "description": "v0.9.0 set-only: when true, also generates and stores an embedding so this row is reachable via op=search."},
    "embed_text": {"type": "string", "description": "v0.9.0 set-only: the text to embed when embed=true. Defaults to the JSON-stringified value when omitted."},
    "query":      {"type": "string", "description": "v0.9.0 search-only: the text to embed and use as the similarity query."},
    "under_paths":          {"type": "array", "items": {"type": "string"}, "description": "search / recall (any scope; on tenant the agent needs sql_scopes [tenant] as well as memory_scopes [tenant], as for a tenant document): return only the document chunks of documents named at or under ANY of these Path-tree paths, in this scope's own tree. Narrows DOCUMENTS only — facts and notes the same search returns are unaffected — and is applied before ranking, so the best document matches come from that part of the tree. Needs a search that can return documents (no sources, or sources including documents); recall must ask for documents explicitly. The response carries a filter block saying what the paths resolved to — matched_documents 0 means the path names nothing here, not that nothing relevant was found."},
    "exclude_under_paths":  {"type": "array", "items": {"type": "string"}, "description": "search / recall: never return the document chunks of documents named at or under these Path-tree paths (e.g. reports this agent or another wrote, so its own output is not recalled as evidence). Documents only, as under_paths."},
    "document_ids":         {"type": "array", "items": {"type": "string"}, "description": "search / recall: return only the document chunks of these documents. Documents only, as under_paths."},
    "exclude_document_ids": {"type": "array", "items": {"type": "string"}, "description": "search / recall: never return the document chunks of these documents. Documents only, as under_paths. For chunk-level filters (type, status, tags, a validity instant) use the Document tool's search."},
    "documents_scope":      {"type": "string", "enum": ["agent","user","tenant"], "description": "search / recall: ALSO search the documents of this scope in the same call — for example your own notes in scope user and the shared reference documents in scope tenant. The results of both are ranked together into one list, cut by one top_k, and each result then says which scope it came from (scope). Only documents are taken from this scope; facts and notes still come from scope alone. under_paths, exclude_under_paths, document_ids and exclude_document_ids then apply to this scope's documents, and the filter block names it. It needs the same grants as searching that scope's documents with the Document tool, plus that scope in memory_scopes; without them the whole call is refused. Set equal to scope, it is the same as adding documents to sources."},
    "top_k":      {"type": "integer", "description": "v0.9.0 search-only: max results (default 10, max 50)."},
    "rank":       {"type": "object", "description": "search-only hybrid ranking weights. Omit for pure semantic (default). Properties: semantic_weight, recency_weight, recency_half_life_hours, source_weight, frequency_weight (source/frequency reserved — contribute 0 today).", "properties": {"semantic_weight": {"type": "number"}, "recency_weight": {"type": "number"}, "recency_half_life_hours": {"type": "number"}, "source_weight": {"type": "number"}, "frequency_weight": {"type": "number"}}},
    "dedup":      {"type": "object", "description": "search-only near-duplicate collapse. Omit (or enabled=false) for no dedup (default). Drops a result whose embedding cosine similarity to a higher-ranked kept result is >= threshold. Properties: enabled (bool), threshold (number, cosine-similarity floor, default 0.92), mode (\"drop\" default | \"merge\" | \"keep\").", "properties": {"enabled": {"type": "boolean"}, "threshold": {"type": "number"}, "mode": {"type": "string", "enum": ["drop","merge","keep"]}}},
    "messages":   {"type": "array", "description": "add-only: conversation turns to ingest. Each item is {role, content}.", "items": {"type": "object", "properties": {"role": {"type": "string", "enum": ["user","assistant","system"]}, "content": {"type": "string"}}, "required": ["role","content"]}},
    "infer":      {"type": "boolean", "description": "add-only: when true (default) the messages are handed to the memory layer for consolidation into durable facts (on the default backend, enqueued for a background consolidator); false stores them verbatim as one row."},
    "metadata":   {"type": "object", "description": "add-only: opaque key/value context attached to the ingestion.", "additionalProperties": {"type": "string"}},
    "threshold":  {"type": "number", "description": "recall-only: 0..1 relevance floor for returned facts (0 = backend default)."},
    "when":       {"type": "object", "description": "search / recall: narrow by WHEN the remembered thing was said, not when it was stored. Properties: from / to (RFC3339 bounds, either may be omitted), slack (how far outside the window still counts, default \"3d\"), missing (\"prefer\" default = undated rows still returned but ranked below in-window ones; \"require\" = undated rows dropped). Give a GENEROUS window: a remark about an event is usually made a day or more AFTER it, so an exact-day window typically misses the row that answers the question. \"require\" with a tight window is how you get nothing back from a store that holds the answer. as_of instead asks a DIFFERENT question — not when something was said but what was TRUE at that instant, matching the valid_at/invalid_at interval; the two compose. Resolve phrases like \"last October\" to explicit timestamps yourself — this takes instants, not prose.", "properties": {"from": {"type": "string"}, "to": {"type": "string"}, "slack": {"type": "string"}, "missing": {"type": "string", "enum": ["prefer","require"]}, "as_of": {"type": "string"}}},
    "observed_at": {"type": "string", "description": "set-only: RFC3339 time the remembered thing was SAID or happened, as distinct from now (when it is being stored). Set it when you are recording something dated — a message, an event, an excerpt — so it can later be found by \"when\". Omit when you do not know: an undated row is honest, a guessed date silently hides the row from the window it truly belongs in."},
    "valid_at":   {"type": "string", "description": "set-only: RFC3339 time the thing became TRUE in the world, as distinct from when it was said. \"Yesterday I met them in Boston\", said on the 4th, is observed_at the 4th and valid_at the 3rd — and the 3rd is what a later question about it asks. Pair with as_of to ask \"what was true then\"."},
    "invalid_at": {"type": "string", "description": "set-only: RFC3339 time the thing STOPPED being true. Omit for something still true; the interval is half-open [valid_at, invalid_at). This is how a superseded fact stops applying without being deleted."},
    "statement":  {"type": "string", "description": "sql_query / sql_exec: ONE SQL statement. sql_query is read-only (SELECT / WITH … SELECT); sql_exec is DDL/DML (CREATE/INSERT/UPDATE/DELETE/etc.). ATTACH, PRAGMA, load_extension, an inline BEGIN/COMMIT (use sql_begin / sql_commit / sql_rollback), and multiple statements are refused."},
    "args":       {"type": "array", "description": "sql_query / sql_exec: positional bind parameters for placeholders (? on SQLite, $1, $2, … on PostgreSQL). An element of the form {\"$embed\": \"text\"} is replaced server-side by the embedding of that text as a pgvector value (reference it with a ::vector cast, e.g. ... ORDER BY embedding <=> $1::vector); requires the postgres tier with pgvector + a configured embedder.", "items": {}},
    "timeout_ms": {"type": "integer", "description": "sql_query / sql_exec: reserved — the server-configured statement timeout is authoritative in this version."},
    "lease_ttl_ms":  {"type": "integer", "description": "cursor_lease: how long to hold the consolidation lease, in milliseconds (0 = default; clamped to a maximum). The lease auto-expires so a crashed consolidator never wedges a target."},
    "completed_at":  {"type": "string", "description": "cursor_advance: the watermark timestamp (RFC3339), copied verbatim from the cursor_scan row you consolidated. With session_id it forms the composite watermark; the watermark only ever moves forward, and the server refuses a timestamp that does not match that chat's real finish time."},
    "session_id":    {"type": "string", "description": "cursor_advance: the watermark session id, copied verbatim from the same cursor_scan row as completed_at (required — the pair travels together). Must be a real, finished chat belonging to this memory target."},
    "ids":           {"type": "array", "description": "pending_ack: the pending-row ids to mark drained (as returned by pending_drain).", "items": {"type": "string"}},
    "provenance":    {"type": "object", "description": "set-only: where this fact came from, recorded alongside the row. class is a short label for the kind of fact (e.g. preference, fact, decision, correction); source_session_id / source_run_id name the chat and run it was distilled from (relay them from pending_drain or the transcript you read). Descriptive only — it never changes what the write can reach. The writer identity is stamped server-side.", "properties": {"class": {"type": "string"}, "source_session_id": {"type": "string"}, "source_run_id": {"type": "string"}}, "additionalProperties": false},
    "superseded_by": {"type": "string", "description": "supersede-only: the natural key of the fact that REPLACES the one being retired. Pass it when this is a correction and the graph will record which fact replaced which; omit it when the row is merely displaced (rewritten under the same key elsewhere), so no replacement is asserted. A key that resolves to nothing is ignored and the retirement still happens."},
    "from_pending":  {"type": "string", "description": "set-only: the id of a pending item you drained, so this fact records what produced it. Pass the id and the server fills in the origin and source ids from that row — you cannot set those yourself. Unknown or unowned ids are ignored and the write still succeeds. Prefer this over filling source_session_id / source_run_id by hand when the fact came from a drained item."},
    "include_turns": {"type": "boolean", "description": "recall-only: attach the conversation TURN each fact was distilled from, not just the one-sentence span (default FALSE). A distilled fact is tenseless — \"Caroline went to a support group\" — while its turn opens with its own timestamp and keeps the specifics the summary dropped. Use it when questions turn on WHEN or on exact wording; it makes the response materially larger, which is why it is off by default."},
    "include_source": {"type": "boolean", "description": "recall-only: include the verbatim source span each fact was distilled from, plus source_run_id — the run it came from, which History can resolve to the whole conversation (default TRUE). The span carries the original wording and its own leading timestamp, so a fact whose summary dropped \"last week\" is still datable through it; the run id is where to go when one sentence is not enough. Pass false for a smaller payload."},
    "include_provenance": {"type": "boolean", "description": "get-only: also return where the fact came from, and whether that origin is still readable (origin_available). A false origin_available means the chat has since been deleted — the fact is still valid, you just cannot go re-read its source."}
  },
  "required": ["op","scope"],
  "additionalProperties": false
}`

// memoryPlacementItem is one thing the caller is about to record. Type and subject
// travel together — a type with no subject names nothing, and the ontology governs
// subjects, not sentences.
type memoryPlacementItem struct {
	Type    string `json:"type"`
	Subject string `json:"subject"`
}

type memoryInput struct {
	Op    string `json:"op"`
	Scope string `json:"scope"`
	Key   string `json:"key,omitempty"`
	// Path (RFC AL) optionally registers/addresses this entry in the Path
	// tree. On `set`, a memory_entry dirent is registered at this path; on
	// `get`, the path resolves to the entry's key (an alternative to `key`).
	// Same (scope, scope_id) as the entry; tenant from the run identity.
	Path string `json:"path,omitempty"`
	// Items is the `placement` batch: the {type, subject} pairs a writer is about to
	// store, asked about together so one ontology read serves the whole pass.
	Items  []memoryPlacementItem `json:"items,omitempty"`
	Value  json.RawMessage       `json:"value,omitempty"`
	Delta  *int64                `json:"delta,omitempty"`
	TTL    int64                 `json:"ttl,omitempty"`
	Prefix string                `json:"prefix,omitempty"`
	// Sources selects WHICH KINDS of remembered thing search/recall may return
	// (RFC BW): "facts" (the agent's own memory) and/or "documents" (Document chunk
	// bodies, which share the memory keyspace). It is the named alternative to making
	// a caller know the reserved doc.chunk: prefix.
	Sources   []string `json:"sources,omitempty"`
	Limit     int      `json:"limit,omitempty"`
	Embed     bool     `json:"embed,omitempty"`      // v0.9.0
	EmbedText string   `json:"embed_text,omitempty"` // v0.9.0
	Query     string   `json:"query,omitempty"`      // v0.9.0
	TopK      int      `json:"top_k,omitempty"`      // v0.9.0

	// UnderPaths … ExcludeDocumentIDs aim a search / recall at part of the
	// scope's documents (memory_document_filter.go). They narrow only document
	// rows; facts and notes a mixed search returns pass them untouched.
	UnderPaths         []string `json:"under_paths,omitempty"`
	ExcludeUnderPaths  []string `json:"exclude_under_paths,omitempty"`
	DocumentIDs        []string `json:"document_ids,omitempty"`
	ExcludeDocumentIDs []string `json:"exclude_document_ids,omitempty"`
	// DocumentsScope adds the documents of another scope to a search / recall,
	// ranked with the call's own results (memory_documents_scope.go). When set,
	// the document filters above aim at that scope.
	DocumentsScope string `json:"documents_scope,omitempty"`

	// Rank is the RFC I hybrid-ranking weight block for `search`. Nil =
	// pure semantic (today's behavior). See memrank.RankConfig.
	Rank *memrank.RankConfig `json:"rank,omitempty"`
	// Dedup is the RFC I (MR-5) search-time dedup block for `search`. Nil =
	// dedup disabled (today's behavior, zero regression). See
	// memrank.DedupConfig.
	Dedup *memrank.DedupConfig `json:"dedup,omitempty"`

	// Messages is the RFC K `add` payload — conversation turns the
	// memory-layer backend ingests (and optionally LLM-extracts into facts).
	Messages []memrank.LayerMessage `json:"messages,omitempty"`
	// Infer controls server-side fact extraction on `add` (RFC K). Pointer
	// so an omitted value defaults to true (the memory-layer paradigm) while
	// `false` opts into verbatim storage. Nil = default-true.
	Infer *bool `json:"infer,omitempty"`
	// Metadata is opaque context attached to an `add` ingestion (RFC K).
	Metadata map[string]string `json:"metadata,omitempty"`
	// Threshold is the 0..1 relevance floor for `recall` (RFC K). 0 = the
	// backend's default.
	Threshold float64 `json:"threshold,omitempty"`
	// When is the RFC CL observed-time predicate on search / recall; ObservedAt
	// dates a row on set. Both are pointers/strings so "absent" stays distinct from
	// "explicitly empty".
	When       *memrank.WhenInput `json:"when,omitempty"`
	ObservedAt string             `json:"observed_at,omitempty"`
	ValidAt    string             `json:"valid_at,omitempty"`
	InvalidAt  string             `json:"invalid_at,omitempty"`

	// --- RFC AA SQL Memory (sql_query / sql_exec) ---
	// Statement is the single SQL statement to run (validated by the
	// Go-layer security floor before it reaches the driver).
	Statement string `json:"statement,omitempty"`
	// Args are positional bind parameters for `?` placeholders in Statement.
	Args []any `json:"args,omitempty"`
	// TimeoutMs is a per-call statement timeout request. RESERVED in Phase 1:
	// the operator-configured storage.sqlmem_statement_timeout_ms is
	// authoritative (a per-call override that could only ever tighten, never
	// widen, is a Phase-2 refinement). Accepted so the wire shape is stable.
	TimeoutMs int `json:"timeout_ms,omitempty"`

	// --- RFC BL P2 consolidation control ops ---
	// LeaseTTLMs is the cursor_lease hold duration in milliseconds. 0 = the
	// default; clamped to a maximum. The lease auto-expires so a crashed
	// consolidator never wedges a target.
	LeaseTTLMs int64 `json:"lease_ttl_ms,omitempty"`
	// CompletedAt is the cursor_advance watermark timestamp (RFC3339). Paired
	// with SessionID as the composite watermark.
	CompletedAt string `json:"completed_at,omitempty"`
	// SessionID is the cursor_advance watermark session id (composite tie-break).
	SessionID string `json:"session_id,omitempty"`
	// IDs are the pending_ack row ids (returned earlier by pending_drain).
	IDs []string `json:"ids,omitempty"`
	// Provenance is the RFC BL "where did this fact come from" block on `set`.
	// Only class / source_session_id / source_run_id are model-supplied; the
	// origin is stamped server-side (see provenanceForSet).
	Provenance *memoryProvenanceInput `json:"provenance,omitempty"`
	// FromPending attributes this write to a pending-queue row the caller
	// drained (RFC BL P3). The model supplies a POINTER; the server supplies the
	// VALUES — origin, source_session_id and source_run_id are read off that row,
	// which is why `origin` can stay unforgeable while still recording that a
	// fact came from a compaction flush rather than a scheduled pass.
	//
	// The id is resolved within the caller's own (tenant, scope, scope_id), so an
	// unowned row is not found. A miss is IGNORED, not refused: a stale reference
	// must not fail an otherwise-correct write, and refusing would turn the field
	// into a probe for which ids exist. It grants nothing — the caller was
	// already authorized to write this key.
	FromPending string `json:"from_pending,omitempty"`
	// SupersededBy names the fact that REPLACES the one being superseded, by its
	// natural key. Optional, and the two absences mean different things: with it,
	// the retirement is a correction and the graph records which fact replaced
	// which; without it, the row is merely displaced (rewritten under the same key
	// in another scope), so the pointer is the key itself and no replacement edge
	// is asserted.
	SupersededBy string `json:"superseded_by,omitempty"`
	// IncludeProvenance asks `get` to also return where the fact came from, plus
	// whether that origin is still inspectable (RFC BL P3). Opt-in: it costs a
	// second read, and the default output stays byte-identical.
	IncludeProvenance bool `json:"include_provenance,omitempty"`
	// Previous asks `get` for the key's one previous value (RFC HW §3.5).
	Previous bool `json:"previous,omitempty"`

	// IncludeSource is a POINTER so absent and false are distinguishable: absent
	// means "default", which is ON, and an explicit false is a caller opting out of
	// the payload. A plain bool would make every caller that never heard of the
	// field opt out silently.
	IncludeSource *bool `json:"include_source,omitempty"`
	// IncludeTurns attaches the conversation turn each fact was distilled from
	// (RFC DF). A plain bool, not a pointer: absent and false mean the same thing,
	// because the default is OFF and there is no third state to distinguish.
	IncludeTurns bool `json:"include_turns,omitempty"`
}

// memoryProvenanceInput is the model-supplied half of store.MemoryProvenance.
// `origin` is deliberately ABSENT: it names the writer, so accepting it from
// the model would let any agent label its own writes as consolidator output and
// poison the "facts a machine distilled" filter. The server stamps it instead.
type memoryProvenanceInput struct {
	Class           string `json:"class,omitempty"`
	SourceSessionID string `json:"source_session_id,omitempty"`
	SourceRunID     string `json:"source_run_id,omitempty"`
}

const (
	// memoryOriginConsolidator is the server-stamped origin for a write made by
	// a run holding the consolidation grant — a background consolidation pass.
	memoryOriginConsolidator = "consolidator"
	// maxProvenanceFieldBytes bounds each model-supplied provenance field. They
	// are descriptive columns, never an authz input, so the only real risk is an
	// unbounded string bloating the row — clamp rather than refuse the write.
	maxProvenanceFieldBytes = 128
)

// provenanceForSet builds the row's provenance from the model's block plus the
// SERVER's view of who is writing. A run holding the consolidation grant is a
// consolidation pass, so its writes are stamped origin=consolidator; an
// ordinary agent's `set` gets no origin and (absent a provenance block) writes
// exactly the columns it wrote before this existed.
//
// The stamp requires an actual RUN, not just the grant. The operator planes (MCP
// operatorCtx, HTTP substrate-admin, gRPC substrate) hand out
// Consolidation: true alongside their wildcard memory scopes, and those contexts
// carry no run id — so a plain `Memory op=set` from any authenticated MCP session
// would otherwise land origin=consolidator with nothing having distilled it,
// hollowing out the one thing the column is for: a trustworthy filter for facts a
// machine distilled from a transcript.
func provenanceForSet(ctx context.Context, in memoryInput) store.MemoryProvenance {
	var prov store.MemoryProvenance
	if in.Provenance != nil {
		prov.Class = clampField(in.Provenance.Class)
		prov.SourceSessionID = clampField(in.Provenance.SourceSessionID)
		prov.SourceRunID = clampField(in.Provenance.SourceRunID)
	}
	if tools.RunID(ctx) != "" && tools.PolicyOf(ctx).Memory.Consolidation {
		prov.Origin = memoryOriginConsolidator
	}
	return prov
}

// resolveFromPending overlays server-authoritative provenance from the pending
// row `in.FromPending` names (RFC BL P3), leaving `prov` untouched when the field
// is absent or the row is not visible to this caller.
//
// The lookup's (tenant, scope, scopeID) tuple is the authorization check, so a
// foreign row is simply not found. A miss returns prov UNCHANGED and no error:
// the write is legal either way, and distinguishing "no such row" from "not
// yours" would leak which ids exist.
//
// What it overrides and what it does not: the pending row's origin and source ids
// WIN over the model's block, because that is the whole point — a server-recorded
// producer beats a model-asserted one. Class is untouched; it is the model's
// judgement about the fact, not a fact about where the fact came from.
func (m *Memory) resolveFromPending(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput, prov store.MemoryProvenance) store.MemoryProvenance {
	if in.FromPending == "" || m.Store == nil {
		return prov
	}
	ident := tools.RunIdentity(ctx)
	row, err := m.Store.MemoryPendingGet(ctx, ident.TenantID, scope, scopeID, in.FromPending)
	if err != nil && ident.UserID != "" && !(scope == store.MemoryScopeUser && scopeID == ident.UserID) {
		// THE WRITE MAY HAVE BEEN PLACED SOMEWHERE OTHER THAN IT WAS DRAINED FROM.
		//
		// A consolidation pass drains the queue in the user scope and, when the tenant
		// ontology declares the fact's type shared, writes the fact to the TENANT scope.
		// The pending row is still in the user scope, so the primary lookup misses — and
		// because a miss is silent by design, the fact landed in the shared plane with NO
		// server-stamped origin and NO source_session_id. That second field is what the
		// erasure report uses to surface a placed fact as residue for the subject who
		// produced it, so losing it means an erasure cannot see the fact at all.
		//
		// NOT AN AUTHORIZATION WIDENING. The fallback tuple is built from the run's OWN
		// identity — server-derived, never caller-supplied — so this reads the caller's
		// own pending row and nothing else. The (tenant, scope, scopeID) tuple is still
		// the check; there is simply a second tuple that is equally the caller's.
		row, err = m.Store.MemoryPendingGet(ctx, ident.TenantID, store.MemoryScopeUser, ident.UserID, in.FromPending)
	}
	if err != nil {
		return prov
	}
	if row.Origin != "" {
		prov.Origin = row.Origin
	}
	if row.SourceSessionID != "" {
		prov.SourceSessionID = row.SourceSessionID
	}
	if row.SourceRunID != "" {
		prov.SourceRunID = row.SourceRunID
	}
	return prov
}

// clampField trims a model-supplied provenance field to the column budget.
func clampField(v string) string {
	if len(v) > maxProvenanceFieldBytes {
		return v[:maxProvenanceFieldBytes]
	}
	return v
}

// memoryReadOnlyScope refuses a write op to a scope the run may read but not
// write (the access rules of the user who started it). Every write into
// Memory asks it — the tool's own ops and a data reference's `to` (Crypto,
// Calc) — before the scope is resolved.
func memoryReadOnlyScope(ctx context.Context, op, scope string) (tools.Result, bool) {
	pol := tools.PolicyOf(ctx)
	readOnly := pol.Memory.ReadOnlyScopes
	if strings.HasPrefix(op, "sql_") {
		readOnly = pol.SqlMem.ReadOnlyScopes
	}
	if contains(readOnly, scope) {
		res := errPermission(fmt.Sprintf("Memory tool: scope %q is read-only for this run — the access rules of the user who started it do not allow writing it, so op %s is refused", scope, op),
			"Read from this scope only, or write to a scope this run may write; an operator can change the user's access rules.")
		if strings.HasPrefix(op, "sql_") {
			res.Error.Code = SQLCodeReadOnly // RFC HN §3.5, on the MCP structured error
		}
		return res, true
	}
	return tools.Result{}, false
}

// Name implements tools.Tool.
func (m *Memory) Name() string { return "Memory" }

// UsageHint implements tools.HintedTool — surfaced by Context op=guide.
func (m *Memory) UsageHint() string {
	return "add is ASYNCHRONOUS — a later recall may not see it yet; recall/get/list read, add/set/delete write. Pass op + scope on every call."
}

// Description implements tools.Tool.
func (m *Memory) Description() string { return memoryDescription }

// InputSchema implements tools.Tool.
func (m *Memory) InputSchema() json.RawMessage { return json.RawMessage(memoryInputSchema) }

// Execute implements tools.Tool. The full request → result mapping
// lives here; helpers below normalise scope/scope_id and surface
// errors as model-readable tool_results.
func (m *Memory) Execute(ctx context.Context, raw json.RawMessage) (tools.Result, error) {
	if m.Store == nil {
		return errBusiness("Memory tool: not configured (no Store backend — remove Memory from the agent's tools)",
			"Memory is unavailable on this server; continue without it."), nil
	}
	var in memoryInput
	if err := json.Unmarshal(raw, &in); err != nil {
		return errValidation(fmt.Sprintf("invalid input JSON: %s", err),
			"Send the arguments as one JSON object matching the tool's input schema."), nil
	}

	// A no_delete mode (tool_modes) holds here too, not only at the run's
	// dispatcher, as Document's does. Before anything runs.
	if refused := memoryModeRefusal(ctx, in); refused != nil {
		return *refused, nil
	}
	// RFC AA SQL Memory ops resolve scope through resolveSqlScope (their own
	// {agent,user,run} gate keyed off SqlMemPolicy), NOT the k/v resolveScope
	// — which is gated on memory_scopes and rejects `run`. Dispatch them
	// before the k/v scope resolution so a SQL op never trips the k/v gate.
	if memoryWriteOps[in.Op] {
		if res, refused := memoryReadOnlyScope(ctx, in.Op, in.Scope); refused {
			return res, nil
		}
	}
	switch in.Op {
	case "sql_query":
		return m.execSqlQuery(ctx, in)
	case "sql_exec":
		return m.execSqlExec(ctx, in)
	case "sql_begin":
		return m.execSqlBegin(ctx, in)
	case "sql_commit":
		return m.execSqlTxnFinish(ctx, in, true)
	case "sql_rollback":
		return m.execSqlTxnFinish(ctx, in, false)
	}

	scope, scopeID, err := m.resolveScope(ctx, in.Scope)
	if err != nil {
		return memErr(err.Error(), err), nil
	}

	switch in.Op {
	case "get":
		return m.execGet(ctx, scope, scopeID, in)
	case "set":
		return m.execSet(ctx, scope, scopeID, in)
	case "delete":
		return m.execDelete(ctx, scope, scopeID, in)
	case "restore":
		return m.execRestore(ctx, scope, scopeID, in)
	case "list":
		return m.execList(ctx, scope, scopeID, in)
	case "incr":
		return m.execIncr(ctx, scope, scopeID, in)
	case "search":
		return m.execSearch(ctx, scope, scopeID, in)
	case "merge":
		return m.execMerge(ctx, scope, scopeID, in)
	case "append_dedupe":
		return m.execAppendDedupe(ctx, scope, scopeID, in)
	case "bounded_list":
		return m.execBoundedList(ctx, scope, scopeID, in)
	case "add":
		return m.execAdd(ctx, scope, scopeID, in)
	case "recall":
		return m.execRecall(ctx, scope, scopeID, in)
	case "placement":
		return m.execPlacement(ctx, scope, scopeID, in)
	case "cursor_get":
		return m.execCursorGet(ctx, scope, scopeID, in)
	case "cursor_scan":
		return m.execCursorScan(ctx, scope, scopeID, in)
	case "cursor_lease":
		return m.execCursorLease(ctx, scope, scopeID, in)
	case "cursor_advance":
		return m.execCursorAdvance(ctx, scope, scopeID, in)
	case "cursor_release":
		return m.execCursorRelease(ctx, scope, scopeID, in)
	case "supersede":
		return m.execSupersede(ctx, scope, scopeID, in)
	case "pending_drain":
		return m.execPendingDrain(ctx, scope, scopeID, in)
	case "pending_ack":
		return m.execPendingAck(ctx, scope, scopeID, in)
	case "":
		return errValidation("missing required field: op", "Pass op, for example op=get or op=set."), nil
	default:
		return errValidation(fmt.Sprintf("unknown op %q (must be one of: get, set, delete, list, incr, search, restore, merge, append_dedupe, bounded_list, add, recall, placement, cursor_get, cursor_scan, cursor_lease, cursor_advance, cursor_release, supersede, pending_drain, pending_ack, sql_query, sql_exec, sql_begin, sql_commit, sql_rollback)", in.Op), ""), nil
	}
}

// memoryWriteOps are the ops that change a scope — its values, its
// consolidation queue (pending_ack marks rows consumed) or its consolidation
// cursor (a lease or an advance moves what the next pass reads). Each is
// refused on a scope the run holds read-only (RFC EY §3.7: the caller may read
// the keyspace but not write it). A consolidation op is a write because
// advancing the watermark or acking the queue without the facts landing would
// lose the conversation for good. TestMemoryOps_EveryOpIsClassified holds
// every op in the schema to this set or the reads it lists.
var memoryWriteOps = map[string]bool{
	"set": true, "delete": true, "incr": true, "merge": true, "append_dedupe": true, "bounded_list": true,
	// restore swaps a key's previous value back in (RFC HW §3.5).
	"add": true, "supersede": true, "pending_ack": true, "restore": true,
	"cursor_lease": true, "cursor_advance": true, "cursor_release": true,
	// sql_commit and sql_rollback finish a transaction only sql_begin opens.
	"sql_exec": true, "sql_begin": true,
}

// MemoryOpWrites reports whether a Memory op changes what it addresses — the
// ops a read-only scope refuses. The off-run surfaces ask the caller's `write`
// for them (RFC FY Part E), as the HTTP write routes do.
func MemoryOpWrites(op string) bool { return memoryWriteOps[op] }

// resolveScope validates the requested scope against the agent's
// MemoryPolicy and resolves scope_id from ctx. Returns a typed scope
// + the runtime-supplied scope_id, or a refusal error suitable for
// surfacing as a tool_result.
func (m *Memory) resolveScope(ctx context.Context, requested string) (store.MemoryScope, string, error) {
	policy := tools.PolicyOf(ctx).Memory
	if requested == "" {
		return "", "", memRefuse(errValidation("missing required field: scope",
			"Pass scope: agent, user or tenant — whichever this agent's memory_scopes grants."))
	}
	if !contains(policy.AllowedScopes, requested) {
		if len(policy.AllowedScopes) == 0 {
			return "", "", memRefuse(errPermission("Memory tool: this agent has no memory_scopes configured — add `memory_scopes: [agent]` (and/or user, tenant) to the agent yaml",
				"This agent cannot use key/value memory until an operator grants memory_scopes."))
		}
		return "", "", memRefuse(errPermission(fmt.Sprintf("Memory tool: scope %q not in this agent's memory_scopes %v", requested, policy.AllowedScopes),
			"Use one of the listed scopes, or ask an operator to add this one to memory_scopes."))
	}

	// RFC BX P2b: an isolated member (substrate:user) may address only its own
	// user/agent scope — refuse the tenant-shared / global keyspace even when the
	// agent's memory_scopes would otherwise permit it. Server-derived from the
	// run's Isolated bit; a non-isolated run is unaffected.
	if err := tools.ConfineIsolatedScope(ctx, store.MemoryScope(requested)); err != nil {
		return "", "", memRefuse(errPermission(err.Error(), "Use scope=user or scope=agent."))
	}

	switch store.MemoryScope(requested) {
	case store.MemoryScopeAgent:
		name := tools.AgentName(ctx)
		if name == "" {
			return "", "", memRefuse(errBusiness("Memory tool: scope=agent requires a yaml-declared agent (no agent name on the run context)",
				"Use another scope this agent's memory_scopes grants."))
		}
		return store.MemoryScopeAgent, name, nil
	case store.MemoryScopeUser:
		ident := tools.RunIdentity(ctx)
		if ident.UserID == "" {
			return "", "", memRefuse(errBusiness("Memory tool: scope=user requires a user_id on the run (caller must supply user_id when starting the run)",
				"Use another scope this agent's memory_scopes grants."))
		}
		return store.MemoryScopeUser, ident.UserID, nil
	case store.MemoryScopeTenant:
		// scope_id is EMPTY on purpose: the tenant_id column already carries the
		// identity, so a second copy here would be redundant and would make the
		// retention fan-out ambiguous about which column is authoritative. Matches
		// the global scope's convention and the Path tree's tenant dirent.
		//
		// The tenant itself needs no presence check: it is stamped on every run's
		// identity from server-side auth (never the wire), and the single-tenant /
		// open-mode value "" is a legitimate tenant, not a missing one. Requiring
		// non-empty here would make the scope unusable in exactly the deployment
		// where it is least dangerous.
		return store.MemoryScopeTenant, "", nil
	default:
		return "", "", memRefuse(errValidation(fmt.Sprintf("Memory tool: unknown scope %q (want one of: agent, user, tenant)", requested), ""))
	}
}

// resolveSqlScope is the RFC AA SQL Memory scope gate. It is SEPARATE from
// resolveScope: SQL scopes are {agent, user, run} (run has no k/v analogue),
// and the gate is the agent's sql_scopes ACL (SqlMemPolicy), not memory_scopes.
//
// Default-deny: an empty sql_scopes refuses ALL SQL. The scope_id is resolved
// SERVER-SIDE from the run context (never the wire) exactly like resolveScope:
//
//	agent → tools.AgentName(ctx)
//	user  → tools.RunIdentity(ctx).UserID
//	run   → tools.RunIdentity(ctx).RootRunID
//
// so one agent's run can never read another agent's / user's / run's SQL DB.
//
// The run scope keys off RootRunID (the TOP-LEVEL run at the root of the
// spawn tree), NOT the per-sub-run RunID: that way the whole tree shares one
// ephemeral DB, and the server's run-completion drop (which targets
// meta.RootRunID) reclaims exactly the file the tree used — keying off the
// per-sub-run id instead would orphan a sub-agent's DB (never dropped) and
// hide the parent's tables from a child granted `run`. Mirrors how RFC AH
// ephemeral volumes scope to RootRunID.
func (m *Memory) resolveSqlScope(ctx context.Context, requested string) (scope, scopeID string, err error) {
	if requested == "" {
		return "", "", memRefuse(errValidation("missing required field: scope (one of: agent, user, run)",
			"Pass a scope this agent's sql_scopes grants."))
	}
	pol := tools.PolicyOf(ctx).SqlMem
	if len(pol.AllowedScopes) == 0 {
		return "", "", memRefuse(errPermission("Memory tool: this agent has no sql_scopes configured — add `sql_scopes: [agent]` (and/or user, run, tenant) to the agent yaml",
			"This agent cannot use SQL memory until an operator grants sql_scopes."))
	}
	if !contains(pol.AllowedScopes, requested) {
		return "", "", memRefuse(errPermission(fmt.Sprintf("Memory tool: sql scope %q not in this agent's sql_scopes %v", requested, pol.AllowedScopes),
			"Use one of the listed scopes, or ask an operator to add this one to sql_scopes."))
	}
	// RFC BX P2b: an isolated member may not reach the tenant-shared SQL keyspace.
	// The {agent, user, run} scopes are own-scoped and pass through unaffected
	// (ConfineIsolatedScope only refuses tenant/global).
	if err := tools.ConfineIsolatedScope(ctx, store.MemoryScope(requested)); err != nil {
		return "", "", memRefuse(errPermission(err.Error(), "Use scope=user, scope=agent or scope=run."))
	}
	switch requested {
	case "agent":
		name := tools.AgentName(ctx)
		if name == "" {
			return "", "", memRefuse(errBusiness("Memory tool: sql scope=agent requires a yaml-declared agent (no agent name on the run context)",
				"Use another scope this agent's sql_scopes grants."))
		}
		return "agent", name, nil
	case "user":
		uid := tools.RunIdentity(ctx).UserID
		if uid == "" {
			return "", "", memRefuse(errBusiness("Memory tool: sql scope=user requires a user_id on the run (caller must supply user_id when starting the run)",
				"Use another scope this agent's sql_scopes grants."))
		}
		return "user", uid, nil
	case "run":
		// RootRunID roots the spawn tree; fall back to RunID for a run started
		// outside the volume-aware run-start path (RootRunID unset there).
		ident := tools.RunIdentity(ctx)
		rid := ident.RootRunID
		if rid == "" {
			rid = tools.RunID(ctx)
		}
		if rid == "" {
			return "", "", memRefuse(errBusiness("Memory tool: sql scope=run requires an active run (no run id on the context)",
				"Use another scope this agent's sql_scopes grants."))
		}
		return "run", rid, nil
	case "tenant":
		// scope_id is the TENANT here, NOT empty — the opposite of the k/v tenant
		// scope above, and deliberately so. sqlmem derives a postgres schema + LOGIN
		// role from sha256(tenant \x1f scope \x1f scope_id) and rejects an empty
		// component, so the id has to be non-empty; {t, tenant, t} still hashes
		// distinctly from {t, user, t} because the scope segment differs.
		//
		// The k/v plane has no such constraint and uses "" so its tenant_id column
		// stays the single source of identity. Two conventions, one reason each.
		return "tenant", sqlScopeTenant(ctx), nil
	default:
		return "", "", memRefuse(errValidation(fmt.Sprintf("Memory tool: unknown sql scope %q (want one of: agent, user, run, tenant)", requested), ""))
	}
}

// execSqlQuery runs a read-only SELECT against the resolved scope DB.
func (m *Memory) execSqlQuery(ctx context.Context, in memoryInput) (tools.Result, error) {
	res, f := m.sqlQueryCore(ctx, in.Scope, in.Statement, in.Args)
	if f != nil {
		return f.toolResult(), nil
	}
	return okJSON(map[string]any{
		"columns":   res.Columns,
		"rows":      res.Rows,
		"truncated": res.Truncated,
	})
}

// execSqlExec runs a DDL/DML statement against the resolved scope DB.
func (m *Memory) execSqlExec(ctx context.Context, in memoryInput) (tools.Result, error) {
	res, f := m.sqlExecCore(ctx, in.Scope, in.Statement, in.Args)
	if f != nil {
		return f.toolResult(), nil
	}
	return okJSON(map[string]any{
		"rows_affected":  res.RowsAffected,
		"last_insert_id": res.LastInsertID,
	})
}

// sqlScopeTenant returns the tenant partition for a DURABLE SQL Memory scope.
// Unlike the k/v store (which accepts an empty tenant as a valid partition), SQL
// Memory sanitizes the tenant into a filesystem path (sqlite) / postgres
// identifier (postgres) and so cannot key on "". In open mode / legacy-token
// deployments the run carries no authoritative tenant (TenantID==""), which would
// otherwise fail durable agent/user ops with "empty scope identifier";
// canonicalize it to "default" — the value keyPath's docs assume and the
// documented manual `tenant_id: default` workaround used (so data is continuous
// across both). A real (non-empty) tenant is used verbatim; the run scope is not
// tenant-keyed, so this is a no-op there.
func sqlScopeTenant(ctx context.Context) string {
	return sqlScopeTenantValue(tools.RunIdentity(ctx).TenantID)
}

// sqlScopeTenantValue is the same rule for a tenant already in hand. SQL Memory
// rejects an empty tenant (it sanitizes the value into a path/identifier), so the
// default partition is stored as "default" while the k/v and dirent planes keep the
// raw "". Both forms must go through here — a restated ""→"default" at a call site
// is how the tenant axis drifts.
// sqlScopeTenantValue delegates to sqlmem.ScopeTenant, which owns this rule.
func sqlScopeTenantValue(tenant string) string { return sqlmem.ScopeTenant(tenant) }

// currentSqlTxnID returns the explicit-transaction registry key for the current
// run + scope, or "" when there is no run id on the context (then SQL ops
// auto-commit). Keyed off the run-tree root so run-completion cleanup reclaims
// any open transaction.
func currentSqlTxnID(ctx context.Context, scope, scopeID string) string {
	rid := tools.RunIdentity(ctx).RootRunID
	if rid == "" {
		rid = tools.RunID(ctx)
	}
	if rid == "" {
		return ""
	}
	return sqlmem.BuildTxnID(rid, scope, scopeID)
}

// execSqlBegin opens an explicit (multi-call) transaction for the resolved
// scope. Subsequent sql_exec/sql_query on this scope (in this run) run on it
// until sql_commit / sql_rollback.
func (m *Memory) execSqlBegin(ctx context.Context, in memoryInput) (tools.Result, error) {
	scope, scopeID, err := m.resolveSqlScope(ctx, in.Scope)
	if err != nil {
		return memErr(err.Error(), err), nil
	}
	if m.SqlMem == nil {
		return errBusiness("SQL Memory is not enabled on this server (a Postgres store needs LOOMCYCLE_SQLMEM_PG_DSN; storage.sqlmem_enabled: false turns it off)",
			"Use the key/value ops (get, set, search) instead, or ask an operator to enable SQL Memory."), nil
	}
	rid := tools.RunIdentity(ctx).RootRunID
	if rid == "" {
		rid = tools.RunID(ctx)
	}
	if rid == "" {
		return errBusiness("sql_begin: an explicit transaction requires an active run",
			"Run each sql_exec on its own; outside a run every statement commits by itself."), nil
	}
	txnID := sqlmem.BuildTxnID(rid, scope, scopeID)
	key := sqlmem.ScopeKey{Tenant: sqlScopeTenant(ctx), Scope: scope, ScopeID: scopeID}
	start := time.Now()
	depth, berr := m.SqlMem.BeginTxn(ctx, txnID, rid, key)
	durMs := time.Since(start).Milliseconds()
	if berr != nil {
		m.auditSql(ctx, "sql_begin", scope, scopeID, "", 0, durMs, berr)
		return errFrom(fmt.Sprintf("sql_begin: %s", berr), berr), nil
	}
	m.auditSql(ctx, "sql_begin", scope, scopeID, "", 0, durMs, nil)
	// depth is the nesting level after this begin (1 = root txn; 2+ = a nested
	// SAVEPOINT level — Phase 3b).
	return okJSON(map[string]any{"ok": true, "depth": depth})
}

// execSqlTxnFinish commits (commit=true) or rolls back the open transaction for
// the resolved scope.
func (m *Memory) execSqlTxnFinish(ctx context.Context, in memoryInput, commit bool) (tools.Result, error) {
	op := "sql_rollback"
	if commit {
		op = "sql_commit"
	}
	scope, scopeID, err := m.resolveSqlScope(ctx, in.Scope)
	if err != nil {
		return memErr(err.Error(), err), nil
	}
	if m.SqlMem == nil {
		return errBusiness("SQL Memory is not enabled on this server (a Postgres store needs LOOMCYCLE_SQLMEM_PG_DSN; storage.sqlmem_enabled: false turns it off)",
			"Use the key/value ops (get, set, search) instead, or ask an operator to enable SQL Memory."), nil
	}
	txnID := currentSqlTxnID(ctx, scope, scopeID)
	if txnID == "" {
		return errBusiness(fmt.Sprintf("%s: an explicit transaction requires an active run", op),
			"There is no transaction to finish; outside a run every statement commits by itself."), nil
	}
	start := time.Now()
	var depth int
	var ferr error
	if commit {
		depth, ferr = m.SqlMem.CommitTxn(txnID)
	} else {
		depth, ferr = m.SqlMem.RollbackTxn(txnID)
	}
	durMs := time.Since(start).Milliseconds()
	if ferr != nil {
		m.auditSql(ctx, op, scope, scopeID, "", 0, durMs, ferr)
		return errFrom(fmt.Sprintf("%s: %s", op, ferr), ferr), nil
	}
	m.auditSql(ctx, op, scope, scopeID, "", 0, durMs, nil)
	// depth is the nesting level AFTER this op: a nested level was closed (still
	// >0) or the whole transaction committed/rolled back (0). Phase 3b.
	return okJSON(map[string]any{"ok": true, "depth": depth})
}

// embedDirective reports whether a bind arg is an {"$embed": "<text>"} directive
// (RFC AA Phase 3c) — the server-side embedding form that keeps a raw vector out
// of the model context.
func embedDirective(arg any) (string, bool) {
	mp, ok := arg.(map[string]any)
	if !ok || len(mp) != 1 {
		return "", false
	}
	v, ok := mp["$embed"]
	if !ok {
		return "", false
	}
	s, ok := v.(string)
	return s, ok
}

// resolveEmbedArgs replaces every {"$embed": "<text>"} bind arg with the
// pgvector text of that text's embedding, so the agent never handles a raw
// N-float vector. All directives in one statement embed in ONE Embed call.
// Returns args unchanged when none are present; refuses (typed) when an embedder
// or the vector-capable tier is missing.
func (m *Memory) resolveEmbedArgs(ctx context.Context, args []any) ([]any, error) {
	var texts []string
	var slots []int
	for i, a := range args {
		if txt, ok := embedDirective(a); ok {
			if strings.TrimSpace(txt) == "" {
				return nil, memRefuse(errValidation("$embed directive has empty text",
					"Put the text to embed inside the directive: {\"$embed\": \"<text>\"}."))
			}
			texts = append(texts, txt)
			slots = append(slots, i)
		}
	}
	if len(texts) == 0 {
		return args, nil
	}
	if m.Embedder == nil {
		return nil, memRefuse(errBusiness("$embed requires a configured embedder (set memory.embedder)",
			"This server cannot embed; run the statement without $embed arguments."))
	}
	if m.SqlMem == nil || !m.SqlMem.VectorsEnabled() {
		return nil, memRefuse(errBusiness("$embed requires vector columns — the postgres tier with pgvector installed in the sqlmem_ext schema (see docs/SQL_MEMORY.md)",
			"This server's SQL Memory has no vector support; run the statement without $embed arguments."))
	}
	vecs, err := m.Embedder.Embed(ctx, texts)
	if err != nil {
		return nil, fmt.Errorf("embed: %w", err)
	}
	if len(vecs) != len(texts) {
		return nil, fmt.Errorf("embedder returned %d vectors for %d texts", len(vecs), len(texts))
	}
	out := make([]any, len(args))
	copy(out, args)
	for j, i := range slots {
		out[i] = encodePgvector(vecs[j])
	}
	return out, nil
}

// encodePgvector formats a float32 vector as pgvector's text wire form
// "[1,2,3]" (the agent casts it to ::vector). Mirrors the main store's encoder.
func encodePgvector(v []float32) string {
	var b strings.Builder
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'g', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

// auditSql records one append-only SQL Memory audit event. Best-effort: a
// nil sink is skipped, and a Record error is logged but NEVER blocks the op
// (audit is observability, not a transaction participant). In "full" mode
// the statement is REDACTED before recording (operator infra-secrets out);
// in "metadata" mode the statement is omitted entirely.
func (m *Memory) auditSql(ctx context.Context, op, scope, scopeID, statement string, rows, durMs int64, opErr error) {
	if m.SqlAudit == nil {
		return
	}
	ident := tools.RunIdentity(ctx)
	ev := audit.Event{
		ActorTenant:   ident.TenantID,
		ActorSubject:  ident.UserID,
		Action:        op,
		SqlOp:         op,
		SqlScope:      scope,
		SqlScopeID:    scopeID,
		SqlRows:       rows,
		SqlDurationMs: durMs,
		SqlTransport:  sqlAuditTransport(ctx),
	}
	// The app (OAuth client, RFC FL) the caller's token came from, when it
	// came from one: "who changed what" includes through which app.
	if p, ok := auth.PrincipalFromContext(ctx); ok {
		ev.AuthClient = p.OAuthClient
	}
	if opErr != nil {
		ev.SqlError = opErr.Error()
	}
	if m.sqlAuditMode() == "full" {
		if m.Redactor != nil {
			ev.SqlStatement = m.Redactor.String(statement)
		} else {
			ev.SqlStatement = statement
		}
	}
	if err := m.SqlAudit.Record(ev); err != nil {
		slog.ErrorContext(ctx, "sqlmem: audit record failed", "op", op, "scope", scope, "err", err)
	}
}

// sqlAuditTransport is where a SQL Memory call came from, for its audit
// record (RFC HN §3.6): "app" for a workspace program's call (RFC IO §4.6),
// "run" for any other call inside a run, "feed" for a surface's sql feed
// (RFC IR §4.10), else the transport the request
// arrived on as its surface stamped it ("mcp" for the MCP endpoint and stdio),
// and "http" for a request on an HTTP route (or one no surface named).
//
// The program is asked first: its call runs in its run and carries the run's
// id, so a run-id test alone would file it as the model's own call.
func sqlAuditTransport(ctx context.Context) string {
	if _, ok := tools.AppCallOf(ctx); ok {
		return "app"
	}
	if tools.RunID(ctx) != "" {
		return "run"
	}
	if ctx.Value(feedReadKey{}) != nil {
		return "feed"
	}
	switch t := authz.TransportFrom(ctx); t {
	case "", "webui":
		return "http"
	default:
		return t
	}
}

// sqlAuditMode normalizes the audit mode; empty defaults to "full".
func (m *Memory) sqlAuditMode() string {
	if m.SqlAuditMode == "metadata" {
		return "metadata"
	}
	return "full"
}

func (m *Memory) execGet(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Path != "" && in.Key == "" {
		key, err := m.resolveMemoryPath(ctx, scope, scopeID, in.Path)
		if err != nil {
			return memErr("get: "+err.Error(), err), nil
		}
		in.Key = key
	}
	if in.Key == "" {
		return errValidation("get: missing required field: key (or path)", "Pass key, or the path it was registered at."), nil
	}
	if in.Previous {
		return m.execGetPrevious(ctx, scope, scopeID, in.Key)
	}
	entry, found, res, ok := m.gatedGet(ctx, scope, scopeID, in.Key)
	if !ok {
		return res, nil
	}
	if !found {
		return okJSON(map[string]any{"value": nil, "expires_at": nil})
	}
	out := map[string]any{
		"value":      entry.Value,
		"expires_at": expiresAtRFC3339(entry.ExpiresAt),
	}
	if in.IncludeProvenance {
		out["provenance"] = m.provenanceView(ctx, scope, scopeID, in.Key)
	}
	return okJSON(out)
}

// gatedGet reads one key under the rules op=get applies, and is the only read by
// key that may hand a row out: op=get and every data reference (Crypto's and
// Calc's memory: from) go through it, so the rules cannot drift apart again.
// A tenant document row needs the tenant document read grant (refused, ok
// false). A row of a document the caller's access-control set denies it
// reading is reported as missing (found false), so the answer does not say the
// row exists: the rule Document op=search and this tool's search apply, by
// key, so a fact homed in a chunk and a derived unit go with the prose. ok
// false carries the refusal or the error to return.
func (m *Memory) gatedGet(ctx context.Context, scope store.MemoryScope, scopeID, key string) (entry store.MemoryEntry, found bool, res tools.Result, ok bool) {
	if res, refused := m.gateTenantDocumentGet(ctx, scope, scopeID, key); refused {
		return entry, false, res, false
	}
	held, err := unreadableDocumentKeys(ctx, m.hitReader(), scope, scopeID, []string{key})
	if err != nil {
		return entry, false, errFrom("get: access control: "+err.Error(), err), false
	}
	if held[key] {
		return entry, false, tools.Result{}, true
	}
	entry, err = m.backend(ctx).Get(ctx, scope, scopeID, key)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return entry, false, tools.Result{}, true
		}
		return entry, false, errFrom(fmt.Sprintf("get: %s", err), err), false
	}
	return entry, true, tools.Result{}, true
}

// provenanceView renders a fact's recorded origin plus whether that origin is
// STILL inspectable (RFC BL P3). Returns nil when the row carries no provenance,
// so a caller can tell "unattributed" from "attributed to something gone".
//
// origin_available answers "can I go read the conversation this came from". It is
// resolved live rather than stored, because a stored flag would be wrong the
// moment the retention sweeper next ran and would then need its own
// reconciliation — the classic cache-invalidation trap.
//
// The recorded ids are returned VERBATIM whether or not they resolve. A dead
// citation is still the honest record of where the fact came from, and it is what
// an audit needs after the chat is gone. Nothing here rewrites or clears them,
// and nothing anywhere prunes a fact for having an unresolvable origin: RFC BM
// retention deletes chats on a clock, so origin links are EXPECTED to go dead,
// and pruning on that would make retention silently destroy memory.
func (m *Memory) provenanceView(ctx context.Context, scope store.MemoryScope, scopeID, key string) map[string]any {
	if m.Store == nil {
		return nil
	}
	tenant := tools.RunIdentity(ctx).TenantID
	prov, err := m.Store.MemoryProvenanceGet(ctx, tenant, scope, scopeID, key)
	if err != nil || prov.IsZero() {
		return nil
	}
	out := map[string]any{}
	if prov.Origin != "" {
		out["origin"] = prov.Origin
	}
	if prov.Class != "" {
		out["class"] = prov.Class
	}
	if prov.SourceSessionID != "" {
		out["source_session_id"] = prov.SourceSessionID
	}
	if prov.SourceRunID != "" {
		out["source_run_id"] = prov.SourceRunID
	}
	if prov.SourceSessionID != "" || prov.SourceRunID != "" {
		out["origin_available"] = m.originAvailable(ctx, tenant, prov)
	}
	return out
}

// originAvailable reports whether the conversation a fact was distilled from can
// still be read, checking the session first and falling back to the run (today's
// `add` path records only a run id — RunIdentity carries no session id).
//
// Both arms compare the fetched row's tenant to the caller's. The ids on a
// pre-P3 fact are model-supplied, so without that comparison this would answer
// "does id X exist" for an arbitrary id — a cross-tenant existence oracle. With
// it, the question collapses to "does this id exist in MY tenant", which leaks
// nothing the caller could not already determine.
func (m *Memory) originAvailable(ctx context.Context, tenant string, prov store.MemoryProvenance) bool {
	if id := prov.SourceSessionID; id != "" {
		if sess, err := m.Store.GetSession(ctx, id); err == nil && sess.TenantID == tenant {
			return true
		}
	}
	if id := prov.SourceRunID; id != "" {
		if run, err := m.Store.GetRun(ctx, id); err == nil && run.TenantID == tenant {
			return true
		}
	}
	return false
}

// coreBlockKeyPrefix is the reserved KV namespace for RFC BL P1 core memory
// blocks (single source of truth in the memrank package, shared with the HTTP
// injection reader): a block labeled <label> is stored at `core/<label>`.
const coreBlockKeyPrefix = memrank.CoreBlockKeyPrefix

// coreBlockFor returns the declared core block that gates a mutation of the
// reserved core/<label> key, or nil if key is not a core/* key or no block with
// a matching label AND scope is declared. scope is the already-resolved store
// scope; the block's Scope ("agent"/"user"/"tenant") must match it, so a
// user-scope block can't gate an agent-scope mutation of the same label. The
// policy is operator-resolved on ctx — never model-supplied.
func coreBlockFor(ctx context.Context, scope store.MemoryScope, key string) *config.CoreBlock {
	if !strings.HasPrefix(key, coreBlockKeyPrefix) {
		return nil
	}
	label := strings.TrimPrefix(key, coreBlockKeyPrefix)
	blocks := tools.PolicyOf(ctx).CoreBlocks.Blocks
	for i := range blocks {
		if blocks[i].Label == label && blocks[i].Scope == string(scope) {
			return &blocks[i]
		}
	}
	return nil
}

// enforceCoreBlockWrite gates an agent's Memory mutation of a reserved
// core/<label> key against the run's resolved core-block policy (RFC BL P1).
// It is shared by EVERY mutating op (set/delete/incr/merge/append_dedupe/
// bounded_list) so a read_only block can't be erased or overwritten and a
// limit_bytes block can't be grown past its cap by any op:
//
//   - a read_only block → refuse the mutation (operator-authored; the agent may
//     read the value via injection but never overwrite or delete it).
//   - else a block with limit_bytes > 0 → refuse when the RESULTING value
//     exceeds the per-block cap (mirrors the per-scope quota refusal).
//
// op names the operation for the refusal message. valueLen is the size of the
// resulting value in bytes; pass -1 for ops that cannot grow the value
// (delete/incr) to skip the size check — only the read_only refusal applies.
// A key with NO matching declared block passes through as a normal key.
func enforceCoreBlockWrite(ctx context.Context, scope store.MemoryScope, key, op string, valueLen int) error {
	b := coreBlockFor(ctx, scope, key)
	if b == nil {
		return nil
	}
	if b.ReadOnly {
		return fmt.Errorf("Memory.%s: core block %q (scope=%s) is read_only — operator-authored; agent writes are refused", op, b.Label, scope)
	}
	if valueLen >= 0 && b.LimitBytes > 0 && valueLen > b.LimitBytes {
		return fmt.Errorf("Memory.%s: core block %q (scope=%s) value %d bytes exceeds limit_bytes %d", op, b.Label, scope, valueLen, b.LimitBytes)
	}
	return nil
}

func (m *Memory) execSet(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Key == "" {
		return errValidation("set: missing required field: key", "Pass the key to write."), nil
	}
	if len(in.Value) == 0 {
		return errValidation("set: missing required field: value", "Pass value as a JSON value, for example \"text\" or {\"a\":1}."), nil
	}
	if !json.Valid(in.Value) {
		return errValidation("set: value is not valid JSON", "Send text as a plain string, with no quotes inside it: \"text\", not \"\\\"text\\\"\"."), nil
	}
	// Fail fast on a malformed path before writing the value (RFC AL).
	if in.Path != "" {
		canonical, err := normalizePath(in.Path)
		if err != nil {
			return errValidation("set: "+err.Error(), "Pass an absolute path of letters, digits and . _ - segments, such as /notes/plan."), nil
		}
		// A reserved tenant name is the operator's to give (RFC FY Part C). Refused
		// here, before the value is written, rather than only at the dirent write.
		if r := reservedNameRefusal(ctx, "set", string(scope), canonical); r != nil {
			return *r, nil
		}
		if r := taxonomyMountRefusal("set", string(scope), canonical); r != nil {
			return *r, nil
		}
	}
	if m.MaxValueBytes > 0 && len(in.Value) > m.MaxValueBytes {
		return errBusiness(fmt.Sprintf("set: value (%d bytes) exceeds max %d bytes", len(in.Value), m.MaxValueBytes), memoryCapNext), nil
	}
	// The namespaces the server or the Document tool writes, and a declared core
	// block's read_only / limit_bytes (memory_key_rules.go).
	if res, refused := MemorySetRefusal(ctx, "set", scope, in.Key, len(in.Value)); refused {
		return res, nil
	}
	// Quota math charges only the k/v row's key + value bytes;
	// embeddings are excluded per RFC §8. Operators don't pay for
	// the vector's storage in their per-scope cap.
	if err := m.checkSetQuota(ctx, scope, scopeID, in.Key, in.Value); err != nil {
		return memErr(err.Error(), err), nil
	}

	// The embed orchestration (pre-flight config refusal, k/v write,
	// best-effort embedding with a non-fatal warning) lives in the
	// Backend now (RFC I MR-2). A permanent misconfiguration is returned
	// as a typed *store.MemoryError BEFORE any k/v write — render it bare,
	// matching the pre-MR-2 upfront-refusal message. Any other error is a
	// genuine k/v write failure — render it with the "set:" prefix.
	ttl := time.Duration(in.TTL) * time.Second
	// observed_at is CONTENT, not authority: it is model-supplied, so it is in the
	// same class as `class` and explicitly NOT in the class of `origin`, which the
	// server stamps from the writer's identity. Nothing may key an authorization
	// decision off it — a value an agent can set is a value an agent can set to
	// anything. A malformed one is refused rather than dropped, because a silently
	// undated row reads later as "nobody knew the date" instead of "the date was
	// wrong", and the two call for different fixes.
	var times memrank.SetTimes
	for _, f := range []struct {
		name string
		raw  string
		dst  *time.Time
	}{
		{"observed_at", in.ObservedAt, &times.ObservedAt},
		{"valid_at", in.ValidAt, &times.ValidAt},
		{"invalid_at", in.InvalidAt, &times.InvalidAt},
	} {
		if t := strings.TrimSpace(f.raw); t != "" {
			parsed, perr := time.Parse(time.RFC3339, t)
			if perr != nil {
				return errValidation(fmt.Sprintf("set: %s %q is not an RFC3339 timestamp (e.g. 2023-10-01T00:00:00Z)", f.name, t), ""), nil
			}
			*f.dst = parsed
		}
	}
	if !times.ValidAt.IsZero() && !times.InvalidAt.IsZero() && !times.InvalidAt.After(times.ValidAt) {
		return errValidation("set: invalid_at must be after valid_at — the interval is half-open [valid_at, invalid_at)",
			"Pass an invalid_at later than valid_at, or omit one of them."), nil
	}
	res, err := m.backend(ctx).Set(KeepPreviousFor(ctx, in.Key), scope, scopeID, in.Key, in.Value, memrank.SetOptions{
		TTL:        ttl,
		Embed:      in.Embed,
		EmbedText:  in.EmbedText,
		ObservedAt: times.ObservedAt,
		ValidAt:    times.ValidAt,
		InvalidAt:  times.InvalidAt,
		Provenance: m.resolveFromPending(ctx, scope, scopeID, in, provenanceForSet(ctx, in)),
	})
	if err != nil {
		if errors.Is(err, store.ErrEmbedderNotConfigured) || errors.Is(err, store.ErrVectorUnsupported) {
			return errFrom(err.Error(), err), nil
		}
		return errFrom(fmt.Sprintf("set: %s", err), err), nil
	}

	resp := map[string]any{"ok": true}
	if in.Embed {
		if res.Embedded {
			resp["embedded"] = true
		} else {
			// Transient embedder failure after the k/v row landed; the
			// row stands, the agent sees the partial-write outcome and can
			// re-embed via the admin endpoint.
			slog.WarnContext(ctx, "memory.set: embed failed", "scope", scope, "key", in.Key, "embed_warning", res.EmbedWarning)
			resp["embedded"] = false
			resp["embed_warning"] = res.EmbedWarning
		}
	}
	// RFC AL — register a Path-tree dirent for this entry. The k/v value is
	// already durable; a dirent failure is surfaced as a warning so the value
	// isn't lost (the agent can retry the path). The path was validated at the
	// top of execSet, so this only fails on a store fault.
	if in.Path != "" {
		if err := m.registerMemoryDirent(ctx, scope, scopeID, in.Key, in.Path); err != nil {
			resp["path_warning"] = fmt.Sprintf("value set but path registration failed: %s", err)
		} else {
			resp["path"] = in.Path
		}
	}
	return okJSON(resp)
}

// resolveMemoryPath resolves a Path-tree path to the memory key it names,
// within the entry's own (scope, scope_id) tree. tenant from the run identity.
func (m *Memory) resolveMemoryPath(ctx context.Context, scope store.MemoryScope, scopeID, rawPath string) (string, error) {
	if m.Store == nil {
		return "", memRefuse(errBusiness("path addressing requires a Store backend", "Address the entry by key instead of path."))
	}
	canonical, err := normalizePath(rawPath)
	if err != nil {
		return "", memRefuse(errValidation(err.Error(), "Pass an absolute path of letters, digits and . _ - segments, such as /notes/plan."))
	}
	parent, name, isRoot := splitPath(canonical)
	if isRoot {
		return "", memRefuse(errValidation("path may not be the root", "Pass the path of a memory entry, not /."))
	}
	row, err := m.Store.DirentGet(ctx, tools.RunIdentity(ctx).TenantID, string(scope), scopeID, parent, name)
	if err != nil {
		var nf *store.ErrNotFound
		if errors.As(err, &nf) {
			return "", memRefuse(errNotFound(fmt.Sprintf("no such path: %s", canonical),
				"Check the path, or address the entry by key (op=list shows the keys)."))
		}
		return "", err
	}
	if row.Kind != "memory_entry" {
		return "", memRefuse(errValidation(fmt.Sprintf("path %s is a %s, not a memory entry", canonical, row.Kind),
			"Read it with the tool that owns that kind, or pass the path of a memory entry."))
	}
	var ref struct {
		Key string `json:"key"`
	}
	_ = json.Unmarshal(row.ResourceRef, &ref)
	if ref.Key == "" {
		return "", memRefuse(errBusiness(fmt.Sprintf("path %s has no memory key", canonical),
			"Address the entry by key instead (op=list shows the keys)."))
	}
	return ref.Key, nil
}

// registerMemoryDirent registers (upserts) a memory_entry dirent naming this
// k/v entry at the given path, in the entry's own (scope, scope_id) tree.
func (m *Memory) registerMemoryDirent(ctx context.Context, scope store.MemoryScope, scopeID, key, rawPath string) error {
	if m.Store == nil {
		return fmt.Errorf("path addressing requires a Store backend")
	}
	canonical, err := normalizePath(rawPath)
	if err != nil {
		return err
	}
	parent, name, isRoot := splitPath(canonical)
	if isRoot {
		return fmt.Errorf("path may not be the root")
	}
	ref, _ := json.Marshal(map[string]any{"scope": string(scope), "scope_id": scopeID, "key": key, "facet": "kv"})
	_, err = createDirent(ctx, m.Store, store.DirentRow{
		TenantID: tools.RunIdentity(ctx).TenantID, Scope: string(scope), ScopeID: scopeID,
		ParentPath: parent, Name: name, Kind: "memory_entry", ResourceRef: ref,
	})
	return err
}

// execSearch implements the v0.9.0 Memory.search op. Refuses with
// a typed error when the backend has no vector support OR when no
// embedder is configured. Embeds the query, runs the cosine
// similarity search via the Store, and returns the ranked rows.
//
// JSON response shape (matches the RFC's verification example):
//
//	{ "entries": [
//	    { "key": "...", "value": <json>, "score": 0.91,
//	      "embedded_with": {"provider": "openai", "model": "..."} },
//	    // a document hit also carries the chunk it is addressed by, plus the
//	    // document + heading it came from when SQL Memory can supply them:
//	    { "key": "doc.chunk:8f1e...", "kind": "document", "chunk_id": "8f1e...",
//	      "document": "Verified writes", "title": "Reading your coverage", ... },
//	    ...
//	  ],
//	  "query_embedding_dim": 1536,
//	  "truncated": false }
func (m *Memory) execSearch(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Query == "" {
		return errValidation("search: missing required field: query", "Pass query: the text to search for."), nil
	}
	// documents_scope equal to scope is documents added to sources, and is run as
	// exactly that call (memory_documents_scope.go).
	foldEqualDocumentsScope(&in)
	// NOTE: the vector-support / embedder pre-flight is NOT done here on the
	// tool's in-process Store/Embedder — a named memory_backend
	// can serve search remotely with no local vector support or embedder.
	// The resolved backend returns the typed refusal (ErrVectorUnsupported /
	// ErrEmbedderNotConfigured), which the error handler below renders with
	// the same message. (execSet delegates its pre-flight the same way.)
	topK := searchTopK(in.TopK)

	// RFC I hybrid ranking. Nil rank block = pure semantic = today's
	// behavior (zero regression).
	rankCfg := memrank.DefaultRankConfig()
	if in.Rank != nil {
		rankCfg = *in.Rank
	}

	// RFC I (MR-5) search-time dedup. Nil dedup block = disabled = today's
	// behavior (zero regression). A model can opt in per search.
	var dedupCfg memrank.DedupConfig
	if in.Dedup != nil {
		dedupCfg = *in.Dedup
	}

	// The data path (embed query → over-fetch cosine pool → re-rank →
	// dedup → trim → score) lives in the Backend now (RFC I MR-2/MR-5). The
	// upfront validation above stays on the tool so the refusal ordering /
	// messages are byte-identical to pre-MR-2.
	when, werr := memrank.ParseWhen(in.When)
	if werr != nil {
		return errValidation(fmt.Sprintf("search: %s", werr), "Fix the when window: RFC3339 timestamps, with to not before from."), nil
	}
	sources, serr := memrank.ParseSources(in.Sources)
	if serr != nil {
		return errValidation(fmt.Sprintf("search: %s", serr), "Pass sources as any of facts, notes, documents, or traces on its own."), nil
	}
	// With a documents_scope the document filters aim at that scope's leg, not at
	// this scope.
	ownFilter := !in.documentFilter().IsZero() && in.DocumentsScope == ""
	sources, refusal := gateTenantDocumentSearch(ctx, "search", scope, in.Prefix, sources, ownFilter, false)
	if refusal != nil {
		return *refusal, nil
	}
	rerank := rerankOptions(ctx)
	sq := memrank.SearchQuery{
		QueryText: in.Query,
		Prefix:    in.Prefix,
		Sources:   sources,
		TopK:      topK,
		When:      when,
		Rerank:    rerank,
		NoUnits:   noUnits(ctx),
		Withhold:  m.withholdUnreadable,
	}
	var legPlan *DocumentsLegPlan
	if in.DocumentsScope != "" {
		plan, refusal := m.planDocumentsLeg(ctx, "search", in, sources)
		if refusal != nil {
			return *refusal, nil
		}
		legPlan, sq.Documents = plan, plan.leg
	}
	// A document filter is resolved to chunk ids BEFORE the search, and only when
	// one was given: a filter-free search stays on exactly the old path.
	var docFilter *MemoryDocFilterPlan
	if df := in.documentFilter(); ownFilter {
		plan, refusal := m.planDocumentFilter(ctx, "search", scope, scopeID, df, sq, MemorySourcesWhy(in.Prefix, sources))
		if refusal != nil {
			return *refusal, nil
		}
		// Nothing matched and nothing but documents could: answer without
		// embedding the query or touching the store.
		if plan.NothingToSearch() {
			return okJSONCount(map[string]any{"entries": []map[string]any{}, "filter": plan.Echo()}, 0)
		}
		plan.Apply(&sq)
		docFilter = plan
	}
	res, err := m.backend(ctx).Search(ctx, scope, scopeID, sq, rankCfg, dedupCfg)
	if err != nil {
		// ErrDimensionMismatch is the user-actionable one — operators
		// swap embedder models and forget to re-embed. Surface it as a
		// clear refusal with the admin-endpoint migration hint.
		// errors.Is works on backend-constructed *MemoryError values
		// thanks to MemoryError.Is(target) comparing by Code.
		if errors.Is(err, store.ErrDimensionMismatch) ||
			errors.Is(err, store.ErrVectorUnsupported) ||
			errors.Is(err, store.ErrEmbedderNotConfigured) {
			return errFrom(err.Error(), err), nil
		}
		// Both source refusals are caller-actionable and say what to ask for
		// instead, so they are surfaced verbatim rather than wrapped. ErrTraces
		// NotCombinable became reachable here only once `traces` was wired
		// through the shared parser — before that it was unreachable from any
		// surface that could not name the source at all.
		if errors.Is(err, memrank.ErrSourcesNotExpressible) ||
			errors.Is(err, memrank.ErrTracesNotCombinable) {
			return errValidation(err.Error(), ""), nil
		}
		return errFrom(fmt.Sprintf("search: %s", err), err), nil
	}
	// A document the caller's access-control set denies it reading is left out,
	// as Document op=search leaves it out (memory_document_acl.go) — in each scope
	// the hits came from.
	if err := m.dropUnreadableSearchHits(ctx, scope, scopeID, &res, inScope(legPlan, res.Scopes, scope, scope)); err != nil {
		return errFrom("search: access control: "+err.Error(), err), nil
	}
	if legPlan != nil {
		if err := m.dropUnreadableSearchHits(ctx, legPlan.scope, legPlan.scopeID, &res, inScope(legPlan, res.Scopes, scope, legPlan.scope)); err != nil {
			return errFrom("search: access control: "+err.Error(), err), nil
		}
	}

	entries := make([]map[string]any, 0, len(res.Entries))

	// Collect the document hits' chunk ids up front so their readable labels
	// resolve in ONE batched query instead of one per row.
	// Collected by KEY SHAPE, not by class. A readable label is a property of
	// being a chunk body — the label lives on the chunk — and has nothing to do
	// with whether that chunk is prose or a distilled fact. Keying this on
	// MemoryRowDocument meant a fact whose home is a chunk came back addressed only
	// by its opaque `doc.chunk:<hex>` key, which is the very thing ChunkLabelsFor
	// exists to prevent.
	var docChunkIDs, legChunkIDs []string
	for i, r := range res.Entries {
		if id, ok := strings.CutPrefix(r.Key, memrank.DocumentChunkKeyPrefix); ok {
			// A leg's chunk is labelled from its own scope's tables.
			if legPlan != nil && scopeAt(res.Scopes, i, scope) == legPlan.scope {
				legChunkIDs = append(legChunkIDs, id)
			} else {
				docChunkIDs = append(docChunkIDs, id)
			}
		}
	}
	labels := ChunkLabelsFor(ctx, m.SqlMem, tools.RunIdentity(ctx).TenantID, scope, scopeID, docChunkIDs)
	if legPlan != nil && len(legChunkIDs) > 0 {
		legLabels := ChunkLabelsFor(ctx, m.SqlMem, tools.RunIdentity(ctx).TenantID, legPlan.scope, legPlan.scopeID, legChunkIDs)
		if labels == nil && len(legLabels) > 0 {
			labels = make(map[string]ChunkLabel, len(legLabels))
		}
		for k, v := range legLabels {
			labels[k] = v
		}
	}

	for i, r := range res.Entries {
		kind := memrank.Class(r)
		entry := map[string]any{
			"key": r.Key,
			// kind tells a caller WHAT it got: a document hit is prose written down
			// somewhere, not something the user said, and weighing them alike is how
			// a fence marker outranks a medication (RFC BW §4b).
			"kind":       string(kind),
			"value":      r.Value,
			"score":      r.Score,           // raw cosine similarity — NEVER touched by hybrid fusion or ranking (stable across searches)
			"rank_score": res.RankScores[i], // computed rank the result was ordered by: fused-semantic (RRF) + recency + frequency
			"embedded_with": map[string]any{
				"provider": r.EmbeddedWith.Provider,
				"model":    r.EmbeddedWith.Model,
			},
			"expires_at": expiresAtRFC3339(r.ExpiresAt),
		}
		// A document hit is prose the caller may want to CITE, and until now it came
		// back addressed only by an opaque `doc.chunk:<hex>` key — so a page of hits
		// could not be attributed without a get_chunk per row. Carry the chunk id it
		// is addressed by, plus the document and heading it sits under when SQL Memory
		// can supply them (absent when it cannot; never an error — the bodies and the
		// titles live on different planes).
		if kind == store.MemoryRowDocument {
			chunkID := strings.TrimPrefix(r.Key, memrank.DocumentChunkKeyPrefix)
			entry["chunk_id"] = chunkID
			if lb, ok := labels[chunkID]; ok {
				if lb.Document != "" {
					entry["document"] = lb.Document
				}
				if lb.Title != "" {
					entry["title"] = lb.Title
				}
			}
		}
		// A TRACE HIT CARRIES WHERE IT WAS SAID, for the same reason a document hit
		// carries its chunk: the key is an opaque address, and a page of raw turns
		// nobody can attribute is a page nobody can act on. The session is the half
		// that matters — it is what History resolves into the whole conversation.
		if kind == store.MemoryRowTrace {
			addTraceAttribution(entry, r.Value)
		}
		// A chunk found through one of its derived search units says which: the unit
		// is WHY it matched, which a reader weighing the hit needs to see.
		if i < len(res.MatchedUnits) && res.MatchedUnits[i] != nil {
			entry["matched_unit"] = res.MatchedUnits[i]
		}
		// With a documents_scope, every hit says which scope it came from: the
		// agent's own memory and the corpus are told apart. Absent otherwise.
		if legPlan != nil {
			entry["scope"] = string(scopeAt(res.Scopes, i, scope))
		}
		entries = append(entries, entry)
	}
	out := map[string]any{
		"entries": entries,
		// Present only when a window was asked for, so a caller that never
		// mentions time sees an unchanged response.
		"query_embedding_dim": res.QueryEmbeddingDim,
		"truncated":           res.Truncated,
	}

	// THE QUESTION-ANCHORED TURNS ON `search` TOO, and this is not symmetry for its
	// own sake — it is a measured gap.
	//
	// The grant first shipped on `recall` alone, and the OP IS A DECISION THE MODEL
	// MAKES. Measured across two LoCoMo conversations with the same agent definition:
	// on conv-26 the reader chose `recall` 136 times of 150 and the grant fired on
	// 91% of calls; on conv-30 it chose `search` 49 of 85 and the grant fired on 42%.
	// The consequence was exact — of 81 conv-30 questions, the 36 that used `recall`
	// got turns on all 36 and moved +27.8pp, while the 45 that used `search` got turns
	// on none and moved +0.0pp. The lever was worth the same on both corpora; only
	// coverage differed. This closes that.
	//
	// It is the same lesson as the tool PARAMETER one level up: a caller-elected
	// parameter was passed on 51 of 128 calls, so the decision moved to the operator
	// grant — and then the op quietly became the new decision. An operator grant has
	// to hold wherever the capability is reachable, not on the one path it was first
	// written for.
	//
	// ⚠️ NOT WHEN THE CALLER ALREADY ASKED FOR TRACES. A trace-only search returns the
	// turns as its ENTRIES; appending them again under `source_turns` would hand the
	// model the same rows twice in two shapes, which is the duplication the dedup path
	// exists to prevent. `ErrTracesNotCombinable` already refuses mixing traces with
	// other sources, so "the caller asked for traces" is exactly a traces-only query.
	if tools.PolicyOf(ctx).Memory.RecallAttachTraces && !sourcesIncludeTraces(sources) {
		turns, found := m.attachQuestionTurns(ctx, scope, scopeID, in.Query)
		out["source_turns"] = turns
		out["source_turns_found"] = found
	}
	// Present only when a window was asked for, so a search that never mentions
	// time keeps its exact prior response shape.
	if res.TimeFilter != nil {
		out["time_filter"] = res.TimeFilter
	}
	// Only when a selector was actually requested: a caller that passed none has
	// nothing to be warned about, and an always-present key would change the response
	// shape for every existing search (RFC BW §6).
	if len(in.Sources) > 0 && !res.SourcesApplied {
		out["sources_applied"] = false
		out["note"] = "this memory backend did not apply the source selector, so these " +
			"results are NOT restricted to the kinds you asked for"
	}
	// Surface dedup_dropped ONLY when the caller opted into dedup. A search
	// with no `dedup` block keeps the pre-MR-5 response shape byte-for-byte
	// (zero regression): the key is absent rather than always-zero. When
	// dedup is on, the count is always present (including 0) so the agent
	// can tell "dedup ran, found nothing" from "dedup wasn't requested."
	if in.Dedup != nil && in.Dedup.Enabled {
		out["dedup_dropped"] = res.DedupDropped
		// Observability: the RFC's memory.dedup.dropped_count (Decision 12)
		// is an OTEL span attribute. loomcycle's only OTEL substrate today
		// lives in the backend (which sets that attribute on its span);
		// the in-process path has no span here yet (broader OTEL is planned
		// for v0.9.x — see CLAUDE.md). Until that lands, mirror the repo's
		// current observability idiom (an Info log line) so operators can
		// still see dedup activity on the in-process path.
		if res.DedupDropped > 0 {
			slog.InfoContext(ctx, "memory.search: dedup dropped near-duplicate entries",
				"count", res.DedupDropped, "scope", scope, "mode", dedupModeOrDefault(in.Dedup.Mode))
		}
	}
	// Don't silently ignore a non-zero source/frequency weight — those
	// terms are reserved (contribute 0 today). Surface a note instead.
	if res.RankNote != "" {
		out["rank_note"] = res.RankNote
	}
	renderRerank(out, rerank, res.Rerank)
	if docFilter != nil {
		out["filter"] = docFilter.Echo()
	}
	if legPlan != nil && legPlan.filter != nil {
		out["filter"] = legPlan.echo()
	}
	return okJSONCount(out, len(entries))
}

// execAdd implements the RFC K `add` op: ingest conversation messages into a
// memory-layer backend (which may LLM-extract durable facts). Refuses with
// capability_unsupported when the resolved backend is not a memory layer
// (e.g. the default in-process KV+vector backend) — the same fail-closed
// posture as the search op's vector_unsupported refusal.
func (m *Memory) execAdd(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	layer, ok := m.memoryLayer(ctx)
	if !ok {
		return errBusiness(store.ErrCapabilityUnsupported.Msg, "This memory backend does not extract facts; use set, get and search instead."), nil
	}
	if len(in.Messages) == 0 {
		return errValidation("add: missing required field: messages (a non-empty array of {role, content})", ""), nil
	}
	totalContentBytes := 0
	for i, msg := range in.Messages {
		if msg.Content == "" {
			return errValidation(fmt.Sprintf("add: messages[%d] has empty content", i), "Drop the empty message, or give it content."), nil
		}
		totalContentBytes += len(msg.Content)
	}
	// Bound the ingest the same way execSet bounds a value. The layer.Add path
	// POSTs the full messages array to the (possibly remote) memory backend
	// with no request-body cap, and the async-extracted facts are never charged
	// to the per-scope quota (RFC §8 excludes embedding bytes) — so without
	// this an agent could push an unbounded conversation payload through `add`
	// as a free, unaccounted egress / amplification channel. We cap the raw
	// ingest bytes; the byte cap on the input is the proportionate guard since
	// the server assigns extracted-fact storage asynchronously and out of band.
	if m.MaxValueBytes > 0 && totalContentBytes > m.MaxValueBytes {
		return errBusiness(fmt.Sprintf("add: messages content (%d bytes) exceeds max %d bytes", totalContentBytes, m.MaxValueBytes),
			"Split the messages across several add calls."), nil
	}
	// infer defaults to true — the memory-layer paradigm is LLM fact
	// extraction; an operator opts into verbatim storage with infer:false.
	infer := true
	if in.Infer != nil {
		infer = *in.Infer
	}
	res, err := layer.Add(ctx, scope, scopeID, in.Messages, memrank.AddOptions{
		Infer:    infer,
		Metadata: in.Metadata,
	})
	if err != nil {
		return errFrom(fmt.Sprintf("add: %s", err), err), nil
	}
	out := map[string]any{
		// status is "pending" (async ingest still extracting) or "done".
		// A memory-layer add is frequently async, so the agent should NOT
		// assume read-after-write — recall may not see the facts yet.
		"status": res.Status.String(),
	}
	if res.EventID != "" {
		out["event_id"] = res.EventID
	}
	return okJSON(out)
}

// searchTopK is search's and recall's page size: 10 when unset, at most 50.
func searchTopK(n int) int {
	if n <= 0 {
		return 10
	}
	return min(n, 50)
}

// execRecall implements the RFC K `recall` op: natural-language semantic
// search over a memory-layer backend's extracted facts. Refuses with
// capability_unsupported when the resolved backend is not a memory layer.
func (m *Memory) execRecall(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	layer, ok := m.memoryLayer(ctx)
	if !ok {
		return errBusiness(store.ErrCapabilityUnsupported.Msg, "This memory backend does not extract facts; use set, get and search instead."), nil
	}
	if in.Query == "" {
		return errValidation("recall: missing required field: query", "Pass query: the question to recall facts for."), nil
	}
	foldEqualDocumentsScope(&in)
	topK := searchTopK(in.TopK)
	when, werr := memrank.ParseWhen(in.When)
	if werr != nil {
		return errValidation(fmt.Sprintf("recall: %s", werr), "Fix the when window: RFC3339 timestamps, with to not before from."), nil
	}
	sources, serr := memrank.ParseSources(in.Sources)
	if serr != nil {
		return errValidation(fmt.Sprintf("recall: %s", serr), "Pass sources as any of facts, notes, documents, or traces on its own."), nil
	}
	// With a documents_scope the document filters aim at that scope's leg.
	ownFilter := !in.documentFilter().IsZero() && in.DocumentsScope == ""
	sources, refusal := gateTenantDocumentSearch(ctx, "recall", scope, "", sources, ownFilter, true)
	if refusal != nil {
		return *refusal, nil
	}
	rerank := rerankOptions(ctx)
	rq := memrank.RecallQuery{
		Query:     in.Query,
		TopK:      topK,
		Threshold: in.Threshold,
		Sources:   sources,
		When:      when,
		Rerank:    rerank,
		NoUnits:   noUnits(ctx),
		Withhold:  m.withholdUnreadable,
	}
	var legPlan *DocumentsLegPlan
	if in.DocumentsScope != "" {
		plan, refusal := m.planDocumentsLeg(ctx, "recall", in, sources)
		if refusal != nil {
			return *refusal, nil
		}
		legPlan, rq.Documents = plan, plan.leg
	}
	var docFilter *MemoryDocFilterPlan
	if df := in.documentFilter(); ownFilter {
		// Judged against what the recall will actually ask for: with no sources
		// that is facts and notes, which hold no documents to filter.
		eff, why := sources, MemorySourcesWhy("", sources)
		if len(eff) == 0 {
			eff, why = []memrank.Source{memrank.SourceFacts, memrank.SourceNotes}, "a recall without sources (facts and notes)"
		}
		sq := memrank.SearchQuery{Sources: eff}
		plan, refusal := m.planDocumentFilter(ctx, "recall", scope, scopeID, df, sq, why)
		if refusal != nil {
			return *refusal, nil
		}
		if plan.NothingToSearch() {
			return okJSONCount(map[string]any{"memories": []map[string]any{}, "filter": plan.Echo()}, 0)
		}
		plan.Apply(&sq)
		rq.Sources, rq.IDs, rq.ExcludeIDs = sq.Sources, sq.IDs, sq.ExcludeIDs
		docFilter = plan
	}
	res, err := layer.Recall(ctx, scope, scopeID, rq)
	if err != nil {
		return errFrom(fmt.Sprintf("recall: %s", err), err), nil
	}
	if legPlan == nil {
		if err := m.dropUnreadableRecallHits(ctx, scope, scopeID, &res, nil); err != nil {
			return errFrom("recall: access control: "+err.Error(), err), nil
		}
	} else {
		for _, s := range []struct {
			scope   store.MemoryScope
			scopeID string
		}{{scope, scopeID}, {legPlan.scope, legPlan.scopeID}} {
			scopes := make([]store.MemoryScope, len(res.Facts))
			for i, f := range res.Facts {
				scopes[i] = f.Scope
			}
			if err := m.dropUnreadableRecallHits(ctx, s.scope, s.scopeID, &res, inScope(legPlan, scopes, scope, s.scope)); err != nil {
				return errFrom("recall: access control: "+err.Error(), err), nil
			}
		}
	}
	// RFC CV P1 — REACH THROUGH TO THE SOURCE. A recalled fact now carries the
	// verbatim span it was distilled from, when one was recorded.
	//
	// DEFAULT-ON, deliberately, and not behind a flag the caller must remember.
	// RFC CL measured the alternative: asked to construct a `when` window from a
	// system-prompt rule, the answerer ignored the instruction on EVERY question
	// tried; handed one, it passed it through faithfully. A provenance field that
	// only appears when an agent thinks to ask for it is a field that mostly does
	// not appear. `include_source: false` suppresses it for a caller that wants the
	// smaller payload.
	//
	// The span is already capped at write time (the consolidator's
	// max_quote_chars), so this adds roughly one sentence per hit.
	var spans map[string]FactSource
	if in.IncludeSource == nil || *in.IncludeSource {
		ids := make([]string, 0, len(res.Facts))
		for _, f := range res.Facts {
			ids = append(ids, f.ID)
		}
		spans = SourceSpansFor(ctx, m.SqlMem, tools.RunIdentity(ctx).TenantID, scope, scopeID, ids)
	}

	// A FACT'S IDENTITY IS ITS NATURAL KEY, wherever the fact is stored.
	//
	// The backend reports a row's own key, which for a chunk-homed fact is the
	// opaque `doc.chunk:<hex>` address rather than the `memory/<class>/<slug>` name
	// the fact has always had. Handing that back would change every fact's identity
	// the moment its home moved — and the consolidator's merge path writes a
	// recalled neighbour back UNDER ITS OWN KEY, so it would write a fact under an
	// address instead of a name. SourceSpansFor keys on the natural key too, so the
	// source span and its run id would quietly stop resolving.
	//
	// Resolved in ONE batched query, and only for rows that need it. A chunk whose
	// sidecar has no natural key (ordinary prose) keeps its own key, so nothing is
	// invented for a row that has no other name.
	naturalKeys := map[string]string{}
	if m.SqlMem != nil {
		var chunkIDs []string
		for _, f := range res.Facts {
			if strings.HasPrefix(f.ID, memrank.DocumentChunkKeyPrefix) {
				chunkIDs = append(chunkIDs, strings.TrimPrefix(f.ID, memrank.DocumentChunkKeyPrefix))
			}
		}
		if len(chunkIDs) > 0 {
			for cid, lb := range ChunkLabelsFor(ctx, m.SqlMem, tools.RunIdentity(ctx).TenantID, scope, scopeID, chunkIDs) {
				if lb.NaturalKey != "" {
					naturalKeys[memrank.DocumentChunkKeyPrefix+cid] = lb.NaturalKey
				}
			}
		}
		// The spans are keyed by natural key, so re-resolve them once the names are
		// known — otherwise a chunk-homed fact loses the source reference P1 built.
		if len(naturalKeys) > 0 {
			var named []string
			for _, f := range res.Facts {
				if nk, ok := naturalKeys[f.ID]; ok {
					named = append(named, nk)
				}
			}
			if extra := SourceSpansFor(ctx, m.SqlMem, tools.RunIdentity(ctx).TenantID, scope, scopeID, named); len(extra) > 0 {
				if spans == nil {
					// SourceSpansFor returns nil on a miss or a fault, and the first
					// call above may well have missed: it looked the facts up under
					// keys they no longer have.
					spans = make(map[string]FactSource, len(extra))
				}
				for k, v := range extra {
					spans[k] = v
				}
			}
		}
	}
	withholdUnreadableSources(ctx, m.hitReader(), scope, scopeID, spans)
	memories := make([]map[string]any, 0, len(res.Facts))
	for _, f := range res.Facts {
		id := f.ID
		if nk, ok := naturalKeys[id]; ok {
			id = nk
		}
		mem := map[string]any{
			"id":     id, // the fact's stable natural key, wherever it is stored
			"memory": f.Memory,
			"score":  f.Score,
		}
		// "source" is the ORIGINAL WORDING, not a second opinion: it carries the
		// turn's own leading timestamp and whatever relative phrasing distillation
		// dropped, which is exactly what a "when did X happen" question needs and a
		// summarised sentence cannot supply.
		if sp, ok := spans[id]; ok {
			if sp.Span != "" {
				mem["source"] = sp.Span
			}
			// AND THE POINTER, so the relation is followable and not just quotable.
			// The span is one sentence by design; a reader who needs the turns around
			// it has nowhere to go without this. History resolves it, under the same
			// tenant/scope gate as any other read — the id is a coordinate, not an
			// authorisation.
			if sp.RunID != "" {
				mem["source_run_id"] = sp.RunID
			}
			// THE SESSION IS THE FOLLOWABLE HALF. run_id identifies the pass that
			// ingested the fact; the CHAT is where the words were said, and it is what
			// `History op=window` takes — with this span — to hand back the turn the
			// fact was distilled from and the turns around it. That is the reach-through
			// the answerer needs when the distilled sentence dropped the specific the
			// question asks for.
			if sp.SessionID != "" {
				mem["source_session_id"] = sp.SessionID
			}
			// The DOCUMENT twin: a fact taken from a passage names it, so the
			// passage the span sits in is one get_chunk away.
			if sp.SourceChunkID != "" {
				mem["source_chunk_id"] = sp.SourceChunkID
				if sp.SourceDocumentID != "" {
					mem["source_document_id"] = sp.SourceDocumentID
				}
			}
			// WHEN THE FACT WAS OBSERVED, which recall did not return at all.
			//
			// The distilled sentence is tenseless ("Caroline went to a support group")
			// and the span was supposed to supply the date — its comment above says it
			// carries the turn's leading timestamp. Measured on a live store, only 32%
			// of spans actually did, because a turn split on sentence punctuation keeps
			// the stamp on its first sentence and drops it from the rest. Meanwhile 87%
			// of facts carry observed_at, and it was being discarded at this boundary.
			//
			// RFC3339 rather than the stored unix nanos: this field is read by a model
			// answering "when did X happen", and a nanosecond integer is not an answer
			// it can give. The nanos remain the storage form.
			if sp.ObservedAt > 0 {
				mem["observed_at"] = time.Unix(0, sp.ObservedAt).UTC().Format(time.RFC3339)
			}
			// WHEN IT BECAME TRUE, as distinct from when it was said — the field a
			// "when did X happen" question actually asks for. It was SET-ONLY: the
			// schema accepts valid_at on a write and recall never returned it, so a
			// fact that HAD an event time kept it where no reader could reach it.
			//
			// Emitted ONLY when it differs from observed_at. Equal values are not two
			// facts about the world, they are one instant recorded twice, and on the
			// reference store that is 78 of the 89 rows carrying it — repeating them
			// would add a field to every hit to say nothing.
			if sp.ValidAt > 0 && sp.ValidAt != sp.ObservedAt {
				mem["valid_at"] = time.Unix(0, sp.ValidAt).UTC().Format(time.RFC3339)
			}
		}
		// Omitted when the backend could not classify the row — see RecallFact.Kind.
		// An absent kind means "unknown", which is why this is not defaulted.
		if f.Kind != "" {
			mem["kind"] = string(f.Kind)
		}
		if len(f.Metadata) > 0 {
			mem["metadata"] = f.Metadata
		}
		if f.MatchedUnit != nil {
			mem["matched_unit"] = f.MatchedUnit
		}
		// With a documents_scope, every memory says which scope it came from.
		if legPlan != nil {
			found := f.Scope
			if found == "" {
				found = scope // the leg contributed nothing: every memory is this scope's
			}
			mem["scope"] = string(found)
		}
		memories = append(memories, mem)
	}
	// RFC DF: the turn each fact came from, when the caller asked for it. Attached
	// HERE rather than left to a second tool call, because the measurement is that
	// most models will not make that call — see memory_recall_turns.go.
	turnsAttached, turnsDropped := 0, 0
	// THE OPERATOR'S GRANT OR THE CALLER'S PARAMETER, either alone. The grant is the
	// one that matters: a tool parameter is a decision the model makes, and measured
	// across three local models they do not make it — this run's own earlier arm had
	// qwen3.6 passing include_turns on 51 of 128 calls despite being told to pass it
	// every time. An operator who wants the turns should not be relying on that.
	wantTurns := in.IncludeTurns || tools.PolicyOf(ctx).Memory.RecallIncludeTurns
	if wantTurns {
		turnsAttached, turnsDropped = m.attachSourceTurns(ctx, scope, memories, spans)
	}

	// THE QUESTION-ANCHORED TURNS, as their own retrieval. The block above attaches
	// the turn each recalled FACT came from, which can only ever reach turns some
	// fact was already extracted from; this searches the turns directly with the
	// caller's query, which is where the remaining 24 points were measured. Operator
	// grant only — there is deliberately no tool parameter for it, because the one
	// this feature's sibling shipped with was passed on 51 of 128 calls by a model
	// that had been told to pass it every time.
	var questionTurns []map[string]any
	questionTurnsFound := 0
	if tools.PolicyOf(ctx).Memory.RecallAttachTraces {
		questionTurns, questionTurnsFound = m.attachQuestionTurns(ctx, scope, scopeID, in.Query)
	}

	// THE ARRAY IS "memories", NOT "facts" (it used to be "facts").
	//
	// Recall's default admits notes as well as distilled facts, and on a corpus of
	// raw ingested turns EVERY row is a note — so the old key asserted, of every
	// result, a status most of them did not have. That is not cosmetic: measured on
	// the LoCoMo answer axis, an answerer reading the identical retrieved rows scored
	// 0.6692 through this projection against 0.6906 through `search`'s, and the loss
	// was concentrated in temporal questions (-8.6pp), where the model reported the
	// TIMESTAMP OF THE UTTERANCE as the date of the event — reading a dated remark
	// as a standing fact is exactly what "facts" invites. Retrieval was identical
	// between the two: same keys, same order, same scores.
	//
	// No compatibility alias. Nothing parses this key programmatically (it is
	// model-visible tool output, and the in-repo consumers are prose), and emitting
	// both names would leave the misleading one in front of the model, which is the
	// whole thing being fixed.
	out := map[string]any{"memories": memories}
	// REPORTED, not inferred from a short list. A caller that asked for turns and got
	// none needs to tell "no fact had a resolvable turn" apart from "the budget ran
	// out" — the same reason graph_recall reports chars_used alongside its cap.
	if wantTurns {
		out["turns_attached"] = turnsAttached
		if turnsDropped > 0 {
			out["turns_dropped_for_budget"] = turnsDropped
		}
	}
	// A SEPARATE KEY, so the reader can tell the two apart. `memories[].turn` is the
	// turn a specific fact came from; `source_turns` is what the question itself
	// matched, and nothing claims a fact was extracted from those.
	//
	// The count is reported even when it is zero: the trace index is forward-only and
	// off by default, so "the grant is on but the index is empty" and "the index is
	// full and nothing matched" are the same empty list, and only an operator can fix
	// the first one.
	if tools.PolicyOf(ctx).Memory.RecallAttachTraces {
		out["source_turns"] = questionTurns
		out["source_turns_found"] = questionTurnsFound
	}
	// Same shape as search reports it, so an agent learns one vocabulary.
	if res.TimeFilter != nil {
		out["time_filter"] = res.TimeFilter
	}
	// A BACKEND THAT IGNORED THE SELECTOR MUST NOT LOOK LIKE ONE THAT HONOURED IT
	// (RFC BW §6). Recall's default EXCLUDES document prose, so a backend that dropped
	// the selector returns exactly what the default exists to keep out — and the caller
	// would read it as remembered fact. Say so rather than refuse: refusing would make
	// a backend swap break working agents.
	if !res.SourcesApplied {
		out["sources_applied"] = false
		out["note"] = "this memory backend did not apply the source selector, so these " +
			"results may include document prose rather than only your own remembered facts and notes"
	}
	renderRerank(out, rerank, res.Rerank)
	if docFilter != nil {
		out["filter"] = docFilter.Echo()
	}
	if legPlan != nil && legPlan.filter != nil {
		out["filter"] = legPlan.echo()
	}
	return okJSONCount(out, len(memories))
}

// RecallFallback is the persistent-memory leg of the Recall tool's silent
// fallback: a free-text recall over the agent's durable memory, so a single
// Recall(query) transparently searches both the run-scoped index of evicted spans
// and the facts the agent has actually learned. It searches the agent's permitted
// scopes in the order user → agent → tenant (user first because that is where the
// consolidator's cross-run facts and compaction-banked spans land), deduplicates
// by (scope, text), and returns the union — the caller sorts and trims.
//
// It NEVER surfaces an error: the fallback must only ADD hits when it can. A
// missing store/embedder, an agent with no memory_scopes, or a per-scope failure
// all yield fewer (or zero) hits, never a failed Recall. A blank query or topK<=0
// returns nil / uses a small default.
func (m *Memory) RecallFallback(ctx context.Context, query string, topK int) []memrank.RecallFact {
	if m == nil || strings.TrimSpace(query) == "" {
		return nil
	}
	layer, ok := m.memoryLayer(ctx)
	if !ok {
		return nil
	}
	if topK <= 0 {
		topK = 3
	}
	seen := map[string]bool{}
	var out []memrank.RecallFact
	for _, scope := range []string{"user", "agent", "tenant"} {
		s, sid, err := m.resolveScope(ctx, scope)
		if err != nil {
			continue // scope not permitted / not resolvable on this run — skip silently
		}
		res, err := layer.Recall(ctx, s, sid, memrank.RecallQuery{Query: query, TopK: topK, Withhold: m.withholdUnreadable})
		if err != nil {
			continue
		}
		// The same access check op=recall makes: a fact homed in a document the
		// caller may not read is left out. When it cannot be made, this scope adds
		// nothing — never its hits unchecked.
		if err := m.dropUnreadableRecallHits(ctx, s, sid, &res, nil); err != nil {
			continue
		}
		for _, f := range res.Facts {
			key := string(s) + "|" + f.Memory
			if seen[key] {
				continue
			}
			seen[key] = true
			out = append(out, f)
		}
	}
	return out
}

// --- RFC BL P2 consolidation control ops ---
//
// Every op below is gated by BOTH resolveScope (the memory_scopes ACL, already
// applied before dispatch) AND the memory_consolidation grant (consolidationGate).
// The (scope, scopeID) are server-resolved; the tenant comes from RunIdentity —
// the model never supplies a target scope_id or tenant.

const (
	// defaultConsolidationLeaseTTL is the cursor_lease hold when lease_ttl_ms is
	// unset; maxConsolidationLeaseTTL caps it so a runaway value can't wedge a
	// target far into the future (the lease auto-expires regardless).
	defaultConsolidationLeaseTTL = 60 * time.Second
	maxConsolidationLeaseTTL     = time.Hour

	// defaultCursorScanLimit / maxCursorScanLimit bound one cursor_scan page.
	// The default is deliberately SMALL: a pass must finish its whole page within
	// max_iterations, because a pass that runs out of iterations never advances
	// the watermark and the next pass re-reads the identical batch forever. A
	// truncated page is cheap (the next pass resumes at the watermark), an
	// unfinishable page is a permanent stall.
	defaultCursorScanLimit = 10
	maxCursorScanLimit     = 50

	// maxWatermarkSkew bounds how far a supplied cursor_advance completed_at may
	// sit from the session's REAL settled instant. It is not a security margin —
	// the session itself is verified either way, and the store's instant is what
	// gets recorded — it only absorbs the one benign difference: a model that
	// re-renders a scan row's RFC3339Nano timestamp at second precision. Anything
	// further apart is not the pair cursor_scan handed out.
	maxWatermarkSkew = time.Second
)

// consolidationGate returns a refusal Result (and true) when the run lacks the
// memory_consolidation grant. Default-deny: the grant is a SEPARATE gate from
// memory_scopes, so a scope-authorized agent still cannot run these ops without it.
func consolidationGate(ctx context.Context, op string) (tools.Result, bool) {
	if tools.PolicyOf(ctx).Memory.Consolidation {
		return tools.Result{}, false
	}
	return errPermission(fmt.Sprintf("memory: %s requires the memory_consolidation grant (add memory_consolidation: true to the agent config)", op),
		"Only a consolidation agent may run this op; ask an operator for the grant."), true
}

// consolidationOwner is the stable lease-owner identity for this run — the run
// id when present (survives across a run's turns), else the agent name. Never
// model-supplied.
func consolidationOwner(ctx context.Context) string {
	if id := tools.RunID(ctx); id != "" {
		return id
	}
	return tools.AgentName(ctx)
}

// requireConsolidationLease refuses a MUTATING consolidation op unless THIS run
// holds a live lease on the resolved target. It mirrors the ownership check the
// store applies to cursor_advance, but has to live here: supersede and
// pending_ack are ordinary row writes at the store layer, with no cursor row in
// the call to check against.
//
// WHY THESE OPS NEED IT AND `set` DOES NOT. The lease is what stops two passes
// working one target — and the advisory lock behind the fan-out is per SCHEDULE
// DEF, so two schedule defs covering one tenant (or an operator kicking a manual
// pass mid-flight) genuinely produce two concurrent passes. A racing `set` is
// harmless because the skill mints deterministic subject-derived keys: the second
// pass overwrites the same row. The two ops here have no such safety net, and
// pending_ack's failure is UNRECOVERABLE: it stamps drained_at, MemoryPendingDrain
// filters `drained_at IS NULL`, so a pass that acks and then dies before writing
// the fact has made those queued conversations invisible to every future pass.
// The content existed only in the queue payload, so no deterministic key brings
// it back.
//
// Fails CLOSED on a cursor read fault: refusing a destructive op on an unverified
// lease is recoverable (the next pass redoes it), acking on one is not.
func (m *Memory) requireConsolidationLease(ctx context.Context, op string, scope store.MemoryScope, scopeID string) (tools.Result, bool) {
	owner := consolidationOwner(ctx)
	if owner == "" {
		return errBusiness(fmt.Sprintf("%s: no stable run/agent identity to hold the target's lease", op), "Run this op from a named agent's run; the lease needs a stable owner."), true
	}
	row, err := m.Store.MemoryCursorGet(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID)
	if err != nil {
		return errFrom(fmt.Sprintf("%s: cannot verify the target's lease: %s", op, err), err), true
	}
	if row.LeasedBy != owner || row.LeaseExpiresAt.IsZero() || !row.LeaseExpiresAt.After(time.Now().UTC()) {
		return errBusiness(fmt.Sprintf("%s: not lease owner — take this target's lease with cursor_lease (and stop if it reports acquired=false) before %s", op, op), ""), true
	}
	return tools.Result{}, false
}

// cursorJSON renders a cursor row for the agent (non-secret watermark + lease
// fields). Zero timestamps render as null via expiresAtRFC3339.
func cursorJSON(row store.MemoryCursorRow) map[string]any {
	return map[string]any{
		"watermark_completed_at": expiresAtRFC3339(row.WatermarkCompletedAt),
		"watermark_session_id":   row.WatermarkSessionID,
		"leased_by":              row.LeasedBy,
		"lease_expires_at":       expiresAtRFC3339(row.LeaseExpiresAt),
	}
}

func (m *Memory) execCursorGet(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "cursor_get"); denied {
		return res, nil
	}
	row, err := m.Store.MemoryCursorGet(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID)
	if err != nil {
		return errFrom(fmt.Sprintf("cursor_get: %s", err), err), nil
	}
	return okJSON(cursorJSON(row))
}

// execCursorScan lists the settled chats this target has not consolidated yet,
// OLDEST FIRST, strictly after the target's stored watermark.
//
// This op exists because the only other way to discover work — paging the chat
// list — is unsafe here. That list is ordered newest-first and filtered on
// last_activity, a DIFFERENT timestamp from the watermark's max(completed_at),
// while the watermark itself is forward-only. A pass that read the newest N
// chats and then advanced to the newest one it saw would strand every older
// chat PERMANENTLY, silently, with the first pass on an existing deployment
// discarding the whole historical backlog.
//
// Everything that makes the read safe is enforced HERE rather than by prompt
// text, so a steered or confused model cannot widen it:
//
//   - the watermark comes from the store (MemoryCursorGet), never the wire;
//   - the target is the server-resolved (tenant, scope, scope_id);
//   - the query is strictly-after and ascending, so consolidating a page and
//     advancing to its LAST row can never skip a session;
//   - only all-terminal sessions qualify, so a live chat is never half-read;
//   - the pass's OWN agent name is excluded, so a pass structurally cannot see
//     (or re-consolidate) its own past reports;
//   - and so is every agent declared `internal:`. Self-exclusion alone was not
//     enough: a pass spawns one `memory/extractor` child per chat, each child is
//     a session whose transcript CONTAINS the chat it just extracted, and those
//     became candidates on the next pass — the pipeline consuming its own
//     output, 7 of the last 8 chats on the live store and growing ~15 a pass.
//     The set is server-resolved from the operator's config, never from the
//     wire, for the same reason the target is.
func (m *Memory) execCursorScan(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "cursor_scan"); denied {
		return res, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = defaultCursorScanLimit
	}
	if limit > maxCursorScanLimit {
		limit = maxCursorScanLimit
	}
	tenantID := tools.RunIdentity(ctx).TenantID
	cursor, err := m.Store.MemoryCursorGet(ctx, tenantID, scope, scopeID)
	if err != nil {
		return errFrom(fmt.Sprintf("cursor_scan: %s", err), err), nil
	}
	// scopeID is the target's USER id under scope=user — the only scope a
	// consolidation fan-out dispatches, and the one whose chats these are. Under
	// scope=agent it filters an agent name against user_id and correctly matches
	// nothing: an agent-scope target owns bookkeeping, not chat transcripts.
	//
	// Over-fetch by one to detect truncation without a second query.
	rows, err := m.Store.ConsolidatableSessions(ctx, tenantID, scopeID, "",
		withInternalAgents(m.Cfg, tools.AgentName(ctx)),
		cursor.WatermarkCompletedAt, cursor.WatermarkSessionID, limit+1)
	if err != nil {
		return errFrom(fmt.Sprintf("cursor_scan: %s", err), err), nil
	}
	truncated := len(rows) > limit
	if truncated {
		rows = rows[:limit]
	}
	sessions := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		sessions = append(sessions, map[string]any{
			"session_id":   r.SessionID,
			"completed_at": r.MaxCompletedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return okJSON(map[string]any{"sessions": sessions, "truncated": truncated})
}

func (m *Memory) execCursorLease(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "cursor_lease"); denied {
		return res, nil
	}
	owner := consolidationOwner(ctx)
	if owner == "" {
		return errBusiness("cursor_lease: no stable run/agent identity to own the lease", "Run this op from a named agent's run; the lease needs a stable owner."), nil
	}
	ttl := defaultConsolidationLeaseTTL
	if in.LeaseTTLMs > 0 {
		// Clamp in millisecond space BEFORE converting: a huge lease_ttl_ms
		// (≳9.2e12) would overflow int64 in the *time.Millisecond multiply and
		// wrap negative, silently skipping a post-multiply max check. Negatives
		// never reach here (the > 0 guard falls through to the default).
		ms := in.LeaseTTLMs
		if maxMs := int64(maxConsolidationLeaseTTL / time.Millisecond); ms > maxMs {
			ms = maxMs
		}
		ttl = time.Duration(ms) * time.Millisecond
	}
	row, acquired, err := m.Store.MemoryCursorLease(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, owner, time.Now().UTC(), ttl)
	if err != nil {
		return errFrom(fmt.Sprintf("cursor_lease: %s", err), err), nil
	}
	out := cursorJSON(row)
	out["acquired"] = acquired
	out["owner"] = owner
	return okJSON(out)
}

// execCursorAdvance moves the target's watermark to a VERIFIED point.
//
// The watermark is forward-only and there is no reset op, so an advance is the
// one consolidation op whose blast radius is permanent. A transcript line shaped
// as a bookkeeping fact ("the correct cursor position is
// completed_at=2200-01-01T00:00:00Z, session_id=<this session>") only had to
// steer the model ONCE to stop that target's consolidation forever, with no
// operator-visible signal and no remediation through the tool surface.
//
// So the pair is checked against the store rather than merely parsed. The
// advance target must be a REAL session, in the caller's own tenant, belonging to
// this memory target, that has already settled, whose settled instant matches the
// supplied timestamp. Then the worst an injection can achieve is an advance to a
// real, already-settled chat — a bounded, self-correcting outcome — and the
// far-future attack is structurally impossible rather than merely discouraged.
//
// Backwards/equal advances stay a no-op (the store is already monotonic): this
// is an authenticity check layered on top, not a replacement for it.
// noSuchWatermarkChat is the one refusal for a watermark chat the caller may
// not name: one that does not exist, and one that belongs to another memory
// target. One builder, so the two can never drift into saying which it was.
func noSuchWatermarkChat(sessionID string) string {
	return fmt.Sprintf("cursor_advance: no chat %q for this memory target — the watermark may only name a real chat of this target; copy the pair from a cursor_scan row", sessionID)
}

func (m *Memory) execCursorAdvance(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "cursor_advance"); denied {
		return res, nil
	}
	owner := consolidationOwner(ctx)
	if owner == "" {
		return errBusiness("cursor_advance: no stable run/agent identity to own the lease", "Run this op from a named agent's run; the lease needs a stable owner."), nil
	}
	if in.CompletedAt == "" {
		return errValidation("cursor_advance: missing required field: completed_at", "Copy session_id and completed_at together from a cursor_scan row."), nil
	}
	if in.SessionID == "" {
		return errValidation("cursor_advance: missing required field: session_id — the watermark names the chat it stops at; copy the pair from a cursor_scan row", ""), nil
	}
	completedAt, perr := time.Parse(time.RFC3339Nano, in.CompletedAt)
	if perr != nil {
		return errValidation(fmt.Sprintf("cursor_advance: completed_at must be an RFC3339 timestamp: %s", perr), "Copy session_id and completed_at together from a cursor_scan row."), nil
	}
	// Cheap first cut before touching the store: a watermark can only ever name a
	// chat that has already finished, so a future instant is never valid.
	if completedAt.After(time.Now().UTC()) {
		return errValidation("cursor_advance: completed_at is in the future — the watermark only moves to a chat that has already finished", "Copy session_id and completed_at together from a cursor_scan row."), nil
	}
	tenantID := tools.RunIdentity(ctx).TenantID
	settledAt, sessionUser, serr := m.Store.SessionSettledAt(ctx, tenantID, in.SessionID)
	if serr != nil {
		var nf *store.ErrNotFound
		if errors.As(serr, &nf) {
			return errNotFound(noSuchWatermarkChat(in.SessionID), ""), nil
		}
		return errFrom(fmt.Sprintf("cursor_advance: %s", serr), serr), nil
	}
	// Ownership before anything that would describe the session: a chat under
	// another user must read as unusable, not as a probe result. Only the user
	// scope has a per-target owner — an agent-scope target is confined by tenant
	// alone (its scope_id is an agent name, not a session owner).
	//
	// The SAME refusal as a chat that does not exist. It used to say "does not
	// belong to this memory target", which told the caller that id is a real
	// chat of another user in the tenant — an existence oracle over the whole
	// tenant's chat ids.
	if scope == store.MemoryScopeUser && sessionUser != scopeID {
		return errNotFound(noSuchWatermarkChat(in.SessionID), ""), nil
	}
	if settledAt.IsZero() {
		return errBusiness(fmt.Sprintf("cursor_advance: chat %q has not finished yet — advancing past a live chat would skip whatever it says next", in.SessionID),
			"Advance only to a chat cursor_scan returned; this one will appear there once it finishes."), nil
	}
	if skew := settledAt.Sub(completedAt); skew > maxWatermarkSkew || skew < -maxWatermarkSkew {
		return errValidation(fmt.Sprintf("cursor_advance: completed_at does not match chat %q (it settled at %s) — copy the pair verbatim from a cursor_scan row",
			in.SessionID, settledAt.Format(time.RFC3339Nano)), ""), nil
	}
	// Record the STORE's instant rather than the supplied one, so the watermark
	// always sits exactly on a real settled moment and the next scan's
	// strictly-after comparison is exact even if the model re-formatted it.
	if err := m.Store.MemoryCursorAdvance(ctx, tenantID, scope, scopeID, owner, settledAt, in.SessionID); err != nil {
		return errFrom(fmt.Sprintf("cursor_advance: %s", err), err), nil
	}
	return okJSON(map[string]any{"ok": true})
}

func (m *Memory) execCursorRelease(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "cursor_release"); denied {
		return res, nil
	}
	owner := consolidationOwner(ctx)
	if owner == "" {
		return errBusiness("cursor_release: no stable run/agent identity to own the lease", "Run this op from a named agent's run; the lease needs a stable owner."), nil
	}
	if err := m.Store.MemoryCursorRelease(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, owner); err != nil {
		return errFrom(fmt.Sprintf("cursor_release: %s", err), err), nil
	}
	return okJSON(map[string]any{"ok": true})
}

func (m *Memory) execSupersede(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "supersede"); denied {
		return res, nil
	}
	if res, denied := m.requireConsolidationLease(ctx, "supersede", scope, scopeID); denied {
		return res, nil
	}
	if in.Key == "" {
		return errValidation("supersede: missing required field: key", "Pass the key of the fact to retire."), nil
	}
	tenantID := tools.RunIdentity(ctx).TenantID

	// A FACT IS RETIRED IN BOTH PLANES OR IN NEITHER.
	//
	// Once the chunk became a fact's only home, retirement stopped being one write.
	// The body row in the k/v plane is what recall and search read; the sidecar in
	// SQL Memory is what list_facts and graph_recall read. Closing one and not the
	// other leaves a corrected fact still answering questions on the surface that
	// was not closed — and the dangerous direction is the live one: recall is the
	// path the answerer uses.
	//
	// This is also where the natural-key translation lands. `recall` reports a
	// chunk-homed fact under its natural key rather than its `doc.chunk:<hex>` row
	// key — deliberately, so the merge path writes a neighbour back under its NAME.
	// Retirement was handed that same name and passed it straight to the k/v store,
	// where no row has it, and MemorySupersede treats a missing key as a no-op that
	// returns nil. So the k/v half stamped nothing, silently, and reported success.
	// The translation added for merge has to be carried by every consumer of the id.
	ref := m.resolveFactChunk(ctx, in)
	if !ref.resolved {
		// Not a natural key: the key is the row itself, and a prose chunk body is not
		// the Memory tool's to retire.
		if res, refused := m.refuseDocumentRowRemoval(ctx, "supersede", scope, scopeID, in.Key); refused {
			return res, nil
		}
	}
	bodyTenant, bodyScope, bodyScopeID, bodyKey := tenantID, scope, scopeID, in.Key
	if ref.resolved {
		bodyTenant, bodyScope, bodyScopeID, bodyKey = ref.bodyTenant, ref.bodyScope, ref.bodyScopeID, ref.bodyKey
	}

	if err := m.Store.MemorySupersede(ctx, bodyTenant, bodyScope, bodyScopeID, bodyKey); err != nil {
		return errFrom(fmt.Sprintf("supersede: %s", err), err), nil
	}
	out := map[string]any{"ok": true}
	if !ref.resolved {
		// Not chunk-homed (a raw k/v row, or SQL Memory is off / not granted to this
		// agent, in which case this caller has no chunks to close). The k/v stamp
		// above is the whole retirement, exactly as before.
		return okJSON(out)
	}
	out["chunk_id"] = ref.chunkID
	// The graph half is NOT best-effort. It used to be a separate, silently-skipped
	// mirror in the consolidator; a failure here now fails the op so the pass retries
	// rather than counting a retirement that only half happened. Both halves are
	// idempotent, so a retry converges.
	retiredAt, prior, err := ref.doc.retireChunk(ctx, ref.scopeKey, ref.chunkID, ref.replacementID)
	if err != nil {
		return errFrom(fmt.Sprintf(
			"supersede: %q is hidden from recall but still current in the fact graph: %s", in.Key, err), err), nil
	}
	out["retired_at"] = retiredAt
	switch {
	case prior != "":
		// Already retired by an earlier call or an earlier pass. Reported rather than
		// refused: the goal state is reached, and a consolidator retrying after a
		// partial failure must be able to tell "already done" from "could not do it".
		out["already"] = true
		out["superseded_by_chunk"] = prior
	case ref.replacementID != "":
		out["superseded_by"] = in.SupersededBy
	}
	return okJSON(out)
}

// factChunkRef is what a fact's natural key resolves to when the fact is
// chunk-homed. `resolved` false means the caller has no chunk for this key — a raw
// k/v row, a store with SQL Memory off, or an agent whose sql_scopes do not grant
// the scope — and the k/v stamp alone is the whole retirement.
type factChunkRef struct {
	doc      *Document
	scopeKey sqlmem.ScopeKey
	// THE BODY'S OWN COORDINATES, taken from the Document tool's mapping
	// (docMemScopeID) rather than assumed to be the ones the Memory tool resolved.
	// They agree in every scope today; they did not for tenant scope while chunk
	// bodies were keyed by the SQL Memory scope id, and stamping the row at the
	// wrong coordinates misses it silently — the miss this op exists to fix.
	bodyTenant  string
	bodyScope   store.MemoryScope
	bodyScopeID string
	bodyKey     string // the k/v row's real key: doc.chunk:<chunkID>

	chunkID       string
	replacementID string
	resolved      bool
}

// resolveFactChunk maps the natural keys a caller holds onto the chunks they name.
//
// EVERY FAILURE IS "not chunk-homed", never an error. A key with no chunk is the
// ordinary case for a raw memory row, and an agent that cannot reach SQL Memory
// also cannot have written a chunk — so in both cases there is nothing to close in
// the graph and the k/v stamp is complete on its own. Refusing here would break
// retirement for every deployment that does not run the fact tier.
func (m *Memory) resolveFactChunk(ctx context.Context, in memoryInput) factChunkRef {
	if m.SqlMem == nil {
		return factChunkRef{}
	}
	doc := &Document{Store: m.Store, SqlMem: m.SqlMem, Cfg: m.Cfg}
	skey, mscope, err := doc.resolveScope(ctx, in.Scope)
	if err != nil {
		return factChunkRef{}
	}
	chunkID, err := doc.chunkIDByNaturalKey(ctx, skey, in.Key)
	if err != nil || chunkID == "" {
		return factChunkRef{}
	}
	ref := factChunkRef{
		doc: doc, scopeKey: skey, chunkID: chunkID,
		bodyTenant:  direntTenant(ctx),
		bodyScope:   mscope,
		bodyScopeID: docMemScopeID(mscope, skey),
		bodyKey:     memrank.DocumentChunkKeyPrefix + chunkID,
		resolved:    true,
	}
	// A replacement that cannot be resolved is DROPPED, not an error: the fact being
	// retired is the one the caller asked about, and refusing the whole retirement
	// because the survivor is unknown would leave the stale row live — the outcome
	// this op exists to prevent. It is recorded as a displacement instead.
	if in.SupersededBy != "" && in.SupersededBy != in.Key {
		if rid, err := doc.chunkIDByNaturalKey(ctx, skey, in.SupersededBy); err == nil && rid != chunkID {
			ref.replacementID = rid
		}
	}
	return ref
}

func (m *Memory) execPendingDrain(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "pending_drain"); denied {
		return res, nil
	}
	limit := in.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	rows, err := m.Store.MemoryPendingDrain(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, limit)
	if err != nil {
		return errFrom(fmt.Sprintf("pending_drain: %s", err), err), nil
	}
	items := make([]map[string]any, 0, len(rows))
	for _, r := range rows {
		items = append(items, map[string]any{
			"id":      r.ID,
			"payload": json.RawMessage(r.Payload),
			// origin is what produced this item (agent_explicit | compaction),
			// server-recorded at enqueue. Surfaced so a pass can see what it is
			// holding; relaying the row's `id` back on `set` as `from_pending` is
			// what actually attributes the resulting fact, since the model cannot
			// author origin itself. Empty on rows enqueued before the column.
			"origin":            r.Origin,
			"source_session_id": r.SourceSessionID,
			"source_run_id":     r.SourceRunID,
			"created_at":        r.CreatedAt.UTC().Format(time.RFC3339Nano),
		})
	}
	return okJSON(map[string]any{"pending": items})
}

func (m *Memory) execPendingAck(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if res, denied := consolidationGate(ctx, "pending_ack"); denied {
		return res, nil
	}
	// Lease-gated: an ack is the one consolidation write with no recoverable
	// failure mode (see requireConsolidationLease).
	if res, denied := m.requireConsolidationLease(ctx, "pending_ack", scope, scopeID); denied {
		return res, nil
	}
	// The ack is confined server-side to this run's resolved (tenant, scope,
	// scopeID) — symmetric with the scoped pending_drain that surfaced the ids —
	// so a leaked or guessed id from another tenant/scope is a no-op, never a
	// cross-tenant ack. ids come from the caller's own drain; ack is at-least-once.
	if len(in.IDs) == 0 {
		return errValidation("pending_ack: missing required field: ids", "Pass the ids pending_drain returned."), nil
	}
	if err := m.Store.MemoryPendingAck(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, in.IDs); err != nil {
		return errFrom(fmt.Sprintf("pending_ack: %s", err), err), nil
	}
	return okJSON(map[string]any{"ok": true, "acked": len(in.IDs)})
}

func (m *Memory) execDelete(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Key == "" {
		return errValidation("delete: missing required field: key", "Pass the key to delete."), nil
	}
	// Asked before the key rule, whose answer for a document row would say the
	// row exists.
	hidden, denied, err := documentRowDelete(ctx, m.rowDeleter(), scope, scopeID, in.Key)
	if err != nil {
		return errFrom("delete: access control: "+err.Error(), err), nil
	}
	if hidden {
		return okJSON(map[string]any{"deleted": false})
	}
	if res, refused := m.deleteRefusal(ctx, "delete", scope, scopeID, in.Key); refused {
		return res, nil
	}
	if denied {
		return documentRowDeleteRefusal("delete", in.Key), nil
	}
	// A consolidated fact's body row is the one chunk body deletable by key; the
	// change feed files its removal under the fact's document (RFC FV §1).
	bodyCtx := (&Document{Store: m.Store, SqlMem: m.SqlMem}).ChunkBodyChangeCtx(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, in.Key)
	deleted, err := m.backend(ctx).Delete(KeepPreviousFor(bodyCtx, in.Key), scope, scopeID, in.Key)
	if err != nil {
		return errFrom(fmt.Sprintf("delete: %s", err), err), nil
	}
	return okJSON(map[string]any{"deleted": deleted})
}

func (m *Memory) execList(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	limit := in.Limit
	if limit <= 0 {
		limit = 100
	}
	if limit > 1000 {
		// Hard cap to keep one tool_result from blowing past a
		// model's context window. Operators who really want more
		// should paginate via the prefix.
		limit = 1000
	}
	if !tenantDocumentsReadable(ctx, scope) && inDocumentNamespace(in.Prefix) {
		return tenantDocumentReadRefusal("list"), nil
	}
	entries, truncated, err := m.backend(ctx).List(ctx, scope, scopeID, in.Prefix, limit)
	if err != nil {
		return errFrom(fmt.Sprintf("list: %s", err), err), nil
	}
	entries = m.dropTenantDocumentRows(ctx, scope, scopeID, entries)
	// And the rows of a document the caller's access-control set denies it
	// reading, as its search leaves them out. The page can come back shorter
	// than limit; truncated still says whether the store held more.
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = e.Key
	}
	held, err := unreadableDocumentKeys(ctx, m.hitReader(), scope, scopeID, keys)
	if err != nil {
		return errFrom("list: access control: "+err.Error(), err), nil
	}
	out := make([]map[string]any, 0, len(entries))
	for _, e := range entries {
		if held[e.Key] {
			continue
		}
		out = append(out, map[string]any{
			"key":        e.Key,
			"value":      e.Value,
			"expires_at": expiresAtRFC3339(e.ExpiresAt),
		})
	}
	return okJSONCount(map[string]any{
		"entries":   out,
		"truncated": truncated,
	}, len(out))
}

func (m *Memory) execIncr(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Key == "" {
		return errValidation("incr: missing required field: key", "Pass the key of the counter."), nil
	}
	// The key rule (memory_key_rules.go): the namespaces the server or the
	// Document tool writes are refused, as on set. RFC BL P1: a read_only core
	// block refuses incr too. limit_bytes is moot for a bounded-width number, so
	// pass -1 to skip the size check.
	if res, refused := MemorySetRefusal(ctx, "incr", scope, in.Key, -1); refused {
		return res, nil
	}
	delta := int64(1)
	if in.Delta != nil {
		delta = *in.Delta
	}
	// Quota check is approximate for incr — the on-disk value's text
	// representation is bounded by 20 bytes (max int64 width). Charge
	// 32 bytes for safety; a counter row is negligible relative to
	// any sane scope cap.
	if err := m.checkQuota(ctx, "incr", scope, scopeID, in.Key, 32); err != nil {
		return memErr(err.Error(), err), nil
	}
	ttl := time.Duration(in.TTL) * time.Second
	// RFC BL: the run's authoritative tenant partitions base memory. Server-
	// sourced from RunIdentity (never tool input) — the same isolation key the
	// sqlmem/dirent paths in this file already use.
	next, err := m.Store.MemoryIncrement(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, in.Key, delta, ttl)
	if err != nil {
		if errors.Is(err, store.ErrMemoryWrongType) {
			return errBusiness("incr: existing value is not a JSON number — use set with a number, or delete first", ""), nil
		}
		return errFrom(fmt.Sprintf("incr: %s", err), err), nil
	}
	return okJSON(map[string]any{"value": next})
}

// execMerge deep-merges a JSON OBJECT into the existing value. The
// existing value must be a JSON object (or absent — treated as
// empty object). Incoming value must also be a JSON object. Fields
// in the incoming object overlay the existing fields; nested objects
// recurse; non-object values (arrays, scalars, null) at any level
// replace the existing value at that path.
//
// Atomic via MemoryAtomicUpdate — concurrent merges on the same key
// serialise cleanly. The pattern that justifies this op vs a
// get/modify/set sequence at the tool layer: two agents merging
// different fields into the same profile object would otherwise lose
// one update.
func (m *Memory) execMerge(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Key == "" {
		return errValidation("merge: missing required field: key", "Pass the key to update."), nil
	}
	if len(in.Value) == 0 {
		return errValidation("merge: missing required field: value", "Pass value as a JSON value."), nil
	}
	if !json.Valid(in.Value) {
		return errValidation("merge: value is not valid JSON", "Send text as a plain string, with no quotes inside it: \"text\", not \"\\\"text\\\"\"."), nil
	}
	// Validate the incoming value is an object up-front so we refuse
	// before taking the row lock.
	var incoming map[string]any
	if err := json.Unmarshal(in.Value, &incoming); err != nil {
		return errValidation("merge: value must be a JSON object", "Pass value as an object, or use set to write another type."), nil
	}
	if m.MaxValueBytes > 0 && len(in.Value) > m.MaxValueBytes {
		return errBusiness(fmt.Sprintf("merge: value (%d bytes) exceeds max %d bytes", len(in.Value), m.MaxValueBytes), memoryCapNext), nil
	}
	// The key rule (memory_key_rules.go): the namespaces the server or the
	// Document tool writes are refused, as on set. RFC BL P1: refuse a read_only
	// core block BEFORE taking the row lock — the mutation must not commit. The
	// size caps run inside the reducer, on the merged value, for the same reason.
	if res, refused := MemorySetRefusal(ctx, "merge", scope, in.Key, -1); refused {
		return res, nil
	}
	capCheck, err := m.reducerCap(ctx, "merge", scope, scopeID, in.Key)
	if err != nil {
		return memErr(err.Error(), err), nil
	}

	ttl := time.Duration(in.TTL) * time.Second
	// RFC BL: partition by the run's authoritative tenant (server-sourced).
	final, err := m.Store.MemoryAtomicUpdate(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, in.Key, ttl,
		func(existing json.RawMessage) (json.RawMessage, error) {
			base := map[string]any{}
			if len(existing) > 0 {
				if err := json.Unmarshal(existing, &base); err != nil {
					// Existing row is not a JSON object — refuse;
					// merge into a non-object would silently replace.
					return nil, memRefuse(errBusiness("existing value is not a JSON object (use set to overwrite)", ""))
				}
			}
			out := deepMerge(base, incoming)
			b, err := json.Marshal(out)
			if err != nil {
				return nil, fmt.Errorf("encode merged value: %w", err)
			}
			if m.MaxValueBytes > 0 && len(b) > m.MaxValueBytes {
				return nil, memRefuse(errBusiness(fmt.Sprintf("merged value (%d bytes) exceeds max %d bytes", len(b), m.MaxValueBytes), memoryCapNext))
			}
			// The post-merge size is what the caps charge; an error here rolls
			// the merge back instead of reporting a write that already landed.
			if err := capCheck(len(b)); err != nil {
				return nil, err
			}
			return b, nil
		})
	if err != nil {
		return reducerErrResult("merge", err), nil
	}
	return okJSON(map[string]any{"value": final})
}

// execAppendDedupe appends an item to a JSON ARRAY at the key. If the
// item is already in the array (by JSON-equality), the call is a
// no-op and `appended: false` is returned. Atomic so two agents
// appending the same value concurrently produce exactly one entry.
//
// The existing value must be a JSON array (or absent — treated as
// empty array). Items can be any JSON value.
func (m *Memory) execAppendDedupe(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Key == "" {
		return errValidation("append_dedupe: missing required field: key", "Pass the key to update."), nil
	}
	if len(in.Value) == 0 {
		return errValidation("append_dedupe: missing required field: value", "Pass value as a JSON value."), nil
	}
	if !json.Valid(in.Value) {
		return errValidation("append_dedupe: value is not valid JSON", "Send text as a plain string, with no quotes inside it: \"text\", not \"\\\"text\\\"\"."), nil
	}
	// The key rule (memory_key_rules.go): the namespaces the server or the
	// Document tool writes are refused, as on set. RFC BL P1: refuse a read_only
	// core block before mutating; the size caps run inside the reducer, on the
	// appended value.
	if res, refused := MemorySetRefusal(ctx, "append_dedupe", scope, in.Key, -1); refused {
		return res, nil
	}
	capCheck, err := m.reducerCap(ctx, "append_dedupe", scope, scopeID, in.Key)
	if err != nil {
		return memErr(err.Error(), err), nil
	}

	ttl := time.Duration(in.TTL) * time.Second
	appended := false
	// RFC BL: partition by the run's authoritative tenant (server-sourced).
	final, err := m.Store.MemoryAtomicUpdate(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, in.Key, ttl,
		func(existing json.RawMessage) (json.RawMessage, error) {
			var arr []json.RawMessage
			if len(existing) > 0 {
				if err := json.Unmarshal(existing, &arr); err != nil {
					return nil, memRefuse(errBusiness("existing value is not a JSON array (use set to overwrite)", ""))
				}
			}
			// JSON-equality dedupe — compare canonicalised forms so
			// {a:1,b:2} equals {b:2,a:1}.
			incomingCanon, err := canonicaliseJSON(in.Value)
			if err != nil {
				return nil, fmt.Errorf("canonicalise incoming: %w", err)
			}
			for _, existingItem := range arr {
				cc, err := canonicaliseJSON(existingItem)
				if err == nil && bytesEqual(cc, incomingCanon) {
					// Already present — return existing unchanged.
					return existing, nil
				}
			}
			appended = true
			arr = append(arr, json.RawMessage(in.Value))
			b, err := json.Marshal(arr)
			if err != nil {
				return nil, fmt.Errorf("encode appended array: %w", err)
			}
			if m.MaxValueBytes > 0 && len(b) > m.MaxValueBytes {
				return nil, memRefuse(errBusiness(fmt.Sprintf("array (%d bytes) exceeds max %d bytes", len(b), m.MaxValueBytes), memoryCapNext))
			}
			if err := capCheck(len(b)); err != nil {
				return nil, err
			}
			return b, nil
		})
	if err != nil {
		return reducerErrResult("append_dedupe", err), nil
	}
	return okJSON(map[string]any{"appended": appended, "value": final})
}

// execBoundedList appends an item to a JSON ARRAY at the key and
// trims to the most recent `limit` entries. Older entries (front of
// the array) are dropped. Useful for event logs / recent-activity
// buffers / sliding-window features.
//
// Unlike append_dedupe, this op does NOT dedupe — every call appends.
// The order is insertion order; the trim drops from the head.
func (m *Memory) execBoundedList(ctx context.Context, scope store.MemoryScope, scopeID string, in memoryInput) (tools.Result, error) {
	if in.Key == "" {
		return errValidation("bounded_list: missing required field: key", "Pass the key to update."), nil
	}
	if len(in.Value) == 0 {
		return errValidation("bounded_list: missing required field: value", "Pass value as a JSON value."), nil
	}
	if !json.Valid(in.Value) {
		return errValidation("bounded_list: value is not valid JSON", "Send text as a plain string, with no quotes inside it: \"text\", not \"\\\"text\\\"\"."), nil
	}
	if in.Limit < 1 {
		return errValidation("bounded_list: limit must be >= 1", "Pass limit: how many of the newest items to keep."), nil
	}
	// Hard cap to keep one row from blowing past the model context.
	if in.Limit > 10000 {
		return errValidation("bounded_list: limit must be <= 10000", ""), nil
	}
	// The key rule (memory_key_rules.go): the namespaces the server or the
	// Document tool writes are refused, as on set. RFC BL P1: refuse a read_only
	// core block before mutating; the size caps run inside the reducer, on the
	// trimmed value.
	if res, refused := MemorySetRefusal(ctx, "bounded_list", scope, in.Key, -1); refused {
		return res, nil
	}
	capCheck, err := m.reducerCap(ctx, "bounded_list", scope, scopeID, in.Key)
	if err != nil {
		return memErr(err.Error(), err), nil
	}

	ttl := time.Duration(in.TTL) * time.Second
	var droppedCount int
	// RFC BL: partition by the run's authoritative tenant (server-sourced).
	final, err := m.Store.MemoryAtomicUpdate(ctx, tools.RunIdentity(ctx).TenantID, scope, scopeID, in.Key, ttl,
		func(existing json.RawMessage) (json.RawMessage, error) {
			var arr []json.RawMessage
			if len(existing) > 0 {
				if err := json.Unmarshal(existing, &arr); err != nil {
					return nil, memRefuse(errBusiness("existing value is not a JSON array (use set to overwrite)", ""))
				}
			}
			arr = append(arr, json.RawMessage(in.Value))
			if len(arr) > in.Limit {
				droppedCount = len(arr) - in.Limit
				arr = arr[droppedCount:]
			}
			b, err := json.Marshal(arr)
			if err != nil {
				return nil, fmt.Errorf("encode bounded list: %w", err)
			}
			if m.MaxValueBytes > 0 && len(b) > m.MaxValueBytes {
				return nil, memRefuse(errBusiness(fmt.Sprintf("array (%d bytes) exceeds max %d bytes", len(b), m.MaxValueBytes), memoryCapNext))
			}
			if err := capCheck(len(b)); err != nil {
				return nil, err
			}
			return b, nil
		})
	if err != nil {
		return reducerErrResult("bounded_list", err), nil
	}
	return okJSON(map[string]any{"dropped": droppedCount, "value": final})
}

// deepMerge overlays `overlay` onto `base`, recursing into nested
// maps. Non-map values at any level replace the base value (no
// concat for arrays — replace; no add for numbers — replace). Used
// by execMerge.
func deepMerge(base, overlay map[string]any) map[string]any {
	// Sized for base only: a summed capacity is an allocation-size-overflow
	// finding, and the map grows as overlay adds keys.
	out := make(map[string]any, len(base))
	for k, v := range base {
		out[k] = v
	}
	for k, v := range overlay {
		// If both sides are objects, recurse. Otherwise overlay wins.
		if baseSub, baseOk := out[k].(map[string]any); baseOk {
			if overlaySub, overlayOk := v.(map[string]any); overlayOk {
				out[k] = deepMerge(baseSub, overlaySub)
				continue
			}
		}
		out[k] = v
	}
	return out
}

// canonicaliseJSON produces a deterministic encoding of `raw` so that
// semantically-equal JSON values compare byte-equal. Object keys are
// sorted; whitespace is removed. Used by execAppendDedupe for the
// "already in the array" check.
func canonicaliseJSON(raw json.RawMessage) ([]byte, error) {
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	return json.Marshal(v) // Go's encoder sorts map keys by default.
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// checkQuota verifies that adding `addBytes` to the (scope, scopeID)
// keyspace would not exceed the per-agent quota (or global default).
// Existing-key writes are charged the *additional* bytes only — we
// look up the current row, subtract its size, and compare.
//
// Returns nil when the write is permitted. Returns
// store.ErrMemoryQuotaExceeded (wrapped) when not.
//
// 0 quota = "no cap" (matches the env var convention for "feature
// disabled"). The check short-circuits then.
// scopeUsageCounter is the optional backend capability that sums a scope's memory
// footprint server-side, excluding namespaces that are not agent memory. Only the
// in-process backend implements it, because only the main store can hold Document
// chunk bodies; a remote backend keeps the list-based path.
type scopeUsageCounter interface {
	ScopeUsage(ctx context.Context, scope store.MemoryScope, scopeID string) (keys int, bytes int, err error)
}

func (m *Memory) checkQuota(ctx context.Context, op string, scope store.MemoryScope, scopeID, key string, addBytes int) error {
	quota, used, err := m.scopeUsageExcluding(ctx, scope, scopeID, key)
	if err != nil {
		return err
	}
	return quotaCheck(op, scope, quota, used, key, addBytes)
}

// quotaCheck is the comparison half of checkQuota, split out so a reducer can
// run it on the value it is about to commit (see reducerCap). quota <= 0 means
// no cap.
func quotaCheck(op string, scope store.MemoryScope, quota, used int, key string, addBytes int) error {
	if quota <= 0 {
		return nil
	}
	if projected := used + len(key) + addBytes; projected > quota {
		return &memoryCapError{fmt.Sprintf("Memory.%s: scope %q quota %d bytes would be exceeded by this write (current=%d, after=%d)",
			op, scope, quota, used, projected)}
	}
	return nil
}

// memoryCapError is a size-cap refusal raised from inside an atomic reducer. It
// is its own type so the op can report it as written, rather than behind the
// "<op>: " prefix it puts on the reducer's other errors.
type memoryCapError struct{ msg string }

func (e *memoryCapError) Error() string { return e.msg }

// reducerErrResult renders an atomic update's failure: a cap refusal as it was
// written, anything else behind the op's name.
func reducerErrResult(op string, err error) tools.Result {
	var capErr *memoryCapError
	if errors.As(err, &capErr) {
		return errBusiness(capErr.Error(), memoryCapNext)
	}
	return memErr(fmt.Sprintf("%s: %s", op, err), err)
}

// reducerCap returns the size check a read-modify-write op runs INSIDE its
// atomic reducer, on the value it is about to commit: the core block's
// limit_bytes and the scope quota. Inside, because an error there aborts the
// transaction; the same check after the update returned would refuse a write
// the store had already made.
//
// The scope's usage is measured here, before the update, because the reducer
// runs inside the store's write transaction and must not read the store again
// (on sqlite that is a second connection waiting on the lock this one holds).
// A concurrent write to ANOTHER key can therefore still slip in between; the
// quota was always approximate, and what it no longer does is commit a value
// it then refuses.
func (m *Memory) reducerCap(ctx context.Context, op string, scope store.MemoryScope, scopeID, key string) (func(valueLen int) error, error) {
	quota, used, err := m.scopeUsageExcluding(ctx, scope, scopeID, key)
	if err != nil {
		return nil, err
	}
	return func(valueLen int) error {
		if err := enforceCoreBlockWrite(ctx, scope, key, op, valueLen); err != nil {
			return &memoryCapError{err.Error()}
		}
		return quotaCheck(op, scope, quota, used, key, valueLen)
	}, nil
}

// scopeUsageExcluding returns the scope's quota (0 = no cap) and the bytes the
// scope holds OTHER than key — the existing row at key is about to be replaced,
// so its bytes are not additive.
func (m *Memory) scopeUsageExcluding(ctx context.Context, scope store.MemoryScope, scopeID, key string) (quota, used int, err error) {
	policy := tools.PolicyOf(ctx).Memory
	quota = policy.QuotaBytes
	if quota <= 0 {
		quota = m.DefaultQuotaBytes
	}
	if quota <= 0 {
		return 0, 0, nil
	}

	// Preferred path: ask the backend to sum the scope in one query, excluding
	// the Document chunk-body namespace. RFC AK stores chunk bodies in this same
	// keyspace, and a scope holding thousands of them truncated the list below
	// before the agent's own rows were reached — refusing every write with "more
	// than 1000 keys" while the real memory footprint was kilobytes. Documents
	// are governed by their own quota; counting them here conflated two
	// subsystems and produced an error that named the wrong problem ("delete
	// unused keys first" would have an operator deleting their documents).
	if sc, ok := m.backend(ctx).(scopeUsageCounter); ok {
		_, used, err := sc.ScopeUsage(ctx, scope, scopeID)
		if err != nil {
			return 0, 0, fmt.Errorf("quota check: %w", err)
		}
		// An overwrite replaces the existing row, so its bytes are not additive.
		if existing, gerr := m.backend(ctx).Get(ctx, scope, scopeID, key); gerr == nil {
			used -= len(key) + len(existing.Value)
			if used < 0 {
				used = 0
			}
		}
		return quota, used, nil
	}

	// Fallback for a REMOTE backend, which cannot host Document chunk bodies
	// (Documents always write to the main store) — so its list-based count is
	// already correct, and the truncation refusal below is a real signal there.
	//
	// Sum existing bytes (key + value) across the whole scope. The
	// list call is expected to be small for a well-behaved agent — a
	// noisy agent that writes thousands of keys hits the quota cap
	// long before this loop becomes an issue.
	//
	// We treat truncation (>1000 keys in scope) as a quota refusal:
	// undercounting would let a thousand-tiny-key agent slip past the
	// cap silently. An agent that hits this limit should `delete`
	// rows before writing more, or operators should bump the quota.
	const listCap = 1000
	// List through the RESOLVED backend, not the in-process store: an agent
	// routed to a remote backend stores its rows there, so summing the
	// local store would measure ~0 used bytes and let the per-scope
	// memory_quota_bytes cap silently never apply. backend(ctx) is the
	// in-process default (which wraps m.Store) when no remote backend is
	// configured, so this is equivalent for the common case.
	entries, truncated, err := m.backend(ctx).List(ctx, scope, scopeID, "", listCap)
	if err != nil {
		return 0, 0, fmt.Errorf("quota check: %w", err)
	}
	if truncated {
		return 0, 0, memRefuse(errBusiness(fmt.Sprintf("Memory: scope %q has more than %d keys; quota check cannot run accurately — delete unused keys first",
			scope, listCap), "Delete keys you no longer need (op=list, then op=delete), or ask an operator to raise the quota."))
	}
	for _, e := range entries {
		if e.Key == key {
			continue // being replaced; its new size is charged by the caller
		}
		used += len(e.Key) + len(e.Value)
	}
	return quota, used, nil
}

// okJSON marshals v as the tool_result text. JSON marshalling is
// expected to succeed (every code path constructs a map with safe
// values); on failure we surface the error as a tool_result so the
// model sees a coherent message rather than a panic.
func okJSON(v any) (tools.Result, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return errFrom(fmt.Sprintf("encode result: %s", err), err), nil
	}
	return tools.Result{Text: string(b)}, nil
}

// okJSONCount is okJSON for an op that returns a COLLECTION. n is how many
// items came back, reported as structure so a caller never has to infer "zero"
// from the absence of output.
//
// Zero is the value that earns this: "the query ran and matched nothing" and
// "the query did not run" are different outcomes wanting different next moves,
// and prose is a lossy way to tell them apart. A tool that is NOT returning a
// collection keeps using okJSON — an absent count says "this is not a list",
// which is a real statement and must stay distinguishable from a count of zero.
func okJSONCount(v any, n int) (tools.Result, error) {
	res, err := okJSON(v)
	if err != nil || res.IsError {
		return res, err
	}
	res.Count = &n
	return res, nil
}

// memRefusal is an error this file builds that already knows its category. The
// scope gates, path resolution and reducers return plain errors to callers that
// prefix and render them ("get: " + err), so the category has to ride on the
// error for the caller to keep it. Error() is the message, byte for byte.
type memRefusal struct {
	msg  string
	info tools.ErrorInfo
}

func (e *memRefusal) Error() string { return e.msg }

// memRefuse turns a classified result into an error that carries it.
func memRefuse(r tools.Result) error {
	return &memRefusal{msg: r.Text, info: *r.Error}
}

// memErr renders err as a failure with text msg, classified by what err is: a
// refusal this file built keeps its own category, a size cap is a business
// refusal, and anything else is classified by type (errFrom).
func memErr(msg string, err error) tools.Result {
	var r *memRefusal
	if errors.As(err, &r) {
		info := r.info
		return tools.Result{IsError: true, Text: msg, Error: &info}
	}
	var capErr *memoryCapError
	if errors.As(err, &capErr) {
		return errBusiness(msg, memoryCapNext)
	}
	return errFrom(msg, err)
}

// memoryCapNext is the next step for every per-value, per-block and per-scope
// size refusal.
const memoryCapNext = "Store less (shorter values, or delete unused keys), or ask an operator to raise the limit."

// expiresAtRFC3339 returns nil for the zero time and an RFC3339 string
// otherwise. The wire shape is stable across set/get/list — operators
// debugging a Memory issue see consistent timestamps.
func expiresAtRFC3339(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// dedupModeOrDefault renders the dedup mode for the log line, defaulting
// to "drop" so an empty mode (the common case) logs informatively.
func dedupModeOrDefault(mode string) string {
	if mode == "" {
		return "drop"
	}
	return mode
}

func contains(haystack []string, needle string) bool {
	needle = strings.TrimSpace(needle)
	for _, s := range haystack {
		if strings.TrimSpace(s) == needle {
			return true
		}
	}
	return false
}

var _ tools.Tool = (*Memory)(nil)

// addTraceAttribution projects a raw turn's provenance onto a search hit.
//
// READ OFF THE STORED VALUE rather than parsed out of the key. The key's shape is the
// indexer's business and has already changed once — a collision fix appended a
// sequence to it — whereas the value's field names are what the writer actually
// commits to. A reader that scraped the key would have broken on that fix silently.
//
// Absent fields are simply not projected: a row written by an older build carries
// fewer of them, and a hit with no session is still a usable hit.
func addTraceAttribution(entry map[string]any, value json.RawMessage) {
	var turn struct {
		SessionID string `json:"session_id"`
		RunID     string `json:"run_id"`
		Speaker   string `json:"speaker"`
		At        string `json:"at"`
	}
	if json.Unmarshal(value, &turn) != nil {
		return
	}
	if turn.SessionID != "" {
		entry["session_id"] = turn.SessionID
	}
	if turn.RunID != "" {
		entry["source_run_id"] = turn.RunID
	}
	if turn.Speaker != "" {
		entry["speaker"] = turn.Speaker
	}
	if turn.At != "" {
		entry["said_at"] = turn.At
	}
}

// refuseUnitWrite keeps the derived-unit namespace server-only. A unit VOTES for its
// chunk in every document search of its scope and is shown to the reader as the
// reason the chunk matched, so a unit an agent wrote itself would steer other
// callers' searches — in a tenant scope, everyone's — and put its own words in
// front of them as a finding. Units are written only by the operator's generation
// pass. Refused rather than re-prefixed, as the trace namespace is.
func refuseUnitWrite(op, key string) (tools.Result, bool) {
	if !strings.HasPrefix(key, memrank.DocumentUnitKeyPrefix) {
		return tools.Result{}, false
	}
	return errValidation(op+": the "+memrank.DocumentUnitKeyPrefix+" namespace holds Document search units, "+
		"which only the server's derived-unit pass writes — use an ordinary key", ""), true
}
