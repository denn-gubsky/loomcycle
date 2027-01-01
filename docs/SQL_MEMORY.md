# SQL Memory (RFC AA)

SQL Memory is a facet of the built-in `Memory` tool that lets **authorized**
agents run arbitrary SQL against a **per-scope database the runtime hosts**,
isolated from the main loomcycle store. It exists for sandboxed / short-lived
agents that need related tables, joins, and aggregates — structured storage the
K/V and vector Memory can't give — *without* running `sqlite3` in a shell,
which needs a workspace and gives the agent a process.

**Why a separate store, not "just run `psql`/`sqlite3` in a workspace":** the agent
never gets a shell, never needs an external DB or credential bootstrap, and
every statement is bounded (timeout + row cap + byte quota) and **fully
audited**. The threat model is *not* SQL injection — the agent is authorized to
run SQL — it is **escaping the scope** (reaching another scope's data, host
files, code execution, or the operational DB) and **resource exhaustion**.

## Surface

Two `Memory` ops (the `Memory` tool must be in the agent's `tools`):

- `op: "sql_exec"` — one DDL/DML statement (`CREATE TABLE`/`INSERT`/`UPDATE`/
  `DELETE`/…), `args` for bind params (`?` on SQLite, `$1, $2, …` on PostgreSQL —
  `?` is a syntax error there); returns `{rows_affected,
  last_insert_id?}` (`last_insert_id` is sqlite-only — use `RETURNING` on
  postgres).
- `op: "sql_query"` — one read-only `SELECT` / `WITH … SELECT`; returns
  `{columns, rows, truncated}` (capped at `sqlmem_max_rows` rows and
  `sqlmem_max_result_bytes` bytes, see below).

`scope` selects the database: `agent` (this agent, durable), `user` (this
end-user, durable), or `run` (ephemeral scratch, dropped at run completion).
Durable scopes are keyed by the authoritative tenant; in open mode / with the
legacy token (no per-principal tenant) durable scopes fall back to the `default`
tenant, so they work without the caller passing `tenant_id`. One statement per
call; `ATTACH`/`PRAGMA`/`load_extension`/`COPY`/`SET`/multiple statements are
refused.

For **atomic multi-step writes**, three more ops manage a transaction:

- `op: "sql_begin"` — open a transaction for the scope. From here, `sql_exec` /
  `sql_query` on that scope (in this run) run **on** the transaction.
- `op: "sql_commit"` / `op: "sql_rollback"` — finish it.

See [Explicit transactions](#explicit-transactions) below.

### Why a `Memory` facet, not a separate `Sql` tool

SQL is exposed as ops on the existing `Memory` tool rather than as a dedicated
`Sql` tool — a deliberate choice (RFC AA Phase 3f). The one real argument for a
separate tool is gating granularity, and **`sql_scopes` already provides it**:
the agent's `sql_scopes` (below) decides what SQL it may run, and `[-*]` grants
none, so `Memory` in
`tools` can grant the key/value + memory-layer ops *without* SQL — the
separation a distinct tool would give, without a second wire surface duplicating
the scope-resolution, audit, and ACL machinery. SQL also shares the Memory
primitive's scope model (`agent`/`user`/`run`/`tenant`, tenant-keyed), so it belongs with
it conceptually. If real consumer feedback shows the combined tool schema hurts
discoverability, a thin `Sql` alias can be added later — it is not built
speculatively now.

## Capability gate — default-deny `sql_scopes`

SQL Memory is on with a SQLite store, and with a Postgres store once its aux
DSN (`LOOMCYCLE_SQLMEM_PG_DSN` / `storage.sqlmem_pg_dsn`) is set;
`storage.sqlmem_enabled: false` turns it off. With it on, the
agent's `sql_scopes` decides which scopes it may touch (the RFC W
capability-gate pattern). Since v1.83 an agent that holds `Memory` and declares
no `sql_scopes` resolves to `[user]` — the caller's own database, and only when
the run carries a user id — where it used to have every SQL op refused. Set the
list explicitly to widen or narrow, or `[-*]` to grant none:

```yaml
# loomcycle.yaml
storage:
  sqlmem_enabled: true            # optional: already on with SQLite, and on
                                  # Postgres when sqlmem_pg_dsn is set

agents:
  research-bot:
    tools: [Memory, Read, Grep]
    sql_scopes: [agent, run]      # closed enum {agent,user,run,tenant}; unset => [user]; [-*] => every SQL op refuses
    sql_quota_bytes: 52428800     # optional per-agent override of the global quota
```

## The Document tool's tables are off limits

The Document tool keeps its tables in the same per-scope database: `documents`,
`chunks`, `chunk_edges`, `chunk_edge_evidence`, `chunk_tags`, `document_leases`,
and the rest. `sql_query` and `sql_exec` refuse any statement that names one of
them, for reads and for writes, with `document_tables_reserved`. Otherwise an
agent holding `sql_scopes`, which is every agent with `Memory` by default, could
do two things:
- mark its own proposed statement asserted, which only an operator may do;
- read chunks past the Document tool's access rules.

Read and change documents through the Document tool, and give your own tables
and columns other names.

The check reads the statement as tokens, with comments dropped, so a comment
cannot split a name or a call. It reads every identifier in each quoting form.
On sqlite it also reads every `'string'`, since sqlite accepts
`FROM 'chunks'`; a value spelled exactly like a document table is refused too.

The check also reserves:
- Document's indexes, since dropping one would let duplicates in;
- the statistics catalogs (`pg_stats` and kin, `sqlite_stat1` …), which hold
  sampled values of the document tables' columns;
- the names that reach the database file beneath its tables: `sqlite_dbpage`
  (raw pages, Document's included), `dbstat` / `sqlite_dbstat`, the schema
  catalogs `sqlite_schema` / `sqlite_master` / `sqlite_temp_schema` /
  `sqlite_temp_master`, and every `pragma_*` table-valued function. None of
  them names a document table, so without this a read of `sqlite_dbpage`
  returned every chunk's text. They are refused on both tiers; none exists on
  PostgreSQL. An agent that needs to know its own tables keeps track of what it
  creates. `sqlite_stat` and `pragma_` match as prefixes, and on sqlite a
  `'string'` is read as a name too, so a value such as `'pragma_notes'` or
  `LIKE 'pragma_%'` is refused as well.

On sqlite every scope connection is also opened in SQLite's defensive mode
(`SQLITE_DBCONFIG_DEFENSIVE`), so the engine itself refuses writes to
`sqlite_dbpage` and ignores `PRAGMA writable_schema`, whatever the statement
looks like. Defensive mode does not stop reads; the name check above does.

On PostgreSQL the guard also refuses statements that could build a table name
out of strings:
- `CREATE FUNCTION` and `CREATE PROCEDURE`;
- calls to the core functions that run a query given as text: `query_to_xml`,
  `table_to_xml`, `schema_to_xml` and their kin, `ts_stat` and `ts_rewrite`;
- `set_config`;
- a `DO` block (sqlmem's allow-list already refuses it; the guard does too);
- `U&"…"` escapes.

A view, trigger, rule, (sqlite) virtual table or (PostgreSQL) function made
before this check existed can still reach a document table, or the file's pages. So before Memory SQL first runs on a scope,
these objects are checked. If one names a document table, or a function body
uses `EXECUTE`, the scope refuses Memory SQL until that object is dropped;
`DROP` statements stay allowed.

On both tiers the storage layout enforces the boundary as well: the document
tables live where an agent's SQL cannot reach them.

On sqlite each scope has a second file for the Document tool's tables,
`<scope>.doc.db` beside the agent's `<scope>.db` (for example
`<DataDir>/sqlmem/acme/user/alice.db` and `…/alice.doc.db`). Memory SQL only
ever opens the `.db` file, and an agent's SQL can neither `ATTACH` nor
`VACUUM INTO`, so a document table is not there to name (*no such table*) and no
page of it can be read through `sqlite_dbpage`. The document file is opened in
defensive mode too.

A sqlite scope created before this split keeps its document tables in its
`.db` file until they move. They move once, at boot (a pass over every scope)
or on the Document tool's first use of the scope, whichever comes first:
1. The old tables are brought to the current shape where they are.
2. Fresh tables are created in `<scope>.doc.db` from the Document tool's own
   definitions.
3. The rows are copied into them, and the file is marked as the scope's
   document plane, in **one transaction** on the document file.
4. The old tables are dropped from `<scope>.db`.

A crash at any point is safe. Until step 3 commits, the document file does not
count (whatever it holds is replaced at the next attempt) and the `.db` file
still holds every row; the next start copies them. After it commits, the copy is
complete; the leftovers in `<scope>.db` are exact duplicates and are dropped at
the next start (anything else found there is quarantined, see below). The
copy runs inside the engine, so a large scope is not held in memory. After the
drop the `.db` file is compacted (`VACUUM`, then its WAL is truncated), and the
freed pages are zeroed even if that fails, so the moved rows are not left
readable in it. Triggers, views and extra columns an agent attached to the old
tables are not carried over. A scope that is never used again and that the boot
pass could not move (for example because it was busy) keeps its tables in
`<scope>.db` until its next use, still behind the name check above.

While the boot pass runs, the readers that do not provision a scope — the
ontology resolver, document labels and source spans in memory recall, the
change feed — see no documents in a scope it has not reached yet. On a large
deployment that window lasts as long as the pass; the Document tool itself is
unaffected (its first use of a scope moves it).

The quota counts both files, each as the pages that hold data
(`page_count - freelist_count`), so a moved scope is charged for what it holds,
not for the space the move freed.

**Back up before upgrading. Rolling back past the move means restoring that
backup.** An older release does not know the `.doc.db` file. Run on moved data,
it:
- sees every moved scope as holding no documents, and starts empty document
  tables in `<scope>.db`;
- runs its dead-link GC (on by default, hourly), which, once any chunk row
  exists in those new tables, treats the stored body of every moved document's
  chunks as orphaned and **deletes it from Memory**. That loss survives a later
  re-upgrade;
- lists `<scope>.doc.db` as a scope of its own (`<scope>.doc`) and may create
  stray files for it;
- leaves the moved documents out of its snapshots.

So to go back, restore the backup of the sqlmem root (and the main store) taken
before the upgrade, or a runtime snapshot taken by the older release. If a
rollback without that backup cannot be avoided, set `LOOMCYCLE_DEADLINK_GC=off`
on the older release **before it starts**, and set `LOOMCYCLE_DEADLINK_GC_MS=0`
beside it: a release from before `LOOMCYCLE_DEADLINK_GC` existed reads only
the second, and one that reads the first accepts the pair. On the next
upgrade, what the older release wrote is quarantined (below), not merged.

**Quarantine files.** Once a scope's documents have moved, its `<scope>.db` is
the file Memory SQL writes, so the runtime never copies rows from it into the
document file. If it finds tables there named like document tables holding rows
that are not exact copies of the document file's (an older release ran on the
data, or something got past the name check), it copies those tables whole into
`<scope>.leftover-<n>.db` beside the scope, drops them from `<scope>.db`, and
logs an **error** with the row count per table and the file's `<n>`
(`quarantine_stamp`). The log leaves the scope's path out, because it carries the
user's subject id; find the file with
`find <sqlmem root> -name '*.leftover-<quarantine_stamp>.db'`. The document
file is unchanged. A quarantine file is opened by nothing: it is not a scope,
GC does not count it, and dropping or erasing the scope deletes it with the
scope's other files. It is not in snapshots.

To inspect one and merge what you trust, stop loomcycle (or make sure nothing
uses the scope), back up the scope's files, then with the `sqlite3` CLI:

```sh
cd <DataDir>/sqlmem/<tenant>/<scope>
sqlite3 -readonly alice.leftover-1793950594800951000.db '.tables'
sqlite3 -readonly alice.leftover-1793950594800951000.db 'SELECT id, title FROM chunks'
# merge chosen rows (here: documents and chunks the document file lacks)
sqlite3 alice.doc.db <<'SQL'
ATTACH 'alice.leftover-1793950594800951000.db' AS q;
BEGIN;
INSERT OR IGNORE INTO documents SELECT * FROM q.documents WHERE id IN ('…');
INSERT OR IGNORE INTO chunks    SELECT * FROM q.chunks    WHERE document_id IN ('…');
COMMIT;
DETACH q;
SQL
rm alice.leftover-1793950594800951000.db   # once you are done with it
```

`SELECT *` copies by column position: check first that the two tables list the
same columns in the same order (`PRAGMA table_info(chunks)` in each), and name
the columns otherwise. A merged chunk's body lives in Memory, not here; if an
older release's dead-link GC ran, the body may be gone.

On PostgreSQL the engine enforces the boundary through roles. Each scope has
a second schema and login role for the Document tool's tables (`sqlmem_d_…` /
`sqlmem_dr_…`, beside the agent's `sqlmem_s_…` / `sqlmem_r_…`):
- the agent's role has no `USAGE` on that schema, so even an unchecked
  statement is refused with *permission denied*;
- the Document role's `search_path` holds only its own schema, so nothing an
  agent creates in its schema can stand in for a document table or function.

A PostgreSQL scope created before this split keeps its document tables in the
agent's schema. The Document tool's first use of the scope moves them:
1. It brings the tables to the current shape where they are.
2. It creates fresh tables on the document plane.
3. It copies the rows, read as the agent's role and written as the Document
   role, then drops the old tables.

Triggers, rules, row policies, views and extra columns an agent attached to the
old tables are logged and dropped, and none of them runs as the Document role.
The move happens once per scope. After it, a table on the agent's schema named
like a document table is dropped unread, so rows an agent writes there never
reach the document plane.

A snapshot holds both planes in one dump and marks the document part: on
sqlite, the `.doc.db` file's tables once the scope has moved. A runtime with the
document plane restores that part straight into it (the `.doc.db` file on
sqlite). An older runtime ignores the mark and restores everything into the
agent's plane, as before. An archive taken before the mark existed (or of a
sqlite scope not yet moved) restores into the agent's plane, and the first use
of the scope moves it. Restored over a sqlite scope that already has its
document file, such an archive's document tables are quarantined (above) unless
they duplicate the live rows, and the live rows are kept (on PostgreSQL they are
dropped unread). A sqlite restore writes the document file's rows and its mark
in one transaction.

