---
name: scheduled-runs
description: Scheduled autonomous agent runs — operator-authored cron schedules + dynamic per-user forks + on_complete delivery hooks; a tick can instead publish to a channel or start a team walk. v1.x substrate.
---
Loomcycle v1.x introduces a ScheduleDef substrate primitive
(parallel to AgentDef / SkillDef / MCPServerDef) that lets operators
express "build this `RunInput` on this cron, for this user, with
these credentials." The scheduler is reframed as an entity that
creates standard agentic runs — per-tool authorization (the
`user_credentials` map) flows through unchanged. The scheduler
is transparent: once a scheduled run is in flight, it's
indistinguishable from a `POST /v1/runs` caller's run that
supplied the same credentials map directly.

This is **off by default** in the sense that operators with no
`scheduled_runs:` yaml entries see no sweeper activity. The
substrate tables exist; the substrate-CRUD path (future) accepts
dynamic forks but nothing fires until something is scheduled.

## Yaml shape (two entry styles)

```yaml
scheduled_runs:
  # ─── Template style — orchestrators fork per user ───
  job-search-template:
    agent: job-search-batch
    prompt:
      - role: user
        content:
          - type: trusted-text
            text: "Run the daily job search batch. EXPECTED_RESULTS: 30"
    user_tier_schedules:
      low:    "0 6 1,11,21 * *"        # 3×/month
      middle: "0 6 1,8,15,22 * *"      # 4×/month
      high:   "0 6 * * *"              # daily
    required_credentials: [jobs, slack, telegram]
    timezone: "Europe/Berlin"
    enabled: true
    on_complete:
      - kind: mcp.call
        server: telegram
        tool: send_message
        args:
          chat_id: "{{user.telegram_chat_id}}"
          text: "{{run.final_text}}"

  # ─── Standalone style — operator-owned cron ───
  alarm-summary-weekly:
    agent: alarm-summarizer
    user_id: operator@example.com
    user_credentials_from_env:
      slack: LOOMCYCLE_OPERATOR_SLACK_BEARER
      jobs:  LOOMCYCLE_OPERATOR_JOBS_BEARER
    schedule: "0 9 * * 1"              # Monday 09:00
    prompt:
      - role: user
        content:
          - type: trusted-text
            text: "Summarise the past week's alarms."
    timezone: "UTC"
    enabled: true
    on_complete:
      - kind: channel.publish
        channel: _system/operator-digest
        payload: { text: "{{run.final_text}}" }
```

Two entry styles share the same struct shape; the validator detects
which by `user_id != ""`. A template has no `user_id` and offers
`user_tier_schedules` per-tier cron defaults plus a
`required_credentials` manifest that forks must satisfy. A
standalone entry has an explicit `user_id` and a single `schedule:`.

Mutual exclusion: a template can't fix one cron AND offer per-tier
defaults. The config validator refuses at boot.

## `delivery: team` — a tick that starts a team walk

A schedule's `delivery` decides what a tick does: `run` (the default)
invokes `agent`, `channel` publishes a tick to `channel`, and `team`
starts a walk of a team.

```json
{"schedule": "0 6 * * 1", "delivery": "team", "team": "weekly-report",
 "vars": {"repo": "loomcycle", "user": "u-42"}, "input": "optional literal walk input"}
```

```yaml
scheduled_runs:
  weekly-report:
    delivery: team
    team: weekly-report
    vars: { repo: loomcycle, user: u-42 }
    input: "optional literal walk input"
    schedule: "0 6 * * 1"
    enabled: true
```

Through the tool:
`{"op": "create", "name": "weekly-report", "overlay": {"schedule": "0 6 * * 1", "delivery": "team", "team": "weekly-report", "vars": {"repo": "loomcycle"}}}`.

- **The tick starts the walk, and the schedule follows it to its end.** It
  is the same start as `TeamDef op=run mode=detach`: the walk gets its own
  run and carries on in the background. While it runs the schedule reads
  `last_status: running` with `last_run_id` the walk's run id; when it ends,
  the schedule records how (`completed`, `failed`, `cancelled`). No time
  limit applies to the walk.
