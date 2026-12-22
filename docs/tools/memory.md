# The `Memory` tool — persistent agent-scoped storage (v0.8.0)

[Tools and tool policy](../TOOLS.md)

The `Memory` built-in gives agents a place to write down state that survives across runs and sessions. Six operations behind one tool, discriminated by an `op` field: **`get`**, **`set`**, **`delete`**, **`list`**, **`incr`**, **`search`** (v0.9.0).

## Wire shape

```jsonc
{
  "op":     "get" | "set" | "delete" | "list" | "incr" | "search",
  "scope":  "agent" | "user",
  "key":    "string",     // get/set/delete/incr
  "value":  any,          // set
  "delta":  number,       // incr (default 1, may be negative)
  "ttl":    number,       // set/incr — seconds; absent = no expiry
  "prefix": "string",     // list/search filter
  "limit":  number,       // list cap (default 100, max 1000)
  // v0.9.0 Vector Memory:
  "embed":      bool,     // set — also store an embedding for this row
  "embed_text": "string", // set — text to embed (defaults to JSON-stringified value)
  "query":      "string", // search — text to embed and use as similarity query
  "top_k":      number    // search — max results (default 10, max 50)
}
```

Result shapes:

```jsonc
get    → { "value": <stored> | null, "expires_at": "RFC3339" | null }
set    → { "ok": true, "embedded"?: bool, "embed_warning"?: "string" }
incr   → { "value": <new int> }
delete → { "deleted": true | false }
list   → { "entries": [{"key", "value", "expires_at"}], "truncated": bool }
search → { "entries": [{"key", "value", "score", "embedded_with", "expires_at"}],
           "query_embedding_dim": number, "truncated": bool }
// RFC HW: get with "previous": true, and restore (see "Previous values and restore")
get (previous) → { "value": <previous> | null, "expires_at", "replaced_at"?, "deleted"? }
restore        → { "restored": true, "key": "string", "expires_at" }  // no value, as set
```

## Scopes

Two scopes ship in v0.8.0:

- **`agent`** — keyed by the yaml-declared agent name. Cross-run, **shared across users.** Use for: per-agent counters, learned heuristics, summaries the agent wants its future self to read.
- **`user`** — keyed by the run's `user_id`. Cross-agent, **per end-user.** Use for: voice/preferences, per-user notes, anything you want every agent that's allowed to read the user scope to see.

`session` and `tenant` scopes are forward-compatible (the yaml allowlist accepts new scope strings without a wire-protocol change) but not implemented in v0.8.0.

`scope_id` is **always** resolved server-side. The model picks the scope; loomcycle picks the scope_id. A model-supplied scope_id would let one user's agent run read another user's keys.

## Ontology-declared placement (`@memory_scope`)

Some of what a consolidator learns is not about the user. *"Releases need two
approvals"*, *"staging is staging.acme.internal"* — true for everyone in the tenant, in
no model's training data, and by default written into whichever user's scope happened to
hear it. Every other user re-learns it from their own conversations, or never learns it.

An entity **type** in the tenant's ontology document may declare which memory scope facts
about that kind of thing belong in:

```
## service
- `@memory_scope` tenant
- `name` — what people call it
```

A claim reaches its scope through the subject it is already linked to:
`claim --about--> subject entity → the entity's type → the type's declared scope`. Nothing
extra is inferred at write time, and no model is asked a second question — the type the
extractor already emits is the only input the routing needs. A subtype inherits the
declaration, so declaring `organization` covers its kinds.

**Two switches, and both are required.** The type must declare a scope, AND the agent
that writes memory must be granted it on **both** `memory_scopes` and `sql_scopes` — a
fact is stored twice (a k/v row, which `recall` searches, and a typed chunk, which a graph
walk reaches) and both halves have to land in the same place. The bundled memory agents
hold those grants; **no shipped type declares a scope**, so a stock deployment places
nothing until you declare one.

**It declines rather than guesses.** No type, an unknown type, a subject typed
inconsistently across writes, an isolated member, or a missing grant all resolve to the
caller's own scope with a reason. A fact is never placed on a coin-flip.

### What placement does NOT protect, and it is worth reading before declaring `person`

The self-guard keeps a fact about the profile owner in the owner's own scope — but only
for facts learned from **that owner's** conversations. It cannot stop another user from
recording the same thing: to them the owner is a third party, so their copy is placed into
the shared plane.

Measured on a two-user corpus where each user was one speaker in the same conversations:
the guard correctly kept each speaker's facts private in their own scope, and each user
published the *other* speaker's identical facts tenant-wide. The result is that a fact can
be simultaneously private-to-one-user and tenant-visible — leaving the owner's facts
**more exposed than before placement was enabled**, which is precisely what the guard
exists to prevent.

