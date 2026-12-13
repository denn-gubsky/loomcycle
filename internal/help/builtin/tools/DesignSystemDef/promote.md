---
name: DesignSystemDef/promote
description: "DesignSystemDef op=promote — make a version of a design the one surfaces resolve."
---
`promote` makes a version the active one of its design: surfaces that
name the design from now on draw it. A retired version cannot be promoted;
un-retire it first.

## Arguments

- `def_id` (required) — the version.

## Returns

`{def_id, name, promoted: true}`.

## Examples

```json
{"op": "promote", "def_id": "dsd_9a1c3e5b7d2f4086"}
```
