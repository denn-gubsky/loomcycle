# Document operations

[Documents](../DOCUMENTS.md)

## Mechanism — content/structure split

- **Chunk bodies + fields** live in **Memory**, keyed by the chunk UUID
  (`store.MemorySet/MemoryGet`). This is the prose.
- **Chunk structure** — `parent_id` / `position` / `type` / `status` / `title`
  / `revision`, the **edges**, and the **type schemas** — lives in **SQL
  Memory** across four tables (`documents`, `chunks`, `chunk_edges`,
  `chunk_types`), so it's queryable.
- The Document is **named in the Path tree** via a `document` dirent, so
  `/docs/launch` resolves to it (see `docs/PATH.md`).

Because the structure tables live in SQL Memory, **Documents require SQL Memory
enabled**; without it the tool refuses.

## Surface

One tool, `Document`, gated by per-agent `tools: [Document]`. 15 ops:

| group | ops |
|-------|-----|
| Document lifecycle | `create_document` (optional `path:` → a Path dirent), `get_document` (by `id` or `path`), `delete_document` (restorable for a window; see Deleting and restoring), `restore_document`, `list_deleted`, `copy_documents` (into another scope), `move_documents` (into another scope, ids kept) |
| Chunk lifecycle | `create_chunk`, `get_chunk`, `update_chunk`, `delete_chunk`, `move_chunk` |
| Edges | `link_chunks`, `unlink_chunks` |
| Query | `query_chunks` |
| Types | `define_type`, `list_types` |
| Markdown | `export_md` (render to Markdown; `include_metadata:false` for clean human MD, default `true` embeds round-trippable metadata + the statements still in force (proposed ones too; never expired, judge-refuted or rejected ones) as HTML comments), `import_md` (build a document from export_md-shaped Markdown — omit `document_id` for a new document; pass `document_id`/`parent_id` to import under an existing chunk) |

`scope` is `agent` (this agent) or `user` (this end-user, the default — needs a
`user_id` on the run). **Tenant scope exists too** (`scope:tenant`, shared by
every user and agent in the tenant) and needs `tenant` granted in **both** the
agent's `memory_scopes` and its `sql_scopes`; without both, the Document
tool refuses `scope:tenant` with a clear message. Documents are still
tenant-*isolated*: the SQL Memory scope key carries the authoritative tenant.

**Where tenant chunk bodies live.** A chunk body (`doc.chunk:<id>`), its
derived units (`doc.unit:`) and their embeddings are Memory rows. In the tenant
scope they are keyed like every other tenant Memory row — `scope_id` empty, the
`tenant_id` column carrying the identity — so `Memory op=search` / `recall` /
`get` at `scope: tenant` reach them. (SQL Memory keeps the tenant as its scope
id; it cannot key on an empty component.) Releases before v1.123.0 keyed these
rows by the SQL Memory scope id instead (the tenant, or `default` for the empty
tenant), where no tenant-scope Memory read looked:

- Postgres migration `0114` moves them, embeddings included; SQLite does the same
  on open, and every boot repeats it to catch rows a replica on the older binary
  wrote during a rolling upgrade. The boot log reports rows moved, conflicts
  (both coordinates held the key — the later write is kept, except that an
  old-keyspace chunk body whose `body` is empty never replaces the destination;
  fields alone do not count as content) and strays (a tenant document row at any
  other scope id, left where it is).
- A tenant document read looks at the tenant keyspace only. A row still at the
  old scope id reads as missing (an empty body, absent from search) until a boot
  moves it. (v1.123.0 and v1.124.0 also retried the old scope id on a miss; that
  fallback is gone as of v1.125.0.)
- Snapshot restore re-keys an older snapshot's tenant document rows the same way.
- **Do not run a v1.122-or-older replica beside v1.125.0 or later.** Upgrade
  through v1.123.0 or v1.124.0, or stop the older replicas before starting the
  new ones. In a mixed cluster the older replica reads moved bodies as empty, and
  a tenant chunk it writes lands at the old scope id, where the newer replica
  reads it as missing until the next boot's sweep moves it. If the older replica
  writes an empty body back (a fields-only `update_chunk`), the sweep discards it
  in favour of the moved body; a real edit made through it is kept if it is the
  later write.
- Rolling the binary back past `0114` needs the rows moved back by hand (the down
  migration is a no-op).

**Memory and document rows.** Because chunk bodies share the Memory keyspace,
the Memory tool keeps them behind the Document tool's checks:

