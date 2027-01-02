---
name: input-webhooks
description: Inbound webhooks (WebhookDef) — let external systems (GitHub, Stripe, Linear, n8n) trigger agent runs, wake parked agents, or start team walks via signed HTTP POST. HMAC-over-raw-body auth, JSONPath payload mapping, spawn vs channel vs team delivery, a team's own webhooks, idempotency, rate limiting, per-run credentials, on_complete hooks, triage endpoints.
---

# Input webhooks (`WebhookDef`)

An input webhook turns an external HTTP POST into loomcycle work: an
external system (GitHub, Stripe, Linear, a CI server, n8n cloud) signs and
POSTs an event, and loomcycle **spawns an agent run** (`delivery:
spawn`), **publishes to a channel** to wake an agent already waiting on a
callback (`delivery: channel`), **starts a team walk** (`delivery: team`), or
**syncs a bound document** (`delivery: sync`).
`WebhookDef` is the fifth substrate
primitive, alongside AgentDef / SkillDef / MCPServerDef / ScheduleDef.

## Why a substrate primitive, not glue code

Without this, every operator writes the same receiver: decode the GitHub
payload, verify `X-Hub-Signature-256` against a per-route secret, reshape
the body into a run request, POST it to `/v1/runs` with the operator's
bearer. That glue moves credential handling *out* of the substrate (where
the env-allowlist gate is the trust boundary) into bespoke code, and it is
re-implemented per source.

`WebhookDef` makes inbound triggers a first-class, versioned, signed-by-
default primitive — the same content-addressed CRUD as the other Defs, so
the operator mental model stays symmetric. Scheduled runs (ScheduleDef) and
webhook-triggered runs are the two halves of one problem — autonomous run
creation from a non-interactive source; the trigger shape (cron tick vs.
HTTP POST) is the only difference.

This is the **inbound** direction. For loomcycle calling *out* to your
service during a run, see the `hooks` topic (tool-use webhooks). For
loomcycle as an A2A peer, see `a2a-integration`.

## Where it listens

The receiver is always mounted, at `POST /v1/_webhooks/{name}`; with no
WebhookDef the route matches nothing.

**Secret resolution (read this first — it is the #1 setup snag).** A signing
secret or bearer token resolves only if its env-var NAME is authorized.

A **runtime** definition (written with the `webhookdef` tool, a fork of a yaml
webhook included) and a **team's own webhook** (`local.webhooks`, a yaml team's
too) verify only with a variable whose name starts with **`LOOMCYCLE_`**, or with
a stored credential (`auth.secret`, see **The signing secret**). No operator list
admits another name for them. `create` and `fork` refuse one, also when a fork
carries it over from its parent: set `signing_secret_env` (or
`bearer_token_env`) to a `LOOMCYCLE_*` variable, or `auth.secret`, in the overlay.
A definition stored earlier with such a name stays stored, and its deliveries
answer `503`. A yaml team is still written, and only that webhook answers `503`;
a yaml team that names one of loomcycle's own secrets is refused as a whole.

**After an upgrade, read the boot log.** At each start the server logs one
warning per stored webhook definition, and per webhook of a stored team, in any
tenant, whose variable cannot verify: its name, its tenant, the variable's name
(never the value) and what to set instead. Past 50 a last line says how many more
there are, or at least how many, when some could not be read. The scan changes
nothing.

To repair a **webhook definition**, fork it **with a tenant operator's or an admin's
token of the tenant the warning names**. A fork lands in the tenant of the token
that writes it. With a token of another tenant it is refused for want of a parent, or
succeeds and writes a version there, and the webhook goes on answering `503`. In the
fork:

- set the variable's field to a `LOOMCYCLE_*` variable, or set `auth.secret` to a
  stored credential;
- a webhook with **`act_as_user`** takes only the `LOOMCYCLE_*` variable, since it
  refuses a stored secret. An **admin** has to write the fork, with an admin
  token of that same tenant and outside a run: a fork by anyone else drops
  `act_as_user`. Minting an admin token switches `LOOMCYCLE_AUTH_TOKEN` off; a
  `principals:` entry of that tenant with `substrate:admin` does not.

One in the **shared tenant** (`tenant=""`) is forked by admin access that has no
tenant: a server in open mode, `loomcycle mcp` on stdio with no upstream, or a
`principals:` entry with `substrate:admin` and no `tenant`. Adding such an entry to a
server in open mode turns authentication on for every client. `LOOMCYCLE_AUTH_TOKEN`
has the tenant `default` and a minted token always has one. A fork made with either
answers only at that tenant's own URL, `/v1/_webhooks/<tenant>/<name>`; the URL with
no tenant, and those of the other tenants, go on answering `503`. Two other ways need
no such access:

- declare the webhook in the yaml's `webhooks:` (or put its entry back) and restart.
  The yaml answers before the stored copy, and its variable may have any name but one
  of loomcycle's own secrets, with no operator list;
- if the webhook is no longer wanted, retire the stored version:
  `{"op": "retire", "def_id": "<def_id>", "retired": true}`. Its deliveries then
  answer `404`. An admin of any tenant may.

To repair a **team's own webhook**, fork the **team**, with access chosen in the same
way:

- pass `promote: true`. A team's fork is not promoted otherwise, and the old version
  stays in force;
- send **all** of `local.webhooks`, since the list a fork sends replaces the old one.
  Set the field in `local.webhooks.<name>.auth` of **every** one the log names for the
  team: a fork that leaves one of them as it was is refused.

It takes effect once the walks running the old version have ended: until then a
delivery goes to the walk that began to listen first, with the version that walk
started with. Retiring the old version does not shorten this; those deliveries then
answer `404`.

A stored team of the shared tenant can also be retired, with the same call, by an admin
of any tenant.

**Removing an entry from the yaml** leaves the copy the server stored of it. The
server stores that copy once and does not update it when the yaml changes, so it
can be older than the entry. It then answers as a runtime definition and is held to
this rule: if the variable **the stored copy** names is not a `LOOMCYCLE_*` one, it
answers `503` from then on, and the boot log names it. Repair it as any webhook of
the shared tenant.

For a webhook of the yaml's own `webhooks:` block the receiver authorizes a name
when **any** of:

1. it is **`LOOMCYCLE_*`-prefixed** (or a known third-party name like
   `GITHUB_TOKEN`) — auto-allowed for the **verification secret** only
   (`signing_secret_env` / `bearer_token_env`), which is consumed by the
   receiver and never reaches the agent. This is why
   `signing_secret_env: "LOOMCYCLE_GITEA_WEBHOOK_SECRET"` Just Works with no
   allowlist config. loomcycle's own secrets (`LOOMCYCLE_AUTH_TOKEN`,
   `LOOMCYCLE_PG_DSN`, `LOOMCYCLE_SECRET_KEY`, a principal's `token_env`, …)
   are never a verification secret, whatever the allowlist says;
2. it is declared by a yaml webhook — its own secret +
   `user_credentials_from_env` names are auto-trusted;
3. it is listed in **`LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST`** (comma-separated) or
   the scheduler's shared **`LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST`**.

A verification secret that does not resolve →
`503 {"error":"unavailable"}`; the env var is named in the server log and the
delivery log only, never to the sender.

**`user_credentials_from_env` has its own, narrower rule**, because its values
reach the run:

- a **yaml** webhook may use the names it declares itself, and the names on the
  two operator lists of rule 3;
- a **runtime** definition (written with the `webhookdef` tool, a fork of a yaml
  webhook included) may use **only** the names on the two operator lists. A name
  a yaml webhook declares is that webhook's own;
- loomcycle's own secrets are never handed to a run, whatever a list says;
- a variable any yaml webhook, or a yaml team's own webhook, names as its
  `signing_secret_env` or `bearer_token_env` only verifies deliveries. It is never handed to a run, not
  even to that webhook's own. A run that needs the same value takes it from a
  stored credential (`$cred:<name>` in `user_credentials`).

