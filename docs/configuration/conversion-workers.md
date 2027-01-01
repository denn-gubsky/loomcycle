# 9n. Conversion workers (`conversion:`)

[All configuration pages](../CONFIGURATION.md)

File conversion is the one kind of work whose memory is set by what someone put in a file. One Office document at every extraction cap can take about 700 MiB. Inside the runtime's own process, a file that exhausts memory takes every run on the replica with it. `conversion.mode: local` moves every conversion into **conversion workers**: child processes of the same binary that the runtime starts, supervises and restarts (RFC GO).

**The default is `local` on every OS.** A parser crash or a heap blow-up on a hostile file then kills a child, not the runtime, and the helper programs (pdftoppm, ffmpeg, the speech encoder, Typst, the diagram and DjVu tools) run in the children too. On Linux a child's raised OOM score also makes the kernel kill a worker before the runtime; elsewhere nothing steers the kernel's choice under host memory pressure. `mode: inprocess` keeps conversions and the helpers in the runtime, and is only ever your explicit choice. Local workers that cannot start (no writable temp directory for the socket, for one) stop the boot, whether the mode is written or the default; write `mode: inprocess` to run without them. Up to v1.177 the default was `inprocess` off Linux, and a default that could not start fell back to it. A runtime image without ffmpeg or pdftoppm (the distroless one) has none for its children either: recordings, encoded speech and OCR page rendering then need `remote` workers from the `loomcycle-worker` image.

```yaml
conversion:
  mode: local              # local (default) | inprocess | remote | local+remote
  queue_wait_s: 60         # how long a conversion waits for a free worker before a busy answer
  quarantine_ttl_s: 3600   # how long a file that killed a worker is refused
  local:
    workers: 2             # children kept running (1–64)
    memory_limit_mb: 1024  # each child's GOMEMLIMIT (at least 128)

worker_endpoint:           # where workers of their own attach (modes remote and local+remote)
  listen: ""               # host:port of the worker endpoint, never the API port
  tls:                     # required for a listen address off the loopback, unless insecure
    cert_file: ""
    key_file: ""
    client_ca_file: ""     # optional: workers must present a certificate signed by it (mutual TLS)
  insecure: false          # serve off the loopback without TLS: only on a network the runtime and its workers alone share
```

`worker_endpoint` is the endpoint every kind of worker attaches to, so it is a block of its own rather than part of `conversion`. Its keys were first written as `conversion.listen`, `conversion.tls` and `conversion.insecure`, and those still work: a value `worker_endpoint` leaves unset is taken from them, and a value both blocks set must be the same, or the runtime refuses to start and names both keys. The older keys are still accepted only in modes `remote` and `local+remote`. A `worker_endpoint` written while neither `conversion.mode` nor `workspace.mode` attaches workers of their own is checked and logged as unused at startup. The server behind the endpoint holds each worker stream to a 1 MiB flow-control window and each worker connection to 8 MiB, and the workers dial with the same windows, so a slow reader on either side holds a bounded amount of the other's data.

What `local` does:

- The runtime listens on a Unix socket in a private directory (mode 0700) and starts `local.workers` copies of itself as `loomcycle worker`. Each child has `GOMEMLIMIT` set from `local.memory_limit_mb`, and on Linux raises its own `oom_score_adj` to 1000, so that in a shared cgroup the kernel kills a worker before the runtime. A child exits when the runtime does.
- A child gets a minimal environment: `PATH`, `HOME`, the temp-directory and locale variables, its token, its memory limit, and the runtime's helper command lines (`transcription.ocr.rasterize.command`, `transcription.ocr.djvu.text.command`, `transcription.ocr.djvu.inspect.command`, `transcription.ocr.djvu.rasterize.command`, `transcription.stt.media.command`, `speech.encode.command`, `LOOMCYCLE_RENDER_PDF_COMMAND`, `LOOMCYCLE_RENDER_DIAGRAM_COMMAND`, and `LOOMCYCLE_HELPER_WRAPPER`). It holds no provider key, no store connection and no setting of the runtime's, and it is never given a path. The runtime keeps every grant, fence and inbox write, and sends the worker only the file's bytes, which it spools to its own temp directory.
- Everything that parses a file runs on the workers: `File op=extract`, the page cuts and page rendering of an OCR pass, the conversion of a recording for speech-to-text (the `File` tool and `/v1/audio/transcriptions`), the encoding of synthesized speech (`/v1/audio/speech`), the re-encoding of an image a vision model must have scaled, and the writing of a Document as a file (`File op=render` and the off-run export; a PDF is typeset by `LOOMCYCLE_WORKER_WRITE_COMMAND`, and ODT and EPUB go only to workers of a release that writes them), and the drawing of each Mermaid diagram in such a file as a picture (`LOOMCYCLE_WORKER_MERMAID_COMMAND`). The runtime still makes the model calls; a worker only converts.
- A helper runs in the worker's scratch directory (`LOOMCYCLE_WORKER_SCRATCH`), not in the run's inbox, under the time bound the runtime sets for its job (`transcription.stt.timeout_s`, `speech.timeout_s`, two minutes for an OCR page). A `LOOMCYCLE_HELPER_WRAPPER` sandbox must keep that directory writable rather than the inbox root. A worker offers a helper's jobs only when the helper's program is found on its `PATH`; when no attached worker has it, the call is refused saying the program is not installed where the workers run. A change to a helper setting reaches the workers when they next start.
- A worker that dies mid-job fails that one call, and the file is quarantined for `quarantine_ttl_s`: it is refused with "crashed the file converter" instead of being sent to the next worker. A dead child is started again with backoff (1 s, doubling to 30 s). With every worker busy, a call waits `queue_wait_s` and is then answered as a busy server the model may retry. With no worker attached at all, the call is refused. The runtime never falls back to converting in its own process.
- `LOOMCYCLE_EXTRACT_CONCURRENCY` still bounds `op=import`; extraction is bounded by the workers. The `loomcycle_extractions_*` gauges then report the pool.

