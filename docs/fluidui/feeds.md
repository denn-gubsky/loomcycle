# Feeds

[FluidUI](../FLUIDUI.md)

## Feeds: a channel, a route or an MCP tool keeps the data current (RFC HR P2–P4)

`Surface op=data` needs a turn of the agent's for every change. A **feed** needs none: the agent declares once that a channel's messages fill part of the data model, and the runtime applies each message published there. Whatever already publishes on the channel then drives the page: an inbound webhook, a schedule's `on_complete` hook, another agent, a client. The page stays current while the agent waits, and the values never enter its context. A **route feed** (below) needs no publisher at all: the runtime polls one of the workspace's own routes. An **MCP feed** (below) has the runtime call a tool of an MCP server the agent already uses.

```json
{"op": "feeds", "workspace": "board", "feeds": {
  "score": {"channel": "football-live",
            "pick": {"home": "/home", "away": "/away", "minute": "/minute"},
            "into": "/match",
            "append": {"from": "/home", "into": "/series/home", "max": 90},
            "stale_after_s": 120}}}
```

**Declaring.** `Surface op=feeds` takes `workspace` and `feeds`, an object of names to feeds, and answers `{workspace, feeds}` with the names now set. `open` takes `feeds` too, checked before anything opens: a refused feed opens nothing.

- **The set replaces the last one** whole (RFC HR D14); `{}` removes every feed. A feed declared again exactly as it was, on the same channel, keeps its place in the channel and its failure count, so declaring the same set twice replays nothing. A feed that changed starts over.
- **A name** is a letter, then letters, digits, `_` or `-`, at most 64.
- **`channel`** (or `route`, `mcp`, `document` or `sql`, below) names a channel the agent's own `Channel` tool could peek: on its subscribe grant, in the scope the channel declares (the run's user, its agent, or the tenant). A workspace's own channels (`@<workspace>/…`) are refused: they are the agent's conversation with its workspace, not data.
- **`pick`** is a JSON Pointer into the message's payload, or a map of names to pointers (at most 32); what it picks is written at **`into`**. A map writes an object of the picked values.
- **`append`** is `{from, into, max?}`: `{t, v}` added to the array at `into`, `v` the value at `from` and `t` when the message arrived, keeping the newest `max` (default and at most 1000). It is a chart's series.
- A feed needs `pick` with `into`, or `append`, or both. Its pointers may not be the root, may not be under `/_feeds`, and `into` and `append.into` may not overlap.
- **`stale_after_s`** (1 to 86400) marks the values stale on the page once the feed's last success is older (below).
- **`replay`** (default `true`) applies the channel's newest message at once, so the page is not empty until the next one. `false` waits for the next message.
- **`route`** makes a route feed, **`mcp`** an MCP feed, **`document`** and **`sql`** a feed from the runtime's own store (all below). A feed has exactly one source.

Refusals: `invalid_feed` (a rule above), `too_many_feeds`, `not_granted` (a channel the run may not read, a workspace channel, or a tool that is not one of the agent's feed tools), `no_route` (a route the workspace was not opened with), `no_tool` (no such tool on a server the run's tenant sees), `destructive` (a tool its server marks destructive), `feeds_off` (the runtime runs no feeds, or calls no MCP tools for them). Nothing is stored when any feed is refused.

**How it runs.** The channel is resolved once, at declaration, with the run's authority, and stored with the feed: its stored name, scope and scope id. The runtime never resolves it again from anything the model writes later.

- **One replica runs a surface's feeds**, under a lease on the surface's exposure row (30 s, renewed every 10 s). Another replica takes over only once the lease has expired.
- **It listens** on the channel bus, and reads the channel as a peek does, from a cursor of its own. It never acks or takes a message, so an agent awaiting the same channel loses nothing.
- **Bursts coalesce** (D15): each pass applies each feed's newest message (and appends it), and the runtime writes at most twice a second. A pass writes the data and the feeds' cursors in one compare-and-set, so a write by the agent in between is never lost: the pass reads again and applies on top. A safety read every 15 s covers a wake that never came.
- **Lifetime.** A surface's feeds run while its page is live, and closing the page clears them, however it closes (see [What a surface is](getting-started.md#what-a-surface-is)). A lost workspace's page that stays live keeps its feeds until the idle sweep closes it.

