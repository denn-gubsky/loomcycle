---
name: hooks
description: Tool-use and run hooks — webhooks or JavaScript bodies an agent's definition carries, per tool and per agent, that wrap its tool calls and its run's start and finish. Pre-hooks rewrite/deny/widen a tool call before it runs; post-hooks rewrite the result or add context; agent_start may deny a run or add to its prompt; agent_stop may send an answer back or hold it for a person; a code hook can ask an operator and decide on the answer. Attached in the AgentDef (inline webhooks or HookDefs), fail-open vs fail-closed, opt-in per-call host-widening.
---

# Tool-use hooks

A tool-use hook is an **HTTP webhook, or a JavaScript body (see *Code hooks*
below), that an agent's definition attaches and the agent loop calls around
its matching tool calls**. A `pre` hook runs
*before* the tool, and can rewrite the input the tool sees, deny the call
with a synthetic result the model receives instead, or (when explicitly
permitted) widen the host allowlist for that one call. A `post` hook runs
*after* the tool and can rewrite the result before the model sees it.

## Why a webhook seam, not a code change

The obvious alternatives are worse for the problem hooks solve — injecting
**cross-cutting policy or observability around tool calls from a system
loomcycle doesn't own**:

- **Editing the agent or forking loomcycle** couples one app's policy
  (an injection scanner, a DLP filter, a per-tenant audit log) into the
  shared runtime. Hooks keep that policy in the app that serves the webhook, reachable
  over HTTP, with no loomcycle redeploy.
- **A man-in-the-middle proxy** in front of each MCP server sees the wire
  call but not the loomcycle context (which agent, which run, which user)
  and can't short-circuit with a model-visible synthetic result.

A hook sees `(agent, tool, input)` plus correlation IDs, runs at the exact
dispatch boundary, and composes with the operator's static policy instead
of replacing it.

This is distinct from two things it's easy to confuse it with:

- **`on_complete` schedule hooks** (see `scheduled-runs`) fire *after a
  whole run* and deliver to `channel.publish` / `memory.set` / `mcp.call`.
  Tool-use hooks fire *around each tool call*. Different feature, different
  config.
- **MCP tools / the LocalAPI gateway** *add* capabilities to an agent.
  Hooks *wrap* the capabilities it already has.

## Attaching hooks to an agent

A run carries its hooks: it takes them **verbatim from its agent's
definition** when it starts, and fires exactly those. There is no global
registration — an agent with no hooks runs with none, and one agent's hooks
never fire on another agent's run.

A tool's hooks belong to that tool's entry in `tools`; the agent's own `hooks`
hold the run events and tool events for every tool:

```yaml
agents:
  researcher:
    tools:
      - Read
      - name: WebFetch                       # this tool's own hooks
        hooks:
          pre:
            - deny-internal                  # a HookDef (the active version)
            - { name: url-gate, url: "https://app.example/hooks/url-gate", fail_mode: closed, timeout_ms: 800 }
          post:
            - { name: content-scrubber, url: "https://app.example/hooks/scrub", fail_mode: closed }
    hooks:                                   # the agent's own: run events, and every tool
      agent_stop: [cite-sources@3]           # a HookDef pinned to version 3
      post: [redact-secrets]
```

The same shape goes in an AgentDef overlay (`tools` entries as
`{name, hooks}`; stored as the tool name plus a `tool_hooks` entry).

- An entry is a **HookDef name** (`gate`, or `gate@3` pinned) or an **inline
  webhook** `{name, url, fail_mode, timeout_ms, headers, root_metadata_keys}` —
  `name` required; it names the hook in the payload and in `hook_decision` events.
- **Secrets go in `headers`, as credentials** — never in the URL or a literal
  value, which would sit in the agent's definition for anyone who can read it.
  A header value may name a credential, `$cred:<name>` (see `credentials`),
  resolved for the run each time the hook is called:
  `headers: {Authorization: "Bearer $cred:hook_secret"}`. A credential that
  does not resolve for the run fails the call (never sent as the literal
  reference), and the hook's `fail_mode` decides. A HookDef's `http` body takes
  the same `headers`.
- **A header credential is sent only to a URL its `allowed_urls` cover**,
  whoever wrote the hook and wherever it is attached. One with no
  `allowed_urls`, or whose list does not cover the hook's `url`, is refused
  when the definition is saved, and checked again at each call: then the hook
  is not called, and its `fail_mode` decides. A hook sends a credential over
  https only. In a HookDef, a non-admin may name only a tenant-level
  credential that its own tenant already holds.
