---
name: Media/generate
description: "Media op=generate — make one to four pictures, vector drawings or short sounds from a prompt: the arguments, where the files go, and what each error means."
---
Makes pictures, vector drawings or short sounds and keeps each as a file in your run's inbox.
The answer lists the `files` with their references, what the call cost, and what
is `left`.

## Arguments

- `prompt` — what the picture shows, with colours, style and light in words. For
  a sound, what is heard.
- `profile` — a name from `op=profiles`. Or pass `"makes": "picture"`,
  `"makes": "vector"` or `"makes": "sound"` for the default one.
- `aspect` — `1:1` (default), `16:9`, `9:16`, `4:3`, `3:4`, `3:2`, `2:3`.
- `size` — one the profile offers. Omit it for the profile's first.
- `count` — 1 to 4 variants. Each is its own call and its own cost.
- `transparent` — a transparent background. Check `has_alpha` in the answer.
- `references` — pictures to work from, such as
  `volume:inbox:images/shop.jpg` or `document:tenant/<chunk_id>`. They are sent
  to the model's provider, so send only what may leave.
- `seconds` — how long a sound is, from 0.5 to the profile's `max_seconds`.
- `finish` — `false` leaves a sound as the engine made it, see below.
- `seed` — makes the same file again, where the engine takes a seed. The
  answer gives the seed that was used.
- `alt` — a few words saying what it is. The file is named after it.
- `to` — also copies the file to a volume or a document, see below.
- `to_model` — `true` shows you the pictures, if you can see images.
- `dry_run` — checks the call and estimates the cost, and makes nothing.

## Vector drawings

A profile that makes `vector` answers with an SVG: good for icons, logos and
flat illustrations, which stay sharp at any size and can be edited as text.

- `size`, `transparent` and `to_model` are for pictures. Set the shape with
  `aspect`. Ask in the prompt for no background, or the engine may paint one.
- The runtime writes the file anew from what draws. `left_out` names what it
  dropped, such as scripts, style sheets and embedded pictures. If that is much
  of the drawing, ask again for plain shapes with colours set on them.
- To judge one, put it on a surface and look with `Surface op=snapshot`. For a
  simple icon you may write the SVG yourself, which costs nothing here.

## Sounds

A profile that makes `sound` answers with a short effect: a click, a chime, a
knock. `seconds` is required. `aspect`, `size`, `transparent` and `references`
are for pictures.

- Name the thing that makes the sound, how it is struck or moved, and the room:
  "a small wooden block tapped once, dry, close". Say "no music" and "no voice"
  when you want neither.
- The runtime cuts the silence around the sound, fades its ends and brings all
  sounds to one common level, so `seconds` in the answer is often shorter than
  you asked for. `finished` says whether it did: only a WAV can be finished.
- Pass `"finish": false` for a background noise, whose ends you want as made. No
  engine here makes a sound that repeats without a seam.
- You cannot hear the result. Make two or three with `count` and let the person
  choose. A note says when a file is silent.
- A sound goes to a volume with `to`, not onto a document.

## Where the file goes

Every file goes to the inbox under `generated/`, and the inbox is deleted with
the run. To keep one, pass `to` with one place:

- `volume` — copies it into a volume. A path ending in `/` is a folder; a file
  already there is never replaced.
- `document` — puts it on a chunk that exists, by `scope` and `chunk_id`, as
  `Document op=set_asset` does. A picture the chunk holds is replaced, and
  `count` must be 1. To choose between several, make them first and put the best
  one there with `Document op=set_asset from_file`.

Both are checked before anything is made. If the copy still fails, `copy_failed`
says why and the file is in the inbox.
`File op=stat` on a generated file tells what made it, the prompt included.

## When a call does not succeed

- `media_run_cap`, `media_month_limit` — a limit is reached. The text names it,
  what is used and what you asked for. Nothing was made.
- `generation_unknown` — no answer came in time. The file may exist and may
  have been billed. Do not simply repeat the call.
- `generation_refused` — the engine declined the request under its own rules.
  The answer says whether the attempt was billed.
  Change the prompt.
- `media_type_refused` — the engine's answer is not a file that can be kept,
  such as a drawing over 1 MiB. The call was paid for.
- `generation_failed` — nothing was made or billed. One more try is fine.
- `operator_key_restricted` — you have no key for this profile's provider.

With `count` above 1, some files may be made before a failure. They are in
`files`, and `stopped` says why the rest are missing. With `media_run_cap` there,
those made cost more, or are longer, than was estimated.

## Examples

A wide photo, named after its `alt`:

```json
{"op": "generate", "profile": "photo", "prompt": "a sunlit bakery counter in the morning, warm light, no people", "aspect": "16:9", "alt": "Bakery counter"}
```

An icon as SVG:

```json
{"op": "generate", "makes": "vector", "prompt": "a flat icon of a bread loaf, two colours, rounded shapes, no background", "alt": "Bread icon"}
```

A sound for a button, in three variants to choose from:

```json
{"op": "generate", "makes": "sound", "prompt": "a small wooden block tapped once, dry, close, no music", "seconds": 1, "count": 3, "alt": "Button tap"}
```

A picture kept in a volume:

```json
{"op": "generate", "makes": "picture", "prompt": "a paper map of a harbour", "to": {"volume": {"name": "docs", "path": "pictures/"}}}
```

A picture for a document's chunk:

```json
{"op": "generate", "makes": "picture", "prompt": "a paper map of a harbour", "alt": "Harbour map", "to": {"document": {"scope": "tenant", "chunk_id": "9a3e5c7d1f2b4a6c8e0d2f4a6b8c0e1f"}}}
```
