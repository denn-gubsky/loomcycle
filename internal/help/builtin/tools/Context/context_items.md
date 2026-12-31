---
name: Context/context_items
description: "Context op=context_items — list the largest tool results in your own context, each with the handle op=evict takes."
---
`context_items` shows what is taking up your context: the results of your
earlier tool calls, largest first. Call it when your window is filling
(`context.used_pct` in `self`), pick the results you no longer need, and pass
their handles to `evict`.

Only **tool results** are listed, because nothing else can be evicted. The
system prompt, the user's messages, your own text and the inputs of your tool
calls always stay.

It works only when `self` shows an `eviction` entry: your definition has a
`context.evict` block, or your parent or the caller of your run gave you one.
It lists your own run's results, never those of a sub-agent.

## Arguments

- `limit` — optional, 1 to 100 (default 20): how many results to list.

## Returns

`{items, stats, note}`. Each of `items` is:

- `handle` — the name to give `evict`. It stays the same for the whole run.
- `tool` — the tool that was called.
- `input` — the call's input as compact JSON, `op` first when there is one, cut
  when long. Absent for a call without arguments, and always for `CredentialDef`
  and `Crypto`, whose inputs can hold secrets.
- `chars` — the size of the result's text now in your context.
- `images` — how many pictures the result carries, when it has any. They count
  toward its place in the list and leave with it, so a result with few `chars`
  can still be a large one.
- `calls_ago` — how many model calls ago the result arrived.
- `evicted: true` — already replaced by a stub. `pending: true` — an eviction
  is asked for and not yet done. Both are absent otherwise.

`stats` is `{evicted_results, evicted_chars, pending_results,
evictable_chars}` for the whole run, whatever `limit` is.

## Errors

- `eviction is not available for this run` — your definition has no
  `context.evict` block, or your run keeps no tool-result history to evict
  from (a stateful run, a code agent). Retrying is pointless.
- `limit` outside 1 to 100.
- Outside an agent run (over MCP) the operation is refused.

## Examples

Find the two results that take the most room:

```json
{"op": "context_items", "limit": 2}
```

```json result
{"items": [
   {"handle": "r7c1e0b52", "tool": "Read", "input": "{\"path\":\"logs/build.txt\"}", "chars": 48210, "calls_ago": 9},
   {"handle": "ra93f4d08", "tool": "WebFetch", "input": "{\"url\":\"https://example.com/spec\"}", "chars": 31877, "calls_ago": 4}],
 "stats": {"evicted_results": 0, "evicted_chars": 0, "pending_results": 0, "evictable_chars": 96400},
 "note": "To take out results you no longer need, call Context op=evict handles:[\"...\"] with their handles."}
```
