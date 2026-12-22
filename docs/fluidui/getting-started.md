# Getting started

[FluidUI](../FLUIDUI.md)

## What a surface is

- **A page the core serves whole.** The page's HTML, script and stylesheet are embedded in the loomcycle binary; the tree comes from the store; nothing in the workspace serves the page or runs for it. The workspace supplies only picture files, served as images that run no script.
- **A tree the agent owns.** The agent sends the tree with `Surface op=open` (optionally) or `op=render`, and changes it with `op=patch`. The core checks every command, keeps the current tree and its revision on the page's exposure row, and the page follows the stored tree over a stream.
- **Three channels the core writes.** Opening a surface declares three channels on its workspace: `events` (wakes the agent), `input` (waits for the next turn) and `state` (the person's bound input and the host context; one message, replaced, never listened to). Only the core publishes on them, as the person; the link refuses every workspace program (`403 surface_owned`).
- **One surface per workspace.** A workspace shows at most one surface. The surface lives in its workspace: `Surface op=close`, the workspace's release, the run's end, the page's idle timeout and a lost worker close it. On any close the three channels go with the page. The one exception is a lost workspace whose channels could not be dropped: the page stays live (the route serves nothing while the workspace is lost, and the link's refusal on the three channels stands), it gets no `surface_closed`, and the idle sweep closes it once the drop goes through. Either way the run hears `workspace_lost` (that page with `page_kept: true` in this case), its next model call carries the runtime's line "Workspace <name> was lost: …", and when the worker comes back with the workspace it hears `workspace_ready` and "Workspace <name> is ready again." (see the Workspaces guide, Troubleshooting).

Terms used below: the **tree** is the UI as nested nodes; a **patch** is a list of changes to it; an **event** is something the person did, which the tree declared; the **revision** (`rev`) counts the commands applied, the first render making it 1.

## Turning it on

Four switches, all off by default.

```yaml
workspace:
  mode: remote             # or local / local+remote: a workspace worker must serve workspaces
  expose:
    enabled: true          # a surface is a page shown to the user
  link:
    enabled: true          # a surface's events travel on workspace channels
  surface:
    enabled: true          # default false: Surface is refused surface_off
    max_tree_bytes: 262144 # a surface's stored tree; default 256 KiB, 1024 to 1048576 (0 = the default)
    max_nodes: 2000        # nodes of a surface's tree; default 2000, 1 to 10000 (0 = the default)
    max_data_bytes: 65536  # a surface's stored data model (RFC HR); default 64 KiB, 1024 to 1048576 (0 = the default)
    max_feeds: 8           # a surface's feeds (RFC HR P2); default 8, 1 to 64 (0 = the default)
    feed_min_interval_s: 10 # a route or MCP feed's shortest interval (RFC HR P3); default 10, 2 to 86400 (0 = the default)
    max_feed_calls: 16     # route and MCP feed calls in flight per replica (RFC HR P4); default 16, 1 to 256 (0 = the default)
    map_tiles:             # optional: where maps' tiles come from (RFC HR P7); absent, maps draw on a plain ground
      route: osm           # an operator route of workspace.egress.routes (never a tenant's)
      path: "{z}/{x}/{y}.png" # the tile's path under the route, {z} {x} {y} each once; the default
      attribution: "© OpenStreetMap contributors" # required: shown over the map, as the provider's terms ask
      max_zoom: 19         # the deepest zoom served; default 19, 1 to 22
      cache_ttl_s: 86400   # how long the core and the page keep a tile; default a day, at most 30 days
      cache_max_bytes: 67108864 # tiles kept per replica; default 64 MiB, 1 MiB to 4 GiB
channel_listen:
  enabled: true            # a top-level run hears the person's events as turns, and is woken by them
```

And the agent's grant:

```yaml
agents:
  quizmaster:
    tools: [Workspace, Surface, Channel]
    workspace:
      open: true      # opens the workspace the surface lives on
      link: true      # a surface declares channels
      expose: true    # a surface is a page shown to the user
      surface: true   # may open surfaces (default false)
```

