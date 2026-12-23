# Search: indexing, re-indexing and reranking

[Documents](../DOCUMENTS.md)

How a question finds a chunk: what text each chunk is indexed under, how that index stays true as the tree changes, what `Document op=search` runs, and the optional model rerank on top.

**Why this shape, not the alternatives.** It was measured before it was built (RFC DM), on QASPER papers and on 911 Natural Questions over Wikipedia pages:

- **An index-only header** naming the document and section beat indexing the bare content: R@5 went from 0.912 to 0.935, p=0.0046. The alternatives cost more and did no better:
  - LLM-written chunk context (the Anthropic contextual-retrieval pattern) had to beat this free header, and did not.
  - A generated document map did not transfer to a held-out set.
- **A listwise rerank** of the top 20 candidates by one local model was the largest lever: R@1 went from 0.515 to 0.754 and R@5 from 0.935 to 0.959. It costs a model call per search, so it is opt-in per agent, never a default.

The header changes only what is FOUND. A chunk's body, and everything `get_chunk`, `export_md` and search results return, are unchanged.

## How a chunk is indexed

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

## Keeping the index current — POST /v1/_document/reindex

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

## Document op=search — the memory search pipeline

`Document op=search` runs the same search as `Memory op=search`, restricted to chunk bodies (`prefix: doc.chunk:`), on the server's own memory backend. Both tools share one backend instance, so they rank the same chunks in the same order, and whatever that backend is configured with (the rerank below) applies to both.

- **Hybrid where the store has a word index** (Postgres with pgvector): the vector leg and a full-text leg are fused by reciprocal-rank fusion (RRF). A name, a code or an error string that the embedding misses is found by its words.
  - Verified live: a chunk holding `E4711` ranks first for "E4711", in both legs.
- **Meaning-only without a word index.** Every `rank_score` then equals its `score`.
- **Hits** are `{chunk_id, score, rank_score, title, type, document_id}`:
  - `rank_score` is what the order used.
  - `score` is the raw strength of the match that first found the chunk: the cosine similarity, or, for a chunk found only by its words, a word-match weight on a different scale.
- Every chunk body is searched, including chunks memory's facts are homed in. That is why the op filters by the key prefix and not by `sources=[documents]`.
- **Side effect:** as with `Memory op=search`, a returned chunk's access count is bumped, which feeds the ranker's frequency term.

### Filtered search — aiming `search` and `related` at one corpus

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

#### The same filters on `Memory op=search` and `op=recall`

A caller that recalls through the Memory tool — where chunk bodies come back beside facts and notes — can aim the documents half with `under_paths`, `exclude_under_paths`, `document_ids` and `exclude_document_ids` (lists only; the chunk-level predicates stay on `Document op=search`). The Memory tool does not reach SQL Memory: it holds the Document tool as a `DocumentFilterResolver` (`internal/memory`), wired at boot and read at call time, which runs the same resolution above — access-control narrowing, inversion and the cap included — in the SQL Memory scope matching the call's memory scope, and returns the chunk-id lists `SearchQuery` already takes.

- **Scope gate.** Resolving is a SQL Memory read, so it goes through the Document tool's own scope gate (`resolveScope`: the grants and the isolated-member confinement) and provisions nothing — a scope with no SQL Memory or no document tables simply matches nothing. A gate refusal is reported as `Document op=search` reports it: a **permission** error naming the missing grant (e.g. `sql_scopes: [tenant]`) or the confinement. Every scope, each in its own tree: on `tenant` the filters resolve in the tenant's SQL Memory tree, and need both tenant grants — a tenant-scope Memory call without `sql_scopes: [tenant]` is refused with the **permission** error of the tenant read rule (see "Memory and document rows") before anything is resolved.
- **Documents only.** In a mixed search the lists must not drop a note or a fact for not being a chunk id, so the store filter carries `IDsPrefixes` (`doc.chunk:`, `doc.unit:`): only provenance-free rows under those namespaces are held to the lists, the segment cut after whichever prefix matched; a fact homed in a chunk carries provenance and passes. A search on exactly the chunk namespace (Document `search`) keeps the plain rule. The denylist is planned as a hashed anti-join on the document segment, outside the class condition.
- **Accepted only where documents can come back.** No `sources` or `sources` including `documents` on `search`; on `recall`, whose default is facts and notes, `documents` must be asked for. Otherwise the call is refused with a validation error naming the selector — never run with a filter it would ignore. Refused too when no resolver is wired or SQL Memory is off ("documents not configured on this server"), and when the agent's memory backend is not this server's in-process one (a remote backend cannot interpret the ids).
- **Nothing matched.** A documents-only call answers `{entries|memories: [], filter}` without embedding; a mixed call keeps its facts and notes and drops the document class at the store (an empty id list would mean "everything").
- **Response.** The same `filter: {applied, matched_documents, matched_chunks, inverted}` block beside `entries` / `memories`, only when a filter was given. A path is a name in one scope's tree, so a caller recalling in several scopes makes one call per scope and gets each scope's own counts — except for documents, which `documents_scope` (next section) brings into the same call, the filters then aimed at that scope.
- **Access control on the hits.** Independently of any filter, a Memory search's or recall's hits are checked against the caller's access-control set by key: every `doc.chunk:` hit, and every unit through its chunk, whatever the row's class, is kept only when `Document op=search` would keep it. A chunk with no document row is dropped. A caller whose set cannot deny anything gets no lookup.
- **Off-run search.** The operator console's `POST /v1/_memory/search` takes the same four lists (TS `memorySearch`: `underPaths`, `excludeUnderPaths`, `documentIds`, `excludeDocumentIds`) and answers with the same `filter` block, only when a filter was sent. It runs the Memory tool's own resolution step with the Document tool as resolver, under the caller's authoritative identity: the principal's tenant, the request's `scope_id` as the subject, the operator-plane grants the off-run Document routes use, and the principal's access-control set for the narrowing. The same identity checks the hits, as above, and a failed check fails the request (500) rather than returning hits unchecked. A refusal is answered by its class: `400 invalid_filter` (validation), `403 permission_denied`, `400 filter_unavailable` (no SQL Memory, filter too wide). A `tenant` search resolves its filter in the tenant's tree.

#### Another scope's documents in the same call (`documents_scope`)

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

### The word leg's language — `memory.fulltext`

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
