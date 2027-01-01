# The `Context` tool

[Tools and tool policy](../TOOLS.md)

## `Context op=wait` — wait for something outside loomcycle

`{"op":"wait","ms":30000,"reason":"CI on PR 12"}` blocks one tool call, so an agent that waits for a CI job or a deploy spends one call per check instead of a model call every few seconds. `ms` is required and more than 0; `reason` (at most 200 characters) is kept in the answer. The answer is `{waited_ms, ended_by, now, clamped_to_ms?, reason?}`.

- **Cap.** `LOOMCYCLE_CONTEXT_WAIT_CAP_MS` (default 60000, at most 600000) bounds one wait. A longer `ms` is clamped, and `clamped_to_ms` says to what. `0` turns the op off: it answers `wait_disabled`.
- **What ends it.** `ended_by` is `time`; `steer` when input arrives for the run (an operator's message, a compaction, a delivery from a channel it listens to), which the run takes at its next step; or `pause` when the runtime is pausing, so the run parks instead of holding the pause up. A cancel ends it like any other call. An interactive run in the `stateful` context mode, which otherwise holds a message until its turn ends, takes one that ended a wait at once. Input for a parent run does not end its sub-agent's wait.
- **Accounting.** The run keeps its concurrency slot for the whole wait. Its run clock counts the time as waiting, not as active time.
- **Restart.** A pause ends the wait first, so a paused or snapshotted run carries its answer. If the process stops during a wait, the call has no recorded result and no `ended_by`: as for any interrupted call, the session's next turn gives the model an error result saying the call was cut off. A recorded result is read back, never waited again.
- **Inside a run only.** The MCP `context` tool refuses it.

## `Context op=context_items` and `op=evict` — drop tool results you are done with

An agent whose definition has a [`context.evict` block](../configuration/context-and-compaction.md#evict--let-the-agent-take-tool-results-out-of-its-own-context) can take tool results out of the context its model is sent. Each evicted result is replaced by a one-line stub that names the tool call and the reason; the run's transcript keeps the full result, and calling the tool again brings the content back. Only tool results can be evicted: never the system prompt, the user's messages, the agent's own text or the inputs of its tool calls.

**`op=context_items`** lists the largest tool results. `limit` is optional (default 20, at most 100).

```json
{"items":[{"handle":"r1a2b3c4d","tool":"Document","input":"{\"op\":\"query_documents\",...}",
           "chars":11700,"calls_ago":14}],
 "stats":{"evicted_results":0,"evicted_chars":0,"pending_results":0,"evictable_chars":48000},
 "note":"..."}
```

A **handle** names one result. `chars` is the size of its text in the context, `calls_ago` how many model calls ago it arrived. `input` is the call's input as compact JSON, `op` first when there is one, cut when long; it is never shown for `CredentialDef` and `Crypto`, whose inputs can hold secrets. Three more fields appear only when they apply: `images` (how many pictures the result carries; they count toward its place in the list and leave with it), `"pending":true` (an eviction was asked for and is not yet done) and `"evicted":true` (a stub stands there now).

**`op=evict`** evicts results by handle:

```json
{"op":"evict","handles":["r1a2b3c4d"],"reason":"no longer needed","when":"now"}
```

`handles` is required (1 to 50). `reason` is optional and quoted in the stub: only its first line is kept, cut at a word boundary to about 200 characters. `when` is optional and takes only `"now"`, which replaces the text before the next model call. The answer:

```json
{"accepted":["r1a2b3c4d"],"applied":"next_call","chars":11540,"note":"..."}
```

`applied` is `next_call` or `deferred`; `chars` is the text freed, net of the stubs. Three lists appear only when they hold something, and none of them stops the other handles: `already_evicted` (needed nothing), `unknown` (names no result) and `too_small` (the result is no longer than the stub that would replace it, so it stays). When the text is replaced, and why it may wait, is in [the configuration page](../configuration/context-and-compaction.md#when-the-text-is-replaced-and-what-it-costs).

The runtime can also evict on its own: results that are old and large (`context.evict.tool_results`), and the extra copies a repeated call leaves (`duplicates`, `duplicates_changed`). Those results show in `context_items` with `"evicted":true` like the agent's own, and are counted in `op=self`. See [evicting without being asked](../configuration/context-and-compaction.md#evicting-without-being-asked-tool_results) and [one copy of a repeated call](../configuration/context-and-compaction.md#one-copy-of-a-repeated-call-duplicates).

Both are refused when the run has no `context.evict` block, when it uses `context.mode: stateful`, for a `code-js` agent, and outside an agent run (the MCP `context` tool refuses them). A run without the block is also not shown the two operations in the `Context` tool's definition, so they cost its prompt nothing.

**`op=self`** says whether a run can evict. Its `eviction` entry is present only on a run where the two operations work:

```json
"eviction": {"evicted_results":3,"evicted_chars":41200,"pending_results":1,"evictable_chars":18500}
```

It counts the results evicted and the characters that freed, the evictions still pending, and the tool-result text still in the context in full. `context_policy.evict` is the setting only: a stateful or `code-js` run can show it and is still refused.

`op=self` also lists the skills loaded now, as `"loaded_skills": [{"name":"doc/redactor","chars":8068}]`, on any run that holds the Skill tool; the entry is absent when none is loaded. [`Skill op=unload`](skill.md) takes one out.

## `Context op=capabilities` — what this deployment supports (v1.34.0)

Loomcycle deployments differ: one has pgvector and an embedder, another has
neither; one runs workspaces, another does not. Before v1.34.0 an agent
found out by *calling* and reading a refusal (`vector_unsupported`,
`embedder_not_configured`, `capability_unsupported`, `SQL Memory is not
enabled …`). `op=capabilities` lets a client **branch before calling**.

```jsonc
{
  "vector_memory":    {"available": true,
                       "embedder": {"provider": "ollama-local",
                                    "model": "embeddinggemma", "dimension": 768}},
  "full_text_memory": {"available": true},
  "memory_layer":     {"available": true},
  "sql_memory":       {"available": true},
  "documents":        {"available": true},
  "bash":             {"available": false},
  "bashbox":          {"available": false},
  "scheduler":        {"available": true},
  "webhooks":         {"available": false},
  "retention":        {"available": false},
  "code_js":          {"available": false},
  "search":           {"available": true, "providers": ["brave", "searxng"]},
  "consolidation":    {"available": false, "configured": true,
                       "merge_threshold": 0.95, "related_threshold": 0.85},
  "storage":          {"backend": "postgres"},          // admin-only
  "limits": {
    "max_request_bytes": 16777216,
    "max_consolidation_targets": 32,
    "max_consolidation_concurrency": 4,
    "memory_inject_max_tokens": 1024
  }
}
```

Every field is read from **live runtime state**, not asserted:

- `vector_memory` is end-to-end — a vector-capable store **and** an embedder.
  The `dimension` is reported because an agent needs it to know whether stored
  vectors are comparable.
- `sql_memory` / `documents` read the **constructed** SQL-Memory manager, not
  the config flag: the flag says the operator asked for it, the pointer says
  they got it.
- `scheduler` / `webhooks` mirror the **boot** condition (flag **and** a store),
  so an agent authoring a `ScheduleDef` is never told it will fire when it
  won't.
- `bash` and `bashbox` always report `available: false`: both tools were
  removed in v1.172.0, and the keys stay for this release so a prompt that
  checks them reads "no". The `sandbox` key is gone with the builder sidecar.
- `consolidation` separates `configured` from `available`: a staged-off
  consolidator means queued `Memory op=add` items are durable but nothing is
  draining them — the state that otherwise looks like "recall is broken". It
  also carries the two similarity bands as **effective** values (an unset band
  reads as the number in force, never as `0`), because cosine scale is a
  property of the embedding model: a band this deployment's embedder never
  reaches means merging can never fire, and nothing else makes that visible.
  Measure yours with [`loomcycle memory-calibrate`](memory-vector-search.md#calibrating-the-bands--loomcycle-memory-calibrate).

The shape is **always complete**. Absent-vs-false is the one distinction a
discovery API must not have: an absent key deserializes as undefined, which is
falsy in some clients and a `KeyError` in others. With no config every key
still reports `available: false` — "can't confirm" reads as "unavailable",
which is the fail-safe direction, so a caller declines to attempt rather than
attempting something that will refuse. (`storage` is the exception:
admin-gated infrastructure with no honest zero value, and nothing branches on
it.)

Available in-band to any agent holding `Context`, and over MCP as
`context {"op":"capabilities"}`.

### Security posture

This surface is readable by every agent and every MCP client, so two rules are
absolute and CI-enforced by tests driven with **planted** values (a Brave key,
a `postgres://…@db.internal:5432/…` DSN, a SearXNG `base_url`, an
`api_key_env` name):

1. **No secrets** — no API keys, tokens, DSNs or credential values, and no
   `api_key_env` **names** either (the variable an operator chose is itself a
   hint about their key management).
2. **No infrastructure topology** — no base URLs, hostnames, IPs, ports, file
   paths or container detail. `provider: ollama-local` is a capability;
   `http://192.168.0.77:11434` is a map of the operator's network. This is why
   the `search` block emits only the configured provider **names**: the config
   value behind each carries a SearXNG `base_url`, and marshalling it would
   hand every agent a SearXNG address.

**Tenant posture** mirrors the routing view: availability reaches **every**
caller — a tenant needs it to branch — and only `storage`, which is pure
operator infrastructure and never needed to decide whether a call will work, is
admin-gated. A `substrate:tenant` caller's output is therefore always a subset
of an admin's.
