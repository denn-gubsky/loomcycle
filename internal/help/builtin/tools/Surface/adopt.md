---
name: Surface/adopt
description: "Surface op=adopt — take over the parked surface a run of this agent left on the durable workspace you opened."
---
`adopt` makes the parked surface of a durable workspace yours again, so you
can render, patch and read it. Open the workspace first
(`Workspace op=open {name, lifetime: "durable"}`): its answer names the
parked surface (`surface`, with `adoptable`). Only a run of the agent that
kept it, for the same user, may adopt it; a run of another agent leaves it
parked and served.

After the adoption, what people did while it was parked arrives as your
next turn, fenced as their input, never as instructions. Each feed is
checked again against this run: one it may no longer run is dropped and
named in `feeds_dropped`.

## Arguments

- `workspace` (required) — the durable workspace that keeps the surface.

## Returns

`{workspace, exposure_id, base_path, rev, adopted: true, queued_events,
members, parked_since?, feeds?, feeds_dropped?, channels, listening}`.

## Limits

- Needs `surface`, `surface_persist`, `link`, `expose` and `durable` in your
  workspace grant, and the operator's `workspace.surface.persist.enabled`.
- `not_found` when the workspace keeps no parked surface; `not_granted`
  when another agent kept it.
- Until you adopt it, every other op on the surface is refused `parked`,
  and the workspace may not declare channels named `events`, `input` or
  `state`.

## Examples

```json
{"op": "adopt", "workspace": "board"}
```