- `Surface op=open` needs `surface`, `link` and `expose` in the grant, and the operator's `workspace.surface.enabled`, `workspace.link.enabled` and `workspace.expose.enabled`. A missing grant is refused `not_granted` (naming what is missing), a switch that is off `surface_off`, `link_off` or `expose_off`.
- `exec` is not needed: nothing runs in the workspace for a surface.
- Without `channel_listen.enabled`, or in a sub-agent or a `stateful` run, the agent does not listen; it reads the person's events with `Channel op=await` or `op=subscribe` on `@<workspace>/events` and `@<workspace>/input`.
- A surface's workspace is placed only on a worker that reports the label `link`, as any workspace with channels is.
- The three channels count toward `workspace.link.max_channels`. A workspace that declares a channel of its own named `events`, `input` or `state` cannot open a surface (`conflict`).
- A surface's exposure records port 8790, which the core never dials; a workspace that exposes a server of its own on that port cannot open a surface (`exists`).
- The page closes idle as any exposed page does (`workspace.expose.idle_timeout_s`, or `idle_timeout_s` on `open` up to `workspace.expose.max_idle_timeout_s`), unless a client holds a lease on it (RFC HI).
- The grant is authority, not content: it is not part of `content_sha256`, it is not per-run overridable, and a sub-agent holds `surface` only when both it and its parent do.
- A feed (see [Feeds](feeds.md#feeds-a-channel-a-route-or-an-mcp-tool-keeps-the-data-current-rfc-hr-p2p4)) reads a channel through the agent's `Channel` grant: list the channel under the agent's `channels` subscribe grant, as for `Channel op=peek`.
- A route feed polls a route the workspace was opened with (`egress` on `Workspace op=open`), so it needs no grant beyond the one that let the workspace hold the route.
- An MCP feed calls only a tool the agent's definition lists in `workspace.feed_tools`, by its full name (`feed_tools: [mcp__flights__status]`). See "MCP feeds".
- A map needs no grant: its tiles come through the operator's `map_tiles` route for every surface, whatever routes the workspace holds. See "Map".

## The tool

| op | What it does | Arguments | Returns |
|---|---|---|---|
| `open` | expose the page, keep its first tree and data, set its feeds, declare the three channels, and tell the client | `workspace`, `title?`, `kind?` (`page` or `panel`), `idle_timeout_s?`, `tree?`, `transition?`, `data?`, `feeds?` | `{workspace, exposure_id, base_path, rev, data_rev, channels, listening, feeds?}` (`rev` is 1 with a tree, 0 without; `data_rev` is 1 with data, 0 without; `feeds` names the feeds set, only with `feeds`) |
| `render` | replace the whole tree, and the whole data model when `data` is given | `workspace`, `tree`, `transition?`, `data?` | `{workspace, rev, data_rev?}` (`data_rev` only with `data`) |
| `patch` | change part of the tree | `workspace`, `ops`, `base_rev?`, `transition?` | `{workspace, rev}` |
| `data` | change the data model nodes bind to, without touching the tree (see [Live data](live-data.md#live-data-the-data-model-from-stat-gauge-and-clock-rfc-hr-p1)) | `workspace`, `ops`, `base_rev?` (the data's revision) | `{workspace, data_rev}` |
| `feeds` | replace the channels that keep the data model current with no turn of the agent's; `{}` removes them (see [Feeds](feeds.md#feeds-a-channel-a-route-or-an-mcp-tool-keeps-the-data-current-rfc-hr-p2p4)) | `workspace`, `feeds` | `{workspace, feeds}` |
| `state` | read the tree's revision, the revision as of the page's last state post, the bound input, the host context and the page's last render error; with `with_data`, the data model too | `workspace`, `with_data?` | `{workspace, rev, shown_rev, local, host?, last_error?, data_rev?, data?}` |
| `close` | close the page, end its feeds, and drop the three channels with their messages; the workspace stays open | `workspace` | `{workspace, closed: true, channels, listening}` |
| `snapshot` | draw the surface as stored, or a tree the call gives, in a headless browser, optionally after steps taken on the page, and return its picture and what the page noticed; changes nothing (see [A picture of the surface](reading-the-page.md#a-picture-of-the-surface-surface-opsnapshot-rfc-ie)) | `workspace`, `width?`, `height?`, `scale?`, `full_height?`, `theme?`, `color_scheme?`, `locale?`, `to_model?`, `actions?`, `tree?`, `data?`, `design?`, `store?` | `{workspace, rev, data_rev?, design_rev?, theme?, width, height, scale, bytes, sha256, media_type, notices, notices_truncated, errors?, actions?, events?, state?, step_pictures?, stored?, store_error?}` and the picture |

`open` emits the existing `surface` event on the run's stream with one new field, `fluid: 1`, so a client knows to frame it as a FluidUI surface. `surface_closed` follows when it closes. The agent does not read the page back after `render`, `patch` or `data`: the returned `rev` or `data_rev` is the revision the page will show.

A surface opens on a workspace of the agent's own run, never a shared one. Each op's full reference is help topic `Surface` and its sub-topics (`Context op=help topic=Surface/open`).

## Worked example: "Who am I?"

The person thinks of an animal; the agent asks yes/no questions through a changing page, draws its guess, and asks if it was right. It is RFC HM's acceptance example, and runs as a chat agent in a turn or as a parked interactive run woken by each click.

**1. Open a workspace and the surface, with a first screen.** First `Workspace`:

```json
{"op": "open", "name": "game"}
```

then `Surface`:

```json
{"op": "open", "workspace": "game", "title": "Who am I?", "tree":
  {"id": "s", "type": "screen", "children": [
    {"id": "q", "type": "heading", "text": "Think of an animal. Ready?"},
    {"id": "art", "type": "image", "emoji": "🤔", "alt": "thinking"},
    {"id": "answers", "type": "row", "children": [
      {"id": "go", "type": "button", "label": "Ready", "tone": "primary", "on": {"press": {"event": "ready", "wake": true}}}]},
    {"id": "wait", "type": "thinking", "text": "Hmm, let me think…"}]}}
```

The client shows the page. The agent ends its turn and waits.

**2. The person presses Ready.** The agent is woken with `{"kind": "event", "node": "go", "name": "ready", "value": null, "rev": 1}`, published by the person. It asks the first question with one patch, keeping the ids so the page morphs:

```json
{"op": "patch", "workspace": "game", "base_rev": 1, "ops": [
  {"op": "update", "id": "q", "props": {"text": "Does it live in water?"}},
  {"op": "update", "id": "art", "props": {"emoji": "🌊"}},
  {"op": "replace", "id": "answers", "node": {"id": "answers", "type": "row", "children": [
    {"id": "yes", "type": "choice", "label": "Yes", "value": true,  "on": {"press": {"event": "answer", "wake": true}}},
    {"id": "no",  "type": "choice", "label": "No",  "value": false, "on": {"press": {"event": "answer", "wake": true}}},
    {"id": "unsure", "type": "choice", "label": "Not sure", "value": "unsure", "on": {"press": {"event": "answer", "wake": true}}}]}}]}
```

**3. Each answer.** The agent receives `{"node": "yes", "name": "answer", "value": true}`; the `thinking` line shows while it decides; then it patches `q` and `art` with the next question (only those two props change, the buttons stay and keep their place). A `progress` node (`{"id": "n", "type": "progress", "value": 3, "max": 20}`) can count the questions.

**4. The guess.** The agent draws its guess as inline SVG and asks:

```json
{"op": "patch", "workspace": "game", "ops": [
  {"op": "update", "id": "q", "props": {"text": "Is it an owl?"}},
  {"op": "replace", "id": "art", "node": {"id": "art", "type": "image", "alt": "an owl",
    "svg": "<svg viewBox='0 0 100 100' xmlns='http://www.w3.org/2000/svg'><ellipse cx='50' cy='60' rx='30' ry='35' fill='#8b5a2b'/><circle cx='38' cy='45' r='10' fill='#fff'/><circle cx='62' cy='45' r='10' fill='#fff'/><circle cx='38' cy='45' r='4'/><circle cx='62' cy='45' r='4'/><path d='M46 55 L54 55 L50 63 Z' fill='#f5a623'/></svg>"}},
  {"op": "replace", "id": "answers", "node": {"id": "answers", "type": "row", "children": [
    {"id": "right", "type": "button", "label": "Yes!", "tone": "primary", "on": {"press": {"event": "verdict_right", "wake": true}}},
    {"id": "wrong", "type": "button", "label": "No", "on": {"press": {"event": "verdict_wrong", "wake": true}}}]}}]}
```

Because the image node keeps the id `art`, it morphs from the emoji to the drawing.

**5. Wrong guess: ask what it was.** A free-text answer stays on the page and only the submit wakes the agent:

```json
{"op": "replace", "id": "answers", "node": {"id": "answers", "type": "form", "submit_label": "Tell me",
  "on": {"submit": {"event": "reveal", "wake": true}}, "children": [
    {"id": "animal", "type": "text_input", "label": "What was it?", "bind": "animal", "max_length": 60}]}}
```

The agent receives `{"node": "answers", "name": "reveal", "value": {"animal": "a narwhal"}}`.

**6. Close.** A last screen ("Thanks for playing!"), then `{"op": "close", "workspace": "game"}`, or let the run's end close it.

## See also

- Help topics `Surface`, `Surface/open`, `Surface/render`, `Surface/patch`, `Surface/data`, `Surface/effect`, `Surface/feeds`, `Surface/state`, `Surface/close` and `workspace-channels` (`Context op=help topic=…`).
- The workspaces guide: "Showing a page to the user", "Talking to the programs: workspace channels" and the egress routes a workspace holds.
- The configuration reference: `workspace.surface`, `workspace.link`, `workspace.expose` and `channel_listen`, and an agent's `workspace.feed_tools`.
- The scheduled runs and inbound webhooks guides, for `on_complete` hooks and `include_result`.
- The MCP integration guide, for how a run finds an MCP server and the credentials (`$cred:`, `$oauth:`) its calls carry.
- RFC HR (`/loomcycle/rfcs/rfc-hr-fluidui-live-data`) for live data, the MCP feeds (P4, D16, D20), and the components after stat, gauge and clock.
- RFC HM (`/loomcycle/rfcs/rfc-hm-fluidui`), and loomboard's note `/loomboard/plans/fluidui-surfaces` for the client's half.
