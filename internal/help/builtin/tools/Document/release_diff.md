---
name: Document/release_diff
description: "Document op=release_diff — what changed from one document release to another, or to the live documents: documents, chunks and statements matched by id."
---
`release_diff` compares a release with a later (or earlier) release of the same
scope, or with the live documents it recorded (`to_release: "current"`). It
matches documents, chunks and statements by id, so a renamed chunk is one
changed chunk, never a removal and an addition. It writes nothing.

Against `current`, the live side is the documents the release recorded and,
for a release taken by `under_path`, the documents under that path now. A live
document the caller may not read now is not on it: it shows as removed, and its
new name is never shown. A relation with an end outside a side's documents is
compared only when that end still exists and the caller may read its document.

Both releases must be readable in full, as for `get_release`; a release that is
not is answered as missing. A document or chunk a subject erasure or a purge
redacted is reported as `erased`, titled `[erased]`, and never compared.

## Arguments

- `from_release` (required) — the release compared from.
- `to_release` (required) — the release compared to, or `current`.
- `limit` — the most changes listed (default 500, at most 5000). `counts`
  always counts every change.
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

`{from, to, changes, counts, truncated}`. `from` and `to` are each
`{id, name, content_version, created_at, redacted?}`, or `{current: true}`.
Each change is `{kind, id, document_id, change, changed?, before?, after?,
title?}`, ordered by kind (documents, chunks, statements), then document, then
id:

- a **document**: `added`, `removed`, `erased`, or `changed` in `title`,
  `type`, `status`, `tags` or `paths`;
- a **chunk**: `added`, `removed`, `erased`, or `changed` in `moved` (another
  parent, position or document), `title`, `type`, `status`, `tags`, `validity`,
  `body`, `fields` or `asset`;
- a **statement**: `added`, `ended` (gone, expired or rejected since),
  `erased`, or `changed` in `status`, `confidence`, `valid_at`, `invalid_at`,
  `expired_at`, `method`, `attributes` or `evidence`.

`before` and `after` hold the row's state on each side (titles, tags,
positions, a statement's ends and envelope), never a body. `counts` is
`{documents, chunks, statements}`, each change name to its number.

## Examples

```json
{"op": "release_diff", "scope": "tenant", "from_release": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17", "to_release": "current"}
```

```json result
{"from": {"id": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17", "name": "approved", "content_version": "9b1f…", "created_at": 1796880000000000000}, "to": {"current": true}, "changes": [{"kind": "chunk", "id": "6d1a…", "document_id": "4c2b…", "change": "changed", "changed": ["title", "body"], "before": {"title": "Scope", "status": "", "type": "", "parent_id": "9e1c…", "position": 0, "tags": []}, "after": {"title": "Scope (revised)", "status": "", "type": "", "parent_id": "9e1c…", "position": 0, "tags": []}}], "counts": {"documents": {}, "chunks": {"changed": 1}, "statements": {}}, "truncated": false}
```
