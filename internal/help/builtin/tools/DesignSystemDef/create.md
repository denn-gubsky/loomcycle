---
name: DesignSystemDef/create
description: "DesignSystemDef op=create — store a version of a design, promoted by default."
---
`create` checks a whole design and stores it as the next version of
`name` in your tenant. It is promoted by default, so surfaces naming the
design draw it from then on.

## Arguments

- `name` (required) — a lower-case letter, then letters, digits and `-`, at
  most 32. A built-in's name (`loom`, `paper`, `slate`, `bloom`, `mono`,
  `clear`) is refused.
- `design` (required) — the whole design object: `type`, `space`, `shape`,
  `motion`, `density`, `components`, `themes` (1 to 8) and `default_theme`,
  with an optional `label` and `description`. A `name` inside it must be
  `name`. Start from a built-in: `Surface op=designs name=paper`. A `type`
  token may name a font of your tenant as `font:<name>` (`FontDef`); it is
  checked by form here and looked up when a surface takes the design.
- `description` — why this version.
- `promote` — `false` to store it without making it active.

## Returns

`{def_id, name, version, parent_def_id, description, content_sha256,
created_at, created_by_agent_id, retired, definition, promoted}`.

## Errors

- `create: design "x" is not in this agent's design_def_scopes` — no grant.
- `create: low_contrast: theme "light": fg on bg is 1.30:1, under the floor
  of 4.5:1` — and likewise `out_of_range`, `invalid_color`,
  `unknown_token`, `invalid_design`, `too_large`, each naming what to fix.

## Examples

```json
{
 "op": "create",
 "name": "acme",
 "design": {
  "name": "acme",
  "label": "Acme",
  "description": "Acme brand: system fonts, a green accent",
  "type": {
   "body": "system-sans",
   "heading": "system-sans",
   "numeric": "system-sans",
   "mono": "system-mono",
   "base_px": 16,
   "scale": 1.22,
   "line_height": 1.45,
   "weight_body": 400,
   "weight_heading": 600,
   "heading_tracking": 0
  },
  "space": {
   "unit_px": 4,
   "gap": 3,
   "pad": 4,
   "page_pad": 4,
   "max_width_px": 880
  },
  "shape": {
   "radius_px": 12,
   "control_radius_px": 12,
   "border_px": 1,
   "elevation": "none"
  },
  "motion": {
   "duration_ms": 320,
   "easing": "standard"
  },
  "density": "comfortable",
  "components": {
   "button": {
    "variant": "solid",
    "shape": "rounded",
    "case": "none"
   },
   "card": {
    "style": "filled"
   },
   "input": {
    "style": "outlined"
   },
   "badge": {
    "style": "soft"
   },
   "heading": {
    "rule": false
   },
   "table": {
    "style": "lines"
   },
   "chart": {
    "line_px": 2,
    "grid": "light",
    "curve": "linear"
   },
   "stat": {
    "align": "start"
   },
   "gauge": {
    "track": "regular"
   }
  },
  "themes": {
   "light": {
    "scheme": "light",
    "label": "Light",
    "bg": "#ffffff",
    "surface": "#f5f6f9",
    "fg": "#1d2330",
    "muted": "#5d6677",
    "border": "#d9dde6",
    "accent": "#0b6e4f",
    "accent_fg": "#ffffff",
    "focus": "#0b6e4f",
    "good": "#1f8a4c",
    "warn": "#b26a00",
    "bad": "#c23b3b",
    "info": "#1f7fb0",
    "series": [
     "#0b6e4f",
     "#d9822b",
     "#2a9d8f",
     "#c2408c",
     "#6a4fc9",
     "#7a8b1f",
     "#1f7fb0",
     "#8c6239"
    ]
   },
   "dark": {
    "scheme": "dark",
    "label": "Dark",
    "bg": "#12151c",
    "surface": "#1c212b",
    "fg": "#e7eaf1",
    "muted": "#9aa3b5",
    "border": "#2c3341",
    "accent": "#7c97ff",
    "accent_fg": "#0c1020",
    "focus": "#7c97ff",
    "good": "#1f8a4c",
    "warn": "#b26a00",
    "bad": "#c23b3b",
    "info": "#5fb3e6",
    "series": [
     "#7c97ff",
     "#d9822b",
     "#2a9d8f",
     "#c2408c",
     "#6a4fc9",
     "#7a8b1f",
     "#1f7fb0",
     "#8c6239"
    ]
   }
  },
  "default_theme": "auto"
 },
 "description": "Acme brand, first cut"
}
```
