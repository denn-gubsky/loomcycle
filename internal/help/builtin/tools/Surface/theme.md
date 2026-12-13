---
name: Surface/theme
description: "Surface op=theme — switch only the surface's colour theme, the cheapest change of its look."
---
`theme` switches the theme of the surface's design and nothing else: the
answer to "darker, please" or "I can't read this". The page cross-fades the
colours (at once under reduced motion) and keeps the tree, the person's
input and focus as they are.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `theme` (required) — a theme of the design (`light`, `dark`, and each
  system's own, such as `sepia` or `contrast-dark`), or `auto`, which
  follows the person's light or dark setting.
- `base_design_rev` — the design's revision you switched against.

The person may switch too, with a `theme_switch` node on the page: their
pick is stored with `set_by: person` and reaches you on `input` as
`{"name": "theme", "value": ...}`, waking nothing. Whoever writes last
wins; `op=state` shows the theme set and who set it.

## Returns

`{workspace, design_rev, system, theme, themes}`.

## Limits

`no_design` when the surface has no design yet: set one with `op=design`
(for the default look, `{"system": "loom", "theme": "dark"}`).
`unknown_theme` names the design's themes; `stale_design_rev` when the
design has moved on.

## Examples

```json
{"op": "theme", "workspace": "board", "theme": "dark"}
```
