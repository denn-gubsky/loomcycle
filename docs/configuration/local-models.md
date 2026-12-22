# Local models (Ollama)

[All configuration pages](../CONFIGURATION.md)

## 6b. Local models (Ollama) — configuring + slow-model advice

Local models change the economics. A frontier cloud model prefills a 100k-token context in about a second; a single consumer GPU can take minutes. The knobs below exist because of that. For a ready-to-run config, see [`loomcycle.local-interactive.example.yaml`](../../loomcycle.local-interactive.example.yaml).

### Two Ollama providers

| Provider id | What it is | Auth | Set |
|---|---|---|---|
| `ollama-local` | Ollama on your workstation / LAN / Tailscale host | none | `OLLAMA_BASE_URL=http://<host>:11434` |
| `ollama` | Hosted Ollama cloud (ollama.com) — for models too big to run locally | Bearer | `OLLAMA_API_KEY` |

`OLLAMA_BASE_URL` is the **host**, not a model — the model comes from a `models:` alias (`local-coder: { provider: ollama-local, model: qwen3-coder-next }`). Name your aliases to match what `ollama list` shows on that host.

### The context window (`num_ctx`) — the knob that bites

`LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` controls the window for **all** `ollama-local` models (`providers.ollama.options.num_ctx` in the yaml does the same for the hosted `ollama` provider, and `providers.ollama-local.options.num_ctx` sets the local window when the variable is unset; set in both, the variable wins and boot reports the difference). It is sent as `options.num_ctx`, so it both **caps the window the model loads** and **is what the UI context gauge reports**.

- **Set** → that value is forced for every local model and reported verbatim. Ollama's `/api/ps` is not consulted at all, so this is also the way to override a window you don't want.
- **Unset** → the driver asks Ollama what the model is currently loaded with (`/api/ps`) and **sends that back** as `options.num_ctx`, so the window it reports is the window it requested. Echoing the loaded window is a no-op for a model already running at that size.
- **Unset and the window is unknowable** (model not in VRAM yet, a different model resident, an Ollama too old to report it) → `num_ctx` is omitted, exactly as before, so Ollama still applies the model's Modelfile `num_ctx`; the gauge reports Ollama's documented **4096** default as a floor. One turn later `/api/ps` knows the real window and the case above takes over.

**Per agent — `max_context_tokens`.** The env/provider `num_ctx` above is one window for *every* agent on the registration. Setting `max_context_tokens` on an agent def overrides it for **that agent only** — it is sent as `options.num_ctx` for that agent's runs, winning over both `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` and any `providers.<id>.options.num_ctx`. So a fetch-heavy `researcher` can hold 128K while `chat` stays at 16K on the same host without a second provider registration:

```yaml
agents:
  researcher: { model: qwen3.6-local, max_context_tokens: 131072 }
  chat/local: { model: local-medium }   # unset → env/provider window
```

On a **cloud** model the window is fixed by the model, so there `max_context_tokens` cannot enlarge it — it instead caps the agent's *effective* window (a compaction budget the gauge + `autocompact_at_pct` use), clamped to the model's maximum (it can only lower). It is distinct from `max_tokens` (the OUTPUT cap). Caveat: a bigger window costs KV-cache memory, and Ollama keeps a separate resident copy per `(model, num_ctx)`, so mixing windows for one model on one host means duplicate residency.

