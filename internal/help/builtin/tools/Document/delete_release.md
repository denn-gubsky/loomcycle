---
name: Document/delete_release
description: "Document op=delete_release — remove a release, and the bodies and images no other release uses."
---
`delete_release` removes one release: its header, its recorded rows and
statements, then the bodies and images no other release of the scope uses. The
documents it recorded are not touched. A release is never removed any other
way: none is pruned on its own.

## Arguments

- `id` — the release, from `list_releases`.
- `scope` — `user` (default), `agent` or `tenant`.

## Who may

- Off-run: the scope's owner (the user, for the user scope), the tenant's
  operator, or the admin.
- In a run: only an agent whose `release_scopes` holds the scope. A run holding
  `Document` in `read` or `no_delete` mode is refused, whatever its grant.

## Returns

`{deleted: true, id, name, root_path}`.

## Examples

```json
{"op": "delete_release", "scope": "tenant", "id": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17"}
```

```json result
{"deleted": true, "id": "5f0c2a9e4b7d41c88e3a1f6b2d9c0e17", "name": "approved", "root_path": "/projects/alpha"}
```
