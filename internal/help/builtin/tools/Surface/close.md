---
name: Surface/close
description: "Surface op=close — end the surface: the page closes and its channels go."
---
`close` ends the surface: the page shows that it is closed and is withdrawn,
and its channels (`events`, `input`, `state`) are dropped from the
workspace, with their messages. The workspace stays open.

A persistent surface (help topic Surface/persist) closes for good: it does
not park. A parked surface is not yours to close until you adopt it.

## Arguments

- `workspace` (required) — the workspace that shows the surface.

## Returns

`{workspace, closed: true, channels, listening}`.

## Examples

```json
{"op": "close", "workspace": "game"}
```