`remote` listens on `worker_endpoint.listen` for workers that run as their own containers (the `loomcycle-worker` image) and sends every conversion to them; `local+remote` runs both kinds in one pool. A network endpoint needs `LOOMCYCLE_WORKER_TOKEN` of at least 32 characters in the runtime's environment, or the runtime refuses to start; local children then present the same token. An endpoint off the loopback needs `worker_endpoint.tls` (a certificate and key; with `client_ca_file`, workers must also present a certificate) or an explicit `worker_endpoint.insecure: true`. [WORKERS.md](../WORKERS.md) is the guide to running remote workers.

`/metrics` adds `loomcycle_conversion_workers`, `_slots`, `_idle_slots`, `_inflight`, `_waiting`, `_quarantined_files`, and the counters `loomcycle_conversion_jobs_total{kind,outcome}`, `loomcycle_conversion_worker_deaths_total`, `loomcycle_conversion_worker_respawns_total` and `loomcycle_conversion_streams_refused_total{stream,reason}`. The last counts worker streams refused at a bound: a worker holds at most its slots plus 8 `work` streams (`over_limit`), and the endpoint at most 256 `attach` and `work` streams that sent no first frame (`pending`), each for at most 10 seconds (`no_first_frame`, ended with `DeadlineExceeded`). Attaches from the network are paced: 20 may come at once, then one a second (`paced`); every worker presents the one token, so the pace is the endpoint's. The runtime's own children, which attach on its private socket, are not paced. At most 128 workers are attached at once (`over_workers`), and a worker that detaches frees its place. A stream refused at a bound ends with `ResourceExhausted`, and a worker retries it after its backoff.

