# Lenses, clustering and the taxonomy studio

[Documents](../DOCUMENTS.md)

## Lenses — a scheme in its own section of the embedding space (RFC HU P4)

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

## Clustering a lens into a draft taxonomy (RFC HU P5)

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

## From a draft to a scheme — the taxonomy studio (RFC HU P6)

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

## Proposing a taxonomy from the corpus — `kb/taxonomist`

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
