---
name: Memory/delete
description: "Memory op=delete — remove one key/value entry; reports whether it existed."
---
`delete` removes one entry by key. Deleting a key that does not exist is not
an error — the result just says `deleted: false`. It does not remove a Path
name the entry was given with `set`'s `path`; remove that with `Path op=rm`.

The deleted value is kept as the key's one previous value until the
operator's window for deleted data ends, and `restore` brings it back (see
`Memory/restore`). A Document chunk body keeps none.

## Arguments

- `scope` (required) — `agent`, `user` or `tenant`.
- `key` (required) — the entry to remove. There is no delete-by-path; resolve
  a path first if that is all you have.

## Returns

`{deleted}` — `true` when an entry was removed, `false` when there was none.

## Errors

- `delete: doc.chunk:… is a Document chunk body, which is removed through the
  Document tool ...` — delete or retire a document chunk with the Document tool
  (`delete_chunk`, `supersede_chunk`). A consolidated fact addressed by its
  `doc.chunk:` id is not refused. `doc.unit:` keys are refused too: derived
  search units are written and removed by the server only.
- `delete: missing required field: key`.
- `Memory.delete: core block "persona" ... is read_only` — the operator owns
  that key; you may not delete it.
- `Memory tool: scope "tenant" not in this agent's memory_scopes [...]` — not
  granted; retrying is pointless.

## Examples

Forget a stored preference:

```json
{"op": "delete", "scope": "user", "key": "prefs/voice"}
```

```json result
{"deleted": true}
```

Deleting a key that was never set is harmless:

```json
{"op": "delete", "scope": "agent", "key": "drafts/unused"}
```

```json result
{"deleted": false}
```
