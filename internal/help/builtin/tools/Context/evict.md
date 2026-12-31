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

It works only when your definition has a `context.evict` block, or your parent
passed its own on to you as it does the rest of its `context` settings: `self`
then shows `context_policy.evict`. Each run evicts only from its own context,
never from its parent's or a sub-agent's.

## Arguments

- `handles` — required, 1 to 50 handles from `context_items`.
- `reason` — optional: why they are no longer needed. It is quoted in the stub,
  so make it useful to your later self. Kept to about 200 characters.
- `when` — optional, only `"now"`: take the text out before your next model
  call. Leave it out normally. Changing earlier text makes the provider read
  the conversation again without its prompt cache, so the runtime may wait for
  a moment when that costs nothing; use `"now"` when the window is nearly full.

## Returns

`{accepted, applied, already_evicted?, unknown?, chars, note}`:

- `accepted` — the handles taken. `chars` — the size of the text they remove.
- `applied` — `next_call`: the text is gone from your next model call.
  `deferred`: it goes at a later moment that spares the prompt cache; until
  then `context_items` shows it as `pending`.
- `already_evicted`, `unknown` — handles that needed nothing, or that name no
  tool result in your context. They do not stop the others.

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
{"accepted": ["r7c1e0b52"], "applied": "deferred", "chars": 48210,
 "note": "Accepted 1 (48210 characters): the text leaves your context at a later moment that spares the prompt cache, and the full result stays in the run's record."}
```

Free the space before the very next model call:

```json
{"op": "evict", "handles": ["r7c1e0b52", "ra93f4d08"], "when": "now"}
```
