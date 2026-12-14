---
name: Document/list_conflicts
description: "Document op=list_conflicts — the records of parts a sync found changed on both sides: the base text, both versions, and which one both sides hold now."
---
`list_conflicts` lists the conflict records a git `sync` keeps. A part changed
on both sides since the last sync is settled by the binding's `conflict_rule`,
and whatever the rule did, the part is kept as a record: its text at the last
sync (the base), this side's version, the file's version, and which of them
both sides hold now. It writes nothing and contacts nobody. A record is not
part of the document and is never searched.

A record stays `open` until `resolve_conflict` settles it, or until a sync
finds the two sides agreeing on a part neither was written for (it is then
`resolved` with `resolution: sides_agree`). A later sync that finds the same
part in conflict again renews the open record instead of adding one. Records
of a document the caller may not read are left out. Deleting the document,
or `unbind`, removes its records.

## Arguments

- `document_id` (or `id`), or `path` — only this document's records.
- `under_path` — only the records of documents named at or under this Path.
- `status` — `open` (default), `resolved` or `all`.
- `limit` — at most this many records (default 50, at most 500).
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

`{conflicts: [...], truncated}`, most recently changed first. Each record:
`{id, document_id, anchor, part?, chunk_id?, rule, kept, state, base: {body},
local: {title, body}, remote: {title, body}, created_at, updated_at,
resolution?, resolved_at?}`.

- `anchor` — the part's heading path; empty with `part: "head"` for the
  document's title and the text before its first section.
- `rule` — the binding's `conflict_rule` when the record was last written.
- `kept` — what both sides hold after the sync: `local` (this side's went into
  the file), `remote` (the file's was taken here; this side's stays in the
  part's `history`), or `neither` (each side kept its own: a `hold`, or a
  one-way sync that writes only one side).
- `resolution` — `take_local`, `take_remote`, `take_text` or `sides_agree`.

## Errors

- `list_conflicts: status must be open (default), resolved or all`.

## Examples

```json
{"op": "list_conflicts", "path": "/docs/runbook"}
```

```json result
{"conflicts": [{"id": "6f1c0b8e2a4d4e1f9a7b3c5d2e8f0a11", "document_id": "b4407b522dc11495d3de371311db17f0", "anchor": "usage", "chunk_id": "0c2b7e3d9f8a4b6c1d5e2f7a9b3c8d4e", "rule": "hold", "kept": "neither", "state": "open", "base": {"body": "run it"}, "local": {"title": "Usage", "body": "run it here"}, "remote": {"title": "Usage", "body": "run it there"}, "created_at": 1796880000000000000, "updated_at": 1796880000000000000}], "truncated": false}
```
