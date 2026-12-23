# Scope-wide snapshot (`graph_snapshot`)

[Documents](../DOCUMENTS.md)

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

## Projection — the 3D map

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
  `memory.projection` (see [CONFIGURATION.md §9k](../configuration/memory.md#9k-document-projection--the-3d-chunk-map-memoryprojection)).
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
