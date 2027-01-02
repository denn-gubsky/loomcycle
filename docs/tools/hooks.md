# Tool-use hooks (v0.7.x+)

[Tools and tool policy](../TOOLS.md)

Middleware around an agent's tool dispatch and its run. An agent's definition attaches hooks — per tool (a `tools:` entry `{name, hooks: {pre, post, post_failure}}`) and per agent (`hooks:` for run events and all-tool events) — as inline webhooks `{name, url, fail_mode, timeout_ms, headers, root_metadata_keys}` or HookDef names (`gate`, `gate@3`). A run takes its agent's hooks verbatim when it starts and fires exactly those; there is no global registration. An agent inside a run cannot add, change or drop the hooks of an agent or a team it writes. See the `hooks` help topic (`Context op=help topic=hooks`) for the full shape.

The canonical use case is **wrapping untrusted content** from `WebFetch` / `HTTP` / MCP results in trust-boundary markers so a downstream LLM treats payloads as data rather than instructions. Other shapes the seam supports: per-tool quotas, audit logs, content sanitisation, soft-deny patterns ("you tried to fetch X; here's a redacted version instead"), OTEL spans tied to tool invocations.

## Ordering

A tool's own hooks run before the agent-level ones, each in listed order; `post` chains run in reverse (middleware nesting). A HookDef reference resolves in the definition's tenant, then the shared tenant; one that cannot be resolved stops the run before any model call. Only an operator may change a shared (no-tenant) HookDef.

## Webhook payload

A webhook hook is a `POST` of JSON to its `url`, with the hook's configured `headers`. A header value may be a `$cred:`, `$ghapp:` or `$oauth:` reference, resolved per call. **The credential is sent only when its `allowed_urls` cover the hook's `url`, whoever wrote the hook and wherever it is attached** (a HookDef, or an inline webhook of an agent, a team or a channel, yaml included). A definition that names one with no list, or with a list that does not cover the `url`, is refused when it is saved. Every call checks again; when the check fails, the hook is not called and its `fail_mode` decides (`docs/CREDENTIALS.md` "A hook's header credential needs `allowed_urls`"). In a HookDef, a non-admin author may name only a tenant-level credential its own tenant already holds. A hook attached on a run request may not carry one. A literal value in a HookDef's headers is masked in every read of the definition ([what a member reads](../security/access-control.md)). Every payload names the hook and the run it fires in; none carries the agent's prompt or message history. The Go types in `internal/hooks/types.go` are authoritative, and the `hooks` help topic (`Context op=help topic=hooks`, source `internal/help/builtin/hooks.md`) documents every phase and every answer.

**`pre`**, before a tool runs:
```json
{
  "phase": "pre", "owner": "agent:company-researcher", "hook_name": "gate",
  "agent": "company-researcher", "user_id": "...", "agent_id": "...",
  "run_id": "...", "parent_run_id": "...", "root_run_id": "...", "iteration": 3,
  "tool_call": { "id": "...", "name": "WebFetch", "input": { "url": "..." } }
}
→ { "input": {...} }                                 // rewrite the input
→ { "deny": { "is_error": false, "text": "..." } }   // do not run the tool; this is its result
→ { "allow_hosts": ["careers.acme.com"] }            // widen hosts for this one call (opt-in, below)
→ {} or 204                                          // no change
```

**`post`** after every tool call, and **`post_failure`** only after a failed one (it runs before the `post` chain). The payload adds the result; on a failure `tool_result.error` carries its classification:
```json
{
  "phase": "post", "owner": "agent:company-researcher", "hook_name": "wrap",
  "agent": "company-researcher", "user_id": "...", "agent_id": "...",
  "run_id": "...", "parent_run_id": "...", "root_run_id": "...", "iteration": 3,
  "tool_call": { "id": "...", "name": "WebFetch", "input": {...} },
  "tool_result": { "is_error": false, "text": "...page body...",
                   "error": { "category": "...", "retryable": false } }
}
→ { "result": { "is_error": false, "text": "<untrusted>...</untrusted>" } }
→ { "additional_context": "..." }                    // appended to the result's text
→ {} or 204                                          // no change
```

**What the run was started for.** `root_run_id` is the run at the top of the tree (the run itself when nothing spawned it). A hook that lists `root_metadata_keys`, at most 16, also gets `root_metadata`: those keys of the metadata the top run was started with, and no others. See the `hooks` help topic for its limits.
```json
"root_run_id": "r_1", "root_metadata": { "project": "atlas" }
```

A picture in a tool's result is not sent to a post hook. It is dropped when the hook answers `is_error: true`. An MCP server's picture (`image_results: model`) is also dropped when the hook changes the text.

