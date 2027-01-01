# 9m. Retention — what is deleted with age (`retention:`)

[All configuration pages](../CONFIGURATION.md)

Why a yaml block and not environment variables: retention is policy that is the same on every replica of a deployment, and a block can be reviewed, layered and carried by a preset. Ages are durations (`30d`, `12h`, `1d12h`), not milliseconds; a bare number is refused because nothing says which unit it meant.

```yaml
retention:
  enabled: true                 # starts the sweeper; default false
  interval: 24h                 # how often the sweeper runs; default 1h
  export_dir: /data/retention-exports
  chats:
    mode: export+prune
    max_age: 90d
  defs:
    mode: prune
    max_age: 30d
    keep_last_n: 5
  usage_detail:
    max_age: 30d
```

The `retention:` block is read at start: a config reload reports it as `restart_required` and changes no running sweeper. `GET /v1/_retention` (and the retention entry of `GET /v1/config`) describe the sweeper as it runs, and the report carries `"pending_restart": true` while the yaml asks for something else. The one exception is `retention.trace.max_age`, which the trace index reads at each write, so a reload applies it to the turns indexed from then on.

`retention.enabled: true` starts the retention sweeper; a family's `mode` says what it deletes. Neither does anything alone: a mode with `enabled` not true deletes nothing (the load says so in an advisory), and `enabled` with every family off runs a sweeper with nothing to do.