A name on either operator list is usable as a run credential by **any** definition
author in **any** tenant. List only variables meant to be shared that way. For a
tenant's own secret use a stored credential instead: `user_credentials` with
`"$cred:<name>"`.

`create` and `fork` refuse an overlay that names any other variable. A fork
keeps a name it only carries over from its parent (left out of the overlay, or
repeated there for the same key), unless it is one of
loomcycle's own secrets or verifies a yaml webhook: drop that one with an empty value. For a key a
`capture_disabled` definition still waits for, the answer says why the variable
did not count instead of refusing. A stored definition
that names a variable it may not use still accepts deliveries: its run starts
without that credential, and the server log names the webhook and the variable.

The boot log prints the live allowlist count and a
`WARNING:` line per yaml webhook, and per yaml team's own webhook, whose secret
won't resolve: the name is not admitted, or the variable is unset.

**Trusted-network (no-auth) ingress.** For a receiver only reachable over an
already-authenticated transport (WireGuard/tailnet, mTLS mesh) where HMAC is
redundant, set `auth.kind: none`. It is refused (`503 unavailable`, the
reason in the server log) unless the operator opts in with
`LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED=1` — the default never silently
accepts unsigned external POSTs.

## Defining a webhook

`WebhookDef` is a 5-op substrate tool (`create`/`fork`/`get`/`list`/
`retire`) with 4-transport admin (HTTP `POST /v1/_webhookdef`, gRPC, MCP
meta-tool, TS `webhookDef()`), or a static `webhooks:` yaml block.
A delivery starts a run, so outside a run the token that calls `create`,
`fork` or `retire` with `retired: false` needs `runs:create`, as
`POST /v1/runs` does.

```yaml
webhooks:
  # spawn mode (default): trigger a fresh agent run
  github-pr-review:
    enabled: true
    delivery: spawn
    agent: pr-review-agent
    auth:
      kind: hmac                      # hmac (default) | bearer
      header: "X-Hub-Signature-256"   # default X-Loomcycle-Signature (Stripe shape)
      signing_secret_env: "LOOMCYCLE_GITHUB_PR_REVIEW_SECRET"
      delivery_id_header: "X-GitHub-Delivery"
    rate_limit: { requests_per_minute: 60, burst: 10 }
    body_size_limit_bytes: 1048576
    user_credentials_from_env:        # operator-owned MCP bearers (env-allowlisted)
      github: "LOOMCYCLE_GITHUB_PR_REVIEW_TOKEN"
    payload_mapping:
      goal: "$.pull_request.title"
      user_id: "$.sender.login"
      user_credentials.github: "$.installation.access_token.value"  # per-event token; payload wins
    sync_response: { enabled: false, timeout_ms: 30000 }
    on_complete:
      - { kind: channel.publish, channel: "_system/pr-reviews", payload: { text: "reviewed" } }

  # channel mode: wake an agent parked on Channel.subscribe (no run, no creds)
  ci-build-done:
    enabled: true
    delivery: channel
    channel: "_system/webhook.ci-build-done"
    auth: { kind: hmac, signing_secret_env: "LOOMCYCLE_CI_WEBHOOK_SECRET", delivery_id_header: "X-Delivery-Id" }
    payload_mapping: { build_id: "$.build.id", status: "$.build.status" }
```

> **A `spawn` webhook resolves runtime (AgentDef-substrate) agents (F30, fixed).**
> A `spawn` webhook's `agent:` may name either a yaml-declared agent or one
> created at runtime via the AgentDef substrate (`POST /v1/_agentdef`, the
> `agentdef` MCP tool, `register_agent`). The webhook spawn path already resolves
> the agent through the same substrate-aware `lookupAgent` that `POST /v1/runs`
> uses; the earlier asymmetry (`rejected_spawn_setup` / `unknown agent`) was a
> tenant mismatch — a runtime webhook def persisted with an empty `tenant_id`,
> so the spawn resolved the agent under `""` while the AgentDef was stored under
> the creating principal's tenant. The WebhookDef tool now stamps the creating
> tenant into the def, so both author under the same tenant and the
> dynamic agent resolves.

## How a request is processed

A shared front-half runs for every request, then forks on `delivery`:

1. **Resolve** the active `WebhookDef` by the `{name}` in the URL (never
   from the body).
2. **Read or discard** the raw body — the same way for every name, so how
   it is read never tells whether the name exists. A live definition keeps
   at most its `body_size_limit_bytes` (default 1 MiB, never above the
   server's `LOOMCYCLE_MAX_REQUEST_BYTES`); the rest, or the whole body of
   an unknown or disabled name, is read and discarded up to the request
   limit, within 30 seconds. Unknown or disabled → opaque `404`; a body over
   the definition's limit gets the same `404`. A body nested more than 128
   deep, or holding more than a million values, is refused as malformed
   before it is decoded.
3. **Verify the signature over the raw bytes, before any parsing.**
   HMAC-SHA256 with a constant-time compare. Three envelopes auto-detected
   from the header *value* (so a custom header name still parses):
   - **Stripe** — `t=<unix>,v1=<hex>`, signs `<t>.<body>`, ±5-minute window
     (default header `X-Loomcycle-Signature`).
   - **GitHub** — `sha256=<hex>`, signs the body.
   - **bare hex** — the whole value is the hex MAC over the body, no prefix
     (Linear and many custom sources).
   Plus a **bearer** fallback (`kind: bearer`) for systems that can't sign.
   An address whose deliveries keep failing gets `429` for them instead (see
   **Failed deliveries are limited**).
   **Events** (only when the definition lists `events` — see **Forge
   events**): a bad event header, the provider's ping, an event not listed
   and a body without the event's shape are answered here, after the
   signature and before anything is claimed or started. Then the
   **filters** (see **Filters**): a body that misses one is answered
   `202 {"outcome":"filtered"}`, also before anything is claimed.
4. **Replay/dedup** (Layer 1, in-memory, per `delivery_id`) + **idempotency**
   (Layer 2, durable on the run row) so a re-delivered event lands
   on the same run instead of spawning twice. Both are scoped to the webhook
   def the URL resolves to (its owning tenant, or the static yaml config,
   plus its name): the same `delivery_id`, or a byte-identical body, sent to
   a different webhook or to a same-named webhook in another tenant is a
   separate delivery with its own run. A tenant-prefixed URL that falls
   through to a static or shared webhook is the same webhook as the bare
   URL, so a re-send through any prefix is deduped. No HMAC signature
   covers the `delivery_id_header`, so a signed delivery also dedups on
   what its signature does cover, and a repeat of either is a duplicate —
   on every replica and after a restart:
   - **GitHub `sha256=` / bare hex** sign the body alone: a repeat of the
     id, or of the byte-identical body, is a duplicate.
   - **Stripe `t=,v1=`** signs the timestamp plus the body: a repeat of the
     id, or of the same signed timestamp and body, is a duplicate. A retry
     re-signed with a new timestamp keeps its id, so it lands on the
     original run; a sender that posts the same body as separate deliveries,
     each with its own id and timestamp, gets a run for each.
   - **Bearer** and **`none`** sign nothing and key on the id alone.

   A `delivery: channel` webhook starts no run, so the database holds the
   delivery's keys instead, for 24 hours: a re-send to any instance, or
   after a restart, publishes nothing and answers `200 deduped`. Only what
   the signature covers is held there — for GitHub `sha256=` / bare hex the
   body alone (a byte-identical body re-sent within the day is not
   published again; a repeat of just the id is caught by the instance that
   took it, within ten minutes), for Stripe the id and the signed timestamp
   plus body, for bearer and `none` their one key. A delivery refused
   before its publish holds nothing, and one whose channel write fails gives
   its keys back, so the sender's retry is published.

   With a **`dedup_key`** (see **One event, one run**) the event is named
   by signed fields instead, and held in the database for the definition's
   lifetime; this instance's ten-minute memory is not consulted.
5. **Project** the payload via the Def's `payload_mapping` (strict JSONPath
   subset: `$.a.b`, `$.a[0]` — no wildcards/filters/recursion). An absent
   path resolves to empty + a tracing note, never a failure. A path that
   does not parse is refused when a `WebhookDef` is created or forked; in
   static yaml it is a boot warning, and every delivery answers
   `400 bad_mapping`.
