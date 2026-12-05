---
name: Surface/render
description: "Surface op=render — replace the surface's whole tree."
---
`render` replaces the surface's tree with a new one. Nodes that keep their
`id` morph to their new place and content; new ones enter, missing ones
leave. For a small change, `patch` is cheaper.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `tree` (required) — the new root node.
- `transition` — `morph` (the default), `fade`, `slide` or `none`, or
  `{"kind", "ms"}`.

## Returns

`{workspace, rev}`: the tree's new revision.

## Examples

```json
{"op": "render", "workspace": "game", "tree": {"id": "s2", "type": "screen", "children": [
  {"id": "q", "type": "heading", "text": "Does it live in water?"},
  {"id": "answers", "type": "row", "children": [
    {"id": "yes", "type": "choice", "label": "Yes", "emoji": "🌊", "value": true, "on": {"press": {"event": "choose", "wake": true}}},
    {"id": "no", "type": "choice", "label": "No", "emoji": "🌳", "value": false, "on": {"press": {"event": "choose", "wake": true}}}]},
  {"id": "wait", "type": "thinking", "text": "Hmm…"}]}}
```
