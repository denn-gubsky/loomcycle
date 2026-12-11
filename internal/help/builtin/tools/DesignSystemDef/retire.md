---
name: DesignSystemDef/retire
description: "DesignSystemDef op=retire — retire one version of a design, or put a retired one back."
---
`retire` marks one version retired (`retired: true`) or brings it back
(`retired: false`). Nothing is deleted. Retiring the **active** version
leaves the name with no active version: surfaces can no longer name it
until another version is promoted (one already showing keeps its look).

## Arguments

- `def_id` (required) — the version.
- `retired` (required) — `true` to retire it, `false` to un-retire it.

## Returns

`{def_id, name, retired}`.

## Errors

- `retire: missing required field: retired (true|false)`.
- `retire: def_id "..." not found` — no such version in your tenant.

## Examples

```json
{"op": "retire", "def_id": "dsd_9a1c3e5b7d2f4086", "retired": true}
```