## Storage tiers — SQL Memory follows the main backend

| Main `storage.backend` | SQL Memory tier | Isolation |
|---|---|---|
| `sqlite` (default) | **two files per scope** under `<DataDir>/sqlmem/`: `<scope>.db` (the agent's tables) and `<scope>.doc.db` (the Document tool's) | separate files per scope (single-replica) |
| `postgres` | one **schema per scope** in a **separate aux database** | a per-scope least-privilege role (multi-replica) |

### Configuration (env / yaml)

| Env | yaml (`storage:`) | Meaning |
|---|---|---|
| — | `sqlmem_enabled` | unset: on with a SQLite store, and with a Postgres store when the aux DSN is set. `false` turns it off; `true` on Postgres without the aux DSN stops the boot |
| `LOOMCYCLE_SQLMEM_ROOT` | `sqlmem_root` | sqlite tier: parent dir for `.db` files (default `<DataDir>/sqlmem`) |
| `LOOMCYCLE_SQLMEM_PG_DSN` | `sqlmem_pg_dsn` | **postgres tier: the SEPARATE aux-DB DSN (required on the postgres backend)** |
| `LOOMCYCLE_SQLMEM_QUOTA_BYTES` | `sqlmem_quota_bytes` | per-scope size cap (0 = none); per-agent `sql_quota_bytes` overrides |
| — | `sqlmem_statement_timeout_ms` | per-statement timeout (default 30000) |
| — | `sqlmem_max_rows` | `sql_query` row cap (default 10000) |
| — | `sqlmem_max_result_bytes` | size cap on what an agent's own SQL returns — `sql_query` (also inside `sql_begin`) and Document `query_chunks` `sql` (default 8 MiB; zero or negative takes the default, there is no "off"). Rows stop before the one that would cross it and the result says `truncated`; a first row over it on its own is an error. Each cell counts its text/bytes length plus 16 bytes, so a huge result of NULLs or numbers counts too. JSON escaping can make the encoded result larger than this count. The runtime's own reads (document internals, image chunk bytes) and snapshot/backup dumps are not subject to it. On SQLite an agent's statement also runs with the engine's value length limit at **twice** this cap (16 MiB by default): a value longer than that is refused as "string or blob too big" before it is built, in Memory SQL reads and writes (so an agent cannot store a single value over it) and in `query_chunks` `sql`; a constant `zeroblob`/`randomblob` size or `printf` width over it is refused by the statement check before the engine sees it. On Postgres, which has no such engine limit, the hard bound is the connection: while an agent's statement runs, the client refuses any message from the server longer than twice this cap plus 1 MiB from its length header, before reading it, whatever produced it (a rule behind a plain `INSERT` included), and drops that connection. As earlier, clearer refusals, every agent read is wrapped so the server refuses a row whose text is over twice this cap before sending it (a read whose parentheses do not balance, that carries anything after its `;`, or that holds a construct the runtime cannot read the way Postgres does — a stray `$`, a number or name run straight into a string — is refused rather than wrapped), and `repeat`/`lpad`/`rpad` take only a constant length, at most twice this cap. On Postgres `sql_exec` refuses any statement that could make the server send rows — a `RETURNING` clause, a `WITH` list that ends in anything but `INSERT`/`UPDATE`/`DELETE`/`MERGE`, and `CREATE RULE` — since it reports only the rows changed and rows it is sent would reach the runtime whole; every agent statement on that tier is first read by one lexer that follows Postgres's own rules and refuses what it cannot read the same way. **Upgrading:** SQLite applies the value limit to reads and to whole rows too, so an agent's statement that reads or rewrites a row already holding a value over twice this cap (stored before the limit existed) fails with "string or blob too big" — even an `UPDATE` of a small column of that row. Raise `sqlmem_max_result_bytes` to at least half that value to read or rewrite it |
| `LOOMCYCLE_SQLMEM_AUDIT_MODE` | `sqlmem_audit_mode` | `full` (redacted statement text, default) or `metadata` (counts only) |
| — | `sqlmem_txn_timeout_ms` | explicit-transaction TTL — the reaper rolls back a txn open longer than this (default 30000; 0 disables) |
| — | `sqlmem_max_open_txns` | cap on concurrent open transactions process-wide (default 64; each pins a connection). **On postgres** at most half of `sqlmem_max_connections`, so 32 by default; `sqlmem_max_open_txns_per_tenant` is then reduced in the same proportion |
| — | `sqlmem_max_open_txns_per_tenant` | cap on open transactions one tenant may hold (default a quarter of the process-wide cap, at least 1; the default tenant is exempt and keeps the process-wide cap only until another tenant has opened a transaction in the process, after which it has a share like any other) |
| — | `sqlmem_max_scope_pools` | **postgres tier:** scopes whose connection pool a replica keeps open (default 32). Past it the idle one unused longest is closed and reopened at its next use; one in use is never closed. Raise it when many users work at once |
| — | `sqlmem_max_connections` | **postgres tier:** connections one replica opens for all scopes together, idle ones included (default 64, at least 2). When all are in use, the idle one unused longest is closed; with none idle, an operation waits up to 5 seconds and then fails with an error that says to try again. One tenant's operations use at most three quarters of them. Keep the aux database's `max_connections` above this number plus 4 (the admin role's) for each replica |
| — | `sqlmem_connections_per_scope` | **postgres tier:** how many of them one scope may use at once (default 2); further operations on that scope wait their turn |
| — | `sqlmem_max_txn_depth` | cap on SAVEPOINT nesting depth within one transaction (default 16; a nested `sql_begin` past it errors) |
| `LOOMCYCLE_SQLMEM_SCOPE_TTL_MS` | `sqlmem_scope_ttl_ms` | durable-scope GC: drop an `agent`/`user` scope idle longer than this. **0 = OFF** (default — GC discards data) |
| — | `sqlmem_gc_interval_ms` | how often the GC sweeper runs (default 1h; runs when the TTL or the size budget is set) |
| `LOOMCYCLE_SQLMEM_TOTAL_MAX_BYTES` | `sqlmem_total_max_bytes` | size-based GC: when ALL durable scopes together exceed this, evict the largest idle ones until under budget. **0 = OFF** (default — GC discards data) |
| — | `sqlmem_snapshot_max_scope_bytes` | snapshot per-scope cap: a scope whose dump exceeds this is excluded + recorded (not restored). **0 = no cap** (default) |
| `LOOMCYCLE_SQLMEM_SHARED_SCHEMAS` | `sqlmem_shared_schemas` | **postgres tier:** comma-separated list of operator-curated **read-only** shared schemas every scope can `SELECT` (Phase 3g). Empty by default; ignored on sqlite. See *Read-only shared schemas* |

`LOOMCYCLE_SQLMEM_PG_DSN` must reach Postgres itself, not a transaction-mode
pooler: SQL Memory holds session locks. It carries the aux credentials — like `LOOMCYCLE_PG_DSN`
it is on the env-expand denylist and is **never** interpolatable into a
`${...}` config/MCP field.

## Durable-scope garbage collection

`agent`/`user` scopes are **durable** — they persist across runs and are never
dropped automatically (only `run` scopes drop at run completion). Over time a
deployment accumulates one scope per distinct agent + per distinct end-user that
ever used SQL Memory. Optional GC reclaims the idle ones.

Set **`sqlmem_scope_ttl_ms`** (off by default) and a background sweeper (every
`sqlmem_gc_interval_ms`, default 1h) drops any durable scope **not used** for
longer than the TTL — the sqlite `.db` and `.doc.db` files (fenced removal), or
the postgres schema + role. `run` scopes are never touched. On sqlite a scope's
last use is the newer of its two files' mtimes and its size is the two together:
GC never removes one file of a scope and keeps the other.

The same sweeper also enforces an optional **aggregate size budget**: set
**`sqlmem_total_max_bytes`** (off by default) and when the combined on-disk
footprint of all durable scopes exceeds it, the sweeper evicts the **largest
idle** scopes until back under budget. This complements the TTL (which targets
*idle* scopes regardless of size); the budget targets *bulk* regardless of
recency. Per-scope size is already capped per write by the quota — the budget
bounds the total. An in-use scope (an in-flight op or open transaction) is never
evicted; the next sweep catches it once idle.

**What GC keeps.** GC drops a scope whole, its documents with it. So it never
drops the `tenant` scope, which every user and agent of the tenant shares, or a
scope that holds documents: on sqlite a scope with a `.doc.db` file, on postgres
a scope with a document schema or document tables. It drops only scopes that
hold SQL tables alone. The size budget neither drops nor counts the scopes GC
keeps. Each sweep logs how many scopes it kept.

> **GC is lossy — opt in deliberately.** A dropped scope's tables are gone; an
> agent or user that returns *after* the TTL starts empty. Set the TTL generously
> (days/weeks) so "idle past the TTL" reliably means "abandoned." Last-use is
> tracked by the `.db` mtime (sqlite — reads count too) / a `sqlmem_meta`
> bookkeeping table the runtime creates in the aux DB (postgres). GC is global
> across tenants (it only *drops* idle scopes; it never reads their data).

## Explicit transactions

For atomic multi-step writes, an agent opens a transaction with `sql_begin`,
runs any number of `sql_exec` / `sql_query` on the scope, then `sql_commit` or
`sql_rollback`:

```jsonc
{"op":"sql_begin",    "scope":"agent"}
{"op":"sql_exec",     "scope":"agent", "statement":"UPDATE accounts SET bal = bal - 10 WHERE id = 1"}
{"op":"sql_exec",     "scope":"agent", "statement":"UPDATE accounts SET bal = bal + 10 WHERE id = 2"}
{"op":"sql_commit",   "scope":"agent"}    // or sql_rollback to undo both
```

- **Runtime-managed.** The agent never writes a raw `BEGIN`/`COMMIT` (the
  validator refuses those) — the dedicated ops let the runtime own the
  connection-pinning + cleanup. While a transaction is open for a `(run, scope)`,
  that scope's `sql_exec`/`sql_query` run **on** it; with none open they
  auto-commit exactly as before.
- **One open transaction per `(run-tree, scope)`**, at most `sqlmem_max_open_txns`
  process-wide. The key is the run-**tree** root, so within one run tree an open
  transaction on a scope is **shared**: if a parent opens a transaction on a
  scope and a (parallel) sub-agent then runs `sql_exec`/`sql_query` on that *same*
  scope, it runs on the parent's transaction (and is committed/rolled-back with
  it). Agents that must transact independently should use the per-agent `agent`
  scope (distinct per agent name) rather than a shared `user`/`run` scope.
