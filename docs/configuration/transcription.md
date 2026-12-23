# 9h. Transcription — OCR and speech-to-text

[All configuration pages](../CONFIGURATION.md)

> **OCR and speech-to-text both run.** OCR on `File op=extract`, speech-to-text on `File op=transcribe` (and `extract` on a recording); see the `File` tool in `docs/TOOLS.md`. The `command`, `http` and `gemini-audio` engines arrive in a later release.

Scans, photos of documents and recordings carry no text an extractor can read. The `transcription:` block names the engines that turn them into text, and what a run may spend. Absent, both engines are off.

```yaml
providers:
  whisper-local:              # any server with the OpenAI /v1/audio/transcriptions shape
    driver: openai
    base_url: http://speaches:8000/v1   # includes /v1
models:
  whisper: { provider: whisper-local, model: <the model id your server serves>, kind: transcriber }

transcription:
  ocr:
    engine: vision            # required: vision | off
    tier: middle              # default middle; resolved like the describe-images pass
    model: ""                 # optional models: alias (kind: chat); pins the model, tier is then ignored
    language: uk+ru           # default uk+ru; up to three codes joined by +
    max_pages_per_call: 100   # default 100 (never above max_pages_per_run)
    max_pages_per_run: 300    # default 300
    ocr_min_chars_per_page: 40   # default 40; below this a page counts as a scan
    max_tokens_per_page: 2000    # default 2000
    rasterize: { command: "pdftoppm -r 150 -png {in} {out_prefix}" }   # optional; must contain {in}
    prompt_template: ""       # optional; replaces the built-in OCR instruction (operator-only)
  stt:
    engine: openai-audio      # required: openai-audio | off
    provider: whisper-local   # required for openai-audio: a provider on the openai driver
    model: whisper            # required for openai-audio: an alias tagged kind: transcriber, naming a model
    language: uk              # default uk (or the first of languages); exactly one code
    languages: [uk, ru, en]   # optional; the only languages a request may name, language among them
    vocabulary: ""            # optional names and terms; folded to one line, at most 400 characters
    diarize: auto             # auto | on | off, default auto
    max_minutes_per_call: 120 # default 120 (never above max_minutes_per_run)
    max_minutes_per_run: 300  # default 300
    chunk_minutes: 10         # default 10 (never above max_minutes_per_call)
    chunk_overlap_seconds: 2  # default 2; 0 means the default
    timeout_s: 1800           # default 1800; one engine request and one conversion
    accepts: [audio/wav]      # optional; the types the engine reads whole (default: OpenAI's list); WAV is always read
    media: { command: "ffmpeg -nostdin -loglevel error -i {in} -ac 1 -ar 16000 -f wav {out}" }   # optional; must contain {in} and {out}
```

