# Motion on a node

[FluidUI](../FLUIDUI.md)

Any node of the catalog may carry `motion` (RFC IR §4.8), in words the page draws with the design's own duration and easing. There are no keyframes, durations or CSS to write.

```json
{"id": "home", "type": "stat", "label": "Home", "from": {"value": "/score/home"},
 "motion": {"enter": "rise", "attention": "pulse", "cue": "/score/home"}}
```

- `enter`: how the node comes in when it first appears: `fade`, `rise` (from below), `drop` (from above), `scale`, or `none`. It is drawn when the revision's transition is `morph` (the default). With `fade` or `slide` the whole surface changes as one picture, and with `none` nothing moves.
- `attention`: `pulse`, `shake` or `glow`, played once each time the value of `cue` changes. `cue` is required with it: a number, a boolean or a string of at most 64 bytes that you change (a counter is enough), or a JSON Pointer into the [data model](live-data.md), so that a feed draws the eye without a patch. Nothing plays on the first draw, when the data first arrives, or on a reconnect; a cue that changes while the last one still plays is not played. `pulse` and `shake` do not play on a box that holds a `dialog`.
- `loop`: `spin`, `bob`, `breathe`, or `none`. At most 8 nodes of a tree may loop, and the page shows one button that pauses them all. A picture loops without its caption; a box that holds a `dialog` does not loop. `spin` suits a picture or an emoji, not wide text.

Under reduced motion none of them is drawn, and a snapshot is drawn still, so never let motion be the only sign of a change. A patch `update` replaces the whole `motion` prop: send `enter`, `attention` and `loop` again with the new `cue`. An `x-` component's `motion` is its own prop: to move one, put it in a `stack` that carries `motion`.