- **`vars`** are name → literal text for variables the team declares, under
  the rules a value given to `op=run` follows (never expanded; no `{{` or
  `}}`; at most 4096 bytes). `input` is the walk's input; omit it for none.
- **The team is looked up when the tick fires**, in the schedule's own
  tenant (`tenant_id`) and nowhere else. A team may be created after the
  schedule that names it.
- **A tick that cannot start a walk starts nothing**: the team is missing or
  retired, the schedule sets a variable the team does not declare, or the
  team refuses a value or the input. The reason is logged and recorded as
  the schedule's `last_error` with `last_status: failed`, the schedule moves
  on to its next time, and the tick does **not** count toward `max_fires` —
  a one-shot schedule is still there once the team is fixed.
- **Refused on a team tick**, when it is written: `agent`, `channel`,
  `prompt`, `on_complete`, credentials (`required_credentials`,
  `user_credentials`, `user_credentials_from_env`, `user_bearer`) and
  `metadata`. Each
  configures an agent run, and the walk's members resolve their own; put
  what should follow the walk in the team's own hooks. `team`, `vars` and
  `input` are refused on the other deliveries.
- The walk runs as the schedule's `user_id` in its `tenant_id`, with the
  access its author had, exactly as the schedule's agent run would.

## `delivery: sync` — a tick that syncs a bound document

A schedule can sync a document or a folder bound to an outside copy
(`Document op=set_remote`) instead of starting a run. It serves remotes that
send no event, and catches up the others.

```yaml
scheduled_runs:
  handbook-mirror:
    delivery: sync
    schedule: "*/15 * * * *"
    document_sync: { scope: tenant, under_path: /kb/handbook, direction: both }
```

- `document_sync.scope` is `tenant` or `user`; name a `document_id` or an
  `under_path` (a bound folder), exactly one; `direction` is `pull`, `push`
  or `both`, and empty runs the binding's own.
- The tick acts as the definition's author, as if the author called
  `Document op=sync`: the author's `sync` and `write` rights on the document
  are asked, and the binding's subject is asked again as on every sync. A
  yaml schedule has no author and acts as the binding's subject; in scope
  `user` it needs `user_id` (whose user scope holds the binding). A
  `ScheduleDef` in scope `user` reaches its author's own user scope.
- Writing one needs an author to act as (a caller with an access-control
  set), and its `user_id` must be one the author may act as; only the
  operator's yaml acts with no author. From a run it also needs the agent's
  `document_sync` grant for the direction it names (both, when it names
  none); that grant is recorded on the schedule (`author_grant`), and a tick
  whose direction, or whose binding's own direction, is outside it is
  refused.
- Refused here: `agent`, `prompt`, `channel`, `team`/`vars`/`input`,
  `on_complete`, credentials, `metadata` and `concurrency_policy`. Missed
  slots collapse into one tick. A refused or failed sync is a failed fire,
  and so is one that takes longer than two minutes.
- Other schedules do not wait for a sync. A slot that comes due while the
  schedule's previous sync is still running on the same replica is skipped
  (`skipped_overlap`). A
  tenant has at most four scheduled syncs running at once on a replica;
  further ones stay due and start on a later tick.

## `max_fires` — bounded / one-shot schedules

`max_fires: N` caps the schedule's LIFETIME fire count. The sweeper
auto-retires the def after its Nth fire — no external watcher needed.

```yaml
scheduled_runs:
  one-shot-migration:
    agent: migrator
    schedule: "*/5 * * * *"   # next 5-min boundary
    max_fires: 1              # fire exactly once, then retire
    prompt:
      - role: user
        content: [{ type: trusted-text, text: "Run the migration." }]
```

- `0` (default) = fire indefinitely until retired — unchanged behavior.
- `1` = one-shot (pair with a near-future cron for "run once soon").
- `N > 1` = a finite run of N fires.

A run counts when it starts, and the def is retired when that run
finishes — not while it is still running; a slot that comes due while the
last run is still going starts nothing.

Fires of **any** status count (completed / failed / skipped by a token
budget) so a wedged schedule still retires; catch-up fires after an outage
count too — it's a hard lifetime cap regardless of cadence. The
disabled-skip advance (`enabled: false`) does NOT count, so toggling a
schedule off and on preserves its remaining budget.

