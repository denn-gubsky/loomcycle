# Memory and document maps

[All configuration pages](../CONFIGURATION.md)

## 9j. Memory search — the word leg's language (`memory.fulltext`)

On Postgres with pgvector, a memory or document search fuses a vector leg with a full-text (word) leg. `memory.fulltext` sets the Postgres text search configuration the word leg reduces words with. The default `english` stems English words, so on a corpus in another language an inflected word never matches its other forms.

```yaml
memory:
  fulltext:
    config: english   # any text search configuration Postgres knows; default english
    unaccent: false   # strip diacritics on both the stored and the query side
```

- **Server-wide**, one setting per server: the words live in one generated column shared by every tenant and scope.
- **A change rebuilds that column at the next boot** (server boot, or `loomcycle migrate up --config <yaml>`), locking the table for a time proportional to its rows. A config reload does not apply it. Give every replica the same setting before restarting any of them.
- **Validation.** `config` must be a name (letters, digits and `_`, optionally `schema.name`); any other shape fails config load. A name Postgres does not know fails the boot.
- **Tiers.** Postgres only; sqlite ignores the block.

Languages Postgres does not ship (for example Ukrainian, via a hunspell dictionary), the `unaccent` extension, the role that must own the table, and forcing a rebuild after an in-place configuration change: see [DOCUMENTS.md, "The word leg's language — `memory.fulltext`"](../documents/search.md#the-word-legs-language--memoryfulltext).

## 9k. Document projection — the 3D chunk map (`memory.projection`)

Places each document chunk on its scope's 3D map by meaning, fitted from the
chunks' stored embeddings. `graph_snapshot` serves the coordinates as its
`projection` block and `search` with `with_projection` places the query on the
same map. The vectors never leave the server; only three coordinates per chunk
do.

```yaml
memory:
  projection:
    enabled: true        # default false: nothing runs, nothing is read
    interval: 1h         # background sweeper cadence; empty or 0 = no sweeper
    refit_after: 168h    # a basis this old is refitted ...
    refit_min_new: 500   # ... once this many chunks were placed since its fit
    sample_max: 20000    # vectors a PCA fit samples (also capped at 64 MB of them)
    method: pca          # pca (default) | umap — how a scope's map is fitted
    umap_sample_max: 10000  # chunks a UMAP fit lays out; the rest are placed among them
```

**Which method.** Both draw the same map from the same rows; they differ in
what they keep.

- **`pca`** places each chunk on the scope's top three principal components.
  It is exact and instant, and a new chunk is placed by a formula. On a real
  scope those three components hold little of the variance, so a document's
  chunks tend to scatter: on 137 project documents (2,697 chunks, `bge-m3`),
  only 14% of a chunk's ten nearest chunks on the map came from its own
  document, against 78% in the embedding space.
- **`umap`** keeps neighbourhoods instead: on the same corpus 83% of those
  neighbours were the chunk's own document's. The cost is a heavier fit — at
  the 10,000-chunk sample cap and 1,024 dimensions about 45 CPU-seconds, most
  of it an exact nearest-neighbour graph that runs across all cores — always
  off the request path (the sweeper, or the operator pass, which returns when
  the fit is done). New chunks between fits are placed among the sample's
  chunks without refitting, and a refit starts from the previous map and is
  aligned to it, so the arrangement does not reshuffle.

Changing `method` refits each scope on its next pass. The operator pass takes
`method=` to fit one scope with the other method for comparison; the next pass
under the configured method refits it back.

- **Off by default.** Off, `graph_snapshot` returns the empty block, `search`
  leaves `query_xyz` out, the sweeper does not start and
  `POST /v1/_document/project` answers 409.
- **`interval`** (a Go duration, e.g. `1h`) is how often the sweeper runs;
  unset or `0` keeps the projection on with no sweeper. The block is the only
  source: `LOOMCYCLE_DOCUMENT_PROJECTION_INTERVAL` is no longer read, and set to
  a positive interval it stops the boot until the yaml names both
  `memory.projection.interval` and `memory.projection.enabled` (the variable
  also turned the projection on).
- **Needs** SQL Memory, a vector index (Postgres with pgvector) and
  `memory.embedder`. On plain sqlite there are no vectors to place: the block
  stays empty and the operator pass reports `unsupported`.
- **The sweeper** runs on one replica at a time and walks every scope with
  document chunk vectors. It makes no model call. Each pass places at most
  5000 chunks and fits at most once.
- **Validation.** A duration that does not parse, a negative count, or a
  `method` other than `pca` or `umap` fails config load.

The operator pass and the response: [DOCUMENTS.md, "Projection — the 3D map"](../documents/snapshot-and-map.md#projection--the-3d-map).

## 9p. Taxonomy node statistics (`memory.node_stats`)

Keeps the statistics of each node of a tenant's taxonomy — every concept of every scheme and every document class — current in the background: member counts and, where the store keeps vectors, spread, exemplars, nearest siblings and distinctive terms. `Document op=node_stats` runs the same pass on demand whatever this block says; `describe_ontology with_stats` reads the result. See the Documents guide, "Node statistics".

```yaml
memory:
  node_stats:
    enabled: true   # default false: no sweeper starts, no lock is taken
    interval: 6h    # how often the sweeper walks the tenant scopes; empty or 0 = no sweeper
```

- **Off by default.** On, the sweeper also needs a positive `interval` (a Go duration). A duration that does not parse stops the boot. There is no environment variable: the yaml block is the only source.
- **What a pass does.** On one replica at a time, it walks every tenant scope that has document tables and a tenant ontology (others are skipped without being provisioned) and recomputes only the nodes whose inputs changed: a node's definition, its members, a member's annotation or the embed model. It makes no model call.
- **Needs** SQL Memory. Without a vector index (Postgres with pgvector) and `memory.embedder` it keeps counts only.
