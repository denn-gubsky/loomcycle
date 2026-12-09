---
name: Surface/feeds
description: "Surface op=feeds — keep part of the surface's data model filled from a channel's messages, a polled route or a polled MCP tool, with no turn of yours."
---
`feeds` sets where the runtime keeps the surface's data model filled from,
with no model turn: each message published on a channel you may read
(by a webhook, a schedule, another agent, a client), the JSON answer of a
route of the workspace polled every interval, or the result of an MCP tool
your author listed as a feed tool, called every interval, has values picked
from it and
written into the data model, and the page redraws the nodes bound there
(help topic Surface, "Feeds"). The set you send replaces the last one
whole.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `feeds` (required) — names to feeds; `{}` removes them all. A name is a
  letter, then letters, digits, `_` or `-`. A feed has one source:
  - `channel` — a channel your `Channel` tool could peek. A workspace's own
    channels are refused.
  - or `route` — a route the workspace was opened with, with `path` (the
    rest of the URL under it, with its query, no leading `/`) and `every_s`
    (how often, at least 10 by default, at most 86400). GET, JSON only;
    fetched once when declared, then only while the page is open.
  - or `mcp` — `{server, tool, args?}`: a tool your definition lists in
    `workspace.feed_tools` (as `mcp__<server>__<tool>`) and you hold, with
    `every_s` as for a route. Called as you, with stored credentials only;
    a tool its server marks `destructiveHint: true` is refused. Its
    structured content, else its first text block as JSON, is what `pick`
    reads.

  And what it writes:
  - `pick` — a JSON Pointer into a message's payload, or a map of names to
    pointers; `into` — where what it picks is written. They go together.
  - `append` — `{from, into, max?}`: `{t, v}` added to the array at `into`,
    `v` the value at `from`, `t` when the message arrived; the array keeps
    its newest `max` (default and at most 1000).
  - `stale_after_s` — the page marks the values stale once the feed's last
    success is older than this (a route feed: three intervals by default).
  - `replay` (a channel feed only) — `false` to wait for the next message
    rather than apply the channel's newest at once.

## Returns

`{workspace, feeds}`: the names of the feeds now set. A feed declared again
exactly as it was keeps its place in the channel.

## Status and failures

The runtime writes `/_feeds/<name>` in the data model after each message or
request:
`{ok, at, last_ok?, error?, into, stale_after_s?}` (read it with `state
with_data`). A message that is not JSON, or has nothing at a pick, records an
error and writes nothing else; so does a route's answer that is not 2xx,
not JSON or over 1 MiB, and an MCP tool's error answer or result that is not
JSON or over 1 MiB, with the reason. After five failures in a row, one note
reaches you on `@<workspace>/input`, with your next turn.

## Limits

At most 8 feeds a surface (the operator's `workspace.surface.max_feeds`); a
picked value at most 16 KiB. Refusals: `invalid_feed`, `too_many_feeds`,
`not_granted` (a channel you may not read, or a tool that is not one of
your feed tools), `no_route` (a route the workspace was not opened with,
or no route of that name exists now), `no_tool` (no such tool on a server
your tenant sees), `destructive`, `feeds_off`. Nothing is stored when any
feed is refused.

## Examples

```json
{"op": "feeds", "workspace": "board", "feeds": {
  "score": {"channel": "football-live", "pick": {"home": "/home", "away": "/away"}, "into": "/match", "stale_after_s": 300},
  "minute": {"channel": "football-live", "append": {"from": "/minute", "into": "/series/minute", "max": 90}}}}
```

```json
{"op": "feeds", "workspace": "weather", "feeds": {
  "kyiv": {"route": "open-meteo", "path": "v1/forecast?latitude=50.45&longitude=30.52&current=temperature_2m",
           "every_s": 300, "pick": {"temp": "/current/temperature_2m"}, "into": "/weather/kyiv",
           "append": {"from": "/current/temperature_2m", "into": "/series/kyiv", "max": 96}}}}
```

```json
{"op": "feeds", "workspace": "airport", "feeds": {
  "flight": {"mcp": {"server": "flights", "tool": "status", "args": {"flight": "LH1490"}},
             "every_s": 60, "pick": {"gate": "/gate", "eta": "/estimated_arrival"}, "into": "/flight"}}}
```