**Status.** After each message the runtime writes `/_feeds/<name>` in the data model, a key no agent write may touch (`reserved_path`): `{ok, at, last_ok?, error?, into, stale_after_s?}`, `at` and `last_ok` in RFC 3339 with milliseconds. Read it with `Surface op=state` `with_data: true`.

- **A failure** (a message that is not JSON, nothing at a pick, a picked value over 16 KiB) records `ok: false` and a one-line `error` there, keeps `last_ok`, and writes nothing else.
- **Five failures in a row** send one note on `@<workspace>/input`, published by the runtime: `{"note": "feed score is failing: …", "feed": "score"}`. It arrives with the agent's next turn and never wakes it. The next success resets the count.
- **A dropped feed's status leaves the data model** when the set no longer names it. The values it wrote stay until the agent changes them.

**Stale values on the page.** When a feed has `stale_after_s` and its `last_ok` is older than that, the page marks every node bound under the feed's pointers `data-fl-stale`: dimmed and greyed, its last value still shown. The page checks on each data frame, each build and every 5 seconds, so a feed that simply stops is marked without any frame arriving.

**Feeding a channel from a run's answer.** A schedule's or a webhook's `on_complete` `channel.publish` hook takes `include_result: true` (D17), which adds the run's final answer to the message as `result`: the parsed value when the whole answer is one JSON value, otherwise the text. Past 64 KiB the text is cut and the message adds `result_truncated: true`. Only a completed run's answer is passed on; any other run gives `result: null`. A collector agent run on a schedule ("fetch the scores, answer as JSON") then feeds every surface whose feed reads that channel, with `pick` pointers under `/result`. A webhook can also publish straight onto a channel (`delivery: channel`), and a feed picks from its payload. There is no `delivery: surface` (D19): the channel is the one way in.

**Configuration.** `workspace.surface.max_feeds` caps a surface's feeds (default 8, 1 to 64). `workspace.surface.feed_min_interval_s` is the shortest interval a polling feed (route, MCP, document or SQL) may ask for (default 10, 2 to 86400). `workspace.surface.max_feed_calls` caps the reads polling feeds have in flight on one replica, together (default 16, 1 to 256).

### Route feeds: the runtime polls a workspace's route (RFC HR P3)

A channel feed needs something to publish. A **route feed** needs nothing: the runtime itself GETs a path under one of the workspace's egress routes every `every_s` seconds and picks from the JSON answer, as a channel feed picks from a message. A page of outside data (the weather, a price, a status page) stays current with no collector run and no turn of the agent's.

```json
{"op": "feeds", "workspace": "weather", "feeds": {
  "kyiv": {"route": "open-meteo",
           "path": "v1/forecast?latitude=50.45&longitude=30.52&current=temperature_2m",
           "every_s": 300,
           "pick": {"temp": "/current/temperature_2m"}, "into": "/weather/kyiv",
           "append": {"from": "/current/temperature_2m", "into": "/series/kyiv", "max": 96}}}}
```

**Declaring.** A feed has one source: `channel`, or `route` with `path` and `every_s`. `pick`, `into`, `append` and `stale_after_s` work as for a channel feed.

