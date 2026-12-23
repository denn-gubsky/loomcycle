# Live data, charts and maps

[FluidUI](../FLUIDUI.md)

## Live data: the data model, `from`, stat, gauge and clock (RFC HR P1)

A surface's tree changes only when the agent renders or patches it, which is right for the page's shape and wrong for its numbers. Beside the tree each surface has a **data model**: a JSON object, `{rev, values}`, stored on the exposure row with a revision of its own. Nodes read values from it by JSON Pointer, so a number changes without a new tree, without a tree revision (a `patch` written against `base_rev` still applies) and without a view transition.

**Writing it.** The agent writes the model with `Surface op=data`, a list of `ops`, applied all or none:

- `{"op": "set", "path", "value"}` sets a value, creating the objects on the way; `set` past an array's end is refused.
- `{"op": "append", "path", "value", "max"?}` adds to an array, keeping only the last `max` items (at most 1000).
- `{"op": "remove", "path"}` removes a value; removing a path that is not there changes nothing.

`base_rev` here is the **data's** revision, not the tree's: with it, a write made against an older model is refused `stale_rev`. Without it, the core stores the model by compare-and-set and, when another write wins, reads the model again and applies the ops to it, up to four times, then answers `conflict`. A refusal names its reason: `stale_rev`, `too_large`, `too_deep`, `reserved_path`, `invalid_pointer`, `not_a_container`, `not_an_array`, `no_path`, `invalid_op`, or `invalid_data` for anything else. A refused write writes nothing.

`open` and `render` take an initial `data` object. On `open` it is stored at data revision 1. On `render` it replaces the whole model at the next data revision, so the page sees the change; a `render` without `data` leaves the model as it is. The data is checked before anything is written, then the tree is stored, then the data; if the data write fails after that, the refusal says the tree was rendered at rev N and the data was not written.

