# Suggested next message

[All configuration pages](../CONFIGURATION.md)

An interactive run can suggest what its operator is likely to type next (RFC IS). When the run has answered and parks, it makes one more model call that predicts the next message, and sends the result as a `prompt_suggestion` event. A chat client shows it as grey text in the empty input; the operator takes it or types something else. Nothing is ever sent on its own.

It is off by default, because each suggestion is a paid model call.

```yaml
agents:
  assistant:
    suggestions:
      enabled: true    # default false
      max_words: 12    # 2..30, default 12: a longer suggestion is dropped
```

- **Where it is set.** In the yaml `agents:` map and through AgentDef create/fork. It is not a frontmatter key: in a `.md` file it does nothing. It is not part of the definition's `content_sha256`, and sub-agents do not inherit it. The `chat` bundle's agents carry the block with `enabled: false`; set `enabled: true` on `chat/medium` or `chat/local-small` in your own config to turn it on.
- **Per run.** `suggestions` is also a field of `POST /v1/runs` and `POST /v1/sessions/{id}/messages`, of the gRPC `RunRequest`/`ContinueRequest`, and of the `@loomcycle/client` and Python adapters. It merges per field over the agent's block. A run may turn suggestions off. It may turn them on only for an agent that has the block; otherwise it is refused (400 / `INVALID_ARGUMENT`) naming `suggestions`. It is set when the run starts, not by a retune, and a resumed run keeps it. The children of a batch ignore it, and the MCP `spawn_run`/`spawn_runs` do not take it. A token or agent locked to its definition refuses it, `enabled: false` included ([token](token-limits.md#locking-a-tokens-per-run-settings) and [agent](token-limits.md#locking-an-agents-per-run-settings) locks); `skip_suggestion` (below) works under either lock.

**The event.** It follows the park's `awaiting_input`, on the run's stream:

```json
{"type": "prompt_suggestion", "prompt_suggestion": {"text": "run the tests again", "since_turn": 7}}
```

A new park, or any input, makes the last suggestion stale. A suggestion is never stored: it is not in the transcript, a snapshot or a replay. A client that re-attaches with `GET /v1/runs/{id}/stream` gets the current one again, but only from the replica that runs the run.

**What the client says back.** Two optional fields of `POST /v1/runs/{id}/input`, beside `text` or `content`:

| Field | Meaning |
|---|---|
| `suggestion_used: true` | This message is the suggestion shown. It resets the count of unused ones (below). |
| `skip_suggestion: true` | Make no suggestion at the next park. Send it with each message while the person has suggestions turned off. |

**When a park makes no call:**

- the run is not interactive, or is `stateful` (`context.mode: stateful`, as `chat/local` is), or runs on the `code-js` provider;
- the agent has an `output_format`;
- the last message carried `skip_suggestion`;
- the last turn did not end in an answer, or was served by a fallback provider;
- the run's owner is over a soft or hard token budget;
- the operator left 20 suggestions in a row unused: the run then asks at every other park until one is used.

**When a call shows nothing.** New input, a cancel, a pause or a compaction stops the call. So does its timeout, `LOOMCYCLE_SUGGESTION_TIMEOUT_MS` (15 seconds by default). A reply is dropped when it is empty, longer than `max_words` or 200 characters, more than one sentence, written in the assistant's voice ("Would you like…"), or the same as the operator's last message or the last unused suggestion. When the next message is not clear, the model is told to answer with nothing. So a client must treat a park without a suggestion as normal.

**What it costs.** The call is the run's next request with one short instruction added: same provider, model and effort, and at most 256 output tokens. The conversation is therefore read from the provider's cache where the provider has one ([prompt caching](prompt-caching.md#prompt-caching-the-conversation)). In our measurements one suggestion cost about 15–20% of a turn on Claude Sonnet and 25–30% on `deepseek-flash`. On `ollama` and `ollama-local` the call turns thinking off, since a local reasoning model would spend the 256 tokens on its trace. The tokens are charged to the run and count against its token budgets; the usage ledger and `loomcycle.model.purpose` name the call `suggest`.

---