A run that has to wait for a run slot waits in the run queue. Only a FULL
queue refuses it; then the slot is given back and fired again on the next
tick under the same run key, and that refusal does not count (`last_status:
skipped`, `last_error` ending "the slot is fired again on the next tick"). Retirement flips the def's `retired`
flag (lineage stays visible in `/ui/schedules`); the run-state row's
`fire_count` is the counter. Set it on a substrate fork via the overlay:
`{op:"fork", name:"…", overlay:{max_fires:3}}`.

## What a schedule is doing now

A scheduled run has no time limit and outlives the tick that started it: the
schedule records it as `last_status: running` while it runs, and how it
ended (`completed`, `failed`, `cancelled`) once it does. `on_complete` fires
once, when it completes. If the replica running it dies, another replica
finishes it.

`ScheduleDef op=get` returns the definition plus `run_state`:

| Field | Meaning |
|---|---|
| `next_run_at` | When the next slot comes due. |
| `last_status` / `last_run_id` / `last_error` | The last run, or `skipped_overlap` / `skipped_disabled` for a slot that started nothing. |
| `active_runs` | Every run it started and has not finished: `run_id`, `slot_at`, `catch_up`. Empty when nothing runs. |
| `fire_count` | Fires so far (counts toward `max_fires`). |
| `missed_slots` | Slots the last outage dropped. |
| `catch_up_until` | Present while a `catch_up_max` backlog drains. |

The Web UI's Schedules page shows the same, with links to the running runs.

## `concurrency_policy` — when the previous run is still going

A scheduled run has no time limit, so a long job on a short cron can still be
running when its next time comes. `concurrency_policy` says what that slot
does, for agent (`run`) and `team` schedules alike:

| Value | What the slot does |
|---|---|
| `forbid` (default) | Starts nothing. The schedule records `last_status: skipped_overlap`; the skip does not count toward `max_fires`. |
| `allow` | Starts another run alongside it. Each run records its own outcome and fires its own `on_complete`. |
| `replace` | Cancels the running run (it ends `cancelled`, reason `replaced by the next slot`, with no hooks), then starts. |

```yaml
scheduled_runs:
  hourly-digest:
    agent: digester
    schedule: "0 * * * *"
    concurrency_policy: replace   # a stale digest is worth less than a fresh one
```

- It holds across replicas: whether a run is still going is read from the
  store every replica shares.
- `replace` stops the running run or walk on whichever replica runs it. It
  never starts a run over one it could not stop: if the replica running it
  cannot be reached, the slot is skipped as `forbid` would. A run whose replica
  is gone (it crashed, or was shut down without the run) has nothing left to
  stop: it is recorded `cancelled` with the same reason, and the slot starts.
- Refused on `delivery: channel`, which starts nothing that could overlap. A
  consolidation sweep always runs one at a time per schedule.

## `catch_up_max` — slots missed during an outage

When the scheduler finds a schedule overdue by more than one slot (the
runtime was down or paused, the schedule was paused, or a run outlived
several slots), `catch_up_max` decides what happens to the missed slots:

- `0` (default): they collapse into **one** fire, for the newest missed
  slot. The schedule's `missed_slots` records how many were dropped.
- `N` (at most 1000): the **newest N** run, oldest first; older ones are
  dropped and counted in `missed_slots`. Each catch-up run carries its slot
  in its metadata (`slot_at`, plus `catch_up: true`), so it can tell "the
  06:00 run, executed at 09:12" from a live one.

How the kept slots run follows `concurrency_policy`:

| Policy | Catch-up slots |
|---|---|
| `forbid`, `replace` | One at a time: each waits for the run before it to finish. They are never skipped, and never cancel each other. |
| `allow` | Start at once while fewer than `catch_up_max` of the schedule's runs are going; the rest wait for one to end. |

A disabled schedule, a `delivery: channel` tick and a consolidation sweep
never catch up — an outage is always one fire for them. A gap longer than
100,000 slots (about 70 days of an every-minute cron) also collapses into
one fire.

## `tenant_id` — which tenant the fired run executes as

Set `tenant_id:` on a schedule to make its spawned run execute as that
tenant: the run resolves that tenant's agents / skills / MCP servers and
its memory and run records are isolated to the tenant (multi-tenant
boundary). Omit it (`""`) for a shared/default run with no tenant scoping.