This is not a bug to wait on: it is what per-scope decisions with no global view produce,
and in any multi-party corpus the guard's promise is defeated by the counterparty. The
operator control that actually works is the **declaration itself** — declare the
impersonal types (`organization`, `project`, `service`) where the whole tenant genuinely
should share the knowledge, and leave `person` undeclared unless you intend facts about
everyone mentioned to be tenant-readable.

**What the same measurement showed placement is good for**, so the trade is legible:
sharing, not deduplication. Duplicate copies fell only ~23% (cross-user duplication was
largely traded for tenant↔owner duplication), while the number of facts readable by both
users went from zero to 94 — and typing grew more stable *across* users, because a shared
subject node gives a subject one identity instead of one per scope.

## Per-agent yaml policy

```yaml
agents:
  cv-adapter:
    tools: [Memory, Read, Write]
    memory_scopes: [agent, user]            # which scopes this agent may use
    memory_quota_bytes: 5_000_000           # per-(scope, scope_id) override (default 1 MB)
```

`memory_scopes` is a default-deny allowlist. An agent with `Memory` in `tools` but no `memory_scopes` sees a refusal on every Memory call.

`memory_quota_bytes` overrides the global `LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES` for this agent only. Use higher caps for memory-heavy agents; lower for noisy agents you want kept in check.

## Operator env vars

| Env var | Default | Purpose |
|---|---|---|
| `LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES` | `1048576` | Default per-(scope, scope_id) cap. 0 disables. |
| `LOOMCYCLE_MEMORY_PENDING_DRAINED_TTL_MS` | `604800000` (7 days) | How long a consolidation-queue row is kept after a pass acks it; an hourly prune deletes older drained rows (and the raw chat they hold). Undrained rows are never pruned. 0 disables. |

## Atomic increment

`op: "incr"` is the counter primitive. If the key doesn't exist (or the existing value has already expired), the row is created starting from `0 + delta`. If the existing value isn't a JSON number, the call is refused with `wrong_type`. Optional `ttl` resets the expiry on every increment.

## TTL semantics

`ttl: 3600` on a `set` makes the row expire in one hour. Reads filter expired rows out **before** the sweeper runs them — agents never see stale values, even on a slow sweep cadence. The sweep goroutine just keeps the table bounded over the long haul.

## Previous values and restore (RFC HW)

A `set` over a value and a `delete` keep the value they replace as the key's one previous value, until the operator's window for deleted data ends (`storage.deleted_retention_days`) or the key's own TTL passes. It counts against the scope's quota until then. Document chunk bodies keep none.

- In a run, or over MCP (`memory`) and gRPC (`Memory`): `{"op": "get", "previous": true}` reads it, and `{"op": "restore"}` swaps it back. From a run, `restore` needs the agent's `restore_scopes` for the scope.
- Over HTTP, on the key routes: `GET /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}?previous=true` reads it, and `POST /v1/_memory/scopes/{scope}/{scope_id}/restore/{key}` swaps it back. They are held to the same rules as `GET`, `PUT` and `DELETE` of the key. A key with no previous value answers `404 no_previous`, and a document body key `400 document_row`.
- Clients: TS `getPreviousMemoryEntry()` and `restoreMemoryEntry()`; Python `get_previous_memory()` and `restore_memory()`.
- Web UI: on a selected key in Memory, **Undo last change** shows the previous value and restores it after asking. After a delete, the notice offers **Undo**.

A restore is itself undoable: the value it replaces becomes the previous one. It answers without the value, as `set` does: read the value with `get`.

## What's NOT in v0.8.0 / v0.9.0

- Cross-tenant sharing (no `tenant` scope yet).
- Append-log primitive — agents wanting an event stream write `events/<timestamp>` keys + `list` with prefix.
- Automatic eviction / LRU — quota exceeded → the write fails with `quota_exceeded`. Agents call `delete` explicitly.
- Encryption-at-rest — disk encryption is operator-config-wide, not Memory-specific. Revisit alongside v0.9.x HA work.
- Server-side schema validation — values are JSON; agents own their schemas.
- v0.9.0 vector-specific deferrals: SQLite vector backend (v0.9.1), Anthropic native embedder (v0.9.1, via Voyage), HNSW index on `memory_embeddings` (v0.9.x perf pass — requires single-dim scope), per-agent embedder override (v0.10.x), hybrid search + rerankers (post-v1). **Both have since shipped:** hybrid search (vector + full-text fused by RRF) is the default wherever the store has a word index, and an opt-in listwise reranker ships as the operator's `memory.reranker` plus a per-agent `memory_rerank` — see the Documents guide, "Search: indexing, re-indexing and reranking".

References: `internal/store/store.go` (interface), `internal/store/sqlite/sqlite.go` + `internal/store/postgres/postgres.go` (adapters), `internal/tools/builtin/memory.go` (tool), `internal/providers/embedder.go` (embedder substrate), `internal/api/http/memory_admin.go` (admin endpoints).
