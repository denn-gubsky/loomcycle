---
name: Document/list_releases
description: "Document op=list_releases — the releases of a scope, at or under a root path, newest first."
---
`list_releases` lists the complete releases `take_release` made in the scope,
newest first. A release is listed only when the caller may read every document
it recorded, asked at each Path name the release recorded, as a read of the live
document would be asked.

## Arguments

- `under_path` — only releases whose root path is at or under it.
- `limit` — at most this many (default 100, at most 1000).
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

`{releases: [{id, name, root_path, selection, content_version, fingerprint,
note, actor, created_at, documents, chunks, statements, assets, bytes}],
truncated}`.

## Examples

```json
{"op": "list_releases", "scope": "tenant", "under_path": "/projects"}
```

```json result
{"releases": [{"id": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17", "name": "approved", "root_path": "/projects/alpha", "selection": {"under_path": "/projects/alpha"}, "content_version": "9b1f…", "fingerprint": "3c7a…", "actor": "u1", "created_at": 1796880000000000000, "documents": 4, "chunks": 57, "statements": 12, "assets": 1, "bytes": 81234}], "truncated": false}
```