- `loomcycle validate` fails on an unknown key, a missing `engine`, a negative number, a per-call cap above its per-run cap, an unknown language code, an empty or repeating `languages` list or a `language` not on it, an OCR `model` that is not a chat alias, an STT `provider` not on the `openai` driver, an STT `model` not tagged `kind: transcriber` (or served by another provider, or given as a `model_pattern`), an OCR helper command without `{in}`, and a `media` command without `{in}` and `{out}`.
- `command` and `http` (both engines) and `gemini-audio` (STT) are refused as not available yet.
- Whether the OCR model can read images is checked when the engine is built, not at load.
- **Speech-to-text, how a recording is sent.** A PCM WAV is cut by the runtime into `chunk_minutes` pieces under 25 MB each, every piece after the first reaching `chunk_overlap_seconds` back; the overlap's repeat is removed. With `media.command` every other format is converted to a mono 16 kHz WAV first (the converter runs without a shell, scrubbed env, on a copy in a scratch folder of the inbox), then cut. Without it, a file goes whole only if the engine reads its format (OpenAI's list: wav, mp3, mp4/m4a, ogg, flac, webm; or `accepts` when set), it is under 25 MB and within `max_minutes_per_call`; otherwise the call is refused naming `transcription.stt.media.command` — never truncated.
- **An engine that reads only WAV.** Ollama's `/v1/audio/transcriptions` (Qwen3-ASR, Gemma) reads WAV and nothing else. Set `accepts: [audio/wav]` so `GET /v1/_speech` does not offer webm and a browser recording is converted first (with `media.command`) or refused with 415, not sent and answered 502.
- **Engines without timestamps.** A model that answers with plain text (Qwen3-ASR, `gpt-4o-transcribe`) gives the runtime nothing to place the overlap by, so the overlap between pieces is removed by text: the longest run of two or more words that ends one piece and starts the next is kept once. Qwen3-ASR's `language <Name><asr_text>` header is removed from each piece; `language None` with nothing after it is no speech, and the name fills the response's `language` when the request named none.
- **Minutes.** A WAV is measured from its samples (a header whose byte rate disagrees with its sample format is refused). Anything else counts at least its size at 8 kbit/s and at least its header's claim, so a header can only over-count; the counter and the ledger are then reconciled to the duration the engine reports. Minutes are reserved on the run and the run tree before the first request and given back for pieces never sent.
- **A CPU-only whisper host.** The audio request uses a client with no response-header timeout, bounded by `timeout_s` (default 30 minutes); a 10-minute piece can take several minutes on CPU. A `large-v3-turbo` model (int8) is the CPU choice, `large-v3` with a GPU; the model id is whatever the whisper server lists. In containers, the converter and the PDF renderer run in conversion workers from the `denngubsky/loomcycle-worker:<version>` image (the same binary on Debian slim with `ffmpeg` and `poppler-utils`, amd64 and arm64; [WORKERS.md](../WORKERS.md)). The runtime image itself stays distroless; `loomcycle-media` is retired.
- **The helper commands run as the loomcycle user.** `transcription.ocr.rasterize`, `transcription.stt.media` and `speech.encode` start without a shell, in a scratch folder, with a scrubbed environment and a timeout, but they parse untrusted files and can read whatever the loomcycle process can. To confine them, set `LOOMCYCLE_HELPER_WRAPPER` to a command that runs its arguments in a sandbox. Every helper starts in its own job folder (its working directory), and its `{in}`, `{out}` and `{dir}` paths are all inside that folder, so a sandbox needs only that one folder writable: not the inbox root, not other jobs' folders, not `TMPDIR`. Because the wrapper is split into words with no shell, put the sandbox in a small script that binds its own working directory. Example `/usr/local/bin/loomcycle-helper-sandbox` (Linux, bubblewrap, mode 0755; `LOOMCYCLE_HELPER_WRAPPER=/usr/local/bin/loomcycle-helper-sandbox`):

  ```sh
  #!/bin/sh
  # Runs in the job's scratch folder: bind only that folder, hide the rest.
  exec bwrap --ro-bind /usr /usr --ro-bind-try /bin /bin --ro-bind-try /lib /lib --ro-bind-try /lib64 /lib64 \
    --ro-bind-try /etc/fonts /etc/fonts --proc /proc --dev /dev --tmpfs /tmp \
    --bind "$PWD" "$PWD" --chdir "$PWD" --unshare-all --die-with-parent --new-session -- "$@"
  ```

  The host's `/tmp`, home directories, the loomcycle data directory and the other tenants' inboxes are not visible, and the network is off. With the root read-only and nothing bound writable, every conversion fails at `{out}`. (This example is not exercised by the test suite; try it with your helpers before relying on it.) The wrapper is split into words by the same rules as a helper command (quotes, no shell, no placeholders), loaded and checked at startup, and every helper then runs as `<wrapper words> <helper program, by its resolved path> <helper arguments>`, each one its own argument. The wrapper must exist on the host; a missing one fails the helper call, naming it. An `ffmpeg` command always gets `-nostdin` and, before each `-i`, `-protocol_whitelist file,pipe`, so a recording that is really a playlist or a concat list cannot fetch a URL or open another protocol; an option already in the template is kept as written. Local files a demuxer opens (an HLS playlist naming a file segment) are still within ffmpeg's own extension checks only; the wrapper is what limits them.
- Speech-to-text is priced per minute of audio: `pricing.models."<provider>/<model>": { per_minute: 0.006 }`, billed by the second, plus token prices for a model that reports tokens (e.g. `gpt-4o-transcribe`).

**Per agent.** An agent opts in to OCR, may lower the caps, and may name its own OCR model:

```yaml
agents:
  doc-reader:
    transcription:
      ocr: auto                # auto | always | never — default never (OCR is billed per page)
      ocr_model: local-vision  # optional models: alias (kind: chat): this agent's OCR model
      stt: on                  # on | off — default on when the operator configured an engine
      max_pages_per_run: 50    # at most transcription.ocr.max_pages_per_run
      max_minutes_per_run: 60  # at most transcription.stt.max_minutes_per_run
```

