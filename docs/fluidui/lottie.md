# Lottie animations

[FluidUI](../FLUIDUI.md)

A `lottie` node draws a vector animation from a file (RFC IR §4.9), as a design tool exports it: a mascot, a check mark that draws itself, a burst of confetti.

```json
{"id": "cat", "type": "lottie", "label": "A cat waving", "width": "sm",
 "src": {"volume": {"name": "assets", "path": "cat.json"}}}
```

- `src` names one source, as a [picture's](pictures.md) does: `volume`, `document`, `inbox`, `file` or `media`. All but `file` need `workspace.surface.media.enabled`. The file is a Lottie `.json`, or a `.lottie` archive, of which the first animation is taken. A document chunk takes one with `set_asset` and `media_type: application/json`.
- `autoplay` (default true) starts it when it is on the screen; `loop` (default true) starts it over at its end; `speed` is 0.1 to 10, by default 1.
- `label` says what it shows. Without one a screen reader skips it as decoration.
- `width`, `aspect` and `fit` are a picture's. Without `aspect` it takes the file's own proportions.
- `on.complete` fires each time it has played to its end. A loop has no end.

A tree holds at most 12 lottie nodes. An animation moves only while it is on the screen and the page is visible. One that plays by itself or loops has a button that pauses it.

**Under reduced motion** it stands still: at its last frame when it plays once by itself (`loop: false`), else at its first. One that would play by itself has the button, and once the person has pressed it, plays as usual. Until then no effect plays on it and no `complete` is sent, so never wait on `complete` alone.

## What a file may hold

At most 2 MiB (unpacked, for a `.lottie`), 1,000 layers and 15,000 shapes, each counted as often as it is drawn: a composition used three times counts three times, and a path counts once for each fill, line and modifier over it, more when it has many points; a line's dashes and long lists of keyframes add to it too. A repeater inside a group that is itself repeated costs far more than two repeaters side by side. One path may be under at most four modifiers (trims, rounded corners, repeaters and the like), of which two repeaters. Two layers that another names as its parent may not share a number. Its pictures have at most 16.7 million pixels in all. The runtime rebuilds the file from the parts it knows, so what it keeps is not the file's own bytes.

- **Refused:** an expression (bake it into keyframes when you export), a text layer (turn the text into shapes), a picture that is not inlined as PNG, JPEG or WebP, a file outside the animation, an offset path (turn it into a plain path), and a layer or shape of an unknown kind. For a stored source the call is refused with `media_type_refused`, `media_malformed` or `media_too_large`, saying what to change. A workspace `file` is checked when the page asks for it, and draws as an empty box when it does not pass.
- **Filled in:** a value the file keeps in a slot (`sid`) is put where it is used, so themes in a `.lottie` are not applied.
- **Dropped:** names, layer effects (a blur, a glow, which the player does not draw), and anything else the player does not use.

## As an effect

An [effect](effects.md) may play a node's animation, or a part of it, at a gesture, on a data change or from the agent.

```json
{"id": "cat", "type": "lottie", "autoplay": false, "src": {"file": "cat.json"}},
{"id": "pet", "type": "button", "label": "Pet the cat",
 "on": {"press": {"event": "pet", "effects": [{"lottie": "cat", "segment": "purr"}]}}}
```

- `segment` is the name of a marker in the file, or `[from, to]` in frames; from high to low it plays backwards. Without it the whole animation plays. A marker without a length ends where the next begins. The runtime does not check the name: one the file does not have plays nothing.
- `loop: true` repeats it until another effect or the person stops it. `speed` takes the place of the node's own.
- `{"lottie": "cat", "stop": true}` stops it where it is.

After an effect that does not loop, a node whose own loop it played over goes on; one that was stopped stays where the effect ended. An animation the person paused, one that is off the screen, and one that has not loaded yet play no effect. An effect's play sends `complete` too, but not when a `complete`'s effects started it, here or, with `share`, on another person's page, so a chain ends.