6. **Rate limit** (per-Def token bucket, for deliveries that verified) →
   `429` + `Retry-After` when exceeded. A `dedup_key` is claimed just before it, so a duplicate costs
   no token, and a delivery the rate limit refuses gives its key back. Each def has its own bucket (same-named webhooks in two tenants
   never share one), and a `rate_limit` edit applies to the next delivery.
   Then the **author**: a webhook written through the `WebhookDef` tool
   starts nothing, whatever it delivers, once its author's user account is
   disabled, deleted or erased, or its guest membership has ended →
   `403 invalid_run`, verdict `rejected_author_removed`. An account that
   cannot be read → `503` (`rejected_author_lookup`). The definition stays:
   it works again when the account is active again, or when another principal
   writes a new version (a user created again under a deleted subject does
   not revive it). A retired token of the author's does not stop it, and
   a yaml webhook, or an author with no user record, is not refused.
7. **Check the user**, with `require_known_user: true`: a `user_id` that is
   not an active user of the tenant → `400 unknown_user` (see "A user the
   tenant knows" below).
8. **Deliver**: spawn → build a RunInput (the mapped `goal` enters as an
   **untrusted-block**, fenced in `<untrusted>` tags — a webhook payload is
   external, attacker-influenceable input) and run it; channel → publish +
   notify; team → start a detached walk (see "`delivery: team`" below); sync →
   answer 202 and sync the bound document (see "`delivery: sync`" below).

## Forge events — `provider` and `events`

A forge sends every kind of event (a push, a ping, a star, a comment) to the
same URL. With `events`, the receiver answers the ones you do not want
itself, before anything starts:

```yaml
webhooks:
  gh-push:
    enabled: true
    agent: code-reviewer
    provider: github          # github | gitea | gitlab
    events: [push]
    auth: { secret: "$cred:gh-hook-acme-app" }
```

| Delivery (after the signature passes) | Answer |
|---|---|
| no event header, two, or one that is not a short plain name | `400 bad_event` |
| the provider's ping (GitHub `ping`) | `200 {"outcome":"ping"}`, no run |
| an event not in `events` | `202 {"outcome":"ignored"}`, no run |
| a listed event whose body breaks a rule of its shape | `400 event_shape_mismatch` |
| a listed event whose body fits | handled as any delivery |

- **`provider`** is a set of defaults, applied when a delivery arrives;
  anything you set yourself wins. A later fix to a preset reaches existing
  definitions.

  | `provider` | auth | signature / token header | event header | delivery id header |
  |---|---|---|---|---|
  | `github` | hmac | `X-Hub-Signature-256` | `X-GitHub-Event` | `X-GitHub-Delivery` |
  | `gitea` | hmac | `X-Gitea-Signature` | `X-Gitea-Event` | `X-Gitea-Delivery` |
  | `gitlab` | bearer (a shared token) | `X-Gitlab-Token` | `X-Gitlab-Event` | `X-Gitlab-Event-UUID` |

- **Event names** are listed as the header carries them; for GitLab,
  `Push Hook` is listed as `push`, `Merge Request Hook` as `merge_request`.
- **Shapes.** The event header is not signed: whoever holds one signed body
  can send it again under any event name. So a listed event counts only
  when the signed body has that event's shape; a push body sent as
  `pull_request` is refused. A shape is a list of rules, each in one of
  three forms:

  | Rule | The body must |
  |---|---|
  | `$.comment.id` | hold the path, with a value that is not `null` |
  | `!$.comment` | not hold it: missing, or `null` |
  | `$.object_kind == "push"` | hold it, equal to a JSON string, number or boolean; typed, so `"3"` is not `3`, and a string is quoted |

  At least one rule must say what the body holds: absences alone fit almost
  any body. There is no other operator and no combining: `!$.x == 1` is
  refused when the definition is written. So is a path whose key holds
  whitespace, `=` or a quote (in a shape, a filter or `dedup_key`), and a
  number compared with past 2^53-1 (9007199254740991) in magnitude, beyond
  which two different numbers in a body compare equal.

  `github` has shapes for `push`, `pull_request`, `issues`,
  `issue_comment`, `create`, `delete`, `release`, `pull_request_review`,
  `pull_request_review_comment` and `workflow_run`; `gitea` for `push`,
  `issue_comment`, `pull_request_comment`, `create`, `delete` and
  `release`; `gitlab` for `push`, `tag_push`, `merge_request`, `note`,
  `issue` and `pipeline`. Any other event needs its own, and every listed
  event must have one or the definition is refused:

  ```yaml
  events: [push, star]
  event_shapes:
    star: ["$.action", "$.starred_at", "$.repository.id"]
  ```

  **The limit.** A shape lets through any signed body that meets its
  rules, whatever event it came from — listed or not. Where one event's
  body holds every path of another's, an absence or a value tells them
  apart: GitHub's `issues` needs `!$.comment` (an `issue_comment` body
  holds all its paths), its `delete` needs `!$.master_branch` (a `create`
  body does), Gitea's comments differ only in `is_pull`, and GitLab names
  each event in `object_kind`. The presets still give none to Gitea's
  `issues` (`issue_label`, `issue_assign` and `issue_milestone` send the
  same body) or its `pull_request` (its review events do). Before you give
  a shape of your own, check that no other event's body meets all its
  rules: a captured signed body of that event, re-sent under your event's
  name, would pass. For GitLab, which signs nothing, the token is the only
  check and a shape only confirms the body is what the header says.
- **Without a provider**, set `event_header` and give every event a shape.
- **Without `events`**, every delivery is handled exactly as before — a
  GitHub ping included.
- A ping or an ignored event claims no replay key: the same body sent later
  as a listed event is handled.
- The `/test` dry-run reports `ping`, `ignored`, `rejected_event` and
  `rejected_shape` as its verdict.

### What the run receives — `metadata.webhook`

A run started by a webhook that lists `events` finds the delivery in its
trusted metadata, beside the definition's own keys:

```json
"webhook": {"provider": "github", "event": "push", "delivery_id": "72d3162e-cc78-11e3-81ab-4c9367dc0958"}
```

A code-js agent reads it at `input.metadata.webhook`.

- **`event`** is the listed event the delivery was handled as. It is put
  there only after the signed body was found to have that event's shape.
- **`provider`** is the definition's `provider`, absent when it has none.
- **`delivery_id` is a label, not proof.** The forge does not sign it, so
  it says which delivery this was and nothing more. Since the run reads its
  metadata as trusted — an LLM agent as trusted prompt text — only an id
  that cannot spell an instruction passes: a UUID (what GitHub, Gitea and
  GitLab send), a hex digest (`sha256:<hex>` when the sender sent none) or a
  number. Anything else is left out.
- **The key is the receiver's.** A definition that lists events may not set
  its own `metadata.webhook`: `WebhookDef` refuses it at create and fork. A
  yaml webhook that sets it still loads, with a boot warning, and its runs
  get the receiver's value.
- A webhook without `events` gets nothing new: its metadata is what its
  definition says.

## Filters — `filters`

Conditions on the signed body that every delivery must meet before
anything starts. A push to a tag, or a branch deletion, is answered by the
receiver instead of starting a run that would only decide to do nothing:

```yaml
webhooks:
  gh-push:
    enabled: true
    agent: code-reviewer
    provider: github
    events: [push]
    metadata: { repo: acme/app }
    filters:
      - { path: "$.ref",                  op: glob, value: "refs/heads/*" }
      - { path: "$.deleted",              op: eq,   value: false }
      - { path: "$.repository.full_name", op: eq,   value_from: metadata.repo }
    auth: { secret: "$cred:gh-hook-acme-app" }
```

