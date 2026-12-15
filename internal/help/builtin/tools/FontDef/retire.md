---
name: FontDef/retire
description: "FontDef op=retire — retire one version of a tenant font, or put a retired one back."
---
`retire` marks one version retired (`retired: true`) or brings it back
(`retired: false`). Retiring the **active** version leaves the font with no
active version, so new designs cannot name it. Nothing is deleted: its face
files stay stored (and counted), so a surface that already drew the font
keeps drawing it.

## Arguments

- `def_id` (required) — the version.
- `retired` (required) — `true` to retire it, `false` to un-retire it.

## Returns

`{def_id, name, retired}`.

## Examples

```json
{"op": "retire", "def_id": "fnt_9a1c3e5b7d2f4086", "retired": true}
```