```yaml
  nightly-acme-digest:
    agent: digest
    tenant_id: acme            # run executes as tenant "acme"
    schedule: "0 2 * * *"
    user_id: ops@acme.example
```

It is def-content (lives in the definition, participates in the def's
serialized identity), so a schedule that runs as tenant A is a genuinely
different def than one running as tenant B. The scheduler has no inbound
payload, so there is no way for an external value to set the tenant. It
flows to `RunInput.TenantID`.

**Through the ScheduleDef tool, `tenant_id` may name only your own tenant
unless you are an admin calling from outside a run.** Omitted, it defaults to your tenant. A
non-admin `create` or `fork` whose `tenant_id` names another tenant is
refused, and so is a `fork` or hook edit of a definition whose runs
already execute in another tenant — set `tenant_id` to your own tenant in
the fork's overlay to re-home it. The operator's yaml may still name any
tenant, and so may the operator on an unauthenticated deployment or through
the local stdio MCP server, which has no token to carry the admin scope.
An agent in a run is never the admin, even in a run an admin's token started.

A schedule with no tenant runs in the shared operator layer, but writing one
there does not make it the operator's. Only a schedule an admin wrote with no
tenant — or the yaml's own — may run a memory consolidation fan-out across
every tenant; see `memory-consolidation`.

A stored schedule whose definition names no tenant but that a tenant owns —
written before definitions recorded the tenant — runs, publishes and fires its
hooks in the tenant that owns it. Re-save it to record the tenant. Webhooks
follow the same rule.

## Whose rules a fire runs under — the owner

A schedule written through the ScheduleDef tool records its **owner**:
the `(tenant, subject)` of whoever wrote it, as `acl_owner` in the
definition. Each fire compiles that subject's **current** access-control
rules and narrows the run by them; a run the rules do not allow is
refused, and one whose rules cannot be read is refused rather than run
without them. A schedule from the operator's yaml, or one written with no
rules in force, has no owner.

The owner also records the token that wrote the schedule
(`token_def_id`), but only as provenance: nothing checks whether that
token is still live. **A schedule outlives the token that authored it**,
by design — schedules are meant to fire when no one is signed in, and a
rotated or retired token does not stop them.

**It does not outlive the author's account.** Once the author's user is
disabled (by an operator, a sign-in gate, SCIM or the removal policy),
deleted or erased, or its guest membership has ended, the schedule starts
nothing, whatever it delivers and whichever user it names. Each slot is
recorded as `last_status: failed` with the reason in `last_error`, and does
not count toward `max_fires`; the definition stays. It fires again when the
account is active again, or when another principal writes a new version of it.
A user created again under a deleted subject does not revive it: that account
writes a new version. A hook edit by a caller with no subject (the legacy
token) keeps the owner, so it is refused once that owner was deleted: fork
the schedule instead.
An account that cannot be read holds the slot for the next tick. A schedule
written by a run that a webhook started as its user (`act_as_user`) stops with
the account of that webhook's author too. An owner with
no user record (an operator's or an admin's token, a principal declared in
config) has no account to end, and a schedule with no owner is not checked.

So:

- **To stop a schedule**, retire it (`ScheduleDef op=retire`) or pause it
  (`POST /v1/_schedules/{def_id}/pause`). Retiring its author's token does
  not.
- **To rebind it to someone else**, re-create it (or fork it) as the new
  principal: the owner is always whoever wrote the version, never a field
  an overlay can set.
