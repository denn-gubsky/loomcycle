---
name: DesignSystemDef/list
description: "DesignSystemDef op=list — list a design's versions, or every stored design of the tenant."
---
`list` with `name` lists that design's versions, newest first, without
their design objects (read one with `get`). Without `name` it lists every
design of your tenant: its versions, its live versions, its newest version
and its active version.

## Arguments

- `name` — one design.

## Returns

`{name, versions: [{def_id, version, retired, ...}]}`, or
`{names: [{name, version_count, live_version_count, latest_version,
active_def_id, last_updated}]}`.

## Examples

```json
{"op": "list"}
```

```json
{"op": "list", "name": "acme"}
```
