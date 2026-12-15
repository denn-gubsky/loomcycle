---
name: Surface/design
description: "Surface op=design — set or replace the surface's design system and theme, without resending the tree."
---
`design` replaces the look of the surface: its design system (fonts, sizes,
spacing, corners, motion, density, component styles) and its colour theme
(help topic Surface, "The look"). The page redraws in place; the tree and
its `rev` and the data and its `data_rev` do not change.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `design` (required) — `{system, overrides?, theme?, blend_host?}`:
  - `system` — a built-in: `loom`, `paper`, `slate`, `bloom`, `mono` or
    `clear`, or a design your tenant stored with `DesignSystemDef`
    (`op=designs` lists them all and their themes). The surface keeps the
    design as it resolved now: a later version of a stored design reaches
    it only when you set the design again;
  - `overrides` — a partial design merged over the system: `type`, `space`,
    `shape`, `motion`, `density`, `components`, `themes`. A new theme needs a
    `scheme` (`light` or `dark`);
  - `theme` — one of the design's themes, or `auto` (the default), which
    follows the person's light or dark;
  - `blend_host` — keep the client's own colours and fonts, applying only the
    design's sizes, spacing and component styles.
- `base_design_rev` — the design's revision you wrote against; refused
  `stale_design_rev` when it has moved on.

`open` and `render` take the same `design`.

## Returns

`{workspace, design_rev, system, theme, themes}`.

## Limits

Values are typed (numbers in ranges, items of lists, font roles or
`font:<name>` for a font your tenant stored with `FontDef`, colours as
`#rrggbb`, `rgb()`, `hsl()` or `oklch()`), never CSS. A theme whose text
would be hard to read is refused `low_contrast`, naming the theme, the pair
and its ratio (text 4.5:1, a `contrast-` theme 7:1, focus and tones 3:1).
Other refusals: `unknown_system`, `unknown_theme`, `unknown_token`,
`unknown_font` (no active font of that name in your tenant),
`out_of_range`, `invalid_color`, `too_large` (overrides over 16 KiB),
`invalid_design`. Nothing is written when the design is refused.

## Examples

```json
{"op": "design", "workspace": "board", "design": {"system": "paper", "theme": "sepia",
  "overrides": {"type": {"base_px": 20}, "density": "spacious"}}}
```