- Writes: `set`, `incr`, `merge`, `append_dedupe` and `bounded_list` refuse a
  `doc.chunk:` (and `doc.unit:`) key with a validation error; `delete` and
  `supersede` refuse a unit and a provenance-free (prose) chunk body. A
  consolidated fact's body carries provenance, and the consolidation pass may
  still retire or remove a fact by its `doc.chunk:` id. The off-run key routes
  (`PUT` / `DELETE /v1/_memory/scopes/{scope}/{scope_id}/keys/{key}`) apply the
  same rule to every caller and answer `400 document_row`, pointing at
  `/v1/_document`; they share the Memory tool's whole write rule, so a
  `trace.turn:` key is refused there as well (`400 reserved_key`), and a
  `core/` key (a core memory block, which an operator seeds) is written or
  removed there only by a tenant operator or an admin (`403 permission_denied`
  for a member).
- Tenant reads: reading tenant document rows through Memory needs
  `sql_scopes: [tenant]` as well as `memory_scopes: [tenant]`, the pair the
  Document tool needs. Without it, a call that asks for documents (`documents` in
  `sources`, a `doc.chunk:` prefix, a document filter, a `get` of a prose body)
  is a permission error naming the grant; a search or list that does not ask
  leaves the document class out. Facts, notes and traces are unaffected.
- Access control: for a caller whose access-control set denies reading a
  document, Memory `get` answers that document's chunk, homed fact or unit
  exactly as a missing key, and `list`, `search` and `recall` leave those rows
  out. This holds in a run, over MCP and gRPC, and on the off-run key routes and
  search. A caller whose set cannot deny anything sees no change.
- Deleted chunks: `search` and `recall` leave out every hit on a deleted chunk,
  for every caller, with one lookup per search that returns document hits (RFC
  HW). The body row stays until the retention sweep, for a restore.

### Concurrency, hierarchy, querying

- **Optimistic concurrency.** `update_chunk` takes the chunk's current
  `revision`; the write is a guarded atomic bump
  (`UPDATE … SET revision=revision+1 WHERE id=? AND revision=?`). A stale
  revision affects zero rows → the op returns a conflict instead of a silent
  lost update.
- **`move_chunk`** re-parents (and re-positions) a chunk, with a cycle guard —
  a move that would make a chunk its own ancestor is refused.
- **`query_chunks`** takes structured filters (`document_id` / `type` /
  `status` / `parent_id`, plus `under_path:` which joins the Path tree —
  documents at/under a path → their chunks) **or** a `sql:` escape hatch: a
  raw, read-only `SELECT` against the chunk tables, gated by the SQL Memory
  statement validator (no `ATTACH` / `PRAGMA` / multi-statement / writes).
  It also takes `as_of` (below), so the chunks in force on a date can be
  listed without a semantic query. Each structured row carries the chunk's
  `updated_at` (unix ns), so a client holding a snapshot can tell what
  changed since.
- **`query_documents`** lists whole documents (one row per root) by `type`,
  `status`, `tag`, `title_contains`, `created_after` / `created_before` and
  `under_path`, with `with_summary` for each row's brief. Its `type` filter,
  like `search`, `related`, `query_chunks` and `list_facts`, includes the
  type's subtypes under a confirmed tenant ontology and then reports
  `type_expanded_to`; a sibling class is not a subtype, so a listing of one
  kind names every class of that kind. Under a draft or missing ontology the
  filter is the exact type.
- **Dated content.** Any chunk can carry its own validity period: nullable
  `chunks.valid_at` / `chunks.invalid_at` (unix ns, half-open
  `[valid_at, invalid_at)`, NULL = unbounded on that side), set by
  `create_chunk` / `update_chunk` (an explicit JSON `null` clears an end; the
  revision bumps, no `chunk_revisions` row is written) and round-tripped by
  `export_md` / `import_md` in the per-chunk `<!-- loom: … -->` comment and by
  `sync` / `diff_remote`. It is content time, never write time — nothing
  defaults it — and it is independent of the fact tier: a dated chunk gets no
  `chunk_memory_meta` row, so `list_facts` does not list it. Use it for an
  edition, a tariff or a policy clause; use the fact tier for a claim with a
  natural key and a source span. A fact-tier chunk may carry both intervals,
  and `as_of` (`search`, `related`, `query_chunks`) then requires both to
  contain the instant. `upsert_chunk`'s `valid_at`/`invalid_at` remain the
  fact's sidecar interval. Existing scopes gain the columns (and the
  `chunks_validity` index) through an idempotent migration on first use.
