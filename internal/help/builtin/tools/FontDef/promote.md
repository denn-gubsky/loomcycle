---
name: FontDef/promote
description: "FontDef op=promote — make one version of a tenant font its active version."
---
`promote` makes a live version the font's active version. A retired version
is refused: un-retire it first.

## Arguments

- `def_id` (required) — the version.

## Returns

`{def_id, name, promoted: true}`.

## Examples

```json
{"op": "promote", "def_id": "fnt_9a1c3e5b7d2f4086"}
```
