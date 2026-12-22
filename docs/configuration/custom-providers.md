# 6c. Config-driven providers — add a 3rd-party or self-hosted provider

[All configuration pages](../CONFIGURATION.md)

The built-in providers (anthropic / openai / gemini / deepseek / ollama / ollama-local) need no declaration — they ship as an embedded default layer prepended to every config. To add a **3rd-party or self-hosted** provider (vLLM, groq, together, a second Ollama), declare it in a top-level `providers:` map; the id then becomes a valid `provider:` everywhere the [routing patterns](model-routing.md) use one — a `models:` alias, a tier candidate, a `provider_priority` entry, an agent pin.

```yaml
# loomcycle.yaml
providers:
  my-vllm:                    # the id you reference in provider:
    driver: openai            # the wire family it speaks (see below)
    base_url: http://vllm.local:8000/v1
    api_key_env: MY_VLLM_KEY  # env-var NAME; OMIT for a keyless endpoint
    max_concurrent: 4         # optional per-provider concurrency cap

models:
  qwen-big: { provider: my-vllm, model: qwen2.5-72b }
tiers:
  high: [qwen-big]            # my-vllm now serves the high tier
```

- **`driver`** picks the compiled-in wire family: `openai` (OpenAI-compatible — groq / together / most self-hosted), `anthropic`, `gemini`, `deepseek`, `ollama`, and the dedicated local drivers **`vllm`** and **`llamacpp`** (both OpenAI-compatible under the hood, with a distinct id so cost rollups + logs read cleanly — default endpoints `http://localhost:8000/v1` and `http://localhost:8080/v1`; keys via `VLLM_API_KEY` / `LLAMACPP_API_KEY` if secured). A typo lists the compiled-in set at `loomcycle validate`.
- **Keyless** endpoints omit `api_key_env` — declaring the provider *is* the opt-in.
- **A vendor's key goes only to that vendor.** On the `openai`, `anthropic`, `gemini`, `deepseek` and `ollama` drivers, a provider that names no `api_key_env` is keyed by the vendor's key name (`OPENAI_API_KEY`, …: a tenant's own stored credential of that name) only while its `base_url` is unset or the vendor's own API host (`api.openai.com`, `api.anthropic.com`, `generativelanguage.googleapis.com`, `api.deepseek.com`, `ollama.com`; scheme, host and port must match, the path does not count). At any other host it gets no key name: no tenant credential is looked up and the call carries no key. A proxy or gateway that needs the vendor key (Azure, an OpenAI-compatible gateway, a regional host) names it: `api_key_env: OPENAI_API_KEY`. The built-in ids (`openai`, …) already name theirs, so re-pointing one keeps its key. `vllm` and `llamacpp` keep `VLLM_API_KEY` / `LLAMACPP_API_KEY`, which are those servers' own.
- Operator entries **deep-merge over** the built-ins, so you can also override a built-in (re-point `ollama-local`'s `base_url`, add a `max_concurrent`) without restating it. `LOOMCYCLE_NO_DEFAULT_PROVIDERS=1` drops the built-ins and declares only your own.
- **Per-provider stream timeouts in YAML** — `options: { header_timeout_ms: 600000, idle_timeout_ms: 600000 }` on any `providers:` entry tunes that provider's first-token and idle windows (a slow local backend's cold model load can exceed the global 60s/90s default). The timeouts are set here only; the `LOOMCYCLE_OLLAMA_LOCAL_*_TIMEOUT_MS` and `LOOMCYCLE_PROVIDER_*_TIMEOUT_MS` variables are no longer read. One still set to a positive number other than the default (raised or lowered) stops the boot until the option is in the yaml: on `ollama-local` for the local pair, and for the global pair on every declared provider that is registered (its key variable is set, or it names none) other than `ollama-local`, `code-js` and the mock provider; the refusal lists the provider ids that lack it. The `anthropic-oauth-dev` provider has no options and always waits 60 s and 90 s.
- **Advertise a local model's window.** vLLM (`--max-model-len`) and llama.cpp (`-c`) fix the context window at server launch — there is no per-request `num_ctx` for them. Set `capabilities: { max_context_tokens: <window> }` on the provider entry so loomcycle's compaction budget, the context gauge, and `Context op=self` match the served window (otherwise it advertises the openai default and can over-claim → truncation). The **`local` preset** (`LOOMCYCLE_PRESETS=base,local`) ships `vllm-local` / `llamacpp-local` templates carrying exactly these settings, commented out, to copy into your own config (`providers:` line included) — `loomcycle presets show local`.

**Per-provider concurrency (`max_concurrent`)** caps the model **calls** in flight to one provider, not its runs: a slot is taken just before a call and given back when the response ends, so nothing is held while a run executes a tool, awaits a sub-agent or waits for its operator. Calls over the cap queue inside loomcycle and never time out, and every call is counted — sub-agents, interactive runs, compaction, the LLM gateway. Its point is a **local model on one GPU**: with `ollama-local: { driver: ollama, max_concurrent: 2 }` the host computes two requests at a time and the agents waiting take turns call by call. Leave cloud providers uncapped.

`max_concurrent` is shorthand for the **chat lane**. A provider can cap each kind of model separately and shape the queue:

```yaml
providers:
  ollama-local:
    driver: ollama
    max_models_in_flight: 1          # different models computing at once (0 = unlimited)
    model_switch_max_wait_ms: 30000  # how long a waiting model can be held off (default)
    lanes:
      chat:     { max_concurrent: 4, quantum_calls: 4, affinity_hold_ms: 5000 }
      decision: { max_concurrent: 2 }
      embedder: { max_concurrent: 2, background_share: 0.25 }
```

- **`affinity_hold_ms`** is the lease: a slot stays reserved that long for the **run** that just used it, so its next call lands on a warm prompt cache. The lease is the run's — it ends when the run does, or when the run stays away longer than the hold. `0` (default) = no reservation.
- **`quantum_calls`** is how many consecutive calls a run may make on its reserved slot while others wait (`0` = unlimited).
- **`background_share`** is the least share of a lane's turns given to background work while live runs also wait (`0` = live runs first).
- **`model_caps`** caps the calls in flight of one model inside a lane — `model_caps: { qwen3.6:latest: 1, ornith-1.5:35b: 1 }` beside `max_concurrent: 4` — for a host that runs some models one request at a time whatever its own parallelism says (on Ollama 0.40.3: the qwen35moe / qwen35 models) next to models that run several. A call to a model at its cap waits in loomcycle's queue rather than inside the host, and calls to other models take the free slots. Keys are model names or `models:` aliases of the provider and cover every context size of the model; each cap is `>= 1` and at most the lane's `max_concurrent` ([details](../PROVIDERS.md#lanes-a-queue-per-kind-of-model)).
- **Every model call takes a lane**: a run's calls, the listwise reranker and the unit generator the `chat` lane; the `decision:` block and a `kind: decision` reranker the `decision` lane; the embedder the `embedder` lane; a generated picture ([§9r](generated-media.md#9r-generated-media-media)) the `image_generator` lane and a generated sound the `audio_generator` lane. Consolidation passes and the operator-run sweeps (re-index, backfill, re-embed, derived units, image descriptions) queue as background work ([details](../PROVIDERS.md#lanes-a-queue-per-kind-of-model)).
- **`decision.max_concurrent` and `memory.reranker.max_concurrent` are removed.** A config that still sets either fails to load and names the lane that replaces it. Their built-in bound stays as a floor: while a provider has no lane for them, decisions to it and reranks are each held to 4 in flight. A lane you configure (`max_concurrent` / `lanes` on that provider) replaces the floor, higher or lower.
- **`max_models_in_flight`** stops several models computing at once on a host that cannot take it. For Ollama a model at two different `num_ctx` sizes counts as two. **`models_in_flight_exempt_kinds: [embedder]`** leaves embeddings out of that count, so they do not wait for the chat model; their lane still caps them.
- **`concurrency.provider_queue_depth`** (default: the global `max_queue_depth`) bounds only requests sent directly, outside any run — the LLM gateway (including the OpenAI-compatible routes), `POST /v1/embeddings`, `POST /v1/_decide` and the image-describe route — which are refused (`provider_concurrency_exhausted`; HTTP 429 on the gateway and `/v1/embeddings`) once that many calls wait on the provider. A run's calls always wait.

Full field reference (dialect, `options`, capability overrides) + the concurrency internals: [`docs/PROVIDERS.md`](../PROVIDERS.md#config-driven-providers-providers-map).

---
