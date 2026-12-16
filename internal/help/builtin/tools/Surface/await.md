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
- `after_view` — the `view` your last `op=state` or `op=await` with
  `surface` answered: return once what you see differs from it (default:
  what you see now). Already different, it returns at once.
- `timeout_s` — how long to wait, 0 to 600 seconds (default 60).
- `with_data` — also return the data model, fenced as untrusted.

## Returns

What `op=state` returns, with `changed: true`; or `{surface, rev, view,
timed_out: true}`; or `{surface, closed: true}` when the surface closed
(also when it closes while you wait).

## What to know

- A change only to what you cannot see (a node whose `visible_to` leaves
  your user out) never ends the wait and never changes `view`: the wait
  ends on `view`, what you see. `rev` is still returned (for `seen_rev`)
  and counts hidden changes too, as a person's page does. The same tree
  sent again (a revision that changed no node) is everyone's and ends
  the wait.
- One run waits at most 4 times at once; a fifth wait is refused
  `too_many_waits`.
- A park or an adoption ends it (`away` moves).
- You are admitted again every few seconds while you wait: if your user
  is removed, or your run's entry is, the wait ends `not_found`; if your
  user is demoted, what you see narrows.

## Examples

```json
{"op": "await", "surface": "fedcba9876543210fedcba98", "after_view": "3f9a0c1d2e4b5a6978c0d1e2", "timeout_s": 120}
```

## Refusals

`not_granted`, `sharing_off`, `not_found`, `invalid_argument`, `too_many_waits`,
`cancelled` (your call ended).
