---
name: Document/cluster_edit
description: "Document op=cluster_edit — merge, move, split or rename the clusters of a draft taxonomy op=cluster wrote, keeping each cluster's members and centroid consistent with its chunk."
---
`cluster_edit` edits a draft at `/taxonomies/.drafts/<name>` that `cluster`
wrote. A draft cluster's members and centroid are kept beside its chunk, so a
plain `delete_chunk` or `move_chunk` of a cluster chunk, and an `update_chunk`
that changes its `key` or `level` field, is refused `use_cluster_edit`. A title
or body edit stays an ordinary `update_chunk`, and `delete_document` removes the
whole draft (its cluster rows go when the document is removed for good).

**Who.** As `cluster`: `scope: "tenant"`, the tenant scope granted, an operator
or a code agent granted `statement_methods`, and a caller whose access-control
rules hide no document of the tenant scope.

**The actions.**

- `merge` — the members of each of `from_ids` join `into_id`, whose centroid is
  recomputed; the child clusters of `from_ids` move under `into_id`, and the
  `from_ids` chunks are deleted. All the clusters are of one level. When they
  are under different parents, the members leave the old parents and join the
  new ones.
- `move` — `id` goes under `new_parent_id`, another cluster of the draft, or
  under the draft's root (level 1) when `new_parent_id` is empty. The levels of
  its subtree are renumbered, never deeper than 3. Its members leave the old
  parents and join the new ones. A move into its own subtree is refused.
- `split` — new child clusters of `id`, carved out of its loose members (those
  in none of its child clusters): `groups` as given, each a list of document
  ids, or `k: [n]` groups by k-means in the draft's lens (`seed` seeds it). What
  no group takes stays loose on `id`.
- `rename` — `id`'s title becomes `name`; `meaning`, when given, is kept in its
  fields.

**The lens.** A centroid is the normalised mean of the members' current vectors
in the draft's lens. When that lens cannot be used, its basis was refitted since
the draft, or the embed model changed since, every action but `rename` is
refused `lens_unavailable` and nothing changes.

**Figures.** A cluster the call changes gets `level`, `size` and `loose`
recomputed. One whose members changed also gets `spread` from its new centroid,
loses the figures only a clustering measures (`clustered`, `stability`,
`terms`, `overlap`), and records the action in `edited`. Its members carry no
margin. The `(loose)` chunks follow the loose counts.

**All or nothing.** Every check runs before anything is written. The chunk
writes go through the ordinary ops; the side table is written last, in one
transaction. A failure undoes the chunk writes already made and the call fails
`cluster_edit_failed`, the draft as it was.

## Arguments

- `scope` — required: `tenant`
- `draft` — required: the draft's path under `/taxonomies/.drafts`, or its document id
- `action` — required: `merge`, `move`, `split` or `rename`
- `from_ids`, `into_id` — merge: the clusters (chunk ids) merged, and the one they merge into
- `id` — move, split, rename: the cluster (its chunk id)
- `new_parent_id` — move: the new parent cluster; empty for the draft's root
- `groups` — split: lists of document ids, one per new cluster
- `k` — split: `[n]`, the number of new clusters chosen by k-means
- `seed` — split with `k`: seeds the k-means (default 1)
- `name`, `meaning` — rename: the new title, and an optional meaning

## The answer

- `draft`, `document_id`, `action`.
- `clusters` — each cluster written: `chunk_id`, `key`, `title`, `level`,
  `size`, `loose`, and `created` for a new one.
- `removed` — the cluster chunks deleted (merge).

## Refusals

- `cluster_edit: scope must be tenant`; `cluster_edit: draft is required`.
- `cluster_edit: no draft ...` — name a draft `cluster` wrote.
- `cluster_edit: permission: ...` — as `cluster`.
- `cluster_edit: <field>: <id> is no cluster of <draft>` — a (loose) chunk is no
  cluster.
- `cluster_edit: from_ids: ... at level ...` — merge clusters of one level.
- `cluster_edit: ... would make a cycle`; `... deeper than 3`.
- `cluster_edit: groups: ... is no loose member of ...`.
- `cluster_edit: lens_unavailable: <lens> (<why>); nothing was changed`.
- `cluster_edit: cluster_edit_failed: ...; the draft was left as it was` — retry.
- `delete_chunk: use_cluster_edit: ...` (and `move_chunk`, `update_chunk`) — use
  this op.

## Examples

Merge two clusters into a third:

```json
{"op": "cluster_edit", "scope": "tenant", "draft": "/taxonomies/.drafts/stance-reports", "action": "merge", "from_ids": ["<chunk id>", "<chunk id>"], "into_id": "<chunk id>"}
```

Put a cluster under another:

```json
{"op": "cluster_edit", "scope": "tenant", "draft": "/taxonomies/.drafts/stance-reports", "action": "move", "id": "<chunk id>", "new_parent_id": "<chunk id>"}
```

Split a cluster in two by k-means:

```json
{"op": "cluster_edit", "scope": "tenant", "draft": "/taxonomies/.drafts/stance-reports", "action": "split", "id": "<chunk id>", "k": [2]}
```

Name a cluster:

```json
{"op": "cluster_edit", "scope": "tenant", "draft": "/taxonomies/.drafts/stance-reports", "action": "rename", "id": "<chunk id>", "name": "Supply risk", "meaning": "Reports on supplier failures and their effects."}
```