- **Nesting (`SAVEPOINT`).** A second `sql_begin` while a transaction is open
  **nests** — it opens a SAVEPOINT instead of erroring. The matching `sql_commit`
  releases that inner level (merging it up); `sql_rollback` undoes only the inner
  level's writes, with the outer transaction continuing. Each op's result reports
  the current `depth` (1 = the root transaction; 0 = closed). This is the "try a
  sub-step, undo only that on failure" idiom — no agent-managed savepoint names.
  Nesting is LIFO (commit/rollback affect the innermost level) and capped at
  `sqlmem_max_txn_depth` (default 16). A whole-transaction rollback (explicit, a
  run end, or the reaper) discards every savepoint with it.
  ```jsonc
  {"op":"sql_begin",  "scope":"agent"}                                  // depth 1
  {"op":"sql_exec",   "scope":"agent", "statement":"INSERT INTO log VALUES ('a')"}
  {"op":"sql_begin",  "scope":"agent"}                                  // depth 2 (SAVEPOINT)
  {"op":"sql_exec",   "scope":"agent", "statement":"INSERT INTO log VALUES ('b')"}
  {"op":"sql_rollback","scope":"agent"}    // undoes only 'b'; depth → 1, txn still open
  {"op":"sql_commit", "scope":"agent"}     // commits 'a'; depth → 0
  ```
