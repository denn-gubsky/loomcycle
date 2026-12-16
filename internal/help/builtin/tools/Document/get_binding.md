---
name: Document/get_binding
description: "Document op=get_binding — one document's binding to an outside copy: source, reference, direction, conflict rule, who it acts as, and its last sync."
---
`get_binding` reads the binding `set_remote` made for one document. It writes
nothing and contacts nobody.

## Arguments

- `document_id` (or `id`), or `path` — the local document.
- `under_path` — instead of a document: a Path folder bound to a git directory.
- `scope` — `user` (default), `agent` or `tenant`.

## Returns

An unbound document: `{document_id, bound: false}`.

A bound one: `{document_id, bound: true, source, remote_ref, kind, direction,
conflict_rule, auto, images?, tenant_id, subject, agent?, state, last_sync_at?,
last_outcome?, remote_revision?, local_hash?, created_at?, legacy}`.

- `images` — a git binding only: `inline` (image bytes in the file) or
  `omit` (a link to the image's chunk); see `set_remote`.

- `kind` — what the source is: `loomcycle` (a peer loomcycle), `git` (a file
  in a repository), `skybits` (a Skybits doc) or `google_docs` (a Google
  Doc).
- `subject` — who a sync acts as: the subject that made the binding. Each sync
  checks again that it may still `sync` and `write` the document.
- `state` — `never_synced` until the first sync, then `in_sync` or `error`; a
  git, Skybits or Google Docs binding also `local_ahead`, `remote_ahead`, `conflicts`, `diverged`, `remote_gone` or
  `needs_reauth`; a Skybits binding also `needs_review` (the account's settings
  blocked the sync's edit or hold it for review).
- `remote_revision` — for a git binding, `<commit>:<blob>`: the commit read
  and the file's blob id at the last sync; for a Skybits binding, the doc's
  revision; for a Google Docs binding, the doc's `revisionId` as read at the
  last sync. A refused write (a part the Google Doc cannot take) leaves
  `last_outcome: failed` and `state: error`.

With `under_path` and no document, `get_binding` reads a folder's binding:
`{under_path, folder: true, bound, source, remote_ref, kind, direction, ...}`.
- `legacy: true` — the document was bound before bindings had their own record
  and still carries `_remote` in its root's fields; it is read as a `pull`
  binding whose subject is the root's author. The next `set_remote`, `sync` or
  `unbind` turns it into a record.

## Examples

```json
{"op": "get_binding", "path": "/docs/runbook"}
```

```json result
{"document_id": "b4407b522dc11495d3de371311db17f0", "bound": true, "source": "hq-docs", "remote_ref": "/docs/runbook", "kind": "loomcycle", "direction": "pull", "conflict_rule": "local", "auto": false, "tenant_id": "acme", "subject": "u1", "state": "in_sync", "last_sync_at": 1796880000000000000, "last_outcome": "ok", "created_at": 1796870000000000000, "legacy": false}
```
