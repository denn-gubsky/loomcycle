---
name: Document/restore_document
description: "Document op=restore_document — bring back a deleted document, or a deleted chunk subtree, inside the retention window."
---
`restore_document` undoes one `delete_document` or `delete_chunk` while it is
still inside the retention window (`storage.deleted_retention_days`, default
30). It brings back the rows that delete marked, their Path-tree names and
their unique keys, re-embeds their text and puts their annotations back in the
index. Relations the delete ended, and facts it marked source-gone, come back
too, unless something else changed them since. Derived search units come back
on the next `derive_units` pass. `list_deleted` shows what can be restored.

## Arguments

- `id` (or `document_id`) — the deleted document. Or:
- `path` — the Path-tree name the document had when it was deleted (used when
  `id` is empty). With `id`, `path` is a new name to restore under instead.
- `chunk_id` — restore a chunk subtree deleted by `delete_chunk`. Its document
  must be live and its parent not deleted.
- `scope` — `user` (default), `agent` or `tenant`.

## Who may

- Off-run: the scope's owner (the user, for the user scope), the tenant's
  operator, or the admin.
- In a run: only an agent whose `restore_scopes` holds the scope.
- A run holding `Document` in `read` or `no_delete` mode is refused, whatever
  its grant.

## Returns

`{restored: true, document_id, chunks_restored, paths, note}`, or with
`chunk_id` `{restored: true, document_id, chunk_id, chunks_restored, note}`.
A chunk deleted on its own before the document was deleted stays deleted.

## Errors

- `restore_document: the name /... was taken by something else since the
  delete` — pass `path` to restore under another name.
- `restore_document: another chunk took natural_key ... since the delete` —
  delete or rename the chunk that holds the key now, then restore again.
- `restore_document: ... is not deleted`, `no such document`, `no such chunk`.
- `restore_document: this run's agent holds no restore grant for the ... scope`.
- `restore_document: the delete changed while this restore ran` — it was
  restored or removed meanwhile; check `list_deleted`.

## Examples

```json
{"op": "restore_document", "id": "b4407b522dc11495d3de371311db17f0"}
```

```json result
{"restored": true, "document_id": "b4407b522dc11495d3de371311db17f0", "chunks_restored": 12, "paths": ["/docs/old-draft"], "note": "derived search units are rebuilt by the next derive pass"}
```

Restore under a new name, because another document took the old one:

```json
{"op": "restore_document", "id": "b4407b522dc11495d3de371311db17f0", "path": "/docs/old-draft-restored"}
```
