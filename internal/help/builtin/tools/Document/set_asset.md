---
name: Document/set_asset
description: "Document op=set_asset — attach an image, or a video, sound or caption file for a surface to show (base64 bytes), to an existing chunk."
---
`set_asset` stores an image on a chunk. The chunk must already exist — create
it first with `create_chunk`, giving it a title and, as its body, a caption
that says what the image shows (the caption is what makes the image findable by
`search`). The call sets the chunk's type to `image` and records the image's
media type and size in its fields. Calling it again replaces the image.

A chunk may also hold a clip for a surface (`Surface`): a video makes it a
`video` chunk, a sound an `audio` chunk and a WebVTT file a `captions` chunk.
Only a surface plays it; an exported or rendered document carries the chunk's
caption and leaves the file out.

## Arguments

- `id` (required) — the CHUNK id, not the document id.
- `media_type` (required) — `image/png`, `image/jpeg`, `image/gif` or
  `image/webp`; `video/mp4` or `video/webm`; `audio/mp4`, `audio/webm`,
  `audio/mpeg`, `audio/ogg` or `audio/wav`; `text/vtt`. SVG is not accepted.
- `data` (required) — the file's bytes as standard base64. **No
  `data:image/png;base64,` prefix** — the bare base64 text only.
- `filename` — the original file name, kept as metadata.
- `scope` — `user` (default), `agent` or `tenant`. See
  `{"op":"help","topic":"scopes"}`.

An image may be at most 8 MiB decoded unless the operator set another cap, a
video or a sound 32 MiB, captions 512 KiB. Show a larger clip from a volume or
the inbox instead.

## Returns

The updated chunk, as `get_chunk` returns it: `{id, document_id, title, type:
"image", body, fields: {kind, media_type, size, filename?}, asset: {media_type,
size}, ...}`. The image bytes themselves are never returned by a Document op.

## Errors

- `set_asset: unsupported media_type ...` — convert the file to one of the
  allowed types.
- `set_asset: data must be valid standard base64 (no data: prefix)` — strip
  the prefix and any non-base64 characters.
- `set_asset: ... is ... bytes, exceeds the ...-byte cap` — shrink the file;
  retrying the same bytes is pointless.
- `set_asset: no such chunk: ...` — create the chunk first.

## Examples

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
