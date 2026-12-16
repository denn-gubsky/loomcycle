---
name: Surface/persist
description: "Surface op=persist — keep the surface past this run, on a durable workspace, so a later run of this agent adopts it."
---
`persist` keeps the surface your workspace shows after your run ends. At the
end of the run (or a `release` without `discard`) it **parks**: its people
keep opening it, as you last drew it, and what they do is kept for the next
run. A later run of this agent and the same user opens the workspace again
and takes it over with `op=adopt`.

It needs a workspace opened with `lifetime: "durable"`, the grants
`workspace.surface_persist` and `durable`, and the operator's
`workspace.surface.persist.enabled`. Your user keeps at most a few
persistent surfaces (`max_per_user`, 4 by default). You can also ask for it
when you open the surface: `op=open {..., persist: true}`.

Design for a page nobody serves live: while parked no turn of yours answers
a tap, feeds stop (their values show as stale), and only prepared reactions
(`then`) change the page. Put what a person should see on the page itself.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `on_event` — what a person's event does while parked: `queue` (the
  default) keeps it for the run that adopts the surface.
- `off` — take persistence back: the surface then closes with this run.

## Returns

`{workspace, exposure_id, persist, on_event?}`.

## Limits

- `not_durable` on a workspace that is not durable; `persist_off` when the
  operator has persistence off; `limit` past `max_per_user`; `not_granted`
  without the grants.
- `on_event: start` (a run started by a person's event) is not available
  yet.

## Examples

```json
{"op": "persist", "workspace": "board"}
```