- **Change events.** `update_chunk` / `move_chunk` / `link_chunks` /
  `delete_chunk` publish `{op, chunk_id, timestamp, actor}` to the
  `documents/<id>/chunks` channel, so a watcher (or a co-authoring UI) sees
  edits live. The feed is the document's own: `delete_document` purges it, and
  the channel sweeper purges any feed with no event for a day. Channel
  listings tag it `source: "document"`; the Web UI's Channels page shows the
  feeds only under its **documents** chip, and the MCP `list_channels` tool and
  gRPC `ListChannels` leave them out.

### Integrity — deletes are atomic, edges never dangle

The delete paths were hardened so a cascade can't leave orphans (PR #540):

- `delete_document` and `delete_chunk` run their whole SQL cascade in **one SQL
  Memory transaction** — a mid-cascade failure rolls back, never a
  half-deleted graph.
- `delete_document` cleans edges **bidirectionally** (`from_id IN doc OR to_id
  IN doc`), so an *incoming* cross-document edge from another doc doesn't
  dangle at a deleted chunk.
- `delete_chunk` cascades a chunk + its descendants (and refuses a document's
  **root** chunk — that would orphan the document row; use `delete_document`).
- `link_chunks` validates **both** endpoints exist (cross-document links are
  allowed — both chunks just have to exist), so no edge is born dangling.
- Chunk Memory **bodies** live in a separate store that can't join the SQL
  transaction, so they're deleted **after** a successful commit (best-effort —
  an orphaned body is invisible dead K/V, an orphaned *row* would be visible,
  so SQL-first is the least-bad ordering).

## Off-run: every transport (v1.4.0)

Besides in-band use, Document is a first-class operation on all four wire
surfaces — so a UI or a human can co-author the same documents agents build:

| Transport | Surface |
|-----------|---------|
| HTTP      | `POST /v1/_document` (body = the op-discriminated tool input) |
| gRPC      | `rpc Document(SubstrateRequest) returns (SubstrateResponse)` |
| MCP       | the LoomCycle MCP meta-tool `document` |
| TS        | `client.document(input)` (`@loomcycle/client`) |
| Python    | `await client.document(input)` |

All four dispatch through a single `Connector.Document` method. **Scope and
tenant are resolved server-side from the authenticated principal — never the
wire.** The endpoints are tenant-confined (`ScopeTenant`; `substrate:admin`
also satisfies).

```bash
# create a document, named in the Path tree
curl -sS -X POST localhost:8080/v1/_document \
  -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op":"create_document","scope":"user","title":"Launch plan","path":"/docs/launch"}'
# → {"document_id":"…","root_chunk_id":"…","path":"/docs/launch"}
```

```ts
const doc = await client.document({ op: "create_document", scope: "user", title: "Launch plan" });
const chunk = await client.document({
  op: "create_chunk", scope: "user",
  document_id: doc.document_id, parent_id: doc.root_chunk_id,
  type: "decision", title: "Ship date", body: "## Ship date\n2026-07-01",
});
const open = await client.document({
  op: "query_chunks", scope: "user",
  document_id: doc.document_id, type: "decision", status: "open",
});
```

## Caveats

- **SQL Memory required**.
- **Tenant scope needs two grants** — `tenant` in both `memory_scopes` and `sql_scopes`.
- **Orphaned bodies are best-effort on delete** — see the integrity note above
  (invisible dead K/V; the row side is atomic).
- **`import_md` chunk boundaries are heading lines** — a chunk body containing
  ATX headings (`## …`) re-chunks on import. For loomcycle exports this is
  faithful; for arbitrary prose use the Document Assistant's semantic chunking.

## Where it lives

`internal/tools/builtin/document.go` (the tool + the 4-table schema). The
`Document` tool article (`Context op=help topic=Document`, one article per
operation as `Document/<op>`) is the in-agent reference; `docs/SQL_MEMORY.md` covers the backing store and `docs/PATH.md` the
naming layer.

---

**One-sentence thesis:** A Document is a queryable graph of typed, individually
versioned chunks — prose in Memory, structure in SQL Memory, named in the Path
tree — so agents and humans can co-author and query a document the way they
query a database, not diff a blob.
