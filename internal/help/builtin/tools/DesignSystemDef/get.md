---
name: DesignSystemDef/get
description: "DesignSystemDef op=get — read one version of a design, with its whole design object."
---
`get` returns one version of a stored design, with its design object, so
you can read it before forking it. With `name` instead of `def_id` it
returns a built-in whole (to start a design from), or the name's active
version.

## Arguments

- `def_id` — the version.
- `name` — instead of `def_id`: a built-in (`paper`, …) or a stored
  design's name.

## Returns

`{def_id, name, version, parent_def_id, description, content_sha256,
created_at, created_by_agent_id, retired, definition}` (by name, also
`active: true`), or for a built-in `{name, builtin: true, definition}`.

## Errors

- `get: def_id "..." not found` — no such version in your tenant.
- `get: design "..." not found` — no built-in and no active version of
  that name in your tenant.

## Examples

```json
{"op": "get", "def_id": "dsd_9a1c3e5b7d2f4086"}
```

```json
{"op": "get", "name": "paper"}
```