| `op` | holds when the body's value at `path` … |
|---|---|
| `eq` | equals `value` |
| `ne` | is of `value`'s type and does not equal it |
| `glob` | is a string matching the pattern: `*` is any run of characters, `/` included, `?` exactly one; every other character, `[` and `\` among them, is itself |
| `in` | equals one of `value`'s list (1 to 64 entries) |

- **Every filter must hold.** A delivery that misses one is answered
  `202 {"outcome":"filtered","filter":<index>}` and starts nothing. Like a
  ping or an ignored event, it claims no replay key.
- **Comparison is typed.** A value is a string, a number or a boolean; the
  string `"1"` never equals the number `1`.
- **A missing path is a miss**, for every `op`, `ne` included — as is a
  `null`, an object, a list, or a value of another type than the filter's.
  A filter that cannot be evaluated never starts a run.
- **`value_from: metadata.<key>`** compares with the definition's own
  `metadata` entry instead of a literal: one definition shape, written once
  per repository. The key must exist when the definition is written.
  Nothing is ever taken from the body but the value under test.
- **`path`** is the same JSONPath subset as `payload_mapping` (`$`, `.key`,
  `[N]`). Paths, operators and value types are checked when the definition
  is written. At most 32 filters; a glob pattern is at most 256 bytes.
- The filters run after the event check, so with `events` they apply to a
  listed event whose body has its shape. They also work without `events`,
  for any sender.
- A fork replaces the whole list; `filters: []` removes it.
- The `/test` dry-run reports the verdict `filtered` and the index of the
  filter that missed.
- This is a closed list. There is no expression language and no regular
  expression, so what a definition lets through can be read off it.

## One event, one run — `dedup_key`

A forge sends one event more than once: a redelivery gets a new delivery
id, and two deliveries of one push can differ by a byte. Neither is a
duplicate by the body hash or the id. `dedup_key` names the event by fields
of the signed body instead:

```yaml
dedup_key: ["$.repository.id", "$.ref", "$.after"]   # one pushed head
dedup_ttl_seconds: 604800                            # 7 days, the default
```

- **One event is one run.** A delivery whose values at these paths match an
  earlier one is answered `200 {"deduped":"true","run_id":…}` and starts
  nothing, whatever its delivery id or bytes — on every instance and after a
  restart. The values are compared as signed: a number is its digits, an
  object's key order does not matter.
- **A failed run lets the event through again.** The key records the run it
  started. If that run ended `failed` — lost in a restart, say — the next
  delivery of the event starts a new run. A run that completed, was
  cancelled or rejected, or whose row is gone, keeps the event held.
- **A run that never registered does not hold the event for days.** The
  key records its run as the run registers. One that has recorded none
  for 15 minutes (the instance died before its run started, say) is looked
  at by the next delivery of the event: when a run carrying that
  delivery's keys exists, the delivery is answered as its duplicate; when
  none does, it starts the run. A setup that registers later finds its
  claim gone and its run is refused before its first model call, so the
  event never runs twice. A run that fails before registering never holds
  its delivery: the sender's retry starts a run.
- **A body without one of the fields**, or with `null` there, is refused
  `400 dedup_key_unresolvable`, naming the path. A key built from part of
  its fields would merge different events.
- **How long.** `dedup_ttl_seconds`, default 7 days, at most 90. After it, a
  delivery of the event starts a run again. The body hash and delivery id
  stay on the run itself, as without a `dedup_key`, so a byte-identical
  re-send is still answered as a duplicate after the lifetime. A
  `delivery: channel` webhook holds its keys a day at the least.
- **The key is claimed late.** After the signature, the events, the filters
  and the mapping, and just before the rate limit. A delivery refused at
  any of those holds nothing; one refused after it (rate limit, a run that
  cannot start) gives its key back, so the sender's retry is handled.
- **Paths** are the `payload_mapping` subset (`$`, `.key`, `[N]`), 1 to 16 of
  them, checked when the definition is written. A fork replaces the list;
  `dedup_key: []` removes it and its lifetime.
- **What it does not close.** A body-only signature (GitHub, Gitea) carries
  no time, so once the lifetime ends a captured delivery with altered,
  unsigned headers is a new event. Check the event against your own state
  when that matters, for example that a pushed head is still the branch's
  newest. A GitLab token signs nothing: `dedup_key` there means one run per
  event, not a defence against someone holding a captured request.
- The `/test` dry-run reports `rejected_dedup_key` for a body that cannot
  name its event. It claims nothing, so it never reports a duplicate.

## `delivery: team` — a delivery that starts a team walk

```json
{"delivery": "team", "team": "pr-review",
 "vars": {"repo": "$.repository.full_name", "pr": "$.pull_request.number"}}
```

```yaml
webhooks:
  github-pr-walk:
    enabled: true
    delivery: team
    team: pr-review
    vars: { repo: "$.repository.full_name", pr: "$.pull_request.number" }
    auth: { kind: hmac, header: "X-Hub-Signature-256", signing_secret_env: "LOOMCYCLE_GH_WEBHOOK_SECRET", delivery_id_header: "X-GitHub-Delivery" }
```

A verified delivery starts a walk of `team`, the same start as
`TeamDef op=run mode=detach`, and answers `202` with the walk's `run_id`.
Steps 1–6 above are unchanged and all happen first: nothing in the body is
read before its signature verifies.

- **`vars`** maps a variable the team declares to a JSONPath into the body,
  in the `payload_mapping` subset (`$`, `.key`, `[N]`). A number or boolean
  is passed as its text, an object or array as compact JSON.
- **A path the body does not have leaves that variable at the team's
  default.** So does one that resolves to `null` or to an empty string.
- **A projected value is untrusted text.** It is held to the rules a value
  given to `op=run` follows: one that contains `{{` or `}}`, names a
  credential, or is over 4096 bytes refuses the delivery. It is never
  expanded, and reaches a prompt only where a state reads `${var.<name>}`.
- **The walk's input is the raw request body**, bounded by
  `body_size_limit_bytes`.
- **The team is looked up when a delivery arrives**, in the webhook's own
  tenant (`tenant_id`) and nowhere else. Nothing in the body can name the
  team, the tenant, or which variables may be set.
- **A verified delivery that cannot start a walk answers `400` with
  `{"error": "invalid_run"}` and no detail**, whatever the cause: the team is
  missing or retired, `vars` names a variable the team does not declare, a
  projected value is refused, or the team refuses the body as its input. The
  cause is in the server log, and the delivery shows as
  `rejected_team_start` in recent-deliveries. It is not recorded as
  accepted, so a retry after the fix is processed. A spent token budget
  answers `429`, a paused or unavailable runtime `503`.
- **Refused on a team webhook**, when it is written: `agent`, `channel`,
  `user_tier`, credentials (`user_credentials`, `user_credentials_from_env`),
  `metadata`, `on_complete`, `sync_response`, and every `payload_mapping`
  target except `user_id` (which attributes the walk to a user, as it does a
  spawned run). `team` and `vars` are refused on the other deliveries.
- **A redelivery starts no second walk**: the walk's run carries the
  delivery's keys, as a spawned run does.

## `delivery: sync` — a delivery that syncs a bound document

A webhook can sync a document or a folder bound to an outside copy
(`Document op=set_remote`) instead of starting a run: a forge `push` event
pulls a bound repository directory, for example.

```yaml
webhooks:
  handbook-push:
    enabled: true
    provider: github
    events: [push]
    delivery: sync
    auth: { kind: hmac, signing_secret_env: LOOMCYCLE_HANDBOOK_SECRET }
    document_sync: { scope: tenant, under_path: /kb/handbook, direction: pull }