- A tool's hooks may use only `pre`, `post`, `post_failure`, and only for a
  tool the agent has; a HookDef under an event it does not answer is refused.
  These are checked when an AgentDef is saved, and again when a run starts.
- A HookDef reference resolves in the tenant that owns the definition, then in
  the shared tenant — never in the run's tenant, so a tenant cannot replace an
  operator's hook by naming its own the same.
- **A hook that cannot be resolved stops the run before any model call** (a
  deleted or retired HookDef, say): a gate the definition names must not
  silently be missing.
- **A run may add hooks**, never remove one: `hooks` and `tool_hooks` on the
  run request (`POST /v1/runs`, a continuation, `spawn_run` / `spawn_runs`, the
  gRPC `hooks_json`, the adapters), in the same shapes. They sit outside the
  agent's own — a `pre` hook added to a run runs before the agent's gates,
  which decide on what it made of the input; a `post` hook added to a run sees
  the result after the agent's own post hooks (a redaction) — resolve in the
  run's tenant, and never widen hosts. An added webhook's headers cannot name
  a credential, and it cannot list `root_metadata_keys` (use a HookDef); a
  `tool_hooks` entry must name a tool the agent has, or the run does not start.
  A resumed run keeps what it added.
- **A run keeps the hooks it started with.** When it starts it records which
  HookDef version each reference found (and a fingerprint of its agent's own
  hooks, not their content). Resumed after a pause, it fires those: a newer
  version promoted meanwhile does not replace them. If its agent's hooks were
  changed, or a HookDef version it started with was deleted, the resumed run
  stops with an error saying so rather than continuing under other hooks.
- A sub-agent fires its own definition's hooks, not its parent's — plus
  everything its parent run added.
- **A team adds hooks too.** A TeamDef state's `hooks` / `tool_hooks` are added
  to every run it starts (its agent, each fan-out member, its consolidator),
  outside the agent's own as a run request's are, and reach those runs'
  sub-agents. They are the TeamDef's, not the caller's: they resolve in the
  tenant that owns the TeamDef (`owner: team:<name>`), and a resumed run keeps
  them as they were. Like an agent's own, a state's `pre` hook may widen hosts
  only when an operator wrote the TeamDef and the permit list names it (below).
  A TeamDef's top-level `hooks` belong to the walk itself and take only
  `run_end`, fired when the walk ends (`owner: team:<name>`); one that cannot be
  resolved stops the walk before it starts.
- The payload's `owner` says where a hook came from (`agent:<name>`,
  `team:<name>`, or `run` for a run request's).

## Hook definitions (HookDef)

A **HookDef** is one hook stored once and versioned, so it can be named
wherever it is used instead of copied into each definition: the event it answers, the
tools it matches, its body, its fail mode and timeout.

```json
{ "op": "create", "name": "net/deny-internal",
  "overlay": {
    "description": "Blocks fetches of internal hosts.",
    "event": "pre",
    "match": { "tools": ["WebFetch", "HTTP"] },
    "body": { "kind": "http", "url": "https://hooks.example/gate" },
    "fail_mode": "closed",
    "timeout_ms": 800 } }
```

- `event` uses the phase names above (`pre`, `post`, `post_failure`,
  `agent_start`, `agent_stop`, `subagent_start`, `subagent_stop`,
  `pre_compact`, `post_compact`, `run_end`) or `channel_publish` (see *Channel
  hooks*); `match.tools` is for the tool events only.
- `body.kind` is `http` (a `url`) or `code-js` (a `code` body defining
  `hook(ev)`, see *Code hooks*). A code body is compiled when it is saved, and
  is refused unless the server enables code hooks.
- `body.signing_secret` (http only) names a credential, `"$cred:<name>"`, that
  signs every call — see *Verifying a delivery*. A literal secret is refused.
  Unless you are an admin, it must be a tenant-level credential of your own
  tenant, and one restricted by `allowed_urls` must cover `body.url`.
- A literal value in `body.headers` is answered to nobody: `get`, `list` and
  the answer of a write show `[literal value hidden by loomcycle]` instead, in
  every version. `$cred:` and `${...}` references are shown as written; prefer
  them. Send the mask back in a `fork` to keep the stored value; anywhere else
  it is refused. Only an operator may fork a stored literal to another `url`.
  The `url` itself is not masked: keep secrets out of it.
