---
name: Surface/patch
description: "Surface op=patch — change part of the surface's tree: replace, update, insert or remove nodes."
---
`patch` changes the tree with a list of operations, applied in order:

- `{"op": "update", "id", "props"}` — set props of a node; a prop set to
  `null` is removed. `id`, `type` and `children` are not props.
- `{"op": "replace", "id", "node"}` — put another node in its place.
- `{"op": "insert", "parent", "node", "index"?}` — add a child (at the end
  without `index`).
- `{"op": "remove", "id"}` — remove a node (not the root).

The same operations make a prepared reaction: an `on` entry's `then`, which
the runtime applies when the person triggers the event (help topic Surface,
"Prepared reactions"). A `patch` you send may change a node's `then` like
any prop, through `update` of its `on`.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `ops` (required) — the operations, at most 500.
- `base_rev` — the revision you wrote the patch against; refused when the
  tree has moved on since.
- `transition` — as for `render`.

## Returns

`{workspace, rev}`: the tree's new revision.

## Examples

```json
{"op": "patch", "workspace": "game", "base_rev": 2, "ops": [
  {"op": "update", "id": "q", "props": {"text": "Does it have fins?"}},
  {"op": "update", "id": "yes", "props": {"emoji": "🐟"}}]}
```
