---
name: FontDef/create
description: "FontDef op=create — upload a version of a tenant font: family, license and its WOFF2 faces."
---
`create` stores a new version of a font, numbered one above its newest, and
makes it the active version unless `promote: false`. Each face carries its
WOFF2 file as standard base64 (`data`) or names a file your tenant already
stored (`sha256`). The faces are kept sorted by weight, style and
unicode_range, and the definition names each file by its SHA-256, so the
same family hashes the same however its faces were listed.

## Arguments

- `name` (required) — lower-case letters, digits and `-`, 1 to 40, never a
  bundled font role's or family's.
- `family` (required) — the display name: letters, digits, spaces, `-`, `_`
  and `.`, at most 64 bytes.
- `license` (required) — one short line, e.g. `OFL-1.1`.
- `faces` (required) — 1 to 8 faces, each `{weight, style, unicode_range?,
  data | sha256}`; weight 100 to 900, style `normal` or `italic`.
- `description` — why this version.
- `promote` — default `true`.

## Returns

`{def_id, name, version, definition: {family, license, faces: [{weight,
style, unicode_range?, sha256, size}]}, content_sha256, created_by,
promoted}`.

## Errors

- `create: face 1: the face is not WOFF2 (no wOF2 signature); only WOFF2 is taken`.
- `create: face 1: the face's header says ... bytes, the file is ...` — a
  truncated or padded file.
- `create: face 2: sha256 "..." not found` — not a file of your tenant.
- `create: font_quota: font files over the tenant's bound: ...` — the
  tenant's stored font files would pass 32 MiB.
- `create: font name "sans" is a bundled font role's or family's`.

## Examples

```json
{"op": "create", "name": "acme-sans", "family": "Acme Sans", "license": "OFL-1.1", "faces": [{"weight": 400, "style": "normal", "unicode_range": "U+0000-00FF", "data": "d09GMgABAAAA"}]}
```
