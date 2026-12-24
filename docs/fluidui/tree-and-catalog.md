# The tree, the catalog and patches

[FluidUI](../FLUIDUI.md)

## The tree and catalog v1

A node is a JSON object:

```json
{"id": "q", "type": "card", "title": "Does it live in water?",
 "children": [
   {"id": "yes", "type": "choice", "label": "Yes", "value": true,  "on": {"press": {"event": "choose", "wake": true}}},
   {"id": "no",  "type": "choice", "label": "No",  "value": false, "on": {"press": {"event": "choose", "wake": true}}}
 ]}
```

- **`id`**: 1 to 64 of `A-Z a-z 0-9 _ -`, unique in the tree. It is what the page animates by: a node that keeps its id (and its type) keeps its element and morphs to its new place, size and content; a new id enters; a missing one leaves. A node whose type changes under the same id is built anew.
- **`type`**: a type of the catalog below, or a custom component `x-<name>` (see RFC HM P2 below). Any other type is refused.
- **`children`**: only on the container types.
- **`on`**: maps a gesture of the type to `{"event": "<name>", "wake": true|false, "then"?: [ops]}`, and any other key is refused. The event name is `a-z 0-9 _`, starting with a letter, at most 32. `wake` (default false) chooses the channel: `events` with `wake: true`, `input` without. `then` is a prepared reaction, a patch the core applies when the event fires (see [Prepared reactions](reactions-and-components.md#prepared-reactions-then-and-custom-components-rfc-hm-p2)). `effects` is what the page plays at the gesture ([Effects](effects.md)).
- **`bind`**: a key (a letter or `_`, then letters, digits and `_`, at most 64) under which the page keeps an input's value as the person types, without the agent. Only `choices`, `text_input`, `number_input`, `date_input`, `slider`, `toggle` and `rating` bind.
- **`from`**: binds props to the surface's data model, a prop name to a JSON Pointer (see [Live data](live-data.md#live-data-the-data-model-from-stat-gauge-and-clock-rfc-hr-p1)). Reserved like `on` and `bind`.
- **Every other key is a prop**, kept as sent; the page reads the ones its type uses. `motion` is one that any type of the catalog takes ([Motion on a node](motion.md)), and `when` another ([Effects](effects.md)). A few props pick among the design's options on the types they apply to (`variant`, `size`, `gap`, `pad`, a card's `style`; see [Design systems and themes](design-systems.md#design-systems-and-themes-rfc-hm-amendment-4)).

The TypeScript and Python clients have types for a tree and its patches: `SurfaceNode` and `SurfacePatchOp`, from `@loomcycle/client` and `loomcycle.surface_tree`.

The catalog, version 1, with what each type's events may carry (the **value rule** the core checks):

| Type | Props | Gestures | Value rule |
|---|---|---|---|
| `screen`, `stack`, `row`, `card`, `grid` | children; `card`: `title`; `grid`: `columns` (1 to 6, default 2) | — | — |
| `tabs` | children: the panels, at most 12, each with a `label` (1 to 200 characters) shown on its tab; `label` (the tab row's name), `selected` (the starting panel's index, default 0) | `change`, only when declared: switching a tab is the page's own otherwise | the index of one of its panels (0 to the panel count less one) |
| `section` | children; `title` (required, 1 to 200 characters), `open` (boolean, default false) | — (folding is the page's own) | — |
| `dialog` | children; `title`, `open` (boolean, default false) | `dismiss` (the person closed it) | no value (`null`); the core sets `open: false` in the stored tree (see "Dialogs") |
| `divider` | `spacing` (0 to 12 steps of the design's space unit, above and below) | — | — |
| `spacer` | `size` (0 to 12 steps of the design's space unit, default 4) | — | — |
| `heading` | `text`, `level` (1 to 3, default 2) | — | — |
| `text` | `text`, or `src` (a chunk of a document, below); `tone` (`muted`) | — | — |
| `markdown` | `text`, or `src` (a chunk of a document, below): bold, italic, code, `-` lists, `#` headings, `http`/`https` links; no HTML | — | — |
| `image` | `src` (a picture pinned from the store, RFC IR), `svg` (inline, rebuilt from an allowlist), `emoji`, or `file` (a picture of the workspace); `alt`; `poster`, `fit`, `aspect`, `width`, `shape`, `caption` | — | — |
| `gallery` | `label`, `layout` (`grid`, the default, or `row`), `columns` (1 to 6, default 3), `aspect` (as an image's, default `1:1`); its children are `image` nodes, at most 60 | — | — |
| `video` | `src` or `sources`; `label`, `poster`, `captions`, `controls`, `autoplay`, `loop`, `muted`, `start`, `end`, `fit`, `aspect` ([Video and sound](video-and-sound.md)) | `play`, `pause`, `seek`, `ended` | the position in seconds; `ended` none |
| `audio` | `src` or `sources`; `label`, `controls`, `autoplay`, `loop`, `muted`, `start`, `end` | `play`, `pause`, `seek`, `ended` | the same |
| `sound` | `src`, `volume`, `label`; drawn as nothing, played by an [effect](effects.md#sounds) | | |
| `lottie` | `src`; `label`, `loop`, `autoplay`, `speed`, `fit`, `aspect`, `width` ([Lottie animations](lottie.md)) | `complete` | none |
| `progress` | `value`, `max` (default 1) | — | — |
| `badge` | `text`, `tone` (`good`, `warn`, `bad`) | — | — |
| `stat` | `label`, `value`, `delta`, `good` (`up` or `down`), `spark` (numbers), `format` (see [Live data](live-data.md#live-data-the-data-model-from-stat-gauge-and-clock-rfc-hr-p1)) | — | — |
| `gauge` | `value`, `min` (default 0), `max` (default 100), `kind` (`radial` or `linear`), `bands` (`[{to, tone}]`), `format` | — | — |
| `clock` | `mode` (`time`, `countdown`, `elapsed`), `at` (RFC 3339), `tz` (e.g. `Europe/Kyiv`), `label` | — | — |
| `chart` | `label`, `kind` (`line`, `area`, `bar`, `sparkline`), `x` (`{key, type, label}`), `y` (`{key, unit, min, max, decimals, label}`), `series` (1 to 8 of `{label, points, tone}`), `window` (see [Chart and table](live-data.md#chart-and-table-rfc-hr-p5)) | — | — |
| `table` | `label`, `columns` (1 to 24 of `{key, label, align, format}`), `rows`, `row_key`, `sort` (`{key, dir}`), `max_rows` (default 50), `sortable` (boolean, default true), `selectable` (`single` or `multi`; needs `row_key`) | `select`, only on a selectable table | `single`: the key of one of the table's rows (its `row_key` field, text or a number); `multi`: an array of distinct rows' keys, in the rows' order. Each key one of the rows the core holds when the event comes (see "Lists and tables") |
| `list` | `label`, `items` (at most 500 of `{key, title, subtitle, badge, actions}`: `key` 1 to 64 of letters, digits, `_ . : -`, unique; `title` 1 to 200 characters; `subtitle`, `badge` text; `actions` at most 4 of `{name, label, variant}`, `name` as an event's, unique in the item, `variant` `primary`, `secondary`, `ghost` or `danger`) | `action` | `{"key", "action"}`: the key of one of the items the core holds when the event comes, and the name of an action declared on that item |
| `rating` | `label`, `max` (3 to 10, default 5), `value` (the starting value), `allow_half` (boolean) | `change` | a number from 0 to `max`, in steps of 1, or of 0.5 with `allow_half`; the person clears it to 0 by picking the value it holds again |
| `stepper` | `label`, `steps` (2 to 12 labels of 1 to 200 characters), `current` (a step's index, default 0) | — | — |
| `map` | `label`, `center` (`{lat, lon}`), `zoom` (0 to 22), `markers` (at most 500 of `{id, lat, lon, label, tone}`), `trail` (see "Map") | — | — |
| `thinking` | `text`: shown after a waking event until the next revision | — | — |
| `toast` | `text`: shown briefly | — | — |
| `choice` | `label`, `emoji`, `value` (required), `selected` | `press` | exactly the node's own `value` (compared by meaning: `1` and `1.0` match, key order does not count) |
| `button` | `label`, `tone` (`primary`) | `press` | no value (`null`) |
| `choices` | `label` (shown on the page only by a `dropdown`; for a `list` or `segmented` it only names the group for a screen reader, so put a `text` above to show it), `options` (1 to 100 of `{value, label}`, each with a value), `multiple` (boolean), `display`: `list` (the default), `dropdown` (the browser's select; with `multiple`, a list box) or `segmented` (a row of segments: one option of at most 8, no `multiple`) | `change` | one option's value; with `multiple`, an array of distinct option values |
| `text_input` | `label`, `placeholder`, `max_length` (1 to 10000, default 2000), `multiline` (boolean: a text area), `rows` (2 to 20, a multi-line field's height, default 3) | `change`, `submit` (Enter; Ctrl/Cmd+Enter in a multi-line field) | a string of at most `max_length` characters |
| `number_input` | `label`, `min`, `max` (above `min`), `step` (above 0), `unit` (a label beside the field), `placeholder`, `required` (boolean) | `change`, `submit` (Enter) | a number within `min`..`max` (either may be unset) and on the `step` grid counted from `min` (from 0 with no `min`), to within 1e-9 of a step; `null` when the person clears the field, unless `required` |
| `date_input` | `label`, `mode` (`date`, the default, `time` or `datetime`), `min`, `max` (in the mode's form, `min` not after `max`) | `change`, sent once the person stops typing or leaves the field | the person's wall-clock time with no zone, in the mode's form: `YYYY-MM-DD`, `HH:MM` or `YYYY-MM-DDTHH:MM`, a real date and time within `min`..`max`. The event also carries `tz`, the page's IANA zone (below) |
| `slider` | `label`, `min` (default 0), `max` (default 100, above `min`), `step` | `change` | a number within `min`..`max` |
| `toggle` | `label`, `display` (`switch`, the default, or `checkbox`) | `change` | `true` or `false` |
| `form` | children; `submit_label` (default "Send") | `submit` | an object whose keys are bind keys of inputs inside the form, each value by that input's rule (a key may be left out) |
| `theme_switch` | `label`, `themes` (2 to 8 distinct: `auto` or themes of the surface's design) | none to declare: the core's own `theme` event, on `input` (see [Design systems and themes](design-systems.md#design-systems-and-themes-rfc-hm-amendment-4)) | one of its `themes` that the design has |

Bounds: a tree is at most 32 levels deep, `workspace.surface.max_nodes` nodes (default 2000) and `max_tree_bytes` (default 256 KiB). One command (an `open` with a tree, a `render` or a `patch`) is at most 64 KiB, and a patch at most 500 operations, so a tree grows past 64 KiB, up to `max_tree_bytes`, only through patches. A JSON object anywhere in a command that names a key twice, or two keys that differ only in case, is refused, so the check and the agent never read different values.

**Text from a document** (RFC IR). A `text` or `markdown` node may name a chunk instead of carrying its text: `"src": {"document": {"scope": "user", "chunk_id": "…"}}`, so a long text never passes through the model.

- The core reads the chunk when the tree arrives, with your run's authority: it needs the `Document` tool and a scope the agent may read, and the tool's hooks see the read. It writes the chunk's own body as the node's `text` and the revision it read into `src.revision`. A chunk's children are not included.
- The text then belongs to the surface, like text you send: it counts in `max_tree_bytes`, everybody the node is visible to sees it whether or not they may read the document, and a later edit of the document does not change it. Send `src` again without `revision` to show the new text.
- `text` beside `src` is replaced by the chunk's. A patch or a reaction that sets `text` (or `from.text`) without `src` makes the text yours: the node's `src` is dropped. `src` does not go with `from.text`.
- A reaction's `then` may carry such a node; its text is read with the tree, not at the gesture. An `update` there may set `src` on a text the tree already holds (drawn or in a `then`); for one you add later, prepare the whole node. One command reads at most 32 chunks.

`svg` and `markdown` never run a script: the page rebuilds an SVG from an allowlist of elements and attributes (no script, no `foreignObject`, no event attribute, no reference outside the picture), and builds Markdown node by node. Nothing the agent sends is parsed as HTML.

## Patches and revisions

`patch` applies its operations in order to a copy of the tree; if any fails, nothing changes.

- `{"op": "update", "id", "props"}` sets props of a node; a prop set to `null` is removed. `on` and `bind` may be updated; `id`, `type` and `children` may not (replace the node).
- `{"op": "replace", "id", "node"}` puts another node, with its subtree, in its place. Replacing the root replaces the tree.
- `{"op": "insert", "parent", "node", "index"?}` adds a child to a container, at the end without `index`.
- `{"op": "remove", "id"}` removes a node and its subtree; the root cannot be removed (render a new tree).

The tree after the patch is checked whole: unique ids, the catalog, the bounds. Every accepted `render` and `patch` raises `rev` by one.

`base_rev` guards against a stale view: a patch written against revision 4 is refused once the tree is at 5. Without it, the patch applies to whatever the tree is. The tool stores a tree by compare-and-set: a command that races another change is refused `conflict`; read the state and retry.

`transition` names how the page draws the change:

| Kind | What the person sees |
|---|---|
| `morph` (the default) | Each node that keeps its `id` (and type) moves and resizes into its new place. A new node fades and grows in, its new siblings a beat apart; a node that is gone fades out. |
| `fade` | The whole surface cross-fades to the new one. |
| `slide` | The old screen slides out toward the start of the reading direction and the new one slides in from its end, clipped to the surface: the next step of a flow. It is mirrored when the page's `<html dir>` is `rtl`. |
| `none` | No motion. |

Or `{"kind", "ms"}`, with `ms` the duration (default 320). The hint is never refused, since agents sent any hint before the page read one: the core keeps it normalised, an unknown kind as `morph`, `ms` rounded and clamped to 0..2000, any other key dropped. The core stores the hint with the revision it came with, and the page's snapshot (the stream and the tree GET) carries it for that revision; a revision without a hint morphs. The page animates only a revision it has not shown yet, so a reconnect draws without motion. A prepared reaction's revision (`then`) carries no hint and always morphs: the page has already drawn it ahead of the runtime. A person who asked for reduced motion (the client's `reduced_motion`, else the system setting) sees no motion at all, and a `fade` or `slide` while the person types in a field the new tree keeps morphs instead, so the field and its focus stay put. The page uses the View Transitions API where the browser has it and animates the elements themselves elsewhere; neither rebuilds an element, so a custom component's frame keeps its state.

**A refusal** comes back as a tool error naming the reason: `invalid_tree` (the command or the resulting tree breaks a rule, with the rule), `invalid_argument`, `not_found` (the workspace shows no surface), `exists`, `conflict`, and the grant and switch refusals above.
