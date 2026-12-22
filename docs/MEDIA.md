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

What Google asks: pictures and music carry an invisible SynthID watermark, and a music file carries a C2PA record that says a model made it. Google asks that the record stays when a song is passed on, so the runtime keeps a music file as it came.

## A server of your own

xOllama is a fork of Ollama that also serves pictures and sounds. Stock Ollama does not make sounds. It is a young project, so run it in a container with limits, apart from the Ollama your chat models use:

```bash
docker run -d --name xollama --cpus 8 --memory 8g \
  -v xollama:/root/.ollama -p 127.0.0.1:22434:22434 mannixita/xollama
docker exec xollama xollama pull mannix/stable-audio:3-small-sfx-q8_0
```

- **Sounds need no GPU.** With 8 cores and 8 GB, a sound of 1 to 4 seconds took 7 to 9 seconds, and 10 seconds of sound took 13.
- **Pictures need one.** Add `--gpus=all` and more memory. `mannix/z-image:turbo` took 21 to 26 seconds a picture on a shared machine, the first one 52.
- **Close the port.** The server answers anyone who can reach it until it is given a key. Let only loomcycle reach it; a key sent over plain HTTP can be read on the way.
- **A slow first call is normal**: the model is loaded then. `media.timeout_s` (300 by default) covers one call with the load.

```yaml
providers:
  media-local:
    driver: openai
    base_url: http://xollama:22434/v1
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
- **A price of 0 is needed.** Money limits are on by default, and a model with no price cannot be counted, so the config would not load. An engine that costs nothing is held back by `max_pictures_per_run` and `max_audio_seconds_per_run` alone.
- **Two servers on one GPU do not know of each other.** A lane counts the calls to one provider entry. Keep memory free for both.

## Licences

This is a reading of the texts, not legal advice. Whoever runs a model is its licensee. loomcycle ships no weights.

`license: commercial` or `noncommercial` on an alias is your own statement: it is shown to the agent and kept in the file's record, and `noncommercial` gives a warning at load. A profile's `terms` is a sentence of yours that goes the same way.

| Model | Licence | In short |
|---|---|---|
| Z-Image Turbo, FLUX.2 klein 4B | Apache 2.0 | Commercial use is allowed |
| Stable Audio 3 Small SFX | [Stability AI Community License](https://stability.ai/community-license-agreement) and [Acceptable Use Policy](https://stability.ai/use-policy) | Free for commercial use under $1M of yearly revenue, with the duties below |
| T5Gemma, inside the Stable Audio file | [Gemma Terms of Use](https://ai.google.dev/gemma/terms) and [Prohibited Use Policy](https://ai.google.dev/gemma/prohibited_use_policy) | Google claims no rights in the output |

Before you offer Stable Audio's sounds in a product:

1. **Check the revenue limit.** It counts all revenue, together with affiliates. Above it the licence ends, and an enterprise licence is needed.
2. **Register** the commercial use [with Stability](https://stability.ai/community-license).
3. **Name the source.** Show "Powered by Stability AI" where users see it, such as an about page, give them a copy of the licence, and keep the notice text the licence sets.
4. **Pass the use policies on** in your own terms. Among other things a sound must not be passed off as made by a human, and neither the model nor its sounds may be used to build a foundation model.

## What it cost

`GET /v1/_usage?group_by=purpose` and the Usage page list generation under `image_generation`, `sound_generation` and `music_generation`, with the files made (`pieces`) and the minutes of sound. A drawing is counted as a picture. The calls belong to the run that made them.

## When something is wrong

The log has a warning for each failed call with the profile and an `error_class`; the engine's own words are left out, since they may quote the prompt.

| What you see | Likely cause |
|---|---|
| The tool is offered to no agent | No `media:` block, or `Media` is not in the agent's `tools:` |
| `generation_unknown`, class `answer_too_large` | The file is over the limit: 48 MiB, or for a sound more than twice the length asked for |
| `generation_unknown` after `timeout_s` | The model loads or computes too slowly. Raise `media.timeout_s`, or keep the model loaded |
| `media_type_refused` | The answer is no picture or sound the runtime keeps, or its length is far over what was asked. Look at the server's own answer with `curl` |
| `key_refused` | The server wants a key: name its variable in the provider's `api_key_env` |
| Every sound says it was kept as made | The server answers with MP3, Ogg or floating-point WAV. Only a WAV with whole-number samples is trimmed and levelled |