**Run hooks** (`agent_start`, `agent_stop`, `subagent_start`, `subagent_stop`, `pre_compact`, `post_compact`, `run_end`) receive the same identity fields plus what the phase is about: `final_text` and `stop_reason` for `agent_stop`, `subagent` and `subagent_run_id` for the sub-agent phases, `status` and `error` for how a child or the run ended, and the token counts for a compaction. The `run_end` of a team walk also carries `walk`: the `team`, `def_id`, `started`, the `terminal` state of a completed walk, `board_chunk_id` and `board_scope` of a bound one, and its `labels`. They answer with `{"decision": ..., "reason": ..., "additional_context": ...}`: `agent_start`, `subagent_start`, `subagent_stop` and `pre_compact` may `deny`; `agent_stop` may `block` (the reason goes back to the model) or `hold` (the answer waits for a person's review). `post_compact` and `run_end` only observe.

**`channel_publish`** hooks belong to a channel, not an agent (`owner` is `channel:<name>`). They receive the message (`channel`, `scope`, `message_id`, `published_at`, `attempt`, `body`) and answer `release` (optionally with `updated_body`), `drop` or `hold`.

Each replica decides up to 32 messages at once, at most 4 of one channel and at most 16 of one tenant. One tenant's slow or silent hook therefore cannot hold back other tenants' messages, and a message that waits for its channel or its tenant takes none of the 32 places. A tenant with no message being decided gets the next free place. Two tenants with silent hooks can still fill all 32; a third then waits for one call to end, at most the hook's timeout. On a channel the operator declared, all tenants share its 4. A message that waits for a person's answer takes no place.

## Signed deliveries

A HookDef's http body may name `signing_secret: "$cred:<name>"` (a literal is refused; a non-admin must name a tenant-level credential of its own tenant that covers `body.url`). Every call then carries `X-Loomcycle-Signature: t=<unix>,v1=<hex HMAC-SHA256 of t + "." + raw body>`, and its body carries `delivery_id` beside `owner` and `hook_name`. Only the body is signed: verify over the raw bytes, refuse a `t` more than 300 s from your clock, then parse the body and dedupe on its `delivery_id` (keep each id at least 300 s; a channel hook's retry of the same message keeps it, re-signed with a new `t`) and identify the hook by its `hook_name` / `owner`. `X-Loomcycle-Delivery` and `X-Loomcycle-Hook` are unsigned convenience copies a replayer can change — never dedupe or authorize on them. Give each receiver its own signing secret so a delivery captured at one cannot be replayed to another. The secret resolves per call like a header credential, so rotation needs no restart; one that does not resolve fails the call, which is never sent unsigned. The three header names are reserved — a hook's `headers` cannot set them. `verifyLoomcycleDelivery` (`@loomcycle/client`) and `verify_loomcycle_delivery` (Python) verify and return the body's identity; see *Verifying a delivery* in the `hooks` help topic.

## Composition

- **Order**: a tool's own hooks run before the agent-level ones, each in the order the definition lists them. The first `deny` ends the `pre` chain.
- **Post chain**: reverse order (middleware nesting). Each hook sees the result the previous (inner) hook produced.
- Hooks within the chain run sequentially per tool call. The **parallel tool dispatcher** runs N tool calls in parallel, and their hook chains fire in parallel too, so a webhook server must handle concurrent calls.

## Failure modes

- **`fail_mode: "open"`** *(default)*: webhook timeout / 5xx / network error → original input or result passes through unchanged. Right for telemetry-shaped hooks where the hook should never block tool dispatch when the registering app is down.
- **`fail_mode: "closed"`**: webhook timeout / 5xx / network error → tool fails with `IsError: true`. Right for security-shaped hooks (injection scanners) where a down hook would let bypassed payloads through.

## Trust-boundary invariants

- Hooks run **after** the policy layer (`tools` / `allowed_hosts`). Hooks may narrow further or rewrite content. The **only** exception is the per-call host-widening capability below, which requires explicit operator opt-in.
- Hooks **cannot** tear down the agent run. The worst they can do is short-circuit one tool call with a synthetic `IsError: true` result.
- Webhook payloads include `agent_id` and `user_id` for correlation but **do NOT** include the agent's prompt or message history.

## Per-call host widening (v0.8.17)

A Pre-hook can grant the model permission to fetch a hostname that's *not* on the operator's static `LOOMCYCLE_HTTP_HOST_ALLOWLIST` and *not* on the runtime caller's `runRequest.allowed_hosts`. The grant is **per-tool-call** — scoped to exactly one `Execute()`, never cached server-side, never inherited by sub-agents.

This solves the dynamic-discovery problem: `job-searcher` finds a job posting on a site nobody pre-enumerated; the calling service's hook checks its own per-user allowlist + reputation oracle + business rules and approves the URL on the spot.

### Opt-in (operator yaml only)

```yaml
hooks:
  permit_host_widen:
    # entries are "[tenant:]owner": bare = the shared tenant ""; "tenant:owner" = that tenant only.
    owners: ["jobember:jobs-search-web"]
```

The yaml is the only source of this list.