- **`route`** names a route the workspace was opened with (its `egress`). Any other is refused `no_route`, whatever the operator's route table holds: the workspace's grant is the feed's grant, and a feed adds no way out. A name the workspace holds that is no route now (it was removed after the workspace opened) is refused `no_route` too, saying so, rather than stored to fail at every fetch; a feed whose route goes away later records `no route named "<name>" exists: …` as its status.
- **`path`** is the rest of the URL under the route, with its query: no leading `/`, no `://`, no spaces or control characters, no `.` or `..` segment, at most 2048 bytes. The request stays under the route's URL, as a session's request does.
- **`every_s`** is how often, from the operator's floor `workspace.surface.feed_min_interval_s` (default 10) to 86400.
- **`stale_after_s`** defaults to three intervals.
- **`replay`** is a channel feed's; on a route feed it is refused `invalid_feed`.

**The request.** A GET with `Accept: application/json`, through the gate a session's request goes through. The workspace's row is read again for each request, so a route the workspace no longer holds, or a released workspace, ends the fetching. The core adds the route's credential, netguard checks the address at dial, the request has its audit line, and it counts against the workspace's rate and byte limits for the route. The answer must be 2xx, JSON (`application/json` or a `+json` type) and at most 1 MiB, within 15 s.

**When it polls.** Once when declared, then every `every_s` while the page is **watched**: open in a browser in the last minute. An open page's stream checks back with the runtime every 15 s, so an open tab counts. A page nobody has open keeps its last values and asks nothing of the upstream; the runtime looks every 5 s and polls again once someone opens it and the interval has passed.

- Requests run in parallel, at most `workspace.surface.max_feed_calls` (default 16) at a time per replica, MCP feed calls included.
- An answer is applied in the same compare-and-set pass as a channel feed's message. When the pass's write loses to the agent's, the same answer is applied again on top, never fetched again.
- An answer lands only on the feed it was fetched for: a feed redeclared with another route or path in the meantime waits for its own.

**Failures** are status, as for a channel feed: `/_feeds/<name>` gets `ok: false` and one line, such as `upstream answered 503`, `the answer is not JSON (text/html)`, `the answer is over 1048576 bytes`, a refusal's reason (a route no longer held, a spent limit), `the upstream did not answer in time` or `the upstream could not be reached`. The line never carries the URL, its query, a header or a credential. Five in a row send the one note on `@<workspace>/input`.

### MCP feeds: the runtime calls an MCP tool (RFC HR P4)

A route feed reaches only what the workspace's routes reach. An **MCP feed** calls a tool of an MCP server the agent already uses (a flight's status, a ticket count, a build's state) every `every_s` seconds and picks from what it returns. Its author decides which tools may be polled this way; the model chooses only among them.

```json
{"op": "feeds", "workspace": "airport", "feeds": {
  "flight": {"mcp": {"server": "flights", "tool": "status", "args": {"flight": "LH1490"}},
             "every_s": 60,
             "pick": {"gate": "/gate", "eta": "/estimated_arrival"}, "into": "/flight"}}}
```

**The grant.** The agent's definition lists the tools in `workspace.feed_tools`, by full name, with no patterns:

```yaml
agents:
  gate-board:
    tools: [Workspace, Surface, mcp__flights__status]
    workspace:
      open: true
      link: true
      expose: true
      surface: true
      feed_tools: [mcp__flights__status]   # at most 64
```

- A feed calls its tool again and again, unattended, so being one of the agent's tools is not enough: only its author lists a tool here, for a tool that is safe to repeat (RFC HR D16).
- The list is authority, not content: it is not part of `content_sha256` and is not per-run overridable. A sub-agent keeps only the feed tools both it and its parent list. An agent that writes a definition at run time (`AgentDef`) may list only feed tools it holds itself. `Context op=self` reports the list under `workspace.feed_tools`.

**Declaring.** `mcp` is `{server, tool, args?}`, with `every_s` as for a route feed. `pick`, `into`, `append` and `stale_after_s` work as for any feed; `stale_after_s` defaults to three intervals, and `replay` and `path` are refused `invalid_feed`.

