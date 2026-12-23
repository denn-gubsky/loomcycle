---
name: Document/set_asset
description: "Document op=set_asset — attach an image (a file, or base64 bytes), or a video, sound, caption or Lottie file for a surface to show (base64 bytes), to an existing chunk."
---
`set_asset` stores an image on a chunk. The chunk must already exist — create
it first with `create_chunk`, giving it a title and, as its body, a caption
that says what the image shows (the caption is what makes the image findable by
`search`). The call sets the chunk's type to `image` and records the image's
media type and size in its fields. Calling it again replaces the image.

An SVG is not stored as you send it. The runtime writes a new one that keeps
shapes, paths, text, gradients, patterns, clips, masks and `use` of a part of
the same drawing, and animation (`animate`, `set`, `animateTransform`,
`animateMotion`) of its geometry, paint, opacity and transforms. Scripts, style
sheets, `style` attributes, embedded pictures and links are left out, so set colours with attributes such as `fill`.
A drawing with nothing visible left is refused.

A chunk may also hold a clip for a surface (`Surface`): a video makes it a
`video` chunk, a sound an `audio` chunk, a WebVTT file a `captions` chunk and a
Lottie animation an `animation` chunk. Only a surface plays it; an exported or rendered document carries the chunk's
caption and leaves the file out.

## Arguments

- `id` (required) — the CHUNK id, not the document id.
- `from_file` — the file to take the image from: `volume:inbox:<path>` for a
  file in your run's inbox, or `volume:<name>:<path>`, which needs the `Read`
  tool. Pictures only. The bytes do not pass through you, so prefer this whenever the image is
  a file. Copy a workspace file into the inbox first with `File op=copy`.
- `data` — instead of `from_file`, the file's bytes as standard base64. **No
  `data:image/png;base64,` prefix** — the bare base64 text only.
- `media_type` — required with `data`: `image/png`, `image/jpeg`, `image/gif`,
  `image/webp` or `image/svg+xml`; `video/mp4` or `video/webm`; `audio/mp4`, `audio/webm`,
  `audio/mpeg`, `audio/ogg` or `audio/wav`; `text/vtt`; `application/json`
  for a Lottie animation, and no other JSON.
  With `from_file` leave it out: the file's own bytes decide.
- `filename` — the original file name, kept as metadata. With `from_file` it
  defaults to the file's name.
- `scope` — `user` (default), `agent` or `tenant`. See
  `{"op":"help","topic":"scopes"}`.

An image may be at most 8 MiB decoded unless the operator set another cap, an
SVG 1 MiB, a video or a sound 32 MiB, captions 512 KiB, a Lottie animation 2 MiB. Show a larger clip from a volume or
the inbox instead.

## Returns

The updated chunk, as `get_chunk` returns it: `{id, document_id, title, type:
"image", body, fields: {kind, media_type, size, filename?}, asset: {media_type,
size}, ...}`. `left_out` names the parts of an SVG that were not kept
(`on*` for event attributes, `other` for names SVG does not draw with). The image bytes themselves are never returned by a Document op.

A picture the `Media` tool made, taken with `from_file`, also has
`asset.generated`: the profile, the model, its licence, the prompt and the
seed. It goes when the picture is replaced.

## Errors

- `set_asset: unsupported media_type ...` — convert the file to one of the
  allowed types.
- `set_asset: data must be valid standard base64 (no data: prefix)` — strip
  the prefix and any non-base64 characters.
- `set_asset: ... is ... bytes, exceeds the ...-byte cap` — shrink the file;
  retrying the same bytes is pointless.
- `set_asset: no such chunk: ...` — create the chunk first.
- `set_asset: from_file: ...` — the file is missing, is not an image, or is not
  one you may read. The chunk is unchanged.

## Examples

Put a file from the run's inbox on a chunk:

```json
{"op": "set_asset", "scope": "tenant", "id": "c7d2e4f6a8b04c1d9e3f5a7b9c1d3e5f", "from_file": "volume:inbox:generated/bakery-counter.png"}
```

Attach a PNG to a chunk made for it:

```json
{"op": "set_asset", "id": "c7d2e4f6a8b04c1d9e3f5a7b9c1d3e5f", "media_type": "image/png", "data": "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==", "filename": "architecture.png"}
```

```json result
{"id": "c7d2e4f6a8b04c1d9e3f5a7b9c1d3e5f", "document_id": "b4407b522dc11495d3de371311db17f0", "title": "Architecture diagram",
 "type": "image", "body": "The request path from the gateway to the workers.", "revision": 2, "position": 1,
 "fields": {"kind": "image", "media_type": "image/png", "size": 70, "filename": "architecture.png"},
 "asset": {"media_type": "image/png", "size": 70}}
```
