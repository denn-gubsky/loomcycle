---
name: FontDef/face
description: "FontDef op=face — read one stored face file of the tenant's fonts, as base64."
---
`face` returns one face file your tenant stored, by its SHA-256 (as a
definition names it), as standard base64 with its size and media type. A
hash that is not one of your tenant's files reads as not found, whoever else
holds it.

## Arguments

- `sha256` (required) — 64 lower-case hex digits.

## Returns

`{sha256, size, media_type: "font/woff2", data}`.

## Examples

```json
{"op": "face", "sha256": "4f2d6c1b9a8e7d6c5b4a39281706f5e4d3c2b1a09f8e7d6c5b4a39281706f5e4"}
```
