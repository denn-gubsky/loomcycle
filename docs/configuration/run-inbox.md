# 9d.2.3 The run inbox (files tools return)

[All configuration pages](../CONFIGURATION.md)

The runtime makes one ephemeral volume of its own per run tree: **`inbox`**, at `<dynamic_root>/_ephemeral/<root_run_id>/inbox`. A file that a tool returns is kept there instead of reaching the model as bytes; this covers an MCP image/audio/blob block, base64 from a server with `binary_results: capture`, and a binary HTTP or WebFetch body. The model gets a one-line reference such as `volume:inbox:documents/report.pdf` that Read, Crypto and the `File` tool take (see [TOOLS.md](../TOOLS.md), "Files tools return").

- **Base64 in a server's text is opt-in, per server.** `binary_results: capture` on a yaml `mcp_servers.<name>` entry or an `MCPServerDef` keeps a file the server returns as base64 inside a text block. Only a string of at least `binary_results_min_bytes` characters is a candidate (default `4096`), and it is kept only when it decodes to a recognisable file or to readable text. Lower the minimum on a server that returns small files, such as short text notes, as base64:

  ```yaml
  mcp_servers:
    files:
      transport: stdio
      command: npx
      args: ["-y", "some-files-mcp-server"]
      binary_results: capture
      binary_results_min_bytes: 256   # default 4096
  ```

  A value under `128` refuses the load (or the def's create or fork), and so does the key on a server without `binary_results: capture`, where it would do nothing. A `MCPServerDef` takes it in its overlay; like `binary_results`, it is part of the def's content hash, and `4096` hashes as its absence. It replaces `LOOMCYCLE_FILE_BASE64_MIN_BYTES`, which was global ([SETTINGS_MIGRATION.md](../SETTINGS_MIGRATION.md), table A).
- **Showing a server's pictures to the model is opt-in too.** An MCP `image` block is kept in the inbox and the model reads its reference. `image_results: model` on the server's yaml entry or `MCPServerDef` also shows it to a model that can see images, for a tool that returns a picture of a canvas or a screen: at most 4 a call, each scaled to 1568 px on its long side and costing context on every later turn. A picture that cannot be shown, or a model that cannot see images, leaves the reference and a line saying why, and the call still succeeds. Set it only for a server you trust to put pictures in front of the model: text in a picture can try to instruct it. `inbox` is the default.
- **Requires a `dynamic_root` volume.** Without one, nothing is kept and every file becomes a refusal line. It is made on the first capture, recorded like any ephemeral volume, and purged with the tree, with the same crash sweeper; an interactive run's is its chat's and outlives the run ([A chat's inbox](#a-chats-inbox)). The TrueNAS app ships one (a `dynamic` volume on its own dataset, mounted at `/mnt/dynamic`); a hand-written deployment must declare one.
- **The name is reserved.** `VolumeDef op=create` refuses `inbox`, persistent or ephemeral. A tenant's existing persistent volume, or a configured `volumes:` entry, named `inbox` makes every capture refuse rather than be shadowed: rename it.
- **Runtime writes are not agent writes.** Captures, downloads and extractions are written by the runtime, so a sub-agent whose ephemeral volumes are read-only still has its results kept. Its own `File rm`/`clear` are refused, like any write.
- **Visible to operators.** The Volumes page lists a live inbox with its tenant's ephemeral volumes, and the MCP `file` tool reads, imports or copies out of a run's inbox by `run_id` (changing it needs the run's owner or an admin).
- **Caps** (refuse the boot on a bad value):

| Variable | Default | Bounds |
|---|---|---|
| `LOOMCYCLE_FILE_MAX_BYTES` | 64 MiB | one kept or downloaded file |
| `LOOMCYCLE_FILE_INBOX_MAX_BYTES` | 1 GiB | the tree's whole inbox, or the chat's for an interactive run (a resumed tree, or a continued chat, counts what it already holds) |
| `LOOMCYCLE_FILE_SESSION_INBOX_TTL` | `7d` | how long a chat's inbox outlives the chat's last run: a Go duration with an optional day count (`7d`, `36h`, `1d12h`); zero or a bad value refuses the boot |
| `LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES` | 20 MiB | one file a run's owner puts into its inbox (`PUT /v1/runs/{run_id}/inbox/{name}`); never above `LOOMCYCLE_FILE_MAX_BYTES` |
| `LOOMCYCLE_MCP_MAX_FRAME_BYTES` | 16 MiB | one MCP response: a stdio JSON-RPC line, or an MCP HTTP body |
| `LOOMCYCLE_EXTRACT_CONCURRENCY` | GOMAXPROCS | `File` extractions the process runs at once: `extract`, `import` and the PDF page cuts OCR makes. The rest wait for a slot (at most 60 s, then a busy answer the model may retry) and a caller that goes away stops waiting. Zero or negative takes the default; a value that is not a whole number refuses the boot. Read at boot: a change takes a restart. `/metrics` reports `loomcycle_extractions_limit`, `_inflight` and `_waiting`. One extraction can take up to about 700 MiB (an Office file at every cap at once; an HTML page about 280 MiB), so size the container's memory at 1 GiB plus about 750 MiB per slot, or lower this |

Since RFC FF, `/loomcycle/rfcs/files-by-reference`.

## Putting a file into a run's inbox

A run's owner can put a file of their own into the run's inbox, so the agent reads it with the `File` tool by reference, as it reads a file a tool returned (RFC HE F1). This is how a chat bridge hands the agent a document the person attached.

```
PUT /v1/runs/{run_id}/inbox/{name}      raw body, Content-Type = the file's media type
→ 201 {"ref": "volume:inbox:documents/Pasport.docx", "name": "Pasport.docx", "bytes": 37736, "sha256": "…", "media_type": "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}
```

The same over gRPC is the client-streaming `PutInboxFile` RPC; the TS client's `putInboxFile(runId, name, data, { contentType })` and the Python client's `put_inbox_file(run_id, name, data, media_type=…)` call them.

- **Who.** Only the run's owner (the principal whose subject is the run's user, in its tenant) or an admin, a tenant operator counting as one for its own tenant's runs. Anyone else, another user of the same tenant included, gets the not-found a missing run gets. Scope `runs:create`; ACL `use gateway:inbox_put`. The route is off the run plane, so a token limited to certain agents (a bridge's per-user token) needs the `inbox_put` surface ([Granting the speech routes](token-limits.md#granting-the-speech-routes)); for an external gate, `inbox_put` in `issued_token.surfaces`.
- **When.** Only while the run and its tree's top-level run are live (`409 run_not_live` once either ended), and only on the server that runs it (`503 run_elsewhere` otherwise: the inbox is that server's disk). An interactive run's file lands in its chat's inbox ([A chat's inbox](#a-chats-inbox)) and outlives the run; a one-shot run's goes with its tree.
- **Caps.** `LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES` (default 20 MiB, never above `LOOMCYCLE_FILE_MAX_BYTES`) and the inbox quota (the tree's, or the chat's). Over either is `413` with the code `client_put_max_bytes` or `inbox_full`. The body is streamed through the inbox's writer and counted as it is read; nothing partial is kept.
- **The name** is the person's own, in its own script: `Паспорт.docx` is kept as `Паспорт.docx`. It is normalised to NFC; letters, marks, digits, spaces and `. _ - ( )` are kept and any other character becomes `-`; it is cut to 120 bytes on a character boundary, the extension kept. A name with `/` or `\`, `.` or `..` as the whole name, a leading dot, or a control or format character (the bidi overrides U+202A–U+202E and isolates U+2066–U+2069 among them) is refused with `400 bad_name`. It goes under `documents/` (or `images/` for a picture), with `-2`, `-3` on a clash; the response's `name` is the kept name, and a download names it URL-escaped (`GET /v1/runs/{run_id}/inbox/documents/%D0%9F…`). Files a tool returns keep the ASCII names described in [TOOLS.md](../TOOLS.md).
- **What is recorded.** The file's record says `origin: client`, `uploaded_by` (the caller's subject) and `uploaded_at`; `File op=stat` returns them while the bytes still hash to the record. The record is held in the server's memory, as every inbox record is. The put writes the `file_captured` event to the run's transcript (a re-attached stream and the run views show it), and the audit action `run_inbox_put` with the caller, the run, the bytes, the media type and the sha256, never the file's name. When the audit record cannot be written the file is removed and the put refused (`503 audit_unavailable`).
- **Trust.** A client file is the person's upload, not verified data: the `File` tool's help says so to the agent.

## A chat's inbox

A one-shot run's inbox goes with its run tree. A top-level **interactive** run (a chat) keeps its files in its **session's** inbox instead, so they outlive the run: a chat that idles out, or is cancelled, and is then continued finds the files it had (RFC HE F2, RFC HS S4).

- **Where.** `<dynamic_root>/_ephemeral/session/<session_id>/inbox/`, beside the per-run trees. Its sub-agents share it, as they share a tree's inbox.
- **Continuing.** A run that continues the session (`POST /v1/sessions/{id}/messages`, or a new interactive run on the session) attaches the same inbox before it keeps anything, so an earlier `volume:inbox:` reference still opens. `GET /v1/runs/{run_id}/inbox/{path…}` and `POST /v1/runs/{run_id}/file` serve a chat's file by any run of the chat, ended or not, to the run's owner and the tenant's operators, as before; `PUT /v1/runs/{run_id}/inbox/{name}` on a live interactive run puts into the chat's inbox.
- **Quota.** `LOOMCYCLE_FILE_INBOX_MAX_BYTES` counts the whole chat: a continued run counts what the inbox already holds.
- **Removal.** Not at the run's end. A chat's inbox is removed when the session is deleted (`DELETE /v1/sessions/{id}`, a run tree delete that takes the session), and by a sweeper on every replica, once a minute, when the session is gone (an erasure, a retention prune) or when no run of the session is live and its last run started or ended longer ago than `LOOMCYCLE_FILE_SESSION_INBOX_TTL` (default `7d`; `36h`, `1d12h` and other Go durations with an optional day count). `keep` a file into a volume to hold it longer.
- **Several replicas.** The inbox is the disk of the replica that received the file. A chat continued on another replica without shared storage does not find it there; the `File` tool then answers "this file was received by another server of this deployment; ask the person to send it again", and the inbox route answers `404` with the code `received_elsewhere`, rather than a bare not-found. Which replica ran the chat is read from the runs table (`runs.replica_id`). Mount the `dynamic_root` volume on storage every replica shares and every replica finds the files.
- **Upgrading.** An interactive run paused or snapshotted before this release had its files in its tree's inbox; resumed now, it looks in its chat's inbox and does not find them.

## Downloading a file of a volume

A run's inbox goes with the run (or with its chat), so a file an agent made for a person outlives it only as a copy the agent kept in a volume (`File op=keep`, `copy`, or `render` with `to`). A client reads that copy back here, after the run has ended (RFC HS S2):

```
GET  /v1/volumes/{volume}/files/{path}     the file's bytes
HEAD /v1/volumes/{volume}/files/{path}     its headers alone
```

`path` is relative to the volume's root, each segment URL-escaped: a keep to `volume:docs:board/minutes.pdf` is `GET /v1/volumes/docs/files/board/minutes.pdf`. The TS client's `downloadVolumeFile(volume, path, { range, head })` takes either form.

**Over gRPC** (RFC HS P4) the same download is the server-streaming `DownloadVolumeFile` (`volume`, `path`, optional `offset` and `length`), and the inbox download's twin is `DownloadRunInboxFile` (`run_id`, `path`, `offset`, `length`). The first message carries `info` — what the HTTP headers say: `name`, `media_type` (the served type), `size` and `sha256` of the whole file, `origin`, `modified_at` (Unix nanoseconds), and the `offset` and `length` the data covers — and every later message up to 64 KiB of `data`, in order. `offset`/`length` are the counterpart of `Range` (`length` 0 = to the end; an `offset` past the end is `OutOfRange`); there is no `HEAD` counterpart. Both RPCs decide through the routes' own code, so every rule below holds as written, and they answer `NotFound` where the route answers 404 (the same text for a refusal and a missing file), `InvalidArgument` for 400, `ResourceExhausted` (`file_too_large`) for 413 and `Unavailable` for 503 (`audit_unavailable` in `ErrorInfo.reason` when the audit is down). `DownloadVolumeFile` asks `read volume:*` at its gate and the connector then asks `read volume:<name>` of the volume the request names; a deny of either is answered as the missing file (`NotFound`, the same text and `not_found` reason), never `PermissionDenied`, and is still logged as `acl_denied` (access rules that cannot be evaluated stay `Unavailable`); a token limited to certain agents needs `volume_files` for it. The Python client's `download_volume_file(volume, path, offset=, length=)` and `download_run_inbox_file(run_id, path, ...)` return the bytes with that info as one dict (`data` beside it), and `iter_volume_file` / `iter_run_inbox_file` yield the info and then each piece, for a file too large to hold; both take a `volume:<volume>:` reference as the path.

A client learns of the copy from the run's `file_stored` event (RFC HS S3), put on the run's stream and in its transcript after each file a `keep`, `copy` or `render` with `to` writes into a named volume (not the inbox, which `file_captured` reports, and not an ephemeral volume). A folder copy reports the first 100 files it placed one by one, and the rest in one summary event (below). Its `file` payload names the copy and the route, never the bytes:

```json
{"type": "file_stored",
 "file": {"ref": "volume:docs:board/minutes.pdf", "volume": "docs", "path": "board/minutes.pdf",
          "media_type": "application/pdf", "size": 48211, "sha256": "…", "run_id": "…",
          "from": "volume:inbox:rendered/minutes.pdf", "op": "keep",
          "download_path": "/v1/volumes/docs/files/board/minutes.pdf"}}
```

`op` is `keep`, `copy` or `render` (a render has no `from`). The same payload rides gRPC `Event.file` (type `file_stored`), the TS `AgentEvent.file` and the Python `AgentEvent.file` (`from` as `from_ref`). The event grants nothing: the route decides whether the viewer may read the file, so a card shown to someone else answers 404.

`download_path` is left out when the file went into a static volume whose entry does not say `downloads: true`: the route would answer 404 for it, so the event names the copy without a dead link. Dynamic volumes and static volumes with `downloads: true` keep it.

A folder copy that placed more than 100 files adds ONE summary event after its 100 per-file ones, so a large copy does not flood the stream (every file still gets its provenance record). `ref` (ending in `/`) and `path` name the destination folder, `from` the source folder, `size` is the total bytes of the files not reported one by one and `more_files` how many they are; `sha256` and `media_type` are empty and there is no `download_path` (gRPC, TS and Python carry `more_files` too):

```json
{"type": "file_stored",
 "file": {"ref": "volume:docs:in/batch/", "volume": "docs", "path": "in/batch",
          "media_type": "", "size": 9000, "sha256": "", "run_id": "…",
          "from": "volume:inbox:batch/", "op": "copy", "more_files": 250}}
```

- **Which volumes.** A dynamic volume (`VolumeDef`) of the caller's own tenant, served only at the path the runtime derives for it, or a static volume whose entry says `downloads: true` ([9d](volumes.md#9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah)). Never the `dynamic_root` volume, an ephemeral volume, or the inbox (that is `GET /v1/runs/{run_id}/inbox/{path}`).
- **Who.** The file's **writer** and **operators**. The writer is the user whose run kept, copied or rendered the file there (or who uploaded it, when the keep carried a person's upload), as the file's provenance record says, and only while the file's bytes still hash to that record: a file changed since by any other path (Write, Edit, a workspace sync, someone on the host) has no writer. An admin may read any file. A tenant operator may read any file of its tenant's dynamic volumes; in a static volume, which every tenant shares, only a file whose record is its own tenant's. A file with no writer on record is an operator's only, and in a static volume an admin's only.
- **Everyone else gets 404**, the same body as a missing file: another user of the tenant, another tenant, a volume not opened to downloads, and a caller whose access rules deny `read volume:<name>` (not `403 acl_denied` on this route, nor `PermissionDenied` on `DownloadVolumeFile`; the deny is still audited as `acl_denied`). The route never says that a file exists to someone who may not read it.
- **Scope and tokens.** `runs:read`; ACL `read volume:<name>`. The route is off the run plane, so a token limited to certain agents needs the `volume_files` surface ([Limiting a token to certain agents](token-limits.md#limiting-a-token-to-certain-agents)).
- **The path** is relative and plain: a `..` segment, a leading `/`, a hidden segment, a backslash or a control character is `400`. The file is opened inside the volume's root; a symlink anywhere in the path, a directory or anything not a regular file is `404`.
- **The response** carries the inbox download's headers, from the same code: `Content-Type` only from a list of types a browser cannot run (anything else is `application/octet-stream`), `Content-Disposition: attachment`, `nosniff`, `Content-Security-Policy: sandbox; default-src 'none'`, `Cache-Control: private, no-store`, `ETag` and `X-Loomcycle-SHA256` (the sha256 of the bytes served), and `X-Loomcycle-Origin` (the record's source, `run` or `client`, else `unknown`). Ranges and conditional requests work.
- **Exactly the bytes allowed.** Where the answer rests on the file's hash (a writer, or a tenant operator in a static volume), the bytes are copied while they are hashed and the copy is served, so a write to the file in the meantime cannot reach the caller. A file larger than `LOOMCYCLE_FILE_MAX_BYTES` is not copied: such a caller gets `413 file_too_large`; an admin, or the tenant operator of a dynamic volume, is served the file itself. A file that changes while it is read is `503`.
- **Audit.** Each `GET` (and each gRPC download) is recorded as `volume_file_downloaded` with the caller, the volume, the size and the sha256, never the file's path or name. A download the audit cannot record is refused (`503 audit_unavailable`).
- **Several servers.** A dynamic volume lives under the `dynamic_root` and a static one where you mapped it. With storage every server shares, any server answers; without it, a server that does not hold the file answers `404`.
