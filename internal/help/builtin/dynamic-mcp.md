---
name: dynamic-mcp
description: Register HTTP / Streamable-HTTP MCP servers at runtime via the MCPServerDef substrate.
---
Static `mcp_servers:` declarations in `loomcycle.yaml` fix the set of
upstream MCP servers at boot time. The v0.9.x **MCPServerDef**
substrate adds the runtime-mutable side: an operator (or an external
orchestrator authenticating with the loomcycle bearer) registers,
promotes, or retires an HTTP / Streamable-HTTP MCP server without a
yaml edit and without a restart. Once registered, every agent's
existing `mcp__<name>__<tool>` fallthrough resolver picks the new
tools up on first call.

The motivating use case is **n8n's MCP Server Trigger**: an n8n
workflow exposes its outbound integrations (Mailgun, HubSpot, Stripe,
the 400+ n8n nodes) as MCP tools at `https://your-n8n/mcp/<token>`.
Without dynamic registration, every n8n workflow change requires a
yaml edit + loomcycle restart. With it, the operator (or the n8n
workflow itself, via the loomcycle MCP server's `mcpserverdef`
meta-tool) registers itself and the new tools become callable
immediately.

## What dynamic registration is NOT

Read this section before anything else.

- **NOT exposed to agents.** The `MCPServerDef` tool is auto-attached
  to **zero** agents' `tools`. There is no per-agent
  substrate surface for it (deliberate departure from AgentDef /
  SkillDef, which agents CAN use to fork themselves). Only operators
  reach it — via `POST /v1/_mcpserverdef`, the loomcycle MCP
  meta-tool, the gRPC RPC, or the TS adapter — all bearer-authed
  against `LOOMCYCLE_AUTH_TOKEN`.
- **Stdio is opt-in (default OFF).** Dynamic registration is HTTP +
  Streamable-HTTP only **unless** the operator sets
  `LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1`. A stdio server runs an
  **arbitrary local command**, with no outbound-host-allowlist mediation,
  so by default
  the substrate refuses a `stdio` transport (the refusal names the
  flag). When the flag is set, a `create`/`fork` overlay may carry
  `command` / `args` / `env`; the server is spawned + lifecycle-managed
  (respawn on crash, teardown on retire) by the same pool path as a yaml
  stdio server. Static yaml `mcp_servers:` stdio entries are unaffected
  (operator-authored ⇒ trusted) regardless of the flag.
- **NOT a yaml replacement.** Static and dynamic registrations
  coexist. A dynamic `create` colliding with a name already present
  in `cfg.MCPServers` is refused with a typed error — yaml is ground
  truth, dynamic rows live alongside.
- **NOT free-form URL.** The URL's hostname must appear in the
  operator's existing `LOOMCYCLE_HTTP_HOST_ALLOWLIST`. SSRF defence
  at the registration boundary; same allowlist that gates the
  `HTTP` and `WebFetch` tools.

## What gets persisted

A row in `mcp_server_defs` carries the substrate's content fields:

```
name, description, transport ("http" | "streamable-http" |
"stdio" [opt-in]), url, headers (map<string,string>),
command/args/env (stdio only), binary_results,
binary_results_min_bytes, discovery, call_timeout_seconds,
image_results, discovered_tools (cached;
refreshed via rediscover)
```

**Files returned as base64 in text.** `binary_results: capture` keeps
a file the server returns as base64 inside a text block (whole, or as a
JSON string field) in the run's inbox, and hands the model a one-line
reference; `passthrough` (the default) hands the text over as it came.
Under capture, only a string of at least `binary_results_min_bytes`
characters is a candidate (default `4096`), and it is kept only when it
decodes to a recognisable file or to readable text, so an opaque id is
left alone. Lower the minimum for a server that returns small files,
such as short text notes, as base64:

```json
{"binary_results": "capture", "binary_results_min_bytes": 256}
```

