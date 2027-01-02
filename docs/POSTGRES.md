# Postgres backend

This guide is for operators running loomcycle in production. The Postgres backend first shipped in v0.5.0; this guide is current for v1.142.0, except the benchmark section, which keeps the v0.5.0 reference numbers. SQLite stays the default — it covers compact installs, dev environments, and the [README](../README.md) quick-start with zero external dependencies. **Switch to Postgres when you need horizontal scaling** (multiple loomcycle replicas behind a load balancer, hundreds of concurrent agents, shared-DB across services). The agent-facing wire protocol and the `Store` interface are identical between backends; the operator-visible difference is the deployment topology.

For the runtime architecture, see [ARCHITECTURE.md](ARCHITECTURE.md). For the public roadmap (v0.5.0 milestones), see [PLAN.md](PLAN.md).

## When to choose Postgres

| Situation | Recommendation |
|---|---|
| Single laptop / dev environment | **SQLite.** Default. Zero deps. |
| Single production server, ≤ 100 concurrent agents | **SQLite or Postgres.** SQLite is simpler; Postgres is forward-leaning. |
| Single production server, hundreds of concurrent agents | **Postgres.** SQLite's single-writer becomes the bottleneck under burst load. |
| Multiple replicas / horizontal scale | **Postgres.** SQLite has no story here; Postgres + advisory locks (v1.0) does. |
| You already run Postgres for the rest of your stack | **Postgres.** Avoid the per-replica SQLite file. |
| Mutually distrusting tenants, or a knowledge base agents write in the tenant scope | **Postgres.** SQL Memory gives each scope's Document plane its own schema behind its own login role, which the agent's role cannot use; on SQLite it rests on the scope's file layout, a name check and SQLite's defensive mode, inside one process with one OS user. See [`SQL_MEMORY.md`](SQL_MEMORY.md#the-document-tools-tables-are-off-limits) and [`SECURITY.md`](security/documents.md#documents-and-the-knowledge-base). |

## Configuration

Two paths into the Postgres backend — operator picks whichever fits the deploy:

**Yaml (good for dev, version-controlled):**

```yaml
storage:
  backend: postgres
  pg_dsn: postgres://loomcycle:secret@db.internal:5432/loomcycle?sslmode=require
  pg_max_open_conns: 32
  pg_min_idle_conns: 8
  pg_automigrate: false
```

**Env (good for prod — keeps secrets out of the repo):**

```sh
export LOOMCYCLE_PG_DSN="postgres://loomcycle:$(cat /run/secrets/pg_password)@db.internal:5432/loomcycle?sslmode=require"
export LOOMCYCLE_PG_AUTOMIGRATE=0
```

A configured DSN selects Postgres: `storage.backend` may be left out, and is only needed to say otherwise (`backend: sqlite` keeps SQLite even with a DSN set). A DSN of only whitespace counts as not set. The environment wins over the yaml when both are set ([the rule](configuration/where-settings-live.md#when-a-setting-is-in-both-the-environment-and-the-yaml)). The boot logs which backend it chose and whether the yaml named it or the DSN implied it.

One case needs the yaml to say: when the backend is implied by the DSN and the data directory already holds a SQLite store (`<LOOMCYCLE_DATA_DIR>/loomcycle.db`), loomcycle refuses to start rather than come up on the other database with the SQLite data left behind. Set `storage.backend: sqlite` to keep using that store, or `storage.backend: postgres` to use the DSN (after `loomcycle migrate sqlite-to-postgres`, below, if the data should move). Defaults (omit to use these):

| Setting | Default |
|---|---|
| `pg_max_open_conns` | 32 |
| `pg_min_idle_conns` | 4 |
| `pg_automigrate` | false |
| `pg_direct_dsn` | empty: `pg_dsn` is used for everything ([behind a pooler](#behind-a-transaction-mode-pooler)) |

**Postgres ≥ 14 required** — that's the floor, not a pin. loomcycle uses no
version-locked SQL features, so any newer major (15, 16, 17, 18, …) works
unchanged; pick whatever your platform ships. The `postgres:16` images in the
example composes are a tested default, not a requirement. The one version-gated
piece is **pgvector** (only needed for Vector Memory / `recall`): it supports
PostgreSQL 13–18, so install the extension package matching your server's major
(e.g. `postgresql-18-pgvector`, or a `pgvector/pgvector:pg18` image). Without
pgvector, the embeddings table is skipped gracefully and everything else runs.

### Adding pgvector to an existing database

**Install pgvector before you upgrade.** Migration `0017` creates the
`memory_embeddings` table only if `CREATE EXTENSION vector` succeeds, and
golang-migrate tracks a single version pointer — it only applies migrations
*above* it. So a database that already migrated past `0017` without pgvector
will never re-run `0017`, however many times you run `loomcycle migrate up`.

Migration `0062_memory_embeddings_repair` is the supported repair path: it
creates the table (in its fully-migrated shape) when pgvector is present and
the table is missing. Because it too runs only once, the ordering matters:

| Order | Result |
|---|---|
| Install pgvector, **then** upgrade + `migrate up` | ✅ `0062` creates the table; Vector Memory works |
| Upgrade past `0062` first, **then** install pgvector | ⚠️ table stays absent; Vector Memory stays disabled |

In the second case nothing crashes — `Open()` probes for the table (not just
the extension) and disables Vector Memory and hybrid (full-text) recall, so
memory ops refuse with `vector_unsupported` and plain key/value memory is
unaffected. loomcycle logs one warning at boot naming the fix. There is
deliberately no boot-time self-healing DDL: loomcycle never issues schema
changes outside the migration set. To recover, install pgvector and then
either restore from a dump into a database migrated in the right order, or
apply the `0062` DDL by hand (see the migration file for the exact statements).

> Before v1.33.0 this state did not degrade — it was **fatal**. `Open()` closed
> the pool and refused to start, advising the operator to "re-run
> `loomcycle migrate up`", which by the above can never re-apply `0017`. So on
> an already-migrated database, `CREATE EXTENSION vector` was an outage trigger.
> If you are on an earlier build, upgrade before installing the extension.

## Behind a transaction-mode pooler

A pooler such as PgBouncer in transaction mode lends a server connection for one transaction at a time, so many replicas can share a few. Some of what loomcycle does needs a connection of its own for longer: `LISTEN`, schema migrations, and the advisory locks that let one replica at a time run a sweep. Give it a second address for those, past the pooler:

```sh
export LOOMCYCLE_PG_DSN="postgres://loomcycle:…@pgbouncer.internal:6432/loomcycle?sslmode=verify-full"
export LOOMCYCLE_PG_DIRECT_DSN="postgres://loomcycle:…@db.internal:5432/loomcycle?sslmode=verify-full"
```

The yaml keys are `storage.pg_dsn` and `storage.pg_direct_dsn`. Both must reach the same database on the same server: loomcycle compares them at boot, before it migrates, and refuses to start when they differ. `loomcycle migrate` uses the direct address too.

- **In a cluster, set `cluster.session_lock: lease` on every replica.** A replica with a direct address and any other setting refuses to start, because an advisory session lock does not work through the pooler ([session locks](MULTI-REPLICA.md#session-locks)).
- **Direct connections:** each replica keeps up to 4 for sweeps, plus those that `LISTEN`. Leave room for them in the server's `max_connections`.
- **Prepared statements:** the pooler must support them. PgBouncer does from 1.21, with `max_prepared_statements` above 0 (the default is 200 from 1.24). For an older one add `default_query_exec_mode=exec` to `pg_dsn`.
- **Session settings in the address do not pass the pooler.** Set `search_path`, `hnsw.ef_search` and the like on the role (`ALTER ROLE loomcycle SET …`).
- **`LOOMCYCLE_SQLMEM_PG_DSN` must not be a transaction-mode pooler.** SQL Memory signs in as a role for each scope and holds session locks.

CI runs the store suite (nightly) and the coordination suite through PgBouncer in transaction mode (`scripts/ci/with-pgbouncer.sh`).

## Schema migrations

Migrations are embedded in the binary via `golang-migrate/migrate v4`. Two policies:

### `LOOMCYCLE_PG_AUTOMIGRATE=1` (dev-friendly)

Loomcycle runs `migrate up` on startup before serving traffic. A fresh DB gets the schema; subsequent restarts are a no-op (golang-migrate's `schema_migrations` table tracks applied versions). Easy to set up, dangerous in production — a buggy migration in a new release crashes the rollout.

### `LOOMCYCLE_PG_AUTOMIGRATE=0` (production default)

Loomcycle refuses to start unless the embedded migration set is at-or-behind the database. The operator runs `loomcycle migrate up` explicitly. Production rollouts gain:

- **Migration is its own step.** Stop the runtime (every replica), run `loomcycle migrate up` with the new binary, then start it. A cluster going from a release to the next one can [replace one replica at a time](MULTI-REPLICA.md#one-replica-at-a-time) instead. See [upgrading a cluster](MULTI-REPLICA.md#upgrading).
- **A backup point.** The schema changes when you say so, so you can take a backup right before it. Restoring that backup is the only supported way back to the older release: see [`BACKUP.md`](BACKUP.md#upgrading-and-going-back).
- **The version check is one-sided.** The binary's `VerifySchemaCurrent` accepts a database whose version is ≥ the embedded set. That is only a comparison of version numbers: it does **not** mean that an older binary works on a newer schema. Some releases replace a primary key that the previous binary still upserts on, and its writes then fail ([the list](MULTI-REPLICA.md#upgrading)). An older binary started on a newer schema gives no warning. (With `LOOMCYCLE_PG_AUTOMIGRATE=1` it does not start: `no migration found for version …`.)

### Subcommands

```sh
loomcycle migrate up      [--config <yaml>] [--dsn <dsn>]   # apply pending
loomcycle migrate down    [--config <yaml>] [--dsn <dsn>]   # roll back (requires --yes)
loomcycle migrate status  [--config <yaml>] [--dsn <dsn>]   # version + dirty flag + online jobs to do
loomcycle migrate online  [--config <yaml>] [--dsn <dsn>]   # build indexes on large tables; the server may run
```

DSN precedence: `--dsn` flag > the [direct address](#behind-a-transaction-mode-pooler) (`LOOMCYCLE_PG_DIRECT_DSN`, then the yaml's `storage.pg_direct_dsn`) > `LOOMCYCLE_PG_DSN` env > yaml `storage.pg_dsn`. Exit codes: `0` success, `1` operational failure (migration error, PG unreachable), `2` user error (bad flags, missing DSN).

`migrate online` does the work that `migrate up` leaves out because it takes time in proportion to a large table. With `LOOMCYCLE_PG_AUTOMIGRATE=1` the server does it by itself after it starts. It is safe to run while replicas serve, to stop, and to run again.

`migrate down` requires `--yes` because rolling every applied migration back drops every table. Refusing the unconfirmed call is a guardrail against `loomcycle migrate down` getting tab-completed by mistake. It has no single step and no target version, so it is not a way to undo an upgrade.

## Migrating existing SQLite data

Operators with existing SQLite transcripts can copy them into Postgres without losing history. Standard runbook:

```sh
# 1. Stop loomcycle. (Live migration is out of scope for v0.5.0.)
systemctl stop loomcycle

# 2. Copy the SQLite file. Always run the migration against a copy,
#    not the live DB — SQLite's WAL + busy-timeout semantics race
#    badly with a long-running read.
cp /var/lib/loomcycle/loomcycle.db /var/lib/loomcycle/loomcycle.db.copy

# 3. Apply the schema to the destination Postgres. Use the operator's
#    real DSN; the example below is for the local fixture.
loomcycle migrate up \
  --dsn "postgres://loomcycle:secret@db:5432/loomcycle?sslmode=require"

# 4. Run the data copy. Each row uses ON CONFLICT (id) DO NOTHING so
#    a partial-failure re-run resumes cleanly. Verify phase
#    cross-checks row counts + sha256-digests 10 random session
#    transcripts byte-equal between adapters.
loomcycle migrate sqlite-to-postgres \
  --src /var/lib/loomcycle/loomcycle.db.copy \
  --dst "postgres://loomcycle:secret@db:5432/loomcycle?sslmode=require"

# 5. Set LOOMCYCLE_PG_DSN (or the yaml's storage.pg_dsn) and, because the
#    old loomcycle.db is still in the data directory, name the backend in
#    the yaml (storage.backend: postgres): with the file present and no
#    backend named, loomcycle refuses to start. Restart loomcycle.
systemctl start loomcycle
```

Out of scope for v0.5.0:

- **Live cutover.** Loomcycle stays stopped during the copy.
- **Postgres → SQLite reverse direction.** Once you're on Postgres, you've crossed the SQLite-ceiling threshold; the reverse direction is rarely useful.
- **Schema drift handling.** The migration tool assumes the destination schema matches the source's. If you upgrade loomcycle versions across the migration, run `migrate up` on the new schema BEFORE the data copy.

## Concurrency benchmark — the v0.5.0 reference numbers

Synthetic load measured on Apple M1 (8-core), `postgres:16-alpine` in Docker, no network distance to the DB. Operators should re-run on their own deployment for change-management; the numbers below are reference points, not a target.

```sh
# SQLite baseline
go test -run='^$' -bench=BenchmarkConcurrentRuns -benchtime=1x ./internal/store/sqlite/...

# Postgres (live fixture — make pg-up first)
LOOMCYCLE_TEST_PG_DSN="postgres://loomcycle:loomcycle@127.0.0.1:5432/loomcycle_test?sslmode=disable" \
  go test -run='^$' -bench=BenchmarkConcurrentRuns -benchtime=1x ./internal/store/postgres/...
```

Workload: 100 concurrent agents, each running 1 session + 1 run + 50 events + 1 finish. Total: 100 runs, 5,000 events, 1.4 MB of payloads.

| Backend | Wall | Runs/s | Events/s | p50 | p95 | p99 |
|---|---|---|---|---|---|---|
| SQLite | 443 ms | 226 | 11,283 | 6 ms | 19 ms | 31 ms |
| Postgres | 911 ms | 110 | 5,489 | 15 ms | 33 ms | 60 ms |

**Reading the numbers:** SQLite is faster at this concurrency tier because it's in-process — no network round-trip per query, no TCP handshake, no pgxpool acquisition latency. The Postgres adapter pays the network cost in exchange for everything you get above SQLite's ceiling: multi-replica scale, shared-DB topology, mature backup tooling, advisory locks for v1.0 cross-replica work.

**Where Postgres overtakes SQLite:** sustained burst load above SQLite's single-writer threshold. Concrete signal in production: SQLITE_BUSY errors in the loomcycle log, or `last_heartbeat_at` falling behind under burst because the writer is queued on the SQLite mutex.

**Acceptance threshold for v0.5.0:** the Postgres path's p99 must stay under 1 second at this concurrency tier. The 60 ms measured leaves a wide margin for slower production environments (network distance, contended Postgres host, SSL overhead). Operators seeing p99 > 500 ms on their own deploy should investigate before scaling further: connection pool sizing, Postgres host CPU, network distance.

## Heartbeat sweeper + session-lock GC interaction

Two background goroutines (covered in [PLAN.md v0.5.0 section](PLAN.md)) run alongside the HTTP server regardless of backend:

- **Heartbeat sweeper** — periodic `UPDATE runs SET status='failed' WHERE status='running' AND last_heartbeat_at < cutoff`. Postgres handles concurrent sweepers correctly via the WHERE clause; in cluster mode an advisory lock lets one replica sweep per tick.
- **Session-lock map GC** — pure in-memory; one map per loomcycle process. Per-replica state, not shared via Postgres.

## Operational notes

**Connection pool sizing.** The default pool is 32 connections (`LOOMCYCLE_PG_MAX_OPEN_CONNS`). On a single server a run takes a connection only for the length of a query, so the default is usually enough; if you see `pgxpool: ErrAcquireTimedOut` in the loomcycle log under burst, raise it. **In cluster mode the default is not enough for a high run limit:** each computing continuation pins a connection, so the pool should hold at least `concurrency.max_concurrent_runs × 1.5` per replica, and the runtime warns at start when it does not. See [connection pool sizing](MULTI-REPLICA.md#connection-pool-sizing).

**SSL.** A database on another host needs `sslmode=verify-full` (with `sslrootcert` for a private authority): `require` encrypts but does not check who answers, so anyone on the path can pose as the database. The examples here use `sslmode=require`, which is enough only on a network you control; the `make pg-up` local fixture uses `sslmode=disable` because the container is loopback-bound.

**TLS termination.** Loomcycle doesn't expose Postgres traffic; the connection is its own concern. If your Postgres is behind a TLS-terminating proxy (Cloud SQL Auth Proxy, AWS RDS Proxy), point the DSN at the proxy.

**Logical backups.** Dump **both** databases and the cluster's roles, as a **superuser**. As the runtime's own role `pg_dump` works on the main database and fails on the SQL Memory one with `permission denied for table …`, because each scope's own login role owns its tables. Those roles are in no database dump: `pg_dumpall --roles-only` saves them. [`BACKUP.md`](BACKUP.md) has the tested commands and the restore. Loomcycle has no streaming-replication awareness; physical replication (e.g. AWS Aurora multi-AZ) is the operator's choice and orthogonal to the runtime.

**Schema drift detection.** The CLI's `loomcycle migrate status` is the canonical way to read the current schema version. Pipelines can grep for `dirty: false` to assert health before promoting traffic.
