---
name: DesignSystemDef/check
description: "DesignSystemDef op=check — validate a design and return it resolved, without storing it."
---
`check` holds a design to the checks `create` applies and returns it
resolved, as the page would draw it, without storing anything and without
a grant. An editor uses it for a live preview; use it yourself to find
every refusal before you create.

## Arguments

- `design` (required) — the whole design object.
- `name` — the name it would be stored under (checked as `create` checks
  it).

## Returns

`{ok: true, resolved: {label, description, tokens, attrs, themes,
theme_order, default_theme}, content_sha256}`.

## Errors

The design refusals of `create`.

## Examples

```json
{
 "op": "check",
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
 }
}
```
