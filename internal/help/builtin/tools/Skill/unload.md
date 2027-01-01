---
name: Skill/unload
description: "Skill op=unload — take a loaded skill's text out of your context once its instructions no longer apply; a one-line note stays in its place."
---
`unload` removes the text of a skill you loaded with `invoke` from what you
are sent on later turns. Use it when you have finished the work the skill was
for: its instructions stop taking space in your context and stop steering
you. Every copy of the skill in your context goes, and each leaves this note
where the text was:

```
[skill doc/redactor was loaded here and unloaded. Its instructions no longer apply. Load it again with Skill op=invoke if you need it.]
```

Nothing is lost: `invoke` loads the skill again, and the run's record keeps
the full text. Any agent that holds the Skill tool can unload; it needs no
`context.evict` setting.

## Arguments

- `name` (required) — the skill, by the name you loaded it with. `list` marks
  the loaded ones with `"loaded": true`.
- `when` — `"now"` takes the text out before your next model call, even if
  that wastes the prompt cache. Leave it out to let the runtime pick the
  moment. Use it when the skill's text must be gone, not merely ignored: to
  free the window, or because its instructions conflict with what you do next.

## Returns

`{name, unloaded, applied?, freed_chars?, note}`.

- `unloaded` — `true` when this call took text out.
- `applied` — `next_call`: the text is replaced before your next model call.
  `deferred`: it is replaced at a later moment that does not waste the prompt
  cache; until then it is still in your context and `list` shows
  `"unload_pending": true`. Calling again with `when: "now"` ends the wait. Treat the instructions as no longer applying
  either way.
- `freed_chars` — the characters removed, less the notes.
- `note` — the same in words. With `unloaded: false` it says why: nothing of
  the skill is in your context (never loaded, unloaded already, or removed by
  a compaction), an earlier unload still waits, or the skill is shorter than
  the note that would replace it.

## Errors

- `missing required field: name`.
- `when "X" is not a value of when` — only `"now"` is.
- `unload is not available for this run` — the run keeps no tool results to
  take a skill out of (a stateful run, a code agent). Continue without it.
- `op=unload is available only inside an agent run`.

## Examples

```json
{"op": "unload", "name": "doc/redactor"}
```

```json result
{"name": "doc/redactor", "unloaded": true, "applied": "next_call", "freed_chars": 7940,
 "note": "Accepted. The text is replaced by a note before your next model call. Load the skill again with op=invoke if you need it."}
```