A value under `128`, or the minimum on a server without capture, is
refused at `create` / `fork`. Both keys are content (part of
`content_sha256`); `passthrough` and `4096` hash as their absence. A
`fork` that sets `binary_results: passthrough` drops an inherited
minimum. A yaml `mcp_servers.<name>` entry takes the same two keys.

**Pictures.** A picture the server returns (an MCP `image` block) is kept
in the run's inbox and the model reads a one-line reference to it.
`image_results: model` also shows it to a model that can see images: at
most 4 a call, scaled to 1568 px on the long side. Each costs context on
every later turn. A picture that cannot be shown, or a model that cannot
see images, leaves the reference and a line saying why; the call still
succeeds. A failed call shows none. Set it only for a server you trust to
put pictures in front of the model: text in a picture can try to instruct
it, as text in a result can. The key is content; `inbox`, the default,
hashes as its absence. A yaml `mcp_servers.<name>` entry takes it too.

**Whose credential lists the tools.** `discovery: tenant` (the default)
reads the tool list with the tenant's stored credential, never a user's
or an agent's, because the list is shown to the whole tenant. A per-run
value (`${run.user_bearer}`, `${run.credentials.<name>}`) is the
exception: a list read at a run's start uses that run's own, and the
whole tenant then sees what the server listed for it.
`discovery: anonymous` leaves out every header that names a credential
(`$cred:`, `$oauth:`, `$ghapp:`, `${run.user_bearer}`,
`${run.credentials.<name>}`) and sends the plain ones: use it for a
server that lists its tools without sign-in. Tool calls always use the
run's own credential. The key is content; `tenant` hashes as its
absence. A yaml `mcp_servers.<name>` entry takes it too, and a stdio
server has no headers for it to act on.

**How long a call may take.** `call_timeout_seconds` (1 to 3600) is the
limit for one tool call to the server. Left out, a call to an http
server ends after 5 minutes, and one to a stdio server has no limit of
its own. The run waits, and holds its slot, for as long as the call
takes. A call that passes the limit comes back to the model as a failed
call, and the run goes on; the server may still be working on it, so a
tool that changes something should be safe to call twice. The handshake
keeps its own, shorter limits. The key is content, and a yaml
`mcp_servers.<name>` entry takes it too.

Plus the standard substrate metadata: `def_id`, `version`,
`parent_def_id`, `created_at`, `created_by_*`, `retired`,
`bootstrapped_from_static`, `content_sha256` (see
`help(topic="content-signatures")`).

Headers carry the same `${LOOMCYCLE_*}` + `${run.user_bearer:-FALLBACK}`
substitution patterns as static `mcp_servers.*.headers`. The
substitution happens per-request in `Client.do()` against a local map
copy — `c.headers` is never mutated, so concurrent calls send the
right bearer per run.

**Secrets are stored by reference, resolved at dial (F32).** The url +
headers you register are persisted **verbatim** — a header like
`Authorization: Bearer ${LOOMCYCLE_N8N_TOKEN}` keeps the `${...}`
reference in `mcp_server_defs.content` (and `content_sha256` is computed
over the reference, so it stays stable when the token rotates). The
`${LOOMCYCLE_*}` is resolved only when the pool dials the server, exactly
as a yaml `mcp_servers.*` entry is expanded at config load. The live
credential never touches the DB / backups / snapshots. (Earlier revisions
baked the resolved token into the stored def — that is fixed.)

**Only an admin may store a `${NAME}` reference.** Because the pool
expands every `${NAME}` in `url`, `headers` and a stdio server's
`command` / `args` / `env` from the server's own environment, a
`${NAME}` is a read of an operator secret — another tenant's
`LOOMCYCLE_PEER_KEY_<tenant>`, `GITHUB_TOKEN`, and so on. So:

- An **admin** (a `substrate:admin` token, or the operator on an
  unauthenticated open-mode / stdio surface), calling from outside a run,
  may store any `${NAME}`.
