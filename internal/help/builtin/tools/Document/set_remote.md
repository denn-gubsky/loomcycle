---
name: Document/set_remote
description: "Document op=set_remote — bind a local document to a document on a peer loomcycle server that the operator configured as a document source."
---
`set_remote` connects one of your documents to a document on another loomcycle
server, so that `diff_remote` and `sync` can compare and copy between them.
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
binding's direction (`both` needs `pull` and `push`). Unset grants none. An
off-run caller needs no grant.

## Arguments

- `source` (required) — the configured document source's name, e.g.
  `hq-docs`.
- `remote_ref` (required) — the document's Path-tree path ON THE PEER, e.g.
  `/docs/runbook`. It must be a path starting with `/`; a document id is not
  resolved on the peer.
- `document_id` (or `id`), or `path` — one is required: the LOCAL document, by
  its id or its path. Passing both `id` and `document_id` with different values
  is refused.
- `scope` — `user` (default), `agent` or `tenant`. See
  `{"op":"help","topic":"scopes"}`. `sync` and `diff_remote` read the peer's
  document in this same scope.
- `direction` — `pull` (default), `push` or `both`: what a `sync` called
  without a direction does; `push` and `both` are set explicitly. `both` is
  not built yet: a `sync` on such a binding is refused until it is.
- `conflict_rule` — `local` (default), `remote` or `hold`: what a sync in both
  directions will do with a part both sides changed. Kept on the binding.
- `auto` — `true` lets the binding sync on its own when a trigger fires;
  default `false`.

## Returns

`{document_id, source, remote_ref, bound: true}`. `get_binding` shows the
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

## Examples

Bind a local runbook to the same runbook on a peer:

```json
{"op": "set_remote", "path": "/docs/runbook", "source": "hq-docs", "remote_ref": "/docs/runbook"}
```

```json result
{"document_id": "b4407b522dc11495d3de371311db17f0", "source": "hq-docs", "remote_ref": "/docs/runbook", "bound": true}
```

The same, naming the local document by id:

```json
{"op": "set_remote", "id": "b4407b522dc11495d3de371311db17f0", "source": "hq-docs", "remote_ref": "/teams/platform/runbook"}
```
