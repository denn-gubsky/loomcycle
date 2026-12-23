# Design systems and themes (RFC HM Amendment 4)

[FluidUI](../FLUIDUI.md)

The agent chooses how a surface looks and changes it while the person uses it, without resending the tree. A **design system** is a set of typed choices: fonts, text size and scale, spacing, corners, borders and shadows, motion, density, and how each component is drawn. Each system holds one or more named colour **themes**. The core checks a design and resolves it; the page draws the result. With no design, a surface looks exactly as before, the client's own colours included.

**The built-ins.** Each has a `light` and a `dark` theme.

| System | For | Extra themes |
|---|---|---|
| `loom` | the default look: system fonts, soft cards, a blue accent | (none) |
| `paper` | reading and reports: a serif text face, airy spacing, outlined cards, rules under headings | `sepia` |
| `slate` | dashboards and dense data: compact, zebra tables, a full chart grid | `midnight` |
| `bloom` | friendly and playful: a rounded face, pill buttons, raised cards, smooth chart lines | `sunny`, `night` |
| `mono` | technical, terminal-like: monospace, square corners, upper-case buttons | `amber`, `green` |
| `clear` | accessibility first: a large readable face, a strong focus ring, no motion | `contrast-light`, `contrast-dark` (7:1) |

`Surface op=designs` lists them with their themes, beside the tenant's stored designs and font names (see [A tenant's own fonts](#a-tenants-own-fonts)), and needs no workspace; `{"op": "designs", "name": "paper"}` returns one whole, to read before overriding it.

**Picking and changing a design.**

- **On open or render:** `design: {"system": "paper", "theme": "auto", "overrides": {...}, "blend_host": false}`. A `render` without `design` keeps the one set.
- **Without a tree:** `{"op": "design", "workspace": "w", "design": {...}}` replaces the design; `{"op": "theme", "workspace": "w", "theme": "dark"}` switches only the theme. Both answer `design_rev` and take `base_design_rev`. Neither moves the tree's `rev` or the data's `data_rev`.
- **`overrides`** is a partial design merged over the system key by key:

  ```json
  {"type": {"base_px": 20}, "space": {"gap": 5}, "density": "spacious",
   "components": {"button": {"variant": "outline"}},
   "themes": {"light": {"accent": "#0b6e4f"},
              "ocean": {"scheme": "dark", "label": "Ocean", "bg": "oklch(0.2 0.04 230)"}}}
  ```

  A new theme needs a `scheme` and takes the colours it leaves out from the system's first theme of that scheme. Up to 8 themes; overrides up to 16 KiB.

**What a design holds.** Every value is a number in a range, an item of a list, a font role or a colour; none is CSS.

- **`type`:** font roles for `body`, `heading`, `numeric` (stat, gauge, table and chart figures) and `mono`, one of `sans`, `serif`, `mono`, `rounded`, `display`, `readable`, `system-sans`, `system-serif`, `system-mono`, or `font:<name>` for a font of the tenant's (see [A tenant's own fonts](#a-tenants-own-fonts)); `base_px` 12–24, `scale` 1.1–1.5 (the step between heading sizes), `line_height` 1.1–2, `weight_body` and `weight_heading` 300–800, `heading_tracking` −0.05–0.1 em.
- **`space`:** `unit_px` 2–8, and `gap`, `pad` and `page_pad` as counts of units (0–12); `max_width_px` 480–1600.
- **`shape`:** `radius_px` and `control_radius_px` 0–32 (or 999, a pill), `border_px` 0–3, `elevation` `none`, `soft` or `raised`.
- **`motion`:** `duration_ms` 0–800, `easing` `standard`, `emphasized` or `linear`. The person's reduced-motion setting always wins.
- **`density`:** `compact`, `comfortable` or `spacious`: control height, row height and padding. No tap target is under 32 px.
- **`components`:** button `variant` (`solid`, `outline`, `soft`, `ghost`; the look of the main action), `shape` (`rounded`, `pill`, `square`) and `case` (`none`, `upper`); card `style` (`flat`, `outlined`, `raised`, `filled`); input `style` (`outlined`, `filled`, `underline`); badge `style` (`soft`, `outline`, `solid`); heading `rule`; table `style` (`lines`, `zebra`, `plain`); chart `line_px`, `grid` (`none`, `light`, `full`) and `curve` (`linear`, `smooth`); stat `align`; gauge `track` (`thin`, `regular`, `thick`).
- **`themes`:** each a `scheme` (`light` or `dark`), an optional `label`, the colours `bg`, `surface`, `fg`, `muted`, `border`, `accent`, `accent_fg`, `focus`, `good`, `warn`, `bad`, `info`, and 8 `series` colours for charts. A colour is `#rgb`, `#rrggbb`, `#rrggbbaa`, `rgb()`, `hsl()` or `oklch()`; the core parses it and keeps only the colour it names.

**Fonts.** The named roles are drawn in fonts bundled in the binary, all under the SIL Open Font License:

| Role | Family |
|---|---|
| `sans` | Inter |
| `serif` | Source Serif 4 |
| `mono` | JetBrains Mono |
| `rounded` | Nunito |
| `display` | Fraunces |
| `readable` | Atkinson Hyperlegible Next |
| `system-sans`, `system-serif`, `system-mono` | the device's own fonts |

- **What ships:** each family as one variable woff2, upright only, covering Latin, Latin Extended and Cyrillic. Fraunces and Atkinson Hyperlegible Next have no Cyrillic; those letters are drawn in the device's fonts. Together with their licences they stay under 2 MiB.
- **Where they come from:** the core serves them on the surface's own path, `./_fluid/fonts/<file>`, under the page's `font-src 'self'`. Nothing is fetched from another site, and a design can name only a role or a tenant's font by name, never a font file or a URL.
- **What a page loads:** only the files of the roles its design draws, with `font-display: swap`, so text shows at once in the fallback and changes face when the file arrives. A page with no design loads none. A file's name carries its content's hash, so the browser keeps it for a year.
- **Custom components:** an `x-` component's frame loads no font; it draws each role in the device's fonts.

**Readable or refused.** The core checks each theme's contrast (WCAG 2.x): text pairs (`fg` on `bg` and on `surface`, `muted` and `accent` on `bg`, `accent_fg` on `accent`) at least 4.5:1, a `contrast-` theme 7:1, and `focus` and the tones on `bg` at least 3:1. Borders are decoration and are not checked. A design below the floor is refused `low_contrast`, naming the theme, the pair and its ratio.

**Themes and who switches them.**

- **The agent** sets `theme` or switches it with `op=theme`. The page cross-fades the colours, or switches at once under reduced motion; it never rebuilds the tree or moves focus.
- **`auto`** draws the first theme of the person's scheme: the client's `color_scheme`, else the browser's. When the browser asks for more contrast and the design has a `contrast-` theme of that scheme, `auto` draws it. It follows changes live.
- **The person** switches with a `theme_switch` node, drawn as a segmented control of the themes it lists that the design has, each labelled by the theme's `label` (or its name; `auto` as "Auto"):

  ```json
  {"id": "look", "type": "theme_switch", "label": "Theme", "themes": ["auto", "light", "dark", "contrast-light"]}
  ```

  - **A tap** switches the page at once, with no model turn. The arrow keys move the selection.
  - **The core** checks it (a trusted gesture, a theme of the switch and of the stored design), stores the theme by compare-and-set with `set_by: person`, and publishes `{"kind": "event", "node": "look", "name": "theme", "value": "dark"}` on `input`, with no wake: the agent sees it with its next turn and on `state`.
  - **Afterwards:** a later `op=theme` or `op=design` of the agent's wins, as any later write does, and the control shows the stored theme whoever set it. When the agent's change lands between the tap and the core's write, the tap is skipped and the page goes back to the stored theme.
  - **The rules:** a switch takes no `on`, lists 2 to 8 distinct themes, each the design's or `auto` (else `unknown_theme`), and needs a design (else `no_design`); a new design must keep the themes a switch on the page lists.
- **`op=state`** reports `design`: `system`, `theme`, `theme_resolved` (the theme the page draws, as it reports it), `scheme`, `set_by`, and the themes. The agent adapts from there: "bigger text" is `type.base_px`, "less cramped" is `density` or `space`, "I can't read it" is `clear` or a `contrast-` theme.

**Per node.** A few props pick among the design's options, never a raw value. A value outside its list is refused `invalid_tree`; on a type it does not apply to, the prop stays free and unread, as any unknown prop is.

| Prop | On | Values |
|---|---|---|
| `variant` | `button`, `choice` | `primary` (the design's main action), `secondary`, `ghost`, `danger`; it replaces `tone` |
| `size` | `button`, `choice`, `choices`, `text_input`, `number_input`, `date_input`, `slider`, `toggle`, `rating`, `theme_switch`, `text`, `heading` | `sm`, `md`, `lg`: text is never under 12 px, a button never under 32 px |
| `gap`, `pad` | `screen`, `stack`, `row`, `grid`, `card`, `form` | 0 to 12 steps of the design's space unit (4 px with no design) |
| `style` | `card` | `flat`, `outlined`, `raised`, `filled`, over the design's card style |

`ghost` and `danger` draw their text in the theme's `fg`, `danger` marked by a border in the `bad` tone, so every variant keeps a pair the contrast floor holds.

**The client's look.** A design wins over the colours and fonts a client sends as host tokens. With `blend_host: true` the page keeps the client's `bg`, `fg`, `muted`, `card`, `border`, `accent`, `accent-fg`, fonts and `radius`, and takes everything else from the design: sizes, spacing, density, motion and component styles. A client colour pair that would fall below the floor is drawn in the design's own two colours instead, and `state` names it in `host_blend_rejected`.

**Custom components.** An `x-` component's frame gets the drawn theme's tokens set as `--fl-<name>` on its own document, so its CSS can read `var(--fl-bg)`, and its optional `theme({theme, scheme, tokens})` is called on each switch. It never gets the client's tokens.

**Refusals:** `unknown_system`, `unknown_theme`, `unknown_token`, `out_of_range`, `invalid_color`, `low_contrast`, `too_large`, `stale_design_rev`, and `no_design` for a theme switch before any design is set.

## A tenant's own design systems

An organisation defines its brand once and every agent of the tenant uses it. The `DesignSystemDef` tool stores the tenant's own design systems; every agent then names one as `design.system`, exactly as it names a built-in, `overrides` included. `op=designs` lists them after the built-ins, marked `stored: true` with their `version`, and `{"op": "designs", "name": "acme"}` returns one whole. A name that is neither a built-in nor an active stored design is refused `unknown_system`, listing both.

- **Where it is written:** HTTP `POST /v1/_designsystemdef`, the gRPC `DesignSystemDef` RPC, the MCP tool `designsystemdef`, the TS adapter's `designSystemDef()`, the Python adapter's `design_system_def()`, and the Web UI's **Design systems** page under agents, which edits the design as JSON beside a live preview of each theme.
- **What it stores:** a whole design object, the shape `op=designs` returns for a built-in, held to the checks above, contrast included. The name is a lower-case letter, then letters, digits and `-`, at most 32, and never a built-in's, so a name always resolves the same way.
- **Versions, as a skill definition has them:**
  - `create` stores a version, promoted by default; `fork` stores a new version over the active one (or `parent_def_id`), not promoted by default;
  - `get` reads a version by `def_id`, or by `name` a built-in whole or the active version; `list` lists a design's versions, or with no name every design of the tenant;
  - `retire` retires or un-retires a version (retiring the active one leaves the name with none), and `promote` makes a version the active one;
  - `check` validates a design and returns it resolved, storing nothing.

  Each version is content-addressed: `content_sha256` over the name and the body.
- **Who may write:** reading and using a design need no grant. Writing (`create`, `fork`, `retire`, `promote`) needs `design_def_scopes` on the agent, `any` or `named:<design>`, and a sub-agent holds it only where its parent holds it too. An operator writes from its own calls. The route, the RPC and the MCP tool are a tenant operator's: a member token is kept out.
- **Confined to the tenant:** the tenant is the caller's, never the input's. Another tenant's design never lists, resolves or reads, even by its `def_id`.
- **Pinned at use:** a surface stores the design it resolved. A new version reaches the surfaces opened, or given `op=design`, after it; a surface already showing keeps its look until the agent sets the design again.

## A tenant's own fonts

An organisation uploads its own brand fonts once, as WOFF2 files, and keeps them for its designs beside the six bundled families. The `FontDef` tool stores them, and a design names one as `font:<name>` for a font role.

- **Where it is written:** HTTP `POST /v1/_fontdef`, the gRPC `FontDef` RPC, the MCP tool `fontdef`, the TS adapter's `fontDef()`, the Python adapter's `font_def()`, and the **Fonts** panel of the Web UI's Design systems page, which takes `.woff2` files, a weight, style and optional unicode-range per face and the license, and draws sample text in each face before it is saved.
- **Who writes it:** a tenant operator, only. No agent can call it, whatever its grants: it is not in the agent tool catalog, it refuses a call made inside a run, and the route, the RPC and the MCP tool are a tenant operator's, kept from members. A font is a parser input the core takes only from a person.
- **What it stores:** a `name` (lower-case letters, digits and `-`, 1 to 40, never a bundled font role's or family's), a `family` display name, a `license` (required, one short line such as `OFL-1.1`; recorded and shown, not judged) and 1 to 8 `faces`, each a `weight` (100 to 900), a `style` (`normal` or `italic`), an optional CSS `unicode_range`, and its file: `data`, the WOFF2 file as standard base64, or `sha256`, a file the tenant already stored.
- **What the core checks:** WOFF2 only; each file at most 1 MiB, with the `wOF2` signature, a single font (a collection is refused), the header's length equal to the file's, 1 to 64 tables in a directory that parses inside the file with no table twice, and decoded sizes within 16 MiB. The core never decodes or runs the font: the browser's own font sanitiser checks it again before any glyph is drawn.
- **Files by hash:** a face file is stored once per tenant under its SHA-256, and a version's definition names each face by that hash, so the bytes never travel in the definition and its `content_sha256` covers them. The tenant's stored font files are bounded at 32 MiB, counted once per file and checked in the same transaction as the write, so two uploads at once cannot both pass it.
- **Versions, as a design system has them:** `create` (promoted by default), `fork` (family, license and faces default to the parent's; not promoted by default), `get` (by `def_id`, or by `name` the active version), `list` (a font's versions, or every font of the tenant with `used_bytes` and `limit_bytes`), `retire`, `promote`, and `face`, which returns one stored file as base64. Retiring a version stops new designs naming it; its files stay stored.
- **Large families:** one request is bounded (8 MiB over HTTP, 4 MiB over gRPC and MCP, base64 included). Store a family larger than that in steps: `create` with some faces, then `fork` with all of them, naming the stored ones by `sha256`.
- **Confined to the tenant:** the tenant is the caller's, never the input's. Another tenant's font, version or face hash never lists, resolves or reads, and naming another tenant's hash reads as not found, so a hash tells nothing about other tenants.
- **Naming one in a design:** a `type` token (`body`, `heading`, `numeric`, `mono`) takes `font:<name>` beside the bundled roles, in a Surface `overrides` or in a stored design's body: `{"type": {"heading": "font:acme-sans"}}`. The name has a FontDef name's form; anything else is refused `out_of_range`. A stored design that names a font is checked by that form when it is written; the font itself is looked up when a surface takes the design.
- **Resolved and pinned when the design is applied:** `open`, `render` with a design, `op=design`, and a snapshot of a given tree, each in the run's own tenant. The core takes the font's active version and stores its faces, by hash, in the surface's resolved design, as it pins a stored design. A new version of the font reaches a surface only when the agent sets the design again; a theme switch keeps the pin. A name the tenant has no active version of (never stored, or retired) is refused `unknown_font`. Retiring a font stops new designs naming it; a surface that pinned it keeps drawing it until it closes, since its files stay stored.
- **Drawn with a fallback:** the token draws the tenant family first, then the bundled `sans` (`mono` for the `mono` token), then the device's fonts, so a glyph the tenant's faces lack (Cyrillic, say) still draws, and text shows in the fallback until the face arrives (`font-display: swap`). The family name in the page's styles is the core's own, `fl-t-<name>-v<version>`, never the display `family`, and the page adds each face as a `FontFace` from checked descriptors, never as stylesheet text.
- **Served on the surface's own path:** `./_fluid/fonts/t/<sha256>.woff2`, behind the exposure's authentication like the bundled fonts, as `font/woff2` with `nosniff` and a year's private `Cache-Control` (the name is the hash). A face is served only when the surface's pinned design names its hash, and it is read in the tenant of the surface's own workspace; anything else under that path is the same 404, so the route tells nothing about what this or any other tenant stores. The page's policy keeps `font-src 'self'`.
- **In a surface snapshot:** the bundle carries the faces the design pins, read in the workspace's tenant, after the bundled fonts and before the pictures; a face that does not fit in the bundle's 8 MiB is left out and its text draws in the fallback. The bundle goes to the workspace's browser session, which draws it; the picture comes back to the agent, never the faces' bytes.
- **What an agent sees:** a font's name, and the refusal `unknown_font`. `Surface op=designs` lists the tenant's fonts that have an active version as `fonts: [{name, family}]` beside the designs, read in the run's own tenant through the same lookup a design resolves by, so another tenant's font and a retired one never list. No tool answer carries a face's bytes or hash, or a font's versions, and an agent cannot write a font.
- **Custom components:** an `x-` component's frame loads no tenant font; it draws the role's fallback stack in the device's fonts.
- **Not in a runtime snapshot:** the runtime snapshot (backup) does not carry font files; a tenant uploads them again on a restored host. A restored surface whose design pins a face the host does not hold draws that text in the fallback.