**Per run.** The same knob is also a per-run override: `max_context_tokens` on `POST /v1/runs` (and on a continuation's `POST /v1/sessions/{id}/messages`), on the gRPC `RunRequest`/`ContinueRequest`, on the MCP `spawn_run`, and on the `@loomcycle/client` (`maxContextTokens`) + Python (`max_context_tokens`) adapters. A per-run value `> 0` wins over the agent's own `max_context_tokens`; `0`/omitted inherits the agent's (which itself falls through to the provider/driver default). It mirrors the per-run `sampling`/`compaction` overrides exactly. Sub-agent spawns and resumed runs deliberately use the agent-def value only (a per-run override is not inherited by children, nor snapshotted). An agent can read the resolved cap for its own run via `Context op=self` (`max_context_tokens`); the *effective* window after the first turn also shows up there as `context.max_tokens`.

> **What changed (and why you may see a different number).** Before this, an unset `NUM_CTX` meant loomcycle *advertised* the `/api/ps` window while sending **no `num_ctx` at all** — it reported a window the request never asked for. That matters beyond the gauge: `autocompact_at_pct` is a percentage **of the advertised window**, so an over-claim both let Ollama truncate the prompt (it drops the overflow silently — no error, just a model answering from a partial view) and kept compaction from firing. The two numbers are now one number.

**When a prompt doesn't fit**, the server log now says so, once per call:

```
ollama: prompt ~7104 tokens exceeds the 4096-token context window (assumed) for model "glm-4.7-flash" on ollama-local — Ollama silently truncates the overflow; raise the window with LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX
```

The size is an estimate (bytes/4) and gates nothing. `(assumed)` means the window is the 4096 floor above, `(loaded)` that it came from `/api/ps`, `(pinned)` that you set it via env/provider, `(request)` that an agent's `max_context_tokens` set it. Watch for this after a model pull or a restart: a truncated prompt otherwise looks like a model that has simply gone stupid.

Pick a value **every** local model you use can handle (it's global), e.g. `131072`. Too low starves long sessions; too high blows up prefill time and VRAM on a slow GPU. ~128K is a sane middle for a 24GB+ card. A model's *training* context (e.g. 256K) is an upper bound, not what you must load — load only what your GPU can prefill in reasonable time.

> **Symptom:** the gauge shows a small window (e.g. 32K) you didn't expect. Almost always `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` is pinned low in the launch env — it's global and overrides the Modelfile. A model also stays resident at whatever window it was first loaded with until it unloads/reloads, so a stale low-context load can linger until the next fresh load. A gauge reading exactly **4096** with nothing pinned is the third case above — Ollama couldn't tell us the window, so that is the floor being reported, not a measurement; it resolves itself once the model is loaded.

### Slow models — timeouts + heartbeat

A big prefill can take a long time before the first token. Two budgets, set under `providers.ollama-local.options` in the yaml (defaults 600000 ms each; raise for very large contexts on slow hardware):

- `header_timeout_ms` — **time to first byte** (the prefill). Exceeding it surfaces as `net/http: timeout awaiting response headers`.
- `idle_timeout_ms` — max gap **between** streamed tokens.

```yaml
providers:
  ollama-local:
    options:
      header_timeout_ms: 900000
      idle_timeout_ms: 900000
      num_gpu: 99        # layers offloaded to the GPU, where Ollama's detection falls back to CPU
```

Every other provider takes the same two options, with defaults 60000 and 90000. Neither timeout can be disabled, and a value that is not a positive number leaves the default.

A slow-but-alive call no longer trips the stale-run sweeper: the loop pulses the run heartbeat throughout a model call, so a long prefill won't be reaped as `heartbeat_timeout`. The HTTP timeouts above remain the authority on a genuinely stuck call.

### Measured model speed (`timeout_scaling`)

How slow is a local model, really? Every wall-clock budget that wraps model work is sized for a fast hosted model, and guessing a local model's speed is how those budgets end up cutting healthy work. So loomcycle measures it: every model call is timed (wall time, time to first token, and — on Ollama — the server's own load / prompt-eval / generation durations), and per **(provider, model)** it keeps a **slowdown** against a reference machine:

```
T_ref    = ttft_ms/1000 + uncached_input / prefill_tps + output / decode_tps
slowdown = (wall − model load − queue wait) / T_ref        # 1 = reference speed
```

On a decode-heavy call the slowdown is just `decode_tps / your model's tok/s`; on a prefill-heavy one (an extractor reading a long transcript) it carries the prefill cost too. Samples are smoothed like a TCP round-trip time, in log space, and clipped to the model's cap; a cold model load and time spent queued behind other calls are recorded but not counted as slowness. On Ollama the queue time is the wall time outside the server's own load / prompt-eval / generation phases, so a call that waited inside Ollama for the runner (two concurrent calls to one model are served one after the other) has the wait counted as queue, not as work. The **multiplier** it implies is `clamp(exp(mean + deviation), 1, cap)` — exactly 1 for a model at or above the reference. The cap is `max_multiplier`, or the model's own `max_multiplier` under `models:` when you set one. Until a model has `min_samples` calls, the multiplier comes from your `decode_tps` / `multiplier` override for it, else the provider's other measured models, else `local_prior` for a local provider (1 for a hosted one).

Each model is tracked under its **concrete** name: a call reported under a `models:` alias (say `local-medium: { provider: ollama-local, model: qwen3.6:latest }`) counts toward the model the alias names (`qwen3.6:latest`), which is what the routing view lists. A `model_pattern` alias is left as reported, since the model it names depends on the live catalog.

**This version only measures.** The slowdown and the would-be multiplier show on `GET /v1/_routing` (a `throughput` block per candidate; the queue-time median is admin-only), on `/metrics` (`loomcycle_model_slowdown`, `loomcycle_model_timeout_multiplier`, `loomcycle_model_decode_tps`, `loomcycle_model_throughput_samples`), and in `Context op=self` (`timeouts`). **No timeout changes.** The estimate lives in memory per replica and is re-seeded at boot from the per-call timing now recorded on the usage ledger (`token_usage.duration_ms` and friends; the latest 200 calls per model from the last 7 days).

```yaml
timeout_scaling:
  mode: measure            # measure (default) | off. `on` is refused: scaling is not available yet.
  reference:
    decode_tps: 100        # output tokens/s that count as slowdown 1
    prefill_tps: 2000      # prompt tokens/s
    ttft_ms: 1000          # fixed first-token cost
  max_multiplier: 8        # ceiling; also clips each sample
  min_samples: 5           # a model's own estimate is used from this many calls
  local_prior: 4           # assumed multiplier for a local provider before that
  models:                  # per model, keyed provider/model or by a `models:` alias
    ollama-local/qwen3.6:latest: { decode_tps: 20 }   # → ×5 until measured
    local-medium: { multiplier: 6 }                   # a `models:` alias works too
    ollama-local/qwen3.8:latest: { max_multiplier: 24 } # its own cap, always
```

A model's `decode_tps` / `multiplier` (at most one) is a starting estimate, used only until the model has `min_samples` calls. Its `max_multiplier` is a **bound**, not an estimate: it replaces the global cap for that model at every sample count — both the clip on each sample and the clamp on the multiplier — so a model you know runs ~20× slower than the reference (a few tokens/s on a small box) can be measured as 20× instead of saturating at the global 8. It must be between 1 and 100, the same ceiling as the global `max_multiplier`, so every scaled budget stays bounded; a `multiplier` beside it must not exceed it. The routing view's `throughput` block and `Context op=self` `timeouts` report the cap in effect as `max_multiplier`. (When timeouts are scaled in a later version, the per-purpose clamps — e.g. a tighter one for scheduler fires — still apply on top of this cap.)

The block is the only source: the `LOOMCYCLE_TIMEOUT_SCALING*` variables that used to override it are no longer read. One still set is reported at boot, and stops the boot when it is set to something other than the default (`off`, a reference speed other than `100`, a multiplier other than `8`) while the yaml does not name its key. A change to the block needs a restart (a reload reports it `restart_required`).

## Interactive local agents

For a terminal you steer turn-by-turn:

- `unbounded_iterations: true` — an interactive run is operator-driven and Cancel-bounded; don't let the 16-iteration runaway guard end a live session (each steer + each end_turn park burns an iteration).
- add `Interruption` to the agent's `tools` — lets the operator answer the agent's questions inline. Listing the tool enables it; the older separate `interruption: { enabled: true }` flag is no longer required (`kinds` / `max_pending` remain optional policy under `interruption:`).
- `max_tokens: 8192` — the local default (4096) truncates large output.
- `suggestions: { enabled: true }` — optional: offers the operator's likely next message at each park, for one extra model call. See [Suggested next message](suggested-next-message.md#suggested-next-message).

All of this is wired together in [`loomcycle.local-interactive.example.yaml`](../../loomcycle.local-interactive.example.yaml), except `suggestions`, which you add yourself.

---
