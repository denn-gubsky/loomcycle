---
name: Surface/open
description: "Surface op=open — start a surface on your workspace and show it to your user, optionally with its first tree."
---
`open` starts a surface on a workspace your run opened: the runtime declares
the surface's channels on the workspace (`events`, `input`, `state`) and
shows the page to your user. The runtime serves the page itself; nothing
runs in the workspace.

## Arguments

- `workspace` (required) — a workspace you opened with `Workspace op=open`.
- `tree` — the first tree to show. Without it the page waits for `render`.
- `title` — the page's title, one line.
- `kind` — `page` (the default) or `panel`.
- `idle_timeout_s` — the page's own idle timeout.
- `transition` — how the first tree appears, as for `render`.
- `data` — the data model's first values, which the tree's `from`
  bindings show (help topic Surface, "Live data").
- `feeds` — the surface's first feeds, as for `op=feeds` (help topic
  Surface/feeds). A feed refused refuses the open: nothing starts.
- `persist` — keep the surface past this run (help topic Surface/persist).
  Only on a durable workspace, with the `workspace.surface_persist` grant.
- `on_event` — with `persist`: `queue` (the default) or `start` (help
  topic Surface/persist).

## Returns

`{workspace, exposure_id, base_path, rev, data_rev, feeds?, channels, listening}`.
`rev` is the tree's revision: 1 with a tree, 0 without; `data_rev` the data
model's: 1 with `data`, 0 without; `feeds` the names of the feeds set.

## Limits

- One surface per workspace: `exists` when it shows one already.
- `conflict` when the workspace declares a channel of its own named
  `events`, `input` or `state`.
- `exists` also when the workspace exposes a server of its own on port 8790,
  which a surface's page uses.

## Examples

```json
{"op": "open", "workspace": "game", "title": "Who am I?", "tree": {"id": "s1", "type": "screen", "children": [
  {"id": "q", "type": "heading", "text": "Think of an animal. Ready?"},
  {"id": "go", "type": "button", "label": "Ready", "tone": "primary", "on": {"press": {"event": "ready", "wake": true}}}]}}
```
