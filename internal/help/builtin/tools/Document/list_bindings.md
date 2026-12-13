---
name: Document/list_bindings
description: "Document op=list_bindings — the bound documents of a scope, optionally under a path, each with its binding."
---
`list_bindings` lists the documents of a scope that `set_remote` bound to an
outside copy, each with its binding as `get_binding` shows it. A document the
caller may not read is left out. It writes nothing and contacts nobody.

A document bound before bindings had their own record (its root still carries
`_remote`) is listed once a `set_remote`, `sync` or `unbind` has touched it;
`get_binding` reads it either way.

## Arguments

- `under_path` — only documents named at or under this Path.
- `limit` — at most this many (default 100, at most 1000); `truncated: true`
  says more were left.
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

`{bindings: [{document_id, source, remote_ref, kind, direction, conflict_rule,
auto, tenant_id, subject, state, ...}], folders: [{under_path, folder: true,
source, remote_ref, ...}], truncated}`. `folders` holds the folder bindings at or
under `under_path` whose folder the caller may read.

## Examples

```json
{"op": "list_bindings", "scope": "tenant", "under_path": "/handbook"}
```

```json result
{"bindings": [{"document_id": "b4407b522dc11495d3de371311db17f0", "source": "hq-docs", "remote_ref": "/docs/runbook", "kind": "loomcycle", "direction": "pull", "conflict_rule": "local", "auto": false, "tenant_id": "acme", "subject": "u1", "state": "never_synced", "created_at": 1796870000000000000, "legacy": false}], "truncated": false}
```