```

- The target is the definition's only: `document_sync.scope` (`tenant` or
  `user`), a `document_id` or an `under_path` (exactly one) and an optional
  `direction`. Nothing in the body reaches it, so `payload_mapping` is
  refused, as are `agent`, `channel`, `team`/`vars`, `user_tier`,
  credentials, `metadata`, `on_complete` and `sync_response`.
- A verified delivery is answered `202` with `"delivery": "sync"`; the sync
  runs after the answer (at most two minutes), and how it went is in the
  binding's state (`Document op=get_binding`), its audit line and the log.
  The sync does not read which files the push changed: a folder sync reads
  the repository's changes against its base itself.
- The sync acts as the definition's author, as if the author called
  `Document op=sync`; a yaml webhook has no author, syncs scope `tenant`
  only, and acts as the binding's subject; a `WebhookDef` must be written by
  a caller with an access-control set, so it has an author. From a run,
  writing one needs the agent's `document_sync` grant for its direction
  (both, when it names none), recorded on the webhook (`author_grant`): a
  delivery whose direction, or whose binding's own direction, is outside it
  is refused.

## A team's own webhooks

A team definition can declare webhooks of its own under `local.webhooks`
(see the agent-teams article). They are not webhook definitions: each lives
in its team, answers only while a walk of the team is running, and always
publishes the request body into one of the team's own channels.

```
POST /v1/_teams/{tenant}/{team}/webhooks/{name}     a team in a tenant
POST /v1/_teams/{team}/webhooks/{name}              a team in the shared tenant
```

```json
{"local": {"webhooks": {"github": {
  "channel": "./events",
  "auth": {"kind": "hmac", "header": "X-Hub-Signature-256",
           "signing_secret_env": "LOOMCYCLE_GH_TEAM_SECRET"},
  "payload_mapping": {"user_id": "$.sender.login"}}}}}
```

- **Same receiver, same rules.** The `auth` block is a runtime webhook
  definition's, checked by the same rules; the secret is the name of a
  `LOOMCYCLE_*` env var, or `auth.secret`, a stored credential of the team's
  tenant (see **The signing secret**); a delivery is verified before it is parsed, deduped,
  rate limited at the default rate (60 a minute, bursts of 10), and answered
  with the same codes. Dedup and rate are kept per team webhook, apart from
  any webhook definition of the same name.
- **Not running is not found.** With no walk of the team running, or no such
  team, webhook or tenant, or a retired version, the answer is
  `404 {"error":"unknown_webhook"}` — the same bytes as an unknown webhook
  definition, before anything is verified.
- **Takes only** `auth`, `channel` (`./<name>`) and `payload_mapping`
  (`user_id` only). Everything that would start or shape a run is refused
  by name.
- **Authoring** is gated like `WebhookDef` create: only an author who could
  create a webhook definition may declare one.
- **Not in triage.** `recent-deliveries` and `/test` address webhook
  definitions by name and cannot name a team's; its verdicts are on the
  `webhook.receive` span.
- **Any instance.** Every instance sharing the database answers while a walk
  of the team runs on any of them: the walk records the webhooks it opens and
  removes the record when it ends. A crashed instance's record stops counting
  within about three walk heartbeats. Its deliveries are deduplicated across
  instances and restarts for a day, as a `delivery: channel` webhook
  definition's are.

## The signing secret

The verification secret — the HMAC key, or the token a bearer webhook
compares — is named in one of two ways, never both. Neither puts the secret
itself in the definition. It is consumed by the receiver for the
constant-time MAC/bearer compare and never reaches the agent.

**An env var.** `signing_secret_env` (HMAC) / `bearer_token_env` (bearer) name
an env var the receiver authorizes via the rules under **Enabling** above: a
`LOOMCYCLE_*` (or known third-party) name is auto-allowed; a static webhook's
declared name is auto-trusted, and only verifies: it is never handed to a run,
listed or not. A definition written at runtime and a team's own webhook take a
`LOOMCYCLE_*` name only, which needs no list entry, or a stored credential
(below). loomcycle's own secrets are refused, when
the definition is written and when a delivery arrives. Rotate by changing the
env var and restarting.

**A stored credential.** `auth.secret: "$cred:<name>"` names a tenant-level
credential of the definition's own tenant (the tenant that wrote it; for a
team's own webhook, the team's). It is read when a delivery arrives and kept
by each replica for 5 seconds, so a new value — or an expired or deleted
credential — takes effect within 5 seconds, with no restart, and a secret per
repository needs no new env var.

```yaml
auth:
  kind: hmac
  header: X-Hub-Signature-256
  secret: "$cred:gh-hook-acme-app"
  previous_secret: "$cred:gh-hook-acme-app-old"   # only while rotating
```

- **Store it so it can never be sent.** Create the credential with
  `allowed_urls: []` (CredentialDef `op=create scope=tenant`). That refuses it
  to every MCP header, hook and peer; the receiver only compares it, so it
  still verifies.
- **Only a reference.** A literal in `secret` or `previous_secret` is refused
  when the definition is written: it would be stored in the definition.
- **It must exist.** When the definition is written, the credential must be a
  tenant-level credential of the author's tenant; another tenant's, or one
  that does not exist, is refused. (An admin outside a run is not
  checked, so the credential may come after the definition.)
- **Rotating.** Store the new value under a new name, fork the definition with
  `secret` naming it and `previous_secret` naming the old one: a delivery
  signed with either is accepted, and both are always compared. Then fork
  again with only `secret` (naming a new `secret` drops `previous_secret`
  unless the fork names it too), or delete the old credential — a
  `previous_secret` that no longer resolves is simply not used.
- **Changing form.** A fork that names `secret` drops the env name it
  inherited, and one that names `signing_secret_env` or `bearer_token_env`
  drops `secret` and `previous_secret`.

A missing or unresolvable secret **fails loud** to the operator and opaque to
the sender: `503 {"error":"unavailable"}` (so the sender retries once it is
fixed), with the env var or the `$cred:` reference named only in the server
log and the delivery log (`unresolvable_secret`).

## MCP-tool bearer tokens for the spawned run (same as schedulers)

A webhook-triggered **spawn** run is autonomous run creation from a
non-interactive source — exactly like a scheduled run — so it wires
MCP-tool bearers through the **same first-class field and the same resolver
as `ScheduleDef`**: `user_credentials_from_env`. There are two sources, and
both land on the run's `UserCredentials` map, which the MCP HTTP transport
substitutes into `${run.credentials.<name>}` in your `mcp_servers.*.headers`
(the per-run-credentials seam) — so a webhook-spawned agent calls your authorized MCP
servers with per-user/service bearers, just as scheduled and interactive
runs do.

1. **`user_credentials_from_env`** — operator-owned, static, gated as
   **Secret resolution** above says: a runtime definition needs the variable on
   an operator list. The value of each entry is an env-var NAME (validated
   `[A-Z][A-Z0-9_]*`), never a literal secret. This is the same field as
   `ScheduleDef.user_credentials_from_env`, which reads
   `LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST` alone.
   ```yaml
   user_credentials_from_env:
     github: "LOOMCYCLE_GITHUB_PR_REVIEW_TOKEN"   # → ${run.credentials.github}
     slack:  "LOOMCYCLE_SLACK_BOT_TOKEN"          # → ${run.credentials.slack}
   ```
2. **`payload_mapping` → `user_credentials.<name>`** — the webhook-specific
   addition: a *per-event* token projected from the inbound (verified) body,
   e.g. a GitHub App installation token. The payload value **overlays** (and
   wins over) the env-resolved one for the same key; an absent path does not
   clobber the env fallback. A projected value that is, or contains, a stored
   credential reference (`$cred:<name>`, `$ghapp:<name>`, `$oauth:<name>`) refuses the delivery
   with `400 bad_mapping`: only the definition may name a stored credential.
   ```yaml
   payload_mapping:
     user_credentials.github: "$.installation.access_token.value"
   ```

Then reference them in the MCP server config exactly as any other run does:
```yaml
mcp_servers:
  github:
    transport: http
    url: "https://api.githubcopilot.com/mcp/"
    headers:
      Authorization: "Bearer ${run.credentials.github}"