- `root_metadata_keys` lists keys of the top run's metadata to send (see *What
  the run was started for*). Not for `channel_publish`.
- `description` is what someone the hook stops is told about it; the body and
  URL are never shown to them.
- Ops: `create` (promotes), `fork` (each top-level overlay field replaces the
  parent's; `null` clears it; does not promote), `get` (by `def_id`, or `name`
  for the active version), `list`, `promote`, `retire`, `verify`, `delete`
  (every version of the name).
- Names are segments of `A-Z a-z 0-9 _ -` joined by `/`; they cannot contain
  `@` or `:`.
- A HookDef belongs to its tenant: another tenant's reads back as not found,
  and a fork's parent must be your own tenant's.
- A shared HookDef — one written with no tenant, which every tenant's
  definitions fall back to — may only be created, forked, promoted, retired
  or deleted by an operator.
- Retiring or un-retiring the ACTIVE version changes what every reference to
  the name in the tenant gets, so it is held to the same rule as `promote`:
  only the name's holder or an operator, and inside a run only a hook a run
  of the same subject promoted. Another version is retired freely.

Surfaces: `POST /v1/_hookdef` (and `GET /v1/_hookdef/names`), the MCP tool
`hookdef`, the gRPC `HookDef` RPC, and the TS / Python adapters (`hookDef` /
`hook_def`). It is never an agent tool — no agent can write the hook that
gates it.

A HookDef on its own fires on nothing: it is attached by naming it from an
agent's definition (above).

## What a hook can return

A `pre` webhook response (`PreHookResult`) — any field may be set, and an
empty body / `204` passes the call through unchanged:

- `input` — the tool runs with this input instead of the model's.
- `deny` — the tool does **not** run; this `{text, is_error}` payload
  becomes the synthetic `tool_result` the model sees.
- `allow_hosts` — hostnames this hook approves for **this one call** (see
  host-widening below); opt-in and gated.

A `post` webhook response (`PostHookResult`): `result` replaces the tool
result, `additional_context` is appended to the result's text, or an empty
body passes it through. A `post` hook sees every result, failed or not; a
`post_failure` hook runs only when the tool failed, before the `post` chain,
with the failure's classification in `tool_result.error`.

When several hooks match, they run in the order the definition lists them — a
tool's own hooks before the agent-level ones — and `post` hooks run in reverse
(classic middleware nesting: the outer hook sees what the inner ones did). The
same order holds for the run hooks below.

## Verifying a delivery

A webhook receiver cannot otherwise tell a call from loomcycle from anyone
else's POST. A HookDef whose http body names a `signing_secret` signs every
call it makes, and the receiver checks it:

```
X-Loomcycle-Signature: t=1760000000,v1=<64 hex digits>

{"phase":"pre","owner":"agent:researcher","hook_name":"net/deny-internal",
 "delivery_id":"7c0e2b6a-…", …}
```

- **What is signed:** `v1` is the hex HMAC-SHA256, keyed by the secret, of
  `t`, a `.`, and the **raw request body** — the exact bytes received. Only
  the body is signed, never a header. Verify before parsing: a body parsed and
  serialized again has different bytes and will not match.
- **Then read the body.** After the signature verifies, parse the body and
  act on what it says: `delivery_id` identifies the delivery, and
  `hook_name` and `owner` say which hook sent it.
- **Freshness:** `t` is when the call was signed, in unix seconds. Refuse a
  call whose `t` is more than **300 seconds** from your clock either way, so a
  captured call cannot be replayed later.
- **Dedupe on the body's `delivery_id`.** Within those 300 seconds a captured
  call can be sent again unchanged, so remember each `delivery_id` you handled
  for at least 300 seconds and answer a repeat as you did before. When
  loomcycle itself calls again for the same decision — a channel hook's retry
  on the same message — `delivery_id` stays the same and only `t` and the
  signature change. A run hook's calls are each their own delivery.
- **The headers are unsigned copies.** `X-Loomcycle-Delivery` repeats the
  body's `delivery_id` and `X-Loomcycle-Hook` its `hook_name`, for logs and
  routing. Anyone replaying a call can change them without breaking the
  signature, so never dedupe on them and never decide which hook called from
  them.
- **One secret per receiver.** A delivery signed for one receiver verifies at
  any other that holds the same secret. Give each receiver (or each hook) its
  own credential so a call captured at one cannot be replayed to another.
