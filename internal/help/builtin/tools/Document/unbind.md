---
name: Document/unbind
description: "Document op=unbind — end a document's binding to an outside copy; the remote is never touched."
---
`unbind` ends the binding `set_remote` made: the binding and what it recorded
of the last sync go, and a `_remote` field left on the root by an older binding
is removed. The document's content is unchanged, and the remote is never
contacted or changed.

It asks the access-control verbs `sync` and `write` on the document. A run
whose tool mode is `no_delete` may not call it, and a run ends only a binding
whose direction its agent's `document_sync` grant lists (`both` needs `pull`
and `push`).

With `under_path` and no document it ends a folder's binding. The bindings
the folder made for its documents stay; each is ended with `unbind` on the
document.

## Arguments

- `document_id` (or `id`), or `path` — the local document.
- `under_path` — instead of a document: a Path folder bound to a git directory.
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

`{document_id, unbound: true, source, remote_ref}`, or `{document_id,
unbound: false}` when the document was not bound.

## Examples

```json
{"op": "unbind", "path": "/docs/runbook"}
```

```json result
{"document_id": "b4407b522dc11495d3de371311db17f0", "unbound": true, "source": "hq-docs", "remote_ref": "/docs/runbook"}
```
