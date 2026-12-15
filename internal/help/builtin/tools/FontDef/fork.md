---
name: FontDef/fork
description: "FontDef op=fork — store a new version of a tenant font from a parent, changing its family, license or faces."
---
`fork` stores a new version from a parent (the active version unless
`parent_def_id` names another). `family`, `license` and `faces` default to
the parent's; `faces`, when given, is the whole new face list, where a face
the tenant already stored is named by `sha256`. Not promoted unless
`promote: true`.

## Arguments

- `name` (required) — the font.
- `parent_def_id` — the version to fork (default: the active one).
- `family`, `license` — replace the parent's.
- `faces` — replace the parent's faces.
- `description` — why this version.
- `promote` — default `false`.

## Returns

As `create`, with `parent_def_id`.

## Errors

- `fork: font "acme-sans" has no active version to fork: pass parent_def_id, or create it`.
- `fork: parent_def_id "..." not found` — no such version in your tenant.

## Examples

```json
{"op": "fork", "name": "acme-sans", "license": "proprietary: licensed to Acme", "promote": true}
```

```json
{"op": "fork", "name": "acme-sans", "faces": [{"weight": 400, "style": "normal", "sha256": "4f2d6c1b9a8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4"}, {"weight": 700, "style": "normal", "data": "d09GMgABAAAA"}]}
```
