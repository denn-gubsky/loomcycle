# Prompt caching

[All configuration pages](../CONFIGURATION.md)

## Prompt caching: the conversation

On Anthropic, every request of an agent's run asks the provider to cache the conversation as well as the system prompt (RFC IL). Each turn then reads the earlier turns from cache and writes only what it added, instead of paying full input price for the whole history again. On a 12-turn tool loop on Claude Sonnet 5.5 this cut the input cost by 71% (from $0.287 to $0.084).

The driver places up to four `cache_control` breakpoints per request, in this order:

1. The last cacheable system block. Tools come before the system prompt, so this caches the tool list too.
2. The last block of the last message.
3. A lookback breakpoint, when the messages added since the previous call's breakpoint span more than 15 positions. Without it, a wide turn (say 25 tool results and notes at once) falls outside the provider's 20-position lookback, and the call reads only the system prompt back. A run of `tool_use` blocks, or of `tool_result` blocks, counts as one position.
4. A `cacheable: true` flag the caller put on a prompt segment, latest first, while a slot is free. Flags beyond the four slots are dropped (logged at Debug).

The breakpoints are placed afresh on every request, so a compaction or a switch to another model simply starts a new cached prefix. A prefix below the model's minimum cacheable size (512 tokens on current models) writes nothing and costs nothing.

```yaml
agents:
  reviewer:
    prompt_cache:
      conversation: auto   # auto (default) | off
      ttl: 1h              # 5m (default) | 1h
```

- **`conversation: off`** asks for the system prompt alone, as before RFC IL, and drops caller flags on message blocks.
- **`ttl: 1h`** makes every breakpoint 1h. It suits an interactive agent people answer slowly: a run parked longer than the TTL starts its next turn cold. A 1h write costs 2× input instead of 1.25×; price it with `cache_write_long`.
- **What it costs.** Each call writes only the last turn, at 1.25× input, and reads the rest at the model's cache-read price. A run of a single call pays the write premium on its user message and reads nothing back.
- The block is not part of the definition's `content_sha256`: two agents that differ only here hash alike. It is set in yaml, through AgentDef create/fork, or per run (below).
- **Per run.** `prompt_cache` is also a per-run field: on `POST /v1/runs`, `POST /v1/runs:batch` (each child) and `POST /v1/sessions/{id}/messages`, on the gRPC `RunRequest`/`ContinueRequest`, on the MCP `spawn_run`/`spawn_runs`, and on the `@loomcycle/client` (`promptCache`) and Python (`prompt_cache`) adapters. It merges per field, run over agent over default, so `{"prompt_cache": {"ttl": "1h"}}` keeps the agent's `conversation`. Any other value is refused (400 / `INVALID_ARGUMENT`); in a batch, only the child that sent it fails, in its own slot, and the batch still answers 200. It is set when the run starts, not by a retune, and a resumed run keeps it. A token or agent locked to its definition refuses it ([token](token-limits.md#locking-a-tokens-per-run-settings) and [agent](token-limits.md#locking-an-agents-per-run-settings) locks).
- **Sub-agents inherit it**, as they do `compaction`: a field the parent run resolved (from its request or its agent's block) wins, and the child's own block fills what the parent left unset. A child whose definition sets `allow_overrides: false` keeps its own block.
- Not yet applied: OpenAI's `prompt_cache_key` and explicit breakpoints, Ollama's `keep_alive` (later phases of RFC IL). The stateful loop (`context.mode: stateful`) rebuilds its conversation on every call, so it caches the system prompt alone.

## Prompt caching usage and `pricing:`

Every call's usage splits the prompt into disjoint buckets, the same way for every provider (RFC IL):

| Field (SSE usage event / ledger) | Meaning |
|---|---|
| `input_tokens` | The uncached remainder of the prompt. OpenAI, DeepSeek, vLLM, Gemini and Ollama report a prompt total that includes the cached part; loomcycle subtracts it. |
| `cache_read_input_tokens` / `cache_read_tokens` | Tokens read from the provider's cache. |
| `cache_creation_input_tokens` / `cache_creation_tokens` | Tokens written to the cache, all TTLs. |
| `cache_write_5m_tokens`, `cache_write_long_tokens` | The writes split by TTL: 5 minutes, and the long TTL (Anthropic's 1h). A write whose TTL the provider does not report counts as 5m. |
| `cache_unknown` | The provider did not say how much of the prompt came from cache (an Ollama without `prompt_eval_cached_count`): the whole prompt is in `input_tokens`, and the cache fields read 0 for "not reported", not for "no hit". |

The prompt is `input + cache read + cache write`; this is what the token budgets and the loop's context footprint count. `GET /v1/runs/{id}`, the gRPC `Usage` and `AgentUsage` messages and `GET /v1/_usage` carry `cache_write_long_tokens` beside the other buckets.

`pricing:` bills each bucket once, per 1M tokens:

```yaml
pricing:
  currency: USD
  models:
    "anthropic/claude-sonnet-4-6": { input: 3, output: 15, cache_write: 3.75, cache_write_long: 6, cache_read: 0.3 }
    "ollama-local/qwen3":          { input: 0, output: 0 }   # self-hosted: a genuine zero
```

`cache_write` prices the 5-minute writes and `cache_write_long` the long-TTL ones. A cache price left out (or 0) falls back rather than making the bucket free: `cache_read` and `cache_write` to `input`, `cache_write_long` to `cache_write`.

List `cache_read` and `cache_write` (and `cache_write_long` if you use 1h writes) for every Anthropic model in `pricing:`: an unlisted cache price bills at the `input` price, which overstates the cost of cache reads about tenfold.

The OpenAI-compatible `/v1/chat/completions` keeps OpenAI's contract: its `prompt_tokens` is the whole prompt, with the cached part in `prompt_tokens_details.cached_tokens`. The OpenTelemetry GenAI figures (`gen_ai.usage.input_tokens`, the `gen_ai.client.token.usage` input point) also count the whole prompt, as the semantic convention asks; `loomcycle.input_tokens` and the `loomcycle.tokens` input series are the uncached bucket.
