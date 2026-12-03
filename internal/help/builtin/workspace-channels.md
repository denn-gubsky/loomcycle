---
name: workspace-channels
description: "Workspace channels — the messaging between an agent and the programs it runs in its workspace: @<workspace>/<name> in every Channel op, who may publish on which, listening and waking, the program's side (LOOMCYCLE_LINK_URL), and what an operator sees."
aliases: [Channel/workspace-channels, workspace-channel, "@workspace channels", link-channels]
---
A workspace can declare **channels**: the messaging between you and the
programs you run in it. A long job reports its progress and says when it is
done; you tell it to stop. You declare them with the `Workspace` tool, on
`open` or with `op=channels` (topic `Workspace/channels`), and use them with
the `Channel` tool like any other channel.

## Naming one

In every `Channel` op a workspace's channel is `@<workspace>/<name>`: the
workspace as you opened it, a channel it declared. `@sim/done` is the
channel `done` of your workspace `sim`.

- Only the run that opened the workspace reaches its channels. Another run
  naming them is told it has no such workspace (`no_workspace`).
- No channel allowlist applies: the declaration is the grant.
- They come and go with the declaration. A released workspace, or a channel
  the declaration no longer names, stops resolving (`no_workspace`,
  `not_declared`).
- `{"op": "list_channels"}` lists your workspaces' channels beside your
  allowlists.

## Who publishes on which

Each channel says who publishes on it, and the other side reads:

| declared | you may | your programs may |
|---|---|---|
| `from: "app"` | `subscribe`, `peek`, `ack`, `await`, `listen` | `publish` |
| `from: "agent"` | `publish` | `read`, `ack` |
| `_runtime` | `subscribe`, `peek`, `ack`, `await`, `listen` | — |

The wrong side is refused (`wrong_direction`). Your publish is checked
against the channel's `max_bytes` and `schema`, and a `ttl` you pass may not
be longer than its `ttl_s`. `_runtime` is the runtime's own channel about the
workspace: every workspace with a declaration has it, and it is never
declared.

## Listening and waking

When a top-level interactive run declares channels, it listens to each
`from: "app"` channel (unless declared `listen: false`) and to `_runtime`:
their messages reach you as turns, shown as from the workspace's application,
or from the runtime. A message on a channel declared `wake: true`, or on
`_runtime`, wakes you while you wait for input. The answer to the
declaration lists what you listen to.

A sub-agent, a run in the `stateful` context mode, or a run on a runtime
whose operator left listening off may declare channels but does not listen:
the answer says `listening: off` with the reason (`not_top_level`,
`stateful`, `listen_off`), and you read with `subscribe` or `await` instead.

While a program you started with `start` is still running and the
workspace declares a `from: "app"` channel that wakes, your parked run is
kept past its idle timeout, up to the operator's
`workspace.link.max_hold_s`, so the program's last message can still wake
it.

## The program's side

A process the workspace runs with `exec`, `start` or `run_cell` after the
declaration finds the address of its channels in `LOOMCYCLE_LINK_URL` (on
the host engine; a container session does not get one yet). It speaks plain
HTTP:

- `POST $LOOMCYCLE_LINK_URL/publish/<name>` with a JSON body publishes on a
  `from: "app"` channel: `202` with the message id.
- `GET $LOOMCYCLE_LINK_URL/read/<name>?wait_s=30&limit=16` reads a
  `from: "agent"` channel without moving its cursor: `{messages, cursor}`.
  `wait_s` waits up to 60 seconds for a message.
- `POST $LOOMCYCLE_LINK_URL/ack/<name>` with `{"cursor": "<cursor>"}` moves
  past what was read.
- `GET $LOOMCYCLE_LINK_URL/channels` lists the declaration.

A refusal is `403` (`not_declared`, `wrong_direction`), `413` (over
`max_bytes`), `422` (not JSON, or not the schema) or `429` with
`Retry-After` (over `max_per_minute`, or waking the run too often). An
interpreter started before the declaration keeps the environment it started
with: `reset_kernel` to give it the address.

## When they go

A workspace's channels, their messages and their cursors are dropped when the
workspace is released, when a durable workspace is parked at the end of its
run, and one by one when a new declaration no longer names them.

## What an operator sees

The Web UI's Channels page lists every workspace's channels under
**workspaces**, one entry per workspace, each channel by its `@` name, with
its declaration, its message count and its messages. They are read-only
there: the page never publishes, acks or moves a cursor. A member sees only
its own workspaces; a tenant operator every workspace of its tenant.

Over HTTP, `GET /v1/_channels` lists them (`source: "workspace"`, with a
`workspace` block), and
`GET /v1/_channels/_workspace/{id}/{name}/peek?max_messages=&from_cursor=`
reads one page of messages, oldest first, by the workspace's id and the
channel's name (`_runtime` included), answering `next_cursor` for the next
page. A workspace the caller may not see, a channel it does not declare and
a workspace that is gone all answer `404 workspace_channel_not_found`. The
ordinary peek and publish routes keep refusing the stored `_ws/` name.
Agents over the MCP server and n8n do not see them in a channel listing.

## Examples

```json tool=Channel
{"op": "await", "channels": ["@sim/done", "@sim/_runtime"], "wait_ms": 60000}
```

```json tool=Channel
{"op": "publish", "channel": "@sim/control", "value": {"stop": true}}
```
