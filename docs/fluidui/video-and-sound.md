# Video and sound

[FluidUI](../FLUIDUI.md)

A `video` or `audio` node plays a clip in the browser's own player (RFC IR), with `workspace.surface.media.enabled` and `workspace.surface.media.video`.

```json
{"id": "tour", "type": "video", "label": "A tour of the shop",
 "sources": [{"src": {"volume": {"name": "docs", "path": "clips/tour.mp4"}}, "type": "video/mp4"},
             {"src": {"volume": {"name": "docs", "path": "clips/tour.webm"}}, "type": "video/webm"}],
 "poster": {"volume": {"name": "docs", "path": "clips/tour.jpg"}},
 "captions": [{"src": {"volume": {"name": "docs", "path": "clips/tour.en.vtt"}}, "lang": "en", "label": "English", "default": true}],
 "aspect": "16:9", "on": {"ended": {"event": "tour_seen", "wake": true}}}
```

- `src`, or `sources` (1 to 3 of `{src, type}`, of which the browser plays the first it can). A source names a document, a volume, the inbox, a workspace `file` or a `media` hash, as a picture's `src` does.
- `label`: what the clip is, for a screen reader, and shown when it cannot load.
- `controls` (default true). A clip without them that does not start by itself, or has ended, shows them all the same.
- `autoplay`, `loop`, `muted`, and `start` and `end` in seconds for the part of the clip that plays.
- `video` only: `poster` (a picture; give one: without it Safari shows a blank box until the video plays), and `captions`, up to 8 of `{src, lang, label, default}`, each a WebVTT file of at most 512 KiB. Safari may leave the `default` captions off until the person turns them on. Its layout is `fit` and `aspect`, as for a picture; without an `aspect` the box is 16:9 until the video has loaded.

**Formats.** MP4 or M4V (H.264, HEVC or AV1 with AAC or Opus) and WebM (VP8, VP9 or AV1 with Opus or Vorbis); for sound also M4A, MP3, Ogg Opus and WAV. Give MP4 with H.264 and AAC first: every browser plays it. A WebM with VP9 is a good second source. Encode VP9 with `-pix_fmt yuv420p`: from PNG or other RGB frames ffmpeg otherwise keeps RGB, which Safari loads and never plays. Do not give AV1 or HEVC alone: many devices play neither. A stored clip is read with your run's authority, checked by its header, stripped of its tags (titles, cover art, places) and kept by its SHA-256, as a picture is. A document's chunk holds a clip of at most 32 MiB (`Document op=set_asset`); show a larger one from a volume or the inbox. An H.264, HEVC or AV1 video is held to the picture size its header declares; for VP8 and VP9 the size coded in each key frame is held to the same bound, so a video whose size grows past it on the way is refused.

**When a clip plays by itself.** With `autoplay`, a video starts without its sound, only while it is on the screen, and pauses off it or when the client hides the page. A sound starts only after the person has clicked or typed on the page, and one whose own player they used first is left to them. Neither starts when the person asks for reduced motion. Once the person pauses, plays, seeks or turns on the sound, the page leaves the clip to them. At most two clips start by themselves or load ahead at once; the next follow as those finish or leave the screen.

**Events.** `play`, `pause` and `seek` send the position in seconds, and `ended` sends no value; give each its own event name. They are what the person did: a clip the page started, paused or looped sends none of the first three. A drag along the bar is one `seek`. A clip that loops never sends `ended`. A viewer of a shared surface plays clips on their own page and sends nothing. No media bytes ever reach the model.

**Loading.** A clip is asked for only near the screen or when the person plays it, and the page keeps at most two connections for clips: the last one paused comes first, then those that start by themselves, then those that load ahead. The others are let go and keep their place; one let go shows its poster until it loads again. Clips the person plays are never stopped, so each beyond two holds one more. The page's stream holds one too, and a member of a shared surface has `max_connections_per_member` of them (default 4) over all their open pages: with three long clips playing at once, or the page open twice, their next action may be refused `429`. A clip refused while it loads ahead is asked for once more before it is drawn missing.

**Full screen** needs the client's frame to allow it (`allow="fullscreen; picture-in-picture"`, which `@loomcycle/fluid-host` 0.2.0 sets); picture-in-picture works where the browser has it, unless the client denies it. Firefox and Safari never allow full screen in a sandboxed frame: there a video plays in the page. The player offers no download and no casting: a cast would hand the page's address to another device.

A clip that cannot load says so, with a button to try again. In `Surface op=snapshot` a video is drawn as its poster and a sound as its label; nothing plays, and a video without a poster is reported `media_poster_missing`.
