---
name: fairness
description: How runs are admitted when the runtime is busy — the run queue, the per-user and per-tenant caps, and admission "wait" vs "reject".
---
A run that cannot start at once is **queued**, not refused. It gets a run
row in status `queued` and a `queued` event right away, so the caller has
its ids and can read, cancel or re-attach to it, and it starts when a run
slot frees. A queued run never times out: it waits until it starts, it is
cancelled, or its caller (for a run bound to its caller's connection)
goes away.

Three limits decide whether a run waits:

- **The global cap** (`concurrency.max_concurrent_runs`): every run slot
  is taken. The run waits with reason `global_cap`. Only runs that work
  hold a slot: see "A run that waits for a person" below.
- **The per-user cap** (`concurrency.max_concurrent_runs_per_user`, off
  by default): its (tenant, user) already has that many runs running or
  waiting for a slot. The run waits with reason `user_cap` until one of
  that user's runs ends.
- **The per-tenant cap** (`concurrency.max_concurrent_runs_per_tenant`,
  off by default): its tenant already has that many runs working, over
  all replicas. The run waits with reason `tenant_cap`: see "The
  per-tenant cap" below.

A team walk can wait for one thing more, a place in its team's walk group,
with reason `walk_limit`: see "Limiting how many walks run at once" in
`help(topic="agent-teams")`.

## The queue is fair across tenants and users

Waiting runs are served **round-robin across tenants, then across the
users of the tenant whose turn it is**, FIFO within one user. When a slot
frees, the next in turn gets it, not the oldest request overall: a user
who queued a burst of 20 runs first does not hold back a user who queued
one run after them, and a tenant with 500 users waiting gets as many
slots as one with 5. Calls waiting for a busy provider take turns the
same way. A run that was
already admitted once (a run resumed after a pause or a restart, a run
taking back the slot it lent while it waited for a busy provider) is
served first. An idle chat that wakes is not: see "A run that waits for a
person" below.

## What bounds the queue

| Limit | Default | Past it |
|---|---|---|
| `concurrency.max_queue_depth` | 32 | a new run is refused: 429 `backpressure` |
| `concurrency.max_queued_runs_per_user` | 16 | a run over its user's cap is refused: 429 `per_user_quota_exhausted` |
| half of `max_queue_depth` | 16 | a run over its tenant's cap is refused: 429 `per_tenant_quota_exhausted` |

`max_queued_runs_per_user: 0` refuses a run over the per-user cap at
once, with no waiting. In cluster mode it is counted per replica.

With no per-user cap, `max_queued_runs_per_user` also bounds how many
places one (tenant, user) may hold in the queue for a run slot; runs that
name no user share their tenant's places. Past it the run is refused with
429 `backpressure`, so one caller cannot fill the queue and turn every
other tenant away.

So `admission: "wait"` can still refuse a run: when a queue it would join
is at its bound. That refusal carries `queue_capacity` (the bound) and
`queued_now` (the runs holding it): in the 429 body, in a batch child's
own slot (`spawn_runs`, `POST /v1/runs:batch`), in the gRPC ErrorInfo
metadata, and in the error text. Size the next batch from them and
re-send only the refused runs.

## admission: "wait" or "reject"

Every way of starting a run (POST /v1/runs, the gRPC Run RPC, the MCP
`spawn_run` / `spawn_runs` tools, the batch endpoint, the TS and Python
clients) takes `admission`:

- `"wait"` (the default) queues the run as above.
- `"reject"` refuses it at once instead, with the codes below — for a
  caller that would rather retry elsewhere than wait.

| Code | When | Recommended retry |
|---|---|---|
| `per_user_quota_exhausted` | This user is at its cap | Wait `Retry-After` seconds (server hint: 5) then retry; your own runs free the slot. |
| `per_tenant_quota_exhausted` | This tenant is at its cap | Wait `Retry-After` seconds (server hint: 5) then retry; any run of the tenant ending frees the place. |
| `backpressure` | No run slot is free, or the queue is full | Exponential backoff with jitter; the wait depends on system-wide load. |

A session continuation on POST /v1/sessions/{id}/messages queues the same
way: its stream opens with `session`, `agent` and `queued` while it waits,
and it keeps the session until it has run, so another message to the same
session meanwhile is answered 409 `session_busy`. It always waits;
`admission` applies to a fresh run only. A request to the LLM gateway (and
POST /v1/embeddings) waits for a run slot in the same queue too, taking
turns with runs, with no timeout; it is not a run, so it has no row and no
`queued` event.

## Seeing a queued run

- The run's stream carries `queued` (with `admission.reason` and
  `admission.position`, 1 = next) and, when it starts, `admitted` (with
  `admission.wait_ms`). Both are in the run's transcript.