- **Anyone else** (a `substrate:tenant` token, an agent in a run — even a
  run an admin's token started) is
  refused at `create` / `fork` for any `${NAME}`, including one nested
  in a default such as `${run.credentials.x:-${LOOMCYCLE_Y}}`. Use
  `${run.credentials.<name>}` (a credential the run supplies) or
  `$cred:<name>` (a credential stored for your tenant) instead; both
  resolve per request for the run's own tenant. `${run.user_bearer}`
  and the run's identifiers (`${run.tenant_id}`, `${run.user_id}`,
  `${run.agent}`, `${run.run_id}`, `${run.root_run_id}`,
  `${run.session_id}`, `${run.walk_id}`) stay allowed.
- A non-admin may still keep the **operator's own connection**: a
  definition whose transport, url, headers and command/args/env are
  exactly the yaml entry for that name, or exactly an admin-saved fork
  parent's (e.g. a fork that only changes `description`).

Each version records who saved it (`operator_authored`, set by the
server, never from the overlay, and not part of `content_sha256`). A
stored version that holds a `${NAME}` without it is **unattributed**: it
was written before this rule, restored from an older snapshot, or edited
by hand. An unattributed version is **not dialed**: it is listed at boot
in a `mcp_server_defs: WARNING:` line, and a call that needs it fails
with an error. Both name the def, version, tenant and fields, never the
value. To keep one, an admin acting in that tenant re-saves it (`create`
with the same overlay mints a new, attributed version); otherwise retire
it. While those re-saves are pending, an operator may set
`LOOMCYCLE_MCP_REFUSE_UNATTRIBUTED_ENV=0` to dial unattributed versions
as before (each logs one `mcp_servers: WARNING:` line when first
dialed); unset, `1`, or any unrecognised value refuses.

**Literal header and env values are never answered.** Every read
(`get`, `list`, the answer of a `create`, `fork` or `rediscover`, on
every transport, older versions included) shows
`[literal value hidden by loomcycle]` in place of a literal `headers`
or `env` value, to everybody, its author and an admin included. A
`$cred:<name>`, `$oauth:<name>` or `${NAME}` reference is shown as
written; prefer one, because the literal is in plain text in the
database and in a snapshot. `content_sha256` is over the stored values,
so compute it from your own source, not from an answer. Only these two
maps are masked: do not put a secret in `url` or `args`.

- Send the mask back in a `fork` and the stored value stays. Anywhere
  else the mask is refused, so it is never stored as a value.
- A stored literal goes only to the `url` (or command) it was stored
  for. A fork by a member, or by a run, that changes the destination
  must send its own values, or `"headers": {}` to send none. An operator
  of the tenant the value was first stored in may move it; the value of a
  shared server only an admin, from a tenant's own fork of it too.

## Ops

The `MCPServerDef` tool dispatches eight ops:

| Op | What it does |
|---|---|
| `create` | New `(name, v1)` row + optional `promote: true` to make it active. Validates transport + URL hostname. Refuses name collisions with `cfg.MCPServers`. On a name you already have, a changed definition makes a new version, which replaces the running server unless `promote: false`; an identical one changes nothing (`deduplicated: true`). |
| `fork` | New `(name, v_next)` row built from `parent_def_id`'s overlay + caller's overlay. Same validation as `create`. |
| `get` | Fetch one row by `def_id` (or by `name` to get the active row). |
| `list` | Per-name summary (`version_count`, `latest_version`, `active_def_id`, `last_updated`). |
| `promote` | Swap the `mcp_server_def_active` overlay to a specific `def_id`. Evicts the old client from the MCP pool so the next call picks up the new URL / headers. |
| `retire` | Mark a row retired (`retired: true`) and evict its pool entry. The active pointer stays on a retired active row, so the name does not fall back to a yaml server. Reversible: `retired: false` restores it. Retiring or un-retiring the active version is held to the same rule as `promote`: only the name's holder or an operator, and inside a run only a server a run of the same subject promoted. |
| `rediscover` | Re-runs `tools/list` against the upstream and refreshes the row's `discovered_tools` cache. Subject to a 30-second deadline. |
| `verify` | Caller-supplied `content_sha256` → `matches` / `current_sha256` / `deployed`. Mirrors AgentDef/SkillDef `verify`. The hash does not cover a stdio server's `command`, `args` and `env`, so a match says nothing about them. |

