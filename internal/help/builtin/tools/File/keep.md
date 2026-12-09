---
name: File/keep
description: "File op=keep — copy a file from the run's inbox into one of your read-write volumes, so it outlives the run."
---
The inbox is deleted when the run ends (in an interactive chat, when the chat is
deleted or has been idle for the operator's time to live). `keep` copies one of its files into a
volume you are bound to read-write; the copy is made by the runtime, so the
bytes never pass through you.

## Arguments

- `from` — the inbox file, e.g. `volume:inbox:documents/board-papers.pdf`.
- `to` — where the copy goes: `volume:<name>:<path>`. A path ending in `/`, or
  naming a folder that exists, keeps the file's own name. The folder must
  already exist.
- `overwrite` — replace a file already at `to`. Default false: an existing
  file is never replaced unless you ask.

## Returns

`{from, ref, size, sha256, media_type, origin}` — `ref` is the copy's
reference and `sha256` the digest of the bytes copied. `media_type` and
`origin` are given when the file is still the one the runtime kept.

The runtime records the copy's provenance: this run as its writer, and, when
the inbox file is a person's unchanged upload, that upload. `stat` on the
copy reports it (see `File/stat`).

After the run, the person your run is for can download a copy kept in a
dynamic volume (or in a static volume the operator opened to downloads) at
`GET /v1/volumes/<name>/files/<path>`: only that person, as the copy's
writer, and the operators. Link the person to the `ref`, not to the inbox
file, which is gone when the run ends. The runtime also tells the person's
client of the copy (a `file_stored` event naming the `ref`, and the route
when the volume serves downloads),
as it does for `copy` and `render` with `to` into a volume.

## Errors

- You do not hold the Write tool (keep writes into a volume as Write would).
- `to` names a read-only volume, a volume you are not bound to, or the inbox.
- `from` is not in the inbox: copy between your own volumes with Read and
  Write.
- A file already exists at `to` and `overwrite` is not set.

## Examples

Keep the board papers in the `docs` volume's `board/2026` folder:

```json
{"op": "keep", "from": "volume:inbox:documents/board-papers.pdf", "to": "volume:docs:board/2026/"}
```

```json result
{"from": "volume:inbox:documents/board-papers.pdf", "ref": "volume:docs:board/2026/board-papers.pdf",
 "size": 1887436, "sha256": "3f9a1c2b4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f8",
 "media_type": "application/pdf", "origin": "mcp:ms365/get-attachment"}
```