- Once it runs, each of its model calls that has to wait for its
  provider (the provider's call lane is full, or it has its cap of
  models in flight) reports `call_queued` (`admission.reason` `lane` or
  `models_in_flight`, `admission.position`, `admission.provider`,
  `admission.kind`) and then `call_admitted` (`admission.wait_ms`), on
  the stream and in the transcript. That includes a decision or an
  embedding one of its tools makes (`kind` `decision` / `embedder`);
  background work started from the run does not report on it.
- A single-run read (HTTP GET /v1/runs/{run_id} or /v1/agents/{agent_id}, gRPC GetRun, MCP `get_run`)
  reports `status: "queued"`, `queue_position` and `queue_reason` while
  it waits. For `user_cap` the position counts only that user's waiting
  runs, for `tenant_cap` only that tenant's on this replica.
- Its run id is known while it waits, but it takes no steering yet: a
  message, a retune, a turn cancel or a compaction sent to it is refused
  with 409 `run_queued` (gRPC FAILED_PRECONDITION with that reason; MCP a
  retryable error with that code) until it has started. Nothing was
  applied, so make the same call again once it runs. Cancelling the whole
  run works while it waits.
- A run still queued when loomcycle stops is queued again at the next
  boot, under the same run id, in the order it first queued, and runs to
  its end. Its caller's connection ended with the stop: read it, or
  re-attach to its stream, by run id. A retry with the same
  `idempotency_key` gets that run back; a retry without a key starts a
  second one.
- Its request is stored on its row while it waits, its `user_bearer` and
  `user_credentials` sealed with `LOOMCYCLE_SECRET_KEY`. A queued run
  that cannot come back is failed at the boot with stop reason
  `restarted`, a reason saying why, and its idempotency key released: a
  run with per-run secrets when no `LOOMCYCLE_SECRET_KEY` is set (they
  are never stored in plaintext), a no-trace run (its prompt is stored
  nowhere), or one whose sealed secrets the key at boot cannot open.
- A paused runtime starts no queued run: one whose slot frees during
  the pause keeps it, stays `queued`, and starts on the resume. A
  snapshot carries the queued runs, without their per-run secrets; a
  restore queues them again, and they run without those secrets.

## A run that waits for a person lends its slot

An interactive run waiting for its next message, a run held for review,
and a run waiting for the answer to an Interruption question hold no run
slot: other runs use it. Before such a run goes on it takes a slot back,
whether or not a client is still attached to it. When none is free it
waits: its status stays `running`, and its stream carries `queued` (reason
`global_cap`, no position) and then `admitted`. It is never refused, and
it does not count against the queue bound, so chats that wake together do
not get another user's new run refused.

Such runs wait in the same round-robin queue as new runs, and take turns
there with the same user's new runs. So once the runs that are served
first have their slots, with T tenants waiting and N users of yours among them:

- each tenant gets one of every T slots that free, and each of those N
  users one of every T × N;
- a user's oldest woken run and oldest new run each start within
  2 × T × N slots.

An interactive run counts against its user's cap until it ends, idle or
working, also after its client has left. To free the place sooner than
the idle timeout (one hour by default), cancel the run.

A run that waits for a person keeps its slot when something may still
work under it:

- a background child of it runs, or it has a resident sub-agent open;
- a workspace program that may make model calls is connected to it;
- it asked its question in the same turn as another tool call;
- the one that waits is its sub-agent, or a member of its team walk
  (which gives up its own sub-run slot: see "The sub-run cap" below).

In the first two cases it lends the slot later, while it still waits, if
that work ends. A model call of a program that finds the slot lent (its
first call may come after the run has parked) takes it back. With no slot
free the call waits up to 10 seconds, in its user's turn, and is then
refused with `rate_limited`, to be tried again. Compacting an idle chat by
hand needs a slot too, for the summary: with none free in 10 seconds it is
refused (429, `no_run_slot`).