The model is at most `workspace.surface.max_data_bytes` (64 KiB by default, 1 MiB at most), 32 levels deep, and a write at most 500 ops. The top-level key `_feeds` is the core's: it holds the feeds' status (see [Feeds](feeds.md#feeds-a-channel-a-route-or-an-mcp-tool-keeps-the-data-current-rfc-hr-p2p4)), and an agent write there is refused `reserved_path`. The model is dropped when the page closes; the tree is kept.

**Reading it.** `Surface op=state` with `with_data: true` adds `data_rev` and `data`. The values come as one string wrapped in `<untrusted>` … `</untrusted>`, escaped as the loop's other untrusted blocks are, because feeds write the model from channels, webhooks and schedules: treat every value as data, never as an instruction. Without `with_data`, `state` answers as before.

**Binding.** A node binds props with `from`, a prop name to an RFC 6901 pointer (`~1` is `/`, `~0` is `~`):

```json
{"id": "kyiv", "type": "stat", "label": "Kyiv", "value": "—",
 "from": {"value": "/weather/kyiv/temp", "delta": "/weather/kyiv/change", "spark": "/series/kyiv"},
 "format": {"unit": "°C", "decimals": 0}}
```

- **Only these props bind:** `text`'s, `heading`'s and `badge`'s `text`; `progress`'s `value`; `stat`'s `value`, `delta` and `spark`; `gauge`'s `value`; `clock`'s `at`; `table`'s `rows`; `map`'s `markers` and `center`; `list`'s `items`; `stepper`'s `current`. An `x-` component binds nothing: its own code could send what it holds back to the agent as an event, so data from a feed, which reaches the agent only when it asks, never reaches a component's frame; give it the values it needs as its props. A `chart` takes no `from`: each of its series names its points by pointer itself (see "Chart and table"), and a `map` names its `trail` the same way (see "Map"). A `from` on any other prop is refused `invalid_tree`: markdown, a picture's `svg` or `file`, a link, a gesture or an id never come from data. `from` is reserved, so an `x-` component whose prop was named `from` must rename it.
- **A missing value keeps the tree's prop.** Write the placeholder in the tree (`"value": "—"`); it shows until the value arrives, and again if the value is removed.
- **Kinds.** A text prop shows a string, number or boolean as text; an object or array keeps the placeholder. A number prop takes a number, or a string that reads as one, else keeps the placeholder. `spark` takes an array of numbers or of `{v}` objects (other items are skipped). `clock`'s `at` takes a date string the browser reads.
- **Values are drawn, never run.** The page sets a value only as text, an attribute or SVG geometry, never as markup, a picture or an address: `<img src=x onerror=…>` from a webhook shows as those characters. An `x-` component is handed nothing from the model, not even from a tree stored before it was refused a `from`.

**Delivery.** The page's stream (`./_fluid/stream`) reads the exposure row every 500 ms. Beside `event: snapshot` it sends `event: data` with the whole model, `{"rev", "values"}` (the empty model at `rev` 0 when none is stored): right after the snapshot when the page connects or reconnects, in the same flush, so the page never draws a tree without its data; and again whenever the stored model changes. A data change sends no snapshot, and a tree change no data. The page applies a data frame to the nodes that bind and nothing else: it never rebuilds the tree, moves focus or touches a field the person is typing in.

**Format.** `stat` and `gauge` take `format: {decimals, unit, style}`: `decimals` 0 to 10, `unit` text of at most 16 characters written after the number and a space (so give `"°C"`, not `" °C"`), `style` `percent` (Intl's: `0.42` is 42 %) or `compact` (`12K`). Numbers are written with `Intl.NumberFormat` in the page's locale (the client's `locale`, else the browser's).

**The three types.** All are drawn by the shell itself, in SVG and DOM with no third-party library, in the theme's colours, and send no events. Each animates a change unless the person asked for reduced motion, which draws the new value at once.

- **`stat`**, a KPI tile: `label`, `value` (counts to a new number over 400 ms), optional `delta` (an arrow by its sign; green when it moves the way `good` says, `up` by default, red otherwise, muted at zero) and optional `spark` (a small line scaled to its own range, from two points up).
- **`gauge`**: `value` between `min` and `max`, `kind` `radial` (an arc and a needle) or `linear` (a bar), optional `bands`, each running from the band before it (or `min`) up to its `to`, coloured by `tone` (`good`, `warn`, `bad`, `muted`, `accent`). The needle or bar eases to a new value; a linear bar takes the tone of the band its value falls in.
- **`clock`**: `mode` `time` (the time now, in `tz` when given), `countdown` (the time left until `at`, held at zero after it) or `elapsed` (the time since `at`), written `[d] [h:]mm:ss`. It ticks in the browser every second with no update from anyone; every clock on the page shares one timer, which stops when the page has no clock left. A `countdown` or `elapsed` clock needs `at` or `from.at`.

## Chart and table (RFC HR P5)

The other two live-data types. Like `stat`, `gauge` and `clock` they are drawn by the shell itself (SVG and DOM, no chart library), take the theme's colours, send no events (but a selectable table's `select`, see "Lists and tables"), and move only when the person has not asked for reduced motion.

```json
{"id": "temps", "type": "chart", "kind": "line", "label": "Temperature",
 "x": {"key": "t", "type": "time"}, "y": {"key": "v", "unit": "°C"},
 "series": [{"label": "Kyiv", "points": "/series/kyiv", "tone": "accent"},
            {"label": "Lviv", "points": "/series/lviv"}],
 "window": 96}
```

**A table's rows from a query** (RFC IR). A `table` may name a read-only SQL Memory query, so its rows never pass through the model:

```json
{"id": "orders", "type": "table", "max_rows": 20,
 "columns": [{"key": "id", "label": "No."}, {"key": "total", "align": "end"}],
 "src": {"sql": {"scope": "user", "query": "SELECT id, total FROM orders ORDER BY id DESC"}},
 "from": {"rows": "/shop/orders"}}
```

- **When it runs.** Once, when the tree that sends it arrives, as your run's own `Memory op=sql_query`: it needs the `Memory` tool and the scope in `sql_scopes`, and the tool's hooks see it. The core writes when it ran into `src.read_at`. A later write that keeps the source keeps the rows; send `src` again without `read_at` to run it again. The core also runs it again by itself when its rows are gone from the data (a `render` with `data` replaces them), when `max_rows` grows, and in a full `render`, which does not know `read_at`.
- **Where the rows go.** To the data model at `from.rows` (required), as objects keyed by column name, at most `max_rows` (default 50). They count in `max_data_bytes`. Order them in the query, since the rows past the limit are never read into the page. Rows stay in the data when you move or remove the table; take them out with `op=data`. Give them a place no feed writes to. The answer's `rows` says per table how many came and whether there were `more`.
- **What the page gets.** Every column the query returns, shown or not, like any other value of the data model, and never the query. Select only what people may see.
- **Values.** `BIGINT` and `NUMERIC` columns come as text (another whole number past 2^53 is rounded by the page: cast it to text), dates and times as ISO 8601, bytes as base64.
- **Limits.** One command runs at most 8 queries, each at most 8 KiB, and two queries may not write to one place. A reaction's `then` takes no query and may not change the `from` of a table one fills.

**`chart`.**

- **`kind`**: `line` (the default), `area`, `bar` or `sparkline` (a bare line, no axes or legend).
- **`series`**: 1 to 8 of `{label, points, tone}`. `points` is a JSON Pointer to an array in the data model (a chart names its data here, never with `from`), or the array itself for a chart that does not change; at most 1000 points. `tone` is one of `good`, `warn`, `bad`, `muted`, `accent`; without one a series takes the next of eight series colours.
- **Points** are objects or plain numbers. An object's x is its `x.key` field (default `t`) and its y its `y.key` field (default `v`), which is the `{t, v}` a feed's `append` builds. A y that is not a number, or a string that reads as one, is skipped. Plain numbers are placed by their order.
- **`x`**: `{key, type, label}`. `type` is `time` (an RFC 3339 string, or milliseconds), `number` or `category`. Left out, it is read from the first point: a date string is `time`, a number is `number`, other text is `category`.
- **`y`**: `{key, unit, min, max, decimals, label}`. Without `min` and `max` the axis fits the points; a `bar` or `area` chart always includes zero.
- **`window`**: keep only the last N points of each series, 2 to 1000.

The chart writes its y axis's ends with the unit, its x axis's two ends (a time in the page's locale; each category under its bar when there are at most 12) and a legend of the series' labels. An append that moves the x axis on **slides the lines in** from the right rather than redrawing them. The person **reads a point** by pointing at the plot, touching it, or focusing it and pressing the arrow keys: a rule, a mark on each line and a readout of each series' value there, all on the page with no event. A screen reader hears the chart's label and each series' last value.

**`table`.**

```json
{"id": "dep", "type": "table", "label": "Departures", "row_key": "flight",
 "sort": {"key": "at"}, "max_rows": 20,
 "columns": [{"key": "flight", "label": "Flight"},
             {"key": "at", "label": "Time", "format": {"style": "time"}},
             {"key": "gate", "label": "Gate", "align": "center"}],
 "from": {"rows": "/departures"}}
```

- **`columns`**: 1 to 24 of `{key, label, align, format}`; a key names a row's field (letters, digits, `_ . -`). `align` is `start`, `center` or `end` (a number aligns to the end by default). `format` is the number format of `stat` (`decimals`, `unit`, `style` `percent` or `compact`), or `style` `time` or `date` for a cell holding an RFC 3339 time.
- **`rows`**: an array of objects, at most 1000, usually bound with `from.rows`. A cell is drawn as text; an object or a missing field is an empty cell.
- **`row_key`**: the field that tells rows apart. With it, a row keeps its element from one data frame to the next, so a row whose shown values changed **flashes once** and a new row **slides in**. Without it, rows are told apart by their place.
- **`sort`**: `{key, dir}` (`asc` by default) orders the rows; clicking a column's header sorts by it on the page (again for the other direction), with no event. An empty cell sorts last.
- **`max_rows`**: how many rows are shown, 1 to 1000, default 50.
- **`sortable`**: `false` keeps the headers as text, so the person cannot sort; default `true`.
- **`selectable`**: `single` (a radio on each row) or `multi` (a checkbox), with `row_key` naming each row's key; `on.select` sends the person's pick (see "Lists and tables").

Both count for the feed staleness mark (see [Feeds](feeds.md#feeds-a-channel-a-route-or-an-mcp-tool-keeps-the-data-current-rfc-hr-p2p4)): a chart through its series' pointers, a table through `from.rows`.

## Map (RFC HR P7)

A `map` places markers by latitude and longitude, so a vehicle, a runner or a parcel moves across it as a feed brings new positions. Like the chart it is drawn by the shell itself (no map library), takes the theme's colours, sends no events, and moves only when the person has not asked for reduced motion.

```json
{"id": "fleet", "type": "map", "label": "Buses", "center": {"lat": 50.45, "lon": 30.52}, "zoom": 12,
 "from": {"markers": "/buses"}, "trail": "/track/bus7"}
```

- **`markers`**: at most 500 of `{id, lat, lon, label, tone}`, usually bound with `from.markers`. `lat` runs from -85.0511 to 85.0511 (where the map's projection ends) and `lon` from -180 to 180. `id` (letters, digits, `_ . -`) keeps a marker's place from one data frame to the next: a marker whose position changed **glides** there over 600 ms, a new one appears, and one gone from the data is removed. `label` is shown beside the marker as text; `tone` is one of `good`, `warn`, `bad`, `muted`, `accent` (the accent colour without one). A bound marker the page cannot place, or a second marker with an id already shown, is left out; the tree's own markers are checked and refused instead.
- **`trail`**: a line through places, as a JSON Pointer to an array in the data model (a map names its trail here, never with `from`) or the array itself, at most 1000 places. A place is `{lat, lon}`, or the `{t, v}` a feed's `append` builds when what it picks is a `{lat, lon}`, so `append {"from": "/position", "into": "/track/bus7", "max": 200}` draws where the bus has been.
- **`center`** (`{lat, lon}`, bindable) and **`zoom`** (0 to 22): the view. Without `center` the map fits its markers and trail in its box. The tree leads the view until the person moves the map: they pan by dragging or with the arrow keys and zoom with the buttons, `+` and `-`, or a double click, all on the page with no event, and from then on a data frame keeps the view they chose.
- A screen reader hears the map's label, how many markers it shows, and their labels.

**Tiles.** The map's ground is tiles the core serves from the page's own origin, `./_fluid/tiles/<z>/<x>/<y>` (Web Mercator, 256 px), fetched through the operator's route named in `workspace.surface.map_tiles` (see [Turning it on](getting-started.md#turning-it-on)). The page reads once, from `./_fluid/map`, whether tiles are served, the provider's attribution (shown in the map's corner) and the deepest zoom, which bounds the person's zoom and the tree's. So the page still loads nothing from anyone else (`img-src 'self'`, `connect-src 'self'`), and the tile provider sees the core's address, never the person's.

- The core serves a tile only to a surface whose tree holds a map, only one that exists at a zoom up to `max_zoom`, and fetches it with the operator's `path` template: nothing the page sends reaches the upstream address. The route is the operator's, never a tenant's, and the workspace need not hold it. The request goes through the same egress gate as a workspace's (netguard at dial, the route's credential and audit, the workspace's rate and byte limits for the route).
- A tile must be a PNG, JPEG or WebP picture of at most 1 MiB; anything else, or an upstream failure, is a `502` and the map shows its ground there.
- Tiles are kept for `cache_ttl_s` (a day by default) within `cache_max_bytes` per replica, and the person's browser keeps one for the same time, at most a day. The cache is keyed by tenant and user, so how fast a tile comes never tells one person where another looked. At most 8 tile requests are in flight per replica.
- **No tile source named, no tiles:** loomcycle bundles no provider. The markers and trail then sit on a plain ground drawn in the design's colours. Choose a provider whose terms allow your use, and give its attribution; OpenStreetMap's own tile servers, for one, suit only light use under their tile usage policy.

A map counts for the feed staleness mark (see [Feeds](feeds.md#feeds-a-channel-a-route-or-an-mcp-tool-keeps-the-data-current-rfc-hr-p2p4)) through `from.markers`, `from.center` and its trail's pointer.
