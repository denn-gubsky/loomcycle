---
name: Document/diff_remote
description: "Document op=diff_remote — dry run: what a sync between a bound document and its peer copy or git file would change, without writing anything."
---
`diff_remote` compares a local document with the peer document it was bound to
by `set_remote` and reports the differences, changing neither side. Use it
before `sync` to decide on `pull` or `push`. Like `sync`, it needs a document
source configured by the operator, and it compares only keyed chunks (chunks
with a `natural_key`), matched by that key.

For a document bound to a git file, a Skybits doc or a Google Doc, or a folder bound to a
directory (`under_path`), `diff_remote` reads the remote and answers what `sync` in
the binding's direction (or `direction`) would answer, with `dry_run: true`,
writing nothing on either side. It asks the binding's subject's rights as a
sync does. Its answer carries the mass-change guard's reading as
`mass_change` (`changes`, `parts`, `limit`, `over`): a `sync` whose reading
is `over` writes nothing unless it passes `allow_mass_change`.

## Arguments

- `document_id` (or `id`), or `path` — one is required: the LOCAL document.
- `under_path` — instead of a document: a Path folder bound to a git directory.
- `direction` — a git, Skybits or Google Docs binding: `pull`, `push` or `both`, the sync to preview;
  default the binding's.
- `scope` — `user` (default), `agent` or `tenant`. See
  `{"op":"help","topic":"scopes"}`.

## Returns

`{source, remote_ref, remote_document_id, local_document_id, only_local,
only_remote, diverged, retagged, reparented, same, edges_only_local,
edges_only_remote, excluded_unkeyed_local, excluded_unkeyed_remote}`.

- `only_local` — keyed chunks only you have; a `push` would create them on the
  peer.
- `only_remote` — keyed chunks only the peer has; a `pull` would create them
  here.
- `diverged` — on both sides with a different title, type, status, body or
  validity period (`valid_at` / `invalid_at`).
- `retagged` — on both sides with different tags.
- `reparented` — a sync in either direction would move them in the tree.
- Each of these is a list of `{natural_key, title}`. `same` counts chunks
  whose content matches; `edges_only_*` count links present on one side;
  `excluded_unkeyed_*` count chunks with no key, which neither op can carry.
- `conflicts` (only when there are any) — keys only the peer has in this
  document that a chunk of ANOTHER local document already holds: a `pull`
  leaves that chunk alone and reports the key instead of creating it.

## Errors

- `diff_remote: this run's agent holds no document_sync grant for direction
  "..."` — inside a run, reading the remote needs the agent's `document_sync`
  to list the binding's direction. Nothing was sent. Ask an operator to grant
  it, or compare off-run.
- `diff_remote: this document is not bound to a remote (call set_remote first)`.
- `diff_remote: unknown document source ...` — ask the operator.
- `diff_remote: fetch remote document: ...` / `remote document not found at ...`
  — the peer is unreachable or has no document at `remote_ref`.
- `diff_remote: fetch remote document: ... blocked: <host> has no public
  addresses` — the source was authored at runtime and its peer is on a private
  network the operator has not allowed. Ask the operator to add that hostname
  to `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`.
- `diff_remote: base_url host "<host>" is not in LOOMCYCLE_HTTP_HOST_ALLOWLIST
  or LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST ...` — the source was authored at
  runtime and the operator does not list its host; nothing was sent. Ask the
  operator to list the host.
- `diff_remote: fetch remote document: api_key_env "$cred:<name>": tenant
  "<tenant>" has no tenant-level credential of that name` — the tenant that
  owns the source does not hold the stored credential it names; nothing was
  sent. Create it with `CredentialDef` (`scope: tenant`) in that tenant.

## Examples

Preview a sync of the local runbook:

```json
{"op": "diff_remote", "path": "/docs/runbook"}
```

```json result
{"source": "hq-docs", "remote_ref": "/docs/runbook",
 "remote_document_id": "0d9c8b7a6f5e4d3c2b1a09f8e7d6c5b4", "local_document_id": "b4407b522dc11495d3de371311db17f0",
 "only_local": [{"natural_key": "runbook:paging", "title": "Paging policy"}],
 "only_remote": [], "diverged": [{"natural_key": "runbook:rollback", "title": "Rollback plan"}],
 "retagged": [], "reparented": [], "same": 14, "edges_only_local": 0, "edges_only_remote": 1,
 "excluded_unkeyed_local": 3, "excluded_unkeyed_remote": 0}
```