At most 512 waiting runs per process (`concurrency.max_parked_runs`) lend
their slots, whoever's they are;
past that a run that waits keeps its slot. So one user with more open
chats than that can still hold every slot. A per-user cap
(`max_concurrent_runs_per_user`) is the remedy.

## The per-tenant cap

`concurrency.max_concurrent_runs_per_tenant` bounds how many runs of one
tenant work at once, counted over every replica of the deployment.

- A run counts from its admission until it ends. A run that waits for a
  person and has lent its slot does not count, so idle chats cost a
  tenant nothing.
- A chat that wakes is counted again and never held back: it was admitted
  once. So a tenant can be over its cap for a while. Only new runs wait.
- Runs that name no user count too. Runs with no tenant count together,
  as one tenant. Sub-agents and requests sent outside any run (the LLM
  gateway, `/v1/embeddings`) do not count.
- Waiting runs of a tenant go on in its users' turns. They take at most
  half of `max_queue_depth`, so one tenant at its cap leaves room in the
  queue for the others.
- In a cluster, a place freed on one replica reaches a run waiting on
  another within about two seconds. A replica that is killed keeps its
  runs counted until it is taken for dead (90 seconds without a
  heartbeat, looked for every 60).

## Anonymous calls bypass the per-user cap

Requests without `user_id` (system-initiated, background ops, yaml
callers that omit it) are not counted per user. They still take a run
slot and wait in the queue like any run.

## Sub-agents don't double-count

Sub-runs (spawned via the Agent tool) share the parent's run slot and
its per-user count. A parent run by `user_a` that spawns 5 children
takes 1 slot and 1 per-user count, not 6.

## The sub-run cap

So the caps above do not bound how many sub-agents work.
`concurrency.max_concurrent_sub_runs` (off by default) does, per
replica: every sub-agent and team member, at any depth, takes a sub-run
slot while it works. A starting point is 4 × `max_concurrent_runs`.

- Over the cap a sub-agent waits, in its tenant's and user's turn. It is
  never refused. Its run exists meanwhile with status `running`, and its
  transcript carries `queued` (reason `sub_run_cap`) and `admitted`.
- A sub-agent gives its slot up while it waits for its own children, for
  a person or for a busy provider, and in a `Context` wait, once nothing
  else in its turn still works. So a deep tree finishes even with a cap
  of 1. It takes a slot back before its next turn.
- It keeps the slot while it reads a channel
  (`LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS`, 30 seconds by default). With a
  small cap, do not make sub-agents wait on a channel for each other.
- The time it waits for a slot does not count against its `timeout_ms`.

## Configure

```yaml
concurrency:
  max_concurrent_runs: 8              # global cap
  max_queue_depth: 32                 # waiting runs, all reasons together
  max_concurrent_runs_per_user: 4     # per-user cap (0 = off)
  max_queued_runs_per_user: 16        # waiting runs per user over its cap
  max_concurrent_runs_per_tenant: 0   # per-tenant cap, all replicas (0 = off)
  max_concurrent_sub_runs: 0          # working sub-agents per replica (0 = off)
```

The yaml is the only source of these caps; they also change on a config
reload.

## Validate fairness from observability

**`GET /v1/_concurrency/stats`** (admin) returns the live snapshot:
`active`, `queued` (every waiting run, whatever the reason), `per_user`
(runs running or waiting for a slot, per user) and, with the tenant cap
set, `per_tenant` (`active` and `waiting` on this replica).

**OTEL `loomcycle.queue_wait_ms`** on the top-level `loomcycle.run`
span is the time the run waited for its slot. Graphed per
`loomcycle.user_hash` (the keyed hash spans carry instead of the user
id), it shows whether waits spread across users or land on whoever is
behind a noisy one.

## Choosing a cap value

Pragmatic starting point: **max_concurrent_runs_per_user ≈
max_concurrent_runs / 2** — any user can use up to half the runtime, and
no single one can take it all. With a known number of concurrent users,
per-user cap ≈ global cap / users, rounded up.

## Related topics

- `observability` — OTEL spans and the `loomcycle.queue_wait_ms`
  attribute.
- `loomcycle` — the substrate stance and general architecture.