- **To find schedules whose author's token is gone**, read the owner the
  listings report. `GET /v1/_schedules/list-all` gives each entry the
  active version's `acl_owner {tenant_id, subject, token_def_id,
  token_retired}`, and `ScheduleDef op=get` / `op=list` give each version
  the same block beside its definition. `token_retired: true` means that
  token no longer authenticates (retired, expired or removed); `false`
  means it does. It is absent when no token was recorded, and for an
  owner of another tenant (an admin of one tenant writing a schedule into
  another): that token's status is shown only to an admin. The Web UI
  schedules list marks such an entry "owner token retired".

`POST /v1/_schedules/{def_id}/run-now` does not run anything as its
caller: it moves the schedule's next slot to now, and the scheduler fires
that slot like any other, as the owner. A run you start yourself with
`POST /v1/runs` (or `spawn_run`) for the same agent runs under your own
token instead, so it may be allowed or refused differently from the
schedule's fires.

A schedule starts runs, so outside a run the token that writes one needs
`runs:create`, as `POST /v1/runs` does: `ScheduleDef` `create`, `fork`,
`add_hook`, `remove_hook` and `retire` with `retired: false`, and the
`run-now` and `resume` routes. A token without it gets **403**
`insufficient_scope`; it may still read, pause and retire. `WebhookDef`
follows the same rule. Inside a run the agent's `schedule_def_scopes`
decide.

## Schedules restored from a snapshot

A snapshot carries every schedule with its run state, so a restored
schedule comes back **active** and keeps its `fire_count`: a `max_fires: 5`
schedule that fired 3 times has 2 fires left. A `next_run_at` already in
the past fires once, on the first sweep after the runtime resumes.

Literal `user_credentials` values never travel in a snapshot (references
such as `$cred:<name>` and `user_credentials_from_env` names do). A
schedule that lost a literal comes back with `enabled: false` and a
server-set marker:

```json
"capture_disabled": {"stripped_credentials": ["jobs", "slack"]}
```

To re-enable it, `fork` it with every listed key in `user_credentials` or
`user_credentials_from_env` and `enabled: true`. A key counts only when the
scheduler will use it: a `user_credentials` value that is not blank, or a
`user_credentials_from_env` variable that is on
`LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST` (empty by default) and set. A fork that
supplies only some of the keys stays disabled and keeps the marker with the
keys still missing; its result lists them in
`disabled_until_credentials_supplied`, and `unusable_credentials` says why a
key you did name did not count. Either way the fork starts from the fire
count already spent, never from zero. A `create` on the same name writes a new version of it
and follows the same rules: it keeps the marker unless it supplies every
listed key, and it keeps the fire count. The marker cannot be set or
cleared through an overlay.

A snapshot is a copy, not a lease: restoring one into a second instance
while the first keeps running fires every enabled schedule on both, and
together they can exceed `max_fires`. Disable the schedules on one side.

## What ships in the v1.x.0 substrate PR

This is the data-layer foundation. The agent-facing tool +
scheduler runtime + 4-transport CRUD + Web UI tab ship in
follow-up PRs.

- ✅ `schedule_defs` + `schedule_def_active` + `schedule_run_state`
  tables (Postgres + SQLite migrations)
- ✅ Store interface: `ScheduleDefCreate` / `Get` /
  `GetByNameVersion` / `ListByName` / `ListChildren` /
  `ListNames` / `SetActive` / `GetActive` / `SetRetired`
- ✅ Storetest contract tests (7 cases)
- ✅ `cfg.ScheduledRuns` yaml block + `ScheduledRun` struct
- ✅ Config-load validation (cron syntax, agent name resolution,
  on_complete closed-set kinds, schedule-vs-tier-schedules mutual
  exclusion)
- ✅ `lookup.Schedule(ctx, store, cfg, name)` canonical resolver
  walking static → substrate
- ✅ `SubstrateScheduleDef` JSON-tagged adapter + drift test
- ⏳ `ScheduleDef` built-in tool (5 ops: create, fork, get, list,
  retire) — **next PR**
- ⏳ `internal/scheduler/` package — sweeper goroutine + cron
  parsing + on_complete dispatch — **next PR**
- ⏳ 4-transport CRUD (HTTP + gRPC + MCP `scheduledef` tool + TS
  adapter) — **next PR**
- ⏳ `/ui/schedules` Web UI tab — **follow-up PR**

## Per-tool credentials

This RFC stores the `user_credentials` map in fork rows and passes
it through `RunInput.UserCredentials` when the sweeper fires. All
authorization semantics — substitution syntax
`${run.credentials.<name>}`, sub-agent identity inheritance, the
transcript-exclusion posture, the v0.8.14 back-compat sugar —
live in per-run credentials (see `Context.help per-run-credentials`).

The only credential-related concept introduced by this RFC is the
template-side `required_credentials:` list that forks must
populate; the `fork` op (future) will refuse with
`ErrCredentialsIncomplete` if any required key is missing.

### Who reads a stored schedule

A literal `user_credentials` value is kept in plain text in the database and
is never answered, to anyone: `ScheduleDef` shows `[literal value hidden by loomcycle]`
in its place and lists the key in `masked_credentials`. A `$cred:` reference
and a `user_credentials_from_env` name are shown as written; prefer them.

- **Editing.** Send the mask back in a `fork` and the stored value stays.
  Anywhere else the mask is refused, so it is never stored as a value.
- **Forking someone else's.** A new version carries a literal over only when
  you wrote the version it is made from, or you are an operator and it is in
  your own tenant (an admin: any). Otherwise the value is left out, and the new
  version is disabled with the `capture_disabled` marker until those keys are
  supplied, as after a snapshot restore. A hook edit follows the same rule.
- **The definition itself.** An operator reads every one. A member reads the
  versions of a name it holds, and a version it wrote (a fork only when it may
  read what it was forked from). Any other version comes back with
  `redacted: true`, no `definition`, the class of its holder (`holder`) and
  whether it is the active one (`active`), without its owner or run state.

### Which variables `user_credentials_from_env` may name

Only the variables on `LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST` (empty by default),
for a yaml schedule and a runtime one alike. loomcycle's own secrets
(`LOOMCYCLE_AUTH_TOKEN`, `LOOMCYCLE_PG_DSN`, `LOOMCYCLE_SECRET_KEY`, a
principal's `token_env`, …) are never handed to a run, whatever the list says. Nor is a variable a yaml
webhook, or a yaml team's own webhook, verifies deliveries with (`signing_secret_env`, `bearer_token_env`).

A name on the list is usable as a run credential by **any** definition
author in **any** tenant. List only variables meant to be shared that way. For a
tenant's own secret use a stored credential instead: `user_credentials` with
`"$cred:<name>"`.

`create` and `fork` refuse an overlay that names any other variable. A fork
keeps a name it only carries over from its parent (left out of the overlay, or
repeated there for the same key), unless it is one of
loomcycle's own secrets or verifies a yaml webhook: drop that one with an empty value. For a key a
`capture_disabled` definition still waits for, the answer says why the variable
did not count instead of refusing. A stored schedule
that names a variable it may not use still fires: its run starts without that
credential, and the server log names the schedule and the variable.

### Whose credentials a fired run may use

A `$cred:` reference a fired run resolves — in its `user_credentials`, in an
MCP server's headers, in an A2A peer's credential — is looked up for the
run's agent, then its `user_id`, then the tenant, **but the `user_id` scope
only when the schedule's author could act as that user**: an operator
(admin, or open-mode / stdio, outside a run), or the user themselves. Anyone else who
writes a schedule for someone could otherwise have it send that person's own
credentials.

- It is recorded when the schedule is written (`create`, `fork`) as
  `user_scope_credentials`, set by the server from who wrote it — an
  overlay cannot set it. A hook edit keeps it only when the editor qualifies
  too.
- **Schedules written before this was recorded do not have it,** and resolve
  for their agent and tenant until re-saved by an operator or their user.
  Each fire of one whose `user_credentials` holds a `$cred:` says so in the
  log, with the schedule's name and how to restore it.
- A schedule in the operator's yaml is the operator's, and keeps it.
- A consolidation schedule runs as each target's user: only an
  operator-written one keeps the user scope.

### `user_bearer` — the fired run's bearer, from a stored credential

`user_bearer` sets what `${run.user_bearer}` (and
`${run.credentials.default}`) in an MCP server's headers becomes for the
fired run. It takes only a stored credential reference:

```yaml
user_bearer: "$cred:reports-mcp-token"
```

- **Not opened when the schedule fires.** The reference rides into the run
  and is resolved for each MCP request, for that server's URL — as a
  `$cred:` value in `user_credentials` is. So a credential restricted by
  `allowed_urls` works, and is sent only where it is allowed to go.
- **A tenant-level credential of the run's tenant,** never `user_id`'s or an
  agent's: whoever wrote the schedule need not be its `user_id`, and at that
  user's scope a same-named personal credential would be sent instead. (A
  `$cred:` value in `user_credentials` still resolves for the run's user, as
  before.)
- **Sent only where a header asks for it**: an MCP server whose headers do
  not use the bearer never resolves it.
- **A literal bearer is refused** when the schedule is written. Written with
  `ScheduleDef`, the credential must already exist at tenant level in the
  author's tenant; an author with no tenant may not set one. An operator is
  not checked, so the credential may come later.
- **Refused on `delivery: channel` and `delivery: team`**: it authorizes one
  agent run.
- A consolidation schedule that fans out into other tenants drops it for
  those runs, as it drops `user_credentials`: the reference would resolve
  against the other tenant's credential of that name.
- A snapshot keeps the reference, never a value.

## Closed-set delivery hooks

`on_complete` accepts three hook kinds and no others. The closed
set prevents the hook config from becoming a parallel scripting
surface; agents wanting custom delivery use tool calls inside the
run, not the hook surface.

| Kind | Required fields |
|---|---|
| `channel.publish` | `channel` + `payload` |
| `mcp.call` | `server` + `tool` + `args` |
| `memory.set` | `scope` + `key` + `payload` (as the memory value) |

A `channel.publish` hook publishes `{schedule_name, run_id, agent_id,
payload}`. Set `include_result: true` on it to add the run's final
output as `result`: the parsed value when the whole output is one JSON
value, otherwise the text as a string. Past 64 KiB the text is cut (at a
UTF-8 boundary, sent as a string) and the message adds
`result_truncated: true`; a run that left no answer (or a no-trace run,
whose answer is not kept) gives `result: null`. Off by default, so a hook
without it publishes exactly what it always did. This is how a scheduled
agent ("summarise today's departures as JSON") feeds every surface
listening on a channel without calling the Channel tool itself.
`include_result` is refused on the other kinds, and an operator's
consolidation schedule publishes no `result` (its tenant's hook reports
many passes, not one run).

```yaml
    on_complete:
      - kind: channel.publish
        channel: departures-board
        include_result: true
