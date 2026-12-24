---
name: Media/generate
description: "Media op=generate — make one to four pictures, vector drawings, short sounds or pieces of music from a prompt: the arguments, where the files go, and what each error means."
---
Makes pictures, vector drawings, short sounds or music, and keeps each as a file
in your run's inbox.
The answer lists the `files` with their references, what the call cost, and what
is `left`.

## Arguments

- `prompt` — what the picture shows, with colours, style and light in words. For
  a sound or music, what is heard.
- `profile` — a name from `op=profiles`. Or pass `"makes": "picture"`,
  `"vector"`, `"sound"` or `"music"` for the default one.
- `aspect` — `1:1` (default), `16:9`, `9:16`, `4:3`, `3:4`, `3:2`, `2:3`.
- `size` — one the profile offers. Omit it for the profile's first.
- `count` — 1 to 4 variants. Each is its own call and its own cost.
- `transparent` — a transparent background. Check `has_alpha` in the answer.
- `references` — pictures to work from, such as
  `volume:inbox:images/shop.jpg` or `document:tenant/<chunk_id>`. They are sent
  to the model's provider, so send only what may leave.
- `seconds` — how long a sound or music is, from 0.5 to the profile's
  `max_seconds`.
- `finish` — `false` leaves a sound as the engine made it, see below.
- `instrumental` — `false` lets music have a voice. The default is without.
- `loop` — `true` finds a stretch of the music that repeats, see below.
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

## Music

A profile that makes `music` answers with a piece to play in the background.
Name the instruments, the tempo ("100 BPM"), the key and the mood.

- `seconds` is a wish. The engine may give twice as much, and no engine here goes
  below about half a minute, so use `sound` for a jingle. Until the file is
  there, at least 45 seconds are held against your limit, and without `seconds`
  the longest the profile makes.
- The file is kept as the engine made it, with its own beginning and end, even
  when you ask for none. To play it over and over, pass `"loop": true`: the
  runtime looks for a stretch of 12 seconds or more that ends as it begins, and
  the file answers with `"loop": {"start": 31.32, "end": 79.32, "match": 0.84}`.
  Put the two numbers in the `audio` node's `start` and `end`, with
  `"loop": true`.
- `match` is how alike the two ends sound, at most 1. Below 0.8 the seam may be
  heard; let the person listen. `"loop": null` means that none was found, and a
  note says why. Another piece may have one, and costs as much again.
- A song's words are asked for in the prompt, with `"instrumental": false`.

## Where the file goes

Every file goes to the inbox under `generated/`, and the inbox is deleted with
the run. To keep one, pass `to` with one place:

- `volume` — copies it into a read-write volume of yours, which needs the
  `Write` tool. A path ending in `/` is a folder; a file already there is never
  replaced.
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
- `provider_key_missing` — no key is set up for this profile's provider. An
  operator must set one; until then use another profile.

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

Music for a game level, with the stretch to repeat:

```json
{"op": "generate", "makes": "music", "prompt": "cheerful chiptune with marimba and a bouncy bass, 120 BPM, C major, the same energy throughout", "seconds": 60, "loop": true, "alt": "Level one"}
```

A picture kept in a volume:

```json
{"op": "generate", "makes": "picture", "prompt": "a paper map of a harbour", "to": {"volume": {"name": "docs", "path": "pictures/"}}}
```

A picture for a document's chunk:

```json
{"op": "generate", "makes": "picture", "prompt": "a paper map of a harbour", "alt": "Harbour map", "to": {"document": {"scope": "tenant", "chunk_id": "9a3e5c7d1f2b4a6c8e0d2f4a6b8c0e1f"}}}
```
