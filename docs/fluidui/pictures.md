# Pictures

[FluidUI](../FLUIDUI.md)

An `image` node shows one of:

- `svg`: an SVG you write inline. It is rebuilt from an allowlist (shapes, paths, text, gradients, groups, `use` of a local `#id`, animation as below); anything else is dropped. The cheapest way to draw an animal, a chart or an icon.
- `emoji`: one or a few emoji, shown large.
- `file`: a picture file of the workspace, a path relative to the workspace's root (e.g. `pics/owl.png`). The page loads it from `./_fluid/files/<path>`; the core reads it through the workspace's worker and serves it only when it has a picture's extension (`png`, `jpg`, `jpeg`, `gif`, `webp`, `svg`), no segment is a dot-file, and it is at most 8 MiB. It is served with its image type, `nosniff` and a content security policy of `sandbox; default-src 'none'; style-src 'unsafe-inline'; img-src data:`, so an SVG file opened on its own runs no script and loads nothing. Put the file there first (`Workspace op=write` for an SVG, `File op=copy` from a volume, or a command that makes it), then send the node that shows it.

- `src` (RFC IR): a picture from the tenant's store, with `workspace.surface.media.enabled`. Name exactly one source:
  - `{"document": {"scope": "user", "chunk_id": "…"}}`: an image asset of a document chunk you may read;
  - `{"volume": {"name": "docs", "path": "pics/owl.png"}}`: a file of a volume bound to you;
  - `{"inbox": "scan.png"}`: a file of the run's inbox, by its path there;
  - `{"file": "pics/owl.png"}`: a picture of the workspace, as `file` above;
  - `{"media": "<sha256>"}`: a picture the tenant already holds, by its hash.

  A store source is read with your run's authority when the tree arrives, checked by its bytes (PNG, APNG, JPEG, GIF, WebP, AVIF or SVG; within `max_picture_mb`, 16384 pixels a side, 100 megapixels and 2000 frames), stripped of its Exif and XMP (an SVG is instead rebuilt from the same allowlist as an inline one, within 1 MiB, 5,000 elements and 32 levels), and kept once per tenant by its SHA-256. The stored tree then carries the hash beside the source (`"media": "…"`), and the page loads the picture from `./_fluid/media/<sha256>`, which serves only a hash the tree, as shown to that person, names. The surface keeps what it pinned: a later `render` or `patch` with the same source and hash reads nothing again. An image with `src` shows no `svg`, `emoji` or `file`.

The layout of a picture (any of the above but `svg` and `emoji`):

- `fit`: `contain` (the default) or `cover` (fill the box, cropping).
- `aspect`: `1:1`, `4:3`, `3:2`, `16:9`, `21:9`, `3:4` or `9:16`. The box is reserved before the picture arrives, so the page does not jump.
- `width`: `xs` (96 px), `sm` (160), `md` (320), `lg` (480), `xl` (720) or `full` (the column).
- `shape`: `rounded` or `circle` (a square crop).
- `caption`: text under the picture.
- `poster`: a source like `src`, shown behind the picture until it loads, and in its place when the person asks for reduced motion (use it for an animated picture).

Pictures load lazily and decode off the page's main thread. One that cannot load (its file gone, its hash no longer held) draws as an empty box, and `Surface op=snapshot` reports it `image_failed`.

**A picture that moves** (GIF, APNG, animated WebP or AVIF) gets a small button that pauses it and plays it on, and with a decoder (below) it moves only while it is on the screen. When the person asks for reduced motion it waits: it shows its `poster`, or its first frame, until they press the button. The page reads this from the file itself, so there is nothing to set. Pausing holds the frame shown in a browser with `ImageDecoder`, which a browser offers only to a page served over https (or from localhost); elsewhere, and for a file the browser cannot decode, a paused picture goes back to its first frame. A picture the page cannot read is drawn as it is, or, under reduced motion, still with the button. For a loop of more than a few seconds use a muted, looping `video` instead: it is a fraction of the size. In a workspace with ffmpeg, `ffmpeg -i loop.gif -movflags +faststart -pix_fmt yuv420p -vf "scale=trunc(iw/2)*2:trunc(ih/2)*2" loop.mp4` makes one, and `ffmpeg -i loop.gif -frames:v 1 loop.png` its poster.

**A drawing that moves.** An SVG may hold `animate`, `set`, `animateTransform` and `animateMotion` (with `path` or an `mpath` of a local `#id`). `attributeName` is one of the drawing's geometry, paint, opacity and transform attributes (`x`, `y`, `cx`, `cy`, `r`, `width`, `height`, `viewBox`, `d`, `points`, `fill`, `stroke`, `stroke-width`, `stroke-dasharray`, `stroke-dashoffset`, `opacity`, `transform`, `offset`, `stop-color`, `font-size` and their kin); `begin` and `end` take times, `indefinite`, and `id.begin`, `id.end` or `id.click` of a part of the drawing, each with an offset if you like, and an animation may follow only one other by `begin` or `end` (`"0s;b.end"` repeats two in turn). An id used there holds letters, digits and `_`, no hyphen, and is unique on the whole page. No value may hold a `url(…)` or `inherit`. Anything else is dropped. CSS animation is not kept: a drawing has no style sheet. A `click` works only in an `svg` written in the tree, since a file is shown as a picture. A drawing that moves gets the same button, which stays after an animation that ends by itself. One written in the tree moves only while it is on the screen and is paused exactly where it stands; a file, when paused, shows that moment or its first one, as the browser gives it. Under reduced motion it waits at its first moment, so let that moment already show the subject: do not start from an empty drawing.

```json
{"id": "spin", "type": "image", "alt": "Working", "svg": "<svg viewBox='0 0 24 24'><path d='M12 3a9 9 0 1 1-9 9' fill='none' stroke='#36c' stroke-width='3'><animateTransform attributeName='transform' type='rotate' from='0 12 12' to='360 12 12' dur='1s' repeatCount='indefinite'/></path></svg>"}
```

`alt` labels the picture for a screen reader. There is no image search: draw, use emoji, make a file, pin one from the store, or, with the `Media` tool, have [one made](../tools/media.md#the-media-tool--generated-pictures-and-sounds).

## Galleries (RFC IR)

A `gallery` shows its `image` children as tiles of one shape, in a `grid` of `columns` or a `row` that scrolls sideways. The person clicks one to see it large over the page, and steps through the rest with the buttons or the arrow keys; Escape closes it.

```json
{"id": "trip", "type": "gallery", "label": "Lviv", "columns": 3, "aspect": "4:3", "children": [
  {"id": "p1", "type": "image", "src": {"file": "lviv/square.jpg"}, "alt": "Rynok Square", "caption": "Rynok Square"},
  {"id": "p2", "type": "image", "src": {"document": {"scope": "user", "chunk_id": "…"}}, "alt": "The opera house"}]}
```

- Its images take every source an `image` does, with the same checks and bounds.
- The tile's shape is the gallery's: an image's own `width`, `aspect` and `shape` are not used, and `fit` is `cover` unless the image says `contain`. The large view shows the whole picture, with its caption.
- Enlarging is the page's own: no event is sent, and `state` does not say which picture is open.
- Give each image an `alt`: it names the button that enlarges it.
- In `Surface op=snapshot`, a `tap` on an image of the gallery enlarges it (with a browser image built from this release on; an older one answers `invalid`), and `ArrowRight`, `ArrowLeft` and `Escape` work as for a person.
