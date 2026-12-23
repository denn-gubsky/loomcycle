# 9r. Generated media (`media:`)

[All configuration pages](../CONFIGURATION.md)

The `media:` block names the models that make pictures, vector drawings, sounds and music for an agent's `Media` tool, under profile names you choose, and what may be spent on them. Absent, nothing is generated and the tool is offered to no agent. How to run an engine yourself, and what its licence asks, is in [MEDIA.md](../MEDIA.md).

```yaml
volumes:
  dynamic:                          # where the runtime keeps the files of each run
    path: /srv/loomcycle/dynamic    # a directory that exists and the runtime's user can write to
    mode: rw
    dynamic_root: true

providers:
  media-local:                      # any server with the OpenAI /v1/images shape
    driver: openai
    base_url: http://images:8080/v1 # includes /v1
    lanes:
      image_generator: { max_concurrent: 1 }
      audio_generator: { max_concurrent: 1 }

models:
  img-local: { provider: media-local, model: z-image-turbo, kind: image_generator, license: commercial }
  sfx-local: { provider: media-local, model: stable-audio-open-small, kind: audio_generator }   # license: once you have checked it

pricing:
  models:
    media-local/z-image-turbo: { per_piece: 0 }   # your own machine: free, and said so
    media-local/stable-audio-open-small: { per_minute: 0 }

media:
  defaults: { picture: draft }      # needed only when several profiles make the same thing
  profiles:
    draft:
      model: img-local
      makes: picture
      about: "Quick drafts on our own machine. No transparency."
      sizes: [1k]                   # 1k | 2k; the first is the default; omitted = [1k]
      transparent: false            # true states that the engine returns a real alpha channel
      references: 0                 # pictures a call may send along, 0 to 16; 0 refuses them
      terms: ""                     # your sentence about the licence, copied to the result
    effects:
      model: sfx-local
      makes: sound
      about: "Short sounds for an interface: taps, chimes, knocks."
      max_seconds: 10               # the longest one a call may ask for; default 10, at most 180
  max_pictures_per_run: 20          # default 20
  max_audio_seconds_per_run: 600    # default 600; seconds of sound and music asked for or made, whichever is more
  max_cost_per_run: 2.00            # default 2.00, in pricing.currency; 0 = no limit
  max_cost_per_tenant_month: 20.00  # default 20.00, a UTC calendar month; 0 = no limit
  timeout_s: 300                    # default 300; one call, not its wait for a slot
```

