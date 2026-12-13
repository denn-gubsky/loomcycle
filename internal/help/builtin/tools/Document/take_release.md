---
name: Document/take_release
description: "Document op=take_release — a named, immutable record of a set of documents, to read, compare and copy from later."
---
`take_release` records a set of documents of one scope as they are now: every
chunk with its body, fields and metadata, the document rows, their tags, types
and canvas layout, their images, their Path names, and the statements touching
their chunks with their evidence. A statement with one end outside the set is
recorded too, marked `external`, with that end's id and title as they were.

A release is never searched, never edited and never pruned on its own. Bodies
and images are stored once per scope, however many releases hold them.
`content_version` is a hash of what was recorded: two releases of an unchanged
set carry the same one, so comparing versions tells whether anything changed.

Revisions, annotations, render logs, embeddings and derived units are not
recorded. Deleting a document later does not touch the releases that hold it;
the operator's `delete_document` with `purge: true, purge_releases: true`, and a
subject erasure of a person bound to a document of the tenant or an agent scope,
redact it from them (the release is then marked `redacted` and keeps the
`content_version` it recorded).

Once the release is complete, `{release_id, name, root_path, scope, actor}` is
published on the scope's `documents/released` channel, which only the runtime
writes. A refused take, or one cut off before it completed, publishes nothing.
When your access-control rules hide part of the scope from reading, nothing is
published and the answer carries `not_announced` saying why.

## Arguments

- `name` — the release's name, one line. Unique under its root path and never
  reused there: delete a mistaken release and take it again.
- `under_path` — the documents named at or under this path are the set, and the
  path is the release's root. And/or:
- `document_ids` — documents to record (with `under_path`, the union). Without
  `under_path` the root path is `/`.
- `note` — optional, at most 4000 characters.
- `scope` — `user` (default), `agent` or `tenant`.

## Refusals

- The whole take is refused when the caller may not read every document of the
  set, or a named id does not exist; the refusal names none of them.
- The tenant ontology and its scheme documents (they keep releases of their own),
  and a document whose move into the scope has not finished.
- A name already used under the root path.
- The operator's limits: `storage.document_releases.max_documents`,
  `max_bytes` and `max_per_root`.
- A set that keeps changing while it is copied: it is read again twice, then
  refused. Pause the writers and take it again.

## Who may

- Off-run: a caller who may read every document of the set and write at the
  root path.
- In a run: only an agent whose `release_scopes` holds the scope, under the
  same rules. The scope's write grant is not enough.

## Returns

`{release: {id, name, root_path, selection, content_version, fingerprint, note,
actor, created_at, documents, chunks, statements, assets, bytes},
not_announced?}`. `bytes` is what the release records before bodies and images
are shared.

## Examples

```json
{"op": "take_release", "scope": "tenant", "under_path": "/projects/alpha", "name": "approved", "note": "stage 2 sign-off"}
```

```json result
{"release": {"id": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17", "name": "approved", "root_path": "/projects/alpha", "selection": {"under_path": "/projects/alpha"}, "content_version": "9b1f…", "fingerprint": "3c7a…", "note": "stage 2 sign-off", "actor": "u1", "created_at": 1796880000000000000, "documents": 4, "chunks": 57, "statements": 12, "assets": 1, "bytes": 81234}}
```
