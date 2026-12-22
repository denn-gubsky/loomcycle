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

The rest of this guide is one page per topic in [`documents/`](documents/). Describe a change on the page it belongs to, not here.

## Working with documents

| Page | What it covers |
|---|---|
| <a id="mechanism--contentstructure-split"></a><a id="surface"></a><a id="off-run-every-transport-v140"></a><a id="caveats"></a><a id="where-it-lives"></a>[Document operations](documents/operations.md) | How documents are stored, the tool's operations, transports and caveats. |
| <a id="projection--the-3d-map"></a>[Scope-wide snapshot and the 3D map](documents/snapshot-and-map.md) | `graph_snapshot` and its projection. |
| <a id="deleting-and-restoring-rfc-hw"></a>[Deleting, copying and moving](documents/delete-copy-move.md) | Restore, `copy_documents`, `move_documents`. |
| <a id="watching-documents-change--the-reader-feed-rfc-fv"></a>[Watching documents change](documents/reader-feed.md) | The reader feed. |
| <a id="annotations--a-brief-and-an-abstract-per-section-document-and-folder-rfc-ge"></a>[Annotations](documents/annotations.md) | A brief and an abstract per section, document and folder. |
| <a id="the-web-ui--the-document-assistant"></a>[The Web UI and the Document Assistant](documents/web-ui.md) | Documents in the browser. |

## Search

| Page | What it covers |
|---|---|
| <a id="search-indexing-re-indexing-and-reranking"></a><a id="the-word-legs-language--memoryfulltext"></a>[Search and indexing](documents/search.md) | How chunks are indexed, and filtered search. |
| [The opt-in rerank](documents/reranking.md) | `memory.reranker` and `memory_rerank`. |
| [Derived search units](documents/derived-units.md) | `memory.unit_generator` and `derive_units`. |

## Relations

| Page | What it covers |
|---|---|
| <a id="relations-as-statements"></a><a id="what-a-statement-is"></a>[Relations as statements](documents/relations.md) | What a statement is, writing one, and following them in retrieval. |
| <a id="reviewing-proposals-in-bulk"></a><a id="review-policies"></a><a id="the-judge-agent"></a>[Reviewing relations](documents/reviewing-relations.md) | Bulk review, policies, the judge, and code agents that maintain relations. |
| [Editions](documents/editions.md) | New editions of a work, and its citations. |

## Import, export and sync

| Page | What it covers |
|---|---|
| <a id="sync"></a>[Sync with another loomcycle](documents/sync.md) | Peers, by natural key. |
| <a id="sync-with-a-git-repository"></a>[Sync with a git repository](documents/sync-git.md) | A file or a folder in git. |
| <a id="sync-with-a-skybits-doc"></a>[Sync with a Skybits doc](documents/sync-skybits.md) | `kind: skybits` |
| <a id="sync-with-a-google-doc"></a>[Sync with a Google Doc](documents/sync-google-docs.md) | `kind: google_docs` |
| <a id="imported-documents--origin-and-source-link"></a>[Imported documents](documents/imported-documents.md) | Origin and source link. |
| <a id="getting-a-file-out--pdf-word-html-markdown-rfc-gr"></a>[Getting a file out](documents/export-files.md) | PDF, Word, HTML and Markdown. |

## Ontology

| Page | What it covers |
|---|---|
| <a id="classification--classify-accept_classification-and-memoryclassifier"></a><a id="merging-two-subjects"></a><a id="binding-a-subject-to-a-user"></a>[Classification and subjects](documents/classification.md) | `classify`, file-plan policy, merging and binding subjects. |
| <a id="writing-the-tenant-ontology"></a>[Writing the tenant ontology](documents/ontology.md) | Sections, directives, an example, and checking it. |
| [Scheme documents](documents/ontology-schemes.md) | A scheme in a document of its own. |
| [Measures](documents/ontology-measures.md) | Series a tenant declares. |
| [Changing the ontology](documents/ontology-changes.md) | Retiring, locking, planning, releases, rename jobs and rollback. |
| [Maintaining the ontology](documents/ontology-maintenance.md) | Signals, proposals and merges. |
| <a id="competency-questions-rfc-gq-p7"></a>[Competency questions](documents/competency-questions.md) | Questions the ontology must answer. |

## Taxonomies

| Page | What it covers |
|---|---|
| [Node statistics](documents/node-statistics.md) | `node_stats`: misfits, growth and splits. |
| [Taxonomy trees](documents/taxonomies.md) | Walking, placing in bulk and editing. |
| [Lenses, clustering and the taxonomy studio](documents/taxonomy-studio.md) | From a corpus to a taxonomy. |
