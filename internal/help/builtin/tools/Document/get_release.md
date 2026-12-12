---
name: Document/get_release
description: "Document op=get_release — one release's header, by id or by name under its root path."
---
`get_release` returns one complete release's header. A release the caller may
not read (a document it recorded is unreadable at one of its recorded Path
names) is answered as missing.

## Arguments

- `id` — the release. Or:
- `name` with `under_path` — the release by name under its root path (`/` when
  `under_path` is left out).
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

`{release: {id, name, root_path, selection, content_version, fingerprint, note,
actor, created_at, documents, chunks, statements, assets, bytes}}`.

## Examples

```json
{"op": "get_release", "scope": "tenant", "name": "approved", "under_path": "/projects/alpha"}
```

```json result
{"release": {"id": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17", "name": "approved", "root_path": "/projects/alpha", "selection": {"under_path": "/projects/alpha"}, "content_version": "9b1f…", "fingerprint": "3c7a…", "actor": "u1", "created_at": 1796880000000000000, "documents": 4, "chunks": 57, "statements": 12, "assets": 1, "bytes": 81234}}
```
