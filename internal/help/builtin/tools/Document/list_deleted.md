---
name: Document/list_deleted
description: "Document op=list_deleted — the deleted documents and chunk subtrees that restore_document can still bring back, with when each goes."
---
`list_deleted` lists what is deleted but still inside the retention window
(`storage.deleted_retention_days`, default 30): whole documents, and the tops of
chunk subtrees deleted in documents that are still live. Each carries
`deleted_at`, `deleted_by` and `restorable_until` (unix nanoseconds). After
`restorable_until` a sweep removes it for good.

## Arguments

- `scope` — `user` (default), `agent` or `tenant`.
- `under_path` — only documents that were named at or under this path. Chunk
  subtrees are left out when it is set.
- `limit` — at most this many of each (default 100, at most 1000).

## Returns

`{documents: [{document_id, title, paths, deleted_at, deleted_by,
restorable_until, chunk_count, held_bytes}], chunks: [{chunk_id, document_id,
title, deleted_at, deleted_by, restorable_until, chunk_count, held_bytes}],
truncated, retention_days, held_bytes}`, newest delete first. `chunk_count` is
how many chunks the delete keeps, and `held_bytes` the bytes of their titles
and stored revisions: what it holds against the scope's quota until swept. The
top-level `held_bytes` sums the entries returned.

## Examples

```json
{"op": "list_deleted", "scope": "user"}
```

```json result
{"documents": [{"document_id": "b4407b522dc11495d3de371311db17f0", "title": "Old draft", "paths": ["/docs/old-draft"], "deleted_at": 1796880000000000000, "deleted_by": "u1", "restorable_until": 1799472000000000000, "chunk_count": 3, "held_bytes": 2048}], "chunks": [], "truncated": false, "retention_days": 30, "held_bytes": 2048}
```
