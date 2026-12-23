---
name: Media/profiles
description: "Media op=profiles — list the generation profiles you may use, their sizes, options and rough cost, and what is left of your limits."
---
Lists what you may ask for. It costs nothing and makes nothing.

Each profile has:

- `profile` — the name to pass to `op=generate`, and `about`, what it is for.
- `makes` — what it produces, and `default`, whether it is used when you name
  only `makes`.
- `sizes` — the sizes it offers, the first being its default. A
  vector profile has none.
- `transparent` — whether it can make a transparent background.
- `references` — how many pictures you may send along; 0 is none.
- `license`, `terms` — what holds for using the result.
- `estimate` — about what one picture costs, in `currency`.

`limits` are the bounds you work under and `left` what remains of them:
pictures and money for this run, and `month` for the whole tenant.

## Arguments

None besides `op`.

## Examples

```json
{"op": "profiles"}
```
