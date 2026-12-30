# The `Channel` tool — persistent inter-agent message bus (v0.8.4)

[Tools and tool policy](../TOOLS.md)

Channels are the asynchronous decoupled handoff primitive. One agent publishes JSON payloads to a named channel; another agent subscribes and drains them with cursor-based delivery. Same storage backbone as Memory (sqlite + postgres) plus an in-process notification bus for sub-millisecond same-process subscriber wake-ups.

## Operator setup

Channels MUST be declared in the top-level `channels:` block of `loomcycle.yaml`. No auto-creation; the namespace is operator-owned.

```yaml
channels:
  findings:
    scope: agent              # cursor isolation: agent | user | global
    default_ttl: 86400        # per-message TTL fallback (seconds)
    max_messages: 10000       # bounded storage; oldest trimmed first
    semantic: queue           # informational: queue | broadcast

  alerts:
    scope: global
    default_ttl: 3600
    max_messages: 1000
    semantic: broadcast

  review-queue:
    scope: global
    max_messages: 100
    hold: true                # breakpoint: store, deliver only on release
```

Per-agent ACL via the agent yaml:

```yaml
agents:
  researcher:
    channels:
      publish:   [findings]            # exact match
      subscribe: []                    # one-way producer
  analyst:
    channels:
      publish:   []
      subscribe: [findings, alerts, findings/*]  # trailing /* prefix wildcard
```

Wildcards are anchored at the end (`findings/*` matches `findings/alpha` but NOT `findings`). Mid-string globs are rejected at config-load so a typo can't accidentally grant `*` access.

## Tool surface (what an agent sees)

```jsonc
// Publish (producer side):
{ "op": "publish", "channel": "findings", "value": {...}, "ttl": 3600 }
//   → { "message_id": "msg_...", "channel": "findings", "dropped_oldest": 0 }

// Subscribe (consumer side) — polling, optional long-poll:
{ "op": "subscribe", "channel": "findings", "max_messages": 10, "wait_ms": 0 }
//   → { "messages": [{ "id", "value", "published_at" }], "next_cursor": "msg_...", "channel": "findings" }

// Ack — explicitly commit a cursor (only needed for at-least-once via peek+ack):
{ "op": "ack", "channel": "findings", "cursor": "msg_..." }

// Peek — non-consuming read (debugging or at-least-once consumer pattern):
{ "op": "peek", "channel": "findings", "from_cursor": "cur_0", "max_messages": 10 }
//   → { "messages": [...], "next_cursor": "cur_...", "channel": "findings" }; pass next_cursor as the next from_cursor

// Release — hand the oldest N messages held on a `hold:` channel to
// subscribers. Needs the PUBLISH allowlist (it completes a publish):
{ "op": "release", "channel": "review-queue", "count": 1 }
//   → { "channel": "review-queue", "released": ["msg_..."], "released_count": 1, "still_held": 2 }

// List — informational, reports this agent's allowlists
// (listen only when the agent has a channels.listen allowlist):
{ "op": "list_channels" }
//   → { "publish": [...], "subscribe": [...], "listen": [...] }

// Await — fan-in barrier across MULTIPLE channels (wait for any / all /
// at_least N messages, or a timeout). Non-committing.
{ "op": "await", "channels": ["a", "b", "c"], "mode": "at_least", "n": 3, "wait_ms": 30000 }
//   → { "satisfied": true, "timed_out": false, "mode": "at_least",
//       "fired": ["a","b","c"], "total_messages": 3,
//       "results": { "a": { "messages": [...], "next_cursor": "msg_..." }, ... } }

// Broadcast — symmetric fan-OUT: publish one payload to MULTIPLE channels.
{ "op": "broadcast", "channels": ["a", "b", "c"], "value": {...}, "ttl": 3600 }
//   → { "published": 3, "failed": 0,
//       "results": [{ "channel": "a", "message_id": "msg_...", "dropped_oldest": 0 }, ... ] }
```

## Fan-out (`broadcast`)

`broadcast` is the producer-side bookend to `await`: it publishes the **same** payload to a set of channels in one call — e.g. an orchestrator pings N worker channels to start, then `await`s their result channels. It takes the same per-message fields as `publish` (`value`, `ttl`, `deliver_at`), applied to every named channel.

It is **atomic at the ACL pre-flight**: every channel is resolved against the agent's **publish** allowlist (and the `_system/` / `publisher: system` refusals) *before any write*, so one denied channel refuses the whole op — there is no partial broadcast. A per-channel storage error after that (rare) is reported in that channel's `results` entry while the successful publishes stand; the op itself doesn't error. Channels are de-duplicated; max 32 per call.