```

### `user_bearer` — the run's bearer, from a stored credential

`user_bearer` sets what `${run.user_bearer}` (and
`${run.credentials.default}`) in an MCP server's headers becomes for the
spawned run. It takes only a stored credential reference, so no token sits
in the definition:

```yaml
user_bearer: "$cred:ccq-hook-token-acme-app"
mcp_servers:            # operator config
  forge:
    transport: http
    url: "https://forge.example.com/mcp"
    headers:
      Authorization: "Bearer ${run.user_bearer}"
```

- **Not opened when the delivery arrives.** The reference rides into the run
  and is resolved for each MCP request, for that server's URL — as a `$cred:`
  value in `user_credentials` is. So a credential restricted by
  `allowed_urls` works, and is sent only where it is allowed to go.
- **A tenant-level credential of the run's tenant,** never a user's or an
  agent's. The run's user may come from the delivery, and neither it nor
  the agent making the call wrote the definition: at their scope a
  same-named personal credential would be sent instead. It comes from the
  definition only — a delivery never sets it.
- **Sent only where a header asks for it.** An MCP server whose headers do
  not use `${run.user_bearer}` or `${run.credentials.default}` never
  resolves it, so a credential restricted to one server does not refuse
  calls to the others.
- **A literal bearer is refused** when the definition is written. Written
  with `WebhookDef`, the credential must already exist at tenant level in
  the author's tenant; an author with no tenant may not set one. An operator
  is not checked, so the credential may come later.
- A snapshot keeps the reference, never a value.
- **A fork keeps the parent's** unless its overlay names `user_bearer`;
  `"user_bearer": ""` removes it.

**No webhook-started run resolves a `$cred:` in its user's own scope** — in
`user_credentials`, an MCP server's headers or an A2A peer's credential. Its
user can come from the delivery, and the delivery's sender is not that user;
it resolves for its agent, then the tenant.

**Channel-delivery** webhooks carry **no** credentials — a channel publish
has no run identity to attach per-user bearers to, and accepting them would
leak a secret onto the message bus. `user_credentials_from_env`,
`user_bearer` (and any `payload_mapping` `user_credentials.*` target) are
**refused at create time** for `delivery: channel`, and so are credentials
on `delivery: team`.

### Who reads a stored webhook

A literal `user_credentials` value is kept in plain text in the database and
is never answered, to anyone: `WebhookDef` shows `[literal value hidden by loomcycle]`
in its place and lists the key in `masked_credentials`. A `$cred:` reference
and a `user_credentials_from_env` name are shown as written; prefer them.

- **Editing.** Send the mask back in a `fork` and the stored value stays.
  Anywhere else the mask is refused, so it is never stored as a value.
- **Forking someone else's.** A new version carries a literal over only when
  you wrote the version it is made from, or you are an operator and it is in
  your own tenant (an admin: any). Otherwise the value is left out, and the new
  version is disabled with the `capture_disabled` marker until those keys are
  supplied, as after a snapshot restore.
- **The definition itself.** An operator reads every one. A member reads the
  versions of a name it holds, and a version it wrote (a fork only when it may
  read what it was forked from). Any other version comes back with
  `redacted: true`, no `definition`, the class of its holder (`holder`) and
  whether it is the active one (`active`).

### After a snapshot restore: `capture_disabled`

A literal `user_credentials` value never travels in a snapshot. A webhook
that held one is restored with a `capture_disabled` marker listing the
stripped keys, and it answers every delivery with `404` whatever its
`enabled` flag says. Re-enable it with a `fork` whose own overlay supplies
every listed key (in `user_credentials` or `user_credentials_from_env`) and
sets `enabled: true`; a fork that supplies only some keeps the marker for
the rest. A key counts only when the receiver will use it: a
`user_credentials` value that is not blank, or a `user_credentials_from_env`
variable that is allowlisted (`LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST` or
`LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST`) and set. While keys are missing the
result lists them in `disabled_until_credentials_supplied`, and
`unusable_credentials` says why a key you did name did not count. A fork
merges both credential maps key by key with the parent's, so re-supplying
the stripped keys keeps every other credential; an empty value removes a
key. A `create` on the same name writes a new version and follows the
same rules. An overlay can neither set nor clear the marker: one that
names `capture_disabled` is refused.

**An overlay is read as written.** A key the definition does not have (a
misspelling, or a field a newer server knows), a key written twice, a key
that matches a field only by ignoring its case, and a key the server sets
(`operator_key_restricted`, `isolated`, `capture_disabled`) are refused,
where they used to be dropped without a word. An older server drops keys it
does not know, so read a definition back after writing it.

## A user the tenant knows — `require_known_user`

By default the `user_id` a delivery names is a label: nobody checks it, and a
run is recorded under whatever name the body holds (a GitHub login, say). To
accept only your own users:

```yaml
  tracker-task:
    delivery: spawn
    agent: worker
    tenant_id: acme
    require_known_user: true
    payload_mapping:
      user_id: "$.assignee"
```

- A delivery whose `user_id` is missing, or is not an **active** user of the
  tenant the run executes in, answers `400 unknown_user` and starts nothing.
  The answer does not say which.
- It needs `payload_mapping.user_id`, on `delivery: spawn` or `team`.
- Off by default. A fork keeps the parent's; `require_known_user: false` turns
  it off.
- It changes only which deliveries are accepted. The run still does not use
  that user's own stored credentials.

## A run that acts as its user — `act_as_user`

A webhook's run is recorded under the user a delivery names, but it never
reads that user's own stored credentials. An admin can let it:

```yaml
  tracker-task:
    delivery: spawn
    agent: worker
    tenant_id: acme
    act_as_user: true
    act_as_users: ["alice", "bob"]   # optional: nobody else
    auth: { kind: hmac, header: X-Signature, signing_secret_env: LOOMCYCLE_TRACKER_SECRET }
    payload_mapping:
      user_id: "$.assignee"
```

- A `$cred:` the run resolves is looked up for its agent, then **its user**,
  then the tenant, as in a run the user started.
- The run is held to two sets of access rules: the user's and the webhook
  author's. What either denies is denied. An isolated user's run is isolated.
  What the run writes to start later (a schedule, a webhook, a team's
  subscription, a surface or its feeds) is held to both sets too, and a
  schedule, webhook or team subscription it wrote stops when the account of
  either is disabled or removed. It may not bind a
  document to a remote: a binding records one subject.
- It implies `require_known_user`. With `act_as_users`, a user who is not
  listed gets the same `400 unknown_user`.
- It needs `auth.kind: hmac`: the signature covers the body that names the
  user. A bearer secret can be sent again with another body.
- The secret must be `signing_secret_env`. One stored as a credential
  (`auth.secret`) is refused: whoever may write the tenant's credentials could
  replace it and sign as any user.
- Only an **admin** outside a run may set it, or the operator's yaml. A fork by
  anyone else drops it, keeps the user check on, and answers
  `act_as_user_dropped`. Anyone who may retire such a version can switch it off;
  only an admin brings it back.
- Each run it starts writes a `trigger_acts_as_user` audit record: the webhook,
  its version, the user and the run.
- `delivery: spawn` and `team` only. A team's own webhooks do not have it.

**The risk.** Whoever holds the signing secret can start this agent as any user
the webhook accepts, with text of their own in the prompt and that user's
credentials within reach of the agent's tools. Give the agent few tools, list
the users, and keep the secret as carefully as a password.

## `tenant_id` — which tenant the spawned run executes as

Set `tenant_id:` on a webhook def to make its **spawn** run execute as that
tenant: the run resolves that tenant's agents / skills / MCP servers and its
memory and run records are isolated to the tenant (multi-tenant
boundary). Omit it (`""`) for a shared/default run with no tenant scoping.

```yaml
  github-pr-review:
    delivery: spawn
    agent: reviewer
    tenant_id: acme            # spawned run executes as tenant "acme"
