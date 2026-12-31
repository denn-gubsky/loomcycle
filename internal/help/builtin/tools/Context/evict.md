---
name: Context/evict
description: "Context op=evict — take tool results you no longer need out of your own context, by handle, to free window space without a summary."
---
`evict` replaces the text of the named tool results with a one-line stub.
Get the handles from `context_items`.

- **What can go:** tool results only.
- **What never can:** the system prompt, the user's messages, your own text,
  and the inputs of your tool calls.
- **What stays in its place:** a stub that names the tool call, so you still
  know that you made it and on what.
- **Nothing is lost from the record:** the run's transcript keeps the full
  result. You no longer see it, though: write down any fact you still need
  before you evict.
- **To see the content again, call the tool again** with the same input.

Evict what you have finished with — a long log you have read, a file you have
since edited. Do not evict what you are still working from: fetching it again
costs more than keeping it.

It works only when `self` shows an `eviction` entry: your definition has a
`context.evict` block, or your parent passed its own on to you as it does the
rest of its `context` settings, or the caller set it for this run. Each run
evicts only from its own context, never from its parent's or a sub-agent's.

## Stubs you did not ask for

The runtime may evict on its own, when your definition says so:

- `[tool result evicted from context: ... Reason: older than N model calls. ...]`
  — a large result you had not used for a while. Call the tool again if you
  need it.
- `[same result as an earlier call of ... It is not repeated here. ...]` — you
  made the same call again and it returned exactly what it did before. The
  earlier result is still above unless it has been evicted since; call the
  tool again only if you cannot find it.
- `... Reason: a newer result of the same call follows. ...` — you read the
  same thing again and it had changed. Work from the newer result.

## Arguments

- `handles` — required, 1 to 50 handles from `context_items`.
- `reason` — optional: why they are no longer needed. It is quoted in the stub,
  so make it useful to your later self, in one line: only the first line is
  kept, cut at a word to about 200 characters.
- `when` — optional, only `"now"`: take the text out before your next model
  call. Leave it out normally. Changing earlier text makes the provider read
  the conversation again without its prompt cache, so the runtime may wait for
  a moment when that costs little. It does not wait past a nearly full window:
  what is pending goes then, and before your run would be compacted.

## Returns

`{accepted, applied, already_evicted?, unknown?, too_small?, chars, note}`:

- `accepted` — the handles taken. `chars` — how much text that frees, after
  subtracting the stubs. Pictures leave too and are not counted in it.
- `applied` — `next_call`: the text is gone from your next model call.
  `deferred`: it goes at a later moment that spares the prompt cache; until
  then `context_items` shows it as `pending`.
- `already_evicted`, `unknown` — handles that needed nothing, or that name no
  tool result in your context. They do not stop the others.
- `too_small` — handles not evicted because the result is no longer than the
  stub that would replace it. Leave them.

## Errors

- `eviction is not available for this run` — your definition has no
  `context.evict` block, or your run keeps no tool-result history to evict
  from (a stateful run, a code agent). Retrying is pointless.
- `handles` missing, empty, more than 50, or holding an empty string; `when` not `"now"`.
- Outside an agent run (over MCP) the operation is refused.

## Examples

Drop a log you have finished reading:

```json
{"op": "evict", "handles": ["r7c1e0b52"], "reason": "build log read; the failure was in step 4"}
```

```json result
{"accepted": ["r7c1e0b52"], "applied": "deferred", "chars": 48046,
 "note": "Accepted 1, freeing 48046 characters net of the stubs: the text leaves your context at a later moment that spares the prompt cache, and the full result stays in the run's record."}
```

Free the space before the very next model call:

```json
{"op": "evict", "handles": ["r7c1e0b52", "ra93f4d08"], "when": "now"}
```