- A cap above the operator's is **refused** at config load and at AgentDef create/fork, naming both values. At run time the lower of the two applies, so an operator who lowers a cap later still binds stored agents.
- `ocr_model` (RFC GV D9) must be a `models:` alias of kind chat, checked at config load and at AgentDef create/fork. The agent's OCR passes, dry runs included, use it before the operator's `transcription.ocr.model` or tier, so one agent can be held to a local model while the rest of the deployment reads scans elsewhere. A model that cannot read images is refused, naming the setting that chose it. If the alias stops resolving, the call is refused; it never falls back to the operator's model.
- With no engine configured, the agent's setting is accepted and has no effect.
- The block is set in yaml or the AgentDef overlay, merges per field on a fork, and is part of the agent's content hash. A run cannot override it.

**What a run reports.** Each OCR or speech-to-text pass a `File` tool call makes emits one `transcription` event: on the SSE stream, as a transcript row, on gRPC as `Event.transcription` (`TranscriptionInfo`), typed in the TS and Python clients (`AgentEvent.transcription`), and as one line in the Web UI's run views (`⟲ OCR scan.pdf · 12 pages · claude-haiku-5-5 · $0.04 · ok`). It carries the source `ref` and the `out` ref of the Markdown written, `purpose` (`ocr` | `stt`), `engine`, the `provider` and `model` called, `pages` or `seconds`, `input_tokens` and `output_tokens`, `cost` and `currency` (absent when the pair is unpriced, which is not the same as free), `status` (`ok`; `partial` when a cap or an engine error stopped it after some units, and what was written stays; `failed`), `dry_run` (an estimate: no engine was called and nothing was spent), `error` (why the pass failed or stopped early: set on `failed`, and on `partial` when a cap or an engine error stopped it; never a secret, a URL's query or the file's content) and the `run_id` whose tool call made it. Never the text. It is a record for the operator, not model input: a resumed run's conversation does not include it.

**What it costs.** OCR and speech-to-text calls land in the same usage ledger as chat calls, tagged with a `purpose` (`ocr` | `stt`; the full list is below). `GET /v1/_usage?group_by=purpose` returns one row per purpose; purpose combines with the other dimensions (`group_by=tenant,purpose`, `provider,model,purpose`, …), and the rolled-up archive keeps purposes apart, so older windows split too. Every row also carries `audio_seconds` — the audio its speech-to-text calls transcribed — and a row with none omits the key, so a chat-only report reads as before. The gRPC `UsageReport` RPC (`UsageAggregate.purpose` / `audio_seconds`), the TS `usageReport({ groupBy: ["purpose"] })` and Python `usage_report(group_by=["purpose"])` clients, and the Web UI Usage pages (below) all carry it. Allowed dimensions: `tenant,user,provider,model,source,purpose,tier,user_tier,agent,class,function_key`.

**Reports for charts.** `GET /v1/_usage` also takes:

- `bucket=hour|day|week|month` — split the window into UTC periods (weeks start on Monday); every row then carries `period`, its start. The archive keeps whole days, so `hour` is refused for a window that starts before `detail_since` (the oldest instant the per-call ledger still holds, returned on every report while the sweeper runs).
- `top=N` (at most 50) and `top_by=cost|tokens|calls` — keep the N largest values of the first `group_by` dimension over the whole window and fold the rest into rows marked `"other": true`, so a chart gets a handful of series and a remainder.
- A filter per dimension, by its own name: `model=a,b`, `tier=high`, `class=background`, `user=…`, and so on (values OR'd, dimensions AND'd). `tenant` is not a filter: it stays the admin's focus, and a tenant operator's report is confined to its own tenant whatever it filters on.
- `group_by=tier,user_tier,agent,class` — `class` is `foreground` or `background`, derived from the purpose; `agent` reads only the per-call detail, since the archive keeps no agent.
- `group_by=function_key` and `function_key=…` (RFC HZ) — the `parent_context.function_key` of the run each call was charged to: a run's own turns, its sub-agents' turns (they inherit the key) and the background calls charged to it (compaction and recap summaries, a tool's OCR or speech pass, a rerank, an embedding). A call charged to no run (a gateway call, an operator route's document job) has no key, and calls with no key form the row whose `function_key` is empty (the key is then absent from the row). The filter is an exact match, at most 256 bytes like the field; a comma separates values here, so a key containing one cannot be named in this query (the gRPC `filters` can). The archive keeps the key, so a key's figures reach past `detail_since`: `GET /v1/_usage?function_key=app:project:alpha&group_by=model` is one piece of work's spend by model. Who sees what is unchanged: a member still gets only its own rows, and a key never reaches past the caller's tenant. **The key is caller-set: it names a bucket and grants nothing, so anyone who may start a run may book spend under any key in their tenant; use a key that many runs share (a project, a feature), not one per run, which would keep the archive from folding days together.** Rows written before this version have no key.

