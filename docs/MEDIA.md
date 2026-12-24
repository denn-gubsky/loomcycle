# Generated media: running the engines

An agent with the `Media` tool makes pictures, vector drawings, sounds and music with models you choose. This guide is for the operator: which engine to use for what, how to run one yourself, and what its licence asks of you. The configuration keys are in [CONFIGURATION §9r](configuration/generated-media.md#9r-generated-media-media), the tool in [TOOLS](tools/media.md#the-media-tool--generated-pictures-and-sounds).

## Which engine

| To make | Google (`gemini` driver) | Your own server (`openai` driver) |
|---|---|---|
| Pictures | `gemini-nano-banana-3`: transparency, text in a picture, up to 14 references | Any server with OpenAI's `/v1/images` routes. Drafts, photos, illustrations. The open models tried here return no transparency |
| Vector drawings | `gemini-nano-banana-3` | none |
| Sounds | none | A server with `POST /v1/audio/generations`, which is [xOllama](https://github.com/mann1x/xollama)'s route |
| Music | `lyria-4`, `lyria-3.5`, `lyria-3-clip-preview` | none tried |
| Animations | made by the runtime from an SVG: no model, no cost | |

OpenAI itself works for pictures with the `openai` driver and no `base_url`. It has no route for sounds.

What Google asks: pictures and music carry an invisible SynthID watermark, and a music file carries a C2PA record that says a model made it. Google asks that the record stays when a song is passed on, so the runtime keeps a music file as it came. It also asks you to tell your users that such content is made by AI.

## Before the first file

Each file made is kept in the inbox of the run that asked for it. The runtime makes inboxes under one volume with `dynamic_root: true`, so declare one, as the example below does. Without it every call of the tool, `op=profiles` too, is refused with `no_run`. The directory must exist, and the runtime's user must be able to write to it. More is in [the run inbox](configuration/run-inbox.md).

The inbox goes with the run. An agent that keeps files also needs a volume of its own, bound with `volumes:`, and the `Write` tool to copy into it with `to`. To use a file of a volume as a `references` or `svg` source it needs the `Read` tool. Files in its own inbox need neither.

## A server of your own

xOllama is a fork of Ollama that also serves pictures and sounds. Stock Ollama does not make sounds. It is a young project, so run it in a container with limits, apart from the Ollama your chat models use:

```bash
docker run -d --name xollama --cpus 8 --memory 8g -e XOLLAMA_API_KEY \
  -v xollama:/root/.ollama -p 127.0.0.1:22434:22434 mannixita/xollama
docker exec xollama xollama pull mannix/stable-audio:3-small-sfx-q8_0
docker exec xollama xollama pull mannix/z-image:turbo   # for pictures
```

This is for a loomcycle on the same machine, outside Docker. For one in a container, put both on one Docker network (`docker network create media`, then `--network media` for each), leave `-p` out, and write `http://xollama:22434/v1` as the `base_url`.

- **Sounds need no GPU.** With 8 cores and 8 GB, a sound of 1 to 4 seconds took 7 to 9 seconds, and 10 seconds of sound took 13. This model makes 30 seconds at most, so keep `max_seconds` under that.
- **Pictures need one.** Add `--gpus=all` and more memory (40 GB was given in the trial). `mannix/z-image:turbo` took 21 to 26 seconds a picture on a shared machine, the first one 52.
- **Set a key and close the port.** The server answers anyone who can reach it until `XOLLAMA_API_KEY` is set in its environment; the command above passes on the one in your shell. Give loomcycle the same key in a variable, and name the variable in `api_key_env`. A key sent over plain HTTP can be read on the way, so let only loomcycle reach the port.
- **A slow first call is normal**: the model is loaded then. `media.timeout_s` (300 by default) covers one call with the load.

```yaml
volumes:
  dynamic:                          # where the runtime keeps the files of each run
    path: /srv/loomcycle/dynamic    # a directory that exists and the runtime's user can write to
    mode: rw
    dynamic_root: true

providers:
  media-local:
    driver: openai
    base_url: http://127.0.0.1:22434/v1
    api_key_env: XOLLAMA_API_KEY      # the name of the variable; leave out for a server with no key
    lanes:
      image_generator: { max_concurrent: 1 }
      audio_generator: { max_concurrent: 1 }

models:
  img-local: { provider: media-local, model: "mannix/z-image:turbo", kind: image_generator, license: commercial }
  sfx-local: { provider: media-local, model: "mannix/stable-audio:3-small-sfx-q8_0", kind: audio_generator }

pricing:
  models:
    "media-local/mannix/z-image:turbo": { per_piece: 0 }
    "media-local/mannix/stable-audio:3-small-sfx-q8_0": { per_minute: 0 }

media:
  profiles:
    picture: { model: img-local, makes: picture, about: "Photos and illustrations. Opaque background. No text in the picture", sizes: [1k] }
    effect:  { model: sfx-local, makes: sound, about: "Short interface and game sounds", max_seconds: 10 }
```

- **`about` is what the agent chooses by.** Say what the engine is bad at. The open picture models tried here ignored colour codes, misspelt text and drew a background where transparency was asked for.
- **A price of 0 is needed.** Money limits are on by default, and a model with no price cannot be counted, so the config would not load. An engine that costs nothing is held back by `max_pictures_per_run` and `max_audio_seconds_per_run` alone, and in an interactive run each message of the person starts those anew.
- **Two servers on one GPU do not know of each other.** A lane counts the calls to one provider entry. Keep memory free for both.

## Licences

This is a reading of the texts, not legal advice. Whoever runs a model is its licensee. loomcycle ships no weights.

`license: commercial` or `noncommercial` on an alias is your own statement: it is shown to the agent and kept in the file's record, and `noncommercial` gives a warning at load. A profile's `terms` is a sentence of yours that goes the same way.

| Model | Licence | In short |
|---|---|---|
| Z-Image Turbo, FLUX.2 klein 4B | Apache 2.0 | Commercial use is allowed |
| Stable Audio 3 Small SFX | [Stability AI Community License](https://stability.ai/community-license-agreement) and [Acceptable Use Policy](https://stability.ai/use-policy) | Free for commercial use under $1M of yearly revenue, with the duties below |
| T5Gemma, inside the Stable Audio file | [Gemma Terms of Use](https://ai.google.dev/gemma/terms) and [Prohibited Use Policy](https://ai.google.dev/gemma/prohibited_use_policy) | Google claims no rights in the output. Read strictly, a service that offers the model's function must pass on the use restrictions and give its users a copy of the terms; whether an encoder inside a sound engine makes yours one is a question for a lawyer |

Before you offer Stable Audio's sounds in a product:

1. **Check the revenue limit.** It counts all revenue, together with affiliates. Above it the licence ends, and an enterprise licence is needed.
2. **Register** the commercial use [with Stability](https://stability.ai/community-license).
3. **Name the source.** Show "Powered by Stability AI" where users see it, such as an about page, give them a copy of the licence, and keep the notice text the licence sets.
4. **Pass the use policies on** in your own terms. Among other things a sound must not be passed off as made by a human, and neither the model nor its sounds may be used to create or improve a foundation model.

## What it cost

`GET /v1/_usage?group_by=purpose` and the Usage page list generation under `image_generation`, `sound_generation` and `music_generation`, with the files made (`pieces`) and the minutes of sound. A billed call that gave no file counts as one too. A drawing is counted as a picture. The calls belong to the run that made them.

## When something is wrong

The log has a warning with the profile and an `error_class` for each call that failed, was lost, or gave no file that can be kept; the engine's own words are left out, since they may quote the prompt.

| What you see | Likely cause |
|---|---|
| The tool is offered to no agent | No `media:` block, or `Media` is not in the agent's `tools:` |
| Every call is refused with `no_run` | No volume has `dynamic_root: true`, so runs have no inbox ([Before the first file](#before-the-first-file)); `loomcycle validate` and the start log warn of it. The code is also the answer to a call made outside a run |
| `provider_key_missing`, or a profile is missing from `op=profiles` | The variable named in the provider's `api_key_env` is not set, and the caller has no credential of that name. Set the variable and restart |
| `operator_key_restricted` | `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` is on, or the tenant's policy says `operator_key: deny`, and the caller has no key of its own for the profile's provider |
| `to` is refused with "needs the Write tool", a reference with "needs the Read tool" | Add that tool to the agent's `tools:` |
| `generation_unknown`, class `answer_too_large` | The answer has more bytes than 48 MiB, or for a sound more than twice the length asked for plus ten seconds could need |
| `generation_unknown` after `timeout_s` | The model loads or computes too slowly. Raise `media.timeout_s`, or keep the model loaded |
| `generation_failed` | The server is down, does not have the model (`xollama pull`), or answered with an error. Look at its own log |
| `generation_failed`, class `key_refused` | The key is missing or wrong: check the variable named in the provider's `api_key_env` |
| `media_type_refused`, class `unusable_answer` | The answer is no picture or sound the runtime keeps, or its length is far over what was asked. Look at the server's own answer with `curl` |
| Every sound says it was kept as made | The server answers with MP3, Ogg or floating-point WAV. Only a WAV with whole-number samples is trimmed and levelled |
