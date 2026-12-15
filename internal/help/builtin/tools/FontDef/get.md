---
name: FontDef/get
description: "FontDef op=get — read one version of a tenant font, or a font's active version by name."
---
`get` reads one version by `def_id`, or with `name` the font's active
version (marked `active: true`). The definition names each face by its
file's SHA-256; read a file with `face`.

## Arguments

- `def_id` — the version.
- `name` — the font, for its active version.

## Returns

`{def_id, name, version, definition, content_sha256, created_by, retired, ...}`.

## Errors

- `get: def_id "..." not found` — no such version in your tenant.
- `get: font "..." not found` — the font has no active version in your tenant.

## Examples

```json
{"op": "get", "name": "acme-sans"}
```
