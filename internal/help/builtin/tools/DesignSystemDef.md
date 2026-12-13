---
name: DesignSystemDef
description: "DesignSystemDef tool — store your tenant's own FluidUI design systems (a brand defined once), versioned like a skill, for every agent's surfaces to name."
---
The `DesignSystemDef` tool keeps your tenant's own **design systems**: the
typed tokens a FluidUI surface draws with (type, spacing, shape, motion,
density, component choices and colour themes). Once one is stored and
promoted, every agent of the tenant names it as a surface's `design.system`,
exactly as it names a built-in (`loom`, `paper`, `slate`, `bloom`, `mono`,
`clear`), and may lay `overrides` over it the same way. `Surface op=designs`
lists it beside the built-ins.

A stored design is a **whole** design object, the shape `Surface op=designs
name=<built-in>` returns, and it is checked as a built-in with overrides is:
every token typed and in range, every colour parsed, every theme over the
readable-contrast floor (text 4.5:1, a `contrast-` theme 7:1). Nothing of it
reaches the page as text.

## When to use it — and when not

- **Use DesignSystemDef** to give the whole tenant one look: a brand, a house
  style, an accessible palette everyone should start from.
- **Use `Surface op=design`** instead to change one surface's look, with
  `overrides` over a built-in or a stored design.

## Who may do what

- Reading (`get`, `list`, `check`) and using a stored design on a surface
  need no grant.
- Writing (`create`, `fork`, `retire`, `promote`) needs `design_def_scopes`
  naming the design (`named:<design>`) or `any`. A sub-agent holds it only
  where its parent holds it too.
- Everything is confined to your own tenant; another tenant's version reads
  as not found.

## Operations

Fetch one operation's article, with examples, as `DesignSystemDef/<op>` — for
example `{"op":"help","topic":"DesignSystemDef/create"}`.

| op | What it does | Required besides `op` |
|---|---|---|
| `create` | store a version of a design, promoted by default | `name`, `design` |
| `fork` | store a new version from a parent, not promoted by default | `name` |
| `get` | one version, with its design; by name a built-in or the active version | `def_id` or `name` |
| `list` | a design's versions, or with no name every design of the tenant | — |
| `retire` | retire or un-retire one version | `def_id`, `retired` |
| `promote` | make a version the one surfaces resolve | `def_id` |
| `check` | validate a design and return it resolved, storing nothing | `design` |

## Versions and open surfaces

A surface stores the design it resolved when it was set. A new version (or a
promote) reaches surfaces opened after it, and a surface given `op=design`
again; a surface already showing keeps its look.