```

**Security — the tenant comes from the static def ONLY, never the payload.**
Unlike `user_id` (which an operator MAY project from the signed body via
`payload_mapping`, accepting that it is only as trustworthy as the per-def
signing secret), there is deliberately **no** `payload_mapping`
or `run_metadata.*` path for the tenant. The inbound body is attacker-
influenceable; letting it select the tenant would let a sender steer the run
into another tenant's agents/skills/memory. `tenant_id` is def-content
(operator-authored), flows to `RunInput.TenantID`, and cannot be overridden
from the wire.

`user_tier` is pinned the same way: it comes from the def's `user_tier`,
and a `payload_mapping` entry that targets it is ignored (config load warns
about it). A sender must not be able to pick the plan its run is billed and
routed under. A definition written through the WebhookDef tool can set
`user_tier` too; it must name one of the server's `user_tiers`.

**Through the WebhookDef tool, `tenant_id` may name only your own tenant
unless you are an admin calling from outside a run.** Omitted, it defaults to your tenant. A non-admin
`create` or `fork` whose `tenant_id` names another tenant is refused, and so
is a `fork` of a definition whose runs already execute in another tenant —
set `tenant_id` to your own tenant in the fork's overlay to re-home it. The
operator's yaml may still name any tenant.

## Response policy

`202 Accepted` with `{run_id, webhook_name, delivery_id}` (async, the
default). `?sync=true` (when the Def's `sync_response.enabled`) blocks on the
run-state bus until the run reaches a terminal state — `200` with the
status, or `504` on `sync_timeout_ms`. Channel mode returns `202`. Team mode
returns `202` with the walk's `run_id` in the same shape; it has no sync
mode — follow the walk by that id.

## Never silently degrade

Every outcome is loud and distinct to the operator: `404 unknown_webhook`
for an unknown or disabled name, **and** for a body over the definition's
size limit or a signature/auth failure (the same bytes, so an unauthenticated
sender cannot learn that a name exists), `503 unavailable`
for a secret that does not resolve, `400` malformed body/mapping, `400 invalid_run`
for a delivery that names an agent or a team walk that cannot start, `429`
rate limit, or too many failed deliveries from the sender's address, `503`
runtime unavailable. A rate-limited or rejected delivery does **not**
burn its `delivery_id`, so the sender's retry is processed rather than
dropped as a replay.

**A `404` from a webhook you created means a wrong secret or signature** (or a
body over its size limit). The sender sees the same answer as for a name that
does not exist; the delivery log shows why (`GET
/v1/_webhooks/{name}/recent-deliveries` lists the verdict, e.g. `rejected_sig`
or `rejected_body`, and `WebhookDef op=get` counts refusals by reason), and so
does the server log.

**Failed deliveries are limited.** An address with **20** failed deliveries to one
webhook name within **15 minutes** is paused at that name for 15 minutes: what
fails from it then gets `429 {"error":"rate_limited"}` with a `Retry-After`,
instead of `404`. The sender sees a failed delivery either way.

- **Use a secret of 32 or more random bytes.** Several senders can share one address
  (a forge's servers, a NAT, a proxy), and with a secret that long a right delivery
  is always accepted, however many others fail from its address. With a shorter one
  a delivery from an address that is failing can be refused for up to 15 minutes:

  | Secret (`hmac` or `bearer`) | Every delivery from the address to the webhook is refused |
  |---|---|
  | 32 bytes or more | never |
  | 16 to 31 bytes | after **1000** failures there within 15 minutes, for what is left of those 15 minutes |
  | under 16 bytes | after **20** failures there, for 15 minutes |

  The length is that of the secret as it is stored, in bytes: a hex secret counts
  its digits. During a rotation the current and the previous secret each go by
  their own length. Only failures at the webhook itself count here, never failures
  at a webhook of the same name in another tenant.
- A right delivery that is refused this way usually gets the `429`. It gets `404`
  when the name itself is not paused at that moment, as any failed delivery does.
- Every `404` above counts as a failure: a wrong, missing or stale signature, a
  wrong bearer, a body over the limit, an unknown or disabled name, a team's own
  webhook while no walk of the team runs. A delivery that verified never counts,
  nor does a `503`. What an address sends while paused does not prolong the pause.
- Whether a failed delivery gets `404` or `429` goes by the address **and** the
  name in the URL, whatever the tenant in it and whether or not the name takes
  deliveries. Other addresses are not affected.
  An IPv6 address counts by its /64.
- Once a name has had **100** failures in 15 minutes from all addresses together,
  an address is paused at **3** instead of 20. What an address sends while it is
  paused is not among the 100, so one address adds at most 20.
- The admin's `/test` dry-run counts with the deliveries and answers `429` too. Of a
  `bearer` webhook without `auth.header` it does not count: the dry-run's
  `Authorization` is the admin's own token, so such a webhook cannot be dry-run.
- The numbers are fixed. Each replica counts for itself, as it does for
  `rate_limit`.
- The server log warns when an address is paused, and when a webhook reaches the
  100, with the webhook, the address and the number of failures. The delivery log
  lists a delivery refused unchecked as `rejected_paused`; any other
  keeps its own verdict (`rejected_sig`, `rejected_body`). Different wrong bearers
  also count for the auth guard, until the address is paused. It raises its alarm
  for the target `webhook:<webhook>`.
- The limit applies in every mode of the auth guard.

Behind a reverse proxy, set `auth.trusted_proxies`. Without it the address is the
proxy's, so all senders share one, and one sender with a wrong secret pauses it for
all of them.

What an unauthenticated sender can still tell: a `503 unavailable` comes only
from a definition that exists but whose secret does not resolve (or that asks
for no auth the operator has not enabled) — it stays `503` so the sender
retries once that is fixed; and a live definition verifies the signature
before it answers, so its `404` can take measurably longer than an unknown
name's.

A **replayed valid delivery** (a re-send of an already-accepted
`delivery_id`, within the dedup window) is **not** an error — it is only
reachable after the signature has already verified, so it is an idempotent
re-delivery, not an attacker. The receiver acks it **`200`** with
`{deduped: true}` and the original `run_id` (when the spawn path recorded
one), matching the GitHub/Stripe redelivery contract, and does **not** spawn
a second run. (A sender that retries on non-2xx therefore stops, rather than
rotating its secret on a misread refusal.)

## on_complete

Spawn-delivery webhooks may declare `on_complete` hooks that fire after the
run finishes: `channel.publish` and `memory.set` are wired; `mcp.call` is
reserved (logged + skipped until an MCP caller is wired, same as the
scheduler). A hook failure is logged and never affects the run.

A `channel.publish` hook publishes `{webhook_name, run_id, agent_id,
payload}`. With `include_result: true` it also carries the run's final
output as `result`: the parsed value when the whole output is one JSON
value, otherwise the text as a string; past 64 KiB the text is cut (at a
UTF-8 boundary) and the message adds `result_truncated: true`. A run that
did not complete (failed, cancelled, or rejected by its reviewer) or left
no answer gives `result: null`: the hook fires for every run the webhook
started, and only a completed run's answer is handed on. Off by default, so existing hooks publish exactly
what they did; refused on `memory.set` and `mcp.call`.

## Triage (admin-gated)

Three endpoints help debug a webhook that's silently failing (the receiver
POST itself is unauthed — it uses the per-Def secret). Each needs an
**admin** bearer (`substrate:admin` or the shared `LOOMCYCLE_AUTH_TOKEN`);
a `substrate:tenant` token gets 403, even for its own tenant's webhook.

Each acts on the webhook that `POST /v1/_webhooks/{tenant}/{name}` resolves
to, with `{tenant}` taken from `?tenant=`. Without it they use the
bearer's own tenant, so to reach a tenant-owned webhook pass
`?tenant=<that tenant>`.

- `GET /v1/_webhooks/{name}/recent-deliveries?limit=50&tenant=acme` — the
  last N invocations with `delivery_id`, `verdict`
  (`accepted`/`accepted_replay`/`rejected_sig`/`rejected_paused`/`rejected_rate`/
  `unresolvable_secret`/…), `received_at`, `run_id`. Two tenants'
  same-named webhooks have separate lists. A POST to a name that resolves
  to no webhook is not listed.
- `POST /v1/_webhooks/{name}/test?tenant=acme` — dry-run: POST a sample
  body + signature and get back `{would_accept, verdict, run_input_preview}`
  (credential **key names** only, never values). No run is created. A
  disabled webhook, or one restored from a snapshot without its
  credentials, is a 404 here just as it is to a real delivery.
- `GET /v1/_webhooks/{name}/delivery-counts?tenant=acme` — how the
  webhook's deliveries ended since it was first counted, summed over every
  replica: `{"webhook_name": …, "deliveries": {accepted, duplicate, ping,
  ignored, filtered, refused: {<reason>: n}, other: {timeout|client_gone: n},
  last_at}}`. A refusal's reason is `signature`, `secret`, `event`, `shape`,
  `paused`, `body`, `mapping`, `rate`, `dedup_key`, `disabled`, … (the verdict without
  its `rejected_` prefix).

### Delivery counters

`recent-deliveries` is this replica's last 50, gone on restart. The counters
are the durable totals, and a **tenant operator** reads them too: `WebhookDef
op=get` shows them under `status.deliveries` for its own definitions.

- Every delivery to a webhook that resolves is counted once, under how it
  ended, before the signature check as well as after. A request to a name
  that resolves to no webhook is counted nowhere, and neither is a team's own
  webhook.
- Each replica counts in memory and adds what it counted to the store every
  30 seconds, never once per delivery — the receiver answers requests no one
  has authenticated yet, and a write per request would let anyone write to
  the database at will. So the totals are **up to 30 seconds behind**, and a
  replica that **crashes** loses what it counted since its last write. A
  clean shutdown writes the last of them.
- Counted per definition name in its tenant, across versions. A
  shared-tenant `WebhookDef` whose name the operator's yaml also declares is
  not served — the yaml webhook is — so `get` shows the yaml webhook's
  counts.
- No body text and no header value is counted or stored.
- A snapshot does not carry them: a restored instance counts from zero.

## Provider recipes

Copy-paste starting points for well-known sources. Each shows the
`WebhookDef` (the `op: create` body is the same object under `"op":"create",
"name":"…"`), the env vars to set, and where the provider's secret comes
from. All are verified against the receiver's signature handling.

### GitHub — PR opened → review it (spawn)

GitHub signs the raw body HMAC-SHA256 as `X-Hub-Signature-256: sha256=…`,
with a unique `X-GitHub-Delivery` id. Carry the org's GitHub MCP bearer from
the operator env, and (optionally) overlay the per-event App installation
token from the payload.

```yaml
webhooks:
  github-pr-review:
    enabled: true
    delivery: spawn
    agent: pr-review-agent
    auth:
      kind: hmac
      header: "X-Hub-Signature-256"
      signing_secret_env: "LOOMCYCLE_GITHUB_WEBHOOK_SECRET"
      delivery_id_header: "X-GitHub-Delivery"
    user_credentials_from_env:
      github: "LOOMCYCLE_GITHUB_TOKEN"            # → ${run.credentials.github}
    payload_mapping:
      goal:    "$.pull_request.title"
      user_id: "$.sender.login"
      user_credentials.github: "$.installation.access_token.value"  # per-event token wins