Each family's `mode` is `off` (the default), `prune` or `export+prune`; any other value stops the load. `export+prune` writes what it is about to delete under `export_dir` and then deletes it. That holds for `defs` (each version as JSON), `chats` (each session with its runs, events, evaluations, questions to the user and the queued memory deleted with it; chats of `internal:` agents and sessions marked no-trace are deleted without a copy), `mem` (each facet of the retired agent's memory) and `empty_dossier` (the dossier's record). The `mem` and `empty_dossier` copies are files named `agents/<day>/<kind>/<tenant>__<name>__<hash>.json`: in the tenant and the name, `/`, `\`, `:` and control characters are written as `_`, and the hash (12 hex characters, of the real tenant and name) keeps apart two names that then read the same. To find the files of one agent use `acme__support__*.json`, which does not match an agent `support_b`. A tenant and name too long for a file name (255 bytes in all) are shortened before the hash. The pattern also matches an agent whose name starts with `support__`, and it finds nothing when the shortening cut into the agent's name: look for such a file by the start of its tenant (`acme__*.json`). For `empty_dossier` the name is `<scope>__<scope id>`. One of those four in that mode with no `export_dir` deletes nothing. `mem_content` has no export: its mode is `off` or `prune`, and `export+prune` stops the load, because it would delete and write no copy. A family whose mode deletes must set `max_age`, or the load stops: with no minimum age the first sweep deletes everything eligible (every finished unpinned chat, for `chats`), so that has to be written as an explicit `max_age: 0s`.

| Key | Default | Effect |
|---|---|---|
| `retention.enabled` | `false` | Starts the retention sweeper. |
| `retention.interval` | `1h` | How often the retention sweeper runs. |
| `retention.max_pass_duration` | `10m` | How long one pass goes on deleting aged chats. It works in batches of 500 until none is left or the time is up; the rest waits for the next pass. At least `1s`. |
| `retention.export_dir` | none | Where `export+prune` writes what `defs`, `chats`, `mem` and `empty_dossier` delete. |
| `retention.defs.mode` | `off` | Prunes old versions of substrate definitions. |
| `retention.defs.max_age` | required when the mode deletes | Only versions older than this are eligible; `0s` = any age. |
| `retention.defs.keep_last_n` | `5` | Versions kept per (tenant, name) regardless; `0` keeps none. |
| `retention.chats.mode` | `off` | Deletes aged sessions with their runs and events, the evaluations of those runs, the questions they asked with the answers, and the memory queued from them; pinned sessions are exempt. An agent version's evaluation totals lose the deleted scores. Memory queued for the chat's own user and not yet consolidated stays. Chats of `internal:` agents are deleted after 3 days whenever this family is on. Nothing is inherited from the removed usage archiver. |
| `retention.chats.max_age` | required when the mode deletes | A session whose runs all finished longer ago than this is eligible; `0s` = every finished unpinned session. |
| `retention.mem.mode` | `off` | Reclaims the memory of fully retired agents. |
| `retention.mem.max_age` | required when the mode deletes | Only agents whose last definition change is older than this. |
| `retention.mem_content.mode` | `off` | Prunes superseded memory content from live scopes (evidential content is exempt). `off` or `prune` only: this family has no export. |
| `retention.mem_content.max_age` | required when the mode deletes | Only content retired longer ago than this. |
| `retention.empty_dossier.mode` | `off` | Deletes subject documents left with no facts and no references. Off by default: one user's erasure could otherwise delete a record others see. |
| `retention.empty_dossier.max_age` | required when the mode deletes | Only dossiers untouched longer than this. |
| `retention.usage_detail.max_age` | `30d` | Per-call usage rows older than this are rolled up and deleted, in batches of 5000 so a large backlog is worked off over several passes; totals are kept. This rollup always runs and has no mode. |
| `retention.trace.max_age` | `30d` | How long an indexed conversation turn stays searchable (the trace index itself is `LOOMCYCLE_MEMORY_TRACE_INDEX`). |

Chats are kept for good while `retention.chats.mode` is off, and the `events` table holds every step of each. When it passes about 50 million rows, the log carries a warning at start and once a day (`the events table is very large`), on every replica and whether or not `retention.enabled` is set. The count is an estimate: on Postgres the planner's own, on SQLite the span of the row numbers.

On Postgres, the upgrade that adds the index of running runs (migration 0200, for the sweep that ends runs whose process died) holds back writes to `runs` while it builds the index. On a large `runs` table, run `CREATE INDEX CONCURRENTLY IF NOT EXISTS runs_running ON runs (started_at) WHERE status = 'running';` before upgrading and the migration does nothing. If that command fails or is cancelled it leaves an invalid index, which the migration's `IF NOT EXISTS` accepts: drop it (`DROP INDEX runs_running;`) and run the command again before upgrading.

The audit stream's retention is separate and stays in the environment (`LOOMCYCLE_AUDIT_RETENTION_DAYS`), with the rest of the audit posture.

## Deleted documents (`storage.deleted_retention_days`)

A caller's `delete_document` or `delete_chunk` keeps the rows, marked deleted, so `restore_document` can bring them back (RFC HW; see DOCUMENTS.md, "Deleting and restoring"). The deleted sweeper removes them for good once the window has passed:

```yaml
storage:
  deleted_retention_days: 30   # 1 to 365; unset means 30
```

- The window is in days, from 1 to 365. Unset means 30. Zero, a negative number or a value above 365 stops the load. Zero does not mean "keep forever" or "remove at once": keeping forever is what the window prevents, and an immediate removal is the operator's `delete_document` with `purge: true`.
- The same window applies to Memory: a `set` over a value or a `delete`, through the Memory tool or the Memory routes, keeps the value it replaced as the key's one previous value, which Memory `restore` swaps back. A previous value also ends with the key's own TTL. Previous values count against the scope's Memory quota until they are removed.
- The sweeper runs whenever there is a store, whether or not `retention.enabled` is set: it removes only what a caller already deleted or overwrote. Documents are swept when SQL Memory and the Document tool are on. It runs every `retention.interval` (default 1h), on one replica of a cluster at a time, and removes at most 500 documents, chunk subtrees and previous values per pass.
- A pass also stops after 5 minutes. A pass that stops on either bound with scopes left logs a warning with their number (none when only previous values remain), and the next pass starts where it stopped, so every scope is reached in turn. The position is stored, so a restart goes on from it, and the replicas of a cluster make one round together. If that warning repeats, a round takes several passes, and some scopes wait that much longer than the window.
- A document restored, or deleted again, after the sweep listed it is left alone: the sweep reads each one again inside the transaction that removes it.
- The deleted rows count against the scope's SQL Memory quota until they are removed.

Restoring from a run needs the agent field `restore_scopes`: the scopes (`agent`, `user`, `tenant`) in which its runs may call Document `restore_document` and Memory `restore`. Unset or `["-*"]` grants none; an unknown value stops the load and AgentDef create/fork. A sub-agent holds only the scopes both it and its parent run hold. An in-run author cannot grant a scope it does not hold, and a team's own agents are held to the same rule. Not per-run overridable; not part of `content_sha256`. A run holding `Document` in `read` or `no_delete` mode, or `Memory` in `no_delete` mode (`tool_modes`), is refused that tool's restore whatever its `restore_scopes`. Off-run, the scope's owner, the tenant's operator and the admin restore without it.

## Document sync guard (`storage.sync_max_change_percent`)

A document sync with a git source (RFC IC; see DOCUMENTS.md, "Sync with a git repository") that already has a base, and would change more than this share of a document's parts, or of a folder binding's documents, writes nothing and fails with `mass_change`. The caller runs it anyway with `allow_mass_change: true`, after `diff_remote` has shown what it would do.

```yaml
storage:
  sync_max_change_percent: 30   # 1 to 100; unset means 30
```

- A percent from 1 to 100; unset means 30. Zero, a negative number or a value above 100 stops the load. 100 turns the guard off.
- The limit is never below three parts (or three documents), so a small document can still take a few edits.
- A first sync (no base yet) is not guarded: it takes the side being read by design.

## Document releases (`storage.document_releases`)

Document `take_release` records a set of documents as a named, immutable release (RFC IB; see the Document help for `take_release`). A release is the caller's record and is never pruned on its own, so these limits are what stops a scope filling with them: past one, a take is refused and nothing is written.

```yaml
storage:
  document_releases:
    max_documents: 1000      # documents one release records
    max_bytes: 268435456     # bytes one release records (256 MiB), before bodies and images are shared
    max_per_root: 100        # releases kept under one root path of a scope
```

- Unset means the value shown. Zero or a negative value stops the load.
- `max_bytes` counts the rows, bodies, images and statements one release records. Bodies and images are stored once per scope however many releases hold them, so the space a second release of an unchanged set takes is its rows alone. Release bytes count against the scope's SQL Memory quota.

Taking or deleting a release from a run needs the agent field `release_scopes`: the scopes (`agent`, `user`, `tenant`) in which its runs may call Document `take_release` and `delete_release`. The scope's write grant is not enough. Unset or `["-*"]` grants none; an unknown value stops the load and AgentDef create/fork. A sub-agent holds only the scopes both it and its parent run hold. An in-run author cannot grant a scope it does not hold, and a team's own agents are held to the same rule. Not per-run overridable; not part of `content_sha256`. A run holding `Document` in `read` mode is refused both, and in `no_delete` mode is refused `delete_release`. Off-run, a caller who may read every document of the set and write at its root path takes a release; the scope's owner, the tenant's operator and the admin delete one.