- **`server`** and **`tool`** name the tool as its server lists it; `mcp__<server>__<tool>` must be in `workspace.feed_tools` and be one of the agent's tools, and the access-control rules that apply to the run must let it invoke the tool (`not_granted` otherwise). A server name may not contain `__`.
- **The server** is found as the run's own calls find it: the run's tenant's servers, then the operator's, with the operator's per-server tools filter applied. A server or a tool not found is refused `no_tool`.
- **A tool its server marks `destructiveHint: true`** is refused `destructive`, even when listed. Hints are the server's word: a tool without one is called if its author listed it.
- **`args`** are the tool's arguments, fixed at declaration: an object of at most 16 KiB, `{}` when left out. The same tool with other arguments is another feed.

**The call.** As the run's tenant, user and agent, so stored credentials (`$cred:`, `$oauth:`) resolve as they do for the run's own calls. The run's own bearer (`user_bearer`) and its per-run credentials (`${run.credentials.*}`) never go with a feed (D20): a server that needs them fails the feed, and its status says so. Before each call the runtime:

- reads again the access-control rules that applied to the run when the feed was declared, so a tool they deny since is no longer called;
- finds the tool on its server again, so a tool the server has since marked destructive, or the operator has since filtered out, is no longer called.

The result is the tool's `structuredContent`, else its first text block, which must be JSON; at most 1 MiB. A tool's error answer is a failure.

**When it calls.** As a route feed polls: once when declared, then every `every_s` while the page is watched.

- One call at a time to a server for a surface: a surface's calls to one server run one after another, within one 15 s deadline for the pass, so a slow server delays only its own feeds. A call the pass had no time left for is not a failure; it is due again at once.
- MCP calls and route requests share the replica's `workspace.surface.max_feed_calls` (default 16).

**Failures** are status, as for any feed: one line such as `the tool answered an error`, `the tool's result is not JSON`, `the tool did not answer in time`, `MCP server "flights" could not be reached`, or a credential the feed does not carry. The line never carries the server's URL, the call's arguments or a credential.

### Document and SQL feeds: the runtime reads its own store (RFC IR)

```json
{"op": "feeds", "workspace": "shop", "feeds": {
  "notes": {"document": {"scope": "user", "chunk_id": "…"}, "every_s": 60,
            "pick": {"text": "/body", "at": "/revision"}, "into": "/notes"},
  "orders": {"sql": {"scope": "user", "query": "SELECT id, total FROM orders ORDER BY id DESC LIMIT 20"}, "every_s": 30,
             "pick": "/rows", "into": "/orders"}}}
```

