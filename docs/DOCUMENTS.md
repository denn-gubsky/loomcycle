# Documents (RFC AK)

A Document is a **chunked-graph document**: instead of one opaque blob, it's a
tree of **chunks** — each a first-class unit with a UUID, a position in a
hierarchy, an optional type, structured fields, graph edges to other chunks,
and a Markdown body — that agents and humans co-author and query.

**Why a chunked graph, not "a Memory blob" or "a Markdown file":** a single
blob/file is opaque to the runtime — you can't ask "every `decision` chunk
still in `status:open`", you can't update one section without rewriting the
whole document (and racing another writer), and you can't link a chunk in one
document to a chunk in another. Storing the *structure* in a queryable form
buys: `SELECT … FROM chunks WHERE type=… AND status=…`, **per-chunk optimistic
concurrency** (two agents edit different chunks without clobbering), typed
chunks (supertag-style `fields`), and cross-document **edges** (`promotes`,
`targets`, …). The body text still lives as Markdown, so a chunk round-trips to
something a human reads.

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

### Scope-wide snapshot (`graph_snapshot`)

`graph_snapshot` returns a whole scope's structure — documents, every chunk
tree, the relations between chunks, Path names and fact flags — in one
columnar answer, so a viewer can draw or mirror a scope without a call per
document. It carries titles and metadata, never bodies.

```json
{"op": "graph_snapshot", "scope": "tenant", "under_path": "/kb", "page_documents": 200}
```

- **Selection.** `under_path`, `document_ids`, `chunk_ids` (the documents
  holding those chunks; with `document_ids`, the union), `types` / `type` (the
  root chunk's type, ontology subtypes included), `statuses` / `status`, and
  `tag` / `tag_prefix` over the documents' own tags, combined with AND.
  `as_of` filters the relations only. `include` picks the sections —
  `documents`, `chunks`, `edges`, `dirents`, `facts`, `projection` (default:
  all but `projection`); a section whose columns index another needs it
  (`chunks` → `documents`; `edges`, `facts`, `projection` → `chunks`).
- **Paging.** Documents in id order, `page_documents` (default 200, at most
  1000 — lowered, never refused) per page, always whole documents. Pass
  `page.next_cursor` back as `after` until it is absent. If the SQL Memory
  row cap (`storage.sqlmem_max_rows`) cuts the chunk read, the page keeps the
  documents it read whole and reports `page.clamped_to`; a single document
  larger than the cap is refused.
- **Cost.** A page reads its own documents' Path names through a reverse
  index (document id → names), so its cost follows the page, not the scope's
  Path tree; only the first page lists the tree, for its `dirents` section.
- **Shape.** Each section is parallel arrays (position `i` of each describes
  one item). `*_idx` columns are positions in another section of the same
  answer; `*_code` columns are positions in `codes` (`types`, `statuses`,
  `kinds`, `fact_classes`, `methods`), `-1` = none.
  - `documents`: `ids, titles, root_chunk_ids, type_code, status_code,
    created_at, updated_at, color_enabled, color_scheme, paths` (every Path
    name, shortest first). `color_scheme` (the display palette) comes over
    HTTP and gRPC; an in-run or MCP call gets it only with
    `include_color_scheme: true`.
  - `chunks`: `ids, document_idx, parent_idx, position, type_code,
    status_code, titles, valid_at, invalid_at, updated_at`, plus `is_fact,
    fact_class_code, fact_confidence, fact_retired` with `facts`. Each
    document's tree comes depth-first in reading order, so `parent_idx`
    (`-1` = root) always points at an earlier row.
  - `edges`: the live relations (the default visibility: no proposed,
    rejected, refuted or retired ones; `include_proposed: true` adds the
    proposed ones) with an end on the page, each once:
    `ids, from_idx, to_idx, kind_code, auto, created_at, status_code,
    method_code, confidence, valid_at, invalid_at`. An end on another page is
    a negative index naming an `external` entry `{idx, id, document_id}`.
    `edge_budget` (default 50000, at most 200000) caps a page and sets
    `truncated: true` when reached.
  - `dirents` (first page only): `paths, kinds, document_idx, document_ids` —
    directories and document names at or under `under_path`.
    `document_idx` is `-1` for a directory or a document on another page;
    `document_ids` names it either way.
  - `projection`: each chunk's place on the scope's 3D map by meaning —
    `{model, basis_version, xyz, missing}`. `xyz` is one `x, y, z` triple per
    chunk, in the `chunks` order, rounded to 4 decimals; a chunk with no place
    on the current map is `0, 0, 0` and its index is in `missing`. `model` is
    the embedder (`<provider>/<model>`). `basis_version: 0` means no map yet:
    `xyz` is `[]` and every chunk is missing. See **Projection** below.
- **Access.** Asked as `read` on the scope's documents, answered like a
  listing: a document the caller's access-control rules hide is left out
  before the page is cut, with its chunks, the relations into it, and its
  Path names (and any directory that leads only to hidden documents). Page
  sizes and cursors are exactly what they would be if it did not exist, and a
  `chunk_ids` entry inside it selects nothing, as a missing id does.

The Web UI's Path console reads it for the `stars` navigator
(`@loomcycle/universe`).

#### Projection — the 3D map

Each chunk gets a place on its scope's 3D map, fitted from the chunks' stored
embeddings, so a viewer can draw chunks that mean similar things near each
other. The vectors never leave the server; only the three coordinates do.

There are two ways to fit the map, chosen by the operator
(`memory.projection.method`, default `pca`). The snapshot's `projection` block
names the one in use as `method`.

- **`pca`** places each chunk on the scope's top three principal components:
  exact, instant, and a new chunk is placed by a formula. On a real scope
  those three axes hold little of the variance, so a document's chunks tend
  to scatter across the map.
- **`umap`** keeps neighbourhoods: a chunk's nearest chunks in meaning stay
  near it on the map, so a document's chunks stay together (measured on 137
  project documents: 83% of a chunk's ten nearest chunks on the map were its
  own document's, against 14% with PCA). Its basis is a sample of the scope's
  chunks (at most `umap_sample_max`, default 10,000) laid out by UMAP; every
  other chunk, and a chunk written later, is placed at the weighted mean of
  its 15 nearest sample chunks, without refitting. A refit starts from the
  previous map and is aligned to it, so the arrangement does not reshuffle.

The rules below hold for both.

- **The basis.** Per scope and per embedder model. A pass fits it from a
  uniform sample of the scope's chunk vectors (at most `sample_max`, and at
  most 64 MB of them) and keeps each chunk's coordinates in SQL Memory. A
  later pass places only what is new or re-embedded, on the same basis, so
  the map does not move under a viewer.
- **Refits.** A new basis version is fitted when there is none, when an
  operator forces one, when the current one was fitted with the other method,
  or when the current one is older than `refit_after` AND `refit_min_new`
  chunks were placed since it was fitted. A refit keeps the map's orientation
  (PCA turns its axes to point the way the previous basis's did; UMAP aligns
  its layout to the previous one), and every chunk is re-placed on it.
  Coordinates of an older version, or of another embedder model, are never
  served: those chunks count as missing until they are re-placed.
- **Two passes at once.** The sweeper and the operator route (or two
  replicas) may refit or place one scope at the same moment. The database's
  keys decide: the first refit to save a basis version wins, and the other
  discards its fit and places on the winner's basis (reported as
  `raced: true`, `refitted: false`); a placement never moves a chunk back to
  an older basis.
- **Bounds.** A pass places at most 5000 chunks (the operator route's `limit`)
  and fits at most once.
- **`search` with `with_projection: true`** adds `query_xyz: [x, y, z]`, the
  query's own place on the map, from the query embedding the search makes
  anyway. On a UMAP map, which has no formula for a new point, the query is
  placed among the search's own hits that have a place (only hits you may
  read, so it never points at documents you cannot see). Absent when the
  scope has no map, or when no hit has a place.
- **Off by default.** It runs only where the operator enabled
  `memory.projection` (see [CONFIGURATION.md §9k](configuration/memory.md#9k-document-projection--the-3d-chunk-map-memoryprojection)).
  Off, on a store with no vector index, or without an embedder, the block is
  the empty one (`model: ""`) and nothing is read.

A background sweeper keeps the maps current when the operator gives it an
interval. To build or refresh one scope now:

    # what WOULD happen (the default — writes nothing)
    curl -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
      "http://127.0.0.1:8787/v1/_document/project?scope=user&scope_id=<subject>"
    # do it
    curl -X POST ... "…/v1/_document/project?scope=user&scope_id=<subject>&dry_run=false"

| param | meaning |
|---|---|
| `scope` | `agent` \| `user` (default) \| `tenant`; `scope_id` / `tenant` choose whose, as for the re-index |
| `dry_run` | `true` (default) reports without writing |
| `refit` | `true` fits a new basis even when the current one is fresh |
| `limit` | the most chunks to place in this call (default 5000) |
| `method` | `pca` \| `umap`: fit with this method instead of the configured one, to compare the two maps of one scope; the next pass under the configured method refits it back |

The response is `{scope, dry_run, model, basis_version, method, placed,
refitted, raced, skipped, unsupported, more}`; call again while `more` is true.
`raced: true` means another pass saved a new basis first and this one placed
on it. `unsupported: true` means the store has no vector index. The route is
operator-admin, like the re-index, answers 409 while `memory.projection` is
off, and makes no model call. A UMAP fit of a large scope takes seconds to a
minute; the call returns when it is done.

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

### Deleting and restoring (RFC HW)

A delete can be undone for a while (RFC HW). `delete_document` and `delete_chunk` from a caller mark the rows deleted instead of removing them. Every read skips a deleted row. The rows stay restorable for `storage.deleted_retention_days` (default 30), and then a sweep removes them for good.

What a delete does:

- It marks the document and its chunks, or a chunk and the chunks under it. A chunk deleted earlier on its own keeps its own time.
- It removes the document's Path names and records them on the document row, so another document may take a name meanwhile.
- It moves the unique keys of the deleted chunks aside (`natural_key`, `identity_key`, `work_key`), so a new chunk may take a key meanwhile.
- It drops the chunks' embeddings and derived search units, and takes their annotations out of the annotation index.
- A fact derived from the deleted text keeps its quote and is marked source-gone. A relation that no live fact states any more ends. The delete records its time on both, so a restore can undo exactly those.
- Bodies, revisions, tags, side rows and relations stay.

`delete_document` with `purge: true` removes the document at once, as before. Only the operator may purge, and only off-run. The runtime's own removals (a move's source, ontology jobs, the annotation pass) also remove at once.

`list_deleted` lists the deleted documents and the deleted chunk subtrees of live documents, each with `deleted_at`, `deleted_by`, `restorable_until`, and what the delete holds against the scope's quota until swept: `chunk_count`, and `held_bytes` (the bytes of the chunks' titles and stored revisions). The answer also sums `held_bytes`. `under_path` narrows it to documents that were named under a path. A caller whose access-control rules do not let it read every document of the scope is refused the whole list, so it never sees a title or a name it may not read.

`restore_document` brings one delete back:

- by `id`, or by the `path` the document had (with `id`, `path` is a new name to restore under);
- or a chunk subtree by `chunk_id`, when its document is live and its parent is not deleted.

It brings back only the rows that delete marked, and puts the names and keys back. If another document took a name, or another chunk took a key, the restore is refused and the refusal names it. Pass `path` to restore under another name. The bodies are re-embedded and the annotations re-indexed. Derived search units come back on the next `derive_units` pass. The relations the delete ended and the facts it marked source-gone come back, unless something else changed them since.

Who may restore:

- off-run: the scope's owner (the user, for the user scope), the tenant's operator, or the admin;
- in a run: only an agent that holds the scope in `restore_scopes` (an AgentDef field: `agent`, `user`, `tenant`; unset grants none);
- a run that holds `Document` in `read` or `no_delete` mode is refused, whatever its grant.

Subject erasure is not affected: it drops the subject's whole SQL Memory database and user Memory, deleted rows included.

Where to call them. Both ops travel the same Document surface as every other op, so each transport has them with the same rules (no separate restore route):

- HTTP: `POST /v1/_document` with `{"op": "restore_document", ...}` or `{"op": "list_deleted", ...}`; `?scope_id=` and `?tenant=` browse another subject or tenant as for any document op. A refusal is a `422 tool_refused` carrying the tool's text (a taken name is named there).
- gRPC: the `Document` RPC. MCP: the `document` tool.
- TypeScript: `client.restoreDocument()` and `client.listDeletedDocuments()`. Python: `restore_document()` and `list_deleted_documents()`.
- Web UI: **Documents → Recently deleted** lists the user or tenant scope's deletes with the time left and the space held, and restores one, under a new name when its old one was taken.
- An agent registered with MCP `register_agent` takes `restore_scopes` too.

### Copying documents between scopes (`copy_documents`)

A document lives in one scope (agent, user or tenant), and every one of its
rows is keyed by that scope. `copy_documents` copies a set of documents
(`document_ids`, `under_path`, `under_paths`; at most 500) from `scope` into
`to_scope` on the server.

**Why on the server.** `export_md` + `import_md` from the client would mint new
ids, keep only the current bodies, drop every relation between two of the
documents, and pass every body through the caller. Copying the rows keeps all
of it.

**What it carries.** Everything `delete_document` clears:
- the document row, its chunks and their tags, revisions, canvas layout and
  image bytes;
- the document's tags and types;
- each chunk's body (with its import provenance) and derived units, indexed
  again in the target by the deployment's embedder;
- the Path names, rewritten by `path_map` (longest prefix wins);
- the statements between members of the set, with their evidence.

Each table is read with `SELECT *`, so a column a later migration adds travels
without the op naming it.

**What stays behind.**
- A statement with one end, or one evidence quote, outside the set stays in the
  source and is listed under `dangling`.
- The tenant ontology, subject documents and documents holding facts are refused
  by name. Facts and subjects have an identity (their natural key) that a copy
  between scopes would split.
- A target name already taken is refused (`path_collision`), and so is a work
  key or identity key the target already holds (`key_collision`). Each refusal
  names its document, and the rest of the set goes ahead.

**Safety.**
- It is a **dry run unless `dry_run: false`**.
- The target scope goes through the same gate as any call's `scope`: tenant
  needs both grants.
- Under access control, the op needs read on each source document and write on
  each target name. A document the caller may not read is left out of the set
  before anything is checked: under a path it is neither refused, counted nor
  listed, and named by id it is refused as `not_found`, as a missing id is.
- A copy gets new ids, and its root records `copied_from: {scope, document_id}`.
- One document's rows go into the target in one transaction, read in full
  before it opens: a SQLite scope has one connection.
- Each copy is announced on `documents/ingested` with reason `copied`.

### Moving documents between scopes (`move_documents`)

`move_documents` takes the same set and `path_map` as `copy_documents` and
carries the same rows, but **keeps every id** (document, chunks, statements,
evidence) and removes the documents from `scope`. A reference to any of them
still resolves, now in `to_scope`. A move into the same scope is refused; that
is the Path tool's `mv`.

**Relations at the edge of the set.** A relation cannot span two scopes. A
relation between a moved document and one outside the set refuses the move,
and the dry run lists it under `dangling` with `blocked_by:
"dangling_relations"`. `dangling: "drop"` moves the set and deletes those
relations with the source (`dropped` counts them).

**Refusals.** Those of a copy, plus `id_collision` when `to_scope` already holds
the id. A live lease on the source scope (a links-agent pass) refuses the whole
call; retry when it ends. Under access control a move also needs write and
delete on each source document, and `dangling: "drop"` needs link on both ends
of each relation it deletes; a relation into a document the caller may not read
blocks the move (`blocked_by: "forbidden_relations"`) without being listed.

**Confirming.** It is a dry run unless `dry_run: false`, and a real move needs
`expect_count`, the dry run's `counts.documents`. If the set changed, nothing
moves.

**The order, and resuming.** The scopes' SQL rows, bodies and Path names are
separate stores, so a move writes in an order that keeps something whole:
1. Each document's target rows go in one transaction with a row in the target's
   `document_moves` table, the unfinished-move marker. Then its bodies, then the
   relations between members.
2. Each target is checked against its source: chunk, revision and asset counts,
   and no failed body or relation write.
3. The source is removed as `delete_document` removes it, except the change
   feed, which belongs to the id and carries on.
4. The target is named, its marker cleared, and it is announced on
   `documents/ingested` with reason `moved`.

The **same call again resumes** from any step. A target holding this move's own
marker is its unfinished work, not an `id_collision`; a marker whose source is
gone only needs step 4, which every move between the same two scopes finishes
first (a dry run lists them under `to_finish`). A document that could not be
checked or removed is reported under `unfinished` and keeps its source.

**While a move is unfinished** the target's `query_documents` and
`graph_snapshot` leave the document out, and it has no Path name in the target
yet. Memory search is not filtered: for the seconds a move takes, or until an
interrupted one is resumed, a search reading both scopes can find the document
in each.

**Audit.** With `LOOMCYCLE_AUDIT_LOG_PATH` set, each real move writes a
`document_move` record: the caller, both scopes, the ids moved and the counts.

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

## Watching documents change — the reader feed (RFC FV)

A view of a scope's documents (a list, a map) can stay current without
reloading on a timer: `GET /v1/_document/feed` streams, as SSE, a frame each
time a document the caller can list changes.

**Why a second feed.** `GET /v1/_document/changes` is the operator's
tenant-wide feed, and it stays the operator's: it names every chunk the tenant
writes, and its `seq` cursor counts, by its gaps, writes to documents a member
may not list. The reader feed shows one scope, only documents the caller may
read, and has no cursor.

```
GET /v1/_document/feed?scope=user|tenant[&scope_id=…][&tenant=…]
```

