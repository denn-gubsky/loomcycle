---
name: Memory/sql_exec
description: "Memory op=sql_exec — run ONE DDL/DML statement (CREATE, DROP, ALTER, INSERT, UPDATE, DELETE, REPLACE) against this scope's SQL database."
---
`sql_exec` changes your per-scope SQL database: create a table, insert,
update or delete rows. One statement per call; each call commits on its own
unless you opened a transaction with `sql_begin`. SQL needs its own grant,
**`sql_scopes`**. Pass values through `args` and placeholders — never paste
user text into the statement. The placeholder form depends on the tier: `?` on
SQLite, `$1, $2, …` on PostgreSQL, where `?` is a syntax error. If a `?`
statement fails with a syntax error near `,` or `)`, switch to `$1, $2, …`.

## Arguments

- `scope` (required) — `agent`, `user`, `tenant`, or `run` (a scratch
  database dropped when the run ends). Each scope is a different database; a
  table created in `run` is not visible in `user`.
- `statement` (required) — ONE statement starting with `CREATE`, `DROP`,
  `ALTER`, `INSERT`, `UPDATE`, `DELETE`, `REPLACE` or `WITH` (a CTE ending in
  a write). `SELECT`, `ATTACH`, `PRAGMA`, `VACUUM`, `load_extension`,
  `BEGIN`/`COMMIT`/`SAVEPOINT` and multiple statements are refused.
- `args` — positional values for the placeholders (`?` on SQLite, `$1`, `$2`, …
  on PostgreSQL), in order. `{"$embed": "text"}`
  stores that text's embedding (PostgreSQL tier with pgvector only).
- `timeout_ms` — accepted but ignored.

## Returns

`{rows_affected, last_insert_id}`. `last_insert_id` is filled on the SQLite
tier only; on PostgreSQL it is 0.

## Errors

- `sql_exec: document_tables_reserved: ...` — the statement names a table the
  Document tool keeps in the same database (`documents`, `chunks`,
  `chunk_edges`, `chunk_edge_evidence`, `chunk_tags`, …), for reading or for
  writing; or, on PostgreSQL, it creates a function or calls one that runs a
  query given as text. Use the Document tool's ops for documents, chunks and
  statements, and give your own tables and columns other names. If it names a
  view, trigger, virtual table or function of this scope, drop that object
  first.
- `sql_exec: document_tables_reserved: "sqlite_master" reads the database
  file beneath its tables ...` — the statement names the schema catalog
  (`sqlite_master` / `sqlite_schema`), the file's pages (`sqlite_dbpage`,
  `dbstat`), the `sqlite_stat*` tables or a `pragma_*` function, in any quoting,
  even inside a string. There is no catalog to list your tables from: keep
  track of the tables you create, for example in a table of your own.
- `Memory tool: this agent has no sql_scopes configured ...` / `sql scope ...
  not in this agent's sql_scopes` — not granted; retrying is pointless.
- `sql_exec: CREATE, ALTER and DROP in the tenant scope need the define
  permission ...` — the caller may change the scope's data but not its tables
  (a member on the tenant scope, by default). Insert, update and delete rows
  only, or ask an operator to create or change the table.
- `SQL Memory is not enabled on this server ...`.
- `sql_exec: sql_exec only runs DDL/DML (...); "select" is not allowed` — use
  `sql_query` to read.
- `sql_exec: explicit transactions are not supported ...` — do not send
  `BEGIN`; use `sql_begin` / `sql_commit` instead.
- `sql_exec: sqlmem: scope is at its quota (...) — delete rows or drop tables
  before writing`.
- Database errors (duplicate key, no such column, …) come back wrapped as
  `sql_exec: ...`; fix the statement.

## Examples

Create a table once:

```json
{"op": "sql_exec", "scope": "user", "statement": "CREATE TABLE IF NOT EXISTS tasks (id INTEGER PRIMARY KEY, title TEXT NOT NULL, priority INTEGER DEFAULT 0, done INTEGER DEFAULT 0)"}
```

```json result
{"rows_affected": 0, "last_insert_id": 0}
```

Insert a row with bound values (SQLite tier):

```json
{"op": "sql_exec", "scope": "user", "statement": "INSERT INTO tasks (title, priority) VALUES (?, ?)", "args": ["Renew passport", 3]}
```

```json result
{"rows_affected": 1, "last_insert_id": 7}
```

The same on the PostgreSQL tier (numbered placeholders; `RETURNING` instead of
`last_insert_id`):

```json
{"op": "sql_exec", "scope": "user", "statement": "INSERT INTO tasks (title, priority) VALUES ($1, $2)", "args": ["Renew passport", 3]}
```

Scratch table for this run only:

```json
{"op": "sql_exec", "scope": "run", "statement": "CREATE TABLE findings (id INTEGER PRIMARY KEY, source TEXT, note TEXT)"}
```
