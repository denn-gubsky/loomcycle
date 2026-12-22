# Effects at a gesture and on a data change

[FluidUI](../FLUIDUI.md)

An effect draws the eye to a node once: at a person's own gesture, or when a value in the [data model](live-data.md) changes (RFC IR §11). The page plays it by itself, without asking the runtime or waking the agent, and an event says nothing of it.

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

**What plays nothing.** The first values a page gets, and what changed while it was disconnected. For `change`, `rise` and `fall`, a value that was not there before (`null` counts as not there). An effect on a node that is not on the screen, such as one in a closed tab. An entry plays at most once a second, and one node one `attention` at a time. A page plays at most ten effects a second, of which data changes take at most seven, so that a busy feed leaves room for a person's own press. Under reduced motion no effect is drawn, so say in the tree itself what an effect points at.

**Targets.** Each effect must name a node of the tree it is sent with, or the command is refused (`invalid_tree`). Inside a prepared reaction (`then`) the target is not checked, as the reaction may add it. When a later patch or a reaction takes the node away, the effects on it are taken out of the tree too. The bound of 16 `when` is held for what the agent sends: a reaction may go over it, and then only a patch that adds more is refused. On a [shared surface](shared-surfaces.md), a person's page is not sent an effect on a node hidden from them. An `x-` component's events carry no `effects`, but it may be a target.

**Snapshots.** A snapshot plays none. A step that taps something with `effects` adds the notice `effects_skipped` for its node.