- **Fail closed:** a missing or malformed header, a stale `t`, a wrong MAC, or
  a body with no `delivery_id` is a refusal (`401`), with no reason given.
  Compare MACs in constant time.
- The secret is resolved for each call, so rotating the credential takes
  effect on the next call, with no restart. A call whose secret cannot be
  resolved is never sent unsigned: the call fails and `fail_mode` decides.
- `X-Loomcycle-Signature`, `X-Loomcycle-Hook` and `X-Loomcycle-Delivery` are
  loomcycle's: a hook's own `headers` cannot set them.

The adapters ship the check: `verifyLoomcycleDelivery(rawBody, header,
secret)` in `@loomcycle/client` and `verify_loomcycle_delivery` in the Python
package verify the signature and return the body's `delivery_id`, `hook_name`
and `owner` (`verifyLoomcycleSignature` / `verify_loomcycle_signature` are
the bare check). Remembering the ids you handled stays yours. The signature
is the same envelope loomcycle's own inbound webhooks verify.

Only a HookDef can sign. Hooks a run request adds cannot name credentials at
all, so they are never signed, and their bodies carry no `delivery_id`.

## What the run was started for

Every event of a run carries `root_run_id`: the run at the top of its tree, or
the run itself when nothing spawned it. A hook that lists `root_metadata_keys`
(in its HookDef, or on an inline webhook of an agent or a team) also gets
`root_metadata`: those keys of the metadata the top run was started with.

```json
{ "event": "pre", "match": { "tools": ["TeamDef"] },
  "root_metadata_keys": ["project"],
  "body": { "kind": "code-js", "code": "function hook(ev) { ... }" },
  "fail_mode": "closed" }
```

The event then carries, say, `"root_metadata": {"project": "atlas"}`.

- **Only listed keys are sent**, at most 16, each at most 128 bytes. There is
  no way to ask for all of them: a webhook may post to an outside address.
- **A key the top run does not have is left out**, and `root_metadata` is `{}`
  when it has none. A hook that guards something must refuse when its key is
  missing. Metadata that could not be read fails the call, and `fail_mode`
  decides, so a guard also needs `fail_mode: closed`.
- It is what the caller, the schedule or the webhook definition stated, never
  what a webhook took from its payload. Secrets in it are masked. Metadata over
  16 KiB is not kept, and neither is a no-trace run's: both give `{}`.
- **It binds the model, not the person.** Whoever starts the run states its
  metadata.
- Metadata belongs to one call. The next message of a chat is a new top run, so
  the client sends the metadata with each message.
- A team walk started outside a run is itself the top run and has no metadata:
  its members' hooks get `{}`.

## Run hooks

These phases are about the run rather than a tool call. They go under the
agent's own `hooks`, never under a tool.

**`agent_start`** runs once per run, after the prompt is composed and before
the first model call. A resumed run has already started, so it does not run
again. The payload is the run's identity (`agent`, `user_id`, `run_id`,
`parent_run_id`, `root_run_id`). The response:

- `{"decision": "deny", "reason": "..."}` — the run ends before any model
  call, failed with the reason;
- `{"additional_context": "..."}` — added to the prompt's user turn.

**`agent_stop`** runs each time the model finishes an answer, before the run
ends or waits for its next message. The payload adds `final_text`,
`stop_reason`, and — when the answer is a retry — `stop_hook_active` and
`stop_blocks`. The response:

- `{"decision": "block", "reason": "..."}` — the reason goes back to the model
  as a user turn and it answers again. A reason is required. More than 3 blocks
  in a row fail the run, naming the hook and its last reason, so a check that
  can never be satisfied cannot loop a run forever.
- `{"decision": "hold", "reason": "..."}` — the answer is held for a person's
  verdict, exactly as a run under review is held (`awaiting_review`, now with
  `held_by` naming the hook), and decided with the review verb: approve lets it
  through, reject with feedback sends it back, reject without ends it rejected.
  Disarming review does not release a hook's hold. A sub-agent the Agent tool
  started is held the same way: its parent's call waits on it, and the
  parent's stream carries a `subagent_hold` event (`state: "held"`, naming the
  child's `subagent_run_id`, where the verdict goes; then `"released"` with how
  the child ended). Such a child takes a verdict and nothing else — its parent
  drives it, so it cannot be steered or retuned. The hold has no deadline of
  its own: it lasts until someone rules on the child or the parent is
  cancelled (which cancels the child).