- **Read-write.** A `sql_query` inside a transaction relies on the validator's
  SELECT-only rule for read-safety (not the auto-commit read-only transaction).
- **Always cleaned up.** A transaction is rolled back if the run ends with it
  open, or if it stays open longer than `sqlmem_txn_timeout_ms` (the reaper) — a
  held connection + locks never leak past a stuck agent. Commit before doing
  anything that ends the run.
- **Concurrency / replica notes.** On **sqlite** a scope is a single writer, so
  while one run holds a transaction on a durable scope, *another* run's
  auto-commit op on that same scope blocks until the transaction finishes (its
  ctx deadline still applies). On **postgres** the per-scope pool serves a couple
  of concurrent connections. A transaction is **replica-local**: a run that
  migrates to another replica (steer/resume) orphans its open transaction → it is
  reaped and the continuation auto-commits.

## Vector columns (postgres tier)

An agent can keep **embeddings inside its own SQL tables** — semantic KNN *and*
structured filters/joins in one query. **Postgres only** (pgvector); the sqlite
tier returns a typed "vectors require the postgres tier" refusal.

The agent never handles a raw vector. A bind arg of the form `{"$embed":
"<text>"}` is replaced **server-side** by the embedding of that text (a pgvector
value), so the multi-KB vector never enters the model's context. Reference it
with a `::vector` cast:

```jsonc
// the agent declares the column + (optionally) an index
{"op":"sql_exec","scope":"agent","statement":"CREATE TABLE docs (id serial, body text, lang text, embedding vector(1536))"}
{"op":"sql_exec","scope":"agent","statement":"CREATE INDEX ON docs USING hnsw (embedding vector_cosine_ops)"}
// store a doc + its embedding (no vector in context)
{"op":"sql_exec","scope":"agent","statement":"INSERT INTO docs(body, lang, embedding) VALUES ($1, $2, $3::vector)",
 "args":["the body text","en",{"$embed":"the body text"}]}
// semantic KNN with a structured filter
{"op":"sql_query","scope":"agent","statement":"SELECT id, body FROM docs WHERE lang=$1 ORDER BY embedding <=> $2::vector LIMIT 5",
 "args":["en",{"$embed":"machine learning"}]}
```

Notes:
- The embedding **dimension** is the configured embedder's (`memory.embedder`);
  declare the column to match (`vector(<dim>)`), or use an unsized `vector`.
  Postgres placeholders are `$1, $2, …` (not `?`).
- `$embed` requires a **configured embedder** (`memory.embedder`) AND the
  postgres tier with **pgvector installed** (provisioning below); otherwise the
  op refuses with a message naming the missing piece.
- The agent cannot install the extension (`CREATE EXTENSION` stays denied) — the
  operator installs it once. The `vector` type/operators live in a shared,
  read-only `sqlmem_ext` schema; per-scope isolation is unchanged (your tables
  stay in your own schema).

## Postgres tier — security model

Isolation is **engine-enforced least privilege** (the parsed-statement validator
is defense-in-depth):

- The aux DB is a **different database** from the main loomcycle store, so even a
  hypothetical escape can't reach sessions/runs/tokens/memory.
- Each scope lazily provisions a **schema** + a dedicated **per-scope `LOGIN`
  role** with `USAGE` only on that schema (`PUBLIC` revoked), non-superuser,
  `NOCREATEDB`/`NOCREATEROLE`/`NOINHERIT`, with `search_path`, `statement_timeout`,
  `work_mem = 16MB` and (where the admin may set it, see below)
  `temp_file_limit = 1GB` baked onto the role. `temp_file_limit` is a superuser
  setting the role cannot change; `work_mem` is a default the role can change
  in its own session (a function body can `EXECUTE 'SET …'`), so it is advisory:
  `set_config()`, a function or procedure with a `SET` clause and `U&"…"`
  identifiers are refused, as a best effort. A string straight after another
  string (`'a'`, a line break, `'b'`) is refused too: Postgres joins them into one,
  so the check could not be sure where the text ends. Use `||`. An agent's read is wrapped so the
  server refuses a row whose text is over twice the result cap before sending
  it, and a `repeat`/`lpad`/`rpad` length that is not a constant is refused.
- The Document tool's tables in a scope are created and migrated once per
  **version of the document schema**, not once per process: the runtime records
  the version each scope is at in `sqlmem_meta.scope_schema`, and a restart skips
  the setup of a scope already at its version. A dropped, restored or renamed
  scope loses the record and is set up in full at its next use. To force that by
  hand, delete the scope's row (or all rows) and restart. The scope's schema and
  role are still checked once per process, because their password and limits come
  from the configuration.
- **Reading documents creates no scope** (both tiers). A Document, Path or recall
  read of a scope that was never written answers as an empty scope does, and the
  schemas, roles and tables (sqlite: the files) are created by the first write.
  Such a read runs against one shared stand-in, a run-scoped schema set up like
  any other, that holds no row and refuses every write. SQL an agent wrote itself
  (`sql_query`, `query_chunks` with `sql`) never runs there: it creates the scope
  and runs under the scope's own role.