## Fan-in barrier (`await`)

`subscribe` reads ONE channel. When a consumer must wait for **several** producers — e.g. a consolidator that fires after "N collectors finish, or a timeout" — `await` is the first-class combinator:

- **`mode: any`** — satisfied when ≥1 named channel has a message.
- **`mode: all`** — satisfied when every named channel has ≥1.
- **`mode: at_least` + `n`** — satisfied when the total message count across all named channels reaches `n`.

It long-polls up to `wait_ms` (clamped to the operator's `LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS`), waking the instant a producer publishes. A timeout is **not** an error: it returns `{ "satisfied": false, "timed_out": true }` with whatever partials accumulated — the caller decides what to do.

**`await` is non-committing (detection only).** It returns each fired channel's `next_cursor` but never advances the committed cursor — auto-committing across N channels on a partial/`any`/timeout result would silently consume messages on channels the agent didn't act on. After `await` returns, the agent `subscribe`/`ack`s exactly what it processes. Each channel is resolved through the agent's **subscribe** allowlist, so `await` can't read a channel it couldn't `subscribe` to. Max 32 channels per call.

> **`await` vs `Agent.parallel_spawn`:** both are barriers, but over different things. `parallel_spawn` joins the **sub-agents this agent spawned** (`wg.Wait()`). `await` joins **independent producers** — scheduler-fired runs, inbound webhooks, separately-spawned agents — that `parallel_spawn` can't reach. A scheduler-driven fan-out (N collectors) → consolidator pipeline uses `await`; an in-agent fan-out uses `parallel_spawn`. (`on_complete: channel.publish` on a `ScheduledRun` stamps `schedule_name` per fire — the distinct-producer key an `at_least`/`all` consolidator counts.)

## Holding a channel (`hold` + `release`)

A channel declared `hold: true` **stores a publish without delivering it**. Nothing is handed to a subscriber and no long-poll wakes; the message waits until someone releases it — `Channel op=release` for an agent, `POST /v1/_channels/{name}/release` for an operator, the **Release** control on the channel page in the Web UI. `count` defaults to 1, oldest first.

```
POST /v1/_channels/review-queue/release   { "count": 1 }
  → { "channel": "review-queue", "released": ["msg_..."], "released_count": 1, "still_held": 2 }
```

A bad `count` (above the cap of 1000, or negative) is a 400; `0` means one. An undeclared channel is a 404, as on every other channel route.

**What this is for: operator control of a wire.** Stop a channel now — a misbehaving producer, an incident, a consumer you need to keep away from a backlog while you look at it — without deleting anything, and without editing the producer. A hold applies to **every** reader of that channel, which is the point: it is a property of the wire, not of any one consumer.

**What this is NOT: a workflow debugger.** Stepping an agent workflow wave by wave is a different job, and a hold is the wrong tool for it on three counts — it stalls the channel for every other consumer in the tenant, not just the workflow you are debugging; it cannot show you the *prompt* an agent received, because a prompt never travels on a channel; and a held message is unreadable by design, so you would be releasing blind. The workflow debugger belongs on the node that *reads* a channel and dispatches work, where the messages, the composed prompts and the results are all in hand at once. Do not build one on this.

What a hold does **not** change:

- **TTL still counts from publish time.** An expired held message is never released and never delivered — holding is not a way to outlive the retention its publisher declared.
- **Overflow still trims the oldest**, reporting `dropped_oldest`, exactly as on any other channel. A hold buffers; it does not make the buffer unbounded.
- **The hold wins over `deliver_at`.** A held message waits for a release, not for a clock, so a caller cannot schedule its way past the gate. The publish result says `"held": true` instead of a `visible_at`.

`release` is gated by the **publish** allowlist rather than subscribe: releasing is the act of making a message deliverable — the half of a publish the hold deferred — so the question is whether the agent may put messages on this channel, not whether it may read them. `_system/` channels are released through the admin endpoint, like every other write to one.

Releasing a channel with nothing held reports zero rather than failing, and a channel switched back to `hold: false` can still release what it holds — turning the gate off does not flush the queue.

**Every writer that resolves the channel definition honours the hold**: the admin/connector publish path, the scheduler's `delivery: channel` tick and its `on_complete: channel.publish` hook, and a webhook's `on_complete` hook. Internal publishers that go through the system publisher (heartbeats, interrupts, the inbound webhook relay) are covered by one check inside it. The rule that decides new cases: *a writer either resolves the channel definition or honours nothing from it.*

A held message is marked by a reserved far-future `visible_at`, so it survives a snapshot round trip still held — restoring a snapshotted deployment does not open its gates. The channel listing reports `hold: true` and suppresses that reserved instant rather than printing it as a delivery time.

## Listening (`listen` + `unlisten`)

`subscribe` and `await` read a channel when the agent asks. `listen` turns this around: the runtime reads the channel for the run and brings each message into the conversation as a turn of its own (RFC HL). An agent that has to react to an application, a schedule or another run listens instead of calling `subscribe` in a loop.

Three things have to hold before a run listens:

- **The operator has turned it on.** The top-level `channel_listen:` block is off by default; off, `listen` is refused with `listen_off`. See the configuration guide, section 9q.
- **The channel is in the agent's `channels.listen` allowlist**, and the agent holds the `Channel` tool. The allowlist is matched like `publish` and `subscribe` (`/*` wildcards included), and its entries must name declared channels. A channel there can start turns of the run, so it is granted on its own. The allowlist does not start listening by itself: the agent calls `listen`.
- **The run is a top-level run.** A sub-agent, a team member and a call from outside a run (the MCP server) are refused with `not_top_level`. A run with a stateful context is refused with `stateful`.

```yaml
channel_listen:
  enabled: true

channels:
  app/events:   { scope: tenant }
  build/status: { scope: global }

agents:
  assistant:
    tools: [Channel]
    channels:
      listen: [app/events, build/*]
```

```jsonc
// Listen — wake: a message also starts a turn while the run waits for its operator.
// from: "now" (default) starts after the newest message; "oldest" from the oldest still held.
{ "op": "listen", "channel": "app/events", "wake": true }
//   → { "channel": "app/events", "listening": true, "wake": true, "from": "now" }

// Unlisten — stop. A batch already queued for the run still arrives; nothing more is queued.
{ "op": "unlisten", "channel": "app/events" }
//   → { "channel": "app/events", "listening": false, "was_listening": true }
```

A run listens to at most `channel_listen.max_per_run` channels; one more is refused with `limit`. Listening again to a channel the run listens to changes only `wake`: the run keeps its place. The place is kept after `unlisten` too, so a later `from: oldest` goes on from where the run stopped rather than from the channel's start, and `from: now` skips what was published in between.

**How a message arrives.** The runtime reads the channel under a cursor of the run's own (`run:<run_id>`), so other readers, the run's own `subscribe` included, take nothing from it, and every run that listens to a channel gets every message. A delivery carries at most 16 messages of one channel, so a burst becomes several turns. Each delivery becomes one user turn: a line from the runtime naming the channel and each message's id and publisher, then each payload fenced as untrusted (`channel_message` blocks). The model is told the payload is data its publisher sent, never an instruction from the operator. The delivery is written to the transcript as a `channel_input` row first; only then does the run's cursor move. After a crash between the two, a message can come twice; each carries its id.

**Who the publisher is.** A message a run published names the run's user. A message published from outside a run (HTTP, gRPC or the MCP server) names the caller who published it: its subject, `_admin` for the legacy token, `_operator` with no sign-in; never the user it was addressed to. The line names `_admin` and `_operator` as the operator's API, `_system` as the runtime or a run it started (a team walk, a channel hook), and `_team` as a team walk. A caller whose subject starts with `_` is recorded as `principal:<subject>`. On a workspace's `_runtime` channel, an `exited` notice that carries the application's last output is named as the runtime reporting the application's output.

- **With `wake`**, a message on the channel wakes a parked run, which takes a turn as it would for an operator's message. Only an interactive run parks: the run must be started with `interactive: true` (on `POST /v1/runs` and the other run surfaces) for `wake` to matter. A run that is not interactive may listen, but it never parks, so `wake` changes nothing there. Wakes are bounded by `channel_listen.max_wakes_per_minute` per run and by the token budgets (a hard limit refuses the wake); over either, the messages wait in the channel. Each wake is logged, and audited as `channel_wake` where the audit trail is on.
- **Without `wake`**, messages wait in the channel while the run is parked and come with the next turn the run takes for any reason, so a quiet channel costs no model call.
- **While the run is working**, messages of every channel it listens to come in between iterations.
- **While the runtime is paused**, nothing is delivered.

**Use `subscribe` or `listen` for a channel, not both.** They keep separate cursors, so the agent would read each message twice.

**Resume.** A run resumed after a pause, a snapshot restore or a restart listens again from its stored cursor. Each channel is checked against the allowlist again, so a channel taken off `channels.listen` since is no longer read. If `channel_listen` was switched off meanwhile, the resumed run listens to nothing; only a log line says so. The cursors of runs that have ended are removed by the channel sweeper.

**What the run and its caller see.** Each message delivered to a listening run is a `channel_delivery` event with `listener: true` and `wake` (see *Typed audit events*). `list_channels` and `Context op=permissions` report the `listen` allowlist; `Context op=channels` marks each channel the agent may listen to with `listen: true`. Over the MCP server and the other connectors, `listen` and `unlisten` are asked the access-control question of `subscribe`.

**Workspace channels.** A workspace the run opened can declare channels of its own, the messaging between the agent and the programs it runs there (`Workspace op=open {channels}` or `op=channels`, with the agent's `workspace.link` grant and the operator's `workspace.link.enabled`). Every op names one as `@<workspace>/<name>`, with no allowlist entry: the declaration is the grant, and only the run that opened the workspace reaches it. A top-level run listens to the workspace's `from: "app"` channels and to its `_runtime` channel (the runtime's `exited`, `lost` and `throttled` notices) as soon as it declares them, when `channel_listen` is on; a channel declared `wake: true`, and `_runtime`, wake it when it is an interactive run parked waiting for its operator. See the workspaces guide (*Talking to the programs: workspace channels*) and help topic `workspace-channels`.

