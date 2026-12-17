---
name: Document/cluster
description: "Document op=cluster — cluster the tenant's documents in one lens into a tree of stable clusters, with each cluster's exemplars, terms and overlap with the schemes, and write it as an inert draft document at /taxonomies/.drafts/<name>."
---
`cluster` groups the tenant's documents by their document annotations, as one
lens of the tenant ontology compares them, into a tree of up to three levels.
It makes no model call. The tree is written as a **draft**: an ordinary,
untyped document at `/taxonomies/.drafts/<name>` that is part of no ontology
and governs nothing. Merge, move, split or rename its clusters with
`cluster_edit`, which keeps their members and centroids right; nothing changes
in the taxonomy until a scheme is proposed and accepted.

**Who.** As `node_stats`: the call takes `scope: "tenant"`, needs the tenant
scope granted, and is an operator's, or a code agent's granted
`statement_methods`. The caller's access-control rules must hide no document
of the tenant scope.

**Which documents.** Every document of the tenant scope that every member of
the tenant may read; only those of the `projects` classes (and their
subclasses) when it is given, and only those named at or under `under_path`
when it is given. Never the ontology document, and never a document named
under `/taxonomies/.drafts`. A document is clustered from its document-level
annotation's vector. Those without one are counted in `skipped`:
`no_annotation`, `metadata_only` (an annotation written from the record
alone), `no_vector`, `unusable` (a vector that cannot be compared) and
`lens_zero` (nothing of it in the lens's span).

**The lens.** `lens` is required: a lens of the ontology's Lenses section. A
lens of kind `raw` compares the vectors as they are; a `subspace` lens compares
them within its fitted basis (a `node_stats` compute without `scheme` fits
it). An `aspect` lens is refused `lens_unavailable` (no aspect briefs yet)
until its briefs are written. A lens that cannot be used is refused
`lens_unavailable` and nothing is clustered: never raw space under a lens's name.

**How.** Level 1 is clustered with k chosen by silhouette (2 to 20), or by
`k[0]`; a cluster is clustered again at the next level (k 2 to 8, or `k[1]`,
`k[2]`) when it has at least twice `min_size` members. A cluster is kept only
when it recurs in every one of `runs` re-clusterings of 80% subsamples (its
best match's Jaccard index at least 0.75), and when it has at least `min_size`
members; the rest of its members go to the parent's `(loose)` bucket.

**Bounds.** At most 20,000 documents are clustered: above that a sample drawn
with `seed`, the rest routed down the finished tree to the nearest cluster.
Routed documents count in sizes and coverage, never in exemplars, terms,
overlap or the Rand indexes. Inside a cluster, k and stability are judged on
at most 4,000 members. The clustering and routing have two minutes: when they
end before level 1 is done the answer says `truncated` and nothing is written;
a deeper level the budget cuts is left out (`overall.truncated`). A draft holds
at most 500 cluster chunks; deeper levels are left out to fit
(`overall.levels_cut`).

**Where it cannot run.** Without vectors (SQLite, or no embedder) the answer
is a success with `vectors: false` and a `note`, and nothing is written.

## Arguments

- `lens` — required: the lens's name
- `scope` — required: `tenant`
- `projects` — classes whose documents are clustered; also chooses the schemes compared
- `under_path` — only documents named at or under this path
- `levels` — 1 to 3 (default 1)
- `k` — clusters per level, `k[0]` for level 1; 0 chooses by silhouette
- `min_size` — the smallest cluster kept (default 10, at least 3)
- `runs` — the clusterings that judge stability (default 5, 3 to 10)
- `seed` — seeds every draw (default 1); the same seed on the same corpus gives the same tree
- `name` — the draft's name, one Path segment not starting with a dot (default `<lens>-<UTC yyyymmdd-hhmmss>`)
- `dry_run` — `true` answers and writes nothing (default `false`)
- `compare_drafts` — earlier drafts' paths whose level-1 clusters are compared with these

## The answer

- `clusters` — the kept level-1 clusters, largest first, each with `key`,
  `name` (suggested from its terms), `size`, `clustered`, `spread`,
  `stability` (the mean best-match Jaccard index over the re-clusterings),
  five `exemplars` with their briefs, up to ten distinctive `terms`, its
  `overlap` with each scheme compared (the three top-level concepts holding the
  largest share of its members, and the share under none), `loose`, and its
  `children`. Once written, each carries its `chunk_id` in the draft.
- `overall` — level 1's `silhouette` (about 0.5 even on data with no
  structure: read it beside `stability` and `coverage`), `coverage` (the share
  of the documents in a kept level-1 cluster), `found` and `kept` per level,
  `agreement` (the adjusted Rand index of the level-1 clusters against each
  scheme in force whose classes meet `projects`, by top-level concept; loose,
  unplaced and multi-placed documents left out and counted) and `compare` (the
  index against each of `compare_drafts`). Centroids are never returned.
- `corpus`, `clustered`, `routed`, `skipped`, `loose`, and `draft` (`path`,
  `document_id`, `chunks`) when one was written.

## The draft

Tagged `taxonomy-draft` and `lens/<lens>`. Its root's fields hold the lens and
its basis version, the embed model, the inputs and the overall figures. Under
the root, one chunk per kept cluster nested by level (its figures in its
fields, its exemplars in its body) and a `(loose)` chunk under each node with
members in none of its kept clusters. It is written through `create_document`,
`update_chunk` and `create_chunk`, so every gate of those ops applies; a write
that fails part-way removes the draft and the call fails `draft_incomplete`.

## Refusals

- `cluster: scope must be tenant` — pass `scope: "tenant"`.
- `cluster: lens is required`; `cluster: lens_unavailable: <name> (<why>)` —
  name a lens in force; a subspace lens needs its basis.
- `cluster: permission: ...` — the tenant scope, an operator or a granted code
  agent, and a caller who reads every document of the scope.
- `cluster: draft_exists: /taxonomies/.drafts/<name> is taken` — a draft is
  never overwritten; pass another `name`.
- `cluster: compare_drafts: no draft at ...`.
- `cluster: draft_incomplete: ...` — retry the call.

## Examples

Preview the clusters of a lens, writing nothing:

```json
{"op": "cluster", "scope": "tenant", "lens": "stance", "dry_run": true}
```

Two levels of clusters of the reports, written as a draft:

```json
{"op": "cluster", "scope": "tenant", "lens": "stance", "projects": ["Report"], "levels": 2, "name": "stance-reports"}
```

Another lens, compared with that draft:

```json
{"op": "cluster", "scope": "tenant", "lens": "plain", "projects": ["Report"], "compare_drafts": ["/taxonomies/.drafts/stance-reports"]}
```
