# Effects at a gesture and on a data change

[FluidUI](../FLUIDUI.md)

An effect draws the eye to a node once: at a person's own gesture, when a value in the [data model](live-data.md) changes, or when the agent sends it (RFC IR §11). The first two the page plays by itself, without asking the runtime or waking the agent, and an event says nothing of them.

```json
{"id": "add", "type": "button", "text": "Add to basket",
 "on": {"press": {"event": "add", "effects": [
   {"motion": "basket", "attention": "pulse"},
   {"motion": "total", "attention": "glow", "delay_ms": 300}]}}}
```

An effect is `{"motion": <node id>, "attention": "pulse" | "shake" | "glow", "delay_ms"?: 0..5000}`, with the words and the time of a node's own [`attention`](motion.md). A list holds 1 to 8 of them.

- **At a gesture**: `effects` on an `on` entry. The page plays the list as the person acts, before the event is sent and whether or not it is accepted. A viewer's page plays only those of what a viewer may do on their own page: tabs, dialogs, video and audio.
- **On a data change**: `when` on any node but an `x-` one, a list of at most 2 of `{path, on, value?, effects}`, 16 in a tree. `path` is a JSON Pointer into the data. `on` is `change` (another value), `rise` or `fall` (a number that grew or shrank), or `equals` (the value became `value`: a string, a number or a boolean).

```json
{"id": "score", "type": "stat", "label": "Home", "from": {"value": "/home"},
 "when": [{"path": "/home", "on": "rise", "effects": [{"motion": "score", "attention": "pulse"}]}]}
```

- **For everyone**: `share: true` beside `effects` on an `on` entry. Once the runtime has accepted the event (after `exclusive` and `claim`), the list also plays on the pages of the [surface's other people](shared-surfaces.md). A page plays only the effects on nodes it still shows then, so one whose node the `then` removed is left out. A refused gesture plays on the person's own page alone. Two gestures of one node that share an event name are told apart by nothing: give them different events.
- **From the agent**: `Surface op=effect`, for a moment nothing in the tree or the data marks.

```json
{"op": "effect", "workspace": "game", "effects": [{"motion": "score", "attention": "glow"}], "to": ["user:bob"]}
```

`to` names people as `visible_to` does; without it the list goes to everyone. It is sent to each open page that shows any node it names, with only the effects on nodes that page shows, after any change the agent made just before. Nothing is stored: a page that is closed or disconnected misses it. The answer is `{"workspace", "delivered"}`, where `delivered` counts the pages connected to the replica that ran the call; pages on other replicas get it too and are not counted. A node that is not in the tree is `effect_target_missing`, an empty `to` is `invalid_argument`, and a surface takes ten calls a second on each replica (`rate_limited`). A program in the workspace cannot call it; it can change the data, and a `when` plays.

**What plays nothing.** The first values a page gets, and what changed while it was disconnected. For `change`, `rise` and `fall`, a value that was not there before (`null` counts as not there). An effect on a node that is not on the screen, such as one in a closed tab. An entry plays at most once a second, and one node one `attention` at a time. A page plays at most ten effects a second, of which those a person's own gesture did not start take at most seven, so that a busy feed leaves room for a press. Under reduced motion no effect is drawn, so say in the tree itself what an effect points at.

**Targets.** Each effect must name a node of the tree it is sent with, or the command is refused (`invalid_tree`). Inside a prepared reaction (`then`) the target is not checked, as the reaction may add it. When a later patch or a reaction takes the node away, the effects on it are taken out of the tree too, except those inside a `then`, which stays as written. The bound of 16 `when` is held for what the agent sends: a reaction may go over it, and then only a patch that adds more is refused. On a [shared surface](shared-surfaces.md), a person's page is not sent an effect on a node hidden from them. An `x-` component's events carry no `effects`, but it may be a target.

**Snapshots.** A snapshot plays none. A step that taps something with `effects` adds the notice `effects_skipped` for its node.
