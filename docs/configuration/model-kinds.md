# 9g. Model kinds and the `decision:` block

[All configuration pages](../CONFIGURATION.md)

**Model kinds.** A `models:` alias can declare what the model is for:

```yaml
models:
  local-medium:    { provider: ollama-local, model: qwen3.8 }                 # kind: chat (the default)
  local-embedding: { provider: ollama-local, model: bge-m3, kind: embedder }
  decide:          { provider: ollama-local, model: nimble, kind: decision }
```

| where an alias is used | kind it must have |
|---|---|
| an agent's `model:`, a tier candidate, the listwise memory reranker, the unit generator, `memory.classifier.chat` | `chat` |
| the `decision:` block, a memory reranker with `kind: decision`, `memory.classifier.decision` | `decision` |
| `memory.embedder.model` | `embedder` |
| `transcription.stt.model` ([§9h](transcription.md#9h-transcription--ocr-and-speech-to-text)) | `transcriber` — the tag is required here; an untagged alias is refused |
| `speech.voices.<language>.model` ([§9i](speech.md#9i-speech--text-to-speech)) | `synthesizer` — the tag is required here; an untagged alias is refused |
| `media.profiles.<name>.model` ([§9r](generated-media.md#9r-generated-media-media)) | `image_generator`, or `audio_generator` for `makes: sound` and `music` — the tag is required here; an untagged alias is refused |

- A tagged alias in the wrong place **fails config load**; the error names the alias, its kind and the place.
- An **untagged** alias used as a decision model or an embedder still loads, with a warning at boot and in `loomcycle validate` naming the alias and the tag to add. A later release will make this a failure, so tag them now.
- An untagged alias used as a chat model says nothing. A plain model name (not an alias) is never checked.
- `GET /v1/_models` reports a tagged alias's kind. The kind is never a routing input.

**The `decision:` block** lists the decision models a deployment may ask:

```yaml
decision:
  default: decide                 # required when the block is set
  models: [decide, decide-deep]   # optional; omitted = every alias tagged kind: decision, plus the default
  provider: ollama-local          # only for plain model names in the list
  timeout_ms: 30000               # default 30000; one call, not its wait for a slot
```

- The block has no cap of its own. How many decisions are in flight to a provider is that provider's decision lane: `providers.<id>.lanes.decision.max_concurrent`; with no lane set, a built-in floor holds them to 4 in flight. (`decision.max_concurrent` was removed; a config that sets it fails to load.)

- Config load fails on: a `model_pattern` alias, an undeclared provider, a provider with no decision support (only Ollama has it today), a plain model name with no `decision.provider`, an alias tagged another kind, or an unknown key in the block.
- With `models` omitted, every alias tagged `kind: decision` must be buildable, or load fails.
- No block means the capability is off. Changing the block needs a restart.
- The embedded `local` preset ([§9f](presets-and-bundles.md#9f-embedded-presets--bundles-rfc-aq)) ships a `local-decide` alias (`ollama-local` / `nimble`) and no block: add `decision: { default: local-decide }` to your own config to turn it on.
- An agent narrows its own list with `agents.<name>.decision: {default, models}`; it can only narrow.

**Seeing them at run time.** `GET /v1/_routing` and the Web UI's routing page show both kinds under "service models", beside the media profiles ([§9r](generated-media.md#9r-generated-media-media)):

- **The embedder**, with the alias `memory.embedder` names and what its calls have done since boot: `untried` (nothing embedded yet, so unknown), `ok` or `failing`, with counts. This is observed, not probed, because the embedder may call a host other than its provider's.
- **Each decision model**, with its provider's reachability and whether the provider lists the model. For Ollama, listed means pulled; a bare name also matches its `:latest` tag.
- Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a tenant sees only the decision models it can key.

See [`docs/DECISION-MODELS.md`](../DECISION-MODELS.md) for the request and answer formats, the four surfaces and billing.