- **`document`** reads one chunk as `Document op=get_chunk` answers it: pick `/body`, `/title`, `/revision`, `/status`, `/fields/…`.
- **`sql`** runs one read-only query and answers `{"rows": [{column: value}], "more": bool}`, at most 1000 rows. `every_s` is at least 10. Values and column names follow a [table's query](live-data.md); two columns of one name are refused. What a feed picks is at most 16 KiB, so select few rows and columns.
- **Authority.** Declaring reads the source once as your run: the `Document` or `Memory` tool, its hooks, and the scopes and document rules those tools hold a call to (`sql_scopes` for a query). A read that is refused then refuses the feed. Later reads run as the surface's tenant and user and your agent, on that one scope, after your caller's access-control rules are read again (their conditions see your run: its agent, transport and address). The tool's hooks run before that first read only, and none after it, so a hook that redacts an answer does not see what a feed writes. They, and a later change of the agent's definition, are not asked at later reads: redeclare or remove the feed.
- **When it reads.** As a route feed polls: once when declared, then every `every_s` while the page is watched, within `workspace.surface.max_feed_calls`.
- **Who sees it.** Everybody the surface is shared with sees what is picked. Like any feed, it needs `with_feeds` on a shared surface.
- **The audit.** Each run of a query is one SQL audit record, with the transport `feed`: a feed of 10 s on a page that is always open makes 8640 a day.
- **An open transaction.** On SQLite a scope has one connection, so a query waits while your run holds a SQL transaction on that scope, and may fail with `timeout` until you end it.
- **Failures** say only what failed, never the chunk or the query. A refused declaration carries the `Document` or `Memory` tool's own refusal, or `rows_unreadable`.

### Worked example: a live match board

A board that two sources keep current while its agent does nothing: a collector agent run every minute, and a webhook that pushes ticker updates. Neither source knows the board exists; each publishes on a channel, and the board's feeds read the channels.

**The configuration.** Two channels, a schedule whose `on_complete` publishes its run's answer, and a webhook that publishes its body:

```yaml
workspace:
  expose: { enabled: true }
  link: { enabled: true }
  surface: { enabled: true }
channels:
  scores: { scope: user }     # the collector's answers, per user
  ticker: { scope: global }   # pushed by the webhook
webhooks:
  ticker-in:
    enabled: true
    delivery: channel          # the raw JSON body becomes the message
    channel: ticker
    tenant_id: acme
    auth: { kind: hmac, header: X-Hub-Signature-256, signing_secret_env: LOOMCYCLE_TICKER_WH_SECRET }
scheduled_runs:
  match-collector:
    agent: collector
    user_id: alice
    tenant_id: acme
    schedule: "* * * * *"
    prompt:
      - role: user
        content: [{ type: trusted-text, text: "Collect the score." }]
    on_complete:
      - kind: channel.publish
        channel: scores
        include_result: true   # the answer rides in the message as `result`
agents:
  collector:                   # any agent that answers one JSON object
    provider: code-js
    tools: []
    code: |
      function run(input) {
        var m = new Date().getUTCMinutes();
        return {final_text: JSON.stringify({home: m % 5, away: m % 3, minute: m})};
      }
  board:
    tools: [Workspace, Surface]
    channels:
      subscribe: [scores, ticker]   # a feed reads only what the agent could
    workspace: { open: true, link: true, expose: true, surface: true }
```

Each minute the collector answers `{"home":2,"away":1,"minute":37}`, and the hook publishes `{"result": {"home":2,"away":1,"minute":37}, …}` on `scores` for `alice`. Because the answer is one JSON value, `result` is that value, not a string.

**The board.** The `board` agent opens the surface with its feeds in one call. The stats and the gauge are bound to the data model with `from`; the feeds fill it:

```json
{"op": "open", "workspace": "hr", "title": "Match board",
 "tree": {"id": "s", "type": "screen", "title": "Match board", "children": [
   {"id": "row", "type": "row", "children": [
     {"id": "home", "type": "stat", "label": "Home", "value": "—", "from": {"value": "/match/home"}},
     {"id": "away", "type": "stat", "label": "Away", "value": "—", "from": {"value": "/match/away"}},
     {"id": "min", "type": "stat", "label": "Minute", "value": "—",
      "from": {"value": "/match/minute", "spark": "/series/minute"}}]},
   {"id": "px", "type": "gauge", "label": "Ticker", "value": 0, "min": 0, "max": 100,
    "kind": "linear", "from": {"value": "/ticker/price"}},
   {"id": "note", "type": "text", "text": "(no news)", "from": {"text": "/ticker/note"}}]},
 "feeds": {
   "match": {"channel": "scores",
             "pick": {"home": "/result/home", "away": "/result/away", "minute": "/result/minute"},
             "into": "/match",
             "append": {"from": "/result/minute", "into": "/series/minute", "max": 30},
             "stale_after_s": 90},
   "ticker": {"channel": "ticker", "pick": {"price": "/price", "note": "/note"},
              "into": "/ticker", "stale_after_s": 20}}}
```

**What happens.**

- **At open**, each feed replays its channel's newest message, so the board shows the last score and the last ticker value at once rather than dashes.
- **Each minute** the collector's answer lands on `scores`; the `match` feed writes `/match` and adds a point to `/series/minute`, the sparkline under the minute.
- **A signed POST** to `/v1/_webhooks/ticker-in` with `{"price": 63, "note": "half time"}` moves the gauge and the note. Ten posts within a second become at most two writes, the newest winning.
- **Silence**: when no ticker message has arrived for 20 s, the gauge and the note dim (`data-fl-stale`) with their last values still shown; the next post clears it.
- **A bad message** (say `{"other": 1}` on `ticker`) sets `/_feeds/ticker` to `ok: false` with the error and leaves the values as they were. After five in a row the agent finds one note on `@hr/input` with its next turn.
- **The agent never wakes** for any of it. It can read the board with `Surface op=state` `with_data: true`, change the tree, or declare other feeds with `op=feeds`.
- **Closing** the page, or the run ending, stops the feeds and clears them.

## A workspace program posts data (RFC HR P6)

A feed takes values from one source as they come. When the values have to be worked out first (two sources joined, a change computed, a running simulation's state), a program in the surface's own workspace can write them. It posts the same ops `op=data` takes, through the address it already reaches its routes at:

```sh
curl -sS -X POST -H 'Content-Type: application/json' \
  --data '{"ops": [{"op": "set", "path": "/sim/speed", "value": 42.5},
                   {"op": "append", "path": "/series/speed", "value": {"t": "2026-12-09T10:00:00Z", "v": 42.5}, "max": 300}]}' \
  "${LOOMCYCLE_EGRESS}_surface/<exposure_id>/data"
```

- **The address.** `${LOOMCYCLE_EGRESS}_surface/<exposure_id>/data` on both engines: every command of a workspace with an egress address has `LOOMCYCLE_EGRESS`, `http://egress/` in a container session and the workspace's own loopback base (`http://127.0.0.1:<port>/<secret>/`) on the host engine. `<exposure_id>` is what `Surface op=open` answered as `exposure_id`; hand it to the program (an argument, an environment variable, a file in the workspace). `_surface` is no route: no route name can start with `_`, and nothing of the post leaves the runtime.
- **The body.** `{"ops": [...], "base_rev"?: n}`, `Content-Type: application/json`, with the ops and rules of `op=data`: `set`, `append` (at most 1000 kept) and `remove`, in order, all or none, never under `_feeds`, the model within `workspace.surface.max_data_bytes`. A body more than 16 KiB past that bound is refused unread.
- **The answer** is JSON. `200 {"data_rev": n}` on a write. A refusal carries the same `{"error", "detail"}` `op=data` answers, under the status that says the same: `409` for `stale_rev` (and a write that kept losing to others, `conflict`), `413` for `too_large`, `400` for the other data errors and a malformed body, `404 not_found`, `405` for a method other than `POST`, `415` for a body that is not JSON, `429 rate_limited` with `Retry-After: 1`, and `403 surface_off` when the operator has surfaces off.
- **Only its own workspace's surface.** The worker knows the posting workspace by the socket or port the request came in on, never by anything in the request, and the core reads that workspace's row as it does for a route: on that worker, ready, not parked. It then takes the post only for a live surface that workspace shows. An id of another workspace's surface, the same person's or not, a closed surface and an id that names nothing are all `404 not_found`, alike.
- **Rate.** At most 10 posts a second per surface on each replica the worker is attached to, a burst of 10 refilling over a second. Batch the values of one moment into one post's ops.
- **Writers share the model.** The agent's `op=data`, the feeds and programs all write by compare-and-set, so none loses another's values; `base_rev` makes a program's write fail `stale_rev` when anyone wrote since it read. To read the model a program keeps its own copy: there is no read path, and the page is the only reader.
- **The model sees it fenced.** What a program wrote reaches the agent only through `Surface op=state with_data`, inside the `<untrusted>` block every value of the data model comes in.
- **What it needs.** `workspace.surface.enabled`, and the session's egress address: on the container engine, a worker with `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_DIR` (every session then has its gateway); on the host engine, a worker with `LOOMCYCLE_WORKSPACE_HOST_EGRESS=1`. The workspace needs no route of its own.
