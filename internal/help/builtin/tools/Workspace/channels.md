---
name: Workspace/channels
description: "Workspace op=channels — replace the declared channels of your own workspace: the messaging between you and the programs you run in it."
---
`channels` replaces the channels your workspace declares: the messaging
between you and the programs you run in it. `open` takes the same
`channels` argument for a new workspace; a repeated `open` with `channels`
replaces the declaration too. `status` shows the declaration in force.

Each channel is named within the workspace (1-32 of `a-z 0-9 _ -`,
starting with a letter or digit) and says who publishes on it:

- `from: "app"` — your programs publish, you read. `wake: true` lets a
  message wake you while you wait; `listen: false` leaves it to be read
  on demand.
- `from: "agent"` — you publish, your programs read.

Optional bounds: `max_messages`, `ttl_s`, `max_per_minute`, `max_bytes`,
and a `schema` (the keywords `type`, `enum`, `required`, `maxLength`,
`properties`) every message must match. A bound you leave out is filled in
at its default, and the answer shows it. `_runtime` is the runtime's own
channel and is never declared.

A channel the new declaration no longer names is dropped at once, with its
messages. `{}` declares none. A workspace's channels also go when it is
released, and when a durable one is parked: the next run declares again.

Declaring needs the `workspace.link` grant and an operator who turned
`workspace.link` on. It is not offered over the MCP server.

You use the channels with the `Channel` tool as `@<workspace>/<name>`; your
programs reach them at `LOOMCYCLE_LINK_URL`. Topic `workspace-channels`
(also `Channel/workspace-channels`) covers both sides.

## Arguments

- `name` (required) — the workspace, your own.
- `channels` (required) — the whole new declaration: channel name to its
  settings, or `{}` for none.

## Returns

`{name, channels}`: the declaration as stored, with the defaults filled in.

## Errors

- `not_granted` — the agent's grant lacks `workspace.link`.
- `link_off` — the operator has not turned `workspace.link` on.
- `not_over_mcp` — over the MCP server a workspace declares no channels.
- `invalid_argument` — a name, a direction, a bound or a schema the
  declaration does not take, or more channels than the operator allows
  (`workspace.link.max_channels`, `_runtime` not counted).
- `no_link` — the workspace's worker gives its programs no link (an
  older worker, or an engine without it). Release it and open it again
  with `channels`: an `open` with `channels` is placed only on a worker
  that has the link, and is refused `no_worker` when none is attached.
- `not_found` — the run has no workspace of that name.
- `busy` — another call changed the declaration first; try again.

## Examples

```json
{"op": "channels", "name": "sim", "channels": {"progress": {"from": "app", "max_messages": 1}, "done": {"from": "app", "wake": true}, "control": {"from": "agent"}}}
```

```json
{"op": "channels", "name": "sim", "channels": {}}
```