- **A `dynamic_root` volume is required.** Each file made is kept in the run's inbox, which the runtime makes under the one volume with `dynamic_root: true` ([the run inbox](run-inbox.md)). Without it the config loads with a warning and every call of the tool is refused with `no_run`.
- **A model sees only the profile's name, `about` and limits**, never a provider, a model or a host.
- **What a profile makes.** `makes: picture` works on the `openai` and `gemini` drivers, `makes: vector` (an SVG drawing) on `gemini` alone. `makes: sound` works on `openai`, and only with a `base_url`: OpenAI itself has no such route. `makes: music` works on `gemini`.
- **Vector drawings** come from `gemini-nano-banana-3`, the only model Google offers them on, which makes pictures too, so one alias and one price serve both: `icon: { model: img-google, makes: vector, about: "Icons and logos as SVG" }`. Such a profile takes no `sizes` and no `transparent`. The runtime keeps only its own rebuild of the drawing, from an allowlist of what draws, and tells the agent what it left out. Before a call it reserves about $0.07 at Google's list prices; two icons were measured at about $0.03 and $0.08. The drawing is text the model writes, billed at `output`, so a detailed one can cost several times what was reserved; the remaining variants of a call are not made once a per-run money limit is passed. A drawing counts toward `max_pictures_per_run`.
- **The length of a sound** is what its file says. One that says more than twice the seconds asked for, plus ten, is refused and billed as asked for. An answer must also fit in that length at 48 kHz, stereo, 32 bits, and in 48 MiB, which is 250 seconds at 16 bits. A larger one is dropped and logged as `answer_too_large`. A WAV of floating-point samples is kept as it came, and refused when its header leaves the sizes out.
- **Sounds** are asked for with `POST {base_url}/audio/generations` and the JSON body `{model, prompt, seconds, seed, response_format: "wav"}`; the answer is the file itself. xOllama serves this shape. The runtime trims and levels a WAV, which needs PCM samples of 8 to 32 bits; MP3 and Ogg are kept as they come. A sound is billed for the seconds the engine made, before the trim, at `per_minute` (a `per_piece` price works too), under the usage purpose `sound_generation`.
- **Music** comes from Google's Lyria models, through the Interactions API with the same key as chat: `score: { model: lyria, makes: music, about: "Background music", max_seconds: 180 }` on an alias `lyria: { provider: gemini, model: lyria-4, kind: audio_generator }`, priced `per_piece: 0.10` at Google's list price of December 2026. `max_seconds` is at most 300 and defaults to 180. The models take a length only as words and do not hold to it: 60 seconds asked for gave 58 to 60, and 106 when no length was named. Until the real length is known, 45 seconds are held for a piece, more when more was asked for, and `max_seconds` when no length was named. Then the real length counts toward `max_audio_seconds_per_run`, so one long piece can pass it; the next one is then not made. A piece that says it is over 360 seconds long is refused. The usage purpose is `music_generation`. Google marks every piece with an inaudible SynthID watermark. A blocked prompt is `generation_refused`.
- **The per-run limits bound the run and, as the same numbers, its whole tree of sub-agents.** A call is checked against them before anything is made, and variants of one call each count. In an interactive run each message of the person starts them anew.
- **The monthly limit** counts all generation of one tenant, whoever's key paid. When the month's total cannot be read, the call goes through and a warning is logged; the per-run limits still hold.
- **Prices.** While a money limit is in force, every profile's model needs an entry in `pricing.models`, in the table's default currency, or config load fails. `per_piece` is a price per file, `per_minute` one per minute of sound; an engine billed by tokens uses `input` / `output`, with `image_input` / `image_output` where picture tokens cost something else. For a model of your own write `per_piece: 0`.
- **A call whose answer is lost is counted at its estimate**, because it may have been billed. It is never repeated by the runtime.
- **Google's picture models** (`gemini-nano-banana-3`) are called through the Interactions API, with the same `GEMINI_API_KEY` as chat and with storing the exchange turned off. An alias is `{ provider: gemini, model: gemini-nano-banana-3, kind: image_generator, license: commercial }` and its price has three parts, `{ input: 1.50, output: 7.50, image_output: 30 }` at Google's list prices of December 2026: the model thinks before it draws, and thinking is billed at `output`. It can take `transparent: true` and up to 14 `references`. It gets the nearest shape and size Google offers, so a picture's pixels differ a little from another engine's. No seed is sent, since Google does not say that one repeats a picture. Google puts an invisible SynthID watermark in every picture; it says nothing of one in a drawing.
- **References leave the deployment**: each one is sent to the profile's provider, which is why the default is 0.
- **Lanes.** Calls take the provider's `image_generator` lane. A sound takes `audio_generator`. With none set, a built-in floor holds them to 4 in flight per provider.
- **Keys.** A tenant's or user's own credential goes before yours. Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a profile the caller has no key for is not offered to it. A profile whose provider has no key at all, neither yours nor the caller's, is not offered either, and a call that names it is refused with `provider_key_missing`. A tenant's own provider is offered, and a call to it gets the same refusal when its credential is missing or cannot be used. A provider with no `api_key_env` needs no key.
- **Config load fails on** an unknown key, a profile with no `model` or `makes`, an alias that is untagged, of another kind or a `model_pattern`, an undeclared provider or one on another driver, a missing price, two profiles that make the same thing with no default, or a default that names no fitting profile. An alias with `license: noncommercial` loads with a warning.
- **Another model without a restart.** The alias behind a profile can be [pointed at another model](tenant-models.md) for the deployment or for one tenant. The profiles and limits here still hold.
- Changing the block needs a restart. A changed lane, key or `base_url` applies to the next call.

**Per agent.** The grant is the `Media` tool in the agent's `tools:`. An optional block narrows it:

```yaml
agents:
  artist:
    tools: [Media, Document]
    media:
      profiles: [draft]             # omitted = every profile
      defaults: { picture: draft }
      max_pictures_per_run: 6       # at most the operator's
      max_audio_seconds_per_run: 60 # at most the operator's
      max_cost_per_run: 0.50        # at most the operator's; 0 or omitted = the operator's
```

- A profile you do not offer, or a limit above yours, is **refused** at config load and at AgentDef create/fork.
- The block merges per field on a fork and is part of the agent's content hash; an agent without it hashes as before.

**Seeing the profiles.** `GET /v1/_routing` (`media.profiles`) and the Web UI's routing page, under "services", list each profile with what it makes, its provider and model, whether the provider is reachable, and whether its model list carries the model. An unlisted model is only a hint: the call is made all the same. Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a tenant sees only the profiles it can key.

What an agent does with the tool is in [TOOLS.md](../tools/media.md#the-media-tool--generated-pictures-and-sounds).
