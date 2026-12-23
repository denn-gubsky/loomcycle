---
name: Media
description: "Media tool — make pictures, vector drawings, short sounds and music from a prompt with the models this deployment offers, and turn an SVG into a Lottie animation; the files are kept in your run's inbox."
---
The `Media` tool makes pictures, vector drawings (SVG), short sounds and music.
You describe one, a model the operator chose makes it, and the file is kept in
your run's inbox. You get a reference to it, not its bytes.

- `op=profiles` lists what you may ask for, what it costs and what is left of
  your limits. Start here.
- `op=generate` makes them.
- `op=animate` moves the parts of an SVG drawing and makes a Lottie animation.
  It calls no model and is free.

Every file costs money or machine time and counts against a limit. Write the
prompt with care, and make no more than you need.

## Examples

```json
{"op": "profiles"}
```

```json
{"op": "generate", "profile": "photo", "prompt": "a sunlit bakery counter in the morning, warm light, no people", "aspect": "16:9", "alt": "Bakery counter"}
```
