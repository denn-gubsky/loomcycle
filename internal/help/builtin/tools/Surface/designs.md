---
name: Surface/designs
description: "Surface op=designs — list the built-in design systems and their themes, or read one whole."
---
`designs` lists the design systems a surface can take, each with its label,
description, default theme and themes (name and scheme): the built-ins, then
the designs your tenant stored with `DesignSystemDef` (marked `stored: true`,
with their `version`). It also lists your tenant's fonts, the ones its
operators stored with `FontDef` that have an active version, by `name` and
display `family`: name one in a design's `type` as `font:<name>`. It needs
no workspace and no open surface.

## Arguments

- `name` — one system to return whole (its type, space, shape, motion,
  density, components and themes), to read before overriding it.

## Returns

`{designs: [{name, label, description, default_theme, themes: [{name, scheme, label?}], stored?, version?}], fonts: [{name, family?}]}`,
or with `name`, `{design: {...}}` (and `stored: true, version` for a stored
design). `fonts` is `[]` when your tenant has none; it never carries a
font's files, hashes or versions.

## Limits

`unknown_system` for a name that is neither a built-in nor an active stored
design of your tenant; the refusal lists both.

## Examples

```json
{"op": "designs"}
```

```json
{"op": "designs", "name": "clear"}
```
