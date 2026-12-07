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
- `transition` — how the page draws this change: `morph` (the default:
  nodes that keep their `id` move and resize, new ones fade and grow in a
  beat apart, missing ones fade out), `fade` (the whole surface
  cross-fades), `slide` (the old screen slides out and the new one slides
  in from the reading direction's end: the next step of a flow), `none`
  (no motion), or `{"kind", "ms"}` with `ms` 0-2000. It is never refused:
  an unknown kind morphs, `ms` is rounded and clamped, other keys are
  dropped. A person who asked for reduced motion sees none, and a `fade`
  or `slide` while they type in a field the new tree keeps morphs instead.
- `data` — the data model's values, replacing the whole model (help topic
  Surface, "Live data"). Without it the data stays as it is.

## Returns

`{workspace, rev}`: the tree's new revision; with `data`, also `data_rev`,
the data model's.

## Examples

```json
{"op": "render", "workspace": "game", "tree": {"id": "s2", "type": "screen", "children": [
  {"id": "q", "type": "heading", "text": "Does it live in water?"},
  {"id": "answers", "type": "row", "children": [
    {"id": "yes", "type": "choice", "label": "Yes", "emoji": "🌊", "value": true, "on": {"press": {"event": "choose", "wake": true}}},
    {"id": "no", "type": "choice", "label": "No", "emoji": "🌳", "value": false, "on": {"press": {"event": "choose", "wake": true}}}]},
  {"id": "wait", "type": "thinking", "text": "Hmm…"}]}}
```
