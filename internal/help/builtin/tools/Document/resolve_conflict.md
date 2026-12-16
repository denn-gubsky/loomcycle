---
name: Document/resolve_conflict
description: "Document op=resolve_conflict — settle one conflict record of a git, Skybits or Google Docs binding: the chosen text is written to whichever side lacks it, that part alone."
---
`resolve_conflict` settles a record `list_conflicts` shows. The chosen text —
this document's current part (`take: local`), the file's current part
(`take: remote`), or a text you give (`take: text`) — is written to each side
that does not hold it yet: here with `update_chunk` (the part's `history` keeps
what it replaced), in the file as one commit that replaces that part alone and
keeps every other byte, or in a Skybits doc as one exact replace of that
section (refused, writing nothing there, when the section changed since it was
read), or in a Google Doc as one update of that section under the revision
read (refused, writing nothing there, when the doc changed since). On a Google
Doc's title and opening text only the opening text is written there: the
doc's title is never written by a sync. The binding's base then records the chosen text, so the
next `sync` finds the part agreed. The record becomes `resolved`.

It asks what a sync asks: the access-control verbs `sync` and `write` on the
document, the binding's subject's current rights, and, inside a run, the
agent's `document_sync` grant for the side it writes — `push` for `local`,
`pull` for `remote`, both for `text`. Off a run no grant is asked. A resolution
writes one `document_sync` audit line.

## Arguments

- `document_id` (or `id`), or `path` — the document the record belongs to.
- `conflict_id` — the record, as `list_conflicts` returns it.
- `take` — `local`, `remote` or `text`.
- `body` — with `take: text`, the text both sides get.
- `title` — with `take: text`, the part's title (default: this side's).
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

`{conflict_id, document_id, resolved: true, take, written_local,
written_remote, commit?, image_not_taken?}`. A side that already held the
chosen text is not written.

On a git binding with `images: omit`, `take: remote` on an image part whose
file holds the image's bytes (a data URI put over the link) takes the image
too, as a pull does. One the image store refuses (its type or size) is named
in `image_not_taken`, and the stored image stays.

## Errors

- `resolve_conflict: this run's agent holds no document_sync grant for direction "..."`.
- `resolve_conflict: no conflict record ... on this document` — the id is not
  one of this document's records.
- `resolve_conflict: the record is already resolved (...)`.
- `resolve_conflict: this document no longer holds the part` / `the file no
  longer holds the part` — sync the document: the record is renewed or
  resolved there.
- `resolve_conflict: the file changed while the conflict was being resolved;
  nothing was written there` — sync, then resolve again.

## Examples

```json
{"op": "resolve_conflict", "path": "/docs/runbook", "conflict_id": "6f1c0b8e2a4d4e1f9a7b3c5d2e8f0a11", "take": "text", "body": "run it from either place"}
```

```json result
{"conflict_id": "6f1c0b8e2a4d4e1f9a7b3c5d2e8f0a11", "document_id": "b4407b522dc11495d3de371311db17f0", "resolved": true, "take": "text", "written_local": true, "written_remote": true, "commit": "4e1d2c3b5a6f7e8d9c0b1a2f3e4d5c6b7a8f9e0d"}
```
