---
name: Surface/effect
description: "Surface op=effect — play a short list of effects once on the surface's open pages, storing nothing."
---
`effect` draws the eye to nodes, plays short sounds or parts of Lottie
animations, once, for a moment that nothing in the tree or the data marks. Where a press or a changed value marks it, put `effects`
on the `on` entry or a `when` on the node instead: the page then plays them
by itself (help topic Surface).

It changes and stores nothing. A page that is closed or disconnected misses
it, under reduced motion nothing moves, and a sound is dropped until the
person has clicked or typed on the page or when they turned sounds off, so never let an effect be the
only sign of something.

## Arguments

- `workspace` (required) — the workspace that shows the surface.
- `effects` (required) — 1 to 8 of `{"motion": <node id>, "attention":
  "pulse" | "shake" | "glow", "delay_ms"?: 0..5000}` or `{"sound": <id of a
  sound node>, "volume"?: 0..1, "delay_ms"?}` or `{"lottie": <id of a lottie
  node>, "segment"?: <marker name or [from, to] in frames>, "loop"?: false,
  "speed"?: 0.1..10, "delay_ms"?}`; `{"lottie": <id>, "stop": true}` stops
  it. An animation the person paused, or one that is off the screen, plays
  nothing.
- `to` — whose pages play it, named as `visible_to` does (`owner`,
  `participants`, `viewers`, `user:<id>`, `group:<id>`); leave it out for
  everyone. A page plays only the effects on nodes it shows.

## Returns

`{workspace, delivered}`: how many pages took it on the replica that ran the
call. Pages on other replicas get it too and are not counted, so 0 does not
mean that nobody saw it.

Refused `effect_target_missing` when a node is not in the tree, or a sound
or lottie effect names another kind of node, `sounds_off` when the operator turned
sounds off, and
`rate_limited` past ten calls a second for one surface.

## Examples

```json
{"op": "effect", "workspace": "game", "effects": [{"motion": "score", "attention": "glow"}], "to": ["user:bob"]}
```
