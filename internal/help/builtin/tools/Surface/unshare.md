---
name: Surface/unshare
description: "Surface op=unshare — take members out of the surface you shared."
---
`unshare` removes members from the surface your workspace shows. A removed
member's page stops at their next request, and an open stream within a few
seconds.

It needs the `workspace.surface_share` grant.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `members` — the entries to remove, each `{kind, id}` as `op=share` added
  it. A person who is in through a group stays until the group's entry
  goes.
- `all` — `true` removes every member. Give `members` or `all`, not both.

## Returns

`{workspace, exposure_id, removed: [{kind, id, role}]}`: the entries that
were there and are gone.

## Examples

```json
{"op": "unshare", "workspace": "plan", "members": [{"kind": "user", "id": "bob"}]}
```

```json
{"op": "unshare", "workspace": "plan", "all": true}
```