- **Who.** Gated like `POST /v1/_document`: a tenant member may open it, and
  `scope`, `scope_id` and `tenant` resolve exactly as there (from the
  principal; `tenant` is an admin's focus). `scope: tenant` needs the tenant
  scope's memory and SQL grants. `scope: agent` is refused (`400`): agent
  scopes are private to their runs.
- **Frames.**
  - `event: feed`, first: `{enabled}`. `enabled: false` means the server
    captures no changes (`LOOMCYCLE_MEMORY_CHANGES_ENABLED` unset); the stream
    idles, so reload on a timer instead. (The operator feed's embedder health
    is not sent: it is the deployment's infrastructure state.)
  - `event: change`: `{type, chunk_id, document_id, at}`, with `type` one of
    `document.chunk.updated`, `document.chunk.deleted`,
    `document.edges.changed` (a statement written, ruled on or removed — one
    per endpoint document; `chunk_id` is the endpoint in that document).
    Changes of one type to one document within one server poll arrive as one.
    Value-free: refetch the document, e.g. with `graph_snapshot document_ids`.
  - `event: error`: `store_unavailable` is non-fatal (the server retries).
    These close the stream: `access_unavailable` (the caller's access could
    not be re-checked), `credential_revoked` (the credential no longer
    authenticates or is no longer admitted to the route) and
    `credential_expired` (the token's lifetime ended).
- **No cursor.** The stream starts at the current head and never sends a
  `seq`. After any disconnect, reload the view and open a new stream.
- **Re-authenticated.** Every 30 s the stream authenticates its request again
  exactly as a new request is (a revoked, retired or expired token, a disabled
  or unapproved user, or lost route access ends it) and re-reads the caller's
  rules; a token with a fixed end ends the stream at that instant.
- **Access per frame.** A document must be readable under the rule
  `graph_snapshot` and `search` apply. Answers are cached per stream for at
  most 30 s, so a revoked grant stops frames within that window. A frame for a
  document that no longer exists is sent only when nothing the caller holds
  restricts reading the scope; otherwise it is dropped and the client
  reconciles on its next reload.
- **Limits.** At most 4 concurrent streams per principal on a replica; the next is
  refused with `429 too_many_streams`.
- **Transports.** HTTP SSE only. TS: `client.documentFeed({scope, scopeId?,
  tenant?, signal})`, an async iterator of `{kind: "feed" | "change" |
  "error", payload}`. The star map (`@loomcycle/universe`) reads it over its
  host's connection and splices the named documents in place.

```ts
for await (const f of client.documentFeed({ scope: "tenant", signal })) {
  if (f.kind === "feed" && !f.payload.enabled) startPolling();
  if (f.kind === "change") refetch(f.payload.document_id);
}
```

What the feed knows comes from the write: every write and delete of a chunk
body records its document (a deletion could not be placed afterwards — the
chunk row is gone), the statement paths record `document.edges.changed`, and
the ops that change a chunk or a document without rewriting a body —
`update_chunk` (title, type, status, fields), `move_chunk`, `reorder_chunk`
and `set_path` — record `document.chunk.updated` themselves (`chunk_id` empty
for `set_path`). Moving a chunk between documents without rewriting its body,
renaming or removing a document's name with the `Path` tool, edges written by
a chunk body's inline `[[links]]`, and edges removed by deleting a chunk are
not announced to the far document; a reload picks them up.

The operator feed (`GET /v1/_document/changes`) is unchanged except that its
frames now carry `document_id` and it also shows `document.edges.changed`
rows; members use the reader feed.

## Search: indexing, re-indexing and reranking

How a question finds a chunk: what text each chunk is indexed under, how that index stays true as the tree changes, what `Document op=search` runs, and the optional model rerank on top.

**Why this shape, not the alternatives.** It was measured before it was built (RFC DM), on QASPER papers and on 911 Natural Questions over Wikipedia pages:

- **An index-only header** naming the document and section beat indexing the bare content: R@5 went from 0.912 to 0.935, p=0.0046. The alternatives cost more and did no better:
  - LLM-written chunk context (the Anthropic contextual-retrieval pattern) had to beat this free header, and did not.
  - A generated document map did not transfer to a held-out set.
- **A listwise rerank** of the top 20 candidates by one local model was the largest lever: R@1 went from 0.515 to 0.754 and R@5 from 0.935 to 0.959. It costs a model call per search, so it is opt-in per agent, never a default.

The header changes only what is FOUND. A chunk's body, and everything `get_chunk`, `export_md` and search results return, are unchanged.

### How a chunk is indexed

Every chunk is embedded, and full-text indexed where the store has a word index, under its **index text**:

    <document title> — <heading path>
    <content>

The heading path is the chunk's ancestor titles below the root, joined with " > ". For example, a chunk under *Setup › Install* in a document titled *Guide* is indexed as `Guide — Setup > Install` followed by its body.

**Measured (2026-09-29, through the built feature).** The header is on by default.
- **Corpus:** 652 UK government guidance pages in one pooled store; the header was compared against the same text indexed without it.
- **Retrieval:** the right section was in the top 5 for 86.0% of questions, against 76.8% without it (p = 8e-42).
- **Answers:** a reader's answers improved (F1 +0.043).
- **Where the gain comes from:** mostly from choosing the right section within a page, since finding the page itself moved only +2.2pp. The gain is largest under distinctive headings.
- **Research doc:** `/documents/research/document-retrieval-conditionalqa`.

- **Derived, never stored.** The header is built from the chunk tree at index time, so there is no stored copy to go stale. The chunk's body is exactly what the author wrote.
- **Every writer uses the same builder**: the write path, `/v1/_memory/backfill_embeddings`, `/v1/_memory/reembed` and the re-index pass.
- **Special cases:**
  - Image and Mermaid chunks keep their own embed text (description or caption; diagram labels) and gain the same header line.
  - A bodyless heading is indexed under its header alone, if its own title has letters.
  - A title part with no letters in it (an empty title, "---", a bare number) is left out of the header.
  - A bodyless document root is **not** indexed. It used to outrank every section for a query that named the document. The title stays findable through every section's header.
- **If the tree cannot be read**, a chunk is indexed under its content alone, never under nothing. An empty index text is what the purge treats as "un-index this chunk".

### Keeping the index current — POST /v1/_document/reindex

A header depends on the titles above a chunk, so the index follows the tree.

- **Renaming** a heading or a document (`update_chunk` with `title`) re-indexes that chunk's whole subtree. A root rename is a document rename and re-indexes every chunk in it.
- **`move_chunk`** re-indexes the moved subtree.
- **How it runs:** up to 32 chunks are re-indexed during the call; beyond that, in the background. It is embedding calls only, with no model call. A failed embed leaves the chunk under its old text until the next pass, and never fails the write.
- **A chunk that derives to nothing** (renamed to a letterless heading, a bodyless root) has its stored vector deleted, rather than keeping the vector of what it used to say.

**Existing stores.** Chunks written before the header existed keep their old vectors until something rewrites them. Nothing migrates automatically: re-embedding a large store is the operator's decision about embedder load. The operator pass is:

    # what WOULD change (the default — writes nothing)
    curl -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
      "http://127.0.0.1:8787/v1/_document/reindex?scope=user&scope_id=<subject>"
    # do it
    curl -X POST ... "…/v1/_document/reindex?scope=user&scope_id=<subject>&dry_run=false&limit=200"

| param | meaning |
|---|---|
| `scope` | `agent` \| `user` (default) \| `tenant`; `scope_id` / `tenant` choose whose, as for the other browse routes |
| `dry_run` | `true` (default) reports without writing |
| `limit` | chunks to **change** per call (default 200). Chunks already up to date are stepped over and do not count, so a mostly-current store still makes progress. A call also stops after examining 5,000 chunks. |
| `after` | resume cursor: pass back `next_cursor` while `more` is true |

The response is `{scope, dry_run, examined, up_to_date, reindexed, unindexed, failed, failed_keys, annotations_examined, annotations_up_to_date, annotations_reindexed, annotations_unindexed, annotations_failed, next_cursor, more}`.

- **Annotations too.** With `scope=tenant` (the only scope annotations live in), the pass then walks the annotation records and re-embeds each index row whose vector is missing, was made by another embed model, or sits under text other than what the record derives now; the `annotations_*` counts report it. A declared taxonomy node record has no row, and a leftover one is removed (`annotations_unindexed`). `limit` counts changed chunks and annotation rows together, and `next_cursor` resumes in whichever phase a call stopped. A dry run with no embedder configured judges the text alone.

- The pass is **idempotent**: a chunk already indexed under its current text costs one read and no embedding call.
- It needs SQL Memory (503 `sqlmem_unavailable`), and for a real run an embedder (503 `embedder_unavailable`).
- Operator-admin scope today.

### Document op=search — the memory search pipeline

`Document op=search` runs the same search as `Memory op=search`, restricted to chunk bodies (`prefix: doc.chunk:`), on the server's own memory backend. Both tools share one backend instance, so they rank the same chunks in the same order, and whatever that backend is configured with (the rerank below) applies to both.

- **Hybrid where the store has a word index** (Postgres with pgvector): the vector leg and a full-text leg are fused by reciprocal-rank fusion (RRF). A name, a code or an error string that the embedding misses is found by its words.
  - Verified live: a chunk holding `E4711` ranks first for "E4711", in both legs.
- **Meaning-only without a word index.** Every `rank_score` then equals its `score`.
- **Hits** are `{chunk_id, score, rank_score, title, type, document_id}`:
  - `rank_score` is what the order used.
  - `score` is the raw strength of the match that first found the chunk: the cosine similarity, or, for a chunk found only by its words, a word-match weight on a different scale.
- Every chunk body is searched, including chunks memory's facts are homed in. That is why the op filters by the key prefix and not by `sources=[documents]`.
- **Side effect:** as with `Memory op=search`, a returned chunk's access count is bumped, which feeds the ranker's frequency term.

#### Filtered search — aiming `search` and `related` at one corpus

One scope often holds several corpora — board files, regulator norms, decisions, a gate's own reports. Each retrieval leg keeps at most 51 candidates, fused and then reranked, so for wording common to all of them the pool can hold none of the corpus a caller wants, and no amount of post-filtering fixes a pool filled from the wrong place. `search` and `related` therefore take structural filters that are applied **inside every leg, before its limit**:

| Argument | Meaning |
|---|---|
| `under_path` / `under_paths` | chunks of documents named at or under any of these paths (this scope's tree) |
| `exclude_under_path` / `exclude_under_paths` | never chunks of documents named at or under these paths |
| `document_id` / `document_ids` | only these documents |
| `exclude_document_ids` | never these documents |
| `type` / `types` | chunk type, each widened to its ontology subtypes (reported as `type_expanded_to`) |
| `status` / `statuses` | exact status |
| `tag` / `tag_prefix` | exact tag / the tag or anything nested under it |
| `as_of` | unix ns; chunks whose validity contains the instant — the chunk's own `valid_at`/`invalid_at` AND, for a fact-tier chunk, its sidecar interval (a chunk with no interval always passes — the `graph_recall` rule) |

Kinds combine with AND, values within a list with OR; a singular and its plural twin are one filter (their union).

**How it works — resolve in SQL Memory, restrict in the main store.** The filter is resolved once per call, in the scope's SQL Memory (`chunks`, `chunk_tags`, `chunk_memory_meta`, the Path tree), to a set of chunk ids. That set travels to the store as `MemorySearchFilter.IDs` (or `ExcludeIDs`), an *id segment* relative to the key prefix: for `doc.chunk:<id>` it is the chunk id and for a derived unit `doc.unit:<id>:<kind>:<n>` the same chunk id, so one list restricts the vector leg, the full-text leg and both unit legs alike. Postgres applies it in the statement (`split_part(...) = ANY($ids)`), before `LIMIT`; fusion, unit resolution, dedup and the rerank then only ever see filtered rows. Resolving at query time against the tables that own the structure means a filter is correct the moment a chunk is moved, retyped, retagged or renamed — there is no denormalised copy to keep in step. An id-filtered statement is planned per execution (sent unnamed), because a cached generic plan cannot hash the bound list and walks it for every row (measured 9 ms → 18.4 s on 20,000 ids).

- **Response.** Only when a filter was given, the response carries `filter: {applied, matched_documents, matched_chunks, type_expanded_to?, inverted}`. A filter-free call is byte-identical to before (no resolver runs). `matched_chunks: 0` returns `{chunks: [], filter}` without embedding the query.
- **Size.** When the matched set is more than half the scope, its complement is sent as a denylist instead (`inverted: true`); an exclusion-only filter is always a denylist. The list sent is capped at 50,000 ids; over it the call is refused with a business error `filter_too_wide` carrying `matched_chunks`, `scope_chunks` and the cap — never a silent post-filter. The list's size is recorded on the `loomcycle.memory.search` span as `loomcycle.memory.filter.ids` / `loomcycle.memory.filter.exclude_ids`.
- **Isolation and access control.** Paths resolve in the caller's own tenant + scope tree; a foreign document id resolves to nothing. For a caller whose access-control set can deny it reading part of the scope, the filtered set is narrowed to readable documents before anything is counted or sent, and always travels as an allowlist (never inverted — a denylist would have to name the unreadable chunks): no id of a denied document reaches the store, and no count or refusal moves when a denied document changes. The listing post-filter still runs on the answer. A filter-free search is not narrowed this way; it keeps the plain post-filter.
- **Tiers.** The id predicate is Postgres-only, which is the only tier with vector and full-text legs; sqlite ignores it.

##### The same filters on `Memory op=search` and `op=recall`

A caller that recalls through the Memory tool — where chunk bodies come back beside facts and notes — can aim the documents half with `under_paths`, `exclude_under_paths`, `document_ids` and `exclude_document_ids` (lists only; the chunk-level predicates stay on `Document op=search`). The Memory tool does not reach SQL Memory: it holds the Document tool as a `DocumentFilterResolver` (`internal/memory`), wired at boot and read at call time, which runs the same resolution above — access-control narrowing, inversion and the cap included — in the SQL Memory scope matching the call's memory scope, and returns the chunk-id lists `SearchQuery` already takes.

- **Scope gate.** Resolving is a SQL Memory read, so it goes through the Document tool's own scope gate (`resolveScope`: the grants and the isolated-member confinement) and provisions nothing — a scope with no SQL Memory or no document tables simply matches nothing. A gate refusal is reported as `Document op=search` reports it: a **permission** error naming the missing grant (e.g. `sql_scopes: [tenant]`) or the confinement. Every scope, each in its own tree: on `tenant` the filters resolve in the tenant's SQL Memory tree, and need both tenant grants — a tenant-scope Memory call without `sql_scopes: [tenant]` is refused with the **permission** error of the tenant read rule (see "Memory and document rows") before anything is resolved.
- **Documents only.** In a mixed search the lists must not drop a note or a fact for not being a chunk id, so the store filter carries `IDsPrefixes` (`doc.chunk:`, `doc.unit:`): only provenance-free rows under those namespaces are held to the lists, the segment cut after whichever prefix matched; a fact homed in a chunk carries provenance and passes. A search on exactly the chunk namespace (Document `search`) keeps the plain rule. The denylist is planned as a hashed anti-join on the document segment, outside the class condition.
- **Accepted only where documents can come back.** No `sources` or `sources` including `documents` on `search`; on `recall`, whose default is facts and notes, `documents` must be asked for. Otherwise the call is refused with a validation error naming the selector — never run with a filter it would ignore. Refused too when no resolver is wired or SQL Memory is off ("documents not configured on this server"), and when the agent's memory backend is not this server's in-process one (a remote backend cannot interpret the ids).
- **Nothing matched.** A documents-only call answers `{entries|memories: [], filter}` without embedding; a mixed call keeps its facts and notes and drops the document class at the store (an empty id list would mean "everything").
- **Response.** The same `filter: {applied, matched_documents, matched_chunks, inverted}` block beside `entries` / `memories`, only when a filter was given. A path is a name in one scope's tree, so a caller recalling in several scopes makes one call per scope and gets each scope's own counts — except for documents, which `documents_scope` (next section) brings into the same call, the filters then aimed at that scope.
- **Access control on the hits.** Independently of any filter, a Memory search's or recall's hits are checked against the caller's access-control set by key: every `doc.chunk:` hit, and every unit through its chunk, whatever the row's class, is kept only when `Document op=search` would keep it. A chunk with no document row is dropped. A caller whose set cannot deny anything gets no lookup.
- **Off-run search.** The operator console's `POST /v1/_memory/search` takes the same four lists (TS `memorySearch`: `underPaths`, `excludeUnderPaths`, `documentIds`, `excludeDocumentIds`) and answers with the same `filter` block, only when a filter was sent. It runs the Memory tool's own resolution step with the Document tool as resolver, under the caller's authoritative identity: the principal's tenant, the request's `scope_id` as the subject, the operator-plane grants the off-run Document routes use, and the principal's access-control set for the narrowing. The same identity checks the hits, as above, and a failed check fails the request (500) rather than returning hits unchecked. A refusal is answered by its class: `400 invalid_filter` (validation), `403 permission_denied`, `400 filter_unavailable` (no SQL Memory, filter too wide). A `tenant` search resolves its filter in the tenant's tree.

##### Another scope's documents in the same call (`documents_scope`)

An agent often remembers in one scope and consults its reference corpus in another: its own notes in `user`, the organisation's documents in `tenant`. `Memory op=search` and `op=recall` take `documents_scope: agent | user | tenant` to search both in ONE call, instead of two calls merged by hand.

- **Two legs, one list.** The primary leg is the call as it stands: its `scope`, `sources`, `prefix` and `when`. The document leg is the prose of `documents_scope`, and only its documents. The query is embedded once. Both legs are fused into one pool, with one rerank (when the operator enabled it) and one `top_k`. `when`, the rerank setting and the derived-unit setting apply to both legs; `prefix` applies to the primary leg only.
- **Every hit names its scope.** With a `documents_scope` different from `scope`, each entry (search) or memory (recall) carries `scope`. Without it, no key is added and the response is byte-identical.
- **Filters aim at the document leg.** `under_paths`, `exclude_under_paths`, `document_ids` and `exclude_document_ids` resolve in the `documents_scope` tree and narrow its documents only. The `filter` block then carries `scope`. The primary scope's documents, if its `sources` include them, are not filtered.
- **Authority.** The document leg needs the Memory tool's own `memory_scopes` grant for that scope AND everything `Document op=search` in that scope needs (`Document.resolveScope`: both tenant grants for `tenant`, isolated-member confinement, the user id). A refusal of either refuses the whole call with a permission error naming the missing grant; the call never answers from one scope. The tenant is the run's own.
- **Access control.** The caller's access-control set is applied to each leg's hits in that leg's scope, by key (`doc.chunk:` and every unit through its chunk), whatever the row's class: a fact homed in a denied document's chunk is dropped too. A caller whose set cannot deny anything gets no lookup.
- **Equal scopes.** `documents_scope` equal to `scope` is shorthand for adding `documents` to `sources`, and the answer is that call's, byte for byte, on any memory backend. A search with no `sources` already returns documents and is left alone; a recall's default (facts and notes) gains documents.
- **Refused:** an unknown value; `sources: [traces]` with a different `documents_scope`; a different `documents_scope` when the agent's memory is served by another backend, or when this server has no documents (no SQL Memory).
- **Reads only.** Nothing the leg finds is written anywhere.

**Off-run.** `POST /v1/_memory/search` takes `documents_scope` and `documents_scope_id` (TS `memorySearch`: `documentsScope`, `documentsScopeId`). `documents_scope_id` names the second subject as `scope_id` names the first, under the same rules: required for `agent` and `user`, ignored for `tenant`, and the tenant always comes from the token. The leg goes through the Document tool's gate under the caller's identity (the identity the first scope's filter uses), and each scope's hits are checked against the caller's access-control set in that scope. Hits carry `scope`, and the response echoes `documents_scope` and `documents_scope_id` (`""` for tenant), only when a second scope was searched.
- `documents_scope` equal to `scope` with the same subject is the sugar above. With a different `documents_scope_id` it is refused (`400 invalid_documents_scope`), because hits name their scope, not their subject.
- Other refusals: `400 invalid_documents_scope` (unknown value, or combined with `[traces]`), `400 missing_documents_scope_id`, `400 filter_unavailable` (no documents on this server), and `403 permission_denied` from the Document gate.

#### The word leg's language — `memory.fulltext`

The full-text leg matches words through a Postgres *text search configuration*. A configuration decides how a word is reduced before it is compared: `english` turns "contracts" and "contract" into the same lexeme, `simple` only lowercases. Until this block, the leg always used `english`. On a corpus in another language an inflected term therefore never matched its other forms, and the vector leg carried the search alone.

```yaml
memory:
  fulltext:
    config: english   # any configuration Postgres knows; default english
    unaccent: false   # strip diacritics on both sides (the `unaccent` extension)
```

- **Server-wide.** The words live in one generated column on `memory_embeddings`, shared by every tenant and scope, so there is one setting per server.
- **A change rebuilds the column at the next boot.** Startup compares the setting with the one recorded on the column. When they differ it drops the column and its GIN index, re-adds them under the new configuration and records the new setting, all in one transaction. The table is locked while this runs, for a time proportional to its rows; startup logs the old setting, the new one and the row count first. A restart with the same setting does nothing. An unset block never touches the column the migrations built. Replicas booting together serialise on an advisory lock, so only the first rebuilds. A rebuild needs a restart; a config reload does not apply it.
- **Who applies it.** The server boot, and `loomcycle migrate up --config <yaml>` (with `--dsn` alone it has no setting to apply). Other subcommands that open the store, such as `loomcycle tokens`, never rebuild the column. The rebuild is DDL on `memory_embeddings`, so the role that runs it must own that table. If the server's role does not, apply the change with `migrate up --config` as the role that owns the schema; the server then finds the column already matching and changes nothing.
- **The query side follows the column**, not the process's own config. The search reads its query text with the same configuration and the same unaccent pass the column was built with, re-reading the setting recorded on the column at most every 30 seconds. An accented query and an unaccented row (or the reverse) both match.
- **Rolling a change across replicas is last-writer-wins.** A replica that boots with a different setting rebuilds the column and logs a warning naming the column's setting and its own. The replicas already running follow the new column within 30 seconds; one still configured with the old setting rebuilds it back when it next boots. Put the new setting in every replica's config before restarting any of them.
- **An in-place change to a text search configuration** (`ALTER TEXT SEARCH CONFIGURATION … ALTER MAPPING`, a new dictionary) keeps its name, so no boot sees a change, and the stored words stay as the old mapping reduced them. Force a rebuild by overwriting the recorded setting, then restart or run `migrate up --config`:

  ```sql
  COMMENT ON COLUMN memory_embeddings.embed_text_tsv IS 'rebuild';
  ```
- **A configuration Postgres does not know fails the boot**, naming it. A search that silently stayed English is the defect this setting fixes. The value must be a name (`letters, digits, _`, optionally `schema.name`) because it is written into DDL.
- **Languages Postgres does not ship.** Postgres ships Snowball stemmers for about thirty languages (`\dF` in psql lists them), but not for Ukrainian. For Ukrainian, install a hunspell dictionary on the database server and create a configuration from it:

  ```sql
  -- files uk_ua.affix / uk_ua.dict / uk_ua.stop in $SHAREDIR/tsearch_data
  CREATE TEXT SEARCH DICTIONARY ukrainian_hunspell (TEMPLATE = ispell, DictFile = uk_ua, AffFile = uk_ua, StopWords = uk_ua);
  CREATE TEXT SEARCH CONFIGURATION ukrainian (COPY = simple);
  ALTER TEXT SEARCH CONFIGURATION ukrainian ALTER MAPPING FOR word, hword, hword_part WITH ukrainian_hunspell, simple;
  ```

  Then set `config: ukrainian`. Without a dictionary, `simple` plus `unaccent: true` matches exact word forms only.
- **`unaccent`** creates the extension in `public` if it is missing (trusted since Postgres 13, so the database owner may), and an `IMMUTABLE` wrapper, `loomcycle_fts_unaccent`, that the generated column can use. An extension that already exists is used where it is.
- **Tiers.** Postgres with pgvector only, the one tier with a word leg. sqlite ignores the block.

### The opt-in rerank — memory.reranker + memory_rerank

One model call per search reorders the first N candidates. The model reads the question plus each candidate's **index text** (so every candidate arrives labelled with its document and section), each truncated to a character budget.

**Two kinds** (`memory.reranker.kind`):
- **`listwise`** (the default): a chat model answers with a JSON array of candidate numbers, and the reply is repaired.
- **`decision`**: a decision model (Ollama ≥ 0.35, `/v1/systemone`; e.g. `nimble`) answers one typed choice over the candidates with a probability for each, and the candidates are ordered by probability.
  - There is no reply to parse, so it cannot fail as `unparseable` or name a passage outside the pool.

**Measured.** The rerank is the largest retrieval lever the document work found, on four corpora:
- On QASPER (held out), NQ and PolicyQA, it was tested as a probe stand-in.
- On ConditionalQA, through this feature, with 20 candidates × 1,200 characters (all 2,515 questions):

| kind | model | right section in top 5 (none → reranked) | in top 1 | median rerank time |
|---|---|---|---|---|
| `listwise` | `qwen3.8` (27B) | 86.0% → 93.3% | 58.8% → 81.2% | about 4.4 s |
| `decision` | `nimble` (9B) | 86.0% → 93.3% | 58.8% → 77.0% | **1.45 s** |

- **How the kinds compare:** the decision kind reaches the same top 5 at a third of the latency with a third of the model, and is somewhat worse at rank 1.
- **Answers:** with the listwise kind, a reader's answers improved (F1 +0.047), to within 0.025 F1 of reading the gold sections directly.
- **Memory recall** (LoCoMo): reranking recall lifted recall@5 by about +15 points with either kind. For the listwise kind, a 40-row pool lifted multi-hop recall@5 by a further +7.8 points over 20 (0.517 → 0.595).
  - **It did not change an agent's answers:** with recall reranked over consolidated facts, LoCoMo binary-J went 0.780 → 0.782 over 383 paired questions (p = 1.0).
  - Treat memory reranking as a retrieval improvement, not an answer-quality one.
- See `/documents/research/document-retrieval-conditionalqa`, `/documents/research/document-rerank-decision-models`, `/documents/research/memory-rerank-locomo` and `/documents/research/memory-rerank-answers`.

**The operator declares the model**, shaped like the embedder. There is no default: without this block no search is reranked anywhere.

```yaml
memory:
  reranker:
    kind: listwise                # the default; or decision (below)
    provider: ollama-local        # a provider declared in providers:
    model: qwen3.6:latest
    effort: low                   # thinking off on a hybrid local model (as measured)
    timeout_ms: 30000             # default 30000 — raise it on a shared GPU (see below)
    context_tokens: 16384         # default; Ollama num_ctx (it silently truncates to 4096 otherwise)
    sources: [documents]          # the default; add facts, notes to rerank agents' recall
    # base_url / api_key_env: override the provider's, as for the embedder
```

```yaml
memory:
  reranker:
    kind: decision
    provider: ollama-local        # must be an Ollama provider (/v1/systemone is Ollama's)
    model: nimble                 # `ollama pull nimble`
    timeout_ms: 30000
```

**Rules for the decision kind:**
- **Load-time refusals:** `effort` and `context_tokens` do not apply, and setting them fails config load. So does a non-Ollama provider.
- **At most 26 candidates** are shown, the model's options A–Z. A larger `candidates` is cut to 26, the rest keep their places, and the report's candidate count says 26. This is why its default pool is 20, not the listwise kind's 40.
- **The model never truncates its input.** A prompt over its window (8,192 tokens for `nimble`) is refused, and the call is retried with every candidate cut to half, then a quarter, of its characters. If it still does not fit, the search keeps its order and reports `prompt_too_large`. Measured: no ConditionalQA pool needed a cut at 20 × 1,200 characters.
- **The probabilities stay internal:** they rank well but are overconfident (of the pairs scored above 0.9, only 42% were relevant), so a caller must not threshold on them.

A declared block that cannot be built fails boot. Like the embedder, it is not rebuilt on config reload.

**On a GPU shared with other workloads, `timeout_ms` must cover a model reload, not just the call.**
- When another workload loads its own models, Ollama evicts the reranker's model. Reloading it took about 13 s in the measurement, plus the queue.
- The 30 s default then timed out on every rerank, and every search silently fell back to its unreranked order. `reranked: false` / `timeout` in the response is the tell.
- 120000 held there.
- For the listwise kind, matching `context_tokens` to the num_ctx other callers use for the same model avoids a reload on every switch.

**Each agent opts in** (in yaml, agent frontmatter, or the AgentDef create/fork overlay, which merges per field):

```yaml
agents:
  researcher:
    memory_rerank: { enabled: true, candidates: 40, max_chars: 1200 }
    # candidates: default 40 for listwise, 20 for decision [2-50]; max_chars: default 1200 [200-20000]
```

- **The `candidates` default follows the reranker's kind:**
  - **40 for listwise**, the measured gain above. At 1,200 characters this is about 12,000 prompt tokens, which the 16,384-token `context_tokens` default holds.
  - **20 for decision**, which can show at most 26.
  - An agent that sets `candidates` gets exactly that, whatever the kind.
- There is **no tool parameter and no per-run override**. The model cannot request a rerank, change its budget or switch it off.
- The setting is content-identifying: it is part of `content_sha256`. The kind-dependent default is resolved at search time, so leaving `candidates` unset does not change an agent's hash.
- By operator decision, there is no operator-level ceiling on an agent's `candidates` / `max_chars`. Local models cost nothing, and cloud reranks are covered by the run ledger and token budgets.

**Where it applies — `memory.reranker.sources`** (operator-wide; values `documents`, `facts`, `notes`, `traces`):
- **The default `[documents]`:** `Memory op=search`, `Document op=search`, and `recall` when its `sources` include `documents`. Only a search that can return chunk bodies is reranked. A facts/notes-only selector, or a `prefix` outside `doc.chunk:`, reports `not_a_document_search`.
- **With `facts` and `notes` added:** an agent's default `Memory op=recall` is reranked too. A search that can return none of the listed kinds reports `source_not_enabled`.
- The trace reach-through and the run-start memory injection are never reranked.
- The rerank runs on the fused pool **before** the top-k cut. Its value is promoting a candidate from below `top_k`, so the pool always holds `candidates` rows whatever `top_k` is (at most 51).

**What the response says** (only for an agent that enabled it; every other response keeps its shape): `reranked: true`, or `reranked: false` with a `rerank_reason`. The reasons are:

| reason | meaning |
|---|---|
| `not_configured` | no `memory.reranker` |
| `not_a_document_search` | the search could not return chunk bodies (default `sources`) |
| `source_not_enabled` | the search could return none of the kinds in `memory.reranker.sources` |
| `too_few_candidates` | fewer than two candidates |
| `timeout` | no answer within `timeout_ms` |
| `call_failed` | a transport, provider or key failure |
| `unparseable` | listwise only: the reply held no usable ranking |
| `prompt_too_large` | decision only: the candidates did not fit the model's window even cut to a quarter |
| `not_supported_by_memory_backend` | the agent's memory backend does not rerank |

**It fails open.** Every fault returns the search's own order, never an error. A listwise reply is repaired, not trusted:
- unknown or repeated numbers are dropped;
- candidates the model left out keep their relative order after the ranked ones;
- of several bracketed arrays, the one naming the most candidates is the answer;
- an unfinished reply (cut off by the timeout, or unclosed reasoning) counts as no answer.

A decision answer needs no repair: candidates are ordered by probability, and ties keep the search's order.

**Cost and keys:**
- Each rerank is booked as a `token_usage` row on the **run that searched** and counts against its token budget.
  - Measured for listwise: about 250 prompt tokens for a handful of short sections, up to about 6,000 for 20 × 1,200 characters (about 12,000 at the default 40).
  - Measured for decision: about 2,650 input tokens and 1 output token for 20 sections.
- A rerank is counted against its provider like any other call: a listwise rerank is a chat call (`providers.<id>.max_concurrent` / `lanes.chat`), a decision rerank a decision call (`lanes.decision`). One that waits for a slot past `timeout_ms` keeps search's own order.
- `memory.reranker.max_concurrent` was removed (it defaulted to 4), and a config that still sets it fails to load, naming the lane key that replaces it. Its bound stays as a floor: while the reranker's provider has no lane for the call (chat for a listwise rerank, decision for a decision rerank), reranks are held to 4 in flight. A lane on that provider replaces the floor.
- A tenant's own provider key pays for its reranks when the reranker uses the provider's own endpoint.
- With `base_url` overridden and no `api_key_env`, only a credential named `LOOMCYCLE_RERANKER_API_KEY` can override, so a tenant's vendor key never travels to an operator endpoint.
- The operator-key restriction holds for both kinds: a restricted run with no key of its own gets `call_failed` and search's order, and no request leaves. A keyless local Ollama endpoint has no operator key to protect, so it is never restricted.

**Trust:** stored document text reaches the reranker. The worst a document author can do is reorder candidates the searcher could already see: a listwise reply is read only as in-range numbers, a decision answer only as a probability per known option, and neither reaches the model or the logs.

### Derived search units — memory.unit_generator + derive_units

**Status: optional, no measured benefit yet.**
- On PolicyQA (20 privacy policies, 2,643 questions written by legal experts), units did not beat the header alone on R@5: 0.6065 vs 0.6008, p = 0.39.
- With the rerank on, units did not beat the rerank alone: 0.7075 vs 0.6875, p = 0.29.
- The rerank is the lever that measured: it adds 9–11pp R@5.
- See the research doc `/documents/research/document-units-policyqa` and `bench/results/docs/2026-09-28-policyqa-units/`.
- Nothing is generated unless an operator configures a generator AND marks documents.

**What a unit is.** A short text a model writes about ONE chunk, which is searchable in its place. There are three kinds:
- `description`: one or two sentences on what the section states.
- `claim`: an atomic, self-contained fact from the section.
- `question`: a question the section answers, phrased the way a reader would ask it.

Each unit is stored as a memory row keyed `doc.unit:<chunk>:<kind>:<n>` and embedded under its chunk's index header. Units are not content. They are never returned on their own, and memory's own write ops refuse the `doc.unit:` prefix.

**How a search uses them.**
- Units compete in the same hybrid pool as chunks. After ranking, before dedup, rerank and trimming, a unit hit **resolves to its chunk**: one slot per chunk, carrying `matched_unit {kind, text}` so the caller can see why the chunk matched.
- A search aimed at a chunk prefix also runs a separate unit leg, fused by reciprocal rank.
- Searches over notes or facts never see units, and units do not count toward a scope's memory quota.
- `matched_unit` appears on the in-run search, `Document op=search`, and the operator `POST /v1/_memory/search`.

**Per-agent opt-out.** Set `memory_units: false` on an agent to search without units, even where units exist. This setting is content-identifying and cannot be overridden per run.

**Configuring generation — `memory.unit_generator`.** The block is shaped like `memory.embedder` and `memory.reranker`:
- `provider`/`model` (a `models:` alias works; a `model_pattern` alias does not), `base_url`, `api_key_env`.
- `timeout_ms` (default 120000), `effort`, `context_tokens` (default 16384), `max_output_tokens` (default 2000).
- There is no default model. If `base_url` is overridden without `api_key_env`, the generator uses only `LOOMCYCLE_UNIT_GENERATOR_API_KEY`, so a tenant's key never reaches an operator endpoint.
- `subtrees: [{path, kinds}]` lists the Path subtrees whose documents get units. The deepest covering subtree wins, and `kinds` defaults to all three. A subtree covering `/facts` or `/memory` fails config load.

**Which documents get units.**
- A document's own root-chunk field `index_units` wins: `true` means all kinds, `false` or `[]` means none, and a list means those kinds.
- Otherwise, the deepest marked subtree under ANY of the document's Path names applies.
- Otherwise, the document is never touched.
- Memory trees are always refused, whatever is set: a document named under `/facts` or `/memory`, or one whose chunks carry entity metadata. An opted-in document refused this way is reported in `skipped_by_rule`.

**Running generation — `POST /v1/_document/derive_units`** (operator admin).
- Nothing is generated on write. This is an explicit, bounded, resumable pass modelled on `describe_images`.
- `dry_run` defaults to **true**: it makes no model call, writes nothing, and reports what would happen.
- `limit` is model calls per request (default 25, max 500). `after` is a cursor (`next_cursor` in the report). `scope`/`scope_id`/`tenant` select the store.
- A real run needs the generator and an embedder, and returns a 503 naming whichever is missing. An operator-key-restricted principal gets 403.
- Staleness is judged by the **hash of the chunk body** the units were written from, so editing one body rewrites exactly that chunk's units, and a pass over an unchanged scope makes no model call.
- If a chunk's generation fails, it keeps its old units and is named in the report.
- The report fields are: `documents_examined`, `documents_opted_in`, `skipped_by_rule`, `chunks_examined`, `up_to_date`, `generated`, `rewritten`, `units_written`, `failed`, `failed_chunks`, `first_failure`, `samples`, `next_cursor`, `more`.

**Cost.** Two model calls per chunk: one for the description, and one JSON call for claims and questions. On a local qwen3.6 (`effort: low`) that measured 12.3 s per chunk and 8.6 units per chunk.

## Relations as statements

A relation between two chunks (`link_chunks`, a `[[name]]` link, an import's edges) is a **statement**: a `chunk_edges` row that says not only *that* chunk A relates to chunk B by a kind, but who or what made the claim, from which text, since when, and whether anyone has checked it.

**Why statements, not bare edges.** An edge used to be `(from_id, to_id, kind)` and nothing else. It could not say why it existed, so every consumer that needed an answer (a reviewer, a links pass, a judge) kept its own ledger beside the store and rebuilt edges from it: one fact in two places, with nothing keeping them in step. A statement carries those answers itself, and every reader the runtime owns (`get_edges`, `backlinks`, `graph_recall`, `export_md`, `judge_fact`, `sync`) sees them without a second table. An existing scope is rebuilt into the statement shape on first use: every old edge keeps its endpoints, kind and age, and reads back as an asserted statement with no evidence (`wikilink` for an inline `[[name]]` edge, `manual` otherwise).

The per-op reference is in the tool's own help: `Context op=help topic=Document/<op>` (for example `topic=Document/propose_statement`).

### What a statement is

| field | meaning |
|---|---|
| `id` | the statement's own id, which every review and maintenance op takes |
| `from_id` / `to_id` / `kind` | the relation; direction matters (`backlinks` lists it at `to_id`) |
| `status` | `asserted`, `proposed` or `rejected` (below) |
| `method` | how it was made, stamped by the server (below) |
| `confidence` | the writer's own 0..1. It is recorded and never hides the statement |
| `valid_at` / `invalid_at` | world time: when the relation began and stopped holding (unix ns). Unset `invalid_at` = still holds |
| `attributes` | the relation's qualifiers, a small JSON object (at most 4 KiB) |
| evidence | verbatim quotes that support it (below) |
| verdict | `verdict_confidence`, `judged_at`, `judge_reason`, `judged_by`: what a judge found. Only a verdict withholds |
| `operator_ruled_at` | set when an operator accepted or rejected it |
| `actor`, `run_id`, `created_at`, `verified_at`, `expired_at` | who wrote it, when it was last re-checked, when it was retired |

**One statement per relation.** A statement is identified by `from_id`, `to_id`, `kind`, `valid_at` and, where the tenant's vocabulary declares one for the kind, a discriminating qualifier. Linking the same relation again does not make a second row; it adds any new evidence to the existing one. A statement that differs in `valid_at` (a dated amendment) or in its discriminator coexists with the first.

**Status lifecycle.**

```
propose_statement ──▶ proposed ──accept_statement──▶ asserted ◀── link_chunks, imports, sync
                         │  ▲                           │
         reject_statement│  └──maintain_statement demote┘
                         ▼
                      rejected ──accept_statement (rejected in error)──▶ asserted
```

- **asserted** is live: every reader shows and follows it.
- **proposed** is filed for review. It shows in `get_edges` and the review queue, but `backlinks` and `graph_recall` leave it out unless asked (`include_proposed`).
- **rejected** is kept, never deleted, as the record that the relation was considered and refused. It is withheld from every reader. A person's rejection (`reject_statement`, a bulk ruling) is a tombstone: a proposal of the same relation is refused (`statement_rejected`) at any `valid_at`, and `link_chunks` of it is refused at the same `valid_at` (and discriminator), where only an operator's own `link_chunks` can re-assert it. A `link_chunks` at another `valid_at` writes a separate statement. A review policy's rejection is not: see [review policies](#review-policies).

An asserted statement is never *rejected*. It leaves the live set in one of three ways: `unlink_chunks` deletes it with its evidence; `judge_fact` with the statement's id and `verdict: unsupported` keeps it but withholds it; `maintain_statement action: expire` retires it (readable with `include_retired`). A `[[name]]` relation is removed by editing the link out of the body, because the body re-creates it on every write.

**Methods.** The server stamps every statement's method. None of the fixed ones is accepted from the wire:

| method | written by |
|---|---|
| `manual` | `link_chunks` and `propose_statement` without a method, by a person outside a run. A `manual` row that carries a run id (written by a run before runs were named) is not a person's |
| `agent` | `link_chunks`, and `propose_statement` without a method, from inside a run: a model's (or code's) own link, with the run's agent as `actor`. In the tenant scope it is filed as a proposal unless the agent holds `statement_methods: [link]`, as are the other relations a run chooses there (a fact's `relation`, `import_md` and `import_canvas` edges, statements `copy_documents` / `move_documents` carry in) |
| `wikilink` | a `[[name]]` link in a chunk body |
| `import` | `import_md` (its `<!-- loom-edges -->` block, and the `amends` statements of an edition) |
| `sync` | a link pulled from a peer by `sync` (`attributes.origin_method` `peer:<source>`) |
| `canvas` | `import_canvas` |
| `runtime` | the runtime's own links: `about`, `derived_from` and the like from `upsert_chunk` |
| `consolidator` | the relation a fact states (`upsert_chunk` `relation`), when no method is named |
| `ontology` | a relation declared in the tenant ontology's Instances section |
| `rule:<name>` / `extractor:<name>` | a code agent granted `statement_methods` (see below): code found it, or a model the code drives found it. `<name>` is 1–64 of `a-z 0-9 _ . / -` |

A run never asserts a statement that waits for review by linking it again: only a caller who may rule on it does, and that link is `accept_statement`'s ruling. The guarantee is per statement — the exact `from_id`, `to_id`, `kind`, `valid_at` and discriminator. A run holding `link` that links the same triple under a different `valid_at` writes a second statement, which it may assert.

A later pass treats a `manual` statement as a person's and never undoes it (see `maintain_statement`).

**Reserved kinds.** `about`, `supersedes`, `references`, `mentions`, `derived_from` and `supported_by` are written only by the runtime, because a caller-made one would be read as the runtime's: a manual `supersedes` would block a real correction, a manual `references` would be mistaken for an inline link. `link_chunks`, `propose_statement` and the import, canvas and sync paths refuse them with `kind_reserved`. The one exception: `link_chunks` still accepts `about` when `from_id` is a fact.

**Vocabulary.** Where the tenant ontology declares relation kinds, each write is checked against them. A person's own `link_chunks` that does not fit is refused. Every other writer is annotated instead: the statement is filed with `ontology_valid: false` and `warnings`, for the reviewer to see. The kinds themselves (inverse names, qualifiers, discriminators, which kinds a walk follows, which a rule may auto-assert) come from the ontology's Relations section; `Document op=describe_ontology` returns them as data, and the ontology has its own documentation.

**Evidence.** Each evidence row has exactly one source:

- `{chunk_id, quote}`: a chunk of this scope;
- `{session_id, event_seq, quote}`: a turn of a chat the caller can read;
- `{scope, natural_key, quote}`: a fact in another scope.

The quote must be verbatim. For a chunk or a chat turn the server finds it in the source at write time, records `char_start` / `char_end`, and refuses a quote that does not occur there (`evidence_quote_not_found`). A reference into another scope is kept as written: this scope cannot read that one to check it, so such a row is not ground for a verdict either.

- **A title.** A `{chunk_id, quote}` row may take `part: "title"` to quote the chunk's title rather than its body (`"body"`, the default); the span is then counted in characters of the title. `part` is refused on a chat-turn or cross-scope row. A body quote that is really the title is refused with a hint to pass `part: "title"`. `get_edge`, `get_edges` and `list_statements` return `"part": "title"` on title rows and omit it on body rows. `find_duplicates` quotes both documents' root titles this way, so each `duplicate_of` pair it proposes carries evidence.
- **Bounds.** A quote is at most 4,000 characters. A statement keeps at most 32 rows; past that, a write reports `evidence_capped: true` and adds no more.
- **Readers.** `get_edges`, `backlinks` and `list_statements` carry the first three rows and `evidence_count`; `get_edge` carries every row.
- **Withheld when unreadable.** A row whose source is a document the caller may not read is left out of every answer, and `evidence_count` counts only what is shown. At write time, citing a chunk the caller may not read answers exactly as a chunk that does not exist, so a quote check cannot reveal text in a document the caller cannot open.
- **Stale.** `stale: true` marks a quote that no longer occurs in its source. A maintainer can mark a row stale or re-point it (`maintain_statement`); re-pointing keeps a row's `part`.

### Writing and reviewing

**`link_chunks`** asserts a relation: method `manual`, optionally with evidence, validity, confidence and attributes. It is a person's act, so it refuses a `method`. Linking a relation that is awaiting review asserts it.

**`propose_statement`** files a relation as `proposed`. Use it when a relation was found in text and should be checked rather than asserted. It cannot change or remove anything that exists:

- proposing a relation that is already proposed adds the new evidence to it;
- a relation that already holds is refused (`statement_asserted`); pass its `id` to propose a correction instead, filed beside it with `attributes.revision_of` naming the original, which stays as it is while the correction waits. Accepting the correction retires the original (it expires, readable with `include_retired`) in the same write, so the relation is never live twice;
- a `rule:` statement of a kind the vocabulary marks auto-asserting, with every quote in a chunk, is asserted directly. A correction proposed with `id` always stays proposed. With a Review section in the ontology, its policy decides instead (see [review policies](#review-policies)).
- `attributes` may not name `judge`, `review_route` or `classified_by` (`attribute_reserved`): those are the runtime's own record of a judge's verdict, the policy's routing and how classify found a statement. `link_chunks` refuses them too, and `import_md` drops them from what it copies.

```json
{"op": "propose_statement", "scope": "tenant",
 "from_id": "e1f3a5b7c9d14e2f8a4b6c8d0e2f4a6b", "to_id": "5f1c9e2a7b3d4e6f8a9b0c1d2e3f4a5b", "kind": "implements",
 "evidence": [{"chunk_id": "e1f3a5b7c9d14e2f8a4b6c8d0e2f4a6b", "quote": "This order implements Directive 2019/1937"}],
 "confidence": 0.8}
```

```json
{"id": "7c2e9a1b3d4f4e6a8b0c2d4e6f8a1b3c", "status": "proposed", "created": true, "evidence_written": 1, "ontology_valid": true}
```

**`accept_statement` / `reject_statement`** are the operator's ruling on a proposal. They are refused inside an agent run, so a model can never accept its own proposals. `reject_statement` needs a `reason`, which is shown to whoever proposes the relation again. `accept_statement` also reverses a rejection made in error, and overrules a judge who found the relation unsupported (recording the operator as the judge). Of two operators ruling at once, the second gets `statement_changed`. A ruling also needs the `link` permission on the documents at both ends.

An acceptance makes the statement live, so it answers to the tenant's [relation characteristics](#writing-the-tenant-ontology) exactly as `link_chunks` does: accepting a second target of a `@functional` kind, or the reverse of a live `@asymmetric` statement, is refused with `characteristic_violation` and the statement stays proposed. Retire the existing statement first, or correct it with a revision. Accepting a correction (a proposal filed with `id`, carrying `attributes.revision_of`) expires the statement it revises in the same transaction; an original already retired or removed is left as it is, and one changed while the ruling is made refuses it with `statement_changed`. A reimport's or subject merge's copy also names its source in `revision_of`, but accepting a copy retires nothing.

**Two permissions, `propose` and `link`.** The access-control model has a `propose` action on documents, narrower than `link`, so a principal can be allowed to suggest relations without being allowed to make them live:

| action | ops |
|---|---|
| `link` | `link_chunks`, `unlink_chunks`, `accept_statement`, `reject_statement`; also `maintain_statement` `expire` / `demote` / `merge` (on both ends) |
| `propose` | `propose_statement`, every `maintain_statement` action, `lease`, `release` |
| `read` | `get_edges`, `get_edge`, `list_statements`, `backlinks` |
| `review` | a member's ruling on a tenant statement, single (`accept_statement` / `reject_statement`) or bulk, and a bulk ruling's revert ([below](#reviewing-proposals-in-bulk)), on the statement's from-document. Held only by a rule that names it: no member baseline grants it, and it implies nothing else |

A principal holding only `read` and `propose` can file proposals but cannot add evidence to a relation that already holds: evidence on an asserted statement is live data.

**Reading.**

- `get_edges` takes a `document_id` and lists every statement in or out of the document's chunks, with both endpoints' titles, types and documents.
- `backlinks` takes a chunk `id` and lists what points at it, with `inverse_kind` when the vocabulary names the relation from this end.
- `get_edge` reads one statement with all its evidence.

They differ in what they show by default:

| | proposed | rejected or judged unsupported | retired |
|---|---|---|---|
| `get_edges` | shown (`include_proposed: false` hides) | `include_refuted` | `include_retired` |
| `backlinks` | `include_proposed` | `include_refuted` | `include_retired` |
| `graph_recall` | `include_proposed` | `include_refuted` follows a judged-unsupported relation; an operator-rejected one is never followed | — |

**The review queue: `list_statements`.** It lists statements of one `status` (default `proposed`) across every document of the scope, each with its endpoints' titles and documents, `auto` (made by a `[[name]]` link) and up to three evidence rows, so a reviewer can decide without opening each one. The same filters let a maintainer pick what to re-check:

- `kind` / `kinds`; `document_id` (either end in the document); `evidence_document_id` (an evidence row quotes the document); `method_prefix` (exact, case-sensitive, e.g. `rule:` or `extractor:cite`); `under_path` (either end named under a Path);
- per end: `from_document_id` / `to_document_id`, `from_under_path` / `to_under_path`;
- `actor` (the writer recorded on the statement: the agent for a run's write, else the user); `min_confidence` (the writer's own confidence, at least this; a statement with none is left out); `created_before` / `created_after` (unix nanoseconds, as `created_at` reads);
- `has_judge_verdict` / `judge_verdict`: a judge's verdict recorded on the statement as `attributes.judge.verdict` (`accept`, `reject`, `unsure`; a verdict recorded as `""` counts as none);
- the exact selectors a summary group is selected by: `method_exact` and `kind_exact` (the method and the kind as stored — `method` is a prefix, so `rule:citation` also takes `rule:citation_title`, and `kind` takes the kind's declared sub-kinds), `from_path_prefix` (the from-document's path prefix exactly as the summary computes it: a document filed under two names belongs only to the prefix of its first name in sort order, where `from_under_path` takes it under either) and `from_unfiled: true` (a from-document filed under no name, or gone: the summary's `""` prefix);
- `summarize: true` returns, instead of the rows, `summary` (counts grouped by kind, method, the from-document's path prefix — the first two segments of its Path name, `""` when filed nowhere — and judge verdict, largest first) and `total`; the filters apply, paging does not;
- `include_retired` adds expired relations and ones whose `invalid_at` has passed;
- `order: created` (default) is newest first; `order: verified` is least recently verified first, never-verified ones before any. A cursor from one order is refused under the other.

Filters combine with AND, and never show more than the plain listing would: naming a document the caller may not read selects nothing.

**The review route.** Rulings are made from the off-run operator plane: `POST /v1/_document` with the op in the body (and its twins, the gRPC `Document` RPC, the MCP `document` meta-tool and the adapters' `document()`). The route is tenant-confined: a `substrate:tenant` operator reviews its own tenant's statements.

```bash
# the tenant's proposals awaiting review
curl -sS -X POST localhost:8080/v1/_document -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op":"list_statements","scope":"tenant","status":"proposed","limit":50}'
# rule on one
curl -sS -X POST localhost:8080/v1/_document -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op":"reject_statement","scope":"tenant","id":"7c2e9a1b3d4f4e6a8b0c2d4e6f8a1b3c","reason":"The quote cites the 2015 act, not this one."}'
```

**The Web UI.** The document viewer's cross-references panel (the `@loomcycle/explorer` package) shows each statement's status, an unusual method, whether it was judged (the reason as a tooltip), its validity and its first evidence quotes, with a quote whose source changed marked as such. The relationship graph draws a proposed statement dotted. A proposed statement gets **Accept** / **Reject** buttons; Reject opens a reason field, and a refusal from the runtime is shown inline. There is no separate review-queue page yet: the queue is `list_statements` and `GET /v1/_statements/review` (below).

### Reviewing proposals in bulk

One pass over a corpus can propose a thousand relations, and ruling on them one `accept_statement` at a time does not scale. The review queue has its own routes for ruling on a set at once, dry run first, as one recorded and undoable unit.

**The queue.** `GET /v1/_statements/review` is `list_statements` over the tenant scope (`scope=user` for your own), with every filter above as a query parameter (`method` is the method prefix; `kinds` may repeat or be comma-separated; `created_before` / `created_after` take unix nanoseconds or an RFC 3339 timestamp) plus `summarize`, `limit`, `after` and `order`. Start with the summary to see what is there:

```bash
curl -sS "localhost:8080/v1/_statements/review?summarize=true" -H "Authorization: Bearer $TOKEN"
```

```json
{"tenant": "acme", "scope": "tenant", "statements": [], "total": 1393,
 "summary": [{"kind": "cites", "method": "rule:citation", "from_path_prefix": "/board/regulatory-external", "judge_verdict": "", "count": 1118}, …]}
```

**A bulk ruling.** `POST /v1/_statements/rule` takes `{action: accept | reject | demote, ids: [...] | filter: {...the queue's filters...}, reason, dry_run, expect_count, max}`. Name the statements by `ids` or by `filter`, not both; an empty filter is the whole queue (proposals, unless `filter.status` names another status).

- **Dry run by default.** It returns `matched` (what the selection matches that you may read), `selected` (the part this call considers: at most `max`, default and ceiling 1000, the first in the queue's order, newest first), `skipped` (of those, the ones you may not rule on: counted, never named), `to_rule`, a `sample` of 20 as the queue renders them, and the `breakdown` by kind and method. A statement the real call will refuse — a rejected one named in a bulk accept by `ids` — is left out of `to_rule`, the sample and the breakdown and reported as the real call reports it, in `items` (`not_a_proposal`) and `failed`; `matched` still counts it. Nothing changes.
- **The real call** is `dry_run: false` with `expect_count` equal to the dry run's `matched`. If the queue changed in between it is refused with `queue_changed` (409) and nothing is ruled: run the dry run again. Over 1000 matches, each call rules the next 1000.
- **Each statement is ruled exactly as `accept_statement` / `reject_statement` rules it**, with the same checks, and with a result per statement in `items` (`status`, or `error`: `not_a_proposal`, `statement_changed`, `characteristic_violation`, `not_found`, `failed`). One failure does not stop the rest. Each is ruled from the status the selection read it in: one ruled on since — another operator rejected the proposal a bulk accept selected — is left as it is and reported `statement_changed`. A bulk accept by `ids` never reverses a rejection: a named statement that is rejected (the real call selects again, so a rejection made after the dry run counts) is left rejected and reported `not_a_proposal`; to reverse rejections in bulk, select them with `filter.status: rejected`. A bulk reject by `ids` is unchanged. `reason` is required to reject, and is recorded on each statement as its `judge_reason`.
- **Provenance.** Each statement a bulk ruling rules records `ruled_by: bulk:<ruling_id>`; a single `accept_statement` / `reject_statement` records `ruled_by: operator:<subject>` (the bare `operator` with no principal). `judged_by` still reads `operator`. The result carries `ruling_id`.
- **Audit.** Each real ruling writes one record to the audit log (`LOOMCYCLE_AUDIT_LOG_PATH`): action `statement_ruling`, who (from the token), the tenant, the ruling id, accept or reject, the filter or the ids, the reason and the counts. The scope also keeps the ruling itself (`statement_rulings`), which is what an undo reads. A dry run is not audited.

```bash
curl -sS -X POST localhost:8080/v1/_statements/rule -H "Authorization: Bearer $TOKEN" \
  -d '{"action":"accept","filter":{"method":"rule:citation","kind":"cites"}}'
# {"matched": 1118, "selected": 1000, "skipped": 0, "to_rule": 1000, "sample": [...], "breakdown": [...], "dry_run": true, ...}
curl -sS -X POST localhost:8080/v1/_statements/rule -H "Authorization: Bearer $TOKEN" \
  -d '{"action":"accept","filter":{"method":"rule:citation","kind":"cites"},"dry_run":false,"expect_count":1118}'
# {"ruling_id": "6f2c…", "ruled": 1000, "failed": 0, "items": [...], ...}
```

**A bulk demote.** `action: demote` takes live asserted statements back to `proposed`, so a whole set a rule or a policy put in force — every placement of one method under one path, say — goes back to review together. It takes the same `ids` or `filter` (whose `status` is `asserted`, and may be nothing else; an empty `status` reads as `asserted`), the same dry run, `expect_count` and `max` (1000), and needs `reason`, which is recorded on each statement as `maintain_statement` `demote` records it (`judge_reason`, `judged_at`, `judged_by: operator`). A statement a person wrote is left and reported `statement_manual`, one an operator ruled on `statement_operator_ruled`, and one that is not live and asserted `not_asserted`. It is an admin's or a tenant operator's alone (`forbidden` for a member, even holding `review`) and is audited like any ruling (`statement_ruling`, action `demote`). A demote is not reverted: to undo it, accept its statements again.

**Undo.** `POST /v1/_statements/revert {ruling_id}` (a bulk ruling's, or a [review policy's](#review-policies)) returns each statement that ruling ruled to the status it had before (a proposal goes back to `proposed`, with its earlier ruling fields), but only while nothing has changed it since: no new or moved evidence, no maintenance (`maintain_statement`), no judge, no later ruling. A rejected statement's tombstone goes with it, so the relation can be proposed again. An accepted correction that retired its original brings the original back with it, in one write, only while the original is still exactly as the acceptance left it; otherwise neither changes and the correction is reported `changed`. Statements that changed are listed with `error: changed` and left as they are. Each revert writes a `statement_ruling_revert` audit record. An unknown ruling is `ruling_not_found` (404).

**Finding a ruling again.** `GET /v1/_statements/rulings` lists the scope's bulk rulings and their reverts, newest first (`limit`, default 20, at most 100; `after` is the previous page's `next_cursor`), so an undo does not depend on keeping the ruling's answer. Each entry: `id`, `action` (`accept`, `reject`, `policy` for a review policy's application, `judge` for a judge run's rulings — `selector.judge` `{run_id, agent}` — or `revert` for a revert), `ruled_by`, `actor` (the subject that made the call), `reason`, `selector` (the `filter`, or `ids_count` — never the ids, so no statement is named; `reverts` on a revert), `matched` / `ruled` / `failed` / `skipped` (on a revert, `ruled` is what it reverted and `failed` what had changed), `created_at`, and `reverted` with `reverted_at` and `reverted_by` (the latest revert's id, itself an entry). An operator sees every ruling of the scope; a member only the ones it made. A revert answers its own `revert_id`, and is not itself undone.

Each summary group carries `filter`: the summary's own filter narrowed by the group's `kind_exact`, `method_exact`, `from_path_prefix` (or `from_unfiled`) and judge verdict (or `has_judge_verdict: false`). It selects exactly the group's `count`; pass it to a ruling as it is, or back to the queue as query parameters.

**Who may rule.**
- An admin (any tenant, with `?tenant=` or the body's `tenant`) or a tenant operator in its own tenant. Each statement also needs `write` on its from-document and `link` on both ends (the single ruling's question).
- A member holding the access-control action `review` on the from-document's path, e.g. `{"effect":"allow","actions":["review"],"resources":["document:tenant:/board/**"]}`. `review` is in no member baseline and implies nothing else: the member also needs `read` to see the queue rows. A member with no `review` grant anywhere is refused (`forbidden`, 403); one ruling across paths rules where it holds `review` and only counts the rest. A member's single `accept_statement` / `reject_statement` on a tenant statement asks the same grant. The console's Review page is shown only to an operator or a member holding `review` somewhere.
- An isolated user and a token limited to certain agents are refused, and no ruling is reachable from inside a run.
- A member's single `accept_statement` / `reject_statement`, `accept_classification`, `maintain_statement` and `lease` work in its own user scope; another subject's, the `agent` scope and (without a `review` grant for the two rulings) the tenant scope are an operator's, as is a tenant-scope `define_type`. Confirming the ontology, adopting a standard type into it and accepting or rejecting a proposal (`POST /v1/_ontology`, `/adopt`, `/proposals`) are refused a member (`403`); it reads the ontology and proposes with `propose_entity` / `propose_subject`.

**Another subject's user documents.** With `scope=user`, every review route (queue, rule, revert, rulings) takes `scope_id`, the subject whose user documents to act on — the subject picker's choice. Only an admin, or a tenant operator within its own tenant, may name another subject; a member naming anyone but itself is refused `forbidden`, and so is a tenant operator that also names another `tenant`. The ruling is recorded as the caller's own (`actor`, `ruled_by`), and its audit record names the scope's subject (`ruling_scope_id`). `scope_id` with the tenant scope is `invalid_request`.

The same operations, over the same rules: the gRPC `ListReviewQueue`, `RuleStatements`, `RevertRuling` and `ListRulings` RPCs (a statement travels as its JSON; see [GRPC.md](GRPC.md)), the MCP `review` tool (ops `queue`, `rule`, `revert`, `rulings`; see [MCP_SERVER.md](MCP_SERVER.md)), and the clients' `listReviewQueue()` / `ruleStatements()` / `revertRuling()` / `listRulings()` (TypeScript) and `list_review_queue()` / `rule_statements()` / `revert_ruling()` / `list_rulings()` (Python). Refusals carry the same code everywhere: `invalid_request`, `forbidden`, `queue_changed`, `ruling_not_found`, `unavailable`.

### Review policies

Most proposals follow rules an operator would apply by hand: a citation a rule matched, with its quote found in the text, is right. A review policy writes those rules down, in the tenant ontology, so they version and confirm with the vocabulary they rule on. It is a root chunk of the ontology document whose first line is `@section review` (conventionally titled Review); each list item in its body is one rule. Only an operator (an admin, or a tenant operator in its own tenant, outside a run) writes it: a member, like an agent, may only add a proposed chunk to the ontology document, and a proposed or rejected chunk is never read as a section, whatever its first line says.

```markdown
## Review
@section review
judge_floor: 0.85

- accept kind:cites,repeals method:rule:citation when quotes:resolved self:false target:held|placeholder
- accept kind:subject method:classify when rule:matched
- reject kind:elaborates method:extractor:relate when confidence<0.6
- judge  kind:elaborates,uses_term floor:0.9 mode:recommend
- human  *
```

This is a first policy as one production tenant wrote it, plus two illustrative rules: the rule-made citations and repeals between two documents, with their quotes found, need no person; classify's rule-matched subject tags neither; everything else waits for a person.

**Grammar.** `<action> <selectors> [when <conditions>] [options]`.
- **Actions:** `accept`, `reject`, `judge` (leave it for the judge agent, marking it `attributes.review_route: judge`), `human` (leave it for a person).
- **Selectors:** `kind:a,b` (the kinds, exactly: a sub-kind is not included, so name it), `method:<m>` (exact, or a prefix ending in `*`, as `rule:*`), or `*` (every proposal). A rule names at least one.
- **Conditions**, all of which must hold: `quotes:resolved` (it has evidence, and every quote is in a chunk and not stale); `self:true|false` (both ends in one document, or not); `target:held|placeholder|subject|concept` (the to-end is a document the scope holds, a placeholder filed for a cited work not yet held, a subject node, or a concept of the ontology's schemes); `rule:matched` (a rule made it, not a model: a `rule:` method, or classify's class rules or instance patterns, recorded as `attributes.classified_by: rules`; a tag the neighbours' vote decided is not rule-matched); `confidence<x`, `<=x`, `>x`, `>=x` (the writer's own confidence). A fact that cannot be known (an end whose chunk is gone, no confidence) meets no condition that asks it.
- **Options** of `judge`: `floor:<0..1>` (the verdict confidence the judge needs to rule; the section's `judge_floor`, default 0.85, otherwise) and `mode:rule|recommend`.
- `judge_audit: <x>` (0 < x <= 1, default 0.1) is the share of each judge run's acceptances marked for a person's audit; at least one per run is marked. `0` is an issue of the section: the audit cannot be turned off while the judge rules (write `mode:recommend` instead).
- `# comment` ends a line; prose, the `@section` line and examples in a code block are not read.

**Order and failure.** The first rule that matches decides; a proposal no rule matches waits for a person. A rule the runtime cannot read, an empty section, a bad `judge_floor` or `judge_audit`, or a chunk under the section leaves the **whole** policy unapplied — every proposal waits for a person — and is reported by `describe_ontology` in `issues`, beside the parsed policy (`review`). A draft ontology governs nothing.

**`@auto_assert`.** Without a Review section a kind's `@auto_assert` works as it always has, and is shorthand for `accept kind:<kind> method:rule:* when quotes:resolved`; `describe_ontology` shows that implied policy. With a Review section, the section is the whole policy and `@auto_assert` does not apply (reported as an issue): write the rule there.

**When it runs.**
- **As a proposal is filed** (`propose_statement`, `classify`): `accept` and `reject` rule it as an operator's accept or reject would, with the rule as the reason, and the statement records `ruled_by: policy:<rule>@<ontology version>` (`judged_by: policy`); `judge` and `human` leave it proposed. The answer carries `ruled_by`, `ruling_id` or `review_route`. A correction (`id`) is never ruled by the policy.
- **On demand over the queue**: `POST /v1/_statements/apply_policy`, below.

**A policy's ruling is not a person's.** It sets no `operator_ruled_at`, so a statement the policy accepted stays a code agent's to maintain, as an auto-asserted one is. **A policy rejection is a verdict on that proposal, not a tombstone on the relation:** a later proposal or link of the same relation reopens it as a proposal, and the policy evaluates it again — rejected again if it still matches, decided anew if its facts changed. Only a person's rejection refuses the relation.

**Undo.** The policy's rulings at filing are recorded as one ruling per run (and per ontology version and action), so `revert_ruling` with that ruling id undoes what the policy ruled on a run's proposals together; `get_edge` names the ruling (`ruling_id`) of a policy-ruled statement, and the rulings listing (`GET /v1/_statements/rulings`) shows it with `selector.policy` `{version, run_id}`. As for a bulk ruling, only statements nothing changed since are restored. Revert after changing the policy: a proposal filed again is ruled again.

**Applying it to the queue.** `POST /v1/_statements/apply_policy` takes `{filter?, dry_run?, expect_count?, max?, scope?, scope_id?}` (the queue's filters, exact selectors included; `filter.status`, if set, must be `proposed`; `scope_id` with `scope: "user"` names another subject's user scope, as for the other review requests). An application lists among the rulings as action `policy`, with `selector.policy` `{version, source}`.
- **Dry run by default:** `matched` (the proposals the filter selects that you may read), `skipped`, what the policy would do (`accept`, `reject`, `judge`, `human`), the count per rule in `rules` (rule `0` is no rule matched), `to_rule`, `deferred` and a `sample` of 20 with each one's `review_rule` and `review_action`. Nothing changes.
- **The real call** is `dry_run: false` with `expect_count` equal to the dry run's `matched` (`queue_changed` otherwise). It rules at most `max` (default and ceiling 1000) accepts and rejects in the queue's order, newest first, as ONE ruling (`ruling_id`, undone by `POST /v1/_statements/revert`), and sets or clears the judge routing of the rest (`marked`). One call evaluates at most 10,000 proposals; narrow a larger selection with the filter.
- **Who:** an admin or a tenant operator, holding `write` on each statement's from-document and `link` on both ends. A member is refused (`forbidden`) even holding `review`: the policy is the operator's decision. Each real call writes one `statement_policy_ruling` audit record.
- `invalid_request` when no policy is in force (no confirmed ontology) or the Review section has issues.

```bash
curl -sS -X POST localhost:8080/v1/_statements/apply_policy -H "Authorization: Bearer $TOKEN" -d '{"filter":{"from_under_path":"/board"}}'
# {"source": "review", "version": 14, "matched": 1393, "accept": 1393, "to_rule": 1000, "deferred": 393, "rules": [...], "dry_run": true, ...}
curl -sS -X POST localhost:8080/v1/_statements/apply_policy -H "Authorization: Bearer $TOKEN" \
  -d '{"filter":{"from_under_path":"/board"},"dry_run":false,"expect_count":1393}'
# {"ruling_id": "9d1e…", "ruled": 1000, "deferred": 393, ...}
```

The same operation: the gRPC `ApplyReviewPolicy` RPC, the MCP `review` tool's `op: apply_policy`, `applyReviewPolicy()` (TypeScript) and `apply_review_policy()` (Python).

### The judge agent

A `judge` rule hands a proposal to a judge instead of a person. The judge is `kb/judge` in the [knowledge-base bundle](../bundles/knowledge-base/README.md): a code agent that reads what a reviewer would see — both ends' documents and passages with their titles and types, the evidence quotes **read back from the chunks they cite** (never the proposal's own copy), and the kind's meaning, domain and range — asks a model (`kb/judge-verdict`, tier `middle`) for `accept`, `reject` or `unsure` with a confidence and one sentence of rationale, and hands the verdicts to the Document op `judge_statements`. The op, not the agent, decides what a verdict may do. A `subject` proposal with no quotes (a classifier model's, from `classify`), or whose only quote is the document's title (`node_stats` assign and misfits, methods `rule:assign` and `rule:centroid`), is judged on the document's opening instead: its root and first sections, about 2,000 characters, beside what the topic means. Any other proposal without evidence is skipped (`no_evidence`).

**Who may record verdicts.** Only a run whose agent definition lists `judge` in `statement_methods` (code-js only, so no model calls the op itself). `judge` stamps no method: it does not make the agent a statement maintainer (`maintain_statement`, the document lease). An operator rules from the review queue, never through this op.

**What a verdict does.** Every verdict is recorded on its statement as `attributes.judge` — `{verdict, confidence, rationale, outcome, run_id, judged_at, floor?, agent?, model?, verdict_run_id?}` (`model` and `verdict_run_id` only when the verdict came from a run the judge run spawned). Then:
- **It rules** when the policy routes the proposal to the judge now (it carries `review_route: judge` AND a `judge` rule decides it), in `rule` mode, at or above that rule's floor (`floor:`, else `judge_floor`, default 0.85), and where the run may rule as an operator would (`write` on the from-document, `link` on both ends). `accept` asserts it and `reject` rejects it, as `ruled_by: judge:<run id>`, `judged_by: judge`, with **no operator mark**: like a policy's, a judge's rejection is a verdict on that proposal, not a tombstone, and its acceptance stays a code agent's to maintain. A floor in the call does not exist: the policy's is the only one.
- **It is only recorded** — the proposal waits for a person, its verdict shown — when the confidence is under the floor (`below_floor`), the verdict is `unsure`, the run may not rule there (`not_permitted`), the call or the rule says recommend (`recommend`, from `write: recommend` or `mode:recommend`), or the policy does not route it to the judge (`not_routed`: an on-demand pass over another filter only ever recommends; an operator turns recommendations into rulings with a bulk ruling filtered by `judge_verdict`).
- **It is refused**, with nothing recorded: a statement an operator ruled (`operator_ruled`), one that is not a proposal, one that already carries a verdict (`already_judged`: a statement is judged once, so a run cannot ask again until a verdict clears the floor, and a reverted ruling is not ruled again), and one that does not exist or that the run may not read (`not_found`).

**One ruling per run.** Every ruling of one judge run, over all its calls, is one ruling (action `judge`), listed by `GET /v1/_statements/rulings` with `selector.judge` `{run_id, agent}` and undone together by `revert_ruling`. The verdicts stay on the statements after a revert. A later proposal of a judge-rejected relation reopens it with its verdict cleared, to be judged afresh.

**The audit sample.** Because the judge rules by default, each run marks a random share of its acceptances (`judge_audit`, default 0.1, at least one) with `attributes.judge.audited: pending`. List them with `status: asserted` and `judge_audit: pending` (the queue's filters, on every transport). A person settles each with the ordinary rulings: `accept_statement` (or a bulk accept) **confirms** it — it stays asserted and becomes a person's ruling — and `reject_statement` (or a bulk reject, with a reason) **overturns** it — a person's rejection, a tombstone. Either records `audited: confirmed | overturned` with `audited_by` and `audited_at` on the verdict, so the agreement between judge and person can be counted. Any judge acceptance, sampled or not, can be confirmed or overturned this way; no other asserted statement can, and no machine ruling settles one. Reverting a bulk confirmation restores the pending sample.

**The agreement report.** `GET /v1/_statements/agreement` (`?scope`, `?scope_id`, `?tenant`, as the queue) counts, per kind and in `total`: `accepted` (every judge acceptance, still the judge's or settled by a person), `sampled` (of them, marked for audit), `pending`, `confirmed`, `overturned`, and `agreement` = confirmed ÷ (confirmed + overturned), absent until one is settled. **Only the sample counts toward the rate:** an acceptance a person settled unprompted was picked because someone doubted it, so it is counted as accepted and nothing more. Settling a sampled acceptance records `sampled: true` on the verdict, so it stays counted after the ruling re-attributes the statement. The report is an operator's (a member is refused, `forbidden`): its counts span documents a member may not read. The console's Review page shows it under "Judge agreement", offers a link to the pending sample, and gives each sampled acceptance **Confirm** and **Overturn** buttons; its "judge audit" filter selects the sample by state.

**The queue's judge filters.** `review_route: judge` selects the proposals routed to the judge; `judge_audit: pending | confirmed | overturned` a judge's acceptances by their audit state (pair it with `status`). Both are list_statements filters and review-queue filters on HTTP (query parameters), gRPC (`ReviewQueueFilter.review_route` / `judge_audit`), the MCP `review` tool and the clients.

**Prompt injection.** Quotes are document text, so the judge's prompt carries them as data blocks whose delimiters are broken inside the text, and the model's reply is only read as `{verdict, confidence, rationale}`. The judge can only accept or reject proposals that already exist, never create, edit or re-point one; a hostile document can at worst get a proposal accepted, which the floor, the policy's choice of kinds, the one-ruling undo and the audit sample bound.

### Code agents that maintain relations

A links pass (find citations in imported text, propose the relations, keep them true as the documents change) is deterministic work, so it runs as a `provider: code-js` agent. Three pieces make that safe.

**`statement_methods`** (an agent definition field; see `docs/CONFIGURATION.md` §7) lists the method kinds the agent's runs may stamp: `rule`, `extractor`, or both. A run then names its method per write: `method: "rule:citations"`. A third value, `judge`, stamps nothing: it lets the agent's runs record verdicts through `judge_statements` ([the judge agent](#the-judge-agent)), and alone does not grant `maintain_statement` or the lease. Two more values, `link` and `remember`, are for any provider and stamp nothing either: `link` lets the run's relations in the tenant scope be asserted rather than filed for review ([What a statement is](#what-a-statement-is), its **Methods** table), and `remember` lets it call `remember` ([Facts and documents](#facts-and-documents)).

- **code-js only** (`rule`, `extractor`, `judge`). A `rule:` method claims that code made the relation, and only a code-js body is code. The field is refused at config load and at AgentDef create/fork for any other provider, and a model-driven definition that reached a run some other way holds no grant.
- **Fork narrows, never widens.** A new definition authored from a run may list only methods its author may stamp; a fork may list only what the version it forks already holds, even when the author holds more. The grant is what lets a rule's writes skip review (auto-assert), so the operator chooses which bodies hold it.
- Not per-run overridable, and a sub-agent holds only its own definition's grant. Authority, not content: not part of `content_sha256`.
- `method` is taken by `propose_statement`, `maintain_statement` and `upsert_chunk` (for its `relation`). A malformed method, or one outside the grant, is refused with `method_not_granted`; `link_chunks` refuses a method outright. Without the grant, every relation an agent writes is `manual`.

**`maintain_statement`** is the upkeep of a relation that already exists. It never asserts one (acceptance is an operator's) and never deletes one or an evidence row. It is open to a code agent holding statement methods and to an operator session.

| action | effect |
|---|---|
| `verify` | stamp `verified_at`; nothing else changes |
| `expire` | retire it; `reason` required, recorded with the method as why and by what |
| `demote` | an asserted relation goes back to `proposed`; `reason` required |
| `merge` | move its evidence onto `survivor_id` (a live statement of the same relation and status), then retire it as `merged`. Rows the survivor already holds stay put |
| `stale_evidence` | mark the row `evidence_id` stale: its quote is no longer where it points |
| `relocate_evidence` | re-point the row `evidence_id` to `chunk_id`, where its quote must occur; the span is recomputed and the stale mark cleared |
| `flag` | set `attributes.needs_review` (and the reason) for a person |

- A relation a person wrote takes only `verify` and `flag`, from anyone (`statement_manual`). That is a `manual` one, and a `sync` one unless its `attributes.origin_method` names a peer (`peer:<source>`) or a machine method (`rule:` / `extractor:`, `import`, `canvas`, `wikilink`, `runtime`, `consolidator`, `ontology`, `agent`): a link pulled from a peer is the peer's claim, not a person's here, and a sync one from before peers were named, whose origin is unknown, is treated as a person's. A relation an operator ruled on takes only the same two from inside a run (`statement_operator_ruled`): flag it and let a person decide.
- Every action needs `propose` on the relation's documents; `expire`, `demote` and `merge` change what readers see as live, so they also need `link` on both ends.
- A relation that changed while the pass looked at it is refused with `statement_changed`: reload it (`get_edge`) and decide again.

**`lease` / `release`** make a pass exclusive on a scope. A lease is named (`linker`, `citations`, …): a second pass of the same name finds it held and stops before writing, while leases of different names never block each other, so a links pass does not stall memory consolidation of the same scope. It expires after `ttl_ms` (default 60 s, at most one hour), so a pass that dies never wedges the scope; the holder renews by calling `lease` again and ends it with `release`, on every exit path. The holder is the run that took it — outside a run, the principal that called (`principal:<subject>`), so one caller cannot extend or release another's lease — never a name the caller supplies. Only the operator plane and a code agent holding statement methods may take one; a member may lease its own user scope.

A citation pass, end to end:

1. subscribe to the scope's `documents/ingested` channel (below), or run on a schedule;
2. `lease` `{"name": "citations", "ttl_ms": 300000}`; stop if `acquired` is false;
3. `extract_citations` on the new or changed document: the class's citation grammar finds each citation with its span and resolves it to a work and part (read-only);
4. `resolve_anchor` with `create_placeholder: true` for a work the scope does not hold yet;
5. `propose_statement` with `method: "rule:citations"` and the citation as evidence `{chunk_id, quote}`; later passes `maintain_statement` what they find stale;
6. `release`.

### Editions

A law, a standard or a contract is amended and the new edition imported. Imported as a new document, every statement, tag and citation stays on the old one; imported over it, every chunk is recreated and they are all lost. An edition is neither: most parts are unchanged and keep everything attached to them, a few changed and are superseded with dates, a few were removed and close, a few are new.

**Work keys.** A work is recognised by its key, e.g. `law:ua/2297-vi`: claimed on the root chunk by the first keyed import, or the identity the document's ontology class derives. A key is unique in its scope (`identity_collision` otherwise).

**`import_md` with `reimport: true`** and the document's `document_id` or its `work_key` reconciles the incoming Markdown onto the held document part by part. Each part is recognised by its **anchor** and by its text, in five passes:

1. same anchor, same text: untouched, keeping its id, statements, evidence and tags;
2. held text now under another anchor (renumbered or moved): the part keeps its id and everything linked to it, and takes the new anchor. This runs before pass 3, so inserting an article and renumbering the ones after it moves them, rather than handing one article's links to the next;
3. same anchor, new text: **superseded**. The old version closes at `edition_date` (it is still what the work said before) and a new one opens there, joined by `supersedes`. A statement follows the new version where its evidence still holds; the others stay on the old version, marked `proposed` for re-checking. A statement a person made and one an operator ruled on always follow, with their ruling: a rejection stays a rejection on the new version, so the relation stays refused there. Inline `[[name]]` links are not carried: the new text links what it names;
4. a held part the edition no longer has closes; nothing is deleted;
5. a new part opens at `edition_date`.

The title and the preamble are updated in place (the earlier text stays readable with `history`). The response's `reimport` block counts `unchanged`, `superseded`, `moved`, `closed`, `created`, `statements_copied` and `statements_proposed`, and `changed_chunk_ids` names what changed. Running the same reimport twice changes nothing, a reimport that stopped part way is completed by running it again, and two reimports of one work run one after the other. A reimport reads headings, text and each part's type, status and fields; it ignores the `loom-edges` block, `valid_at` / `invalid_at` in `loom:` lines (a part's period comes from `edition_date`) and pictures.

**Anchors and `stable_id`.** An anchor is the part's heading path (`article-12/paragraph-3`), or what a class-declared anchor grammar produces. A heading with no letters (a bare `1.2`) adds nothing to the path, so renumbering a list does not re-key everything under it; a repeated heading under one parent becomes `notes~2`. A part keeps its anchor once it has one, so renaming a heading later does not silently re-key what links to it, and a renumbered part is still found by the anchor it first had. Alongside the anchor each part carries a `stable_id`: the identity of the provision itself, which a moved part keeps and a superseding version inherits.

**Anchor grammars.** A class's `@anchor_grammar` names a `grammar:<name>` chunk in the ontology's classes section. Besides `pattern:` / `resolve: anchor=…` (the deepest heading a pattern matches fills `anchor=`), a grammar may carry two line kinds for documents whose parts are numbered from 1 in several places — a resolution's own points, the approved act's points, each annex's points:

- `scope: <regex> => <alt> | <alt> …` — a heading it matches is a scope; its segment prefixes every part inside it;
- `anchor: <regex> => <alt> | <alt> …` — keys a part by its own heading, or by the nearest heading above it within its scope.

Each alternative is a template; the first whose `{group}`s all took part in the match is used, and one without groups always is. The line splits on its last ` => `. A part's anchor is its scope segments, outer to inner, then its leaf; a scope heading's own part is keyed by the scopes alone, and a part with no leaf inside its innermost scope keeps its heading-path anchor. For example:

```text
##### grammar:nbu-act
scope: ^Постанова$ => resolution
scope: ^Додаток(?:\s+(?P<n>\d+))?(?:\s|$) => annex-{n} | annex
anchor: ^(?P<n>\d+)\.\s.*…$ => point-{n}
anchor: ^(?P<n>\d+)\.\s => chapter-{n}
```

keys the resolution's first point `resolution/point-1`, the approved act's chapter `chapter-1` and its point `point-1`, and point 3 of `Додаток 2` `annex-2/point-3`. Patterns are RE2: `\b` is an ASCII word boundary and never matches after a Cyrillic letter, so end a word with `(?:\s|$)`. Anchors stick once assigned, so after changing an anchor grammar re-import the documents it governs. `Context op=help topic=Document/describe_ontology` has the full grammar format.

**`edition_date`** is when the edition came into force (unix ns; default now). Import editions in date order: an `edition_date` earlier than the edition in force is refused before anything is written.

**Placeholders and `resolve_anchor`.** `resolve_anchor` turns a citation into a chunk: the work by `work_key`, the part by `anchor`, as of `as_of`, so a citation to a past edition resolves to the text in force then. Identity keys are held lower-cased; a key that matches none exactly is tried again lower-cased with its spaces collapsed, so `law:2297-VI` finds `law:2297-vi`. A work the scope does not hold (or holds in a document the caller may not read) answers `found: false`; with `create_placeholder: true` an empty document is filed for it (status `unresolved`). Link citations to the placeholder's root: its backlinks are the list of works still to import, and the first keyed import of that work fills the placeholder in. After a renumbering a heading path can name two parts; the part now under the heading wins, and an `as_of` before the renumbering reaches the other.

**Who made the edition.** With `amending_document_id` (the amending act, a document of the same scope) on a reimport by `work_key`, each part the edition renumbered or moved gets one `amends` statement from that document's root, with `attributes: {mod_type: renumbering}`, method `import`, valid from `edition_date`. Untouched, superseded and new parts get none, and running the edition again adds none. The caller must be able to read and link both documents. Where the vocabulary declares relation kinds and does not accept the statement, the edition is still imported and the skip is counted (`amends_skipped`).

**From a file.** `File op=import` takes the same `reimport`, `work_key`, `edition_date` and `amending_document_id`, so an extracted PDF of a new edition reconciles onto the held work exactly as `import_md` does. `doc_path` applies only to a first edition; on a reimport, `source` refreshes the document's provenance (see **Imported documents** below). See `Context op=help topic=File/import`.

**The `documents/ingested` event.** `create_document`, `import_md` and `File op=import` publish `{document_id, reason, scope, timestamp, changed_chunk_ids?}` to the scope's `documents/ingested` channel, with `reason` `created`, `imported` or `reimported` and `scope` the scope it was published at (`user`, `agent` or `tenant`). A subscriber reads the channel at the scope its deployment declares, which can differ from the document's; `scope` lets it refuse a message of another scope rather than look the document up in the wrong store (the knowledge-base bundle's drain does). The knowledge-base bundle declares the channel `publisher: system`, so only the runtime writes it. It is what makes "on import" something a links pass can subscribe to rather than poll. The event names the document to everyone on the channel, so it is not published when the caller's access-control rules hide part of the scope from reading; the result then says why in `not_announced`.

<a id="document-releases-rfc-ib"></a>**Document releases and the `documents/released` event (RFC IB).** `take_release` records a set of documents as a named, immutable release (see the Document help for `take_release`, `list_releases`, `get_release` and `delete_release`). Once a release is taken and complete, the runtime publishes `{release_id, name, root_path, scope, actor}` to the scope's `documents/released` channel; a refused take, or one cut off before it completed, publishes nothing. The channel is in the system-published set, so a deployment declares it `publisher: system` with no period, and no agent can announce a release. As for `documents/ingested`, it is not published when the caller's access-control rules hide part of the scope from reading, and the answer says why in `not_announced`. A release is the consumer's record: deleting a document leaves it, and the operator's `delete_document` with `purge: true` leaves it too unless `purge_releases: true` is also passed, which redacts the document from every release of the scope as an erasure does (below) and counts it in `release_rows_redacted`, `releases_redacted` and `release_statements_redacted`. Releases are document-plane tables of their scope, so a runtime snapshot carries them in its `sqlmem` section with their images. Their bytes count toward `storage.sqlmem_snapshot_max_scope_bytes`: a scope whose dump passes it is left out of the snapshot whole, live documents included.

**Reading and comparing releases (RFC IB).** None of these writes anything.

- `release_snapshot` (`id`, or `name` with `under_path`) answers in `graph_snapshot`'s shape: the documents, chunk trees, relations and Path names, column for column what `graph_snapshot` gave under the release's root when it was taken, paged by whole documents with the same cursor. A release records no fact metadata or map positions, so `facts` and `projection` are refused, and it is read whole, so the document filters are refused.
- `get_chunk`, `get_document` and `export_md` take `release: <id>` and read one chunk, one document or its Markdown as recorded, even after the live document changed, moved or was deleted; `path` names a document by a name the release recorded. `export_md` gives the Markdown `export_md` gave at the take, except that the trailer leaves out the inbound `@natural_key` lines of subject facts, and a clean export expands an embed only when its target is a chunk the release holds, named by id.
- `release_diff` (`from_release`, `to_release`: a release id or `current`) matches documents, chunks and statements by id and reports each one added, removed (a statement: ended), moved, retitled, or changed in body, fields, status, type, tags, validity or image, and a statement's changed status, confidence, validity, attributes or evidence. Against `current` the live side is the documents the release recorded and, for a release taken by `under_path`, those under that path now. It lists at most `limit` changes (default 500, at most 5000) and counts all of them.

A read of a release asks the access-control question a read of each document it holds asks, at the Path names the release recorded; a redacted document, which keeps no name, is asked about on the bare scope. A release the caller may not read in full is answered as missing by every read, as `get_release` answers it, rather than shown with documents left out. Outside the release the live rules apply: a relation leaving it is shown only when its far end still exists in a document the caller may read now, and a live document the caller may not read is not on a diff's `current` side (it shows as removed, its new name never shown). A redacted document or chunk reads `[erased]` in every read, and a diff reports it as `erased` without comparing it.

**Copying from a release (RFC IB).** `copy_documents` with `from_release: <id>` writes live documents from what a release recorded rather than from the live set: the fork from a mark. Each copy gets new ids, the recorded bodies, fields, tags, layout, images and the Path names the release recorded (rewritten by `path_map`), and the statements between the copied documents come along with their evidence. `to_scope`, `path_map`, the dry run by default, the 500-document bound and every `copy_documents` refusal apply. The set is the whole release; `document_ids` narrows it to ids the release holds, and `under_path` is refused. The release must be one the caller may read in full, as for a read. History and annotations are not carried: each chunk starts at revision 1 with its recorded body, and the scheduled walk writes the fork's annotations anew. The root's `fields.copied_from` records `{scope, document_id, release_id}`. A document the release holds redacted is refused as `erased` and nothing of it is written, so `[erased]` never becomes live content; a relation to it, or one whose evidence was erased, is left behind under `dangling`. A release records no fact metadata, so `is_subject` and `holds_facts` are asked of the live scope by the recorded chunk ids.

```json
{"op": "copy_documents", "scope": "tenant", "to_scope": "tenant", "from_release": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17",
 "path_map": {"/projects/alpha": "/projects/alpha-fork"}, "dry_run": false}
```

### Facts and documents

A fact (a chunk with fact metadata, written by `upsert_chunk`) and the documents it was taken from are joined by statements, so a fact can be checked against its passage and a passage can show what was learned from it.

- **`source_chunk_id`**: the passage the fact was taken from. The fact is linked to it by `derived_from`, with the fact's `source_quote` as evidence and its span (`char_start` / `char_end`, which can also select the quote). The quote must occur in that chunk, and the caller must be allowed to read and link its document. A fact has one source; passing another replaces it. `judge_fact` then checks the fact against the passage as it is now, and `Memory op=recall` returns `source_chunk_id` and `source_document_id` (left out when the caller may not read that document).
- **`about_ids`**: the subject nodes the fact is about, each linked by `about`. The list is the whole set: a subject an earlier upsert named and this one does not is no longer linked. One the caller may not read and link is skipped and counted in `about_skipped`.
- **`mentions`**: a `[[name]]` link in prose that resolves to a subject node is a `mentions` statement, not `references`, with the link's span as evidence. Facts are *about* a subject; passages only *mention* it. `list_facts` with `about` returns the facts and, separately, `mentioned_in`.
- **A fact's `relation`**: with two or more `about_ids`, `relation` names the relation the fact states between the first two (e.g. `works_at`). It is recorded as a statement whose evidence is the fact, with method `consolidator` unless a granted code agent names its own. A kind the tenant has not declared is recorded for review. Another live relation of the same kind from the same subject to a different one is reported in `relation_conflicts`, never removed. A later upsert with `about_ids` replaces the relation the fact stated, and retiring or deleting the fact ends it, unless another fact still states it or an operator accepted it.

```json
{"op": "upsert_chunk", "scope": "tenant", "natural_key": "person:ada|works_at|acme", "document_id": "b4407b522dc11495d3de371311db17f0",
 "title": "Ada works at Acme", "type": "employment", "subject": "Ada",
 "source_chunk_id": "9a3e7c1f2b4d4a6e8c0f1a2b3c4d5e6f", "source_quote": "Ada joined Acme as head of research.",
 "about_ids": ["2c3d4e5f6a7b8c9d0e1f2a3b4c5d6e7f", "7a6b5c4d3e2f10a9b8c7d6e5f4a3b2c1"], "relation": "works_at"}
```

The answer adds `derived_from: {statement_id, chunk_id, char_start, char_end}`, `about_written` / `about_skipped`, `relation: {statement_id, kind, status}` and any `relation_conflicts`.

**`remember` files what a person said.** `remember` takes one sentence (`text`, at most 1000 characters) and stores it in the scope's entity document as an `evidential` fact whose source span is the sentence itself, so a judge finds it supported and `verbatim_answer` may quote it. That makes it a person's statement, which a model must not forge: a run may call `remember` only when its agent holds `statement_methods: [remember]`, and without it the call is refused and points at `propose_statement` or `upsert_chunk` with a quote from the real source. `upsert_chunk` from such a run is refused the same way for the two shapes only `remember` writes (a key in the remembered namespace, or evidential text citing itself). A person's own call from outside a run (the operator, a member over HTTP or MCP) needs no grant.

### Following relations in retrieval

Search finds chunks by what they say; statements let retrieval also reach what they are *related to*: the article a clause cites, the term it is defined by.

**`graph_recall`** walks statements hop by hop from seed chunks (or a `query`):

- `walk: declared` follows only the kinds the tenant declared for walking, and is the default where any are declared; `walk: all` follows every relation (the default otherwise). `kinds` overrides both, and is the best way to keep a walk on topic.
- `decay` (with `budget_chars`) lets each hop spend at most `decay`^hop of the budget, so far hops cannot crowd out near ones: default 0.7 for a declared walk, else 1.
- `include_proposed` also follows proposals; a row reached over one carries `via_status: proposed`.
- `as_of`: a relation is followed only while its own `valid_at` / `invalid_at` contain the moment asked about (now by default), so a past question walks the relations that held then.
- Each row reached over a relation carries `via_kind`, `via_id` and `via_quote`, the relation's first evidence quote, to cite.

**`search` with `expand`** (`{kinds?, budget_chars?, hops?}`) adds, after ranking, the chunks the top five hits are related to (one hop: `hops` accepts only 1; walk further with `graph_recall`), within `budget_chars` of titles and quotes (default 2000, at most 8000), each with `expanded_via: {kind, from_chunk_id, quote?}`. Without `kinds` it follows the declared walk kinds, or every relation except `about` and `mentions`. The search's filters apply to what it adds. A reader denied part of the scope is searched only over what it may read, so its page is as full as anyone's and `expand` starts from that page.

**`related` with `related_to`** returns a chunk's neighbours by relation (what it cites, what cites it) as `linked`, each with `via_kind` and `via_quote`. `kind` / `kinds` narrow it to those relation kinds; without them it follows the declared walk kinds. It needs no embedder; with `id` too, the by-meaning neighbours come back beside them.

**`concept` / `concept_prefix`** on `search` and `related` keep only chunks about a concept of the tenant's concept schemes (or a narrower one). In the tenant scope, where the concepts live, a chunk matches through a live `subject` statement (or a narrower kind) to the concept; a proposed, rejected, refuted or retired statement does not count, and neither does a tag alone. In a `user` or `agent` scope a statement cannot reach a concept, so a chunk matches by carrying the concept's tag. `filter.applied.concept_matched_by` says which (`statement` or `tag`). The schemes themselves are part of the ontology, documented with it.

### Sync

`sync` between two loomcycles carries statements between keyed chunks with their envelope (`confidence`, `valid_at` / `invalid_at`, `attributes`) and their evidence.

- **Asserted only.** A proposal is one side's review state, and a relation a judge refuted or an operator rejected stays where it is. A pull never undoes a local rejection: such a link is left out and counted in `edges_skipped_rejected`.
- **Pull files a peer's links for review.** A pulled link is written with method `sync` and `attributes.origin_method` `peer:<source>`, and what the peer said is kept beside it: `attributes.peer_method` (the method it was made by there; for a link the peer itself pulled, the method it was first made by) and `attributes.peer_status`. It arrives `proposed`, for review here, unless the operator declares the source `trust: asserted` (yaml `document_sources.<name>.trust`, or a `DocumentSourceDef` authored from the operator plane — a run or a member may author a source only as `proposed`, and must say so when it forks a trusted one). A peer's `manual` never becomes a person's here.
- **Only the bound document is written.** A key a chunk of another document in the scope holds is a conflict: that chunk is neither written nor moved, and the key is counted in `conflicts` and named in `conflicting_keys` (`diff_remote` lists them as `conflicts` beforehand). On a push, a new key the peer cannot say is free — it refuses or fails the scope-wide read that asks which document holds it — is a conflict too, never written and checked afterwards; the next push asks again.
- **Evidence is re-verified.** A row is matched by the cited chunk's `natural_key`, and its quote is checked again against this side's text. A row that cannot be checked here (an unkeyed chunk, a chat turn, another scope, a key this side does not hold or may not read, a quote not in this side's text) is dropped and counted in `evidence_dropped`.
- **Updates.** Only a source declared `trust: asserted` changes a link that holds here: from any other, its envelope is kept (`edges_envelope_kept`) and the peer's quotes are not added (`evidence_dropped`). A link pulled before from a trusted source follows the peer's `confidence`, `invalid_at` and `attributes` (`edges_updated`). A link written here, or one an operator here ruled on, keeps its own envelope and gains only the evidence it lacks (`edges_envelope_kept`). `valid_at` is part of a statement's identity, so a peer link with another `valid_at` arrives as a second statement.

**What push cannot do.** A pushed link arrives on the peer as the peer's own `manual` statement, its method here in `attributes.origin_method`, and the peer checks every quote again; only quotes from keyed chunks of this document whose text the peer now holds are sent. The peer has no way to change an existing link's envelope, so a push adds only the evidence a peer link lacks, and counts an envelope that differs in `edges_envelope_kept`.

### Sync with a git repository

A document source of kind `git` (operator yaml `document_sources`, or a `DocumentSourceDef`) is a repository: `config.base_url` is its https URL, `config.api_key_env` an optional `$cred:<name>` or `$ghapp:<name>` credential. `set_remote` binds a document to a file on one branch (`remote_ref` `<branch>:<path>`), or, with `under_path` and no document, a Path folder to a directory (`<branch>:<directory>`).

- **By part, against a base.** The document crosses as its clean Markdown (no metadata, no provenance line) and the file comes back split into parts by heading, keyed as `import_md reimport` keys them. The binding keeps the parts both sides held at the last sync, so each side's changes since are known.
- **Pull, push, or both.** A `pull` writes the parts changed only in the file (`update_chunk`; the part's history keeps what it replaced), creates the parts added there, takes the document's title and opening text when only the file changed them, and carries a part the file moved under another section (or a reordering of a section's parts there) when this side left it as it was. A `push` writes the document into the file in one commit, fast-forward only, by the operator's git identity (`LOOMCYCLE_GIT_AUTHOR_NAME` / `_EMAIL`) with a `Loomcycle-Sync:` trailer naming the binding and its subject; it writes nothing while the file holds a part changed or added there since the base (`remote_ahead`: pull first). `both` does both in one call: the pull half is written here, then the file is written in one commit; if another writer changed the file in between, the sync starts again from a fresh read.
- **The file is spliced, not rewritten.** Each part the file already holds keeps its own bytes there (spacing, a line before the first heading); only parts that change are replaced, added or, on a push, dropped. The spliced text is read back before it is written; one that does not read back as the intended parts is refused.
- **A part changed on both sides is a conflict,** settled by the binding's `conflict_rule` (RFC IC Q2): `local` (the default) keeps this document's part and, in both directions, writes it into the file; `remote` takes the file's; `hold` writes neither side for that part (state `conflicts`). A one-way sync writes neither side for it. Every such part is kept as a **conflict record** (`document_sync_conflicts`, beside the binding in the scope's document plane, no store migration): the base text, both versions and which one both sides hold (`kept`). `list_conflicts` reads them (a document the caller may not read is left out); `resolve_conflict` (`take: local | remote | text`) writes the chosen text to whichever side lacks it — that part alone — records it in the base, and marks the record resolved; it asks the `sync` verb and `write`, the binding's subject's current rights, and in a run the `document_sync` grant for the side it writes. A later sync renews an open record, and marks resolved (`sides_agree`) one whose part the two sides now agree on. Deleting the document or `unbind` removes its records.
- **Removals are never propagated (Q6).** A part removed on either side is listed (`removed_on_remote`, `removed_here`), never deleted and never brought back: the base keeps it, so each sync lists it again; in both directions the binding is then `diverged`. A one-way push still writes the whole document's parts, as before: a part removed here leaves the file (its git history keeps it) and a part removed from the file is written back.
- **The mass-change guard.** A sync with a base that would change more than `storage.sync_max_change_percent` (default 30, never fewer than three) of a document's parts — or of a folder binding's documents — writes nothing and fails with `mass_change`; `diff_remote` shows the reading (`mass_change: {changes, parts, limit, over}`), and `allow_mass_change: true` runs it. A first sync is not guarded.
- **A first sync** takes the side being read: a pull takes the file's parts, a push writes the document over the file (its git history keeps what was there).
- **The repository is reached as the Git tool reaches it,** outside any run: the operator's host lists (`LOOMCYCLE_GIT_SOURCE_HOSTS`, `LOOMCYCLE_GIT_PUSH_HOSTS`), `fetch` / `push` on `git:<host>/<path>` asked of the binding's subject, the credential resolved for that subject (user over tenant) and only for a repository its `allowed_urls` cover, the same byte caps, and a `git_<op>` audit line per attempt whose target is `document:<scope>:<id>` (or `folder:<scope>:<path>`). A sync works in a full-depth scratch clone; a push another writer beat is tried again over the new head when that writer left the file alone, and stops otherwise.
- **The default branch** is written only when the source sets `config.allow_default_branch` (operator only); otherwise a push to the branch the remote's HEAD names is refused (`default_branch_not_allowed`).
- **States.** `in_sync`, `local_ahead`, `remote_ahead`, `conflicts`, `diverged` (both directions: the sides differ only by a part one removed), `remote_gone` (the file was there at the last sync and is gone; a document a folder pull imported is also marked with its source removed, as `mark_source` does), `needs_reauth` (the credential was refused or cannot be resolved), `error`.
- **Audit.** Besides the `git_<op>` lines, each sync and each `resolve_conflict` writes one `document_sync` line: the binding, the repository and credential reference, the direction, the state it left, the revisions on both sides and the counts — never a text.
- **A folder binding** (git only) binds each document named under the folder to `<directory>/<its name below the folder>.md` with a binding of its own, made with the folder's identity at the folder's next sync. One clone per folder sync; a pull makes a document (`source_kind: git`) for each `.md` file under the directory no document is named for, a push writes the folder's documents in one commit, and `both` does both, also in one commit. A document bound elsewhere, a file whose name is not a Path name, and what the folder's subject may not `sync` and `write` are listed in `skipped`. `list_bindings` returns folder bindings in `folders`; `unbind` with `under_path` ends one (its documents keep their own bindings).
- **`diff_remote`** on a git binding or a folder answers what the sync would, with `dry_run: true`, writing nothing.
- **Images in the file (RFC IC Amendment 1).** `set_remote` takes `images: inline | omit` on a git binding (a document or a folder), kept on the binding; a peer, Skybits or Google Docs binding refuses it. `inline`, the default for every binding, writes an image part's bytes as a data URI, as `export_md` does. `omit` writes `![<caption>](loom-image:<chunk id>)` instead, so redrawing an image alone changes nothing in the file: no commit, nothing outgoing in `diff_remote`, the binding stays `in_sync`, and the local hash (taken over the rendered file) does not move. A pull never removes or replaces the stored image because the file lacks its bytes: an untouched link is unchanged, a deleted one is a part removed in the file (nothing is deleted here), a caption edited in the link sets the caption, and a link replaced in the file by a data URI is pulled as the chunk's new image (the binding is then `local_ahead`; the next push writes the link back), unless the image here was redrawn since the last sync: then the part changed on both sides, `conflict_rule` decides and a conflict is recorded (`resolve_conflict take=remote` takes the file's image). A folder's documents follow the folder's value, which reaches them at its next sync. Changing `images` on an existing binding changes only the render: the binding reads `local_ahead`, and the next push rewrites the file once with no conflict and nothing pulled. Binding the same file again without `images` keeps the stored value. `export_md` is unchanged.
- **Change-driven push (RFC IC P4).** A binding made with `auto: true` in direction `push` or `both` is synced when its document changes here. The runtime reads the change feed (`LOOMCYCLE_MEMORY_CHANGES_ENABLED`; without it such a binding syncs only when called), waits until a document's last change is ten seconds old (at most five minutes for one edited without pause), and syncs it acting as the binding's subject, whose current `sync` and `write` rights are asked as on every sync; a subject with no recorded token class (a binding made in open mode) is not synced this way. One replica runs it (advisory lock), at most 20 syncs per five-second tick, each under two minutes. Before a git sync it compares the document's text with what the last sync left, so its own writes (the pull half of `both`) do not start another. A failed sync is logged and not retried; the next call carries the change. Tenant and user scopes only; a document a folder sync has not bound yet waits for the folder's next sync. Its cursor sits in the change-subscription cursor table as `loomcycle:document_sync_push`, so `change_subscriptions` refuses names starting with `loomcycle:`.
- **A schedule or a webhook can sync (RFC IC P4).** `delivery: sync` with `document_sync: {scope: tenant|user, document_id | under_path, direction?}` on a `ScheduleDef` / `WebhookDef` (or yaml `scheduled_runs` / `webhooks`) syncs that bound document or folder instead of starting a run. It acts as the definition's author, as if the author called `op=sync` (the author's `sync` and `write` are asked, and the binding's subject again); a yaml definition has no author and acts as the binding's subject (a yaml webhook syncs scope `tenant` only; a yaml schedule in scope `user` names `user_id`). The target is the definition's only: a webhook refuses `payload_mapping`, and the sync does not read which files a forge push changed (a folder sync reads the repository's changes against its base). A webhook answers `202` and syncs after the answer; a schedule tick waits for the sync (at most two minutes) and records a refused sync as a failed fire. A runtime definition must record an author (it is written by a caller with an access-control set) and a schedule's `user_id` must be one the author may act as. From a run, writing such a definition needs the agent's `document_sync` grant for its direction (both, when it names none); the grant is recorded on the target (`author_grant`, set by the server), and a fire whose direction, or whose binding's own direction, is outside it is refused.
- **The Web UI's Sync panel (RFC IC P4).** A bound document's page shows its binding (remote, kind, direction, whether it syncs on change, the conflict rule, the state and the last sync), a direction choice with **Preview** (`diff_remote`) and **Sync now** (`sync`), and its open conflict records with both versions side by side, each settled with **Keep this side's** or **Take the remote's** (`resolve_conflict`). The Paths page lists the bound folders of the user and the tenant scope, each with the same panel. Every action is the Document op it names, with that op's checks; a document the viewer may not read, or one that is not bound, shows no panel. Binding stays `set_remote`. The webhook editor offers `delivery: sync`.
- **A peer loomcycle binding syncs one direction per call:** it reconciles keyed chunks with no base, so it cannot tell which side changed a chunk, and `sync` in both directions on it is refused.

Since RFC IC P2 (`/loomcycle/rfcs/document-sync-external`).

### Sync with a Skybits doc

A document source of kind `skybits` (operator yaml `document_sources`, or a `DocumentSourceDef`) is a Skybits doc reached through a mounted MCP server: `config.mcp_server` names the server, and nothing else is set (the server carries its own `$oauth:` or `$cred:` credential). `set_remote` binds one document to one existing doc (`remote_ref` the doc's id or its `https://<host>/documents/<id>` URL); a Skybits source binds no folder.

- **By section, against a base.** Each heading of the doc is a part, a level below the document's title, keyed by heading path as a git file's parts are, and matched against the binding's base. `pull`, `push` and `both`, the conflict rules and records, `resolve_conflict`, the mass-change guard and `diff_remote` behave as for a git binding.
- **Compared in canonical Markdown.** The doc's HTML is read as Markdown and a part's Markdown is written as HTML (Skybits takes no Markdown). Both sides are compared in the form a text has after one trip to Skybits and back, so a spelling Skybits does not keep (`__bold__` for `**bold**`) is never an edit, and a push reads back as what it wrote.
- **What crosses.** Headings, paragraphs, bold, italic, inline code, links, nested and ordered lists, task lists, tables, block quotes, fenced code with its language, rules, strikethrough, and images whose source is an http(s) URL. Not carried: underline, superscript and other formatting Markdown has no syntax for (the text stays), formatting inside a heading (it crosses as plain text), an image with any other source (a chunk image crosses as its alt text). The doc's title and tags do not cross: no tool the sync calls reads the title. The text before the doc's first heading crosses as the document's opening text.
- **A push writes section by section.** Only sections whose text differs are written, each as an exact replace of that section's own HTML as read, all in one atomic batch. Skybits has no revision check on writes; the replace is the check: a section anyone changed since the read makes the whole batch fail, nothing is written, and a sync in both directions starts again from a fresh read (at most three times). The other sections, and every section's id, stay. A part new here is inserted before the section it precedes, at its siblings' level. A first push writes over the sections whose heading path matches a part and inserts the rest. A sync never removes or moves a section in Skybits, and never creates or removes a doc (Q6).
- **The account's settings.** An edit the Skybits account blocks or holds for review leaves the state `needs_review`: nothing is counted as written, the base stays, the next sync tries again.
- **The change cursor.** A sync whose binding is `in_sync`, whose doc is still at the revision recorded (`document_history`) and whose document still has the text recorded, writes nothing and reads no more. `remote_revision` is the doc's Skybits revision.
- **A doc gone from Skybits** leaves the binding `remote_gone`. The document's source is not marked removed: the server's "not found" cannot be told from a lost right to read it.
- **Who it acts as.** Every call to the server acts as the binding's subject (its tenant and user, never the agent), so the server's credential resolves for that subject, user over tenant. The server must be one the subject's tenant or the operator mounted, under the operator's tools filter. Only `read_document`, `document_history` and `edit_document` are called; any other tool is refused before the server is reached. Each call is asked of the subject's access-control rules as `invoke` on `mcp:<server>/<tool>`, read again for every sync, and writes a `document_sync_mcp` audit line (server, tool, outcome; never a text), besides the sync's `document_sync` line. A credential the subject does not hold leaves the binding `needs_reauth`.

Since RFC IC P5 (`/loomcycle/rfcs/document-sync-external`). A Google Doc syncs the same way through its own MCP server: see "Sync with a Google Doc".

### Sync with a Google Doc

A document source of kind `google_docs` (operator yaml `document_sources`, or a `DocumentSourceDef`) is a Google Doc reached through a mounted Google Docs MCP server: `config.mcp_server` names the server, and nothing else is set (the server carries its own `$oauth:` or `$cred:` credential). `set_remote` binds one document to one existing doc (`remote_ref` the doc's id or its `https://docs.google.com/document/d/<id>/...` URL); a google_docs source binds no folder, and a doc with several tabs is refused.

- **By section, against a base.** As for Skybits: each heading of the doc is a part, a level below the document's title, keyed by heading path and matched against the binding's base. `pull`, `push` and `both`, the conflict rules and records, `resolve_conflict`, the mass-change guard, `diff_remote` and change-driven push behave as for a git binding.
- **Compared in canonical Markdown.** The doc is read as Markdown and a part's Markdown is written as Docs requests. Both sides are compared in the form a text has after one trip to the doc and back, so a sync never loops on a spelling the doc does not keep.
- **What crosses.** Headings, paragraphs, bulleted and numbered lists (nested), quotes (an indented paragraph), code (Roboto Mono; a code block at 9pt), bold, italic, strikethrough and http(s) or mailto links. A table in the doc is read as a Markdown table. The doc's title is read and comes here; it is never written there (neither tool can). A title changed here stays here and is not taken for a rename there. The text before the doc's first heading crosses both ways as the document's opening text.
- **A suggestion is not text.** A suggested insertion is not read, so a suggestion alone is no change. A section holding a pending suggestion is not written over.
- **A push writes section by section.** Only sections whose text differs are written, each body replaced inside its own paragraphs (a heading keeps its style and its `headingId`), all in one `update_doc` batch under `writeControl.requiredRevisionId`, the revision read. A doc anyone changed since the read refuses the whole batch and nothing is written; a sync in both directions starts again from a fresh read (at most three times), a push stops at `remote_ahead`. A part new here is inserted before the section it precedes, at its siblings' level. A sync never removes or moves a section there, and never creates or removes a doc (Q6).
- **What a push refuses.** A part holding what a Google Doc would lose (a table, an image, raw HTML, a horizontal rule, a relative link, a list nesting bulleted and numbered items), and a section of the doc holding a table, an embedded object or a pending suggestion, refuse the whole write, naming each part. Nothing is written there and the binding records `last_outcome: failed`. A partial or lossy write never happens.
- **No change cursor.** Neither tool lists the doc's history, so every sync reads the doc whole. `remote_revision` is the doc's `revisionId`.
- **A doc gone** (or no longer readable: Google answers both "not found") leaves the binding `remote_gone`; the document's source is not marked removed.
- **Who it acts as.** As for Skybits: every call acts as the binding's subject, on a server the subject's tenant or the operator mounted. Only `read_doc` and `update_doc` are called; any other tool the server offers (a Drive tool) is refused before the server is reached. Each call is asked of the subject's access-control rules as `invoke` on `mcp:<server>/<tool>` and writes a `document_sync_mcp` audit line. A credential the subject does not hold leaves the binding `needs_reauth`.

**Setting up Google's server.** Google hosts the Docs MCP server at `https://docsmcp.googleapis.com/mcp/v1`. A sync reaches it with an `$oauth:` credential that refreshes itself (RFC IM), so the binding keeps working for weeks without anyone touching it. The deployment needs `LOOMCYCLE_PUBLIC_URL` (the sign-in returns to it) and `LOOMCYCLE_SECRET_KEY` (the credential is sealed with it).

1. **A Google Cloud project.** Pick or create one and enable both APIs: `gcloud services enable docs.googleapis.com docsmcp.googleapis.com --project <project>`.
2. **The consent screen.** In *Google Auth Platform* (APIs & Services → OAuth consent screen), set the audience to **External** and **publish the app In production**. An app left in *Testing* gets refresh tokens that expire after 7 days, and the sync then stops. An app in production that Google has not verified shows each person a one-time "unverified app" warning (*Advanced*, then continue) and may serve up to 100 users; no verification is needed for that.
3. **An OAuth client.** Create a client of type **Web application**. Under *Authorized redirect URIs* add `<LOOMCYCLE_PUBLIC_URL>/v1/_oauth/credential/callback`, exactly as loomcycle shows it (the credential's `oauth.redirect_uri`, step 4). Keep the client id and the client secret for the next step. (A device-flow client cannot be used: Google keeps that flow to *TVs and Limited Input devices* clients, which may not ask for the `documents` scope.)
4. **The credential.** Create an OAuth credential with the static client (here at tenant scope; `user` scope for one person's own Google account):

   ```jsonc
   credentialdef  op=create  scope=tenant  name=gdocs  usage=oauth
     oauth={"resource": "https://docsmcp.googleapis.com/mcp/v1",
            "issuer": "https://accounts.google.com",
            "client": {"registration": "static",
                       "client_id": "<client-id>.apps.googleusercontent.com",
                       "client_secret": "<client-secret>"},
            "scopes": ["https://www.googleapis.com/auth/documents"],
            "authorize_params": {"access_type": "offline", "prompt": "consent"}}
     allowed_urls=["https://docsmcp.googleapis.com/mcp/v1"]
   ```

   The client secret is sealed and never shown again. `access_type: offline` with `prompt: consent` is what makes Google return a refresh token; without it the credential lasts one hour. The `documents` scope reaches only docs the Google account can open, and is enough for sync (it is a sensitive scope, not a restricted one like `drive`).
5. **Connect it.** `credentialdef op=oauth_connect_start scope=tenant name=gdocs` answers an `authorization_url`. Open it in a browser **signed in to the loomcycle Web UI as the same person** who called `oauth_connect_start`, sign in to Google and approve, then confirm on the loomcycle page Google sends you back to. `oauth_connect_status` then reports `connected`. The link works once, for 10 minutes. (The credential's details, the confirmation step and its refusals: [CREDENTIALS.md](CREDENTIALS.md#a-client-you-registered-yourself--registration-static-and-the-code-flow-rfc-im).)
6. **Mount the server** as an MCPServerDef (or an `mcp_servers` entry), with both headers:

   ```json
   {"transport": "streamable-http",
    "url": "https://docsmcp.googleapis.com/mcp/v1",
    "headers": {"Authorization": "Bearer $oauth:gdocs",
                "X-Goog-User-Project": "<project>"}}
   ```

   `X-Goog-User-Project` names the project of step 1. Without it, Google answers every call with HTTP 403, even with a valid token, and a sync fails.
7. **The source.** A `document_sources` entry (or a `DocumentSourceDef`) of `kind: google_docs` with `config.mcp_server` naming the server, then `set_remote` and `sync` as above.

**In the Web UI** the credentials pages do steps 4 and 5 too: the create form takes the static client's fields, a static credential shows the redirect URI to copy into step 3, and **Connect account** opens Google's sign-in in a new tab.

**For a quick one-hour test** a plain access token works instead of steps 2 to 5: `gcloud auth login --enable-gdrive-access`, then `gcloud auth print-access-token`, stored as a tenant credential (the bare token, with no `Bearer ` prefix, `allowed_urls: ["https://docsmcp.googleapis.com/mcp/v1"]`) and named in the header as `Bearer $cred:<name>`. It stops working when the token expires, an hour later.

Since RFC IC P5 (`/loomcycle/rfcs/document-sync-external`, section 14); the `$oauth:` setup since RFC IM (`/loomcycle/rfcs/rfc-im-oauth-static-client`).

## Imported documents — origin and source link

A document built from an outside file or message says so, and points back to where it came from.

- **`import_md` with a source.** `source_url`, `source_kind` (`sharepoint`, `email`, `attachment`, `web`, `skybits`, `git`, `other`; default `other`), `source_title`, `source_revision` (the source's own name for the version imported, at most 64 characters) and `source_updated_at` (its own update time, RFC 3339) mark the document as imported — for example an email body an agent imports as Markdown. The url must be http(s), at most 2 KiB, with no user information; signed query parameters are masked and the fragment is dropped. Pass the item's web link (a SharePoint item's `webUrl`, a message's `webLink`), never a download or upload link. A source cannot be combined with `document_id` (an import under an existing chunk) except on a `reimport`. Without a source, `import_md` imports as before, unmarked.
- **`File op=import`** (an extracted file from a run's inbox) takes the same link as `source: {url, kind, title, revision, updated_at}` and adds what the runtime recorded when the file was captured, while the bytes still hash to that record: `file`, `media_type`, `sha256`, `captured_from` (`mcp:<server>/<tool>`, `download:<host>`, `http`, `webfetch`), `captured_at`, `run_id`. A downloaded file with no source links to its download URL as recorded (scheme, host, path; `?…` for any query).
- **Where it is kept.** One field on the root chunk, `provenance`, plus a `source/<kind>` tag. `get_document` and `export_md` report it; a clean export adds a `> Source: … · File: …` line under the title.
- **Only the runtime writes it.** Every chunk write — create, update, set_asset, upsert, sync, and loom metadata in imported Markdown, on every transport — drops a caller's `provenance` and keeps the stored one, and it is shown only while the root's text carries the `import` origin. Sync between peers and importing an export as a new document do not carry it over (name the source again).
- **A re-import refreshes it.** A `reimport` of an imported document — `import_md` by `document_id` or `work_key`, or `File op=import` with `reimport` and `work_key` — takes the captured file, its `sha256`, `captured_at`, `run_id`, `source_revision` and `source_updated_at` from the new edition. The source stays the stored one: a `source_url` passed must be the one the document was imported from, or the reimport is refused with `source_mismatch` and nothing is written; a download link is never read as the source. A `source_kind` passed replaces the stored kind (`other` becomes `skybits`), and the `source/<kind>` tag follows; what is left out is kept. The change is a revision of the root chunk, so the earlier provenance stays readable: `history` lists each revision's `provenance`, `get_version` returns it, and `diff` gives `from_provenance` and `to_provenance`.
- **A source that went away: `Document op=mark_source`.** `{id | document_id | path, status: present | removed | trashed}` records whether the source still holds the document, as `source_status` in its provenance, and while it is `removed` or `trashed` the document carries the tag `source/removed` (`present` removes it). A sync that finds an item removed marks the document instead of deleting it: its text, statements and history stay. It never touches a body, writes a revision of the root only when the status changes, and is refused on a document that was never imported (`not_imported`). A re-import keeps the status. Only an operator may call it, or a run of an agent granted `statement_methods` `rule` or `extractor` (the grant `maintain_statement` asks).
- **Imported text is document text, never a fact.** Each chunk body of an imported document is a memory row with origin `import`. A row is a fact when its origin is set and is **not** `import`, so imports are found by `Memory op=search` with `sources=documents` and never returned by the fact surfaces.

`find_duplicates` orders a pair by `source_updated_at` when both documents have it, then by `created_at`.

Since #2161 (`/loomcycle/rfcs/files-by-reference` D18); the source revision, update time, kind `skybits`, the re-import refresh and `mark_source` since #2458 (RFC GB).

## Getting a file out — PDF, Word, HTML, Markdown (RFC GR)

A document can be rendered as a file people open, send and print: PDF, Word (DOCX), OpenDocument (ODT), EPUB, HTML or Markdown. The file is a new rendering of the document as it stands, read with the caller's own access exactly as `export_md` reads it. Nothing in a body becomes markup, script or a field in the file; the one tag read is a bare `<br>`, a line break (how an extracted table cell keeps its paragraphs).

**Four ways to get one.**

- **In a run: `File op=render`.** `{op: render, document | doc_path | path, format, to?, chunk?, toc?, title_page?, page_size?, language?, provenance?, metadata?, style?, page_text?, photo?, scope?}`. The file goes to `volume:inbox:rendered/<title>.<format>`, or with `to` into a read-write volume of the run. The agent needs the Document tool (read is enough) and gets a reference, never the bytes; `keep`, `upload` and the bridges take the file on. Help topic `File/render`.
- **From the Web UI.** The document toolbar's **download** menu: PDF, Word (.docx), OpenDocument (.odt), E-book (.epub), HTML, Markdown (.md) and Canvas (.canvas). Markdown is the round-trippable export with metadata comments and Canvas the node/edge graph; the other five are rendered.
- **Over HTTP: `GET /v1/_document/export/{document_id}?format=pdf|docx|odt|epub|html|md`.** Optional `scope` (default `user`), `chunk`, `toc`, `title_page`, `page_size` (`a4` or `letter`), `language`, `provenance` (default true), `metadata` (`none` or `embed`), `style`, and the browse parameters `scope_id` and `tenant`. The file comes as an attachment named after the title, Unicode kept; Markdown of a document with pictures comes as a zip of the `.md` and its pictures. It is gated like `/v1/_document/asset/`: a document that is missing or not readable to the caller is the same 404. Errors: 400 `bad_request`, 404, 413 `too_large`, 422 `tool_refused` (nothing to render), 503 `unavailable` (no typesetter, no conversion worker) or `busy` (with `Retry-After`). A `style` that is missing, unreadable or not a valid style is a 400. The TS adapter's `exportDocument(id, format, opts)` returns `{blob, filename, mediaType, renderId}`.
- **From an MCP session, with no run: `file op=render`** without `run_id`. The source is `document` or `doc_path` in the caller's own scopes, and `to` is required: a file in a read-write dynamic volume of the caller's tenant (the volumes `keep` writes to). A member is refused an agent's scope, as the `document` tool refuses it. It takes `style` (a Path or a style object) and `page_text` as the run's op does.

**What each format holds.**

| Format | Written by | What it holds |
|---|---|---|
| `md` | pure Go | Clean Markdown, its pictures as files beside it (`<name>/img-N.<ext>`). |
| `html` | pure Go | One self-contained page: embedded style, pictures as data URLs, a strict Content-Security-Policy, no script. |
| `docx` | pure Go | Word's own heading styles, lists, tables, pictures, bookmarks, internal and external links, and the title, status, language and dates in its properties. No fields, macros or external parts but http, https and mailto links; the table of contents is a list of links. |
| `odt` | pure Go | The same content in LibreOffice's own styles (Title, Heading 1–6), the status as a user-defined property. No fields, scripts, events, forms or objects. A table inside a list item, which ODF does not allow, is one paragraph per row. |
| `epub` | pure Go | An EPUB 3 e-book: a title page, one page per top-level section, a contents list of every section, pictures inside it, one stylesheet, no script and no embedded font (the reader's own). |
| `pdf` | Typst, as a helper program | Page numbers; `toc` adds an outline with page numbers. Every text is a Typst string literal, never markup, and nothing is imported. |

The look: Noto Sans for text and headings, Noto Sans Mono for code; no title page unless `title_page`; a small Draft or Review label beside the title when the root's status says so. A link to a part of the same document becomes a link inside the file; a link to another document becomes its Web UI address when the server has `LOOMCYCLE_PUBLIC_URL` and the caller may read it, and plain text otherwise. Only http, https and mailto links are kept.

**Diagrams.** A Mermaid diagram (a ```` ```mermaid ```` block) is drawn as a picture when the server has a diagram renderer: merman, which the `loomcycle-worker` image carries. Every format but Markdown gets a PNG drawn at twice its size and shown at its own, so it stays sharp; the diagram's source is the picture's alt text, and Markdown keeps the source. The picture is checked before any writer sees it: a PNG that decodes whole, at most 8 MiB and 4096 px a side. A diagram the renderer cannot draw, or past the first 200 in a render, stays a code block and the render goes on. Each diagram may take 10 seconds and all of them 2 minutes; after two run out of time the rest stay code. The report counts `diagrams_drawn` and `diagrams_left_as_code` and says when the server has no renderer. The pictures are part of what a render is made of, so the render log reuses a file only when its diagrams were drawn the same.

**House styles (`style`).** A tenant can give its files one look: a style is a Document in the tenant's tree whose root holds the style's JSON (or one fenced json block of it) and whose first picture is the logo above the title. `style: <path>` picks one, `style: none` the built-in look; without either, `/render/styles/default` is used when it exists. In a run and on the MCP `file` tool, `style` may also be the style JSON itself as an object, held to the same keys and ranges: it needs no document, so it works on a server without SQL Memory, and it has no logo (the export route takes a Path only). Keys, all but `loomcycle_style` optional: `font` (by the look: `sans` or `serif` for Noto Sans or Noto Serif, `inter`, and `calibri`, `arial` or `times`, which a PDF sets in their metric-compatible free twins Carlito, Liberation Sans and Liberation Serif while Word and ODT name the real font; code stays Noto Sans Mono), `heading_font` (the same values, for section headings), `size` (8–14 pt), `heading_scale` (0.8–1.5), `colors.text`, `colors.heading`, `colors.link` (`#rrggbb`), `page.size` (`a4` or `letter`; the call's `page_size` wins) and `page.margin_mm` (10–50), `header` and `footer` (one line of at most 120 characters, or three slots `{left, center, right}`), `page_numbers` (default true), `logo_width_mm` (10–80), `photo` (`{place: left|right|above, width_mm: 15–60, shape: square|circle}`: a picture beside the title block — the title, its meta line and the text before the first heading — as a float in HTML and EPUB, an anchored square-wrapped picture in Word (never a table), a paragraph-anchored frame in ODT and a two-column grid in a PDF, or above the title; Word and ODT draw a circle as a square; the picture is the call's `photo`, a PNG or JPEG of at most 5 MiB in the run's inbox, else the document's first picture before its first heading, taken out of the text), and `headings` — the look of levels `h1`–`h4` (`h1` a top-level section, Word's Heading 1; in a Markdown file `##`), each `{rule, uppercase, weight}`: a line under the heading in its colour, capitals as a display property (Word's `caps`, ODT's and CSS's text transform, so the file's text keeps its case; a PDF draws the capitals), and `regular`, `semibold` (bold in Word) or `bold`. PDF, Word and ODT print the header and footer on every page, the footer ending with the page number unless a line shows `{page}`; HTML and EPUB put them at the top and bottom of the page. A line may hold `{page}`, `{pages}`, `{title}` and `{date}` (`{{` and `}}` print a brace; any other `{name}` refuses the render). `{page}` and `{pages}` are the format's own counters — Typst's page counter, Word's `PAGE` and `NUMPAGES` fields (the only fields loomcycle writes, from the placeholder, never from text), ODT's page-number and page-count — and HTML and EPUB, which have no pages, drop a counter with the text after the separator that leads up to it (`Ann Lee · Page {page} of {pages}` prints `Ann Lee`). `{date}` prints the call's `page_text.date`, else the render day (`YYYY-MM-DD`). **`page_text`** on the call (`{header?, footer?, date?}`, the same shapes) replaces the style's lines for one render, with or without a style, so a shared style can carry a per-person name; it is printed, never kept. A style is data: its lines are written as text, its values checked against their ranges. An unknown key or a value out of range refuses the render naming the key, the default included: a style never falls back. A style the caller may not read is refused like one that is not there; in a run the read passes the Document grant and hooks as `export_md` would. Markdown is not styled, and the render report says so. The style's id and revision (an inline style's hash) and the page text are part of what a render is made of, so a changed style or line is never served from the render log; the render day counts only when a line shows `{date}`. Help topic `File/render`.

**Embedding loomcycle's record (`metadata: embed`).** Off by default, so a file people send carries no ids. With `embed` the file also carries loomcycle's record of the document: its id, scope and title, each rendered chunk's id, anchor, parent, type, status, tags and fields, and the relations whose two ends are both in the file. It never carries the import provenance, a body (the file's text is the body) or a relation that leaves the rendered part. Each format keeps it in its own place:

- Word: a custom XML part;
- ODT: `loomcycle.json` in the package;
- EPUB: `META-INF/loomcycle.json`;
- HTML: `data-loom-chunk` on each section and a hidden `<pre id="loomcycle-metadata">`;
- PDF: an attached `loomcycle.json`;
- Markdown: `export_md`'s own `<!-- loom: -->` comments and `loom-edges` trailer.

A record over 8 MiB refuses the render. It is refused with a Markdown file as the source, which has no document to record.

**Bringing it back.** A Word, ODT, HTML or PDF file rendered with `embed` can be edited (in Word or LibreOffice) and imported back:

1. `File op=extract` finds the record and says so in `rendered_from`: `document_id`, `scope`, `title`, and `headings_matched`, how many of its headings it tied to the document's parts through the bookmarks or section ids the renderer wrote. A PDF names no heading's part.
2. `File op=import` with `reimport: true` and `document` naming that document re-imports onto it, in its scope, as a new edition. Each tied heading is matched to its part by id first, so a section renamed and edited supersedes its part, keeping its links, rather than closing it beside a new one; the rest is matched by anchor and text as any reimport is.
3. Without `reimport`, the file becomes a new document whose provenance records `rendered_from`.

The record is part of someone's file, as untrusted as its text: it only confirms a target. The caller names the document, a file whose record names another is refused, the Document tool's write check and hooks apply to the named document, and `headings`, or a scope other than the document's, is refused with it.

**Where it runs.** On the conversion workers when the server has them ([`WORKERS.md`](WORKERS.md)), else in the runtime's own process. Markdown, HTML, Word, ODT and EPUB need nothing installed. ODT and EPUB go only to a worker that writes them: with only older workers attached, such a render is refused at once, asking for the workers to be updated. A PDF needs Typst: the `loomcycle-worker` image carries a pinned release, the Noto Sans, Sans Mono and Serif fonts, a house style's Inter, Carlito and Liberation Sans and Serif, and merman for diagrams; a worker takes PDF renders when `typst` is on its `PATH` or `LOOMCYCLE_WORKER_WRITE_COMMAND` names another typesetter, and draws diagrams when `merman-cli` is on its `PATH` or `LOOMCYCLE_WORKER_MERMAID_COMMAND` names another renderer. In process, and for local workers, `typst` and `merman-cli` are run from the `PATH`. Without Typst, a PDF render answers that the server cannot write PDF; the other formats still work. Without merman, diagrams stay code.

**Limits.** Per render: 20 000 sections, 32 MiB of text, 2 000 pictures of at most 8 MiB each and 192 MiB together. The file is at most 64 MiB, a PDF at most 2 000 pages. A render may take 2 minutes, a PDF 5. Past a limit, render a part of the document with `chunk`.

**The render log.** Every render of a document is a row of its scope's `document_renders`: a hash of what it was made of, the format and options, the output's sha256 and size, where it went (a volume reference, the inbox, or `download`) and who rendered it (the run, or the person). Never content. `get_document` shows the newest render per format, and `history` with `include: ["renders"]` lists them. A render into a volume is reused while an earlier one of the same content and options is still unchanged there. The log is deleted with its document and travels with `move_documents`. A person's download is also audited (`document_exported`, with format, scope and size), and the file is not served when that record cannot be written. Erasing a subject clears its name from the render log of the tenant's other scopes; the user's own scope goes with the user.

**Sync bindings and erasure (RFC IC).** A binding made with `set_remote` records the subject its syncs act as. Erasing that subject keeps the bindings of the tenant's other scopes and clears the subject's name and token handles from them (the report and the result count them as `document_sync_binding_subjects`); with access control on, such a binding refuses to sync until the document is bound again. What earlier syncs pushed to an outside copy is not touched. The user's own scope goes with the user.

Since #2658 (Markdown, HTML), #2659 (Word), #2663 (PDF), #2670 (downloads), #2706 (ODT, EPUB), #2715 (embedded record), #2724 (bringing it back), #2734 (house styles), #2740 (diagrams) — `/loomcycle/rfcs/document-rendering`; RFC HB P1 (styles and page text on the call), P2 (heading looks), P3 (fonts) and P4 (the photo) — `/loomcycle/rfcs/render-styles-per-call`.

## Classification — classify, accept_classification and memory.classifier

`Document op=classify` says what a document is, from the tenant's confirmed ontology. It runs up to three steps and reports each in `steps`:

1. **Rules (no model).** Each document class's own `@title_pattern` against the title, the import source title and the first section titles (a class with only an `@identifier_pattern`, against the title). A match on the title or the source title outranks one on a section title: sections count only when the titles match no class. The pattern's named groups fill the class's identity fields, so its work key. An issuer is an Instances entry whose name or `@alt` label appears as a whole phrase.
2. **Neighbourhood vote (no model).** The documents most like this one's first section (`related`) in the same Path folder that you may read and that already carry a class: how many agree on a class, and which concepts at least half of them share. Needs an embedder.
3. **Model (`memory.classifier`)** — only when the first two leave the class open. A decision model first; a chat model when there is none or the decision model is unsure. Its answer is always a proposal. When the class is settled (by rule, vote or a type set by hand) but no concepts are, the model is asked about the concepts alone; that step names no class. One call names at most 20 concepts; a larger vocabulary is asked down its scheme tree as a step of its own (the top-level concepts, then the children of each one said yes, at most 12 calls), and the answer is the most specific yes on each branch.

**What is written.** Exactly one class matching by rule is applied: the root's type, the identity fields, and `issued_by` to the one named adopted instance. Everything else — an ambiguous match, the vote's or the model's class, every concept — is a proposal, kept in the root's `classification` field and, in the tenant scope, filed as proposed statements (`subject`, `classified_as`, `issued_by`). Outside the tenant scope a proposed concept waits as its tag. A type set by hand is never replaced; `write: "report"` writes nothing. `accept_classification` is the operator's ruling (refused inside a run); it re-checks everything the pending record names, because any writer of the document can edit those fields.

**Not knowledge: `SourceStub` and `SyncReport`.** A document sync writes two kinds of document that are not knowledge: a `SourceStub` stands in for a source item it could not import as text (a title, provenance and a reason, no body), and a `SyncReport` is a run report. `classify` returns `result: "skipped"` with a `reason` for a document whose root type is either one (the match ignores case), writing nothing and asking no model. The knowledge-base agents skip them too: kb/linker runs no layer on one (a drain acks its message as `skipped`), and kb/judge gives no verdict on a proposal with either end in one. The list is fixed in the runtime, so it holds whether or not the tenant's ontology declares the types. Since #2459.

**Citation grammars.** A class's `@citation_grammar` may name several grammars (`@citation_grammar nbu-resolution, law-ua`): `extract_citations` applies each, and where two match the same text the earlier match wins, then the order named. Use one per kind of citation, since a grammar has one `resolve:` line. `@anchor_grammar` takes one name.

**`memory.classifier`** — shaped like `memory.reranker`, no default model:

```yaml
memory:
  classifier:
    decision: { provider: ollama-local, model: nimble }       # asked first: a choice over the classes, a yes/no per concept
    chat:     { provider: ollama-local, model: local-medium, effort: low }   # fallback; must quote the document
    min_probability: 0.6   # the decision model's top class must reach this ...
    min_margin: 0.2        # ... and lead the runner-up by this, or the chat model is asked
```

- `decision` needs an Ollama provider (it is asked through the decision driver, as a `kind: decision` reranker is); `effort` and `context_tokens` do not apply to it.
- `chat` takes `effort`, `context_tokens` and `timeout_ms` like a listwise reranker. Its reply must name a class and concepts from the lists offered and quote the document verbatim; otherwise the verdict is dropped. It may answer up to 1024 tokens (a rerank, 256).
- Either alone is valid. With neither, classify asks no model and reports the document `unclassified` with the reason.
- Calls take the decision / chat lane of their provider and are charged to the classifying run under the usage purpose `classify`.
- The thresholds are provisional: they are to be set from a measurement against a labelled corpus.

**Concept ranking fallback — `concept_fallback`** (off by default). A decision model's yes-probabilities are uncalibrated and run low on broad topics, so a document can reach `min_probability` on no concept at all, and a scheme asked level by level then never gets past the top level. With the fallback on, an answer (one set of yes/no questions about sibling concepts asked together; with more than 20 siblings, each batch of 20) in which no concept reaches `min_probability` takes its single best concept, when that concept's probability is at least the fallback's `min_probability` and it leads the runner-up by at least `min_margin`. A tie is never taken, an answer that already has a concept above `min_probability` gets nothing added, and an answer yields at most one pick. It applies to every answer, including each level of the level-by-level walk, and the walk descends into a fallback pick (its children face the normal threshold first, then the fallback).

```yaml
memory:
  classifier:
    decision: { provider: ollama-local, model: nimble }
    min_probability: 0.6
    concept_fallback:
      min_probability: 0.3   # the leader's floor: above 0, at most memory.classifier.min_probability
      min_margin: 0.1        # its least lead over the runner-up, 0–1 (0 still needs a strict lead)
```

A pick is a proposal like any other concept. The classify answer marks it `fallback: true` and its statement carries `attributes.concept_fallback: true` (set by the runtime only: a writer that names it is refused), so the judge, a review policy and the operator can tell it apart; `classified_by` stays `model`, so a policy rule on `classified_by: rules` never accepts one. Decision model only: the block needs a `decision` model at load, and the chat model is unchanged. A bad block (a floor of 0 or below, a floor above `min_probability`, a margin outside 0–1) fails the load. Since #2487.

**Revising the ontology.** The tenant ontology is created at `/memory/ontology`, but the runtime knows it by its document id, recorded when it is created or first found there: renaming it keeps it the ontology, and another document put at that name is an ordinary document. Every tenant ontology still known only by its name is recorded at boot. Revise the confirmed ontology document in place (edit its sections). Replacing it with a new document gives every concept a new chunk: the statements already filed still point at the old concepts, and the next classify files duplicates against the new ones.

### File-plan policy — `effective_policy` (reported, not enforced)

A concept of the ontology's Schemes section may declare `@retention <period>` (`90d`, `6w`, `18mo`, `10y`) and `@acl <group>`. Nothing enforces them yet: the runtime works out what they come to and reports it, so an operator can see the policy before any later phase acts on it. Every answer says `enforced: false`.

- **One concept.** Its retention is its own `@retention`, else the nearest broader concept's. Its groups are every `@acl` from the top of the scheme down to it, so a narrower concept only adds groups.
- **A document's concepts.** In the tenant scope, the concepts its root has an accepted `subject` (or narrower, such as `primary_topic`) or `classified_as` statement to; a proposed statement changes nothing. In a `user` or `agent` scope, the concepts whose tag the root or the document carries.
- **Several concepts.** The longest retention, and every group: a reader would have to be in all of them.
- **What contributes nothing.** A draft ontology sets no policy. A concept still proposed, a period that does not parse and a group the tenant does not have (stored or config-declared) are left out and listed as issues — an unknown group is never read as "deny everyone".

`describe_ontology` adds `effective_retention` (with `inherited_retention` and `retention_from`) and `effective_groups` to each concept, and a `policy` block `{enforced, note, open_mode?, issues?}`. `Document op=effective_policy {document_id}` answers for one document: its concepts, the governing retention and the concept it comes from, the required groups and the issues. It asks read on the document, as `get_document` does, and shows concepts only to a caller who may read the ontology. Where no member of the tenant is in every required group it warns — checked only for a caller who may see those groups' members, otherwise it says the check was not made. With no access-control rules on the caller (open mode) it says groups would not limit access there.

### Merging two subjects

Two tenant subjects that name one entity — `person:ada-king` and `person:ada-lovelace`, adopted from two proposals — split what the tenant knows about it. An operator merges the one that goes (the duplicate) into the one that stays (the survivor): `POST /v1/_ontology/subjects/merge` with `{"duplicate": …, "survivor": …}`, each a subject's document id or natural key. The same merge is the gRPC `MergeSubjects` RPC, the MCP `ontology` tool (`op: merge_subjects`), `mergeSubjects()` in `@loomcycle/client`, `merge_subjects()` in the Python client, and "Merge this subject into another…" on a tenant document's page in the Web UI. It is not a Document tool op: which subject survives is an operator's decision.

In one transaction:
- the duplicate's chunks (its facts) move under the survivor's root, with their natural keys;
- every live statement with an end at the duplicate's root is copied with the survivor in its place, keeping its kind, status, method, confidence, validity, ruling and evidence, with `attributes.revision_of` naming the original, and the original is expired with `judge_reason: merged`. A statement between the two subjects, or one the survivor already holds, is only expired. One whose other end the operator may not `link` is left on the duplicate (`statements_left`), as is one whose match on the survivor was retired; the links agent's pass re-points what remains;
- the duplicate's root keeps its natural key and its path and records where the subject went: `fields.merged_into` (the survivor's document id) and status `merged`. A reference to the old key from another scope still finds it;
- a user the duplicate is bound to ([below](#binding-a-subject-to-a-user)) is bound to the survivor instead, which now holds that person's facts. If the survivor is bound to a different user, the merge is refused before anything is written (`principal_conflict`): a subject names one person, so clear one of the two bindings first if they really are one. The binding moves before the transaction, as `merged_into` is written, and a failed transaction puts both bindings back.

Then `merged` goes to the tenant's `memory/subjects` channel with `surviving_key` and `surviving_document_id`, for the knowledge-base bundle's `kb/linker` drain. As for `documents/ingested`, it is not published when the operator's access-control rules hide part of the tenant's documents from reading; the response's `not_announced` says so. The response also reports `facts_moved`, `statements_repointed`, `statements_retired` and `statements_left`.

A merge across types is allowed; the survivor's type stands. It is refused, changing nothing, for the same subject twice (`same_subject`), a document whose root is not a subject (`not_a_subject`), a reference that names no subject of the tenant scope — a subject of another scope among them (`subject_not_in_scope`), a subject already merged on either side (`already_merged`), and two subjects bound to different users (`principal_conflict`). It is for an admin (any tenant, with `?tenant=`) or a tenant operator in its own tenant, holding `write` on both documents (`forbidden` otherwise); a member token is refused on every transport. Nothing is deleted, and no call undoes a merge.

### Binding a subject to a user

A tenant subject can stand for a user of the tenant: `person:ada-lovelace` is the account `u-ada`. The binding is the subject root's `fields.principal`, and it is what lets erasing that user find the subject. An operator sets it with `POST /v1/_ontology/subjects/principal` and `{"subject": …, "principal": …}`, the subject named by document id, root chunk id or natural key and the user by subject id; `"principal": ""` clears it. The same call is the gRPC `BindSubjectPrincipal` RPC, the MCP `ontology` tool (`op: bind_principal`, where `principal` must be passed, so a dropped argument cannot clear a binding), `bindSubjectPrincipal()` in `@loomcycle/client`, `bind_subject_principal()` in the Python client, and "Bind to a user…" / "Clear binding" on a tenant document's page in the Web UI, which also shows the current binding. The response is `{tenant, document_id, root_chunk_id, natural_key, path, principal, previous, changed}`; `changed` is false when the binding was already as asked.

- **The user must be registered in the tenant**: a row in its users table, in any status. A pending user (awaiting approval) and a disabled one (on the way to erasure) count. A config-declared principal with no user row, a subject that only ever ran, and another tenant's user do not (`principal_not_found`). Register the user first (`POST /v1/_users`) to bind one.
- **One user per subject, one subject per user.** Binding a bound subject to someone else is refused until its binding is cleared, and binding a user already bound to another subject is refused, naming that subject (`binding_conflict`).
- **Only an operator binds**: an admin (any tenant, with `?tenant=`) or a tenant operator in its own tenant, holding `write` on the subject's document (`forbidden` otherwise). A member token is refused on every transport. An agent cannot set, change or clear the field on any chunk through the Document or Memory tools (`principal_binding_operator_only`); a write that leaves the field out keeps the stored binding.
- Other refusals: `subject_not_found`, `not_a_subject` (a document whose root carries no natural key), `invalid_request` (no subject), `unavailable` (no SQL Memory, or another binding in the scope is being written; retry).

**What an erasure does with it.** `GET /v1/_erasure?subject=<user>` (and its gRPC and MCP twins) lists the tenant subjects bound to that user in `bound_subjects`, each `{document_id, natural_key, path}`, and counts them in `tier2_uncovered` as `subject_bindings`. A subject whose document the operator's access-control rules hide from reading is counted in `bound_subjects_withheld` and never named. A live `POST /v1/_erasure` clears each binding, so no row keeps the erased id, and keeps the subjects: deleting one would delete every statement and fact the tenant holds about that entity, which is the operator's call (`delete_document` with `purge: true`, which removes it at once and announces `removed`; without `purge` it stays restorable for the retention window). `retained.bound_subjects` says so, counting and never naming them, because the retained entries are copied into the audit record. After every other plane, `erased` goes to the tenant's `memory/subjects` channel for each subject; it names the subject and never the user. It is withheld, with the reason in `not_announced`, when the operator's rules hide part of the tenant's documents from reading.

**Ontology releases.** Before it clears the bindings, the erasure redacts the person from the tenant's [ontology releases](#releases-rename-jobs-and-rollback-rfc-gq). Every release entry of a bound subject's ontology instance (matched by the registry key the instance recorded, or its chunk id) loses its name, text and fields. A release plan summary that names the person has each name replaced with `[erased]`. Both are counted in the report and the dry run as tier 2 `ontology_release_entries` and `ontology_release_summaries`. If the copies cannot be read or redacted, the bindings stay and the report says to run the erasure again. The instance entry in the ontology in force is not edited: `retained.ontology_releases` names what is left (that entry, and other entries that name the subject), so an operator retires or deletes it with a plan; otherwise the next release copies it again.

**Document releases.** In the same step the erasure redacts the bound subjects' documents from the [document releases](#document-releases-rfc-ib) of the tenant scope and every agent scope of the tenant (`take_release`; a user scope's releases go with the erased user's scope). Each recorded row of those documents is matched by document id. The document's row and its chunks' rows keep their place in the release, titled `[erased]`, with nothing else; its tags, chunk types and Path names are removed from the release. A recorded body or image goes when no other recorded row uses it, so text another document shares stays. A recorded statement with an end in those documents keeps its ends and kind only; one between other chunks keeps its row and loses the evidence quotes taken from them, and an outside end's recorded title becomes `[erased]`. Each release changed is marked `redacted` and keeps the content version it recorded. The rows are counted in the report and the dry run as tier 2 `document_release_rows`, and `retained.document_releases` says what is left. If the releases cannot be read or redacted, the bindings stay and the report says to run the erasure again. Not reached: the subjects' live documents, which the erasure keeps; evidence citing a subject by natural key from another scope; and a release taken after the erasure, which records the live documents again.

## Writing the tenant ontology

The tenant ontology is one Document in the tenant scope that says what the tenant's documents and memory are made of: its document classes and entity types, the relation kinds statements may use, the concept schemes documents are classified by, the real organisations and posts it knows, and its review policy. Every reader in the runtime parses the same document, so this section is the reference for writing it. `Context op=help topic=Document/describe_ontology` has the grammar-line format and the review-rule format in full.

**Where it lives and who writes it.** It is created at `/memory/ontology` from a template the first time it is needed, and is known by its document id after that (see *Revising the ontology* above). An operator (an admin, or a tenant operator in its own tenant) edits it like any document. A member or an agent only proposes: `propose_entity` adds a chunk with status `proposed`, and a `proposed` or `rejected` chunk is not in force and is never read as a section.

**Draft and confirmed.** The document's status is the gate. Only `confirmed` puts it in force; any other status is a draft, and a draft governs nothing: agents get the standard entity types alone (`person`, `object`, `location`, `event`, `organization`, `preference`, `fact`) and the standard `Document` class, `classify` classifies nothing, no relation vocabulary or review policy applies, and `describe_ontology` describes the standard classes only. Flip it with `POST /v1/_ontology` `{"status": "confirmed"}` (or `"draft"`), or on the Web UI's Ontology page. A confirm also gives every scheme concept its tag and adopts the Instances section's entries as subjects. The ontology's version (stamped on the facts and statements written under it) is the root chunk's revision.

**Revise in place.** Edit the confirmed document's chunks. Do not import a new ontology document to replace it: a new document re-ids every concept and instance, the statements already filed keep pointing at the old chunks, and the next `classify` files duplicates against the new ones.

### Sections and their shape

The document's title is the root chunk. Each heading under it (a `##` in Markdown) is a **section** when its **first** directive is `@section <kind>`, with kind `classes`, `relations`, `schemes`, `instances`, `review` or `measures` (case-insensitive). Everything nested under a section means what the section says. A heading with no `@section` line is a class, which is how an ontology written before sections reads: a flat list of entity types still works unchanged. A second section of one kind, or an unknown kind, is read as a class and reported as an issue.

**Directive syntax.** A directive is a line `@name value`, or a bullet ``- `@name` value — note``. The name is case-insensitive; the value keeps its case and spacing. On a bare line the value is the whole rest of the line, so never put a note after a pattern. A bare line inside a ```` ``` ```` fence or indented four spaces is an example and is not read; a bullet directive is read even inside a fence. The first prose line of an entry (not a directive, bullet or heading) is its `meaning`.

**Classes** (`@section classes`). Each heading is a class; a nested heading is a subclass, which inherits its parent's fields and directives. Classes nest at most four levels: deeper headings are flattened to the cap, with a note.
- A class named `Document` directly under the section, and everything beneath it, are **document classes**: they say what a document is (its root chunk's `type`) and never reach the extraction prompt. Every other class is an **entity type**, listed to the memory extractor. A class named like a standard type replaces it; `preference` and `fact` always stay top-level.
- A field is a bullet: ``- `name` <type> [@required] [@unique] [@identity] — note``. Types: `text`, `number`, `date`, `enum(a, b)`, `concept(<scheme>)`, `ref(<Class>)`, `anchor`; a bullet whose first word is not a type is a `text` field. `@required` and a value of the wrong type are warnings on the write, never a refusal. `@unique` is parsed and shown, not enforced. `@identity` makes the field part of the natural key (see the table).
- A heading `grammar:<name>` inside the section is an anchor or citation **grammar** (`pattern:`, `resolve:`, `scope:`, `anchor:` lines), not a class; see [Editions](#editions). A broken grammar is disabled and reported; the class naming it stays in force.

**Relations** (`@section relations`). Each heading is a relation kind; a nested heading is a sub-kind, so a filter or walk for the parent includes it. Names read best as `lower_snake_case` (advisory; a kind is stored exactly as written). Declaring the section, even empty, switches the vocabulary on: the runtime's reserved kinds (`about`, `supersedes`, `references`, `mentions`, `derived_from`, `supported_by`), the standard seed kinds (`cites`, `based_on`, `amends`, `implements`, `related`, …) and the tenant's own. A tenant entry named like a seed kind replaces it (a top-level one keeps the seed's parent); one named like a reserved kind only groups the sub-kinds under it, its directives ignored. Only the tenant's own kinds (declared, or adopted on the Ontology page) are listed in the extraction prompt. Once the section is in force, a person's `link_chunks` that breaks it is refused (`kind_not_declared`, `domain_range_violation`, `characteristic_violation`, `qualifier_violation`); every other writer's statement is filed with `ontology_valid: false` and `warnings`.

**Schemes** (`@section schemes`). Each heading is a concept scheme (topics, a priority ranking, a file plan); each heading under a scheme is a concept, and a nested concept is narrower than its parent. Concepts inherit nothing and carry no fields (a field bullet is reported). Confirming gives each concept the tag `<scheme>/<path>`: each segment lowercased with its words joined by `-`, and a `/` in a title read as a space, e.g. `topics/security/access-control`. A document is classified under a concept by carrying its tag (or, in the tenant scope, by a `subject` statement), and `concept` / `concept_prefix` on `search` and `related` find it. A scheme's header (`@domain`, `@projects`, `@origin`, `@source`, `@version`) and a concept's `@focus` are in the directive table. A scheme may keep its concepts in a separate **scheme document** named by `@document <document id>`; see "Scheme documents (RFC GM P1.5)".
- **Depth.** Concepts nest up to eight levels below their scheme; a deeper one is flattened onto level eight and the scheme reports an issue. Markdown has six heading levels and the title, the section and the scheme use three of them, so one Markdown document holds three concept levels. Make deeper concepts with `create_chunk` or `move_chunk`, or with `import_md` under a parent chunk (`document_id` and `parent_id`). `export_md` writes every level below the sixth as `######`, so re-importing that export flattens them.

**Instances** (`@section instances`). Each heading is one real thing: an organisation, a unit, a post. `@a <class>` says what it is, and the class must be in force, or the instance is reported and never adopted. A nested heading is another instance, related to its parent by the parent's `@nesting` kind. Any directive that is not an instance directive or another section's is read as a relation kind: `@reports_to Head of Security` declares a `reports_to` statement to the instance titled `Head of Security`, and whether the kind is in force is checked when the statement is written. So a misspelt directive here becomes a relation of a kind nobody declared. Confirming adopts each instance as a tenant subject; renaming one keeps its identity, removing one never deletes the subject. Field bullets are reported and ignored.

**Review** (`@section review`). Each list item is one rule (`accept`, `reject`, `judge`, `human`), plus optional `judge_floor: <0..1>` and `judge_audit: <0..1>` lines; see [review policies](#review-policies). Fail closed: one unreadable rule, or a chunk nested under the section, leaves the whole policy unapplied.

**Measures** (`@section measures`). Each heading is one declared measure: a number taken on a scheme's nodes per period from its members' factors. Its directives are in "Measures (RFC GM P8)". Any issue in a measure, a chunk nested under it included, takes that measure alone out of force; the rest of the section and the ontology stay in force.

### Directive reference

Every directive this build reads. *Inherited* means a subclass takes its nearest ancestor's value when it declares none. An unknown directive, or one used in the wrong section, is reported in that entry's `issues` and ignored; the entry itself stays in force. The exception is a measure: there an unknown directive takes the measure out of force (see "Measures (RFC GM P8)", which lists the measure directives).

| Directive | Goes on | Value | Inherited | What reads it | Misuse |
|---|---|---|---|---|---|
| `@section` | a top-level heading, as its first directive | `classes` · `relations` · `schemes` · `instances` · `review` · `measures` | — | the ontology reader | unknown kind or a second section of one kind: read as a class, issue |
| `@version` | the root | any | — | nothing (informational; the version in force is the root chunk's revision) | — |
| `@memory_scope` | an entity type | `user` · `tenant` | yes | the memory writer: where facts about things of this type are stored | another value: the type stays in force but places nothing, issue |
| `@identity` (bare) | a class | none | yes | the title is the natural key, when no field is marked `@identity`; a second chunk with the same key is refused (`identity_collision`) | — |
| `@identifier_pattern` | a document class | RE2 pattern (≤ 512 chars), named groups | yes | `classify`: a class with no `@title_pattern` of its own is matched on the title by it; its groups fill the identity fields | does not compile: ignored, issue |
| `@title_pattern` | a document class | RE2 pattern, named groups | reported as inherited, but `classify` matches a class only on its own | `classify`: matched against the title, the import's source title, then the first section titles; groups fill fields | does not compile: ignored, issue |
| `@anchor_grammar` | a document class | one grammar name | yes | imports and re-imports (`import_md reimport`, `resolve_anchor`): how parts are keyed | names an undeclared or disabled grammar: the operation that needs it reports the grammar as not declared or disabled |
| `@citation_grammar` | a document class | grammar names, comma- or space-separated | yes | `extract_citations` and the links agent | same; a grammar with no `pattern:` line finds no citations, reported |
| `@definitions` | a document class | RE2 pattern over chunk titles | yes | `get_chunk` / `query_chunks` mark the matching chunk and everything under it `definitional: true`; the links agent reads a link from there as "defines" | does not compile: ignored, issue |
| `@boilerplate` | a document class | RE2 pattern over paragraphs; one per line, joined as alternatives | yes | `get_chunk` reports the matching paragraphs (`boilerplate` spans); the links agent draws no relation from them | a line that does not compile is dropped, issue; the rest stand |
| `@exclude` | a class | comma-separated names | yes | nothing yet: parsed and reported (`directives.exclude`) | — |
| `@renamed_from` | a class or a relation kind | the old name | no | on a kind: a hand-written link of the old kind is refused with a hint to the new name, and the links agent maps the old name; on a class: a type written under the old name reads as the class, and a class rename writes this line itself (see "Rename jobs") | — |
| `@norm` | a document class | none (a note after `—` is allowed) | yes: a subclass of a norm is a norm | `describe_ontology` `norm_classes`; the links agent compares documents against the norms' documents by default | a value: ignored, issue; on an entity type: ignored, issue |
| `@annotate` | a document class | slots separated by `;`; several lines are joined | yes | the annotation pass: what each brief and abstract states (the root field `annotation_language` sets one language for all) | empty: ignored, issue |
| `@inverse` | a relation kind | a kind name | — | `describe_ontology` and the extraction prompt: how the link reads from the other end; a person's link written with the inverse name is refused (`kind_not_declared`) with a hint to link the other way | with `@symmetric`: ignored, issue |
| `@domain` · `@range` | a relation kind | class names separated by `\|` or `,`; also `entity`, `concept` | — | the relation gate: each end's type must be a listed class or a subclass of one | violated: a person's link refused, others `ontology_valid: false` |
| `@symmetric` · `@asymmetric` | a relation kind | none | — | `@asymmetric`: the gate refuses the reverse of a live statement; `@symmetric`: the kind is its own inverse | both: neither applies, issue |
| `@irreflexive` | a relation kind | none | — | the gate: a chunk cannot relate to itself | violated: as `@domain` |
| `@functional` | a relation kind | none | — | the gate: one live target per source | violated: as `@domain` |
| `@transitive` · `@transitive_within <qualifier>` | a relation kind | none · a declared qualifier | — | reported; nothing infers along them yet | `@transitive_within` naming no declared qualifier: ignored, issue |
| `@qualifiers` | a relation kind | `name(v1\|v2), other` | — | the gate checks a statement's `attributes` against them; listed in the prompt | an undeclared attribute or value: as `@domain` |
| `@discriminator` | a relation kind | one declared qualifier | — | two statements of one pair differing in it are two statements | naming no declared qualifier: ignored, issue |
| `@dated` | a relation kind | none | — | reported (give its statements `valid_at`); the Ontology page counts undated ones | — |
| `@walk` | a relation kind | none | — | the kinds `graph_recall` (`walk: declared`) and `search` `expand` follow by default | — |
| `@auto_assert` | a relation kind | none | — | without a Review section: `accept kind:<kind> method:rule:* when quotes:resolved` | with a Review section: does not apply, issue |
| `@render` | a scheme | none | — | lists the scheme's concepts in the extraction prompt | — |
| `@ordered` | a scheme | none | — | a concept's position is its `rank` | — |
| `@document` | a scheme | a document id (never a Path) | — | the scheme's concepts live in that scheme document, which is then guarded like the ontology (see "Scheme documents (RFC GM P1.5)") | a Path value or an invalid target: not followed, issue; on a proposal: never followed |
| `@domain` | a scheme | one line of text | — | reported (`schemes[].domain`): the knowledge domain the taxonomy covers | given twice: the last applies, issue |
| `@projects` | a scheme | class names separated by `,` (repeatable) | — | reported (`schemes[].projects`): the classes whose things the scheme arranges — document, entity or fact classes, subclasses included; without it, every document class | a class that does not exist: ignored, issue |
| `@origin` | a scheme | `adopted` · `declared` · `generated` | — | reported: a published scheme taken over, one the tenant wrote, or one generated from the corpus | another value: ignored, issue |
| `@source` · `@version` | a scheme | text or a URL · text | — | reported: an adopted scheme's provenance | on a scheme whose `@origin` is `declared` or `generated`: issue |
| `@notation` | a concept | one word | no | shown with the concept in the prompt and `describe_ontology` | — |
| `@alt` | a concept, an instance or a class | a name (one per line) | no | concepts: shown in the prompt; instances: `classify` names an issuer by its name or any `@alt`; classes: what people call a document of the class, reported by `describe_ontology` as the class's own `alt` (not inherited); `kb/ask` lists a kind by them | empty: ignored, issue |
| `@exact_match` | a concept | a concept in another scheme | no | reported | — |
| `@focus` | a concept | a class or instance name (the whole line) | no | confirming the ontology writes a `focus` statement (method `ontology`) from the concept's chunk to the class's entry, or to the subject an instance was adopted as; removing or changing it retires the statement; a live `focus` statement someone else wrote for the same pair is kept and stands for it (`scheme_focus.kept`) | names no class or instance: ignored, issue; names both: the instance is used, issue |
| `@retention` | a concept (a file plan) | `90d`, `6w`, `18mo`, `10y` or a Go duration | no | reported on the Ontology page and in `describe_ontology`; **not enforced** | not a duration: ignored, issue |
| `@acl` | a concept (a file plan) | one word | no | reported; **not enforced** | — |
| `@a` | an instance | a class in force | — | adoption: the subject's type | missing or undeclared: not adopted, issue |
| `@nesting` | an instance | a relation kind | — | the statement each child instance has to this one | — |
| `@<kind> <instance>` | an instance | another instance's title | — | adoption writes that statement | empty value: ignored, issue; `projects`, `origin`, `source` or `focus` as the kind: not an instance directive, issue |

No resolver applies `@retention` or `@acl` today: they are carried as data on the concept and shown, and nothing deletes, keeps or restricts a document because of them. The confirm response reports the `@focus` work as `scheme_focus` `{concepts, stale, written, retired, kept, errors}`, and `GET /v1/_ontology` lists what a confirm would write or retire as `scheme_focus_stale`.

### Scheme documents (RFC GM P1.5)

A large scheme can keep its concepts in a document of its own. The scheme entry in the ontology names it with `@document <document id>`. Give a recorded document id, never a Path; a Path value is reported and ignored.

**Making one.** `POST /v1/_ontology/schemes/document` with `{"scheme": "<name>"}` creates an empty document in the tenant scope and writes `@document <its id>` into the scheme's entry, so no id is copied by hand. `title` defaults to `<scheme> concepts`, `path` to the ontology's Path name plus `-schemes/<scheme>` (`/memory/ontology-schemes/<scheme>`). The scheme must be in force and not retired (`scheme_not_found`, `scheme_retired`), carry no `@document` yet (`scheme_has_document`), and have no concept or other chunk under its entry (`scheme_not_empty`, with the count): moving inline concepts out is not done here. The entry is written through the ordinary update, so `@locked` refuses it (`entry_locked`) and a scheme something rests on needs a plan's `fingerprint` (409 `plan_required` / `plan_stale` carries the current one). When that write is refused, the new document is deleted again. The answer is `{scheme, document_id, path, content_version}`. For a tenant operator in its own tenant, or an admin (`?tenant=`); refused from inside a run.

**When a reference is followed.** Only from an entry that is not a proposal or a rejection; a retired entry is still followed, because its concepts keep their placements. Only to a document in the tenant scope that is not the ontology itself, holds no reserved name, is not a subject document, is not bound to a peer (`set_remote`), and is not named by an earlier scheme entry. A proposal can never carry `@document`. Writing `@document` that names a peer-bound document into the ontology is refused (`scheme_document_remote`).

**How it is read.** The tenant ontology read walks the scheme document's top chunks as the scheme's top concepts, exactly as it walks inline concepts, so tags and paths (`<scheme>/<path>`) do not depend on which document holds a concept. The scheme document holds concepts only:
- a directive on its root is ignored;
- `@section`, `@document` or a scheme-header directive on a concept inside it is an issue;
- chunks under the scheme entry itself are not read, and the scheme reports how many it skipped;
- `@render` on a document scheme is ignored, with an issue.

It is read in pages of 5,000 rows, so the SQL row cap never cuts it. Past 50,000 concepts the scheme is out of force, never read in part.

**Out of force.** When the reference cannot be followed (the document does not exist, is the ontology itself, holds a reserved name, is a subject document, is bound to a peer or is already named by an earlier scheme) or the ceiling is passed, the scheme is left out of the read and listed in `describe_ontology`'s `schemes_out_of_force` with the reason. The rest of the ontology stays in force, and the read is cached as usual. A fault reading the scheme document drops the scheme the same way, but the read is then partial: not cached and with no content version, so the next read tries again.

**Cache and content version.** An edit inside a referenced scheme document invalidates the cached read and moves the content version, like an edit of the ontology itself. The confirm gate and `ontology_version` stay on the main document.

**Plans and gates.** A plan's fingerprint covers every document of the ontology, so an edit in a scheme document makes an earlier plan `plan_stale`. A concept in a scheme document is renamed, retired, moved, locked and deleted through the plan exactly as an inline one: a delete is refused (`entry_has_dependents`) while something rests on it or under it; a rename starts the re-tag job; retiring the scheme entry retires its scheme document's concepts too. A move stays within its document; `parent: <the scheme document's root>` takes a concept to the top of its scheme. Adding, dropping or switching `@document` is an edit of the scheme entry and is planned like one: the concepts that leave the read are counted, and a locked one among them refuses the edit (`entry_locked`).

**Proposals.** `propose_entity section=schemes` for a document scheme files the proposed concept in the scheme document, under the concept named or, for `parent: <the scheme>`, under the scheme document's root. A change or retire proposal of such a concept is filed there too, under the root. The operator accepts and rejects them as any other: a proposal under a retired concept or a retired scheme is refused, and an accepted concept is in force in the scheme document under its tag. A new scheme is still filed whole in the main document. `import_scheme into: <scheme>` files a classification into a scheme already in force that keeps its concepts in a scheme document: each new concept as a concept proposal there (top concepts under one import proposal under the root, narrower ones under their parents), a concept whose tag is already there reported `unchanged` or `changed` and not filed, up to the 50,000 ceiling and at most 2,000 per call (call again with the same input to go on). Accepting the import proposal puts every concept it filed in force at once; it is an operator's action.

**Releases and rollback.** A release copies every scheme document the read follows, with each concept's own document, so reading a release shows the scheme's concepts as they were. `release_diff` compares them concept by concept and names each one's document under `directives.document`; adding or dropping `@document` shows as a change of the scheme entry plus the concepts that came or went. Rollback restores renamed, retired, moved and deleted concepts in their own document, through the same plan and re-tag job. A rollback plan is refused when a scheme document the release copied is no longer followed from the same scheme entry (deleted, `@document` dropped or switched, or out of force): restore the reference first. Release erasure redacts entries in scheme documents as in the main one.

**Moving a scheme into its own document, or back.** `POST /v1/_ontology/schemes/move` `{"scheme", "to", "document_id"?, "fingerprint"}` (MCP `ontology op=move_scheme`, with `plan_fingerprint`) moves every chunk under a scheme, keeping its chunk id: `to: "document"` into a scheme document, `to: "inline"` back under the scheme entry in the ontology document. It writes or removes the entry's `@document` in the same change. Concepts, retired concepts and new-concept proposals move with their parents, so tags, paths, placements, statements, annotations and history stay as they are, and no re-tag job runs. Search re-indexes every moved chunk under the document and heading path it now has; past 32 chunks that finishes in the background, shortly after the move returns. `to: "document"` fills `document_id`, an existing empty tenant document a scheme may be kept in, or creates one. `to: "inline"` leaves the emptied scheme document in place, unreferenced; delete it yourself if you no longer want it. Plan it first with `{"op": "move_scheme", "entry": <the scheme entry>, "parent": <document_id>?}`, the request's only change; the plan counts the concepts and chunks, and the move without that plan's fingerprint answers 409 `plan_required` or `plan_stale` carrying the plan. A move is refused (409 `scheme_move_refused`, nothing written) for a retired scheme or one out of force, a direction the scheme is already in, a target that is not empty or may not hold a scheme, an open change or retire proposal of the scheme or one of its concepts, chunks under a document scheme's entry, and a move inline that would take the ontology document past the SQL row cap. A locked concept moves: a lock keeps an entry's name and place, which a move does not change. A failure part way leaves both documents as they were. The move takes an `apply` release, and is audited as `ontology_change_applied` with op `move_scheme`. A rollback to a release taken before a move is refused until the scheme is moved back the way the release kept it; then the rollback plans and applies as usual. It is on every transport: HTTP, MCP, the gRPC `MoveOntologyScheme` RPC (a `plan_required` / `plan_stale` refusal is `FAILED_PRECONDITION` with `fingerprint` and `plan` in its metadata), the TS client's `moveOntologyScheme` and the Python client's `move_ontology_scheme`. In the Web UI an operator moves a scheme from its detail on the Ontology page ("Move into a document" or "Move back inline"), which shows the plan and asks to confirm first.

**Reading a large scheme.** Any scheme with more than 500 concepts, inline or in a scheme document, is cut short in `describe_ontology` and `GET /v1/_ontology`: the first 500 concepts in read order (a broader concept always before its narrower ones), with `concepts_total` and `concepts_next`. Read the rest page by page with `describe_ontology scheme:<name> after:<concepts_next> limit:<1..500>` or `GET /v1/_ontology/schemes/concepts?scheme=<name>&after=<chunk_id>&limit=<1..500>`. Each page answers `{scheme, document_id, content_version, total, concepts, next}`; `next` is absent on the last page. A cursor that no longer names a concept of the scheme is refused (`cursor_stale`): start again from the top. Only the answer is cut; plans, gates, placements and statistics always see every concept.

**Size of the main document.** An ontology document with more chunks than the SQL row cap (10,000 by default) is read as partial, with an issue that says it was cut, and is read again on every call. Before, it was cut silently and cached as complete.

**What the reference protects.** A referenced scheme document is guarded like the ontology document:
- **Writes.** It is under the ontology's write guard: an agent may only file a `proposed` chunk in it. If the set of protected documents cannot be read, every agent write in the tenant scope is refused until it can (fail closed).
- **delete_document.** While it is referenced, nobody can delete the document or its root chunk (`scheme_document_referenced`). Remove `@document` from the scheme entry first. Its concepts are deleted through the plan (above).
- **copy_documents / move_documents.** Refused with `is_scheme_document`.
- **set_remote / sync.** Refused for every caller; `diff_remote` stays allowed.
- **classify.** A scheme document is not classified.
- **Access control.** It is read under the ontology document's Path names, not its own, for every verb.
- **Retention prune.** Skips its chunks, as it skips the ontology's.

### Moving a scheme in the console (RFC GM P1.5)

A concept scheme's concepts live either inline under the scheme in the ontology document or in a scheme document of their own. On the Ontology page, open the scheme under **schemes**. An operator sees **Move into a document** on an inline scheme, or **Move back inline** on a scheme held in a document. The page first plans the move (`{op: "move_scheme", entry}`). The confirmation shows how many concepts and chunks move, the plan's notes, and any competency question the move would stop passing. Confirming sends `POST /v1/_ontology/schemes/move` with that plan's fingerprint, so it applies exactly that plan.

A move into a document creates a new tenant document for the concepts; the console does not offer an existing one. A move back leaves the scheme document in place, with nothing referencing it. Every chunk keeps its id, so tags, placements, statements and history are untouched. If the ontology changed after the plan, the page plans again and asks again. A refused move shows the runtime's reason, for example a retired scheme, an open change proposal on the scheme, or a target that is not empty. A retired scheme shows no button. The scheme's detail links the document that holds its concepts. A member sees none of this.

### Measures (RFC GM P8)

A `measures` section declares numbers taken on a scheme's nodes per period, from factors of the scheme's members. One heading per measure; the first paragraph says in plain words what it reads.

```markdown
## Measures
@section measures

### standing
How the press presents a person on each trait, per day.
@taxonomy traits
@members Claim
@subject about Person
@period day by published
@factor polarity = placement.polarity
@factor reliability = path published_by.reliability
@distinct_by story max
@rollup yes
@decay 30d
@scale -100 100 per 10
@acl analysts
```

| Directive | Required | Meaning |
|---|---|---|
| heading | yes | The name, `[a-z][a-z0-9_-]*`, unique among measures. `count`, `share`, `shift` and `unplaced` are reserved. |
| `@taxonomy <scheme>` | yes | The scheme in force whose nodes it is taken on. |
| `@members <Class>` | yes | The class of things aggregated; subclasses included. |
| `@subject <relation> <Class>` | no | Takes the measure per subject reached from the member by the relation; the relation's domain and range must fit. |
| `@period day\|week\|month by <field>` | yes | The bucket, and the member's `date` field it counts under. |
| `@factor <name> = <source>` | yes, one or more | One number; the value is the product of every factor. |
| `@distinct_by <relation> max\|mean\|first` | no | Members related to one grouping thing are combined first (ties to the lowest member id; `first` = earliest by the period field), then summed. |
| `@rollup yes\|no` | no (`yes`) | A broader node includes its narrower nodes' members; a member under two counts once. |
| `@decay <n>d` | no | A half-life in days, 1–3650, applied when read, never stored. |
| `@scale <lo> <hi> per <s>` | no | `clamp(sum / s, -1, 1)` mapped linearly onto `[lo, hi]`; without it the raw sum is shown. |
| `@acl <group>` | yes | The only group that may read the measure. |

**Factor sources:** `placement.<qualifier>` (a numeric qualifier on the member's `subject` statement), `member.<field>` (a number field), `path <rel>[/<rel>…].<field>` (a number field of the thing reached; each step's domain and range checked), `edge <rel>[/<rel>…].<qualifier>` (a numeric qualifier of the last relation), or a constant. A path has at most 4 relations; several things reached give their mean. A factor that cannot be read for a member makes that member contribute nothing and is listed under the point's issues, never counted as a zero.

**Force.** Any issue takes that measure alone out of force: an unknown or misspelt directive, a repeated required directive, a reserved or taken name, a retired or unknown scheme, class, relation or field, a path that does not type-check, or a chunk nested under the measure. `retired` and `@locked` apply as to any entry. Any edit to a measure changes the ontology's content version.

**Declaring them.** `describe_ontology` lists the measures of a confirmed ontology as `measures` (name, meaning, taxonomy, members, subject, period, factors, distinct_by, rollup, decay_days, scale, acl, in_force, issues, entry_status, locked, chunk_id) and checks there that the `@acl` group exists: a measure whose group is missing is out of force until the group exists, with no edit. `GET /v1/_ontology` lists them too. `propose_entity` cannot target a measure with a change; an operator edits it directly.

**Computing.** The `node_stats` pass (`mode=compute`) computes every measure that is in force, not retired, and whose `@acl` group exists now. Its report gives the reason for each measure it skips; its `declared` field is absent when the ontology declares no measure. A member is a document of the `@members` class (subclasses included) placed under a concept of the `@taxonomy` by a live `subject` statement. Every member counts, whoever runs the pass. Points are append-only, like the built-in series, and each records the content version it was computed under, so a re-weighting never relabels old points. Changing `@decay`, `@scale`, `@acl` or the meaning writes nothing: they apply when a measure is read.

**Reading.** `Document op=measure measure:<name>` reads a declared measure. Each point carries:
- `sum`: the period's own sum;
- `decayed_sum`: with `@decay`, every stored period up to this one, each weighted by 2^(−age/half-life);
- `value`: the shown value, after `@scale`;
- `members`, `groups`, `computed_at`, `content_version` and `issues`.

`as_of` sets the moment the decay is taken at (default: each period's end); `shown_at` reads the points as stored at a past moment. `explain: true` with `node` (and `subject` for a measure taken per subject) returns the node's latest point term by term: each member's factors, value and contribution, `rest` (the stored sum less the listed terms; at most 200 are kept), the issues, and the sensitivity (the sum with each factor held at 1).

**Access.** The ontology document's access check runs first. Then only a member of the measure's `@acl` group may read it, and the group must exist now. An unknown name, a measure with no group, a missing group and a caller outside the group all get the same refusal, so a caller learns neither that a measure exists nor what its group is called. In `explain`, a member the reader may not read shows only its contribution, under an opaque index (`withheld-N`), with no id, title, group or factors; issues naming such a member are rewritten the same way.

### A worked example

A software company's policies and proposals. Each section, and most directives:

```markdown
# Tenant Ontology

## Classes
@section classes

### Document
- `title` text @required

#### Policy
A rule staff must follow.
@norm
@identifier_pattern (?P<code>[A-Z]{2,4}-\d+)
@title_pattern (?i)\bpolicy\b
@definitions (?i)^(definitions|terms)\b
@boilerplate (?i)^(owner:|this policy is reviewed)
@annotate what it requires; who it applies to; the exceptions it allows
- `code` text @identity — e.g. SEC-12
- `owner` ref(Team) @required
- `state` enum(draft, in_force, retired)
- `area` concept(topics)

##### Security Policy
@title_pattern (?i)^security policy\b

#### Proposal
A suggested change, argued and decided.
@identity
@title_pattern (?i)^proposal\s*[:-]
@annotate the problem; the options considered; the decision and its status
- `decided` date

### Team
@memory_scope tenant
- `name` text

### Post
A role someone holds.

## Relations
@section relations

### implements
A proposal carries out a policy.
@domain Proposal
@range Policy
@inverse implemented_by
@qualifiers coverage(full|partial)
@walk

### stricter_than
Sets a stricter version of the same requirement.
@domain Policy
@range Policy
@inverse looser_than
@asymmetric
@qualifiers aspect(security|privacy|operational)
@discriminator aspect
@dated

### depends_on
One proposal needs another decided first.
@renamed_from needs
@domain Proposal
@range Proposal
@inverse needed_by
@irreflexive

#### blocked_by
Cannot proceed until the other is decided.

## Schemes
@section schemes

### topics
@render
#### security
@notation SEC
##### access-control
@alt permissions
#### privacy

### priority
@ordered
#### critical
#### normal

### file-plan
#### contracts
@retention 7y
@acl legal

## Instances
@section instances

### Example Corp
@a organization
@alt ExCorp
@nesting sub_organization_of
#### Platform Team
@a Team
#### Security Team
@a Team

### Head of Security
@a Post

### Security Engineer
@a Post
@reports_to Head of Security

## Review
@section review
judge_floor: 0.85
- accept kind:implements method:rule:* when quotes:resolved
- judge  kind:depends_on floor:0.9
- human  *
```

Here a document titled "Policy SEC-12 Password rotation" is classified `Policy` by rule, with `code` `SEC-12` filled by the identifier pattern and the work key `policy:sec-12`; "Security Policy SEC-14" matches both classes and is classified as the more specific `Security Policy`, which inherits the norm mark, the fields and the identifier pattern. A second Proposal with an existing Proposal's title cannot take its key: a write is refused (`identity_collision`), and `classify` proposes the class instead of applying it. A hand-written `stricter_than` from a Proposal is refused. `topics/security/access-control` is the access-control concept's tag, and `file-plan/contracts` carries a retention of 7 years that nothing enforces yet.

### Checking it

- **A draft:** `GET /v1/_ontology` (the Ontology page) parses the document whether or not it is confirmed: `terms` (with each class's `issues`), `relations`, `schemes`, `instances` (a dry run of adoption), `grammars` and `notes`, beside `effective`, what runs get now. `describe_ontology` shows only what is in force, so it cannot check a draft.
- **After confirming:** `Document op=describe_ontology` returns the ontology as the runtime applies it. Read `sections` (every section you declared should be listed), `classes[]` (`kind` `document` or `chunk`, `fields` with inherited fields first, `directives` as declared or inherited, `norm` / `inherited_norm`, `memory_scope`, `meaning`, `issues`), `norm_classes`, `relations[]` (`source`, `issues`, `name_issue`), `grammars[]` (an `issue` means disabled), `schemes[].concepts[]` (`tag`, `rank`, `retention`, `acl`, `issues`), `instances[]` (`subject_chunk_id` once adopted, `issues`), `review` (`applied: false` means every proposal waits for a person) and the top-level `issues`. Every issue is advisory except a Review section's, which switches the policy off.
- **How full it is:** `describe_ontology` with `with_counts: true` adds member counts over the documents the caller may read. Each concept gets `members` (documents with a live `subject` statement to it or to a concept below it, each counted once) and `members_by_class` (the same by the document's class); each scheme gets `members`; each class gets `documents` (documents of that class, and of its subclasses once the ontology is confirmed). Without the option the answer is unchanged. It needs the tenant scope; without it, or on a store fault, the answer carries an issue and no counts.
- **On a real document:** `Document op=classify` with `write: "report"` shows which class's pattern matched (`steps[0].candidates`, each with the `quote` and where it matched), the fields and work key it would set, and the issuer, and writes nothing.

### Retiring, deleting and changing an entry (RFC GQ)

An entry of the tenant ontology (a class, relation kind, scheme, concept or instance) is **retired, not deleted**, while anything rests on it.

**Retiring.** Set the entry's status to `retired` with `update_chunk`, or use **retire** on the Ontology page. Retiring an entry also retires every live entry under it, in the same change. A retired entry stays in the read: `describe_ontology` and `GET /v1/_ontology` mark it `entry_status: "retired"`, and the Ontology page shows `· retired`. What already uses it stays readable and keeps its retention and access policy. Nothing new may use it:
- no new document or entity of the class;
- no new statement of the relation kind, or to the concept or instance;
- no new placement under the concept, and no tag write of its concept tag;
- `classify` does not offer it, and the extraction prompt leaves a retired class out;
- no new `@projects` or `@focus` names it.

To bring an entry back, clear its status in the document editor. A new proposal that uses a retired entry's name is refused and points there. The root and the section headers cannot be retired. `retired` is a reserved status word.

**Deleting.** A delete that would remove an entry in use is refused for every caller, the operator and an admin included, with `entry_has_dependents`. The refusal names each entry in use with its counts (for example `concept "Reporting" (members 1, statements 1)`) and ends "Retire it instead." "In use" is the ontology plan's own answer for a delete (`POST /v1/_ontology/plan`, op `delete`). Every row the delete would destroy or leave naming nothing counts:
- statements to the entry or anything under it;
- documents and chunks typed with a class or subclass, in any scope of the tenant;
- identity and subject keys, concept memberships and concept tags;
- node statistics, series and annotations;
- an instance's adopted subject, schemes whose `@projects` names a class, and review rules that name the entry.

The rule covers `delete_chunk` on an entry or on a parent of one, and `delete_document` of the ontology itself. Other ways of taking an entry in use out of force are refused as well:
- `update_chunk` to `proposed` or `rejected` (retire instead);
- `move_chunk` that takes it out of the ontology read (under a grammar, for example);
- `supersede_chunk` or a Memory `supersede` of an ontology chunk;
- `import_md` with `reimport` onto the ontology, which would replace changed entries under new ids. Plain `import_md` there still only adds.

The retention prune never deletes ontology chunks. An entry nothing rests on, a proposal, a grammar and an empty section can still be deleted. If the check cannot count every user and agent scope in time, the delete is refused and can be retried.

**Proposing a change to an entry in force.** `propose_entity` with `change` files a proposal about an entry the ontology already has, instead of a new one:
- `change: "retire"` asks that nothing new may use the entry, while what already uses it stays readable.
- `change: "edit"` carries any of a new `name`, a new `parent` (by chunk id or name, in the entry's own section), a new `meaning`, and `directives`. `directives` is the entry's complete new directive set as an object: a string value, `true` for a flag, a list for a directive that repeats, and `{}` to clear them. A `null` counts as absent. For an instance, its relation lines (`@<kind> <target>`) belong in the set too.

Name the entry with `entry`: its chunk id from `describe_ontology`, or a name or concept tag that names exactly one entry (`section` narrows it). A section header, the root and another proposal are not entries.

Like every proposal it is inert. It is filed under the entry's section as `edit: <name>` or `retire: <name>`. Its text is the filer's reason, with every directive line quoted, and what it would change travels as data in its fields (`change_proposal`). The Ontology page and `GET /v1/_ontology` list it with that data. Accepting one applies it to the entry in place and keeps the entry's id (see "Accepting a change or retire proposal" in the next section). Rejecting works as for any proposal. Only `propose_entity` writes a proposal's marks: an agent's raw `create_chunk` or `upsert_chunk` that carries one is refused.

Refused when filed:
- an entry not in force;
- a retired entry (an operator brings it back by clearing its status; a proposal does not), or retiring one already retired;
- a new name or parent that is a retired entry;
- a name another entry of that kind already has (under the new parent, for a concept), or a standard relation kind's name;
- a directive the section does not take, a value it cannot use, or a reference to a retired entry;
- `@locked` in either direction; a locked entry; and, for a retire, rename or move, an entry with a locked one under it;
- a second open proposal of the same kind for the same entry.

### Locking, planning and accepting a change (RFC GQ)

**Locking an entry (`@locked`).** Put `@locked` on its own line in the body of an entry of the Classes, Relations, Schemes or Instances section; the bullet spelling `` - `@locked` `` also works. The entry then cannot be renamed, moved, retired or deleted by anyone, the operator included, whether or not anything uses it. Neither can any entry above it, because each of those changes would carry the locked entry with it. A refused change answers `entry_locked` and names the locked entry, and an ontology plan notes a planned change that the lock would refuse. The lock does not freeze the text: you can still edit the entry's meaning and its other directives. Only an operator adds or removes the lock, by editing the entry's body directly. A proposal can never carry it: `propose_entity` quotes the line, a change proposal refuses it, and a proposal whose body carries it cannot be accepted. `@locked` takes no value. On a section header or on the ontology's root it is reported as an issue and locks nothing. A seed class or relation kind has no entry until it is adopted, so adopt it before locking it. The Ontology page marks a locked entry "· locked" and offers neither retire nor delete on it.

**Adopted schemes are locked on accept.** A published classification taken over with `import_scheme` (or a whole-scheme `propose_entity` whose header says `origin: adopted`) is someone else's text: its concepts must keep their names and places. When an operator accepts such a proposal, the accept writes `@locked` on every concept of the scheme, not on the scheme entry. Because a lock holds every entry above it, the scheme itself cannot be renamed or retired while one of its concepts is locked. A concept left proposed after a part-way accept, and accepted on its own later, is locked too when the nearest in-force entry above it belongs to an adopted scheme. Schemes of origin `declared` or `generated`, or with no origin, are not locked. What stays open: the concepts' meaning and other directives remain editable, and a local concept can still be proposed and accepted under an adopted one; it is accepted unlocked and stays renamable. To rename, move or retire an adopted concept, the operator first removes its `@locked` line in the editor; retiring a whole adopted scheme means removing the line from every concept (up to 500). `node_stats` reports these concepts as `fixed` and never proposes retiring them.

**A plan's fingerprint before a change that stales or destroys.** Some changes to an entry can leave stored data pointing at something that has changed. These are: renaming it (its title, or its body's first heading when the title is empty), retiring it, moving it under another parent, or editing its body so its directives change (`@identity`, a relation characteristic such as `@functional` or `@asymmetric`, a policy directive). When something rests on the entry, such a change applies only against a plan of the current ontology. First plan the change with `POST /v1/_ontology/plan` (or the ontology tool's `plan` op) and read what it stales or destroys. Then send the same `update_chunk` or `move_chunk` with `plan_fingerprint` set to the plan's `fingerprint`. Without it the change is refused with `plan_required`. If the ontology changed after you planned, the change is refused with `plan_stale`. Both refusals carry the current fingerprint (on `POST /v1/_document` as a 409 with `code`, `error` and `fingerprint`), so plan again, check the counts and resend. Some changes need no fingerprint: an edit of the meaning alone, any change to an entry nothing rests on, a reorder, and a move the reader can't see. A locked entry answers `entry_locked` first, and no fingerprint lifts a lock. The Ontology page's retire button does all of this for you: it plans the retire, shows the counts, and retires with the fingerprint.

**Accepting a change or retire proposal.** An operator accepts a change or retire proposal from the Ontology page, or with `POST /v1/_ontology/proposals` (`"action": "accept"`). The change is applied to the entry the proposal names, and the entry keeps its chunk id:
- a retire retires the entry and everything under it;
- an edit renames it, moves it under the new parent, and writes its body as the proposed directives above its meaning. A class's field bullets are never changed by a proposal.

Before anything is written, the change is rebuilt from the proposal and checked again against the ontology as it stands. The accept is refused with 422 `invalid_proposal` if the entry has been retired since, the new name is taken, or the proposal was edited into something filing would refuse. It is refused with 409 `entry_locked` if a lock is in the way, and with 409 `target_changed` if the entry was edited while the accept ran.

A change something rests on needs the fingerprint of a current plan in `plan_fingerprint`. Without one the answer is 409 `plan_required`, or `plan_stale` for an old one, and each carries the current fingerprint.

**Planning a proposal.** Send a proposal to the plan by its id: `{"op": "proposal", "id": "<proposal chunk id>"}` in `changes`, on any transport (HTTP, the ontology tool, gRPC `PlanOntology`, the TS and Python clients). A change or retire proposal is checked as the accept checks it and planned as the changes it stands for; each planned change names the proposal in `proposal`. An add proposal plans as `add` with risk `none`. Several proposals, and direct changes beside them, are planned together under one fingerprint. An id that is not an open proposal of the tenant's ontology (unknown, already accepted or rejected, an entry in force, another tenant's) is refused with `entry_not_found`, the same answer for each. A proposal the accept would refuse is refused with `invalid_request` and the reason. The Ontology page plans the proposal you accept this way, shows what rests on the entry, and accepts with the plan's fingerprint.

Renaming a class that anything rests on starts a rename job, and renaming or moving a concept, or renaming a scheme, starts a re-tag job; relation kinds are renamed with the plan alone. See "Releases, rename jobs and rollback (RFC GQ)" for what each job rewrites and the refusals it can answer (`rename_job_running`, `rename_job_pending`, `rename_identity_collision`).

Once the change is applied, the proposal is deleted. Any other open proposal of the same kind for the same entry is rejected, with a note saying which proposal was accepted. The change is recorded in the audit log as `ontology_change_applied`, along with the entry's own revision history.

If the entry was updated but could not then be moved (another write landed in between, or the move failed), the answer is 409 `partially_applied`, listing what was written. The change is recorded and the proposal stays: reject it and finish the move in the editor.

### Releases, rename jobs and rollback (RFC GQ)

**The content version.** The tenant ontology has a content version: 16 hex characters of a SHA-256 over every entry in force (its name, status, meaning and directives). It changes when, and only when, what the ontology declares changes. Proposals, rejections, the Review section, section headers, the root and sibling order are not hashed (a concept's rank in an `@ordered` scheme is). `describe_ontology` and `GET /v1/_ontology` report it as `content_version`. Rows written under the ontology record the version they were written under, in an `ontology_content` column of `chunk_memory_meta`, `chunk_edges`, `chunk_annotations` and `measure_points`. Rows from before this build hold none, and read as unknown.

**Releases.** A release is a copy of the whole ontology document, taken:
- `confirm`: when a confirm flips the ontology to confirmed;
- `apply`: when an accepted change proposal is applied, or a class rename job finishes;
- `rollback`: after a rollback is applied;
- `catch_up`: first, before any of these, when the content version in force is not the newest release's. A direct edit is then never counted as part of the next batch.

The newest 50 releases are kept. A release is a record, not a gate: if one cannot be taken, that is reported, and the confirm or accept still stands. A release keeps the ontology's text after an edit removed it, so only an operator reads releases. A member gets 403.

Taking a release is serialised per tenant across every replica: the release holds a lease in the tenant scope (`principal:ontology-release`, a reserved name no caller can take), so two replicas sharing one database never take releases at once, and one content version gets one `catch_up`. A release waits up to 75 seconds for another replica's to finish; past that it is not taken and the confirm or accept reports a warning (the next one catches up). A replica that dies mid-release frees the lease within 60 seconds.

| Read | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| list | `GET /v1/_ontology/releases` | `releases` | `ListOntologyReleases` | `listOntologyReleases` · `list_ontology_releases` |
| one | `GET /v1/_ontology/releases/{seq}` | `release` | — | `getOntologyRelease` · — |
| diff | `GET /v1/_ontology/releases/diff?from=<seq>&to=<seq\|current>` | `release_diff` | `DiffOntologyReleases` | `diffOntologyReleases` · `diff_ontology_releases` |

A diff matches entries by chunk id. For each entry it lists what was added, removed, renamed, moved or retired, and whether its meaning or directives changed. It writes nothing. The Ontology page has a **Releases** tab that lists the releases and shows the diff of any two, or of one with the ontology in force.

**A release an erasure redacted.** A subject erasure removes the erased person from every kept release (see "Binding a subject to a user"). Each release entry of the person's ontology instance has its title replaced by `[erased]` and loses its text and fields, and the release's Markdown export loses the entry's heading and text. A plan summary that names the person has each of those names replaced with `[erased]`. Every release the erasure changed is marked `redacted: true` on list, get and both sides of a diff, on every transport, and shows a **redacted** badge on the Releases tab. Its header, number and recorded content version stay, so a redacted release no longer hashes to the version it records; the diff notes this. A diff lists a redacted entry as `erased`, not as a change, and a rollback to that release leaves the entry as it is.

**Class rename jobs.** Renaming a class that something rests on takes the plan's fingerprint, as any such change does. The rename then writes the new name and a `@renamed_from <old>` line in one write, and starts a job. The job rewrites every stored row that holds the old name, in the tenant scope and in every user and agent scope of the tenant:
- the ontology's own mentions of the class: an instance's `@a`, a scheme's `@projects`, a relation's `@domain`/`@range`, a `ref()` field;
- document and chunk types, a document's own type definitions, identity keys and subject keys;
- annotation classes, node statistics and series points;
- the classification record on each document (`applied_type`, `proposed_type`).

While the job runs, every row still reads as the class through `@renamed_from`. A subject key under the old name keeps working through an alias (old key → new key), so a fact written later under the old key reaches the same subject. When the job finishes it takes an `apply` release. Definitions outside the ontology are not rewritten.

**Concept re-tag jobs.** A document outside the tenant scope is filed under a concept by carrying its tag (`<scheme>/<path>`). Renaming or moving a concept, or renaming a scheme, starts a re-tag job that moves those tags, including every tag under the old one. It moves document tags, chunk tags and the `proposed_tags` of classification records, in every scope. A tag that already holds the new value is kept once. A re-tag takes no release: it changes no ontology content.

**What the plan says about a job.** A planned change that will start a job carries a `job` block. A class rename's says `kind: class_rename`: the rows per step in the tenant scope and in the other scopes, any `blocked` reasons, and the `collisions` the new name would cause. A concept rename or move, or a scheme rename, that moves a tag says `kind: concept_retag`. Its `tag_moves` lists each `{from, to}`, only the topmost (a narrower concept's tag follows as a prefix), and it counts the rows the re-tag would rewrite per step (`chunk_tags`, `document_tags`; `classification_tags` is not counted). An edit of a concept's meaning alone moves no tag and carries no block. In both kinds, `scopes_not_counted` says how many user and agent scopes the plan did not reach, and `running` names an unfinished job: while it stays unfinished, the change would be refused `rename_job_running`.

**How the jobs run.** A tenant has at most one unfinished job, of either kind. A job runs in slices of 20 seconds under the `ontology-rename` lease, one scope at a time, and records how far it has got. Every step can be run again safely, so resuming a job means running it again from that point. The answer to the change carries the job as `rename_job` or `retag_job`: `id`, `kind`, `state`, `step`, the scope kind it is at, scopes done, and rows rewritten and remaining. The refusals:
- `rename_job_running`: another job is unfinished. Resume it first.
- `rename_job_pending`: the plan could not count every scope, so it cannot know which keys would collide.
- `rename_identity_collision`: the new name would give two stored rows the same identity or subject key. The plan lists the collisions first.

A job that cannot write a row stops as `blocked` and says why. Outside the tenant scope it names only the scope kind and the step.

| Job | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| status | `GET /v1/_ontology/job` | `job` | `GetOntologyJob` | `getOntologyJob` · `get_ontology_job` |
| resume | `POST /v1/_ontology/job/resume` `{"id"}` | `resume_job` (`id`) | `ResumeOntologyJob` | `resumeOntologyJob({id})` · `resume_ontology_job(id=)` |

The status is the unfinished job, else the one updated last, else `null`. A resume names the job it carries on: take the `id` from the status read. Without it the resume is refused (HTTP 400 `invalid_body`, gRPC `INVALID_ARGUMENT`, MCP `invalid_request`). A resume aimed at a job that has since finished is `job_not_found`, so it never carries on a newer one. While another call holds the lease, a resume is `job_busy` (HTTP 409, gRPC `FAILED_PRECONDITION`): try again later. Both routes are for operators only. A tenant operator acts on its own tenant; an admin may name another with `tenant`. The Ontology page shows the job and, while it is unfinished, a **Resume** button.

**Rolling back to a release.** A rollback is a plan, then its application. It never happens by itself. Plan it with `{"op": "release", "seq": N}` as the only change, on `POST /v1/_ontology/plan` or any of its twins (gRPC `PlanOntology` carries `seq` on the change). The plan lists each difference from release N as a direct change, each carrying `release: N`:
- `rename`, `edit`, `move`, `retire` or `unretire` for an entry in both;
- `delete` for an entry added since (`retire` instead, when something rests on it or not every scope was counted);
- `add` for an entry only in the release.

An entry an erasure redacted in release N is left out of the plan. Apply the rollback with the plan's fingerprint, which is always required:

| Apply | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| rollback | `POST /v1/_ontology/rollback` `{"seq", "plan_fingerprint"}` | `rollback` | `ApplyOntologyRollback` | `rollbackOntology` · `rollback_ontology` |

Each write goes through the usual chunk ops, so locks, the delete refusal and the rename job all apply. A class rename the job cannot carry refuses the whole rollback before anything is written. If another write lands mid-rollback, the rollback stops with `partially_applied` (HTTP 409, gRPC `FAILED_PRECONDITION`) and lists what it applied. `plan_required` and `plan_stale` carry the current fingerprint: in the 409 body on HTTP and MCP, and in the gRPC `ErrorInfo` metadata as `fingerprint` (`applied` for a partial rollback); the Python client raises them as `.fingerprint` and `.applied`. The rollback takes a `catch_up` release before its writes and a `rollback` release after them, and is audited as `ontology_change_applied` with op `rollback` on every transport. One rollback is capped at 500 changes.

The answer's `matches` says whether the content version afterwards equals the release's. It can differ: an entry deleted since the release comes back under a new chunk id, and a class renamed back through the job keeps its `@renamed_from` line.

**Rolling back from the Web UI.** On the Releases tab an operator sees **roll back to this release** on each release. It plans the rollback first and shows every change it would make (op, entry, risk, and what each one stales or destroys), with a warning when the risk is not none. Nothing is written until you press **Apply rollback**, which sends the plan's fingerprint. If the ontology changed in the meantime, the page plans again and shows the new plan for you to confirm; it never applies that plan on its own. If another write interrupts the rollback, the page lists what was applied: roll back again to finish. When it is done, the page shows the release the rollback took, and why the content version differs when it does. A class rename in a rollback starts a rename job, which appears in the job panel. Members see the releases but not the control.

### Competency questions (RFC GQ P7)

A tenant ontology can carry the questions its knowledge base must keep answering, and say which documents answer each one. Running them tells an operator whether search still finds those documents, and whether a planned change would cut one off.

**Writing them.** Questions live in their own section of the ontology document: a chunk whose body is `@section questions`. Under it, each question is a chunk whose title is the question and whose body has one or more `@expect` lines naming a document that answers it:

```
## Questions
@section questions

### Which rule decides who approves leave?
@expect path /kb/policies/leave
@expect key Policy:leave-approval
```

- `@expect path <Path>`: the document at that Path name.
- `@expect key <identity key>`: the document of the chunk with that identity key. A key under a class's former name (`@renamed_from`) still resolves, so a rename never breaks a question.
- `@expect work <work key>#<anchor>`: a part of an edition-tracked work, by its anchor or stable id. The anchor is read, never assigned, so a work whose anchors are not assigned yet reads as unresolved until `resolve_anchor` or a reimport runs.

A chunk with no `@expect` and with children is a group heading; groups only nest. Each question carries its own issues, never the ontology's: a chunk with no `@expect` and no children, an unknown form, a chunk id given as a source, `work` without `#anchor`, any other directive (`@locked`, `@as_of`, a status word), a proposed or rejected chunk under the section, and chunks below depth 8. At most 200 questions and 10 `@expect` lines per question are read; the rest are cut, with an issue.

Questions are not entries. Editing or deleting one needs no plan, they are outside the content version, and releases copy them but never compare or restore them. They do move the plan fingerprint, so editing a question stales open plans. Agents cannot write them: `propose_entity` takes no questions section.

**Who sees them.** Questions never reach a prompt render or the ontology issues shown to agents. Off the operator plane every Document read of the tenant scope withholds the whole Questions subtree: search, related, graph_recall, query_chunks (raw SQL included, answered through per-statement views without those rows), graph_snapshot, get_chunk, lineage, export_md, export_canvas, edges and annotations. A withheld chunk reads as one that does not exist. If the ontology cannot be read, every chunk of the ontology document is withheld from that call. On the operator plane they read as any chunk.

**Running them on a plan.** Add `run_questions: true` to a plan. With it, `changes` may be empty, which runs the ontology as it stands under the same fingerprint; without it an empty change list is still refused.

| Plan | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| run the questions | `POST /v1/_ontology/plan` `{"changes", "run_questions": true}` | `plan` with `run_questions` | `PlanOntologyRequest.run_questions`, answer `PlanOntologyResponse.questions` | `planOntology(changes, {runQuestions: true})` · `plan_ontology(changes, run_questions=True)` |

For each question, in document order, its sources are resolved and its title is searched in the tenant scope with the in-process backend: 50 chunks, no rerank, every ontology document left out, folded to documents in rank order.
- `pass`: a resolved source is among the first 10 documents.
- `fail`: some source resolved, and none is among the 10.
- `unresolved`: no source resolved. A source naming nothing, a folder or an ontology document is an issue on that source, not a failure.
- `not_run`: there is no embedder, or the questions' 20-second budget ran out (`complete: false`).

Under the planned changes, only retires and deletes count, including what a `proposal` or `release` op expands to. A source is `out_of_force` when its document's type is a retired or deleted class (a subclass or a former name included), or it is the subject document of a retired or deleted instance. `would_fail` is true when the question passes now and every source in the first 10 is out of force. That is a dependency verdict: a retired class's documents stay searchable, and the answer's `note` says so.

The `questions` block has the counts `ran`, `pass`, `fail`, `unresolved` and `not_run`, plus `complete`, `top_documents` (10), `backend`, `unavailable` and `issues`. Per question it gives `chunk_id`, `question`, `groups`, `result`, `sources` (each with `form`, `value`, `document_id`, `rank` and `issue`), `out_of_force` and `would_fail`. It returns no document titles and stores nothing.

**Running them around an accept or a rollback.** Accepting a change proposal and rolling back to a release take `run_questions` too. The questions are run before the write and again after it, each under its own 20-second budget and outside the write's own budget and lock. The answer's `questions_run` has `before`, `after` and `stopped_passing`: the questions that passed before and do not after, each with its result after (`fail`, `unresolved`, `not_run`, or `absent` when it left the section). A `note` says when an ontology job (a rename, re-tag or merge) is still unfinished, so `after` is the state before the job's remaining work. A refused or partly applied write answers no `questions_run`. If the run before fails, the write is refused with nothing written.

| Write | HTTP | MCP `ontology` | gRPC | TS · Python |
|---|---|---|---|---|
| accept a change or retire proposal | `POST /v1/_ontology/proposals` `{"chunk_id", "action": "accept", "plan_fingerprint", "run_questions"}` | `accept` (`chunk_id`, `plan_fingerprint`, `run_questions`) | `AcceptOntologyChange` | `acceptOntologyChange(chunkId, {planFingerprint, runQuestions})` · `accept_ontology_change(chunk_id, plan_fingerprint=, run_questions=)` |
| roll back | `POST /v1/_ontology/rollback` `{"seq", "plan_fingerprint", "run_questions"}` | `rollback` with `run_questions` | `ApplyOntologyRollbackRequest.run_questions`, answer `questions_run` | `rollbackOntology(seq, fp, {runQuestions})` · `rollback_ontology(..., run_questions=)` |

The accept on MCP, gRPC and Python takes change and retire proposals only, and answers `{tenant, change_accepted, questions_run}`; another kind is refused `not_a_change_proposal`. Over HTTP (and so TS) the route accepts every kind as before, and answers with the ontology state; `run_questions` with `action: reject` is refused. The accept is an operator's: a tenant operator for its own tenant, an admin for any. Its refusals carry HTTP's codes: on gRPC `not_a_proposal` is `NOT_FOUND`; `invalid_proposal` and `not_a_change_proposal` are `INVALID_ARGUMENT`; `not_pending`, `entry_locked`, `rename_job_pending`, `target_changed`, `plan_required`, `plan_stale` (with `metadata.fingerprint`) and `partially_applied` (with `metadata.applied`) are `FAILED_PRECONDITION`.

### Reading the declared questions (RFC GQ P7.3)

An operator reads the questions as declared, without running them, in two places:

| Read | How | Answer |
|---|---|---|
| Document tool | `describe_ontology` with `with_questions: true` | `questions` and `question_issues` beside the rest of the ontology |
| HTTP | `GET /v1/_ontology` | `questions` and `question_issues`, to an operator only |

Each question gives `chunk_id`, `question`, `groups` (the group headings above it, outermost first), `sources` (each `@expect` as written: its `form` and `value`, and for a `work` source its `work_key` and `anchor`) and its own `issues`. `question_issues` holds the section's own issues, such as a `@locked` header. Nothing is resolved or searched; run them on a plan for that.

- **Operators only.** `with_questions` is answered on the operator plane alone. From inside a run, or for a member, it is refused with a permission error. A member's `GET /v1/_ontology` carries neither field.
- **Without the flag** `describe_ontology` lists no questions and no question issues, and off the operator plane `questions` is not among the listed `sections` either. An ontology with no Questions section answers as before.
- **Not with paging.** `with_questions` together with `scheme` (the concept paging of a large scheme) is refused, as `with_counts` is.

The ontology console's Questions tab reads them from `GET /v1/_ontology`.

### Questions and large schemes in the console (RFC GQ P7.6)

**Competency questions.** When the ontology document declares a Questions section, an operator sees a **questions** tab on the Ontology page. It lists each question under its group headings, with the documents it expects (its `@expect` lines) and any problem the runtime found in it or in the section. **Run now** plans no change with `run_questions` (`{"changes": [], "run_questions": true}`): it searches the tenant scope for every question, leaving the ontology's own documents out, and checks whether an expected document is among the first results. Nothing is written or stored. Each question is marked *pass*, *fail*, *unresolved* (none of its expected documents could be found) or *not run*. Each expected document shows its place among the results, and its id links to the document. A run that could not finish, for example with no embedder configured, says so rather than reporting a partial result as whole.

The questions also guard changes. When questions are declared, planning a retire, accepting a proposal or rolling back to a release asks `run_questions` too. The plan names every question that rests on what the change takes out of force, and highlights those that pass now and would stop passing. After an accept or a rollback, the page compares the questions before and after the write and lists any that stopped passing. A direct retire through the document editor shows the would-fail lines in its confirmation, with no before-and-after comparison. A member sees none of this: questions are the operator's.

**Large schemes.** A concept scheme of more than 500 concepts is first shown with its first 500 ("500 of 1,240 shown"). **Load more concepts** reads the next page from `GET /v1/_ontology/schemes/concepts` with `after`. If the ontology changed between pages (`409 cursor_stale`, or a different `content_version`), the scheme is read again from its first concept, so its concepts never mix two editions. Loaded pages last until the page next reads the ontology. The TS client reads the same route with `getOntologySchemeConcepts`.

### Maintaining the ontology: signals, proposals and class merges (RFC GQ P7)

Once an ontology is confirmed, the corpus keeps moving. Four opt-in signals on `ontology_signals` say where the ontology no longer fits it, four proposal shapes carry the fix to a reviewer, and a `class_merge` job folds one class into another.

**The signals.** Ask for them by name: `ontology_signals` with `signals: ["recurring_subjects", "undeclared_fields", "near_duplicates", "unused_entries"]`, any subset. With no `signals` (or `[]`) the answer is exactly as before, and so is every GET `/v1/_ontology`, which runs the plain op. An unknown name is refused. Access is the op's: the operator plane, or a run granted `ontology`. Each list carries ids, counts and entry or field names only, never a title, body, field value or identity value, and the op writes and provisions nothing. Every threshold below is a starting value, not a measured one.

| Signal | Lists | Floor and limits |
|---|---|---|
| `recurring_subjects` | `subjects: [{document_id, root_chunk_id, class, documents, statements}]`: tenant-scope subject documents of a class in force that some non-retired instance already names in `@a`, and that no instance stands for yet. Left out: a subject tagged `ontology-instance`, keyed by an instance's `registry_key` (or the key adoption would derive), named like an instance or its `@alt`, or bound to a user. | Live statements from at least 3 other documents (the ontology's own documents never count); at most 20 |
| `undeclared_fields` | Per class in force with at least 5 tenant-scope chunks, the field names its newest 200 chunks carry that the class neither declares nor inherits, and that the runtime does not write itself; each with an inferred type (`number`, `date` or `text`). | A field on at least 5 chunks, in at least 2 documents and at least 20% of the sample; at most 50 classes, those with the most rows first; `complete: false` when the budget ran out |
| `near_duplicates` | Pairs of leaf classes in force whose names normalise to one word (case, punctuation and a plural `-s`/`-ies` aside) or one is the other's `@alt`, both with tenant-scope rows, and with a field overlap of at least 0.5 or a shared identity value. Each pair is `{retire, merge_into}`: the survivor has more dependents, then is the older entry. Identity collisions are counted. Relation pairs and instance pairs are listed only, never proposed. | At most 20 pairs |
| `unused_entries` | `entries: [{chunk_id, kind, age_days}]`: classes, relations and instances (never concepts) at least 90 days old that nothing uses, counted by retire plans in batches of 50. Left out: locked, seed-named, adopted and retired entries, and those with a child in force. | Listed only when the count is complete and every count is 0; an incomplete walk lists none; at most 20 |

The fields the runtime writes itself (`RuntimeChunkFields`) are never counted as undeclared. They are `classification`, `principal`, `provenance`, `merged_into`, `_remote`, `aliases`, the ontology's proposal marks, `registry_key`, and an image's `kind`, `media_type`, `size` and `filename` (set by `set_asset`, and kept when an image chunk is re-typed to a class).

**The proposal shapes.** Each signal has a proposal an operator rules on like any other, through the plan and the accept.
- A change proposal (`propose_entity` with `change`) may carry `signal` (`undeclared_field` on an edit, `near_duplicate` or `unused` on a retire), up to 5 `evidence` quotes (each must occur in its tenant-scope chunk) and `filed_by`. A change filed without them is stored exactly as before.
- **`add_fields`** on a class edit: `[{name, type}]`, type `text`, `number` or `date`. A field the class already has (its own or inherited), a reserved field or a field named twice is refused (`field_exists` for the first). The accept appends the field lines and keeps the rest of the class. Accepting fields on a class that had none turns on field warnings for it.
- **`merge_into`** on a class retire names the survivor, by chunk id or name. Both classes must be in force, not retired, different and leaves. This is checked when filed and again on accept.
- **An instance add** (`section: instances`) with `meaning`, `evidence` or `signal: recurring_subject` files a structured proposal whose only directive is `@a`, equal to its parent class. On accept the body is `@a <class>` above the meaning, never the evidence. A plain instance add files as before.

A run files at most 10 open proposals, entry and change proposals counted together.

**Merging two classes.** Accepting a retire with `merge_into` merges the class into its survivor; it never just retires it. The plan shows it as `{"op": "merge", "entry": B, "into": A}` with a `class_merge` job block: the rows per step and the identity collisions in every scope. A merge is never risk `none`. Plan it directly on any transport (`into` on HTTP and MCP changes, gRPC `OntologyChange.into`, TS `OntologyMergeChange`, a Python change dict). A relation or instance merge is refused `listed_only`; merge two subjects with `merge_subjects` instead. Two concepts of one scheme merge too, with a `concept_merge` job (see "Merging two concepts of a scheme" below).

The accept, under the plan's fingerprint:
1. plans the merge again, and refuses it on any collision or an incomplete count (`rename_job_pending`). Merge the colliding subjects first.
2. retires B. From then on no new row may be typed B, in any scope (`entry_retired`).
3. runs the job, which moves every stored row from B (and B's former name) to A exactly as a class rename does: types, identity and subject keys (with aliases), ontology mentions, annotations, statistics and classification records. It runs in slices under the `ontology-rename` lease and is resumed like a rename (`GET /v1/_ontology/job`, `POST /v1/_ontology/job/resume`).
4. finishes. If A has no `@renamed_from`, B's entry is deleted and `@renamed_from B` is written on A, so writes under B resolve to A (`alias: written` on the job). Otherwise B stays as a retired tombstone (`alias: not_written`). Either way the job takes an `apply` release.

#### Merging two concepts of a scheme (RFC HU P3)

Two concepts of one scheme that mean the same thing can be merged: A folds into B. The plan op is the class merge's, `{"op": "merge", "entry": A, "into": B}`, with two concepts' chunk ids. It is planned on any transport, like any other change.

**What a merge does.**
- A's own placements (its `subject` statements, asserted or proposed) move to B. Each is copied to B, with `attributes.revision_of` naming the original, and the original is expired with reason `merged`. The copy keeps the status, method and ruling. A document already placed on B gets no copy: its statement to A is only expired.
- A's narrower concepts move under B. They keep their own placements.
- Every tag at A or under it becomes B's, with the same rest, in the tenant scope and in every user and agent scope (`topics/risk/credit-risk` becomes `topics/reporting/credit-risk`). Classification records' proposed tags move too.
- A is retired, with `@merged_into <B's chunk id>`. It is never deleted.

A placement whose copy would take a key an expired or rejected statement already holds stays on A. The merge does not overrule a ruling. The plan counts these as `placements_left`.

**What is checked,** when it is planned and again when it is applied. Both are concepts in force of the same scheme, and they differ. B is not under A. Neither A, anything under A, nor B carries `@locked`, and the scheme is neither `@locked` nor `@origin adopted` (refused `entry_locked`). No narrower concept of A has the name of one already under B. A retired concept is refused `entry_retired`.

**The plan.** Besides the usual counts, a concept merge counts `placements` (by status), `placements_already_on_into` (those only expired), `placements_left` and `narrower_concepts`. Its `job` block has kind `concept_merge`, the tag move, and the rows per step: `narrower`, `placements`, then the tag steps per scope. A merge is never risk `none`, so applying one always needs the plan's fingerprint. Run with `run_questions`, the plan treats A as going out of force, as a retire does.

**Applying it.** The operator sends `update_chunk` on A with `merge_into` (B's chunk id) and `plan_fingerprint`, and nothing else to write: `POST /v1/_document`, or the MCP `document` tool. A missing fingerprint is refused `plan_required`, an old one `plan_stale`. It is the operator's only: an agent cannot merge concepts. The answer carries `merge_job`, the job's state.

**The job.** It runs like a class merge's: one ontology job at a time per tenant, resumable, and reported by the job status route. It retires A first, then moves the narrower concepts, re-points the placements, and moves the tags. When it is done it takes an `apply` release. The audit log records `ontology_change_applied` with op `merge`.

**Finding what a merge did.** The job row (kind `concept_merge`, entry A), A's `@merged_into`, the statements expired with `judge_reason` `merged` and `judged_by` the job's id, and the copies, each naming its original in `attributes.revision_of`.

**Rolling a merge back.** A release rollback to a release taken before the merge undoes the merge, placements included. The rollback unretires A, drops its `@merged_into`, and moves A's narrower concepts back under it; their tags follow by the ordinary re-tag job. Its plan also carries one fixed change of op `unmerge` for each concept merge recorded since the release, newest first, with a `concept_unmerge` job block. The unmerge finds what the merge did by the markers above, never by guessing. For each statement the merge expired:
- If its document or chunk was deleted since the merge, it is never re-lived, and its copy is left as it is. These are counted as `placements_deleted`.
- If its copy on B is still live, with the status the original had, the original is re-lived with the judge fields the copy kept. The copy is expired with reason `unmerged`, `judged_by` the unmerge job.
- If no copy was made (the document was already on B) and the document is still on B, the original is re-lived. B's placement stays.
- If anything changed since the merge, both stay as they are. That covers a copy that was removed, expired, rejected, accepted or deleted, and a document that left B. The later ruling on B is the newest word on that placement. These are counted as `placements_changed_since` and sampled.

The plan counts `placements_restored` (by status), `placements_on_into_expired`, `placements_changed_since`, `placements_deleted`, `tags_restored` (tenant scope) and `tags_not_restored` (user and agent scopes).

**Tags after a rollback.** In the tenant scope, a restored document's tag of B goes back to A's. While the document is still on B, it keeps B's tag and gets A's as well. The merge recorded no tag row in user and agent scopes, so a document there tagged B cannot be told from one that was on B all along: those tags stay on B. The plan counts the rows tagged B there as `tags_not_restored`, those that were on B all along included, and its note says so. Re-tag them by hand.

**When the rollback is refused.** The plan is refused (`invalid`), and nothing is written, in three cases:
- the merge job, or an unmerge of it, is unfinished: finish it first with the job resume;
- a concept the rollback unretires carries `@merged_into`, and no finished merge of it into that concept is recorded since the release. The placements could not be found, so the rollback would strand them on B;
- A was deleted after the merge: restore it first, since its placements would otherwise be put back on a deleted chunk.

**An interrupted rollback.** The unmerge job runs like the merge's: one ontology job at a time, under the same lease, resumable from where it stopped (`POST /v1/_ontology/job/resume`). Running it again changes nothing. If the job cannot start after the rollback's other writes, the rollback answers `partially_applied`. Plan the rollback again: the new plan holds the unmerge alone. If that one cannot start either, nothing is written and the answer is `unavailable`: try again. The rollback's answer lists the unmerge job under `rename_jobs`.

### Maintain signals on the Health tab (RFC GQ P7.13)

**Health tab: maintain signals.** Besides what the corpus uses and the ontology does not declare, the Health tab can show the four signals kb/ontologist uses to maintain an ontology in force. They are read on request: press **Check**. The read walks a plan per old entry, so the page never runs it on load. The tab is always shown to an operator, with no count or warning when nothing is found.

- *Recurring subjects* are tenant-scope subjects of a class that already has instances, which at least three other documents point at and no instance stands for. They are candidates for an instance.
- *Undeclared fields* lists, per class, the fields its newest tenant-scope chunks carry that the class does not declare, with the type their values suggest.
- *Near duplicates* pairs classes whose names normalise to one word or match an `@alt`. Each pair is shown as a retire of one class merged into the other, with each side's rows and dependents. Relation and instance pairs are only listed.
- *Unused entries* are entries at least 90 days old on which a plan of their retirement finds nothing resting. When the count could not cover every scope, none is listed, and the card says why.

Every card shows ids, names and counts only. A proposal kb/ontologist files from one of these signals shows its signal, the quotes it rests on, the fields a class edit would add or the class a retire would merge into, and the run that filed it.

**API.** `GET /v1/_ontology?signals=all` (operator only) adds `recurring_subjects`, `undeclared_fields`, `near_duplicates` and `unused_entries` to `signals`, exactly as Document `op=ontology_signals` answers them when `signals` names all four. Without the parameter the answer is unchanged. Any other value is refused with `400 invalid_signals` before the read. A member's answer carries no `signals`.

### Node statistics — `node_stats` (RFC GM)

Each node of the tenant's taxonomy — every concept of every scheme, and every document class — can carry statistics about the documents filed under it. `Document op=node_stats` keeps them; `describe_ontology` with `with_stats: true` reads them.

**Members** are whole documents: a concept's are the documents with a live `subject` statement (or one of a narrower kind) to it or to a narrower concept, each counted once — the same documents `with_counts` counts and `search concept:<tag>` draws from; a class's are the documents of that type and, in a confirmed ontology, of its subclasses.

**Only what everyone may read.** A node's members are only the documents every member of the tenant may read. A document the tenant's access-control rules keep from some member (a deny bound to a group, a user, a token or the whole tenant) is in no node's figures: not counted, not an exemplar, not in the terms, not in a series. A member whose document annotation is metadata-only (a catalogue record annotated without its content) is counted but left out of the centroid, the exemplars and the terms. A row stored before this rule reads `stale` and is computed again.

**What is kept.** Every node gets its member counts. Where the store keeps vectors (Postgres with pgvector) and an embedder is configured, a node with at least three members that have a document-level annotation also gets a centroid of their annotation vectors (stored, never returned), its `spread` (mean cosine distance to the centroid), three `exemplars` (the members nearest it), three `siblings` (the nodes under the same parent nearest by centroid) and up to ten `terms` (words frequent in the members' briefs and abstracts and rare in the siblings'). Elsewhere a row keeps counts only, and the answer says why. `compute` also appends the taxonomy's series per node and period (count, share, shift, unplaced), which `measure` reads; a stored series row is never overwritten.

**Staleness.** A row is stale when its node's definition (name, meaning line, place in the scheme), its member set, a member's annotation (its inputs or its text) or the embed model changed since it was computed. An ontology edit to another node marks nothing stale.

**The op.** `node_stats {mode, scheme?}` always works on the tenant scope, whatever `scope` the call names. Five modes:

| `mode` | writes | does |
|---|---|---|
| `report` (default) | nothing | every node with its status (`fresh`, `stale`, `missing`) and why |
| `compute` | node rows and series | recomputes the stale and missing nodes; removes rows of nodes no longer in force (only without `scheme`) |
| `misfits` | proposals, only with `propose` | documents nearer a sibling concept than their own |
| `growth` | nothing | concepts ranked by recent growth, quiet nodes, rising unplaced periods |
| `split` | proposals, only with `propose` | recurring groups inside a concept or among unplaced things, and siblings to merge |

The last three are described in the next section. Any mode may be run by an operator, or by a code agent granted `statement_methods` that holds the tenant scope and may read every document in it; anyone else gets `node_stats: permission: …`. A node's figures are drawn from every member, so all modes are gated alike. The background sweeper `memory.node_stats` (off by default; see the Configuration guide, 9p) runs `compute` on every tenant scope with an ontology. It does not run misfits, growth or split.

**Reading.** `describe_ontology with_stats: true` (which implies `with_counts`) adds `stats` to each concept and document class that has a stored row: `{members, members_with_vector, spread?, exemplars [{document_id, title}], siblings, terms, computed_at, stale, recomputing?}`, and `series` with the node's latest count, share and trend. Because the figures leave out every document some member may not read, they are the same for every reader; nothing is withheld from a reader with access-control limits. `recomputing` says the members changed since the row was stored, so only today's member count is served until the next pass. The plain counts beside `stats` stay the caller's own: the documents that caller may read. Vectors and centroids are never returned by any op.

### Misfits, growth and splits — `node_stats` modes

Three modes of `node_stats` read the taxonomy for upkeep: where a placement is missing, where the taxonomy needs to grow, and which concepts hold two topics or say the same thing. They read the figures `compute` stored, so the same access rule holds: only documents every member of the tenant may read are compared, counted or listed. None of them changes the ontology or moves a document. What they file are proposals, inert until someone rules on them.

**Who may file.** `misfits` and `split` file only with `propose: true`. Filing is for an operator, or a run whose `statement_methods` lists `rule` — whoever could stamp a `rule:` method itself. Any other caller gets `method_not_granted` for `propose` and may still read the answer. `propose` with `report`, `compute` or `growth` is refused (`node_stats: propose is taken only with mode misfits or split`).

**Misfits — a placement that is missing.** `{"op": "node_stats", "mode": "misfits", "scheme": "topics"}` lists each member document whose annotation vector is nearer a sibling concept's centroid than its own concept's (computed without it) by more than the margin, **0.05**. Siblings are the concepts under the same broader concept, or a scheme's top level; centroids at different depths are not compared, and neither are document classes. Each misfit names the document, its concept, the nearer concept, both similarities and the `margin`; `count` is the whole count, the list holds at most 200. A member whose stored vector cannot be compared (all zero, not finite, another dimension) is left out and counted in `members_skipped`; a sibling group the comparison fails on is named in `issues` and the rest is answered. Without vectors (SQLite, or no embedder) `vectors` is false, `note` says why, and nothing is listed.

With `propose: true` it files, largest margin first, a `subject` proposal from the document to the nearer concept: method `rule:centroid`, confidence the margin, the document's title as evidence, through `propose_statement`, so the review policy routes it. At most `limit` per call (default 20, at most 100). A proposal **adds** a topic; the document keeps the placement it has. It never re-files a placement any reviewer rejected for that document (a person, a judge or a review policy), nor one already proposed or live. Every filing lands `proposed`: `@auto_assert` never asserts it, and only the tenant's Review section can rule on it at filing. `skipped` says why a misfit was not filed: `rejected`, `exists`, `cap`, `duplicate` or `refused:<code>`. Before using `propose` on a tenant, route `kind:subject method:rule:centroid` to the judge in recommend mode, so the first batch is read before anything is ruled.

**Growth — where to grow, what went quiet.** `{"op": "node_stats", "mode": "growth", "quiet_periods": 3}` reads the stored `count` and `unplaced` series and writes nothing. It needs no vectors, so it runs on SQLite too. Windows are counted in each node's own period (its scheme's `@period`, else months), ending in the period that holds now; a member dated later counts in no window. `quiet_periods` is how many periods count as recent (default 6, 1 to 120; refused with any other mode). The answer has three lists, each at most 200:

- `candidates` — concepts with members dated in the recent window, ranked by `growth` (recent members less those of the window before), then `recent`, then size. These are where narrower concepts are most likely needed.
- `quiet` — concepts and classes with members but none in the recent window, with `last_period` and `periods_since`. Reported only: nothing retires a node.
- `unplaced` — per scheme, its unplaced periods, those whose unplaced share rose (`rising`) first. A rising period lists up to 50 of its unplaced `documents`: the things to group first.

Growth reads what `compute` stored. `series_stale` and `series_missing` count the points that are behind the documents, a node with no stored point is not judged, and `note` says to run `compute` first.

**Split — two topics in one concept, a topic nobody declared, two concepts that are one.** `{"op": "node_stats", "mode": "split", "scheme": "topics"}` clusters with k-means (k from 2 to 4) and reports three kinds of candidate. It needs vectors; elsewhere `vectors` is false and nothing is listed.

- `splits` — each concept with at least **20 direct members** that have a vector (documents placed on it and on none of its narrower concepts), whose clustering kept two groups or more. A group is listed only when it **recurs**: the members are clustered again four times, each time a random 80% of them with another seed, and every one of the 5 runs must find a group sharing at least three quarters of its members (Jaccard 0.75). Groups that do not recur are counted in `not_recurring` and never proposed.
- `unplaced` — per scheme, the things it projects that no concept holds (rising periods first, at most 2000), grouped the same way when there are at least 20. A thing less than **0.5** similar to its group's centre stays unplaced, as does every thing of a group that does not recur; `stays_unplaced` lists them. A group goes under the scheme's nearest concept by centroid when that is at least 0.5 alike, else at the top of the scheme.
- `merges` — sibling concepts whose centroids are at least **0.95** alike. The one with fewer members would be retired into the other. Each concept is in at most one merge, most alike first.

Each group carries a suggested `name` (its first distinctive terms), its `terms`, `exemplars` and up to 50 `documents` with titles and briefs. A call runs at most 100 clusterings within two minutes and clusters at most 2000 members of a node; past the budget it stops, sets `truncated` and says so in `note` — pass `scheme` to cover the rest. The thresholds 0.5 and 0.95, like the 0.05 misfit margin, depend on the embedding model and are not measured yet: read a report on your own corpus before filing.

`node_stats` makes no model call, so no model has checked a group: `model_check` says so. A group is meant to be filed only when a model grouping of its documents' subtopic labels finds it too, and each group lists the documents that step reads. No shipped agent runs that step yet (`kb/taxonomist` generates whole schemes from briefs and does not call `split`), so `propose: true` files every recurring group: read the report first. With `propose: true` the call files in answer order, at most `limit` (default 10, at most 50), through `propose_entity`: each group as a proposed concept under its parent (`section: schemes`), its body saying where it came from and that no model checked it; each merge as a retire proposal of the smaller concept (`change: retire`), its body naming the concept it merges into. The operator plans a retire proposal by its id and accepts it with the plan's fingerprint (see "Locking, planning and accepting a change"). Moving documents under a new concept is never filed: they can be placed only once it is in force, and misfits and `classify` then pick it up. A split keeps the original concept, its id, its members and its series. `skipped` says why nothing was filed: `exists`, `rejected`, `duplicate`, `fixed`, `cap` or `refused:<code>`.

**Adopted and locked concepts.** In `growth` and `split`, a concept of an `@origin adopted` scheme, or one that is `@locked`, carries `fixed` (`adopted` or `locked`). A merge that would retire it is reported and never filed. A local concept may still be proposed under it.

### Walking the taxonomy — topic chains, `place`, topic search and baselines

Once documents are placed under concepts, an agent can move through the taxonomy as it moves through folders: up from a hit to its topics, across to a topic's other members, and over a set of hits to the topic they share. Each move below is a read, behind an option or op that leaves every other answer unchanged.

**Up: a hit's topic chain.** `lineage` with `with_memberships: true` adds `memberships {classes, concepts, issues?}` to the usual sections, document and folders:

- `classes` — the document's class chain, its own type first, then each broader class to the root.
- `concepts` — per taxonomy, one chain per live placement: the placed concept first, then each broader concept to the top of the scheme, each with its `brief`. Proposals make no chain. A concept that is only above another placement is part of that chain.

`{"op": "lineage", "scope": "tenant", "id": "<chunk id>", "with_memberships": true}`. To step sideways to a concept's other members, `search` with `concept` set to its tag. `memberships` is the same question for one document by id; `get_document with_memberships` adds it to a document read.

**Over a set: `place`.** `place` answers "what are these about, together?" for a handful of documents, usually the hits of a search. Pass `document_ids` (at most 50) or `query` (the documents of the top `limit` hits, default 10, at most 50) — exactly one of the two. For each taxonomy it names the lowest concept that covers at least `min_share` of the set (default 0.6, above 0 and at most 1, not strict: 0.6 of five is three); when no concept does but the taxonomy as a whole does, the scheme itself (`level: "scheme"`); when not even that, no `node` — the set is spread, so say so. `class` is the lowest class covering the share. A document counts under a concept when `search` with `concept` would return it; proposals count nowhere. Lowest means deepest; ties go to the node covering more documents, then the name.

`{"op": "place", "scope": "tenant", "query": "outsourcing of critical functions", "limit": 10}` returns `{documents, min_share, class?, taxonomies: [{scheme, members, share, node?}], not_found?, issues?}`. Errors: `place: pass document_ids or query, not both`, `place: min_share must be above 0 and at most 1`, `place: at most 50 documents`.

**Ranking the topics themselves.** Every scheme, concept and declared document class has an annotation in the ontology document. `search` with `annotations: "only"` and `annotation_levels: ["concept"]` (or `scheme`, `class`) ranks those nodes for a question about an area, so "what do we hold on X" can find the topic, not only passages. The default levels stay `branch`, `document` and `path`: a node is ranked only when its level is named. A node with no member never ranks. A node annotation written before this release gets a search row the next time it is written.

**The trend beside a summary.** With `with_summary: true`, a row that is a concept or a declared document class in the tenant scope (from `get_chunk`, `search` and the other summary reads) also carries `series`: the node's latest count, share and trend, as `describe_ontology with_stats` gives it. It is never written into the annotation text, and an answer without a node row is unchanged.

**What the matches are about: facet baselines.** `search` with `facets` and `baseline: true` weighs each facet value against the whole corpus. Each value gains `corpus` (the documents you may read in the scope that have it), `share` (`count` / `documents_counted`), `corpus_share` (`corpus` / `corpus_documents`) and `log_ratio` (ln of `share` over `corpus_share`, smoothed, capped at ±3). A large positive `log_ratio` names what the matches are about — a topic holding 2% of the corpus and 60% of the matches; a large count with `log_ratio` near 0 is only a large value. `corpus` is counted by each facet's own rule (a concept: documents placed on it directly) over the whole scope, not the search's filters, as of now. `baseline` without `facets` is refused: `search: baseline is taken with facets`.

**What changed.** `measure` with `measure: share`, `from`/`to` (the range looked at) and `compare: {from, to}` (the baseline range) orders the concepts by the log-ratio of their share in the two ranges (smoothed by half a member, capped at ±3), largest move first. It reads the series `node_stats compute` stored; nothing is listed before a compute.

**What is withheld.** Every count in these moves is over documents the caller may read. In `place`, an id you may not read is answered exactly as a missing one, in `not_found`. Classes above a document's own type, concept chains, taxonomies and node ids are the ontology's text: a caller who may not read the ontology document gets the own type alone and an issue saying why. Node briefs need the `tenant` scope, and a node hit or brief is shown only where `get_annotation` would show it.

The knowledge-base bundle's `kb/walker` uses none of these taxonomy moves. A measurement (2026-11-20) found its topic, `place` and baseline moves lowered overview recall while most documents were still unplaced, so they were taken out of its prompt. Its last one, `measure` with `compare` for "what changed in X", went too: in a later measurement (2026-11-26) the walker never called it, and listed the period's documents by date with `query_documents` instead. The ops themselves stay for any agent to call.

### Taxonomy trees — a scheme as a document tree (RFC HU)

A scheme can be read the way a folder is: one level at a time, its narrower concepts with how many documents sit under each, then the documents placed on it. The documents stay where they are filed; a scheme is another tree over the same documents, and a document placed under two concepts appears under both.

**The route.** `GET /v1/_ontology/schemes/tree?scheme=<name>&node=<concept>&after=&limit=&include_proposed=` (MCP `ontology op=tree`, with the same arguments; the gRPC `OntologySchemeTree` RPC; the TS client's `ontologySchemeTree` and the Python client's `ontology_scheme_tree`) reads one level of a scheme of the tenant's confirmed ontology:

- `node` omitted: the scheme's top. `children` are its top concepts, `documents` is empty.
- `node` a concept's chunk id or tag (`topics/money-and-tax`): `children` are its narrower concepts and `documents` the documents placed on it.
- `node=(unplaced)`: the documents of the classes the scheme arranges (its `@projects` and their subclasses, or every document class) that no concept of it holds. An untyped or operational document, and the ontology document itself, are never listed.

The answer is `{tenant, scheme: {name, chunk_id, domain, origin, retired, members, unplaced}, node: {chunk_id, tag, name, members, direct_members, has_children, retired}, children: [the same, per concept, in the scheme's order], documents: [{document_id, title, type, path, brief, placement: {status, method, confidence}, also}], next_cursor}`.

- `members` counts the documents at a node or under it, each once: exactly what `describe_ontology with_counts` counts and what `search` with `concept` returns. `direct_members` counts those placed on the node itself.
- `documents` lists only the direct ones, by document id, `limit` at a time (default 100, at most 500); pass `next_cursor` back as `after` for the next page. The cursor pages `documents` only: `children` is always the node's whole list. A document placed on a narrower concept is counted at the broader one and listed only where it is placed.
- `path` is the document's first Path name, `brief` its document annotation, `placement` the statement placing it on the node (asserted before proposed, then the most confident), and `also` the tags of the scheme's other concepts it is placed on.
- `include_proposed=true` also lists documents placed on the node by a proposal, with `placement.status: proposed`, so a reviewer sees what an `assign` or `classify` pass would add. Counts never include proposals.

**Who may read it.** The HTTP route and the gRPC RPC are open to the same callers as `GET /v1/_ontology`, members included; the MCP op, like the rest of the `ontology` tool, needs `substrate:tenant`. Every count and row is over the documents the caller may read, and the caller must be able to read the ontology document. An admin may name another tenant with `?tenant=` (MCP and gRPC `tenant`).

**Refusals.** `400 invalid_scheme` (no scheme), `invalid_limit`, `invalid_include_proposed`; `403 forbidden` (the ontology document is not readable, or no tenant scope); `404 scheme_not_found` (no scheme of that name in a confirmed ontology), `node_not_found`; `503 ontology_unavailable` (no SQL Memory, or the ontology could not be read completely: retry). Over gRPC each is the ErrorInfo reason, with INVALID_ARGUMENT, PERMISSION_DENIED, NOT_FOUND and UNAVAILABLE for those statuses; there `limit` 0 is the default, as proto3 cannot tell it from an unset one.

**The Path mount.** In the tenant Path tree, `/taxonomies` shows every scheme of the confirmed ontology as folders, so an agent walks a taxonomy with `path op=ls` and `resolve` as it walks folders, on every transport the Path tool has:

```
/taxonomies/<scheme>/                      top concepts, and _unplaced
/taxonomies/<scheme>/<concept>/…/          narrower concepts, then the documents placed on it
/taxonomies/<scheme>/_unplaced/            the documents the scheme arranges that no concept holds
```

- A folder is named from its concept's tag segment, cut to the characters a Path segment takes (lower-case letters, digits, `-`, `_`). When two siblings come out alike, or a name comes out empty (a name in another alphabet), both carry `_` and their chunk id's first eight characters.
- A document entry names the real document (`resource_ref.document_id`, never a copy). Its name is its own Path name's last segment, or its title cut the same way, then `.` and its id's first twelve characters (`/taxonomies/topics/risk/note.3f9a2c1b7d4e`). A document placed on two concepts is listed in both folders, under one id.
- Each entry carries `taxonomy`: a folder its scheme, chunk id, tag, name, `members` and `direct_members` (as the tree route counts them); a document its title, type, own `path`, `placement` and `also`. `with_counts` puts `members` in `documents`; `with_summary` adds documents' briefs.
- A folder lists its concept folders by name on the first page, then its documents in id order, `limit` at a time (at most 500); `next_cursor` carries on with the documents. `ls` is one level at a time: `recursive` is refused under `/taxonomies`, and a recursive listing elsewhere does not descend into the mount. The listing filters (`name_contains`, `type`, `status`) are not taken there.
- Nothing is stored: every answer is computed from the ontology and the live placements, with the tree route's rules on what the caller may read. A caller that may not read the ontology document sees no `/taxonomies`.
- **Read-only.** `mkdir`, `mv`, `rm`, and naming a document there (`create_document`, `import_md` or `set_path` with a `path`, `copy_documents` / `move_documents` into it, Memory `set` with a `path`) are refused with `read_only_mount`. To change what is under a concept, change the placements or the scheme. A name directly under `/taxonomies` starting with a dot is ordinary: the taxonomy studio keeps its drafts at `/taxonomies/.drafts/`.
- The mount is the tenant scope's only: in a user's or an agent's own tree `/taxonomies` is an ordinary name.

### Placing documents in bulk (RFC HU)

The tree shows where documents are placed; the placements route changes it, many documents at once. A placement is a `subject` statement from a document to a concept, the statement the tree, the counts and `search` with `concept` all read. The route writes the same statements `link_chunks`, the expiry and the review rulings write, so nothing new is stored and the review queue sees what it always saw.

**The route.** `POST /v1/_ontology/placements` with `{scheme, changes: [{document_id, add?, remove?}], dry_run?}` (MCP `ontology op=placements`, with the change list as `placements`; the gRPC `OntologyPlacements` RPC; the TS client's `ontologyPlacements` and the Python client's `ontology_placements`) changes the placements of one scheme of the tenant's confirmed ontology:

- `changes` holds 1 to 500 changes. Each names a tenant document and a concept to `add` it under, one to `remove` it from, or both, which is a move. A concept is its chunk id or its tag (`topics/money-and-tax`).
- **add.** An asserted `subject` statement from the document's root to the concept, method `manual`. If the document already holds a proposed placement on that concept, that proposal is accepted instead, by the ordinary ruling, and no second row is written. If it already holds an asserted one, the outcome is `exists` and nothing is written. A placement removed earlier comes back as the same statement.
- **remove.** A live asserted placement is expired with reason `removed`, judged by the caller. A proposed one is rejected. If there is none, the outcome is `absent`.
- **move.** The add is made first, then the remove. The outcome is `moved` when the remove took a placement away, and the two halves are reported in `add_outcome` and `remove_outcome`.
- `dry_run: true` reads the same state and answers the same outcomes, writing nothing.

The answer is `{tenant, scheme, dry_run, results: [{index, document_id, add, remove, outcome, reason, detail, add_outcome, remove_outcome, statement_id}], counts}`, one result per change in the request's order, and `counts` by outcome. It carries ids, tags and outcomes, never a title or a body.

**Each change stands alone.** A change that cannot be made is `refused` with a `reason`, and the others go on:

- `invalid`: no `document_id`, neither `add` nor `remove`, or the same concept for both.
- `not_found`: no such tenant document, or no concept of that scheme by that id or tag.
- `forbidden`: the caller's access-control rules do not let it read the document, or write the statement (`link` on the document and on the concept's document; `propose` for a run).
- `not_projected`: the scheme names the classes it arranges (`@projects`), and the document is not of one of them or their subclasses. A scheme with no `@projects` takes any document.
- `retired`: an `add` to a concept that is retired, or whose scheme is. A remove, and the remove half of a move, are made there: taking documents off a retired concept is cleanup.
- `run_plane`: a remove or a move from inside a run (below).
- `statement_rejected`: a run proposing a placement an operator rejected.
- `write_refused`: the statement write refused it for another reason, named in `detail`.

**Who may call it.** An admin or a tenant operator (`substrate:tenant`), off the run plane. The HTTP route asks `write` on documents and is not on the member path, and the MCP op and the gRPC RPC are gated the same way. A member is refused the whole call. An admin may name another tenant with `?tenant=` (MCP and gRPC `tenant`). A token held to the run plane is refused too. The shared code also holds the rule for a call made inside a run, though no transport carries one there today: only an agent granted `statement_methods: [rule]` may place documents, and only by proposal. Each add is filed as a proposed placement with method `rule:placements`, for an operator to rule on, and a remove or a move is refused `run_plane`. Any other run is refused the whole call.

**Audit.** A call that wrote leaves one `placement_changed` record: the scheme and the counts by outcome, never a title or a document id. Each removal also names the caller in its statement's `judged_by`.

**Refusals of the whole call.** `400 invalid_body`, or `invalid_request` (no scheme, or not 1 to 500 changes); `403 forbidden` (not an operator, the ontology document is not readable, or no tenant scope); `404 scheme_not_found` (no scheme of that name in a confirmed ontology); `503 ontology_unavailable` (no SQL Memory, or the ontology could not be read completely: retry); `500 ontology_write_failed`. Over gRPC each is the ErrorInfo reason, with INVALID_ARGUMENT, PERMISSION_DENIED, NOT_FOUND, UNAVAILABLE and INTERNAL. A store fault partway through leaves the changes before it made: read the tree again before retrying.

### Editing a taxonomy on the Ontology page (RFC HU P3)

A scheme's entry on the Ontology page has two tabs, **Details** and **Tree**. The Tree tab shows the scheme as the taxonomy tree above: one level at a time, each concept with the documents at it or under it, proposed placements listed and marked. Selecting a concept lists the documents placed on it, each with the scheme's other concepts it is also in. A member sees the tree; only an operator sees the gestures.

**Gestures.**

| gesture | how | what is sent |
|---|---|---|
| rename | **Rename** | a plan of `rename`, then `update_chunk` with the new title and the plan's fingerprint |
| move | drag the concept onto another, or onto the scheme's row for the top; or **Move to…** | a plan of `move`, then `move_chunk` with the fingerprint |
| merge | drag with **Alt** held; or **Merge into…** | a plan of `merge`, then `update_chunk` with `merge_into` and the fingerprint (see "Merging two concepts of a scheme") |
| retire | **Retire** | a plan of `retire`, then the retire with the fingerprint |
| add | **Add concept** | `create_chunk` under the selected concept, or at the scheme's top |
| split | **Split…** | new concepts under the split one, then one placements call moving the chosen documents |

Before a planned gesture is applied, the page shows the plan: the risk, the counts of what rests on the concept, the server's notes and any competency question that would stop passing. Declining sends nothing. A plan gone stale before the apply is planned again once, and shown again. A concept added is a new entry nothing rests on, so it needs no plan. A plan the runtime refuses is shown with its reason, and nothing is applied.

**Keyboard.** Every drag has a picker: **Move to…** lists the top of the scheme and every concept outside the concept's own subtree; **Merge into…** lists the same concepts less any locked one. The tree itself moves with the arrow keys, as the other trees do.

**Split.** Name the new narrower concepts, then choose, for each document placed on the concept, the new concept it goes to, or leave it where it is. **Suggest groups** fills the names and the choices from `node_stats` mode `split`, the recurring groups of the concept's documents. The split is not one change: the new concepts are added first, then the documents are moved in one placements call. If that call fails, the new concepts stay, empty, and the page says so; move the documents again.

**Placements.** The documents listed under the selected concept are edited in place:

| gesture | how | what is sent |
|---|---|---|
| add | drag a document onto another concept; or pick documents and **Add to…** | one placements call, each change `add` |
| move | drag with **Alt** held; or pick documents and **Move to…** | one placements call, each change `add` and `remove` (the selected concept) |
| remove | **Remove** on a document, or on the picked ones | one placements call, each change `remove` |
| accept | **Accept** on a proposed placement | `/v1/_statements/rule` with the statement's id, action `accept` |
| reject | **Reject** on a proposed placement, with the reason the ruling asks for | `/v1/_statements/rule` with the statement's id, action `reject` and the reason |

Dragging a picked document carries every picked one. **Pick all** picks the documents shown (one page). **Add to…** and **Move to…** list every concept of the scheme in force but the selected one: a document may sit on a concept and on a broader or narrower one. A placements call is sent first as a dry run, and the page shows what each change would come to. Declining sends nothing, and a dry run with nothing to write (every change refused, already there or not there) is not sent again. Each change is made or refused on its own: a refused one is shown on its document with the runtime's reason and detail, and the others are made. Removing a proposed placement rejects it, so a proposed placement offers **Accept** and **Reject** instead of **Remove**. An accept or reject is a ruling of the review queue, the same as on the Review page: its dry run must find the statement, and a ruling the runtime refuses is shown on the document.

**What is offered.** A concept that is locked (`@locked`, on it or on a broader concept), retired, or in a scheme that is locked or adopted (`@origin adopted`) shows rename, move, merge, split and retire disabled, with the reason. A concept may still be added under an adopted scheme's concepts. The runtime checks every gesture again; the page's rules only spare a refusal.

### Lenses — a scheme in its own section of the embedding space (RFC HU P4)

A document's vector mixes everything the document is: its subject, its form, its jurisdiction, its audience. A scheme built for one point of view should arrange documents by the part of that mixture the point of view cares about. A **lens** names that part, and a scheme that names a lens has its statistics computed in it: centroids, spread, siblings, misfits, split, assign, the `shift` series and the centroid side of `classify`'s concept candidates.

**Declaring a lens.** A `Lenses` section of the ontology (`@section lenses`) holds one heading per lens:

```
## Lenses
@section lenses

### shape
What kind of document it is, whatever its subject.
@kind subspace
@anchors an internal memo to colleagues
@anchors a formal letter to an outside party
@anchors meeting minutes
@excluding topics
```

- `@kind subspace` or `@kind raw` is required. A raw lens is the document vector as it is, the behaviour of a scheme with no lens.
- `@anchors <text>`, one per line, 2 to 64 of them, each at most 500 characters and none given twice: a subspace lens is the span of their embeddings.
- `@excluding <scheme>` removes that scheme's directions first (the centroids of its concepts, over their members' raw vectors), so the lens's clusters are orthogonal to a taxonomy already in force.
- `@locked`, as in the other sections.

Any issue takes the lens out of force: a missing or unknown kind, anchors on a raw lens, too few or too many anchors, an unknown directive, a chunk nested under the lens, a name an earlier lens already took, `@excluding` naming no scheme. A lens is an entry of the ontology: planned, locked, retired, released and rolled back like any other, and part of the content version.

**Naming it on a scheme.** `@lens <name>` on a scheme's entry. Without it the scheme uses the raw lens. A `@lens` naming an unknown, retired or out-of-force lens, or a lens that excludes that same scheme, is an issue on the scheme.

**The basis.** For a subspace lens the server keeps a basis per lens and embed model in the tenant's SQL Memory (`lens_basis`, the current and previous versions): the anchors' span with the corpus mean removed, scaled so each direction has unit spread over the corpus. A lens maps a vector to one of the same dimension, so every comparison keeps working. The basis is fitted at the start of a full `node_stats mode=compute` pass (and the scheduled pass), and fitted again when there is none for the current model, when the lens's declaration or the excluded scheme's concepts change, or when the corpus has grown or shrunk by at least 50 documents and 10%. `node_stats` reports each lens as fitted, kept or skipped, with the reason. The same pass deletes the stored bases of every lens the confirmed ontology no longer declares, and lists them as `pruned`. A lens that is still declared keeps its bases, even when it is retired or out of force.

**Statistics in a lens.** A scheme's nodes are computed in its lens; a class node is always raw. A node's stats carry `lens` and `lens_version` (in `node_stats` and `describe_ontology with_stats`), absent for a raw node, whose numbers are unchanged. A new basis version makes the scheme's nodes stale with `lens_changed`. A scheme whose lens cannot be used (an issue on its `@lens`, or no basis yet) is never computed in raw space under the lens's name: its nodes are reported `lens_unavailable` and left as they were, and misfits, split and assign leave the scheme out with an issue. A plan of a change to a lens lists the stored statistics (`node_stats`) and shift points (`measure_points`, measure `shift`) of the schemes naming it, both as stale. Their count and share points do not depend on the lens, so the plan does not list them.

**Why it matters.** Two concepts that differ only by form (memos and letters on the same subjects) are nearly the same in the raw space; in a lens anchored on form they are far apart, so misfits, assign and split can tell them apart. Different lenses over the same vectors give different neighbourhoods, which is what the clustering of RFC HU P5 builds alternative taxonomies from.

### Clustering a lens into a draft taxonomy (RFC HU P5)

`op=cluster` groups the tenant's documents into clusters, as one lens of the
ontology compares them, and writes the result as a **draft taxonomy**. It
makes no model call: the clusters come from the documents' annotation vectors.
Use it to see how the corpus divides from one point of view before you decide
whether a scheme should follow that division.

**A draft is inert.** The draft is an ordinary, untyped document at
`/taxonomies/.drafts/<name>`, tagged `taxonomy-draft` and `lens/<lens>`. It is
part of no ontology and governs nothing; classify and the annotator skip it.
Rename, merge, move or split its clusters with `op=cluster_edit` (next
section), which keeps each cluster's members and centroid right; a plain
`delete_chunk` or `move_chunk` of a cluster chunk is refused. The taxonomy
changes only when a scheme is proposed and accepted. A draft is never
overwritten: a name already taken is refused `draft_exists`.

**The lens is required.** Name a lens in force in the ontology's Lenses
section. A `raw` lens compares the vectors as they are; a `subspace` lens
compares them in its fitted basis, so run a full `node_stats mode=compute`
(no `scheme`) first. A lens that cannot be used is refused `lens_unavailable`
and nothing is clustered; the call never falls back to raw space under the
lens's name.

**Who and which documents.** The call takes `scope: "tenant"` and is an
operator's, or a code agent's with granted `statement_methods`. The caller must
be able to read every document of the tenant scope. It clusters the documents
every member may read, narrowed by `projects` (classes and their subclasses)
and `under_path` when given. The ontology document and other drafts are never
clustered. Documents without a usable document-level annotation vector are
counted in `skipped`, by reason.

**How it builds the tree.** Level 1 picks k by silhouette (2 to 20) unless you
pass `k`; with `levels` 2 or 3, a cluster with at least twice `min_size`
members (default 10) is clustered again. A cluster is kept only when it
recurs in each of `runs` re-clusterings of 80% subsamples (default 5) and has
at least `min_size` members; the rest of its members go to a `(loose)` bucket.
`seed` (default 1) fixes every random draw, so the same seed on the same corpus
gives the same tree.

**Bounds.** At most 20,000 documents are clustered; above that a sample is
drawn and the rest are routed down the finished tree to the nearest cluster.
Clustering has a two-minute budget: if it ends before level 1 is done, the
answer says `truncated` and nothing is written; a deeper level it cuts is left
out. A draft holds at most 500 cluster chunks.

**Reading the answer.**

- `clusters` — the kept level-1 clusters, largest first, each with a
  suggested `name`, `size`, `stability`, five exemplars, distinctive `terms`
  and its overlap with each scheme compared.
- `overall.silhouette` — about 0.5 even on vectors with no structure. Do not
  read it alone: read it with each cluster's `stability` and with
  `overall.coverage`, the share of documents in a kept level-1 cluster.
- `overall.found` and `overall.kept` per level — how many clusters were found
  and how many survived the stability check.
- `overall.agreement` — the adjusted Rand index of the level-1 clusters
  against each scheme in force. Near 0 means the lens divides the corpus
  differently from that scheme; near 1 means it rebuilds it.
- `corpus`, `clustered`, `routed`, `skipped`, `loose`, and `draft` (its path,
  document id and chunk count) when one was written.

**Comparing drafts.** `compare_drafts` takes up to ten earlier draft paths;
`overall.compare` gives the adjusted Rand index of this call's level-1
clusters against each. Use
it to see whether two lenses divide the corpus in different ways.

**Writing is the default.** `dry_run` defaults to `false`: the call writes the
draft. Pass `dry_run: true` to see the clusters without writing anything.

**Where it cannot run.** Without vectors (SQLite, or no embedder) the call
succeeds with `vectors: false` and a `note`, and nothing is clustered or
written.

**Measuring a lens.** `scripts/measure/hucluster` runs the clusterings of RFC HU §11 against a deployment (two subspace lenses, one `@excluding` lens, two seeds each) and records each exit criterion as found; its README gives the setup.

```json
{"op": "cluster", "scope": "tenant", "lens": "stance", "dry_run": true}
{"op": "cluster", "scope": "tenant", "lens": "stance", "levels": 2, "name": "stance-reports", "projects": ["Report"]}
{"op": "cluster", "scope": "tenant", "lens": "plain", "compare_drafts": ["/taxonomies/.drafts/stance-reports"]}
```

### From a draft to a scheme — the taxonomy studio (RFC HU P6)

A draft becomes a taxonomy in three steps. First you shape its clusters. Then you file it as one scheme proposal. When an operator accepts the proposal, every cluster member gets a placement proposal for the reviewers. The **Knowledge › Taxonomy studio** page and its assistant do all three. Each step is also an ordinary op you can call yourself.

**Editing a draft: `op=cluster_edit`.** It takes `scope: "tenant"`, `draft` (the draft's path or document id) and `action`. It is gated like `op=cluster`.

- `merge` `{from_ids, into_id}`: the members of `from_ids` join `into_id`, whose centroid is recomputed in the draft's lens. The child clusters of `from_ids` move under `into_id`, and the merged chunks are removed. All the clusters must be at one level.
- `move` `{id, new_parent_id}`: re-parents a cluster within the draft, renumbers its subtree's levels (at most 3) and moves the members between the ancestors. A cycle is refused.
- `split` `{id, groups}` or `{id, k}`: makes child clusters from the cluster's loose members, either by the given groups of document ids or by k-means in the lens (`seed` fixes it).
- `rename` `{id, name, meaning?}`.

The chunk writes go through the ordinary ops, so every gate applies. The cluster rows are written last in one transaction, and a failure undoes the chunk writes and fails `cluster_edit_failed`. A lens that was refitted, or whose embed model changed since the draft, is refused `lens_unavailable` before anything is written. Each cluster's members are kept with their margin (the nearest sibling centroid's cosine less the second nearest's), for display.

**Filing a draft as a scheme.** File a scheme proposal with `propose_entity section=schemes` and a draft link:

- the header carries `origin: "generated"`, `lens` (the draft's lens) and `draft` (its path);
- each concept drawn from the draft carries `cluster`, the cluster chunk id it came from.

The link is checked when the proposal is filed and again on accept:

- the draft must be named directly under `/taxonomies/.drafts`;
- every cluster must be a cluster of that draft, named by at most one concept;
- the header's lens must be the draft's lens, and a lens in force.

A draft deleted or a lens retired since filing refuses the accept, with nothing written. On accept, the lens is written as the scheme's `@lens`. The link is kept in the accepted entries' fields (`draft_link` on the scheme, `draft_cluster` on each concept). Every transport accepts a whole scheme: the HTTP route, gRPC `AcceptOntologyChange` and MCP `ontology op=accept` all return `scheme_accepted`.

**Placements after accept.** Accepting a draft-linked scheme starts a background **placements** job, and `scheme_accepted.job` gives its id. The job never asserts. It works through the members of every cluster whose concept is in force:

1. It takes the member's lens vector and the centroids of its concept and that concept's siblings drawn from the draft. If the lens was refitted since clustering, it recomputes each centroid from its members' current vectors.
2. It measures the margin: the nearest centroid's cosine less the second's.
3. Where the nearest is the member's own concept and the margin clears the level's threshold, it files a `subject` proposal with method `rule:cluster` and confidence equal to the margin. The review policy routes it like any rule proposal, and `kb-review` rules on them in bulk.

A member nearer another concept is left unplaced, never filed there. A member that is already placed, already proposed or was rejected there is counted `blocked`, so a second run files nothing new. Only a member's deepest eligible level is filed, because a placement rolls up to the broader concept.

The thresholds are the accept's `margins` per level, given on every transport. The default is level 1 at 0 and level 2 at 0.03: every member nearest its own top concept is proposed, and a level-2 placement needs a lead of 0.03. A negative or null margin turns a level off. Note that node_stats assign's own defaults differ: it leaves level 1 off.

The job's progress shows on the Ontology page with these counts: `filed`, `below_margin`, `not_nearest`, `blocked`, `skipped_no_vector`, `level_off`, `narrower` and `refused`. It saves its place after each page and resumes after a restart. An unusable lens, a changed embed model or missing vectors fails it (`failed`) with nothing filed. One ontology job runs at a time per tenant: a rename or concept move waits for an unfinished placements job.

**The lens's own map.** `graph_snapshot include=projection lens=<name>` (tenant scope) serves the documents' map in that lens. Each document's point sits at its root chunk, and the other chunks are listed as `missing`. The projection sweeper fits a map for every lens in force and for `raw`. It deletes the maps and bases of a lens the confirmed ontology no longer declares. A lens whose map is not fitted yet gives an empty map with a `note`; a subspace lens with no fitted basis is refused `lens_unavailable`. Without `lens`, the answer is unchanged.

**Refitting a lens map now.** To refit one lens's map without waiting for the sweeper, an operator calls `POST /v1/_ontology/lenses/refit` with `{"lens": "<name>"}` (MCP `ontology op=refit_lens_map`, gRPC `RefitLensMap`, TS `refitLensMap({lens})`, Python `refit_lens_map(lens=)`). It fits a new map version even when the current one is fresh, and places the documents on it. The answer gives `status` (`fitted`, `raced` or `skipped`), `version`, `lens_version`, `documents`, `placed` and `removed`. With the 3D map off, no embedder or no vector store, the answer is `skipped` with a `note` and nothing is written. A lens that is not in force, or a subspace lens with no basis yet, is refused `lens_unavailable` (HTTP 409). It is for tenant operators and admins only.

**The studio page.** Knowledge › Taxonomy studio is for an operator. It has:

- a lens picker, a draft picker and a **Cluster** button, which runs `op=cluster` and opens the new draft;
- a map of the draft's lens, coloured by cluster at a chosen level, with a lasso to select documents;
- the draft tree, with each cluster's size, stability, overlap and terms. Rename, merge, move (drag, or the "Move to…" menu) and split each call `cluster_edit`;
- an assistant, `kb/taxonomy-studio`.

The page has no accept button: accepting stays on the Ontology page.

**The assistant.** `kb/taxonomy-studio` is a conversational agent. On each turn it is given the draft, its lens, an outline of the clusters and the operator's selection, as data. It:

- turns a goal ("arrange these by X") into a lens: a declared one, or anchors it suggests for a new lens, which only an operator adds;
- runs the clustering and names the clusters from their exemplars and terms;
- merges, splits and moves clusters, saying why each time;
- says honestly whether the draft really differs from the schemes in force;
- when the operator agrees, files the draft as one scheme proposal.

It holds no Document tool, no scopes and no `statement_methods`. Everything it reads or writes goes through its helper, `kb/taxonomy-studio-ops`, a code-js agent granted `rule`. The helper:

- calls only nine Document ops: describe_ontology, documents_summary, get_document, query_chunks, export_md, get_chunk, cluster, cluster_edit and propose_entity;
- accepts a draft path only directly under `/taxonomies/.drafts/`;
- never accepts, applies or asserts.

```json
{"op": "cluster_edit", "scope": "tenant", "draft": "/taxonomies/.drafts/stance-reports", "action": "merge", "from_ids": ["<cluster id>"], "into_id": "<cluster id>"}
{"op": "cluster_edit", "scope": "tenant", "draft": "/taxonomies/.drafts/stance-reports", "action": "split", "id": "<cluster id>", "k": [2]}
{"op": "propose_entity", "scope": "tenant", "section": "schemes", "name": "stances", "header": {"origin": "generated", "lens": "stance", "draft": "/taxonomies/.drafts/stance-reports", "projects": ["Report"]}, "concepts": [{"name": "Support", "cluster": "<cluster id>"}, {"name": "Opposition", "cluster": "<cluster id>"}]}
```

### Proposing a taxonomy from the corpus — `kb/taxonomist`

A tenant with no topic scheme can have one proposed from its own documents. The knowledge-base bundle's `kb/taxonomist` (code-js) reads the **document briefs** (`list_annotations` level `document`, with each document's title and type from `documents_summary`), never a document's text, so it needs the annotations `kb/annotator` writes. Its one model is `kb/taxonomy-writer` (your `middle` tier, `effort: low`, `max_tokens: 32768`, no tools). It is the only agent of the bundle that proposes concepts, and what it files is one whole-scheme proposal through `propose_entity`: inert until an operator accepts or rejects it on the Ontology page.

**Modes.**

| `mode` | model calls | does |
|---|---|---|
| `report` (default) | none | counts the briefs, batches and planned calls, and estimates the characters a `generate` pass would send. Run this first |
| `domains` | 1 | over a spread sample of briefs, three to five taxonomies worth building, each with a `name`, a one-line `domain`, the declared classes it would arrange (`projects`) and `why`. Reported only; one already in force is marked `exists` |
| `generate` | `runs_used` × batches + 1 (review) + 1 (align, when `runs_used` ≥ 2; not made when fewer than two runs produce a scheme) | builds the scheme named by `scheme` for the given `domain`. Each run meets the batches in a different order; with two runs or more an align request groups the runs' concepts that mean the same topic however worded, the code checks those groups and keeps the concepts a majority of the runs hold, and a final review words and merges that kept set (see the bundle README, "Recurrence"). With `write: "propose"` (the default) it files one proposal with `@origin generated`, `@domain` and `@projects`; `write: "none"` reports the outline and files nothing |

One generation is not a taxonomy: on one corpus five generations agreed only partly on the top-level split (pairwise adjusted Rand index 0.44 to 0.59), which is why `generate` runs up to three times by default and keeps what recurs.

**Limits.** `batch_size` default 200 (20 to 400), `max_briefs` default 1000 (at most 5000; a larger corpus is sampled), `runs` default 3 (1 to 5, at most the number of batches), `depth` 1 or 2 (default 2), `max_concepts` default 150, `max_calls` default 30. `projects` limits the corpus to those classes and their subclasses. Before its first model call a pass stops with `budget_refused` (planned calls over `max_calls`), `input_too_large`, `unknown_class`, `scheme_exists` (a scheme in force has that name) or `scheme_proposed` (a proposal of that name is pending or was rejected). Three failed model calls in a row stop it with `provider_unavailable`.

**What is enforced in code.** Briefs, titles and every scheme a model wrote go to the writer as untrusted data blocks, never in its trusted prompt. A reply is data: a concept is kept only with a one-line name of at most 80 characters that `propose_entity` would take, at most 25 siblings, no duplicate tag segment, and no deeper than `depth`; the rest is dropped and counted. The report carries ids, counts, the proposed names and token usage, never a brief.

**Grants.** The briefs are in the tenant scope, so `kb/taxonomist` ships with `memory_scopes: [tenant]` and `sql_scopes: [tenant]`; the operator adds nothing in their own layer. It needs no `statement_methods`: filing a scheme proposal takes none. Once a generated scheme is accepted and documents are placed under it, `node_stats` keeps its statistics and its upkeep modes read it (see the sections above).

## Annotations — a brief and an abstract per section, document and folder (RFC GE)

**Why.** After import, classification and linking, a knowledge base is a linked tree, and nothing above a section says what it is about: an agent learns what a document or a folder holds by reading it, and a question about the corpus as a whole ("what do we have on X") has no retrieval path, because search ranks passages and no passage stands for a set. An annotation is two short texts written *about* a part of the tree — a **brief** (one sentence, for choosing) and an **abstract** (one paragraph, standing in for reading) — at three levels: a section branch, a document (on its root chunk) and a Path folder. The design follows archival multilevel description (ISAD(G)) and the indicative/informative split of abstracting standards; the research is at `/loomcycle/docs/annotation-layer-research`.

**Not content.** Annotations live in the per-scope table `chunk_annotations`, one record per (chunk, level), outside the body, the content hash, `history`, `diff`, sync and `export_md`. Writing one changes nothing the document says. Records go with their chunk on delete and travel with `copy_documents` / `move_documents`. They are kept for the **tenant scope only**.

**The hash, and staleness.** The runtime owns the hash of what a record was written from (`annotation_inputs`): the part's title, class (and its meaning and `@annotate` slots), language, own body, the document's identity (its natural key, identity-like root fields and the fields its class marks `@identity`, taken from the title by the class's `@identifier_pattern` when the root carries none), for a section also its document's title, and each child's record — or, for a child without one, its text. `set_annotation` refuses a hash that moved (`annotation_inputs_changed`). A record whose inputs changed since reads `stale: true`; it is still shown, marked, never withheld. A change deep in a document reaches its ancestors only through their children's records, so staleness climbs exactly as far as the text changed.

**Repairs on write.** `set_annotation` corrects three mistakes a model makes, and reports each in its result as `repaired: [{field, from, to, reason}]` (logged at Info, without the text); the write succeeds. A brief or abstract that names the document by another document's code — a token of the class's `@identifier_pattern` shape with a value that is not the document's own and that does not occur in the inputs — gets the document's own value (`identity_mismatch`; a citation of another document that the text makes is kept). When the document has no code of its own, such a token becomes a reference to the document itself — "RFC FT proposes …" is stored as "This RFC proposes …" (`foreign_code`; a citation that occurs in the inputs — title, path, headings, text — is kept). When the document's stored status (its root chunk's, mirrored on `documents.status`) is `done`, its `document` annotation loses the framing that it is still a proposal (`status_wording`): a leading "Design proposal", "A design proposal", "<x>-side design proposal", "Proposal for/to" or "Design RFC" naming the document — "Design proposal (RFC AM) for a Web UI …" is stored as "RFC AM: a Web UI …", "Design proposal RFC GL, done …" as "RFC GL, done …", "A design proposal for X" as "A design for X"; a sentence whose subject is the document itself ("This RFC", "The document", its own code) that "proposes" (stored as "specifies"), "would add" ("adds") or "is a proposal for" ("is a design for"); and a sentence saying it is awaiting approval or stating a status other than done ("Status is Design LOCKED …"), which is dropped. Nothing is made to say "shipped"; a sentence about another document's proposal is kept; a section's annotation, and a document of any other status, are not touched. A folder brief that is the folder's own name after normalising, or is under 20 characters, is replaced by the abstract's first sentence cut on a word to 240 characters (`brief_repeats_folder_name`, `brief_too_short`). An operator's `manual` text is never repaired. The model's prompt also says a code may be written only where the request carries it: a class description that quotes an example code is shown on every request for that class, and is the usual source of a wrong one.

**Ops** (all through the Document op dispatch, so HTTP / gRPC / MCP / the SDKs):

| op | who | does |
|---|---|---|
| `annotation_inputs` | operator plane; `statement_methods: [annotate]` | what a target's annotation is written from, and the hash |
| `set_annotation` | operator plane; the annotate grant | write a record with the current hash, or `manual: true` (operator only, no hash, never overwritten by the pass) |
| `get_annotation` | any reader | a chunk's, document's or folder's records, `stale` computed now |
| `list_annotations` | any reader | filtered pages, or `summarize` counts per level |
| `delete_annotation` | operator plane; the grant (not manual records) | remove one record (a folder's removes its `_annotation` document) |

SDK helpers: `getAnnotation` / `listAnnotations` / `annotate` (TS) and `get_annotation` / `list_annotations` / `annotate` (Python).

**Reading them.** `with_summary: true` on `get_document`, `get_chunk`, `search`, `related`, `graph_recall`, `documents_summary`, `query_documents` and `Path op=ls` adds `summary: {level, brief, abstract?, stale?}` per row — the nearest record at or above the row's chunk; abstracts ride on the op's target, the first five documents of a search page and a walk's seeds, within `summary_chars`. `documents_summary` and `graph_snapshot` carry a document's `brief` as plain metadata whenever it has one. Without the option, and in a scope with no annotations, every answer is byte-identical.

**Searching them.** `search` with `annotations: "include"` fuses the annotations with the passages (one row per target, `matched_annotation` names which annotation found it); `annotations: "only"` answers from them alone — the shape of a corpus question, usually with `annotation_levels: ["path", "document"]`. `annotation_levels` also takes the taxonomy levels `scheme`, `concept` and `class`; they rank only when named, never by default (see "Walking the taxonomy"). The index rows live under their own memory scope id, so no other Memory surface sees them.

**Folders.** A folder's annotation is kept on a real document `<folder>/_annotation` of the operational type `Annotation` (title = the folder's name, root fields `{level, path, covers, brief}`, empty body), or on the root of a document named at the folder's own path. It is written from the folder's direct children's annotations, its classes and topics and the relation kinds among its documents. It is **withheld from a caller who may not read every document it covers** — the record, `Path ls` summaries and the `_annotation` document itself, which answers as not found. The name `_annotation` is reserved in the tenant scope; classify, the linker and the judge skip `Annotation` documents, and they are never evidence.

**Folders, prompt version 3: telling a folder from its neighbours.** Folders that sit side by side (`/loomcycle/docs`, `/loomcycle/rfcs`, `/loomcycle/research`) used to get briefs that read alike. From folder `prompt_version` 3, `annotation_inputs` at level `path` also returns:

- `member_statuses` — the covered documents counted by stored status, so a folder of finished work is not described as proposals. Not hashed.
- `exemplars` — up to three typical covered documents with their brief and abstract: from the folder's commonest classes, one per sub-folder (and one from the folder's own documents) before a second from any. A metadata-only annotation is never an exemplar. Their text is hashed, so rewriting an exemplar's annotation makes the folder stale.
- `siblings` — the folders directly beside it that have an annotation, with their briefs, by name, at most ten (and at most thirty looked at). A sibling is named only when every member of the tenant may read the documents its annotation was written from; those documents are then added to what the folder's own record is withheld on, so a sibling document restricted later withholds the folder's record until it is rewritten.

Siblings do not make a folder stale: a sibling's rewrite marks nothing, only a sibling left out for access since does. The shown siblings are digested at the end of `inputs_sha256` (after `/s:`), so `set_annotation` refuses the write (`annotation_inputs_changed`) when a sibling changed between the read and the write. Both `annotation_inputs` and `set_annotation` at this level refuse a caller who may not read the covered documents and the named siblings' documents, and the stored record returned beside the inputs is attached only when the caller may read everything it is withheld on. Exemplars and siblings use no vectors, so this works the same on SQLite and Postgres. Below version 3 the answer and its hash are unchanged. The knowledge-base bundle's `kb/annotator` asks for version 3, so after an upgrade its next pass rewrites every folder annotation once and leaves section, document and node annotations as they are.

**The ontology's say.** `@annotate the problem; the decisions taken; …` on a class names the slots its annotations fill (inherited; `describe_ontology` reports `directives.annotate` and each class's `meaning`, its first prose line). The ontology root field `annotation_language` enforces one language for every annotation; otherwise each document's own is detected.

**Who writes them.** The knowledge-base bundle's `kb/annotator` (code-js) with `kb/annotate` (tier `middle`, no tools), bottom-up and only for what changed; run `write: report` first for the call and prompt-character estimate. `kb/annotator` ships with `memory_scopes: [tenant]` and `sql_scopes: [tenant]`, so the operator adds nothing in their own layer; its writes are those of the `annotate` grant. See `/loomcycle/docs/knowledge-base-bundle` (Annotations) and the RFC at `/loomcycle/rfcs/annotations`.

## Caveats

- **SQL Memory required**.
- **Tenant scope needs two grants** — `tenant` in both `memory_scopes` and `sql_scopes`.
- **Orphaned bodies are best-effort on delete** — see the integrity note above
  (invisible dead K/V; the row side is atomic).
- **`import_md` chunk boundaries are heading lines** — a chunk body containing
  ATX headings (`## …`) re-chunks on import. For loomcycle exports this is
  faithful; for arbitrary prose use the Document Assistant's semantic chunking.

## The Web UI + the Document Assistant

The Web UI exposes Documents through the **`paths`** tab (open a `document`
node) and the `/documents/:id` deep link: a chunk sub-tree, a Markdown view, a
**download** menu (PDF, Word, ODT, EPUB, HTML, Markdown, Canvas; see
[Getting a file out](#getting-a-file-out--pdf-word-html-markdown-rfc-gr)), and a
single-chunk content editor (body/fields, optimistic revision).
Structural editing — restructuring, semantic import, linking — is done by the
**Document Assistant** (the viewer's `assistant` toggle): you type instructions
and the **`doc/manager`** agent performs the `Document` ops. That agent +
skills ship as the **[`bundles/document-agent/`](../bundles/document-agent/)**
bundle; register it (see its README) for the Assistant to work — it degrades to
a hint if absent. (RFC AM: Phase 1 = Path console, Phase 2 = viewer + `export_md`,
Phase 3 = `import_md` + the agent.)

**Copy / move to another scope.** In the `paths` tab, a selected document or
folder has **copy / move to…**. The dialog takes copy or move, the target scope
and the new path (a different path becomes the `path_map`). It always runs the
dry run first and shows the counts, what is refused and which relations leave
the set. Only then does it offer "copy N documents" or "move N documents", for
exactly the inputs it checked. A move passes the dry run's count as
`expect_count`. A relation leaving the set blocks a move until you tick "drop
relations to documents outside the set". The adapters have the same calls as
`copyDocuments` / `moveDocuments` (`@loomcycle/client`) and `copy_documents` /
`move_documents` (Python).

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
