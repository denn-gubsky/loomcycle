---
name: DesignSystemDef/fork
description: "DesignSystemDef op=fork — store a new version of a design from a parent, not promoted by default."
---
`fork` stores a new version of `name`. Its parent is `parent_def_id`, or
the name's active version. With `design` the new version is that whole
design; without it, a copy of the parent (to re-point lineage, or before
promoting a copy). It is not promoted unless `promote: true`.

## Arguments

- `name` (required) — the design.
- `parent_def_id` — the version to fork (default: the active one).
- `design` — the new whole design (default: the parent's).
- `description` — why this version.
- `promote` — `true` to make it active at once.

## Returns

As `create`.

## Errors

- `fork: design "x" has no active version to fork` — pass `parent_def_id`.
- `fork: parent_def_id "..." not found` — no such version in your tenant.
- The design refusals of `create`.

## Examples

```json
{"op": "fork", "name": "acme", "promote": true, "description": "a copy to roll back to"}
```