- **Exact match on the `(tenant, owner)` pair**, where `tenant` is the hook's authoritative `Hook.Tenant` (`""` for an operator/global hook or a single-tenant deployment) and `owner` is its caller-supplied `Hook.Owner`. No globs. A bare entry omits the `tenant:` prefix and binds to `""`.
- **Why the tenant, not just the owner:** `Hook.Owner` is caller-supplied; only the tenant is authoritative (stamped on register). Keying on owner alone would let a *second* tenant register a hook with a permitted owner string and widen hosts for its own runs — escaping the operator floor. `(tenant, owner)` confines a grant to the tenant the operator named. (RFC AF follow-up.)
- Without a matching entry, ANY hook's `allow_hosts` field is silently dropped at the dispatcher (with a `hooks: pre ... dropping grant` WARN log + counter increment via `Dispatcher.Stats().HostWidenDenied`). The model and the runtime caller cannot enable this — only the operator yaml can.
- **Caller-authoritative mode interaction**: when `LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE=true`, a permitted hook STILL widens on top of the caller's authoritative list. Operator yaml is the floor for *behaviors* (including hook delegation), not just for the static host list.

### Wire shape

A Pre-hook returns an optional `allow_hosts` field alongside the existing `input` / `deny`:

```json
{
  "input": {...},
  "deny": {"is_error": true, "text": "..."},
  "allow_hosts": ["acme.com", ".trusted-cdn.com"]
}
```

### Matching semantics

Intentionally **stricter** than the operator allowlist:

- `"acme.com"` (no leading dot) → **exact hostname match only**. Won't widen `careers.acme.com`.
- `".acme.com"` (leading dot) → **suffix-match** (matches `acme.com` AND any subdomain). Symmetric with the operator-list shape.

This lets cautious hook authors be surgical ("approve only the literal URL the model asked about") while supporting the broader case via the leading-dot opt-in.

### Composition

- Multiple permitted-owner hooks contributing `allow_hosts` in one chain → the dispatcher returns the **deduplicated UNION** (case-insensitive on hostname).
- A `deny` anywhere in the chain **discards all prior** `allow_hosts` grants (we don't carry policy widenings into a denied call — confused-deputy hardening).
- Order of `AllowHosts` in the outcome is first-seen across the Pre chain.

### Audit event

The loop emits one `EventHostWidened` per dispatched call where widening fired:

```json
{
  "type": "host_widened",
  "host_widening": {
    "tool_call_id": "lc-0-0",
    "tool_name": "WebFetch",
    "url": "https://acme.com/careers/123",
    "hook_owner": "jobs-search-web",
    "hook_name": "url-gate",
    "hosts_added": ["acme.com"]
  }
}
```

Persisted to the `events` table via `makeRecordingEmit` like every other typed event. Operators audit confused-deputy patterns by joining on `tool_call_id` and comparing the requested URL's host to the granted `HostsAdded` — if they're always identical for one owner, the hook is probably echoing model input without independent validation.

Aggregate counters via `Dispatcher.Stats()`:

```go
type DispatcherStats struct {
    HostWidenPermitted int64 // grants honoured
    HostWidenDenied    int64 // grants dropped (owner not in permit list)
}
```

### SECURITY — confused-deputy hazard

The Pre-hook's `tool_call.input` is **model-generated and untrusted**. A naive hook that echoes `input.url`'s hostname back as `allow_hosts` literally lets the model widen its own allowlist. **Validate independently** — against the user's own preferences, a per-tenant allowlist, a domain-reputation service, your own business rules. Never trust the URL the model is asking about as authority for whether the URL should be approved.

### Known limitations (v1)

1. **Redirect to a new unknown host within a single fetch** is NOT re-validated by the hook. The extras attached pre-dispatch cover the entire tool call (initial URL + all redirects), so a redirect to a hostname the hook *did* approve up-front works. But a redirect to a brand-new host nobody approved fails. Practical workaround: hooks for redirect-heavy use cases (job boards proxied through ATS trackers) should approve the likely redirect targets too.
2. **Dial-time private-IP block is NOT bypassable.** Even if `allow_hosts` includes `localhost`, the host's resolved private IP is still blocked unless the operator separately opted in via `HTTPPrivateHostAllowlist`. This is a separate, orthogonal trust boundary — hooks widen at the hostname layer, never at the IP layer.
3. **Sub-agents do NOT inherit a parent's widening.** Per-tool-call scope means the grant evaporates the moment Execute() returns. If a sub-agent needs the same widening, the same hook needs to be registered against the sub-agent's name (via the hook's `agents:` glob).
4. **No server-side caching.** Every WebFetch to a hostname outside the static list triggers a fresh callback. Hooks should cache client-side if their decision is stable for the user/tenant.

References: `internal/hooks/`, `internal/api/http/hooks.go` (registration routes), `internal/loop/loop.go::dispatchOneTool` (chain invocation), `internal/config/config.go::HooksConfig` (operator opt-in shape), `internal/tools/builtin/httptool.go::hostAllowedExtras` (matcher).