The runtime reads two render helpers of its own (RFC GR). It runs them when it converts in process, and in `local` mode it hands them to its children as `LOOMCYCLE_WORKER_WRITE_COMMAND` and `LOOMCYCLE_WORKER_MERMAID_COMMAND`. A remote worker reads its own. Each is checked at boot: a command the runner could not run, a placeholder its job does not fill, or a command without `{in}` and `{out}` refuses the boot. Both run under `LOOMCYCLE_HELPER_WRAPPER`.

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_RENDER_PDF_COMMAND` | `typst compile --root {dir} {in} {out}` | The PDF typesetter for `File op=render format: pdf` and the PDF download. Placeholders `{in}` (the Typst source), `{out}` (the PDF) and `{dir}` (the job folder holding the source and its pictures). Set it to pin a Typst binary by path or to confine it. Where the program is not installed, a PDF render answers that this server cannot write PDF. |
| `LOOMCYCLE_RENDER_DIAGRAM_COMMAND` | `merman-cli render -q -s 2 -o {out} {in}` | The Mermaid diagram renderer for a rendered file. Placeholders `{in}` (the diagram's source) and `{out}` (a PNG, drawn at twice the size it is shown). Where the program is not installed, diagrams stay code. |

The worker reads these variables. In `local` mode the runtime sets them for its children; they are listed for an operator who runs `loomcycle worker` by hand:

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_WORKER_TOKEN` | — | The secret a worker presents to the dispatcher, compared in constant time. In `local` mode the runtime makes a new one at each start and passes it to its children only. In `remote` and `local+remote` the runtime reads it too, and refuses to start without one of at least 32 characters. One of loomcycle's [own secrets](environment-files.md): never expanded in the yaml or a definition. |
| `LOOMCYCLE_WORKER_TLS_CA` | — | Turns TLS on for dispatchers that are not a Unix socket: the CA file the dispatcher's certificate is checked against, or `system` for the system roots. |
| `LOOMCYCLE_WORKER_TLS_CERT`, `LOOMCYCLE_WORKER_TLS_KEY` | — | The worker's client certificate and key, for an endpoint with `worker_endpoint.tls.client_ca_file`. |
| `LOOMCYCLE_WORKER_TLS_SERVER_NAME` | the host dialled (the name, for `dns:///`) | The name the dispatcher's certificate is checked against. |
| `LOOMCYCLE_WORKER_INSECURE` | — | `1` lets a worker dial a dispatcher off its own host without TLS. Without it, and without TLS, such a dispatcher is refused. |
| `LOOMCYCLE_WORKER_DISPATCHER` | — | The runtimes a worker attaches to when `--dispatcher` is not given: comma-separated `host:port`, `unix:///path`, or `dns:///name:port` for every address of a name, looked up again every 30 seconds. |
| `LOOMCYCLE_WORKER_SLOTS` | 1 | Conversions one worker runs at once, 1–64. One means a worker that dies takes exactly the job that killed it. |
| `LOOMCYCLE_WORKER_SCRATCH` | the system temp directory | Where a worker spools each job's input and runs its helpers. Never shared with the runtime. |
| `LOOMCYCLE_WORKER_RASTERIZE_COMMAND` | — | The OCR page rasteriser this worker runs, written as `transcription.ocr.rasterize.command`. Unset: the worker takes no page rendering. |
| `LOOMCYCLE_WORKER_DJVU_TEXT_COMMAND` | `djvutxt --detail=page --page={pages} {in}` when `djvutxt` is on `PATH` | The DjVu text-layer reader (RFC GV P3), written as `transcription.ocr.djvu.text.command`. Placeholders `{in}` (the DjVu file) and `{pages}` (the pages to read, as `1-3,7`); it must write one S-expression per page, as `djvutxt --detail=page` does. Unset and no `djvutxt`: the worker reads no DjVu and does not carry the `djvu` label. |
| `LOOMCYCLE_WORKER_DJVU_INSPECT_COMMAND` | `djvused -e {script} {in}` when `djvused` is on `PATH` | The DjVu outline and metadata reader, written as `transcription.ocr.djvu.inspect.command`. `{script}` is always `print-outline` or `print-meta`, never text from a file or a caller. Unset and no `djvused`: DjVu is read without its outline and metadata. |
| `LOOMCYCLE_WORKER_DJVU_RASTERIZE_COMMAND` | `ddjvu -format=tiff -page={page} -size={size} {in} {out}` when `ddjvu` is on `PATH` | The DjVu page renderer for OCR (RFC GV P4), written as `transcription.ocr.djvu.rasterize.command`. Placeholders `{in}` (the DjVu file), `{page}` (one page number), `{size}` (the box the page is fitted in, `1568x1568`) and `{out}` (the TIFF it must write); every value is the runtime's own. The worker decodes the TIFF only after checking from its header that it fits the box, and sends the page on as PNG. Unset and no `ddjvu`: the worker does not carry the `djvu_render` label, and a DjVu extraction that asks for OCR is read for its text layer only, saying page OCR is not available. |
| `LOOMCYCLE_WORKER_MEDIA_COMMAND` | — | The recording converter, written as `transcription.stt.media.command`. Unset: no media conversion. |
| `LOOMCYCLE_WORKER_ENCODE_COMMAND` | — | The speech encoder, written as `speech.encode.command`. Unset: no encoding. |
| `LOOMCYCLE_WORKER_WRITE_COMMAND` | `typst compile --root {dir} {in} {out}` when `typst` is on `PATH` | The PDF typesetter for `File op=render format: pdf` (RFC GR). Placeholders `{in}` (the Typst source), `{out}` (the PDF) and `{dir}` (the job folder). Unset and no `typst`: the worker takes no PDF renders. |
| `LOOMCYCLE_WORKER_MERMAID_COMMAND` | `merman-cli render -q -s 2 -o {out} {in}` when `merman-cli` is on `PATH` | The Mermaid diagram renderer for a rendered file (RFC GR P4d). Placeholders `{in}` (the diagram's source) and `{out}` (the PNG, drawn at twice its size). Unset and no `merman-cli`: the worker draws no diagrams, and they stay code. |
| `LOOMCYCLE_HELPER_WRAPPER` | — | The sandbox every helper runs under, as for the runtime (§ transcription). |

A worker reads its helper commands from its own environment and never from the dispatcher: a job says what to convert, never what to run.
