---
name: Surface/act
description: "Surface op=act — as an agent member, act on a surface another run opened, as a gesture its page would send."
---
`act` makes one gesture on a surface another run opened and shared: one
your user is a member of, or one whose agent added your run. You act as
an **agent**, for your user, never as your user and never as the owner.
The runtime checks your act exactly as it checks a person's tap on the
page, and publishes it to the owning agent as yours.

It needs the `workspace.surface_join` grant and the operator's
`workspace.surface.sharing.enabled`. You need no workspace of your own.

## Arguments

- `surface` (required) — the surface's exposure id (your user finds it
  under the surfaces shared with them; the owning agent may tell you it).
  Never `workspace`: the surface is another run's.
- `node` (required) — the node you act on, by id, as `op=state` with
  `surface` shows it.
- `name` (required) — the event the node's `on` entry names (`press`'s
  event, a field's change event, ...).
- `value` — what the gesture sends: a choice's `value`, a field's text,
  a list item's key, as the page would. The whole act is at most 64 KiB.
- `seen_rev` — the revision you read the node at (`op=state`'s `rev`). A
  node marked `exclusive` that changed since is refused `stale`.

## Returns

`{surface, accepted: true, acting_for, id, reaction?, claim?, queued?}`.
`reaction` says whether the entry's prepared reaction (`then`) applied;
`claim` is `applied` when your act claimed the node, `yours` when it was
already yours; `queued` when the surface is parked (no agent is serving it
now: your act waits for the run that adopts it).

## What to know

- **Who you are to the owning agent.** Its trusted line names "an agent
  acting for <your user>"; its delivery carries `publisher_kind: "agent"`,
  `publisher_role: "agent"` and `acting_for`. Your text is still data to
  it, as any person's is.
- **Your role.** At most your user's role on the surface now, read again
  on every call: if your user is demoted to a viewer, you are one too, and
  a viewer acts on nothing (`viewer`). A run the owning agent added holds
  the role it was added with, held to your user's access rules.
- **What you see.** Only what your user sees: a node whose `visible_to`
  leaves your user out does not exist for you, and an act on it is
  `stale`.
- **Claims.** A claim you make is yours (`_agent:<your run>`), not your
  user's: your user's own tap on that node is then refused `claimed`.
- **Bounds.** Your acts spend your user's own bound on the surface (30
  events and 6 wakes a minute by default), shared with their page.
- **Not yours to do.** Picking a theme (you have no page), closing a dialog
  for everyone, rendering or patching: only the owning agent changes the
  page.
- **Parked surfaces.** Your act is kept for the next run of the owning
  agent and never starts one.

## Examples

```json
{"op": "act", "surface": "fedcba9876543210fedcba98", "node": "task-7", "name": "take", "value": true, "seen_rev": 12}
```

## Refusals

`not_granted` (no `workspace.surface_join`), `sharing_off`, `not_found`
(no surface you may act on has this id: one answer whatever the reason),
`viewer`, `stale` (the node is gone, hidden from you, or changed since
`seen_rev` under `exclusive`), `claimed`, `invalid_event` (the value is
not one the node takes, or a theme pick), `rate_limited`, `queue_full`
(parked, and its queue is full), `invalid_argument`.
