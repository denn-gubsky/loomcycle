---
name: FontDef
description: "FontDef tool — a tenant operator uploads the tenant's own WOFF2 fonts, versioned like a design system, for FluidUI designs to name."
---
The `FontDef` tool keeps your tenant's own **fonts**: a WOFF2 family a
FluidUI design can name for a font role beside the bundled families. It is
written by the tenant's **operators** only, over HTTP (`POST /v1/_fontdef`),
gRPC (`FontDef`), MCP (`fontdef`), the TS adapter and the Web UI's Design
systems page. No agent can call it: a font is a parser input the core takes
only from a person.

A font is a `name`, a `family` display name, a `license` and 1 to 8 `faces`.
Each face is a `weight` (100 to 900), a `style` (`normal` or `italic`), an
optional CSS `unicode_range`, and its file: `data`, the WOFF2 file as
standard base64, or `sha256`, a file your tenant already stored.

## What the core checks

- **WOFF2 only**, at most **1 MiB a face**, **8 faces a font**, and **32 MiB
  of font files a tenant** (a file named by several fonts counts once).
- Each file's container: the `wOF2` signature, a single font (not a
  collection), the header's length equal to the file's, a table count of 1
  to 64, a table directory that parses inside the file with no table twice,
  and decoded sizes within 16 MiB. The core never decodes or runs the font;
  the browser's own font sanitiser is the second check before a glyph is
  drawn.
- `name`: lower-case letters, digits and `-`, 1 to 40, and never a bundled
  font role's (`sans`, `serif`, `mono`, `rounded`, `display`, `readable`,
  `system-*`, `body`, `heading`, `numeric`) or bundled family's (`inter`,
  `source-serif-4`, `jetbrains-mono`, `nunito`, `fraunces`,
  `atkinson-hyperlegible-next`).
- `license`: required, one short line (`OFL-1.1`, `proprietary: licensed to
  <org>`). Recorded and shown, not judged.

## Naming a font in a design

A design's `type` token names a font as `font:<name>`, in a Surface
override or a stored design (`{"type": {"heading": "font:acme-sans"}}`).
The core resolves it to the font's active version when the design is set
on a surface and keeps that version for the surface; the page loads its
faces from the surface's own path. No tool answer carries the faces'
bytes; a Surface snapshot sends them, with the page, to the workspace's
browser session that draws it.

## Who may do what

- A tenant operator (`substrate:tenant`) of the tenant, only. A member token
  is refused and does not see the MCP tool.
- Everything is confined to your own tenant: another tenant's version, name
  or face hash reads as not found.

## Operations

Fetch one operation's article, with examples, as `FontDef/<op>`.

| op | What it does | Required besides `op` |
|---|---|---|
| `create` | store a version of a font, promoted by default | `name`, `family`, `license`, `faces` |
| `fork` | store a new version from a parent, not promoted by default | `name` |
| `get` | one version; by name the active version | `def_id` or `name` |
| `list` | a font's versions, or with no name every font of the tenant and the bytes stored | — |
| `retire` | retire or un-retire one version | `def_id`, `retired` |
| `promote` | make a version the active one | `def_id` |
| `face` | one stored face file, as base64 | `sha256` |

## Large families

One request is bounded (8 MiB over HTTP, 4 MiB over gRPC and MCP, base64
included). To store more faces than one request carries, `create` with some
faces, then `fork` with all of them, naming the stored ones by `sha256`.
