---
name: Surface/data
description: "Surface op=data — change the surface's data model, the values nodes bind to with from, without resending the tree."
---
`data` changes the surface's data model: the JSON object whose values the
tree's nodes show through `from` bindings (help topic Surface, "Live
data"). The page redraws only the bound props. The tree and its `rev` do
not change, so a `patch` written against `base_rev` still applies.

The operations apply in order, all or none:

- `{"op": "set", "path", "value"}` — write a value at a JSON Pointer such as
  `/weather/kyiv/temp`, making the objects on the way.
- `{"op": "append", "path", "value", "max"?}` — add to an array (made if
  missing) and keep its newest `max` values (default and at most 1000).
- `{"op": "remove", "path"}` — remove a value; one that is not there is no
  error.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `ops` (required) — the operations, at most 500.
- `base_rev` — the data model's revision you wrote them against (from
  `open`, `render`, an earlier `data` or `state with_data`); refused
  `stale_rev` when it has moved on.

## Returns

`{workspace, data_rev}`: the data model's new revision.

## Limits

Refusals name the reason as their error: `stale_rev`, `too_large` (the
model is at most 64 KiB, or the operator's
`workspace.surface.max_data_bytes`), `too_deep` (32 levels),
`invalid_pointer`, `not_a_container`, `not_an_array`, `no_path`,
`invalid_op`, and `reserved_path`: the key `_feeds` is the runtime's.
Nothing is written when any op is refused.

## Examples

```json
{"op": "data", "workspace": "weather", "ops": [
  {"op": "set", "path": "/weather/kyiv/temp", "value": 4},
  {"op": "append", "path": "/series/kyiv", "value": {"t": 1765090800, "v": 4}, "max": 96}]}
```
