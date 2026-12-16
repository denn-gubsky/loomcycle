---
name: Surface/await
description: "Surface op=await — as an agent member, wait until a surface another run opened changes as you see it."
---
`await` waits until a surface you joined as an agent member (help topic
Surface/act) changes as you see it, then returns what `op=state` with
`surface` returns, with `changed: true`.

It needs the `workspace.surface_join` grant.

## Arguments

- `surface` (required) — the surface's exposure id.
- `after_rev` — return once the surface has moved past this revision
  (default: the revision now). Behind the surface already, it returns at
  once.
- `timeout_s` — how long to wait, 0 to 600 seconds (default 60).
- `with_data` — also return the data model, fenced as untrusted.

## Returns

What `op=state` returns, with `changed: true`; or `{surface, rev,
timed_out: true}`; or `{surface, closed: true}` when the surface closed.

## What to know

- A change only to what you cannot see (a node whose `visible_to` leaves
  your user out) never ends the wait: you are told of what you see.
- A park or an adoption ends it (`away` moves).
- You are admitted again every few seconds while you wait: if your user
  is removed, or your run's entry is, the wait ends `not_found`; if your
  user is demoted, what you see narrows.

## Examples

```json
{"op": "await", "surface": "fedcba9876543210fedcba98", "after_rev": 12, "timeout_s": 120}
```

## Refusals

`not_granted`, `sharing_off`, `not_found`, `invalid_argument`,
`cancelled` (your call ended).