```
GitHub repo settings → Webhooks → Secret = `LOOMCYCLE_GITHUB_WEBHOOK_SECRET`;
content type `application/json`.

### Stripe — payment event (spawn or channel)

Stripe's `Stripe-Signature: t=…,v1=…` signs `<t>.<body>` (the receiver's
default envelope). Stripe sends no delivery-id header, so omit
`delivery_id_header` — the body-hash fallback dedups identical events (each
event's unique `id` is in the body).

```yaml
webhooks:
  stripe-payment:
    enabled: true
    delivery: spawn
    agent: billing-agent
    auth:
      kind: hmac
      header: "Stripe-Signature"
      signing_secret_env: "LOOMCYCLE_STRIPE_WEBHOOK_SECRET"   # whsec_…
    payload_mapping:
      goal: "$.type"                  # e.g. "invoice.payment_failed"
      run_metadata.event_id: "$.id"
```

### Linear — issue created (spawn)

Linear sends a bare hex HMAC-SHA256 of the body in `Linear-Signature` (no
prefix, no timestamp — the bare-hex envelope).

```yaml
webhooks:
  linear-issue:
    enabled: true
    delivery: spawn
    agent: triage-agent
    auth:
      kind: hmac
      header: "Linear-Signature"
      signing_secret_env: "LOOMCYCLE_LINEAR_WEBHOOK_SECRET"
    payload_mapping:
      goal:    "$.data.title"
      user_id: "$.data.creator.email"
```

### GitLab — merge request (spawn, shared-secret token)

GitLab does not sign; it sends a raw shared secret in `X-Gitlab-Token`. Use
`kind: bearer` with `header:` set so the receiver compares that header's raw
value constant-time.

```yaml
webhooks:
  gitlab-mr:
    enabled: true
    delivery: spawn
    agent: mr-review-agent
    auth:
      kind: bearer
      header: "X-Gitlab-Token"
      bearer_token_env: "LOOMCYCLE_GITLAB_WEBHOOK_TOKEN"
    payload_mapping:
      goal:    "$.object_attributes.title"
      user_id: "$.user.username"
```

### Generic / internal service or n8n (bearer, Authorization)

Any source that can send `Authorization: Bearer <token>` (n8n, Zapier, an
internal service). Omit `header:` for the standard Authorization shape.

```yaml
webhooks:
  internal-event:
    enabled: true
    delivery: spawn
    agent: ops-agent
    auth:
      kind: bearer
      bearer_token_env: "LOOMCYCLE_INTERNAL_WEBHOOK_TOKEN"
    payload_mapping:
      goal: "$.message"
```

### CI build done → wake a waiting agent (channel)

An agent parked on `Channel.subscribe("_system/webhook.ci-build-done")` is
woken when the build callback arrives. No run, no credentials.

```yaml
webhooks:
  ci-build-done:
    enabled: true
    delivery: channel
    channel: "_system/webhook.ci-build-done"
    auth:
      kind: hmac
      signing_secret_env: "LOOMCYCLE_CI_WEBHOOK_SECRET"   # default X-Loomcycle-Signature envelope
      delivery_id_header: "X-Delivery-Id"
    payload_mapping:
      build_id: "$.build.id"
      status:   "$.build.status"
```

### Signature schemes — supported vs not yet

Supported today: HMAC-SHA256 over the raw body as **`sha256=<hex>`**
(GitHub), **`t=,v1=<hex>`** over `<t>.<body>` (Stripe), **bare `<hex>`**
(Linear and custom sources), and a **shared-secret bearer** (in
`Authorization` or a custom header — GitLab/n8n/Zapier/internal).

Not yet supported (the secret resolves but verification would fail —
prefer the bearer fallback or an upstream verifier for these until added):
**base64-encoded** HMAC digests (e.g. Shopify's `X-Shopify-Hmac-Sha256`),
and custom signed-payload constructions that sign more than the raw body or
`<t>.<body>` (e.g. Slack's `v0:<ts>:<body>` with the timestamp in a separate
header).

## Caveats

- **Single-replica v1.** The Layer-1 dedup cache + rate-limit buckets are
  per-replica; the durable layer is the cross-replica backstop — the run's
  `runs.idempotency_key` (Layer 2) for spawn and team mode, a day-long hold
  of the delivery's signed keys for channel mode, and a `dedup_key`'s hold
  for its lifetime. Cluster-wide rate limiting
  is a later concern.
- **Not a DDoS shield.** Signature verification is cheap and the body is
  size-capped, but front-line flood protection belongs at your ingress; the
  per-Def rate limit caps *accepted* invocations (runtime protection), not
  unauthenticated noise.

**Bottom line:** `WebhookDef` is the signed-by-default front door for
external events — one substrate shape for "an outside system wants to start
(or wake) an agent," with the verify-before-parse, fail-loud, retry-safe
discipline a trust boundary needs.
