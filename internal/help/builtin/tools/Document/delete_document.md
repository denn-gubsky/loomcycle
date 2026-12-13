---
name: Document/delete_document
description: "Document op=delete_document — delete a document; it stays restorable (restore_document) for the retention window, then is removed for good."
---
`delete_document` deletes a whole document. Every read stops showing it and its
chunks at once, and its Path-tree names are freed, but its rows are kept for
`storage.deleted_retention_days` (default 30): `restore_document` brings it back,
`list_deleted` shows what can be. After the window a sweep removes it for good,
with its edges, tags, images and body history. To remove only part of a
document, use `delete_chunk`; to correct a fact, use `supersede_chunk`.

## Arguments

- `id` (or `document_id`) — the **document** id (not a chunk id). Or:
- `path` — the document's Path-tree name. Used only when `id` is empty.
- `scope` — `user` (default), `agent` or `tenant`.
- `purge` — `true` removes the document at once, with no restore. Only the
  operator may, off-run; a run or a member is refused.
- `purge_releases` — with `purge: true` only: also redact the document from
  every document release of the scope (`take_release`). Its recorded rows keep
  their place titled `[erased]` and lose their text, tags and Path names; the
  statements touching it lose their quotes; each release changed is marked
  `redacted`. Without it a purge leaves every release as it was: a release is
  the record its taker asked to keep.

## Returns

`{deleted: true, document_id, n_chunks_deleted}`. `n_chunks_deleted` counts the
root too. A `document_id` that matched nothing returns `n_chunks_deleted: 0`.
With `purge_releases`, also `release_rows_redacted`, `releases_redacted` and
`release_statements_redacted`. The releases are redacted before the document
is removed, so if that fails the document is kept; the same call again redacts
what is left and deletes it.

Deleting a **subject** (a document whose root chunk carries a `natural_key`)
publishes `removed` on the scope's `memory/subjects` channel, with the key, so
whatever indexes relations by subject can retire the ones that named it — other
scopes' evidence can still name that key. When your access-control rules hide
part of the scope the event is not published, and the result carries
`not_announced` saying why. The document's change feed
(`documents/<document_id>/chunks`) is purged with it. Facts elsewhere that were
derived from its text keep their quotes.

## Errors

- `delete_document: missing required field: document_id (or id, or path)`.
- `delete_document: no such path: /...` — nothing is named there in this scope.
- `an agent may not modify the ontology document ...` — the tenant ontology can
  only be changed by an operator. Retrying is pointless.
- `delete_document: /memory/... is a reserved name in the tenant scope ...` —
  the document holds a name the runtime finds a tenant-wide document by
  (`/memory/entities`, `/memory/tenant_root`); only an operator may delete it.

## Examples

Delete a document by path:

```json
{"op": "delete_document", "path": "/docs/old-draft"}
```

```json result
{"deleted": true, "document_id": "b4407b522dc11495d3de371311db17f0", "n_chunks_deleted": 12}
```

Delete an agent-scope document by id:

```json
{"op": "delete_document", "id": "b4407b522dc11495d3de371311db17f0", "scope": "agent"}
```
