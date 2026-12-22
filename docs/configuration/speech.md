# 9i. Speech — text-to-speech

[All configuration pages](../CONFIGURATION.md)

> **Speaks through the gateway.** `POST /v1/audio/speech` reads text aloud outside a run, for a chat client's read-aloud button; `docs/SPEECH.md` covers the route, its gate and the client methods. An agent's `File op=speak` arrives in a later release.

The `speech:` block names the engine that turns text into audio, which model and voice speak each language, the output format and what a run may spend. Absent, speech is off.

```yaml
providers:
  speech-local:               # any server with the OpenAI /v1/audio/speech shape (speaches, ptts, Kokoro-FastAPI, Ollama, OpenAI)
    driver: openai
    base_url: http://speaches:8000/v1   # includes /v1
  phonon-local:
    driver: openai
    base_url: http://ptts:8880/v1
models:
  tts-uk: { provider: speech-local, model: speaches-ai/piper-uk_UA-ukrainian_tts-medium, kind: synthesizer }
  phonon: { provider: phonon-local, model: phonon, kind: synthesizer, license: commercial }

speech:
  engine: openai-speech       # required: openai-speech | off
  default_language: uk        # required for openai-speech; one code, and it must have a voices entry
  voices:                     # language → model + voice; the only list a model may choose from
    uk: { model: tts-uk, voice: ukrainian_tts }
    en: { model: phonon, voice: Hadley, alternates: [Zoey, Easton, Freya] }
  format: ogg                 # ogg (Opus) | mp3 | wav — default ogg when encode is set, else wav
  encode: { command: "ffmpeg -nostdin -loglevel error -i {in} -c:a libopus -b:a 32k {out}" }   # needed for ogg and mp3; must contain {in} and {out}
  max_chars_per_call: 4000    # default 4000; at most 4096, what one speech request accepts
  max_chars_per_run: 100000   # default 100000
  max_seconds_per_run: 3600   # default 3600
  timeout_s: 600              # default 600; one engine request and one encode
```

- A voice's `model` must be a `models:` alias tagged `kind: synthesizer` that names its `provider` and a `model` (not a `model_pattern`), on a provider using the `openai` driver. `voice` is the engine's own voice id (speaches and ptts list them at `GET /v1/audio/voices`; Ollama with `ollama show <model>`); it is not checked against the engine at load. `alternates` are the other voices a caller may pick for that language.
- Voices are per language because no single self-hosted model speaks every language well; the keys are language codes from the same list as `transcription:` (`uk`, `en`, `fr`, …).
- The runtime asks every engine for WAV and joins the pieces itself, so `wav` needs nothing. `ogg` and `mp3` go through `encode`, which runs without a shell with a scrubbed env like the transcription helpers; `format: ogg` or `mp3` without `encode` **fails config load** naming `speech.encode` — it is never silently written as WAV.
- **One encoder, one encoded format.** There is one `encode` command, and it may fix its codec (the example forces `libopus`), so the runtime offers `wav` plus `format` and nothing else: a request for the other encoded format is refused naming `speech.encode`, never re-encoded behind your back.
- `loomcycle validate` fails on an unknown key (in the block, a voice entry or `encode`), a missing `engine`, `openai-speech` with no voices or no `default_language` (or one with no voices entry), an unknown language code, the same language twice, a voice model of another kind or untagged, with no provider, a pattern, or off the `openai` driver, an empty voice id or one with spaces at its ends or control characters, a repeated alternate, an unknown `format`, an `encode` command without `{in}` and `{out}`, a negative number, `max_chars_per_call` above 4096 or above `max_chars_per_run`.
- **Licences.** A `models:` alias may carry `license: commercial` or `license: noncommercial` (anything else fails load). Nothing refuses a noncommercial model; a speech voice using one adds a load warning naming it, and the Settings panel will show it. The Phonon 40m voices and its multilingual model are CC BY-NC: keep them off a hosted, paid deployment.
- **Pricing.** A speech engine priced per character uses `pricing.models."<provider>/<model>": { per_million_chars: 15 }` (OpenAI `tts-1`); one priced by output time uses `per_minute`, as speech-to-text does. A self-hosted engine is free unless you set a price. A pair absent from the table is unpriced, which is not the same as free.
- **Outside a run.** `POST /v1/audio/speech` reads this block as it is: one request may carry `max_chars_per_run` characters and `max_seconds_per_run` of estimated audio, and engine requests wait in a server-wide queue of `LOOMCYCLE_AUDIO_MAX_INFLIGHT` (default 2). The per-agent block below does not apply to it.

**Per agent.** An agent can switch speech off for itself and lower the per-run character cap:

```yaml
agents:
  briefer:
    speech:
      enabled: true            # default true when the operator configured an engine; false switches it off
      max_chars_per_run: 20000 # at most speech.max_chars_per_run
```

- A cap above the operator's is **refused** at config load and at AgentDef create/fork, naming both values. At run time the lower of the two applies, so an operator who lowers the cap later still binds stored agents.
- With no engine configured, the agent's setting is accepted and has no effect.
- The block is set in yaml or the AgentDef overlay, merges per field on a fork, and is part of the agent's content hash (an agent without it hashes as before). A run cannot override it.

---