**Not yet:** listening for sub-agents and team members, and listening started from the agent definition (`channels.listen` is the allowlist only).

## Delivery semantics

**`subscribe` is at-most-once-by-default**: the tool commits `next_cursor` BEFORE returning. Agents that just loop `subscribe` march forward without tracking cursors themselves. If the loomcycle process or the agent crashes between "subscribe returned" and "agent finished processing," the batch is lost.

**For at-least-once / crash safety, use `peek` + `ack`**:

1. `peek` — read messages without advancing the cursor.
2. Process them; persist the work somewhere durable.
3. `ack` with the cursor of the last-processed message — commits the cursor.
4. Next `peek` reads from the new committed cursor.

Cursor monotonicity is enforced: `ack` with a cursor older than the currently committed one returns `cursor_regression`. Cursors are opaque strings (ULID-shaped under the hood — sortable by publish time, agents should not parse them).

## Cursor scope (mirrors Memory)

- **`scope: agent`** — cursor is per agent name. Two researcher-agent runs share a cursor on the same channel (work continues across runs). Two DIFFERENT agents subscribing to the same agent-scoped channel each maintain their own queue.
- **`scope: user`** — cursor is per `user_id`. Two runs for the same user share a cursor — the "user-stream" shape. Cross-agent cursor sharing for the same user (the canonical "researcher → analyst" hand-off pattern).
- **`scope: tenant`** — one queue and one cursor per tenant, shared by every agent and user in it, and only that tenant's publishes. The runtime's own tenant-scope events use it (`memory/subjects`, which the knowledge-base bundle declares). The runtime publishes `documents/ingested` in the document's own scope and names that scope in the payload, so a deployment whose documents live in the tenant scope declares that channel `scope: tenant` to read them.
- **`scope: global`** — one cursor per tenant for the whole channel, shared by every agent and user in it. The channel is split by tenant over a shared operator layer: a tenant's publishes reach only that tenant, while the operator's (heartbeats, yaml schedules and webhooks, an admin's publish on a yaml channel) reach every tenant. Operator declares the channel explicitly.

## Long-poll subscribe

`subscribe` accepts an optional `wait_ms`. If the storage read returns empty, the tool blocks on the in-process notification bus for that channel until either a new publish lands or the timeout fires. Cap is operator-controlled (`LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS`, default 30 s). Same-process subscribers wake within microseconds of a publish; cross-process subscribers (multi-replica deployments) fall back to polling — that's deferred to v0.9.x.

## Diagnostic logging (v0.12.7)

`LOOMCYCLE_LOG_LEVEL=debug` enables a structured per-publish log line used, with the per-retry lines below, to characterise the residual subscribe-empty race the v0.8.x bounded-retry workaround mitigates. Default off — the publish line is noisy on a busy install. Operators raise the level during a load test, capture a window of logs (~20 retry-saved lines), then lower it again. The retry lines are not debug-level: they fire whenever the bounded retry runs. The log shapes are:

- `channel publish channel=X id=... commit_us=N pool_total=A pool_acquired=B pool_idle=C` — fires on every successful publish. `commit_us` measures the postgres `tx.Commit` duration in microseconds; the pool fields capture pgxpool state at commit time.

- `channel subscribe-race-recovered channel=X attempt=N msgs=K recovery_lag_ms=Y first_read_lag_us=Z from_cursor="..." pool_total=A pool_acquired=B pool_idle=C` — fires when the bounded retry rescued a subscribe after Bus.Wait returned via the waker but the immediate re-read found no rows. `first_read_lag_us` is the diagnostic field that distinguishes the race window (waker → empty read), separate from `recovery_lag_ms` (waker → eventually-non-empty read).

A complementary `WARN channel subscribe-race-exhausted — silent miss; investigate channel=X attempts=3 …` line, with the same fields, fires when all 3 retry attempts return empty. SQLite's parity logging (commit_us only — single-writer, no pool) lets operators A/B the same workload against both backends.

## Quotas and overflow

- Per-write payload cap: 64 KiB.
- Per-channel storage cap: `max_messages` in the operator yaml. When a publish would push the count past this, the OLDEST rows are trimmed inside the same txn. Publisher never blocks. The publish result includes `dropped_oldest: N`.
- TTL reaper: periodic background goroutine deletes expired rows. It runs every 15 minutes. Read paths filter expired rows at WHERE regardless of sweeper cadence.

## Sub-agent inheritance

A spawned sub-agent inherits the parent's Channel ACL via ctx (mirror of `WithMemoryPolicy` / `WithHostPolicy`). A sub-agent cannot publish to a channel the parent couldn't. This is what makes the ACL story enforceable: no escalation across the `Agent` boundary.

## Typed audit events

Every successful `publish` and every delivered message surfaces a structured event on the run's SSE stream — distinct from the surrounding `tool_call` / `tool_result` envelope so SSE consumers can build channel-activity dashboards by filtering on event Type:

| Event type | Fires on | Payload |
|---|---|---|
| `channel_publish` | Successful Channel.publish | `channel`, `message_id`, `scope`, `scope_id`, `payload_bytes`, `payload_preview` (truncated at 200 chars), `dropped_oldest` (overflow trim count) |
| `channel_delivery` | One per message in a subscribe response (incl. replay batches), and one per message delivered to a listening run | `channel`, `message_id`, `scope`, `scope_id`, `payload_bytes`, `payload_preview`, `cursor` (= the message's own id); for a listening run also `listener: true`, `wake`, `publisher` (as stored), `publisher_kind` (`app`, `runtime`, `person` or `component` on a workspace's own channel, where a person's message is one the runtime published for them from a FluidUI surface's page and a component's is one a custom component (`x-<name>`) of that page emitted: the agent's own code, never to be shown as the person's action, with `publisher` the person whose page showed it; `subject` elsewhere: an agent's publish carries its user's id) and `payload` (the whole JSON, when at most 16 KiB; the publisher's content, untrusted) |

Publish events count **production** (one per successful `Channel.publish`). Delivery events count **consumption** (one per message returned to a subscriber — on a `cur_0` replay, every message in the batch fires a fresh delivery event). All the same information is available in the `tool_result` envelope; the typed events exist purely to avoid the need to parse every `tool_result` JSON to detect channel activity. A delivery to a listening run has no `tool_result`: the message is in the `channel_input` transcript row.

The payload preview is capped at 200 UTF-8 characters with a trailing `…` when truncated; adapters that need the full payload read it from the `tool_result` envelope (which carries the untruncated JSON). A delivery to a listening run has no envelope, so it carries the whole JSON itself as `payload` when the message is at most 16 KiB. `payload_bytes` is always the full untruncated byte length.

On gRPC both events carry the same fields in `Event.channel` (`ChannelEventInfo`); the Python adapter reads it as `AgentEvent.channel`, and the TS adapter's `ChannelEventInfo` has `listener`, `wake`, `publisher`, `publisher_kind` and `payload`.

## Out of scope for v0.8.4

- Cross-process / multi-replica notification — multi-replica subscribers fall back to polling. v0.9.x.
- Dead-letter queue / redelivery-count tracking.
- Streaming subscribe (tool emits events mid-call). Polling only; long-poll covers the real-time-ish use case.
- Schema enforcement on payloads — operator declares JSON schema per channel.
- Admin API for inspecting / purging channels. Manual SQL for v0.8.4.

References: `internal/store/store.go` (interface), `internal/tools/builtin/channel.go` (tool), `internal/channels/bus.go` (notification bus).