Rows also carry `input_chars`, the characters text-to-speech and embedding calls sent. The gRPC `UsageReport` RPC (`bucket`, `top`, `top_by`, `filters`), the TS `usageReport({ bucket, top, topBy, filters })` and the Python `usage_report(bucket=…, top=…, top_by=…, filters=…)` take the same parameters.

**The Usage pages.** The Web UI's usage report (left menu, *cost & models → usage*) is a tab per report — overview, models, providers, tiers (model or user), users, tenants (admin) and background — each with headline figures, a donut of shares (the five largest and "other"), use over time per hour, day, week or month (lines or stacked bars, optionally against the previous period) and a ranked table. One filter bar sets the period (UTC), the step, the measure (cost, tokens, calls, audio minutes, characters) and the currency when a window holds more than one. Clicking a slice, a legend entry or a row adds a filter that narrows every tab; the whole state is in the URL, so a report can be linked, and any table exports as CSV. The Users and Tenants tabs show each one's month-to-date tokens against its budget (the soft limit as a tick, a straight-line projection to the month's end, and whether it is over the soft or at the hard limit); the Models tab shows how fast each model answered.

**How fast each model answered.** `GET /v1/_usage/speed` (same `from`, `to`, `tenant` and dimension filters as the report, and the same tenant scoping) returns, per provider and model, over its latest 500 timed calls in the window: `duration_p50_ms`, `duration_p95_ms`, `ttft_p50_ms` (time to the first token) and `output_tokens_per_s` (output tokens per second of decode). Timings are kept in the per-call detail only, so the window stops at `detail_since`.

**How much surface media a tenant stores.** `GET /v1/_usage/media` returns `{tenant_id, enabled, used_bytes, limit_bytes}`: the bytes of the pictures, clips and captions its FluidUI surfaces have pinned, those not yet cleaned up included, and the most they may take (`workspace.surface.media.max_tenant_mb`). A tenant operator reads its own tenant's, an admin the one named by `tenant` (the shared tenant without one); a member is refused. Both are what is in force: a changed config counts after a restart. The usage page's overview shows it to an operator, unless a filter narrows the report; an admin looking at every tenant sees the shared tenant's.

**What every usage row was for, and its tier.** Every model call the runtime makes on someone's behalf is a usage row, and its `purpose` says why. *Foreground* — what a person or caller asked a model for: `chat` (an agent's own turns) and `gateway` (a call through `/v1/_llm/chat` or `/v1/chat/completions`). *Background* — what the runtime asked a model for to serve it: `consolidation` (the turns of an `internal:` agent, i.e. memory consolidation), `rerank` (a Memory or Document search's rerank), `decision` (the Decision tool and `POST /v1/_decide`), `compaction` and `recap` (summaries), `image_generation`, `sound_generation` and `music_generation` (the `Media` tool), `unit_generation` and `image_description` (Document jobs), `embedding` (every embedder call: memory and document writes, search queries, re-embeds and `/v1/embeddings`), and `ocr`, `stt`, `tts`. Compaction and recap summaries, unit generation, image description and embeddings were not billed before this version; they now count against the token budgets like any call. An embedding row carries `input_chars` and the tokens when the provider reported them (OpenAI, Voyage, Ollama and Bedrock do; Gemini does not). It is priced by tokens from the model's `input` price, else by `per_million_chars`, else left unpriced rather than free. A summary is charged to its run (or, for a chat's recap, to the chat's tenant and user); a Document job started from an operator route to the tenant and user whose documents it worked on. Each row also records the run's **user tier** and, on an agent's own turns and gateway calls, the **model tier** it was resolved through (`pinned` for an agent or gateway request that names its model; empty on rows from before this version and on background calls, whose model the tier did not choose). The rolled-up archive keeps both tiers apart.

## DjVu books (`transcription.ocr.djvu`, RFC GV)

`File op=extract` reads a DjVu book's text layer, its outline and its metadata through DjVuLibre's programs, `djvutxt` and `djvused`. With OCR it also renders the pages that need it with `ddjvu`. Go reads only the file's container structure: the page count, which pages carry text, and whether the file is one the runtime will hand to a helper.

```yaml
transcription:
  ocr:
    djvu:
      text:      { command: "djvutxt --detail=page --page={pages} {in}" }               # {in}, {pages} (e.g. 1-3,7)
      inspect:   { command: "djvused -e {script} {in}" }                               # {in}, {script}: print-outline | print-meta
      rasterize: { command: "ddjvu -format=tiff -page={page} -size={size} {in} {out}" } # {in}, {page}, {size} (1568x1568), {out}
```

- **Where it runs.**
  - On a conversion worker the commands above are the defaults when the programs are on its `PATH`; the `loomcycle-worker` image carries `djvulibre-bin`. Such a worker carries the `djvu` label, plus `djvu_render` when `ddjvu` is there, and a DjVu extraction goes only to a worker that has the labels it needs. A worker's own `LOOMCYCLE_WORKER_DJVU_TEXT_COMMAND` / `_INSPECT_COMMAND` / `_RASTERIZE_COMMAND` replace them ([§9n](conversion-workers.md#9n-conversion-workers-conversion)).
  - In the server's own process DjVu is read only when this block sets `text`, and its pages are rendered only when it sets `rasterize` (RFC GV D8). The runtime writes no default here, because DjVuLibre is a C++ parser with a history of memory-safety bugs; a worker is the recommended place.
  - Without either, an extraction answers that this server cannot read DjVu.
- **Checks.** Each command is checked at load: its placeholders must be the ones above, and it runs without a shell under `LOOMCYCLE_HELPER_WRAPPER`. `{script}` is always one of the two fixed scripts, never text from a file or a caller. Every placeholder is filled with the runtime's own numbers and scratch paths.
- **What is refused before any helper runs.**
  - An indirect DjVu, whose pages are separate files.
  - A single page that includes another file (`INCL`, `NDIR`).
  - A bundle whose included component names a path (`/`, `\`, `:`, `..`, a control character).
  - Any top-level form other than one page or a bundle.

  DjVuLibre opens included files by name next to its input, so these are refused rather than handed over. The input is copied alone into a fresh scratch folder.
- **How it reads.**
  - The text helper is asked only for the pages that carry a text chunk, and only the ones `pages` names. It is asked in batches of 16, with 30 seconds and 1 MiB of output per page; a failed batch is retried page by page.
  - Each page is written as `## Page N`, after the outline's headings for that page.
  - A page with little or no text is listed in `low_yield_pages`, as a PDF's is.
  - Reading stops at the extraction's output cap.
  - The book's title, author, year and the rest come back as `metadata`.
- **OCR of DjVu pages (RFC GV P4).**
  - **Which pages:** with `ocr: auto` the pages below `ocr_min_chars_per_page` are rendered as the book is read; with `always`, every page read.
  - **Rendering:** each page is rendered with `rasterize` into a 1568 px box, the vision engine's image edge, as TIFF. Its size is checked from the header before a pixel is decoded, and it goes on as PNG, one page per OCR call.
  - **Budgets:** the run's and the run tree's page budgets are reserved before the extraction, and no more pages are rendered than were reserved. Bounds: 32 MiB per TIFF, 16 MiB per PNG, 128 MiB and 1,000 pages per extraction.
  - **Result:** the agent's own `transcription.ocr_model` applies. The pages read replace the thin text under `## Page N`, below the outline headings.
  - **Dry run:** renders nothing.
  - **The book itself is never sent to a model.**
  - **Without a renderer** (no worker with `djvu_render`, nothing configured in process): the text layer is still read, and the result says page OCR is not available here. A dry run reports `pages: 0` with a note.
- **Known limit.** Rendering happens inside the extraction's 60-second bound, so one call renders about the first few dozen pages: enough for a book's opening, not a whole scanned book. A run's page reservation is held for that time, so a sibling run in the same tree may meet the page cap meanwhile.
