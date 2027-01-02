# Multi-replica deployment guide

> Running 2+ loomcycle replicas behind a load balancer with a shared Postgres database. Cluster mode first shipped in v0.12.x; this guide is current for v1.142.0.

## TL;DR

Set `LOOMCYCLE_REPLICA_ID` on each replica (a UUID or short label like `replica-a`), point them all at the same Postgres, and put them behind any HTTP load balancer (no sticky routing needed). Cancel, pause/resume, per-user fairness, run status, steering, session locks — all work cluster-wide automatically.

```yaml
storage:
  backend: postgres
  pg_dsn: "postgres://loomcycle:secret@db.example.com:5432/loomcycle?sslmode=verify-full"
```

```bash
# Replica A
export LOOMCYCLE_REPLICA_ID=replica-a
export LOOMCYCLE_AUTH_TOKEN=<shared-bearer>
./loomcycle --config loomcycle.yaml

# Replica B
export LOOMCYCLE_REPLICA_ID=replica-b
export LOOMCYCLE_AUTH_TOKEN=<shared-bearer>  # MUST match A
./loomcycle --config loomcycle.yaml
```

LB: round-robin or least-connections, any HTTP load balancer. **No sticky sessions required.**

## What's shared via Postgres

| Concern | Mechanism | Phase introduced |
|---|---|---|
| Run state + transcripts | Existing `runs` / `events` tables | v0.5.x |
| Memory, channels, agent_defs, interruptions | Existing substrate tables | v0.7.x–v0.9.x |
| **Replica heartbeats** | `replicas` table; 30s tick; auto-deleted on shutdown | **v0.12.0** |
| **Cross-replica cancel** | `loomcycle.cancel` LISTEN/NOTIFY + 5s ack timeout | **v0.12.2** |
| **Cluster-wide pause state** | `runtime_state` singleton table, written first and by compare-and-swap; read on a LISTEN/NOTIFY message, on demand (1s cache), and every 3s | **v0.12.3** |
| **Run-state SSE fanout** | `loomcycle.runstate` LISTEN/NOTIFY | **v0.12.3** |
| **Channel notify fanout** | `loomcycle.channel` LISTEN/NOTIFY | **v0.12.3** |
| **Per-user fairness** | `user_quotas` table with atomic UPDATE | **v0.12.1** |
| **Per-tenant run cap** | `tenant_run_counts` table: one absolute count per tenant and replica, summed over the live replicas under a per-tenant transaction lock ([Fairness](../internal/help/builtin/fairness.md)) |
| **Walk groups** | `walk_groups` and `walk_places` tables: a place is given under a row lock on the group, so the limit holds over all replicas ([Teams](configuration/teams.md#limiting-how-many-walks-run-at-once)). A place freed on another replica is noticed within about 2 seconds. A waiting walk started inside a run belongs to the replica holding that run, and ends `queue_lost` with it | after **v1.197.0** |
| **Dead-replica reaping** | `coord.ReplicasSweeper` every 60s, 90s stale threshold | **v0.12.4** |
| **Singleton sweepers** | `pg_try_advisory_lock` wrapping heartbeat/memory/channels/interrupts/metrics/dynamic_agents | **v0.12.4** |
| **Session-continuation lock** | `pg_try_advisory_lock(hash(session_id))` on a pinned conn, or a renewed row in `cluster_leases` with `cluster.session_lock: lease` ([Session locks](#session-locks)) | **v0.12.5**; leases after **v1.197.0** |
| **Cross-replica steering + turn cancel** | `loomcycle.steer` / `loomcycle.turncancel` LISTEN/NOTIFY, routed to the replica that owns the run; same ack timeout as cancel | **v0.26.1**; every steering surface since **v1.100.0** |
| **Token-limit ceilings** | each replica re-reads the `token_limits` rows every minute, so a budget written on one replica (`PUT /v1/_limits`, a gate's new-user budget) is enforced on all | **v1.142.0** |
| **Token-limit usage** | each replica counts its own calls at once, and every minute raises its counters to the month's total of all replicas (the `usage_counters` rows that each ledger insert adds to; every 10 minutes one replica compares them with the ledger), for the tenants that have a budget; a budget can be passed by what the other replicas spent in about the last minute | **v1.196.0** |
| **Audit trail** | `audit_events`: one hash chain per tenant, appended by every replica through the store under a lock on the chain's head, so replicas never fork a chain (`docs/CONFIGURATION.md`, Audit trail) | **v1.142.0** |

## What stays per-replica

By design, these are not cluster-wide:

- **MCP stdio child processes.** Each replica spawns its own stdio MCP children (resource scaling, not correctness).
- **Anthropic OAuth-dev tokens** (`~/.config/loomcycle/anthropic-oauth.json`). Development path only; production uses API keys.
- **Snapshot `--file` restoration.** The snapshot file lives on one replica's disk. The inline `raw_json` body path is cluster-safe.
- **Global concurrency cap.** `concurrency.max_concurrent_runs: 10` in `loomcycle.yaml` (default 8; there is no env var for it) on a 2-replica deployment means 20 actual concurrent runs. Per-user fairness IS cluster-wide; global cap is per-replica.
- **`/v1/_concurrency/stats` `active`+`queued` counts.** These reflect the replica that handled the request. `per_user` reads the cluster-wide DB counter.
- **Ephemeral volumes.** A run-scoped volume (`VolumeDef create {ephemeral:true}`, with or without a git source) is a directory under the dynamic root of the replica whose run created it, and is not in a snapshot. Its record is in Postgres, so every replica knows of it: a run of the same tree on another replica that names it, even one started before it was created, finds it there, and `Context op=self` lists it. Whether that run can use it depends on the disk:
  - **dynamic root on storage every replica mounts at the same path:** the volume is used as if it were local;
  - **a dynamic root of its own per replica:** the tool call fails, saying the volume was created on another server and its files are not on this one. The runtime does not copy or clone again on its own.

  `set_mode` to read-only works from any replica either way, since it changes the record every replica reads before it writes. The path is always derived from the replica's own dynamic root and the name, never taken from the record. The one-clone-at-a-time limit is per replica, as is the memory a clone uses.
- **Who owns the files of a deleted volume.** `VolumeDef delete` leaves the files on disk, and while they are there only the volume's creator or an operator may create the name again. Whether there are any is read from the disk of the replica that answers. Give the replicas one dynamic root on shared storage: with a root of its own per replica, a replica that does not hold the files lets another member take the name, and that member's volume then covers the files on the replica that does.
- **Conversion workers.** With `conversion.mode: local`, each replica starts and supervises its own children. With `remote`, one pool of `loomcycle-worker` containers can serve every replica: give each worker every replica's worker endpoint, as a list or as `dns:///name:port` for a name that resolves to each replica (a headless service). A worker runs only its own slots' worth of jobs across all the replicas it serves. The quarantine of a file that killed a worker is per replica, in memory: the same file can kill one more worker through each other replica before every replica refuses it. See [WORKERS.md](WORKERS.md).

## Deployment checklist

### Required

- [ ] Postgres 14+ shared across all replicas. SQLite refuses to start when `LOOMCYCLE_REPLICA_ID` is set.
- [ ] All replicas have the **same** `LOOMCYCLE_AUTH_TOKEN`, **same** `loomcycle.yaml`, **same** binary version.
- [ ] Each replica has a **unique** `LOOMCYCLE_REPLICA_ID`. UUID4 or `^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`.
- [ ] Postgres pool of at least `concurrency.max_concurrent_runs × 1.5` per replica ([why](#connection-pool-sizing)); not needed with `cluster.session_lock: lease`.
- [ ] HTTP load balancer (any) in front of `/v1/*` and `/ui/*`. No sticky sessions.

### Recommended

- [ ] OTEL exporter wired (`OTEL_EXPORTER_OTLP_ENDPOINT`) so the cross-replica trace tree is visible; each replica's spans carry `service.instance.id` = its `LOOMCYCLE_REPLICA_ID`.
- [ ] `metrics: {enabled: true}` in the yaml for `/v1/_metrics/*` observability.

### Cluster verification

```bash
# Each replica reports cluster membership on its own /healthz:
curl -H "Authorization: Bearer $TOKEN" https://lb.example.com/healthz | jq
# Should show:
#   {
#     "ok": true,
#     "version": "...",
#     "replica_id": "replica-a",
#     "replicas": [
#       {"id": "replica-a", "hostname": "...", ...},
#       {"id": "replica-b", "hostname": "...", ...}
#     ]
#   }
```

If `replicas[]` shows only one entry, the other replica isn't healthy — check its logs for boot errors.

### Health and readiness probes

Two routes answer a probe. Neither takes a token.

| Route | Answers | Use it to |
|---|---|---|
| `GET /healthz` | always `200` while the process lives, with details | restart a process that no longer answers |
| `GET /readyz` | `200` `{"status":"ready"}` or `503` `{"status":"not_ready"}`, and nothing else | send traffic only to a replica that can serve it |

A replica is ready when its boot has finished, its shutdown has not begun, the database answers within two seconds, and no other process has claimed its `LOOMCYCLE_REPLICA_ID` (such a replica refuses every new run until it is restarted). The reason it is not ready goes to its log (`readyz: not ready`), not to the caller. The database is asked at most once a second, however often the route is. On a stop signal the listener closes at once, so a probe sees either `503` or a refused connection; both mean not ready.

`/readyz` stays `200` while the cluster is paused, although new runs are then refused with `503`, so that the resume call still gets through the load balancer.

Kubernetes:

```yaml
livenessProbe:
  httpGet: { path: /healthz, port: 8787 }
  periodSeconds: 30
  timeoutSeconds: 5
readinessProbe:
  httpGet: { path: /readyz, port: 8787 }
  periodSeconds: 5
  timeoutSeconds: 3          # above the two seconds the database is given
  failureThreshold: 2
```

Do not use `/readyz` as the liveness probe: a database outage would then restart every replica, and each restart interrupts its runs.

Docker Compose has one `healthcheck` per service and no readiness of its own. Keep `loomcycle health` there (it asks `/healthz`, and the image has no `curl`), and point the load balancer's own check at `/readyz`. For a script or another container that must wait for the runtime, `loomcycle health --ready` asks `/readyz` and exits non-zero until it answers `200` with `{"status":"ready"}` (redirects are not followed):

```sh
until loomcycle health --ready --target http://loomcycle:8787; do sleep 1; done
```

Think before making `--ready` a container's own health check: an orchestrator that restarts an unhealthy container would then restart it during a slow first boot or a database outage.

## Operator runbook

### Upgrading

From a release to **the next one** you can replace the replicas one at a time while the others serve, if both are newer than v1.196.0 (v1.197.0 is the oldest you can start from). Every other upgrade, one that skips a release included, [stops every replica](#with-every-replica-stopped): an older binary may not be able to write to the newer schema. In these releases a migration replaces a primary key that the older binary still names in `ON CONFLICT`, so Postgres refuses the older binary's statement:

| Migration | First in | What fails on a replica still on the earlier release |
|---|---|---|
| `0113` | v1.123.0 | the usage roll-up into `usage_archive` |
| `0125` | v1.126.0 | the usage roll-up into `usage_archive` |
| `0149` | v1.177.0 | every channel cursor commit (`channel_cursors`) |
| `0163` | v1.182.0 | the usage roll-up into `usage_archive` |
| `0179` | v1.190.0 | the usage roll-up into `usage_archive` |

#### One replica at a time

Needs `LOOMCYCLE_PG_AUTOMIGRATE` off (the default) on every replica. With it on, a replica of the older release that restarts during the upgrade refuses to start (`no migration found for version …`).

1. Back up the databases, roles and files, as in [BACKUP.md](BACKUP.md#upgrading-and-going-back). Restoring that backup is the only supported way back, and it loses what was written since.
2. Run `loomcycle migrate up` with the new binary. The replicas keep serving.
3. Replace the replicas one by one: stop one, start it on the new binary, and wait until its `/readyz` answers 200. A stopped replica parks its runs and another one resumes them.
4. Change the configuration for the new release's features only when every replica runs it. A replica of the older release does not know the new settings.
5. Run `loomcycle migrate online` for the work on large tables, such as building an index, when it suits you. The cluster goes on serving; until it is done some listings use slower queries. `loomcycle migrate status` says what is left.

Do not stay between two releases for longer than the replacement takes. CI runs the newest release beside each new build on one database (`TestBoot_MixedVersionsServeOneDatabase`). It checks that the new schema keeps every column and unique key of the older one, and that both can continue the same chats, add to the same memory counter, read one channel in turn, and pause, resume and cancel each other's runs. It does not cover every feature. If that matters to you, use the other way.

#### With every replica stopped

1. Pause the cluster, so that running agents stop at a safe point and no new run starts. Any replica accepts the call, and the others follow at once, or within about 3 seconds if the message to them is lost. The call waits for running agents to park.

   ```bash
   curl -X POST -H "Authorization: Bearer $TOKEN" https://lb.example.com/v1/_pause
   ```

2. Stop **every** replica.
3. Back up the databases, roles and files, as in [BACKUP.md](BACKUP.md#upgrading-and-going-back). Restoring that backup is the only supported way back. A runtime snapshot is not a backup ([why](BACKUP.md#snapshots-are-not-the-backup)), and a paused runtime still accepts writes from people and API clients, so take the backup with the replicas stopped.
4. With `LOOMCYCLE_PG_AUTOMIGRATE` off (the default), run `loomcycle migrate up` with the new binary.
   A migration that cannot lock a table within 5 seconds gives way and tries again, for up to 5 minutes, so it does not hold up other programs on the database.
5. Start every replica on the new binary. Work on large tables, such as building an index, goes on after the start while the cluster serves: one replica does it and logs `postgres: online job started` and `online job done`. With automatic migration off, run `loomcycle migrate online` instead, when it suits you; until then some listings use slower queries. `loomcycle migrate status` says what is left.
6. Resume. The pause is stored in the database, so the new replicas start paused.

   ```bash
   curl -X POST -H "Authorization: Bearer $TOKEN" https://lb.example.com/v1/_resume
   ```

### Rules for a new migration

For contributors. An upgrade replaces one replica at a time, so the last release must go on working on the new schema.

1. **Expand first, remove later.** A migration must leave a schema the previous minor release can read and write. One release adds the new column, table or key and writes both forms. The next reads the new form. The one after that may remove the old.
2. **To change a key, add the new unique index beside the old one** and keep the old one for a release. The migrations in the table above replaced a key in one step, which is what broke the older binary.
3. **No work that grows with a large table.** The large tables are `events`, `runs`, `sessions`, `token_usage`, `memory`, `memory_embeddings` and `channel_messages`. A migration may not build an index on one (also not `CONCURRENTLY`, which can wait forever for another replica that waits for the migration lock), rewrite it, scan it under a lock, or change its rows in bulk. Adding a column with a constant default is fine.

`TestMigrations_LargeTablesTakeNoWorkInProportionToTheirSize` enforces rule 3 for every migration after `0200`. `TestBoot_MixedVersionsServeOneDatabase` fails when a migration takes a column or a unique key from the last release, or adds a column it would have to fill (rules 1 and 2). That the new binary also writes the old form is for review.

An index on a large table, or a change to its rows, is an **online job**: add it to `onlineJobs` in `internal/store/postgres/online_jobs.go`. One process at a time runs the jobs after the boot, outside the migration lock. A failed index build is dropped and built again. Two rules for a job:

- The code must work without its result, with a slower query if need be, until the job is done.
- A job that changes rows works in small batches, each its own transaction, and can start again from any point.

### Changing `LOOMCYCLE_SECRET_KEY`

Do not use a rolling restart for this. A replica that still has the old key cannot
open what the others seal under the new one, and with the store-backed audit trail
on it signs rows that make the chain fail `loomcycle audit verify`. This release
cannot repair that.

1. Set the new key, and the old one as `LOOMCYCLE_SECRET_KEY_PREVIOUS`, on every replica.
2. Stop all replicas, then start them.
3. Compare the two key ids in every replica's boot log, or ask each replica at its own
   address with `GET /v1/_secrets/status`.
4. Run `loomcycle secrets reseal` once, from one replica.
5. When `loomcycle secrets status` says that the previous key is no longer needed,
   remove it. This restart can be rolling.

The full procedure is in [CREDENTIALS.md](CREDENTIALS.md#changing-the-secret-key).

### Crashed-replica recovery

If a replica crashes (process kill, host outage), the survivors auto-recover:

- Within 90 seconds the replicas TTL sweeper marks the dead replica's `replicas` row stale.
- All runs owned by the dead replica are marked `status=failed` with `error="owner replica died"`.
- Per-user quota slots leaked by the dead replica are decremented (`GREATEST(0, …)` clamps prevent underflow).
- A replica restarted under the same `LOOMCYCLE_REPLICA_ID` before its row went stale (an OOM kill and a supervisor restart) is recognised at boot: each process claims the id with its own boot nonce (`replicas.boot_nonce`, migration 0152), and a claim that finds an earlier process's row fails that process's running runs as `owner replica died` and gives back their per-user slots, before the new process resumes or re-queues anything. Paused, queued and no-trace runs are left to the resume pass, the queue restart and the no-trace cleanup.
- Two live processes must not share one id. When a later process claims the id, the earlier one stops admitting new runs on every surface (HTTP `503 runtime_paused`, gRPC `Unavailable`, webhook, A2A and scheduler fires refused as while paused) with an error naming the `LOOMCYCLE_REPLICA_ID` clash, answers `/readyz` with `503`, lets its runs in flight finish, stops refreshing the row, and logs the error at once and every ten heartbeats. An operator `POST /v1/_resume` does not lift it; restart the process with a unique id.
- Any per-user count left too high by another path (a release that kept failing, a sweep that lost a race) is corrected by the replicas sweeper's recount: a count unchanged for 10 minutes that exceeds the user's live runs is lowered to match.
- A cancel request for one of the dead replica's runs ends that run itself, without waiting for the sweeper: the run is recorded `status=cancelled` with the cancel's own reason as its stop reason, the runs below it that nothing holds are cancelled with it, and the response is `cancelled:true, reason:"owner_dead_cancelled"` (`cascaded` lists the runs ended with it). Earlier releases marked the run `failed` with stop reason `owner_replica_dead` and the response said `reason:"owner_dead_marked_failed"`; neither value is produced any more. A replica that is alive but does not answer is never treated as dead — see `owner_replica_unreachable` below.

You do NOT need to manually clean up the DB. Just restart the replica when ready.

### Adding a third (or Nth) replica

Identical to bootstrapping replica B: pick a unique `LOOMCYCLE_REPLICA_ID`, start the binary. It joins the cluster within one heartbeat interval (30s) and is immediately reachable for cancel/pause/steering/SSE.

### Reducing to single-replica

Shut down the extra replicas. Their `replicas` rows TTL-sweep within 90s. The surviving replica continues serving traffic; cluster-mode code paths remain active until the operator removes `LOOMCYCLE_REPLICA_ID` from its env and restarts.

### Migrating from single-replica → cluster

1. Set `LOOMCYCLE_REPLICA_ID` on the existing instance, restart. It becomes "the only replica" in cluster mode.
2. Verify `/healthz` shows the cluster view.
3. Start replica 2. It joins automatically.

There is no data migration step: the schema is the same for one replica and for many.

## Operational concerns

### Postgres LISTEN/NOTIFY load

Every replica holds one long-lived LISTEN connection for all backplane topics, outside the pool. Postgres handles this easily; typical clusters use < 10K LISTEN/NOTIFY messages per second. LISTEN/NOTIFY is the only backplane: a cluster needs no service besides Postgres, and there is no Redis support.

When that connection drops, the replica dials it again and then reads again whatever the lost messages may have changed: cached tokens, access rules, tenant policies, the model configuration and the pause state. Waits on channels look at the store again, and an open walk stream tells its client to list again. A cancel or a steering message sent meanwhile is not repeated: its sender gets the usual ack timeout. The per-user run-state stream does not say that it missed something.

### Session locks

One session runs one turn at a time across the cluster. `cluster.session_lock` says how a replica keeps a session to itself:

```yaml
cluster:
  session_lock: lease   # or advisory
```

- **`advisory`** (the default): a Postgres advisory lock. It pins one pool connection for each computing continuation.
- **`lease`**: a row in `cluster_leases`, which the replica renews every 15 seconds with one statement for all its sessions. It pins no connection.

What differs with `lease`:

- **A crashed replica's sessions stay busy for up to 60 seconds**, until their leases expire. A replica that shuts down lets them go at once.
- **A replica that cannot reach Postgres stops its turns after 45 seconds**, before another replica may take their sessions. An interactive run's turn stops and the run waits for its next message; any other run is cancelled.
- **A turn that lost its session cannot write over the next one.** Once another replica has taken the lease, the old turn's events and final result are refused. That run reads `running` until the stale-run sweeper fails it (10 minutes by default).
- **Long jobs use leases too:** the walk of a subscribed team and the memory consolidation fan-out no longer pin a connection while they run. If the lease is lost, the job is stopped.

**All replicas must use the same one.** Each replica records its way in the `replicas` table. One that is set to another than the live replicas refuses to start, and one with the key unset follows them. To change it, stop every replica, change the setting, and start them. After a crash, wait 90 seconds or delete the dead replica's row from `replicas`.

A transaction-mode pooler such as PgBouncer needs `lease`: see [`POSTGRES.md`](POSTGRES.md#behind-a-transaction-mode-pooler).

### Connection pool sizing

This section is about `cluster.session_lock: advisory`. A lease pins no connection, and the pool then needs only what queries use.

In cluster mode a continuation that is computing pins one pool connection for its session lock. A continuation that waits in the run queue, or is parked for input, holds none. So a replica at its run limit can hold `concurrency.max_concurrent_runs` connections this way, and the runs need more to write their events and finish. **Set `LOOMCYCLE_PG_MAX_OPEN_CONNS` (`storage.pg_max_open_conns`, default 32) to at least `max_concurrent_runs × 1.5` per replica**, the extra half for sweepers, heartbeats and admin queries. The default run limit of 8 fits the default pool; 32 runs need a pool of 48.

A replica below the rule logs `config: warning` at start, and `loomcycle doctor` reports the same. It starts anyway. The check is made when the configuration loads; a config reload that raises the run limit is not reported.

Size Postgres's `max_connections` for every replica's pool together, plus the connections outside the pool (the LISTEN connection above, and SQL Memory's).

### Clock skew

The replicas TTL sweeper uses `now() - 90s` computed on the **Postgres side** for the staleness cutoff. Replica's local clock skew vs the DB does NOT cause false stale-marks. Heartbeats also write `now()` from the DB. The check for a live owner before a cross-replica cancel or steer works the same way.

The stale-run sweeper (a run with no heartbeat for 10 minutes) still compares two replicas' own clocks, so keep them within a few minutes of each other, with NTP or the host's time sync.

### Cluster split-brain

There is no split-brain scenario: Postgres is the single source of truth. If the network partition isolates a replica from the DB, its heartbeats stop landing → other replicas reap it within 90s. The isolated replica's local in-process state stays alive but its DB writes fail, so any operator-issued cancel/pause/run-creation against it errors out cleanly.

A run it was working on when it was reaped is recorded `failed` ("owner replica died"), and its caller may have started it again. When the replica reaches Postgres again, the run's next heartbeat (every 30 seconds for as long as the run lives) finds that and cancels the run there, with its sub-agents. What a tool call did before that is not undone.

### A run ends while Postgres is unreachable

The replica tries the run's final write again in the background for five minutes. Until it lands the run reads `running`. Once Postgres is back the write records the status, the answer and the usage, unless something else has ended the run by then: a cancel, or a sweeper that took the replica for dead. A run that has ended is never written over, so the answer is then lost, and the log says so (`a run's end came too late`). It is also lost if the replica stops in that time.

### Postgres comes back after an outage

Every replica's heartbeat is old at that moment, though every replica lives. So a replica sweeps for dead ones only if it reached Postgres on its previous sweep tick too (60 seconds apart by default) and its own heartbeat is fresh. The first tick after an outage does nothing, and the others have sent a heartbeat (every 30 seconds) before the next. A replica that did die in the outage is reaped one tick later. The stale-run sweeper waits one tick in the same way, on a single server as well, where it also covers a machine that was asleep.

## Limitations + sharp edges

1. **Postgres is required for cluster mode.** SQLite refuses to start at boot when `LOOMCYCLE_REPLICA_ID` is set.

2. **MCP stdio children are per-replica.** Operators paying attention to memory should size accordingly: `N replicas × M MCP servers` worth of child processes.

3. **OAuth-dev tokens are per-host.** The `anthropic-oauth-dev` provider is single-machine only by design. Production deployments use API keys.

4. **Snapshot `--file` restoration is replica-local.** If you `loomcycle snapshot restore --file /path/to/snapshot.json` against a load-balanced endpoint, the request may land on a replica that doesn't have the file. Use the inline `raw_json` body for cluster-safe restore, or run the CLI against a specific replica's host.

5. **Global concurrency cap is per-replica.** `concurrency.max_concurrent_runs: 10` × 2 replicas = 20 cluster-wide. Per-user fairness IS cluster-wide.

6. **Cancel ack timeout is 5 seconds.** A cancel request that doesn't get an ack within 5s returns `{cancelled: false, reason: "owner_replica_unreachable"}` and suggests checking `_health`.

7. **The database row decides whether the cluster is paused.** A pause or resume writes it first. If the write fails, the call returns an error (`pause_failed` / `resume_failed`) and nothing changes on any replica; send it again. If two replicas are asked at the same moment, one wins and the other answers 409.
   - **Lag:** the other replicas are told at once. One that misses the message refuses new runs within a second of the next request, and stops or wakes its running agents within about 3 seconds.
   - **A replica that dies during a pause** leaves the cluster `pausing`. Any other replica accepts the resume.

8. **Steering routes to the replica that owns the run.** `POST /v1/runs/{id}/input`, retune and the run-config reads can land on any replica; one that does not own the run forwards the call to the owner over the backplane and waits for its ack, with the same timeout as cancel. If the owner does not answer in time, the message is reported as not delivered and can be sent again. A run that is still queued is not forwarded: any replica answers 409 `run_queued` from its row. (The cluster-wide hook registry that used to be listed here was removed in v1.97.0; a run fires the hooks on its agent definition, on whichever replica runs it.)

9. **The scheduler runs on every replica.** Each lists the same due schedules, and each slot is fired by the one replica that claims it (a compare-and-set on `next_run_at`). The run also carries the claim's idempotency key, so a slot never produces two runs. `schedule_run_state.claimed_by` records which replica took the last slot.
   - **Finishing:** a scheduled run is finished — outcome recorded, `on_complete` dispatched once — by the replica that ran it. If that replica dies, any replica's reconcile sweep finishes it once the stale-run sweeper has failed the run, or once it completed (one replica per tick under an advisory lock).
   - **Across replicas:** `concurrency_policy` and `catch_up_max` read what is running from the shared `schedule_active_runs` table, so they hold cluster-wide.
   - **`replace` across replicas:** `concurrency_policy: replace` stops the running run or team walk on whichever replica runs it — the cancel is routed to the owner. If the owner cannot be reached within the cancel ack timeout, the slot is skipped as `forbid` would skip it; nothing starts over a run it could not stop.

10. **A replica that shuts down parks its own runs; a live replica resumes them.** SIGTERM pauses only that replica's runs (see `LOOMCYCLE_SHUTDOWN_PAUSE_TIMEOUT_MS` in [CONFIGURATION.md](CONFIGURATION.md) §9c) — the cluster's pause state is untouched — and deletes its `replicas` row on the way out. Paused rows are re-dispatched by the resume pass: at every boot, and periodically on every replica (at `LOOMCYCLE_REPLICAS_SWEEP_INTERVAL_MS`, default 60 s; one replica at a time under an advisory lock; not while the runtime is paused). The pass skips a row whose replica is still alive, so a stopped replica's runs are picked up within about one interval of its row going — also in a restart on the same release that starts the new replica before stopping the old one. A replica killed before it deletes its row is reaped by the dead-replica sweeper after `LOOMCYCLE_REPLICAS_STALE_AFTER_MS`; that sweep fails the dead replica's running rows but leaves its paused ones for the resume pass. An operator resume flips only the paused rows a replica's own loops hold; every other paused row is the resume pass's, which claims each one once (so a restore racing a periodic pass cannot dispatch a run twice) and moves its per-user slot from the stopped replica to the resumed run. Each run row records whether its admission took a slot in `user_quotas` (`runs.user_slot`, migration 0108), so the resume gives back exactly that slot, once, and nothing for a run admitted while `concurrency.max_concurrent_runs_per_user` was off; a row parked by an older binary records nothing, and keeps the earlier rule (top-level runs with a replica id). A memory-consolidation pass that comes back this way runs outside the sweep that started it, so the next fan-out tick skips its target while the pass's run has not ended (a pass parked for more than 4 hours without a resume no longer holds it, with a warning). The dead-replica sweeper's quota reap reads the same record: it gives back a slot only for a failed run that took one, so sub-runs and runs admitted with the cap off no longer decrement `user_quotas`.

## Roadmap (post-v1.0)

- **A second backplane.** For a cluster whose LISTEN/NOTIFY throughput becomes the bottleneck. Only the Postgres one exists.
- **Multi-region.** Single Postgres + N replicas in one region today. Multi-region with read replicas of Postgres is a v2.x scope question.
- **`replica_id` on `/v1/agents/{id}` response.** Currently the wire shape doesn't expose which replica owns each run; could help operator debugging.