```

Mcp.call hook dispatch reuses the per-tool credentials map —
the substituted credential value is whatever the schedule fork's
`user_credentials[server]` resolves to.

A hook writes into the tenant its run executed in. For an ordinary
schedule that is the schedule's own tenant (`tenant_id`, or the operator
layer when it has none). An operator's consolidation schedule runs each
pass in its user's own tenant, so its hooks fire once per tenant whose
passes all completed, in that tenant, naming that tenant's run — as one
schedule per tenant would. See `memory-consolidation`.

A `delivery: team` tick has no `on_complete`: put what follows the walk in
the team's own hooks. See "`delivery: team`" above.

A `delivery: channel` tick starts no run, so it lands in the schedule's
own tenant. On a `scope: global` channel a schedule with no `tenant_id`
publishes into the operator layer, which every tenant reads; give the
schedule a `tenant_id` to reach one tenant's channel instead.

## Cron syntax

Standard 5-field cron expressions per
`github.com/robfig/cron/v3`'s `ParseStandard`:

```
┌───────────── minute (0–59)
│ ┌─────────── hour (0–23)
│ │ ┌───────── day of month (1–31)
│ │ │ ┌─────── month (1–12)
│ │ │ │ ┌───── day of week (0–6; 0 = Sunday)
│ │ │ │ │
* * * * *
```

A sharp edge: no natural-language phrases like "every
weekday at noon." If you need scheduling beyond cron's expressive
range, set up multiple entries.

## Related topics

- `agent-teams` — team definitions, their variables, and what a walk is.
- `per-run-credentials` — the per-tool credentials map. The
  scheduler stores credentials in fork rows + passes them through
  RunInput; that topic documents the wire shape + substitution semantics +
  sub-agent inheritance + v0.8.14 back-compat sugar.
- `fairness` — per-user fairness applies to scheduled runs identically
  to on-demand runs (same `Runner.RunOnce` path; same `user_id`
  quota anchor).
- `observability` — scheduled runs emit the same OTEL spans
  on-demand runs do. The sweeper itself emits no spans; only the
  spawned `loomcycle.run` spans (one per fire) appear in traces.
