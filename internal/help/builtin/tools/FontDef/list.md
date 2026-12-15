---
name: FontDef/list
description: "FontDef op=list — list a tenant font's versions, or every font of the tenant with the font bytes it stores."
---
`list` with `name` lists that font's versions, newest first. Without `name`
it lists every font of your tenant (its versions, live versions, newest and
active version) with `used_bytes`, the font files your tenant stores, and
`limit_bytes`, the bound on them.

## Arguments

- `name` — one font.

## Returns

`{name, versions: [...]}`, or `{names: [{name, version_count,
live_version_count, latest_version, active_def_id, active_version,
last_updated}], used_bytes, limit_bytes}`.

## Examples

```json
{"op": "list"}
```