## How the dispatcher picks up the new tools

The clever bit. Loomcycle's tool dispatcher's `allTools` slice is
frozen at agent-load time — it does NOT mutate. Yet a tool registered
via dynamic substrate must become callable without a restart.

The mechanism is the v0.8.1 **lazy MCP resolver**:

1. Agent emits `mcp__n8n-mailgun__sendMail`. Dispatcher's frozen
   `allTools` doesn't contain it.
2. Dispatcher falls through to `mcpLazyResolver.Resolve`.
3. Resolver calls `pool.Get("n8n-mailgun")`.
4. Pool's `build()` callback looks the name up in BOTH:
   - the yaml-loaded static map (`cfg.MCPServers`), AND
   - the in-process `DynamicRegistry`.
5. Hits the `DynamicRegistry` entry, builds the client, runs
   `tools/list` to populate the cached tool set, dispatches the call.
6. Subsequent calls hit the cached pool entry — same fast path as a
   static yaml entry.

There is no dispatcher refresh, no `allTools` mutation API, no
restart. The lazy-resolver pattern was designed for exactly this
case: "tools you didn't have at boot become callable at runtime."

`promote` evicts the pool entry so the next call rebuilds against
the new active row (different URL / headers). `retire` evicts the
pool entry; in-flight calls complete, new calls get a clean
"tool not found" error.

## What create and fork say about discovery

A `create` or `fork` that makes its version active reads the server's
tool list. The version is saved whether or not that works; the answer
says how it went, beside `discovered` (the number of tools listed):

| `discovery.status` | `discovery.reason` |
|---|---|
| `ok` | none |
| `skipped` | `opted_out` (`discover: false`) or `not_promoted` |
| `failed` | `auth_rejected` (401 or 403), `credential_unresolved` (a header's credential is not stored for the tenant, or is a per-run one the discovery did not have, and the server refused without it), `unreachable`, `timeout`, `protocol_error`, or `too_large` (the list would pass the definition's size limit) |

`rediscover` fails with the same codes. The server log has the full
error.

## Advertising at run start (F33)

Dispatch (above) is only half the story. For a model to *emit*
`mcp__<server>__<tool>` as a structured call, that tool must be
**advertised** in the run's tool spec — a Claude model only enters
tool-calling mode when it is told ≥1 tool exists. So at run start,
loomcycle expands the agent's `tools` against the dynamic
registry and advertises the matching servers' tools:

- A server whose def carries cached `discovered_tools` is advertised
  straight from the cache (no handshake).
- A **referenced** server with an **empty** cache — discovery was
  skipped (`discover:false`) or its peer was unreachable at
  registration — is handshaked once at run start (bounded; default 10s)
  so its tools are advertised this run. When that fails the run starts
  without them, and its stream gets one `capability_inert` event with
  gate `mcp_discovery`, the server's name and one of the reasons above.

Without this, an agent whose `tools` is **only** a dynamic-MCP
wildcard (e.g. `["mcp__telegram-dyn__*"]`) and that carries no native
tool would have **zero** advertised tools: the model never enters
tool-calling mode, emits the intended call as inert text, and the run
silently does nothing. (The lazy resolver above stays the dispatch +
peer-recovery path; it is no longer the *only* way a substrate MCP
server becomes usable.)

## Operator workflow

The shape is the same across the CLI, the TS adapter, the gRPC
surface, and the MCP meta-tool. The HTTP admin endpoint is the
simplest illustration:

