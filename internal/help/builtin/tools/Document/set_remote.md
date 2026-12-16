---
name: Document/set_remote
description: "Document op=set_remote — bind a local document to a document on a peer loomcycle, to a file in a git repository, to a Skybits doc or to a Google Doc, or a folder to a repository directory, through a document source the operator configured."
---
`set_remote` connects one of your documents to a document on another loomcycle
server, to a file in a git repository, to a Skybits doc or to a Google Doc, so that `diff_remote` and `sync` can
compare and copy between them. A folder can be bound to a directory of a git
repository (below).
**It only works with a document source the operator has configured** — you
name that source; you cannot point at an arbitrary URL. If no source is
configured, federation is not available on this server.

Binding is only a record: it contacts nobody and changes no content. The peer
is first reached by `diff_remote` or `sync`. Binding again replaces the
previous binding.

The binding records who made it: the tenant, your subject, and the agent when
you bind from a run. Every `sync` checks again that this subject may still
`sync` and `write` the document, so a right taken away after binding stops the
next sync. Binding asks the access-control verb `sync` on the document beside
`write`.

Inside a run, binding also needs the agent's `document_sync` grant to list the
binding's direction (`both` needs `pull` and `push`), for a document and for a
folder (`under_path`) alike. Unset grants none. An off-run caller needs no
grant.

## Arguments

- `source` (required) — the configured document source's name, e.g.
  `hq-docs`. Its `kind` decides what `remote_ref` names: `loomcycle` (a peer),
  `git` (a repository), `skybits` (a Skybits doc) or `google_docs` (a Google
  Doc), the last two reached through the MCP server the source names.
- `remote_ref` (required) — for a peer, the document's Path-tree path ON THE
  PEER, e.g. `/docs/runbook`; it must start with `/`, and a document id is not
  resolved on the peer. For a git source, `<branch>:<path>` of a file in the
  source's repository, e.g. `main:docs/runbook.md` (the form
  `<repository>#<branch>:<path>` is taken when the repository is the
  source's own). The path is relative, with no `.`, `..` or `.git` segment.
  For a skybits source, the Skybits doc's id or its
  `https://<host>/documents/<id>` URL; for a google_docs source, the Google
  Doc's id or its `https://docs.google.com/document/d/<id>/...` URL. The doc
  must exist (a sync never creates one), and a Google Doc must have one tab.
- `document_id` (or `id`), or `path` — one is required: the LOCAL document, by
  its id or its path. Passing both `id` and `document_id` with different values
  is refused.
- `under_path` — instead of a document: a Path folder bound to a git directory.
- `scope` — `user` (default), `agent` or `tenant`. See
  `{"op":"help","topic":"scopes"}`. `sync` and `diff_remote` read the peer's
  document in this same scope.
- `direction` — `pull` (default), `push` or `both`: what a `sync` called
  without a direction does; `push` and `both` are set explicitly. `both` is
  built for git, skybits and google_docs sources; a `sync` of a peer binding in both
  directions is refused.
- `conflict_rule` — `local` (default), `remote` or `hold`: what a sync does
  with a part both sides changed. `local` keeps this document's (and, in both
  directions, writes it into the file); `remote` takes the file's; `hold`
  writes neither side for that part until `resolve_conflict` settles it.
  Every such part is also kept as a conflict record (`list_conflicts`). Kept
  on the binding.
