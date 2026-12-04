---
name: Surface/state
description: "Surface op=state — read what the surface shows and what the person's inputs hold."
---
`state` reads the surface: its tree's revision, the revision the page last
showed, and the values of the inputs your tree binds (`bind`), as the person
left them. It reads; it changes nothing.

## Arguments

- `workspace` (required) — the workspace that shows the surface.

## Returns

`{workspace, rev, shown_rev, local, host?}`. `local` maps each bind key to
its value; `shown_rev` is null until the page has reported.

## Examples

```json
{"op": "state", "workspace": "game"}
```
