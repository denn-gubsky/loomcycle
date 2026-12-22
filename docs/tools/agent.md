# The `Agent` tool — sub-agent spawning (v0.4.0)

[Tools and tool policy](../TOOLS.md)

The `Agent` built-in lets a parent agent spawn a child run by name:

```json
{"name": "researcher", "prompt": "Investigate X and return JSON …"}
```

**Auto-registration.** Unlike other built-ins, `Agent` is registered automatically by the HTTP server (it has to close over the server's own sub-run runner). It still respects per-agent `tools` — only agents that list `Agent` in their YAML can spawn children.

**What the child inherits from the parent (via ctx):**

- `user_id` — sub-agents bill to the same user.
- `parent_agent_id` — written to the child's run row; powers cascade-cancel.
- **Caller-authoritative host policy** (`allowed_hosts` + `web_search_filter`) — the parent's per-call host narrowing flows into the child. Without this propagation, sub-agents would silently fall back to the operator's static `LOOMCYCLE_HTTP_HOST_ALLOWLIST`, which usually excludes localhost callbacks. The fix landed in v0.4.0; see `internal/api/http/server.go runSubAgent` and `internal/tools/tool.go HostPolicy`.

**What the child does NOT inherit:**

- Tool allowlist — the child's `tools` is its YAML definition, narrowed only by the operator's enabled set. Parents cannot widen.
- Session — sub-agents get a fresh session.
- Tenant — inherited only for `user_id` purposes; multi-tenant isolation rules apply equally.

**Recursion cap.** `LOOMCYCLE_MAX_AGENT_DEPTH`, default 5, from 1 to 16. A top-level run is depth 0. An agent at depth N, the limit, starts no child (`spawn`, `parallel_spawn` and `open` are refused), so the deepest agent is at depth N and a chain holds at most N+1 agents. A team walk counts as one level. A refused call returns an `IsError: true` tool_result so the parent can decide to retry / fall back / give up.

**Failure mode is a tool error, not a run failure.** A sub-agent that crashes, times out, or rejects its input returns an `IsError: true` tool_result. Loomcycle does NOT tear down the parent on a child failure — the parent sees the error and decides what to do.

**A child cut at its output limit is reported cancelled.** When the provider stops a child's answer at the model's output limit (`stop_reason` `max_tokens`), its run is recorded completed, but its parent is told the child was cancelled: a blocking `spawn` gets an error naming `stop_reason=max_tokens` and saying the answer was cut, with what the child wrote before the cut after it; a `result: "object"` spawn gets `status: "cancelled"`, `stop_reason: "max_tokens"` and the partial text in `final_text`; a `parallel_spawn` row is `ok: false` with `status: "cancelled"` and an `error` naming `stop_reason=max_tokens`; a poll row is `state: "cancelled"` with `status: "max_tokens"`. Before this, such a child read as completed, even with an empty answer. A child that finishes normally is reported as before. A child the provider stopped on `refusal`, `model_context_window_exceeded` or `content_filter`, or on one of Gemini's finish reasons other than a natural stop (`safety`, `recitation`, `other`, `blocklist`, `prohibited_content`, `spii`, `malformed_function_call` and the rest; see [PROVIDERS.md](../PROVIDERS.md)), is reported the same way, with that stop reason in place of `max_tokens` (on a poll row, as its `status`). Other stop values a driver passes through unmapped are reported as before.

**A resident child's turn cut at its output limit is marked as cut.** When the provider stops a resident child's turn at the model's output limit, `open`, `send`, `poll` and `cancel` return an error saying the turn was cancelled because its answer was cut (`stop_reason=max_tokens`), with what the turn wrote after it; a poll row reads `state: "cancelled"`, `status: "max_tokens"`. The child stays open for its next `send`. A resident turn, or a team walk's member, that the provider stopped on any of the other stops above is handled the same way, with that stop reason named. This holds for a stateful (`context.mode: stateful`) resident child too. A resident child whose run has ended on such a stop is read back marked after it leaves the registry, and from its run row on another replica. A turn it parked after is marked only on the replica that holds it: that stop reason is not stored.

References: `internal/tools/builtin/agent.go`, `internal/api/http/server.go runSubAgent`, `internal/api/http/agent_subagent_test.go`.