- nothing, or `{"decision": "allow"}` — the answer stands.

When several agent_stop hooks match, the first `block` wins and stops the
chain; a `hold` does not stop it, so a later hook may still block. A hook that
fails holds the answer if it is `fail_mode: closed`, and lets it through if
`open`. agent_stop hooks do not apply to a stateful run, whose product is its
state rather than an answer; the run says so.

**`subagent_start`** runs in the parent when it is about to start a child
through the Agent tool (one-shot, `parallel_spawn` or `open`); the hook is the
parent's, and the payload names the child in `subagent`. `deny` refuses the child
— the parent's Agent call gets the reason as an error, and the child is never
created; `additional_context` is added to the child's prompt.

**`subagent_stop`** runs in the parent after the child finished, before its
result reaches the parent. The payload adds `subagent_run_id`, `status`
(`completed` / `failed`), `final_text` and `error`. A child that stopped at
its iteration limit is `failed`, with the limit in `error` and its last answer
in `final_text`. `deny` refuses the result:
the parent gets the reason as an error and may try again. `additional_context`
is appended to the result. To send a child back to revise, give the child an
`agent_stop` hook: it fires on the child's own run (its `parent_run_id` names
the parent).

A resident child (`op=open`) hands its parent an output at every turn, not
once at the end, so `subagent_stop` runs on each: on what `open`, `send`,
`poll` and `cancel` return, with the child's state (`awaiting_input`,
`running`, …) as `status`; a turn that stopped the child at its iteration
limit is `failed`, with the limit in `error`. A refused output of a child
that is still open leaves it open; the parent may send again, or close it. A
refused output of a child whose run has ended — at its iteration limit, or
on a failure — was its last answer, and the refusal says the child has ended:
the parent opens a new one to go on.

**`pre_compact`** runs before a compaction summarizes the conversation.
`trigger` says what asked (`manual`, `auto`, `self`); `context_tokens` and
`window` the footprint. `deny` refuses it: a manual compaction
(`POST /v1/runs/{id}/compact`) gets a 409 with code `denied_by_hook`, before any
summary is made; an automatic one is recorded as a declined compaction with
reason `denied_by_hook`.

**`post_compact`** and **`run_end`** only report. `post_compact` gets
`trigger`, `before_tokens` and `after_tokens`; `run_end` gets `status`
(`completed` / `failed` / `cancelled` / `rejected`), `stop_reason`, `error` and
`final_text`, after the run's row is final. They run off the run's path, so
they never delay it, bounded at 30 s; their answer is ignored and a failure is
only logged. A run left without a process (after a crash, or a pause never
resumed) that is then ended by a cancel, or by a resume pass that will not
resume it, also reports its end: `cancelled`, with the reason and no
`final_text`, to the hooks it started with. One the stale-run sweep marks
failed never reaches run_end, and neither does a team walk ended that way for
the TeamDef's own hooks.

The `run_end` of a **team walk** also carries `walk`, which says what the walk
was about:

```json
"walk": {"team": "dev-team", "def_id": "tdf_1", "started": true, "terminal": "done",
         "board_chunk_id": "c1", "board_scope": "tenant", "labels": {"project": "p-17"}}
```

`started` is false for a walk that was cancelled, or refused, while it waited
in its walk group. `terminal` is the end state and is there only when the walk
completed. The board
fields are there only for a walk bound to a chunk, `labels` only when it has
some. A code hook reads `ev.walk`. The call is made once and not repeated after
a failure, so treat it as a hint and read `GET /v1/walks` for what is true.

A code hook returns the same shapes (`ev.event` is the phase name), and can
ask before deciding — an automated reviewer for the clear cases, a person for
the rest. A `post_compact` or `run_end` code hook may `notify` but not `ask`:
what it reports on has already happened.

## Code hooks

A HookDef's body may be `{"kind": "code-js", "code": ...}`: JavaScript that
loomcycle runs in-process, with no network round-trip and no tokens. A body
that does not compile is refused when the HookDef is saved. Who may store new
code is set by `LOOMCYCLE_CODEJS_AUTHORING`: once there has been more than one
principal, only the operator by default; anyone else gets `code_authoring_restricted` (see
**Who may store code** in the `code-agents` topic). (An inline hook in an agent's definition is always a webhook: code
lives in a HookDef, which is versioned and reviewable.)