- `auto` — `true` lets a `push` or `both` binding sync on its own when its
  document changes here (needs the change feed; see `sync`, "Syncs no one
  calls"); default `false`.
- `images` — git sources only (a document or a folder): `inline` (default)
  or `omit`. See "Images in a git file" below. A peer, Skybits or Google Docs
  binding refuses it.

## Images in a git file

By default (`inline`) an image part is written to the file with its bytes, as
`export_md` writes it: `![caption](data:image/png;base64,...)`. With
`images: "omit"` the part keeps its heading and caption, and the bytes are
replaced by a link to the image's chunk:
`![caption](loom-image:<chunk id>)`.

- Redrawing an image alone (`set_asset`) changes nothing in the file: no
  commit, `diff_remote` shows nothing outgoing, and the binding stays
  `in_sync`.
- A pull keeps the stored image. An untouched link counts as unchanged, and a
  deleted one is a part removed in the file, which deletes nothing here. A
  caption edited in the link sets the caption. A link replaced in the file by
  a real image (a data URI) is pulled as the chunk's new image, unless the
  image here was redrawn since the last sync: then the part changed on both
  sides, `conflict_rule` decides and a conflict is recorded (the file's image
  never silently replaces the redraw).
- A folder's documents follow the folder's `images`, whatever their own
  bindings say; a change to the folder reaches them at its next sync.
- Changing `images` on an existing binding (binding again to the same file)
  changes only what loomcycle writes: the binding reads `local_ahead`, and the
  next push rewrites the file once, with no conflict and nothing pulled.
  Binding the same file again without `images` (to change the direction, the
  rule or `auto`) keeps the stored value; pass `images: "inline"` to switch
  back. Binding another file without it starts at `inline`.

`export_md` is not affected: it always writes the bytes.

## A folder and a git directory

With `under_path` and no document, `set_remote` binds a Path folder to a
directory of a git source's repository: `remote_ref` is `<branch>:<directory>`
(`main:` for the repository's top). Each document named under the folder is
bound to the file its name gives (`/kb/handbook/ops/oncall` under
`/kb/handbook` bound to `main:docs` is `docs/ops/oncall.md`) by a binding of its
own, made by the folder's first sync with the folder's identity. Binding a
folder asks `sync` and `write` on the folder. Only a git source binds a folder.

## Returns

`{document_id, source, remote_ref, bound: true}`; for a folder,
`{under_path, source, remote_ref, bound: true}`. `get_binding` shows the
whole binding. A document bound before bindings had their own record carries
`_remote` in its root chunk's fields; `set_remote`, `sync` and `unbind` move it
to the binding and remove the field.

## Errors

- `set_remote: this run's agent holds no document_sync grant for direction
  "..."` — ask an operator to add the direction to the agent's
  `document_sync`, or bind off-run.
- `set_remote: unknown document source "..."` — no source by that name is
  configured. Ask the operator; retrying with the same name is pointless.
- `set_remote: missing required field: remote_ref ...`.
- `set_remote: missing required field: document_id (or id, or path)` — name the
  local document.
- `set_remote: no such path: ...` — the local path is not in this scope.
- `set_remote: remote_ref must be <branch>:<path> ...` — a git source's
  reference names a branch and a file (or, for a folder, a directory).
- `set_remote: remote_ref "..." is not a Skybits document id or URL` — pass
  the doc's id or its `https://<host>/documents/<id>` URL.
- `set_remote: remote_ref "..." is not a Google Doc id or URL` — pass the
  doc's id or its `https://docs.google.com/document/d/<id>/...` URL.
- `set_remote: images is a git binding's setting; a peer, Skybits or Google Docs
  binding takes none` — leave `images` out.
- `set_remote: images must be "inline" (default) or "omit"`.

## Examples

Bind a local runbook to the same runbook on a peer:

```json
{"op": "set_remote", "path": "/docs/runbook", "source": "hq-docs", "remote_ref": "/docs/runbook"}
```

```json result
{"document_id": "b4407b522dc11495d3de371311db17f0", "source": "hq-docs", "remote_ref": "/docs/runbook", "bound": true}
```

Bind a document to a file on the `docs` branch of a git source:

```json
{"op": "set_remote", "path": "/docs/runbook", "source": "handbook-repo", "remote_ref": "docs:runbook.md", "direction": "push"}
```

Bind a document to a Skybits doc, syncing both ways:

```json
{"op": "set_remote", "path": "/docs/runbook", "source": "skybits", "remote_ref": "https://skybits.ai/documents/f948b718-337f-4768-97e9-0454ca80fbdd", "direction": "both"}
```

Bind a document to a Google Doc, syncing both ways and holding a part both
sides changed for a person:

```json
{"op": "set_remote", "path": "/docs/runbook", "source": "gdocs", "remote_ref": "https://docs.google.com/document/d/1AbCdEfGhIjKlMnOpQrStUvWxYz0123456789/edit", "direction": "both", "conflict_rule": "hold"}
```

Bind a document to a git file, writing its images as links to their chunks:

```json
{"op": "set_remote", "path": "/docs/runbook", "source": "handbook-repo", "remote_ref": "docs:runbook.md", "direction": "push", "images": "omit"}
```

Bind a folder to a repository directory:

```json
{"op": "set_remote", "under_path": "/kb/handbook", "source": "handbook-repo", "remote_ref": "docs:handbook"}
```

```json result
{"under_path": "/kb/handbook", "source": "handbook-repo", "remote_ref": "docs:handbook", "bound": true}
```

The same, naming the local document by id:

```json
{"op": "set_remote", "id": "b4407b522dc11495d3de371311db17f0", "source": "hq-docs", "remote_ref": "/teams/platform/runbook"}
```
