# Effects at a gesture and on a data change

[FluidUI](../FLUIDUI.md)

An effect draws the eye to a node, plays a short sound or a part of a Lottie animation, once: at a person's own gesture, when a value in the [data model](live-data.md) changes, or when the agent sends it (RFC IR §11). The first two the page plays by itself, without asking the runtime or waking the agent, and an event says nothing of them.

```json
{"id": "add", "type": "button", "label": "Add to basket",
 "on": {"press": {"event": "add", "effects": [
   {"motion": "basket", "attention": "pulse"},
   {"motion": "total", "attention": "glow", "delay_ms": 300}]}}}
```

An effect is `{"motion": <node id>, "attention": "pulse" | "shake" | "glow", "delay_ms"?: 0..5000}`, with the words and the time of a node's own [`attention`](motion.md). Or it is a [sound](#sounds): `{"sound": <node id>, "volume"?: 0..1, "delay_ms"?}`, or a part of a [Lottie animation](lottie.md#as-an-effect): `{"lottie": <node id>, "segment"?, "loop"?, "speed"?, "delay_ms"?}` or `{"lottie": <node id>, "stop": true, "delay_ms"?}`. A list holds 1 to 8 of them.

- **At a gesture**: `effects` on an `on` entry. The page plays the list as the person acts, before the event is sent and whether or not it is accepted. A viewer's page plays only those of what a viewer may do on their own page: tabs, dialogs, video, audio and Lottie animations.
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

**What plays nothing.** The first values a page gets, and what changed while it was disconnected. For `change`, `rise` and `fall`, a value that was not there before (`null` counts as not there). An effect on a node that is not on the screen, such as one in a closed tab. An entry plays at most once a second, and one node one `attention` at a time. A page plays at most ten effects a second, of which those a person's own gesture did not start take at most seven, so that a busy feed leaves room for a press. Under reduced motion nothing moves (sounds still play), so say in the tree itself what an effect points at.

**Targets.** Each effect must name a node of the tree it is sent with, or the command is refused (`invalid_tree`). Inside a prepared reaction (`then`) the target is not checked, as the reaction may add it. When a later patch or a reaction takes the node away, the effects on it are taken out of the tree too, except those inside a `then`, which stays as written. The bound of 16 `when` is held for what the agent sends: a reaction may go over it, and then only a patch that adds more is refused. On a [shared surface](shared-surfaces.md), a person's page is not sent an effect on a node hidden from them. An `x-` component's events carry no `effects`, but it may be a target.

## Sounds

A `sound` node holds a sound and is drawn as nothing (so it cannot be a panel of a `tabs`); an effect names it.

```json
{"id": "ding", "type": "sound", "src": {"volume": {"name": "assets", "path": "ding.mp3"}}, "volume": 0.6, "label": "Goal"}
```

```json
{"id": "score", "type": "stat", "label": "Home", "from": {"value": "/home"},
 "when": [{"path": "/home", "on": "rise", "effects": [
   {"sound": "ding"}, {"motion": "score", "attention": "pulse"}]}]}
```

- `src` names the sound as an [audio node's](video-and-sound.md) does, pinned the same way. MP3, Ogg Opus or WAV, known by its bytes and its name; no M4A (make it one of those: `ffmpeg -i in.m4a out.mp3`), no WebM, and no video's sound. At most 512 KiB and 10 seconds unless the operator set other bounds. A pinned sound past them is refused (`media_too_large`, `media_duration`); a workspace file (`file`) past them, or of another kind, is silent. The length is counted from the sound itself, whatever the file says of it; that of an M4A cannot be. A file that is not there yet is asked for again as the page redraws or an effect names it; one you change in place is not, so write a new sound under a new name.
- `volume` is 0 to 1, by default 0.8. An effect's own `volume` takes its place.
- A tree holds at most 16 sound nodes. The page loads each once and holds it ready. One node plays one sound at a time: played again, it starts over.

**When it is heard.** A sound a person's own gesture starts plays at once. A browser lets a page make sound only after the person has clicked or typed on it, so a sound started by anything else before that is dropped, not kept for later. Never let a sound be the only sign of something.

**Turning them off.** A page with sound nodes shows a button that turns its sounds off. The choice lasts while the page is open; a client that frames the page can [keep it](host-channel.md).

An operator turns sounds off with `workspace.surface.media.sounds: false`: a new `sound` node, or an `op=effect` with a sound, is then refused `sounds_off`, and one already in a tree is silent on a page opened from then on. See [the configuration](../configuration/fluidui-surfaces.md).

**Snapshots.** A snapshot plays none. A step that taps something with `effects` adds the notice `effects_skipped` for its node.