```js
function hook(ev) {
  // ev: the payload a webhook would receive, plus ev.event —
  // "pre_tool_use", "post_tool_use" or "post_tool_use_failure".
  var url = ev.tool_call.input.url || "";
  if (ev.event === "pre_tool_use" && /\.internal\//.test(url)) {
    var a = Interruption.ask({question: "Let " + ev.agent + " fetch " + url + "?", options: ["allow", "deny"]});
    return a === "allow" ? {} : {decision: "deny", reason: "the operator declined"};
  }
  // Returning nothing lets the call through.
}
```

What the body returns:

- **pre:** `{decision: "deny", reason}` stops the call (the reason is what
  the model sees); `{updated_input}` rewrites the input; `{allow_hosts}` is
  the same gated per-call grant as a webhook's.
- **post / post_failure:** `{updated_output: {text, is_error}}` replaces the
  result; `{additional_context}` is appended to it. A picture in the result
  is not sent to the hook. It is dropped when the hook answers `is_error:
  true`, and, for an MCP server's, when the hook changes the text.

A field that does not apply to the phase, or a misspelt field, counts as the
hook failing, and `fail_mode` decides — a mistake is reported, not ignored.

The body runs in the code-agent sandbox (no fetch, require, filesystem, eval
or Function; a deterministic clock and RNG), and its **only tool is
`Interruption`**:

- `Interruption.ask({question, options, context, timeout_ms})` holds the
  tool call until an operator answers. It returns the answer, or `null` if
  the operator declined; a timeout or cancellation throws, so an uncaught one
  fails the hook. The question is a pending interrupt on the run, answered
  where any other is — by the run's own user, who is the main actor: a hook
  gates the agent, not the person who started it. (An isolated member sees and
  answers only its own runs' questions.) The hook asks under its own grant, so
  it works whether or not the agent itself may interrupt.
- `Interruption.notify({message})` informs without waiting.

Each ask runs the body again from the start, replaying the answers it
already has. So a body must decide only from `ev` and those answers, and a
global it sets does not survive to the next call. `timeout_ms` bounds each
run of the code: 50 ms by default, at most 1 s. The time an operator takes
to answer is not counted. A body may ask at most 16 times per call.

The sandbox bounds a body's **time, not its memory**. The time budget is
checked between instructions, never inside one built-in call, so the one-call
allocators are capped: a string from `repeat` / `padStart` / `padEnd` at 1 Mi
characters, an array from `Array(n)` / `Array.from` — and `join` / `fill` on
one — at 65,536 elements, an `ArrayBuffer` or typed array at 1 MiB. Past a cap
the call throws a `RangeError`. These caps are a backstop, not a memory limit:
a body that grows a string in a loop is bounded only by its time budget.
A built-in call that runs on past the budget, such as a regular expression that
backtracks, is left after about 2 seconds more: the hook has then timed out, and
the call keeps a processor core until it is done. At most 8 code
hook calls of a tenant run at once on a server, such calls included. A hook
over that waits up to 2 seconds and is then not run, and **a code hook that was
not run fails closed, whatever its `fail_mode`**: other bodies can cause it, and
a gate must not open because of them. Slow hooks cause it too, also on a server
with one tenant: while 8 calls run for 2 seconds or longer, further tool calls
with a code hook are denied, even where the hook is `open`.

The sandbox does not protect the server from a body that means harm: a hook body
can end the whole process, also while it is saved. Let only people you trust with
the server write hooks. What is limited and what is not:
[posture.md](https://github.com/denn-gubsky/loomcycle/blob/main/docs/security/posture.md).

A body stored before a limit existed can be over it (more than 2,000 operators in
one chain, very large regular expressions). It then fails on every call, and its
`fail_mode` decides: `open` lets the call through without the hook. The server
log has a warning for each such call that names the hook.

## Channel hooks

A channel can carry hooks of its own. They decide on **every message
published to it, by anyone** — an agent's `Channel.publish`, the admin
endpoints, MCP and gRPC, a webhook or schedule relaying to it, a Starter's
sink — **before any reader sees it**. The event is `channel_publish` (not to
be confused with the `channel_publish` SSE event a run emits when it
publishes): only a channel attaches it, and an agent's or a run's hooks refuse
it.

```yaml
channels:
  inbox:
    scope: global
    hooks:
      channel_publish:
        - screen                                   # a HookDef with event: channel_publish
        - { name: audit, url: "https://hooks.example/audit", fail_mode: closed }
```

A `_system/*` channel, a document's `documents/*` feed and a
`publisher: system` channel cannot carry hooks.

**What a publisher sees.** The publish succeeds and reports
`awaiting_hooks: true`: the message is stored but invisible to every
subscriber, peek and await until its hooks decide. A publisher cannot tell
from the result whether it will be delivered.

**The payload** a hook receives (webhook body, or `ev` in a code body):
`phase` (`channel_publish`), `owner` (`channel:<name>`), `hook_name`,
`channel`, `scope`, `scope_id`, `message_id`, `published_at`,
`published_by`, `origin` (`starter_sink` for a Starter's result), `attempt`
(this hook's calls for this message, from 1), and `body` — the message as the
previous hook in the chain left it. Nothing of the publisher's run is sent.

**What it returns** (an empty response releases the message unchanged):

- `{"decision": "release"}` — deliver it; with `"updated_body": {...}`,
  deliver that instead. The next hook sees the updated body.
- `{"decision": "drop", "reason": "..."}` — remove it. The first drop stops
  the chain.
- `{"decision": "hold", "reason": "..."}` — keep it from every reader and
  ask a person: "deliver it?", with the answers `release` and `drop` (see
  *Asks*, below).

A response that does not say one thing — an unknown decision, an
`updated_body` with a drop — is a failed hook, not a release.

**Asks.** A hold, or a code body's own `Interruption.ask`, is an ordinary
pending interrupt, filed under a run the message's first ask opens:
`hook:<name>` (the hook that asked), in the tenant whose definition carries
the hook, its user `_system`. That tenant's operators answer it the usual way
(the Web UI's interrupts, `POST /v1/runs/{run_id}/interrupts/{id}/resolve`,
MCP `interruption_resolve`); an isolated member, and every other tenant, never
see it. A message no hook asked about opens no run. The run records the
hooks' decisions, and ends when the message is decided.

- `release` lets the message go on to the next hook; `drop` drops it. An ask
  declined, or not answered within the Interruption timeout (and before the
  message's TTL runs out), drops it: a hold means a person must approve. With
  no Interruption timeout configured and no TTL on the message, a hold waits
  until someone answers.
- An answer is kept before it is acted on. A worker that picks the message up
  again — after a restart, or a lost lease — replays it rather than asking
  again; an ask still pending when its worker died is cancelled (resolved by
  `hook_restart`) and asked afresh, under the same run.
- While an ask waits, it gives up its concurrency slot: a person's time never
  holds up other messages.

**Order and repeats.** Each message goes through the hooks in the listed
order, one hook at a time. Messages are decided concurrently (4 per channel,
16 per replica by default), so a hook may be deciding several messages at
once, and **delivery order may differ from publish order**. If the channel's
hooks change while a message is part-way through them, it starts over in the
new chain. A hook may
be called more than once for the same message (after a failure, a restart or
a lost lease); `message_id` is the same each time.

**Failure.** A hook that fails open lets the message through. One that fails
closed keeps it waiting and retries with backoff, until its deadline —
15 minutes after publishing, and before
its TTL runs out — and then drops it with reason "hook unavailable". A
HookDef the channel names that no longer exists fails closed whatever its
`fail_mode` says: a gate must not vanish.

**With a hold.** A channel with hooks and `hold: true` runs its hooks first;
what they release lands in the hold for an operator to release, and the
operator's release decides when it is delivered. On a channel that does not
hold, a `deliver_at` is kept: a released message is delivered no earlier.

**Starter results are never lost.** A drop on a Starter's per-run result
(`origin: starter_sink`) delivers it as a `status: "error"` result instead, and
a rewrite keeps its `wave`, `wave_size`, `index`, `agent` and `run_id` — the
downstream fan-in counts one message per run.

**Decisions** are recorded on `_system/channel_hooks/decisions` at tenant
scope, in the tenant whose definition carries the hook (the operator's `""`
for a yaml channel): the hook, the decision, its reason, the channel and the
message id. Declare the channel (`publisher: system`) and read it with a
tenant-scoped peek (MCP `peek_channel`, gRPC `PeekChannel`). `/metrics` adds
`loomcycle_channel_hooks_in_flight` and
`loomcycle_channel_hooks_decisions_total{decision}`.

**Runtime channels carry hooks too.** A channel created at runtime (`POST
/v1/_channels`, MCP `channeldef`, the Web UI channel editor) takes the same
`hooks` map on create and update; an update with `hooks: {}` removes them. A
hook is checked when it is attached: a HookDef that does not exist in the
channel's tenant or the shared one, or answers another event, is refused
(400 `channel_hooks_invalid`). Hooks attached while the server runs none are
checked and kept, and skipped until channel hooks are on. A channel's descriptor shows its `hooks`, and
`held_count` / `awaiting_hooks_count` beside `message_count`.

**Whose hooks.** A channel's hooks belong to whoever defined the channel: an
operator's yaml channel's HookDef names resolve in the operator's tenant, a
runtime channel's in the tenant that created it — whoever publishes. Another
tenant's HookDef of the same name is never used in their place. A channel
hook's webhook headers resolve that tenant's credentials, never the
publisher's, and a tenant's webhook cannot reach a private address.

## Fail-open vs fail-closed

`fail_mode` decides what a webhook timeout / 5xx / network error means:

- **`open`** (default) — the original input or result passes through
  unchanged. A run that is cancelled while a hook is deciding still never
  runs the tool. Right for telemetry-shaped hooks: a down hook must never
  block tool dispatch.
- **`closed`** — the tool call fails with `is_error=true`. Right for
  security-shaped hooks (an injection or DLP scanner) where a down hook
  letting payloads through would be the bug.

One failure ignores `fail_mode`: a code hook the server did not run because too
many code bodies run already always counts as `closed`. On a channel this means
that the message is tried again until the deadline for its hooks, 15 minutes
after it was published, and then dropped.

A security check must be `fail_mode: closed`. Under `open`, whatever makes the
hook fail skips the check — and the model controls the input: an oversized
input, or one slow to scan, can make the hook time out on purpose. This matters
most for a code hook, whose default time budget is 50 ms and whose own default
fail mode is `open` like any hook's.

## Per-call host-widening (the one audited exception)

By default a hook can only **narrow** a call — it cannot reach past the
operator's static `allowed_hosts`/`tools` floor (CLAUDE.md trust
rule). The single exception is a `pre` hook's `allow_hosts`, and it is
**off unless the operator opts the hook in**:

```yaml
hooks:
  permit_host_widen:
    # entries are "[tenant:]name" — the tenant that owns the definition the
    # hook came from, and the hook's name. Exact match on both, no globs.
    owners: [acme:url-gate]
```

A bare `name` binds to the shared tenant `""` — the operator's own yaml. And
the grant counts only when the hook came from an **operator-authored**
definition (the operator's yaml, or an AgentDef or TeamDef written under an
operator token): a hook an agent's own definition carries never widens hosts,
whatever the list says, and neither does one a run request adds.

Only for such a hook does the dispatcher union that hook's
`allow_hosts` into a **ctx-scoped, this-call-only** extra list the
HTTP/WebFetch tools consult — no server-side cache, **not inherited by
sub-agents**. An un-permitted grant is dropped with a WARN
log + a `hooks_host_widen_total` metric. Matching is intentionally
stricter than the operator allowlist: a bare hostname is **exact-match**
(`acme.com` ≠ `careers.acme.com`); a leading-dot entry (`.acme.com`) is
suffix-match (host + subdomains).

**Confused-deputy hazard:** never derive `allow_hosts` blindly from the
tool input — the URL the model wants is untrusted. Validate independently
(user preference, per-tenant allowlist, reputation service). The
`host_widened` audit event exists so operators can spot abuse post-hoc.

## Trust model & caveats

- Hooks run **after** the policy layer. The worst a hook can do is
  short-circuit one tool call with a synthetic error; it cannot tear down
  the run or widen policy (except the opt-in host-widen above).
- Webhook payloads carry `agent_id` + `user_id` for correlation but
  **not** the agent's prompt or message history.
- A hook is on the **hot path** of every matching tool call — keep
  `timeout_ms` tight, and prefer `fail_mode: open` unless the hook is a
  security gate.
- A run's hooks are resolved once, when it starts, from its definition, so
  every replica fires the same set for a run; a HookDef promoted later does
  not change a run already going.

**Bottom line:** tool-use hooks are the seam for wrapping tool dispatch
with an external app's policy or observability — narrowing by default,
fail-open or fail-closed by choice, with host-widening the one explicitly
operator-gated, audited way to reach past the static floor.