- The runtime runs the agent's SQL on a **dedicated connection authenticated AS
  that scope role** — so the agent's `session_user` **is** the scope role. This
  is the load-bearing property: a scope role is a member of **nothing**, so every
  PostgreSQL role-switch primitive (`SET ROLE`, `set_config('role',…)`,
  `RESET ROLE`, a function's `SET role` attribute) is checked against the scope
  role and **cannot reach another scope**. (An earlier design that connected as
  one shared admin and `SET LOCAL ROLE`d down to the scope role was *broken* —
  `SET LOCAL ROLE` leaves `session_user` as the admin, which was a member of
  every scope role, so an agent could pivot via a `SET role` function clause.)
  The agent therefore **cannot**:
  - reach another scope's schema — no `USAGE`, even with a fully-qualified
    `other_schema.table` reference (engine: *permission denied for schema*),
    and no role-switch can change that;
  - read host files / run programs — `COPY … TO/FROM PROGRAM`, `COPY … '/file'`,
    `pg_read_file`, `pg_ls_dir`, `lo_import`/`lo_export` are all denied;
  - use advisory locks (`pg_advisory_…`, `pg_try_advisory_…`) or large objects
    (`lo_create`, `lo_open`, `lowrite`, …) by name: both reach past the scope.
    See *Shared functions* below for what a name check cannot see;
  - call a core function that runs SQL given as text, which would hide any of
    the above: the `query_to_xml` / `table_to_xml` / `schema_to_xml` /
    `database_to_xml` / `cursor_to_xml` family, `ts_stat` and `ts_rewrite` (its
    three-`tsquery` form too). Document `query_chunks` with `sql` refuses them as
    well;
  - write a denied name after a dot. Postgres runs `(x).fn` as `fn(x)`, so a
    column of your own with the name of a denied function (`set_config`,
    `ts_stat`, `lo_open`, …) cannot be written `t.set_config`: write it without
    the table, or rename it;
  - load code or connect out — `CREATE EXTENSION` / `CREATE LANGUAGE` / `dblink`
    are denied;
  - escalate — the scope role is a member of no privileged role, and the
    operator-provisioned admin role (which CAN provision/drop scopes) **never
    runs agent SQL**, so its authority is unreachable from a statement.
- `sql_query` additionally runs in a **read-only transaction**, so any write the
  validator missed (e.g. `SELECT … INTO`) fails at the engine.
- The **Document tool's tables live on a plane of their own**: a second schema
  and `LOGIN` role per scope (`sqlmem_d_…` / `sqlmem_dr_…`), with `USAGE` only on
  that schema and a `search_path` of that schema alone. The agent's role has no
  `USAGE` on it, so an agent cannot read chunks past the Document tool's access
  rules or accept its own proposed statement, whatever SQL it writes. See *The
  Document tool's tables are off limits* above.
- The schema-size quota uses a `pg_total_relation_size` sweep over the scope's
  schemas (both planes) before a write.
- Per-scope role passwords are derived `HMAC(aux-admin-password, role-name)` (so
  every replica computes the same value without coordination); the agent has no
  network path to the aux DB regardless.
- **Nothing of an agent's session is kept.** The connection an agent's
  operation ran on is reset (`DISCARD ALL`) before it is used again, so an
  advisory lock, a changed setting, a temporary table or a sequence's `currval`
  lasts one operation, or one explicit transaction, and no longer.
- **Known, content-safe metadata leak:** an agent can read the system catalogs
  (`pg_namespace`/`pg_roles`/`pg_largeobject_metadata`) and so *enumerate* other
  scopes' schema/role **names** and large-object oids in the same aux DB. No
  **content** is reachable — cross-schema `USAGE`, large-object bytes, and
  `rolpassword` are all engine-denied — and the names are a one-way SHA-256 of
  `(tenant, scope, scope_id)`, revealing nothing about the victim's identity.

> **Strongest posture:** point `LOOMCYCLE_SQLMEM_PG_DSN` at a **separate
> PostgreSQL instance/cluster** (not just a separate database). The admin role
> below needs `CREATEROLE`, which is cluster-wide; an entirely separate cluster
> removes that surface from the main store's cluster.

> **Two deployments on one Postgres cluster.** Roles are cluster-wide. Each
> SQL Memory database has its own installation id (a random value in
> `sqlmem_meta.installation`, made once, never configured), and scope role and
> schema names are derived from it as well as from the scope key, so two
> deployments on one cluster derive different names (see *Per-installation
> names* below). An install from before this keeps the legacy names, which come
> from the scope key alone, until `loomcycle sqlmem migrate-names` moves it.
>
> As a second line, each deployment records the roles it created in its own
> SQL Memory database (`sqlmem_meta.scope_roles`). It refuses a scope whose role
> exists but is not its own, with the error *this scope's database role was
> created by another deployment on the same Postgres cluster*, and changes
> nothing of that role: not its password, its settings or its grants. That
> scope's SQL Memory and documents cannot be used in the second deployment, and
> a scope drop there leaves the role alone. A role made by an older version is
> still recognised by its grant on its own schema in this database, so an
> upgrade needs no step. A role taken over before this check existed is
> recorded by both deployments. So a deployment also refuses a role it recorded
> when the role owns objects (tables) in another database of the cluster. Both
> deployments then refuse the scope, and the operator decides which one keeps
> the role. Only ownership counts: anyone may grant a privilege to the role, so
> a grant elsewhere does not refuse it. A grant to the role on a schema in
> another database, and a session of the role there, are logged as warnings
> only.
>
> Give each deployment its own Postgres cluster if you can. If two must share
> one, do not let them share the SQL Memory admin role, and do not use a
> superuser as the admin. A deployment on an older version still takes such a
> role over when its admin may alter it: a superuser, a shared admin role, or
> any `CREATEROLE` role on Postgres 15 and older.

## Postgres tier — per-installation names

A scope's names carry a version in their prefix:

| | agent schema | agent role | document schema | document role |
|---|---|---|---|---|
| legacy (version 1) | `sqlmem_s_<h>` | `sqlmem_r_<h>` | `sqlmem_d_<h>` | `sqlmem_dr_<h>` |
| per-installation (version 2) | `sqlmem_s2_<h>` | `sqlmem_r2_<h>` | `sqlmem_d2_<h>` | `sqlmem_dr2_<h>` |

Version 1 hashes the scope key. Version 2 also hashes the installation id. A
SQL Memory database uses one version at a time, recorded as `names_version` in
`sqlmem_meta.installation`:

- **A new database** (no scope in it yet) starts at version 2. Do not let a
  server of an older loomcycle version touch it once a new one has started.
- **An existing database** stays at version 1 after the upgrade. Old and new
  servers derive the same names.

**Do not serve a version 2 database with an older loomcycle.** A release from
before per-installation names cannot read them: it would derive the legacy
names and show every scope empty. From this release on, the database records
the first release that served it at version 2 (`min_version` in
`sqlmem_meta.installation`), and a later release older than that refuses to
start, naming both versions. Releases from before this feature cannot read
that record, so do not run one on a version 2 database; run
`loomcycle sqlmem migrate-names --down` first. Dev builds (a version that is
not a plain `X.Y.Z` tag) are never refused and record nothing. `--down` clears
the record.

**Moving an existing database to version 2.** Run this once every server runs
the new version:

1. Stop every loomcycle server that uses the SQL Memory database.
2. Run `loomcycle sqlmem migrate-names --config <yaml>` (or `--dsn <dsn>`, or
   with `LOOMCYCLE_SQLMEM_PG_DSN` set). It needs the SQL Memory admin DSN.
3. Read its report, then start the servers.

The command renames each registered scope's schemas and roles, gives each role
its new password and `search_path`, and rewrites the bookkeeping, one scope per
transaction. It is safe to run again: a run cut short resumes where it stopped.

- **Servers must be stopped.** Each server keeps a live marker in
  `sqlmem_meta.servers` with a heartbeat every 15 seconds, and removes it on a
  clean shutdown. The command refuses while any marker is younger than 60
  seconds. A marker older than that was left by a server that crashed. The
  command names it and refuses; if that server really is stopped, run the
  command again with `--force-stale`, which clears the stale markers only.
- **A half-done rename stops the servers.** While the command has not finished,
  a server refuses to start and says to run the command again (to finish) or
  `loomcycle sqlmem migrate-names --down` (to reverse it). A server that was
  running anyway refuses SQL Memory from its next heartbeat until it restarts.
- **Skipped scopes.** A scope whose legacy role may be shared with another
  deployment is skipped and reported (exit status 3). That is a role that owns
  objects in another database, is granted a schema there, or has a session
  there. Its data stays under the legacy names. A version 2 server refuses that
  scope (*this scope was not moved…*) rather than serve an empty one, and GC
  never drops it. Resolve the role with the other deployment's operator, then
  run the command again.
- **Unregistered schemas.** Schemas under the legacy names that the scope
  registry does not name are reported and left as they are. These are run
  scopes left by a stopped server, or scopes from before the registry. Their key
  cannot be recovered, because the hash is one-way.
- **Functions.** A function body that names its own schema
  (`sqlmem_s_<h>.table`) is text and is not rewritten. Unqualified names follow
  the role's `search_path` and keep working.

**Going back.** `loomcycle sqlmem migrate-names --down` moves every scope back to
the legacy names and sets version 1, under the same rules. Run it before you
downgrade to a loomcycle version without per-installation names.

**Scopes that hold only an unedited profile.** Servers up to v1.197 wrote a User
Profile for every new user, and with it two schemas, two roles and all the
document tables. `loomcycle sqlmem drop-empty-profiles --config <yaml>` lists the
user scopes that hold nothing else; add `--apply` to drop them. The profile reads
the same afterwards, from the template.

- Stop every server first, as for the commands above, and back up both databases:
  a dropped scope cannot be brought back.
- A scope is dropped only when its one document is `/memory/user_root`, every
  section is at its first revision and equal to a template a server shipped (with
  the user's current display name, or none), and there is no other row and no
  table of the agent's. Any other scope is kept, with the reason.
- The user's key/value memory is not in the scope and is not touched.
- After an interruption, run it again.
- An agent with `memory_roots: force` writes the profile again at the user's next run.

**A copied SQL Memory database.** A database restored as a second deployment's
keeps the first one's installation id, so the two derive the same names again.
Run `loomcycle sqlmem new-installation` against the copy, with the copy's servers
stopped. It does the following:

- It gives the copy a new id.
- It renames each scope's schemas to the new names and creates new roles for
  them.
- It moves the ownership of the scope's objects in the copy to the new roles
  (`REASSIGN OWNED`, which acts in that database only). For this, the admin role
  must be able to grant itself the old roles, which it can when it created them.
- It leaves the original deployment's roles alone.

A scope where Postgres refuses the ownership move is skipped. The command
then prints, for that scope, the SQL a superuser runs while connected to the
copy: rename the schemas, create the new roles as the admin role, move the
objects (`REASSIGN OWNED`, or one `ALTER … OWNER TO` per object when the old
role does not exist on this cluster), swap the schema grants and rewrite the
bookkeeping. The script holds no password; a server sets each new role's
password when it first uses the scope. Until every skipped scope is finished
and `new-installation` is run again, the copy keeps its old id and its servers
refuse to start. The second run resumes with the same new id and finishes.

## Postgres tier — operator provisioning (one-time)

The runtime provisions per-scope schemas/roles itself, but the operator must
first create the **aux database** and a **non-superuser admin role** the runtime
connects as. Run this as a superuser on the aux cluster:

```sql
-- A non-superuser admin: it can create schemas in the aux DB and create the
-- per-scope roles, but it is NOT a superuser and has no server-file / program /
-- replication powers. NEVER grant it pg_read_server_files,
-- pg_write_server_files, or pg_execute_server_program.
CREATE ROLE loomcycle_sqlmem LOGIN PASSWORD '<strong-secret>' CREATEROLE;

-- A dedicated database, owned by that admin (so it can CREATE SCHEMA in it).
CREATE DATABASE loomcycle_sqlmem OWNER loomcycle_sqlmem;

-- RECOMMENDED (Postgres 15+, run as a superuser): let the admin bake
-- temp_file_limit onto each scope role, so an agent's spilled sorts are capped
-- on disk. Without it the runtime logs one warning and provisions scopes
-- without that bound.
GRANT SET ON PARAMETER temp_file_limit TO loomcycle_sqlmem;

-- Lock down the public schema of the aux DB (defense-in-depth; scopes never use it).
\connect loomcycle_sqlmem
REVOKE ALL ON SCHEMA public FROM PUBLIC;

-- OPTIONAL — vector columns (Phase 3c). Install pgvector into a dedicated
-- read-only schema the scope roles can USE. Run as a role that may CREATE
-- EXTENSION (e.g. a superuser); the runtime detects this at startup and bakes
-- sqlmem_ext onto each scope role's search_path.
CREATE SCHEMA sqlmem_ext;
CREATE EXTENSION vector SCHEMA sqlmem_ext;
GRANT USAGE ON SCHEMA sqlmem_ext TO PUBLIC;  -- only the type/operators; no data
```

### Shared functions (REQUIRED once, on existing installs too)

Postgres lets every role call the advisory-lock and large-object functions.
Advisory locks are one table for the whole database server: an agent could fill
it, or hold the locks the runtime provisions scopes under. A large object is in
no schema, so it counts toward no quota. The runtime refuses these functions by
name, but a check of names is only as good as its list, and a function body can
build a call as text past any list. (The Memory tool also refuses `CREATE
FUNCTION`; a function made before that check, or by an operator, stays.) Taking
the functions away from `PUBLIC` in the SQL Memory database bounds these calls in
the database itself.

> **Until this is done, one agent's SQL that gets past the name checks can stop
> the whole database server.** A single operation can fill the server's lock
> table, and repeat it. Sessions on the server then fail with *out of shared
> memory*, the main store's too if it is on the same server. Resetting the
> connection afterwards does not prevent it.
>
> **The revoke does not end every way to fill that table.** Ordinary table locks
> share it, so an agent that opens a transaction and creates thousands of tables
> can still fill it (about 7,500 with Postgres's default settings). A database
> server of its own for SQL Memory keeps the main store out of reach of both.

Postgres lets only a superuser do it, and the admin role above is not one. Run
this once as a superuser. It is safe on a database in use and needs no restart
of the server to take effect:

```sql
\connect loomcycle_sqlmem
BEGIN;
-- The runtime's own locks. Without this line the server does not start.
GRANT EXECUTE ON FUNCTION pg_advisory_lock(bigint), pg_advisory_unlock(bigint), pg_advisory_xact_lock(bigint)
  TO loomcycle_sqlmem;
DO $$
DECLARE f regprocedure;
BEGIN
  FOR f IN
    SELECT p.oid FROM pg_catalog.pg_proc p
     WHERE p.pronamespace = 'pg_catalog'::regnamespace
       AND (p.proname ~ '^pg_(try_)?advisory_'
            OR p.proname IN ('lo_creat', 'lo_create', 'lo_from_bytea', 'lo_open',
                             'lo_put', 'lowrite', 'lo_truncate', 'lo_truncate64'))
  LOOP
    EXECUTE format('REVOKE EXECUTE ON FUNCTION %s FROM PUBLIC', f);
  END LOOP;
END $$;
COMMIT;
```

- Until it is done, the server logs an error at start that carries these
  statements for your role, and `/healthz` lists it under `warnings`. Both are
  read at start, so they go away at the next restart after the revoke.
- If the DSN's role **is** a superuser, the runtime does this itself at every
  start where it is still needed. It leaves a database that also holds a main
  store alone (one with a `schema_migrations` table), and logs the error: give
  SQL Memory a database of its own.
- Dropping a scope removes the large objects its roles own, including any made
  before this.

### Connect the runtime

Then point the runtime at it (keep the DSN in `.env.local`, not yaml):

```bash
# .env.local
LOOMCYCLE_SQLMEM_PG_DSN=postgres://loomcycle_sqlmem:<strong-secret>@db-host:5432/loomcycle_sqlmem
```

Requirements / notes:

- **The aux DSN must use password authentication.** The admin password is the
  key from which every per-scope role's password is derived
  (`HMAC(admin-password, role-name)`), so the runtime can authenticate as each
  scope role. A passwordless DSN (trust / peer / cert) is refused at startup.
- **`pg_hba.conf` must let the per-scope roles connect.** The runtime opens a
  dedicated connection authenticated as each scope's `LOGIN` roles
  (`sqlmem_r_…`, and `sqlmem_dr_…` for the Document tool's tables); the same
  host/auth rule that admits the admin role generally
  covers them (e.g. `host loomcycle_sqlmem all <runtime-cidr> scram-sha-256`).
  This is what makes the scope role the agent's `session_user` — the property
  the cross-scope isolation rests on.
- **Leave `PUBLIC`'s `CONNECT` on the aux database in place** (the default). The
  scope roles connect via it; the runtime does **not** grant `CONNECT` per scope
  (that would serialize concurrent first-touches on the shared `pg_database`
  row). The isolation boundary is the per-scope **schema** (`USAGE` is granted
  per scope, never to `PUBLIC`), not DB-level `CONNECT` — so on a *dedicated* aux
  DB, `PUBLIC CONNECT` is safe. (Revoking schema-level `PUBLIC` access, below, is
  still correct + recommended.) If a shared Postgres has revoked it, every SQL
  Memory and Document op fails with `permission denied for database`; the
  runtime logs this at boot and names the fix in the error. Run, as the database
  owner: `GRANT CONNECT ON DATABASE loomcycle_sqlmem TO PUBLIC;`
- **PostgreSQL 13+** (the runtime relies only on `LOGIN` roles, `ALTER ROLE …
  SET`, and per-role `search_path`/`statement_timeout` — all long-standing).
- Do **not** install `dblink` / `postgres_fdw` / `file_fdw` / untrusted
  procedural languages in the aux DB — the scope roles can't `CREATE EXTENSION`,
  but not installing them removes the surface entirely.
- **Durable-scope cleanup:** `run` scopes are dropped automatically at run
  completion (schema + role). Durable `agent`/`user` scopes persist (one schema +
  role each) — GC for abandoned durable scopes is a Phase 3 item; today an
  operator reclaims one by `DROP SCHEMA … CASCADE; DROP ROLE …` for the unused
  scope (its names are `sqlmem_s_…` / `sqlmem_r_…`, plus `sqlmem_d_…` /
  `sqlmem_dr_…` when it held documents).
- **Upgrading to the release with the document plane:** upgrade every replica
  together. A replica still on an older release writes documents into the
  agent's schema; once a newer replica has moved a scope, what such an old
  replica writes there is dropped, with a warning, the next time the scope is
  checked, and is not copied. A scope that holds documents needs two roles, so allow for twice
  the roles in any role-count limit.
- **Backups:** back up the aux database itself, with the main one and the
  cluster's roles; [`BACKUP.md`](BACKUP.md) has the commands. Dump it as a
  **superuser**: the scope roles own their tables, so `pg_dump` as the admin
  role fails with `permission denied for table …`. The runtime JSON snapshot
  includes SQL Memory too (see *Snapshot integration* below), but it is not a
  backup: it is built in memory under a 512 MB cap, and a restore does not write
  a scope whose own rows are in the way. On sqlite back up the whole sqlmem root
  (`<DataDir>/sqlmem/`, or `sqlmem_root`): each scope is a `<scope>.db` and a
  `<scope>.doc.db` (with their `-wal`/`-shm` sidecars), and the documents live
  only in the `.doc.db` files. A backup rule that matches `*.db` already covers
  both; one that lists files by name must add the `.doc.db` ones.

## Snapshot integration

`POST /v1/_snapshot` (and the connector / CLI) capture every **durable**
(`agent`/`user`) scope as a tier-tagged **logical dump** — the schema DDL plus
each table's data — into an optional `sqlmem` section of the envelope. Restore
replays it through the normal provisioned path, so a restored scope is identical
to one the runtime created itself. `run` scopes are never snapshotted.

- **Opt-in by configuration:** the section appears only when SQL Memory is
  enabled. A runtime without it produces a byte-identical pre-3e envelope.
- **Same-tier:** a dump is tier-specific (a postgres dump carries per-column
  cast types a sqlite scope can't replay). Restore into a **different** tier is
  **skipped** with a warning (mirrors the embedding snapshot's vector-support
  skip), and each of its scopes is counted and listed as not restored; restore into the **same** tier on any host works. A postgres dump's
  statements name the schema they were exported from; restore rewrites every
  SQL Memory schema name in them to the target's name for that scope, so a dump
  from another installation, or one taken before `migrate-names`, lands under
  the target's own names. Table data is not rewritten.
- **Whole or not at all, and not a repair:** a scope is restored only if each table
  of the snapshot is missing or empty, or already holds every row the snapshot has
  for it, and has the snapshot's columns. If not, nothing in the scope is changed,
  it counts in `sqlmem_scopes_skipped`, and `sqlmem_skipped` and a warning name the
  tables in the way. An error during the restore undoes the whole scope too, tables
  included, and it counts in `sqlmem_scopes_failed`. One case is left: a scope's own
  tables and its documents are two databases (two logins on Postgres), saved one
  after the other at the very end. A failure between the two is listed with the
  reason `partly_written`; restore the snapshot again to complete it. So a second restore of the same snapshot succeeds, and a restore into a
  scope in use does not bring lost rows or lost documents back. Restore into an
  empty deployment, or from a [backup](BACKUP.md).
- **Per-scope cap:** set `sqlmem_snapshot_max_scope_bytes` (off by default) and a
  scope whose serialized dump exceeds it is **excluded** from the snapshot and
  recorded in the section's `skipped_scopes` (capture and restore both warn) — so one
  runaway scope can't sink the whole capture or blow the 512 MB envelope cap.
  Snapshots are stored as a single row (`json_content`), so the whole envelope is
  materialized in memory regardless; this cap bounds *which* scopes are included,
  not the per-section memory peak (true bounded-memory snapshots would need a
  snapshot-to-file storage model — deferred).
- **Time limits:** a capture reads one scope for at most 2 minutes; a scope that
  takes longer is left out and named, like one over the cap. A restore spends at
  most 30 minutes on one scope and 2 hours on all of them; what is not done by then
  is listed as failed, and a second restore goes on from there. On Postgres these
  limits replace the scope role's statement timeout for every statement of the
  capture and the restore.
- **Only an export's own statements are replayed:** each schema statement of a
  snapshot must be one single statement of a form the capture writes, or the scope
  fails and nothing in it is changed. On Postgres they run as the scope's own role.
- **Postgres identity registry:** because a scope's postgres schema name is a
  one-way hash of `(tenant, scope, scope_id)`, the runtime records that mapping
  in a small `sqlmem_meta.scope_registry` table (created automatically) so a
  capture can name the scope it restores into. sqlite recovers identity from its
  file-path layout — no registry needed.
- **Fidelity (postgres):** tables (columns/`DEFAULT`/`NOT NULL`/stored-generated),
  enum types, owned sequences (serial round-trips — counter restored via
  `setval`), PK/UNIQUE/CHECK/exclusion + standalone indexes, and foreign keys
  (applied after data). **Not carried:** views, materialized views, triggers,
  functions, rules, row security policies, other user-defined types (domains,
  composite, range), table inheritance, `GENERATED AS IDENTITY` (restored as a plain
  column; values preserved) and custom sequence parameters. The capture counts these
  per scope (all but the sequence parameters) and warns, the snapshot records them
  in the scope's `left_out`, and each restore of the scope warns again. A table that
  needs one of them, such as a column of a domain type, makes the scope's restore
  fail. A **partitioned table** comes back as one plain table of the same name with
  all the rows; its partitions do not come back as tables of their own. Snapshots
  from before this rule hold the rows of a partitioned table twice, once in the
  parent and once in the partition, and still restore them so.
- **Fidelity (sqlite):** the verbatim `sqlite_master` DDL + data. Binary BLOBs, text
  that is not valid UTF-8 and infinite numbers are tagged and come back exactly;
  integers keep full precision and storage class; generated columns are computed
  again. An older loomcycle cannot restore a scope that holds such text or numbers.
  The index of a contentless FTS5 table (`content=''`) has no text to rebuild it
  from: the table comes back empty, and the capture and the restore warn.

For consistency across sections, **pause the runtime** (`POST /v1/runtime/pause`)
before capturing — a scope written between the section reads is otherwise
captured at the read instant.

## Read-only shared schemas (postgres tier)

Agents are otherwise fully isolated — each reads only its own scope. To share
**operator-curated reference data** (lookup/taxonomy/config tables) across every
agent, the operator loads it into a dedicated schema, grants `SELECT`, and lists
it in `sqlmem_shared_schemas`. The runtime bakes that schema onto every scope
role's `search_path`, so an agent can `SELECT` / `JOIN` it — but **cannot write
it** (read-only is engine-enforced). This generalizes the `sqlmem_ext` pattern
(which exposes the pgvector type the same way).

One-time provisioning, as the admin in the aux DB (use any non-`sqlmem_`,
non-`pg_` schema name — the `sqlmem_*` namespace is reserved for the runtime):

```sql
CREATE SCHEMA refdata;
CREATE TABLE refdata.countries (code text PRIMARY KEY, name text);
INSERT INTO refdata.countries VALUES ('US','United States'), ('UA','Ukraine');
GRANT USAGE  ON SCHEMA refdata TO PUBLIC;                              -- reach the schema
GRANT SELECT ON ALL TABLES IN SCHEMA refdata TO PUBLIC;               -- read existing tables
ALTER DEFAULT PRIVILEGES IN SCHEMA refdata GRANT SELECT ON TABLES TO PUBLIC;  -- and future ones
```
```yaml
# loomcycle.yaml — bake it onto every scope role's search_path
storage:
  sqlmem_shared_schemas: [refdata]
```

An agent: `SELECT o.id, c.name FROM orders o JOIN countries c ON c.code = o.country`
(unqualified `countries` resolves via `search_path`; `orders` is the scope's
own). `INSERT INTO countries …` → `permission denied`.

- **Read-only is engine-enforced.** The scope role holds only `SELECT` (no
  `INSERT`/`UPDATE`/`DELETE`, no `CREATE` on the schema), so postgres denies every
  write + `DROP` — the same hard guarantee as scope isolation. **Grant `SELECT`
  only**; granting more is operator error (the runtime grants nothing here).
- **Isolation preserved.** A scope gains read access to *only* the listed shared
  schema(s) — never another scope's. The shared read does not widen cross-scope
  or cross-tenant isolation.
- **Global / cross-tenant.** A shared schema is visible to **every tenant's**
  scopes. Put only non-sensitive, non-tenant-specific reference data there.
- **Shadowing = scope wins.** A scope's own table of the same name shadows the
  shared one for unqualified refs (and `CREATE TABLE` always lands in the scope
  schema); qualify (`refdata.countries`) to force the shared one.
- **Resilient config.** An invalid, missing, or reserved name is skipped with a
  boot warning — never fatal. Reserved = `sqlmem_*` / `pg_*` / `information_schema`
  / `public` (the runtime's own namespaces, plus `public` — on PG ≤14 it ships
  `CREATE`-to-PUBLIC, so exposing it could make a *writable* cross-tenant surface;
  use a dedicated schema like `refdata`). The feature is **postgres-only**; on the
  sqlite tier the setting is ignored.

## Off a run: the SQL Memory routes and `client.sql` (RFC HN)

An application can read and write SQL Memory without starting a run, as the
person whose token it holds. Four routes serve it:

```
POST /v1/_memory/sql/{scope}/query   {statement, args?}                     → {columns, rows, truncated}
POST /v1/_memory/sql/{scope}/exec    {statement, args?}                     → {rows_affected}
POST /v1/_memory/sql/{scope}/batch   {statements:[{statement, args?}], read_only?}
                                                                            → {results:[…]}
GET  /v1/_memory/sql/{scope}/schema                                         → {tables:[…]}
```

- `{scope}` is `user` (the token's own subject) or `tenant` (shared by the
  token's tenant). Nothing on the wire names a tenant or a subject; any other
  scope is refused with 404 `invalid_request`.
- The same validator, row and byte caps, timeout, quota, document-table guard
  and audit apply as for the `Memory` tool's `sql_query` and `sql_exec`.
- `query` returns rows as arrays, in the order of `columns`.
- `batch` runs every statement in **one transaction** on one connection, and
  rolls the whole batch back on the first failure; the error names that
  statement's index. At most `storage.sqlmem_batch_max_statements` statements
  (default 50). Each result is `{rows_affected}` or, for a read,
  `{columns, rows, truncated}`, in order. `read_only: true` runs the batch in a
  read-only transaction and refuses any write in it: a consistent read of
  several queries.
- `schema` lists the scope's tables with their columns
  (`{name, type, nullable, primary_key}`) and indexes (`{name, unique,
  columns}`). It never creates the scope, so an application can check at start
  whether the operator has created its tables.
- Bind values with `args` (`$1, $2, …` on PostgreSQL, `?` on SQLite). Never
  build a value into `statement`.

### Values

The routes map each value by its column type, so every client sees the same
JSON:

| Column type | JSON |
|---|---|
| `bigint` / `int8`, `numeric` | string (`"9007199254740993"`, `"12.50"`), so no digit is lost in JavaScript; `count(*)` is a `bigint`, so it comes back as `"1"` |
| other integers, floats, booleans, text | as they are |
| `timestamptz` | ISO-8601 in UTC |
| `timestamp` | ISO-8601 without a zone |
| `date` | `YYYY-MM-DD` |
| `json`, `jsonb` | parsed JSON |
| `bytea`, `blob` | base64 |

On SQLite an `INTEGER` column or expression stays a JSON number. The `Memory`
tool's results (in a run and over MCP) are not mapped and are unchanged.

### Permissions

Each route asks the access-control rules (the `sqlmem` type) about the scope in
the path: `query` and `schema` need `read`, `exec` needs `write`, and a `batch`
needs `write` unless it is `read_only`.

Changing a scope's tables is a permission of its own, **`define`**, apart from
changing its rows. A statement that starts with `CREATE`, `ALTER` or `DROP`
needs it, and on PostgreSQL so does a `SELECT … INTO`, which creates a table.
The baselines:

| Who | `read` / `write` | `define` |
|---|---|---|
| admin, tenant operator | every scope | every scope |
| member | `agent`, `user`, `tenant` | `agent`, `user` |
| isolated user | `agent`, `user` | `agent`, `user` |

So a tenant's tables are the operator's to create, and a member can change their
rows but cannot drop them. A group or rule list that allows `define` on
`sqlmem:tenant` grants it. `define` is enforced on these routes and on the MCP
`memory` tool always. In runs it is enforced only with
`LOOMCYCLE_SQLMEM_DEFINE_IN_RUNS=1` (off by default for one release), because
today a member can start a run of an agent that creates tenant tables.

The `Memory` tool over MCP (`/v1/_mcp`) now applies the caller's rules per scope
as well: a member denied `read sqlmem:tenant` gets no tenant SQL there either.

### Application tokens

A token issued to an OAuth client (an application acting for a person) gets **no
SQL** over these routes until the client lists the scopes it may reach:

```jsonc
// the client's restrictions (ClientDef)
{"restrictions": {"sql_scopes": ["tenant"]}}
```

The person's own rules still apply on top: the client caps what the person may
do, it never widens it. A personal token, a Web UI session or an operator token
is not affected; on those an absent list means no cap. A client confined to the
run plane (`restrictions.agents`) gets `restricted_token` on these routes.

### Errors

A refusal from the SQL handler is `{"error": {"code", "message", "sqlstate"?,
"statement_index"?}}`:

| `code` | Status | When |
|---|---|---|
| `invalid_request` | 400 / 404 | a malformed body (400); a scope the routes do not serve (404) |
| `invalid_statement` | 400 | the validator refuses the statement |
| `scope_denied` | 403 | the rules or the client's `sql_scopes` refuse the scope |
| `define_denied` | 403 | `CREATE` / `ALTER` / `DROP` without `define` |
| `read_only` | 403 | a write to a read-only scope, or in a `read_only` batch |
| `quota_exceeded` | 413 | the scope's byte quota |
| `sql_error` | 409 / 422 | the database refused it; `sqlstate` is set. `23505` (unique violation) is 409, anything else 422. A SQLite constraint failure carries the PostgreSQL code too |
| `sqlmem_disabled` | 503 | SQL Memory is off |
| `timeout` | 504 | the statement or batch timeout |

A refusal before the handler (authentication, the route's access check
`acl_denied`, `insufficient_scope`, `restricted_token`) keeps the flat body every
other route uses. So does a writing `batch`'s `write` check, which the handler
asks because the route only asks `read`: its refusal is the same flat
`acl_denied` (or `acl_unavailable`, 503) that `exec` gets at the route. The `Memory` tool's SQL errors over MCP carry the same `code`
and `sqlstate` as fields of the structured error.

### From TypeScript

`@loomcycle/client` wraps the routes as `client.sql`:

```ts
const { rows } = await client.sql.query<{ id: string; name: string }>({
  scope: "tenant",
  statement: "SELECT id, name FROM registry WHERE status = $1 ORDER BY name",
  args: ["active"],
});

await client.sql.batch({
  scope: "tenant",
  statements: [
    { statement: "UPDATE registry SET status = $1 WHERE id = $2", args: ["closed", id] },
    { statement: "INSERT INTO registry_history (registry_id, change) VALUES ($1, $2)", args: [id, "closed"] },
  ],
});

const { tables } = await client.sql.schema({ scope: "tenant" });
```

Rows come back as objects keyed by column name; pass `rows: "arrays"` for the
wire shape. A refusal throws `LoomcycleSqlError` with `code`, `sqlstate` and
`statementIndex`; it is retryable only for SQLSTATE `40001` and `40P01`.

### Setting it up for an application

1. As the tenant operator, create the tables (`exec`, or a `batch` of
   `CREATE TABLE` statements, on the `tenant` scope).
2. On the application's OAuth client, set `restrictions.sql_scopes: [tenant]`.
3. In the application, call `client.sql.schema({scope: "tenant"})` at start to
   report a missing table instead of failing on the first query.

## Audit

Every op emits an `audit` event (actor tenant/subject, agent, run, scope, op,
rows, duration, error) plus — in `full` mode — the **redacted** statement text
(the F32 secret redactor scrubs it); `metadata` mode omits the statement for
sensitive deployments. Auditing is best-effort and never blocks the op.

An SQL event also records `sql_transport`, the way the statement arrived
(`run`, `mcp`, `http`; a gRPC-originated call records `grpc`), and, for an
application's token, its OAuth client in `auth_client`. A call off a run
records no run id.
