---
name: Memory/restore
description: "Memory op=restore — swap a key's one previous value back in, undoing its last set or delete; the replaced value becomes the previous one."
---
A `set` over a value, and a `delete`, keep the value they replaced as the
key's **one** previous value. `restore` swaps it back: the previous value
becomes the entry again, with its own expiry, and the value it replaces
becomes the previous one, so a restore can itself be undone. Read the previous
value first, without restoring it, with `get` and `previous: true`.

A previous value lasts until the operator's window for deleted data ends
(`storage.deleted_retention_days`, 30 days by default), or until the key's own
expiry passes, whichever comes first. Only one step back is kept: a second
`set` replaces the previous value. A `set` that writes the value already stored
keeps nothing new. Document chunk bodies (`doc.chunk:`, `doc.unit:`) keep none;
restore a deleted document with the Document tool's `restore_document`.

A restored value is not searchable by meaning until it is embedded again (set
it with `embed: true`).

## Who may restore

- In a run, the agent needs `restore_scopes` naming the scope (the same grant
  `restore_document` uses), and the scope must not be read-only for the run.
  An agent holding Memory in `no_delete` mode is refused, grant or not.
- Off-run (MCP, the Web UI), the owner of the user scope, the tenant's operator
  and the admin.

## Arguments

- `scope` (required) — `agent`, `user` or `tenant`.
- `key` (required) — the entry whose previous value to restore.

## Returns

`{restored, key, expires_at}`. Like `set`, it does not echo the value: read it
with `get`.

## Errors

- `restore: key "…" has no previous value` — never overwritten or deleted, or
  the previous value is past its window or its expiry. Retrying is pointless.
- `restore: this run's agent holds no restore grant for the user scope` — the
  operator grants it with the agent's `restore_scopes`, or restores off-run.
- `restore: a document body keeps no previous value` — use the Document tool.
- `restore: this agent's memory backend keeps no previous values` — a remote
  memory backend keeps none.
- `Memory tool: scope "user" is read-only for this run` — the run may read the
  scope but not write it.

## Examples

Undo an overwrite (read the previous value first with `get` and
`previous: true` if you are not sure what it is):

```json
{"op": "restore", "scope": "user", "key": "prefs/voice"}
```

```json result
{"restored": true, "key": "prefs/voice", "expires_at": null}
```