```bash
# 1. Register a new dynamic MCP server (active immediately)
curl -X POST http://127.0.0.1:8787/v1/_mcpserverdef \
  -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{
    "op": "create",
    "name": "n8n-mailgun",
    "overlay": {
      "transport": "streamable-http",
      "url": "https://your-n8n.example.com/mcp/abc123",
      "headers": {"Authorization": "Bearer ${LOOMCYCLE_N8N_TOKEN}"},
      "description": "n8n workflow exposing Mailgun send"
    },
    "promote": true
  }'

# 2. Inspect what's registered
curl http://127.0.0.1:8787/v1/_mcpserverdef \
  -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op": "list"}'

# 3. Refresh the cached tool list after upstream adds new nodes
curl http://127.0.0.1:8787/v1/_mcpserverdef \
  -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op": "rediscover", "name": "n8n-mailgun"}'

# 4. Retire when the n8n workflow is decommissioned
curl http://127.0.0.1:8787/v1/_mcpserverdef \
  -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"op": "retire", "name": "n8n-mailgun"}'
```

## Self-registration from n8n (the load-bearing pattern)

The n8n workflow registers itself once at deploy time, then exposes
its tools indefinitely:

1. The n8n workflow's first node calls the loomcycle MCP server's
   `mcpserverdef` meta-tool with `op: create`, its own MCP endpoint
   URL, and the bearer token n8n generated.
2. Loomcycle persists the row + makes it active + the URL becomes
   callable from any agent.
3. If the n8n workflow is later updated (new nodes added), the
   workflow's deploy step calls `op: rediscover` to refresh
   loomcycle's cached tool list.
4. If the n8n workflow is decommissioned, its teardown step calls
   `op: retire`.

The pattern keeps the operator-toil at zero: the n8n side owns its
own lifecycle, the loomcycle side stays domain-agnostic.

## Snapshot round-trip

The `mcp_server_defs` + `mcp_server_def_active` tables ship as two
new snapshot sections in v0.9.x. A snapshot captured on a runtime
with N dynamic registrations restores them all into a target runtime
verbatim — the target's `DynamicRegistry` picks them up via the same
boot-time loader that runs on every start.

Section version "1.0", additive. Pre-v0.9.x readers find the sections
empty; pre-v0.9.x snapshots restored to v0.9.x readers leave the new
tables untouched.

## Errors at the registration boundary

| Error code | When |
|---|---|
| `mcp_server_def_transport_invalid` | `transport` is not `http`, `streamable-http`, or (with `LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1`) `stdio`. A `stdio` overlay with the flag unset is refused, naming the flag; with the flag set it requires a `command`. |
| `mcp_server_def_url_invalid` | `url` is empty, malformed, or not http(s). |
| `mcp_server_def_host_not_allowed` | URL hostname isn't in `LOOMCYCLE_HTTP_HOST_ALLOWLIST`. |
| `mcp_server_def_name_collision` | A yaml `mcp_servers.<name>` already owns this name. |
| `mcp_server_def_name_invalid` | Name fails the substrate's `[a-z0-9-]{1,64}` shape. |
| `mcp_server_def_parent_not_found` | `fork` was passed a `parent_def_id` that doesn't exist. |
| `mcp_server_def_rediscover_failed` | The upstream `tools/list` exchange failed; the message holds the reason code (`auth_rejected`, `timeout`, …). |

The errors are typed in the substrate response payload; consumers
discriminate by code rather than parsing the message string.

## References

- `help(topic="loomcycle")` — the runtime + tool model these
  registrations plug into.
- `help(topic="n8n-integration")` — the three composition patterns
  (loomcycle as MCP server, n8n as MCP server, planned community
  node); this topic is the operator's dynamic side of pattern #2.
- `help(topic="content-signatures")` — `content_sha256` shape +
  bundle-vs-deployed comparison workflow.
- `help(topic="skills-evolution")` — the SkillDef substrate this
  one's surface mirrors.
