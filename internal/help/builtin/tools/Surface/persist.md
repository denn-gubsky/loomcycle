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
  default) keeps it for the run that adopts the surface; `start` keeps it
  and also starts one run of this agent as your user, whose prompt tells it
  to open the workspace and adopt the surface. One such run at a time, a
  few an hour (`max_starts_per_hour`), within your user's budget; a
  viewer's posts never start one. The run uses your user's own standing,
  read again at each start; a run your user did not start itself (an
  operator's, a schedule's) records none, so nothing starts until your
  user's own run persists or adopts the surface.
- `off` — take persistence back: the surface then closes with this run.

## Returns

`{workspace, exposure_id, persist, on_event?}`.

## Limits

- `not_durable` on a workspace that is not durable; `persist_off` when the
  operator has persistence off; `limit` past `max_per_user`; `not_granted`
  without the grants.
- With `start`, a run the budget or admission refuses is not started;
  the event stays queued for the next run.

## Examples

```json
{"op": "persist", "workspace": "board"}
```
