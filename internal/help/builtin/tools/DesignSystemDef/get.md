---
name: DesignSystemDef/get
description: "DesignSystemDef op=get — read one version of a design, with its whole design object."
---
`get` returns one version of a stored design, with its design object, so
you can read it before forking it.

## Arguments

- `def_id` (required) — the version.

## Returns

`{def_id, name, version, parent_def_id, description, content_sha256,
created_at, created_by_agent_id, retired, definition}`.

## Errors

- `get: def_id "..." not found` — no such version in your tenant.

## Examples

```json
{"op": "get", "def_id": "dsd_9a1c3e5b7d2f4086"}
```
