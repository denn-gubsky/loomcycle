# Backup and restore

How to back up a loomcycle deployment, how to put it back on an empty machine, and how to go back after an upgrade that went wrong.

Three rules cover most of it:

1. **A backup has four parts:** the databases, the files on disk, the config, and the secrets file. Miss one and the restore is not complete.
2. **On Postgres, dump as the superuser.** The role the runtime uses cannot read the Documents database.
3. **A runtime snapshot is not a backup.** See [Snapshots](#snapshots-are-not-the-backup).

Contents: [What to back up](#what-to-back-up) · [Personal profile](#personal-profile-sqlite) · [Server profile](#server-profile-postgres-in-compose) · [Other deployments](#other-deployments) · [Upgrading and going back](#upgrading-and-going-back) · [Snapshots](#snapshots-are-not-the-backup) · [Checklist](#checklist-and-schedule) · [What was tested](#what-was-tested)

## What to back up

`<data>` is `LOOMCYCLE_DATA_DIR` (default `./data`).

| State | SQLite | Postgres | If it is missing after a restore |
|---|---|---|---|
| **Main store**: chats, runs, definitions, memory, document text, users, tokens, stored credentials, audit chain, uploaded fonts, pictures and video pinned to surfaces, saved snapshots | `<data>/loomcycle.db`, with its `-wal` and `-shm` files | The database in `LOOMCYCLE_PG_DSN` | Everything is gone |
| **SQL Memory and Documents**: agents' own tables, and the structure of every document | `<data>/sqlmem/` (or `storage.sqlmem_root`), two files for each scope: `<scope>.db` and `<scope>.doc.db` | The database in `LOOMCYCLE_SQLMEM_PG_DSN` | No document can be opened |
| **Database roles**: one or two login roles for each SQL Memory scope, which own its tables | none | The Postgres cluster itself, in no database dump | Documents and SQL Memory answer `must be owner of table` or `permission denied` |
| **Runtime-made volumes**: `VolumeDef` volumes, run and chat inboxes, files that tools returned, generated pictures and sound | The directory of the volume with `dynamic_root: true` | the same | The volumes are still listed and their files are gone |
| **Your own volumes** | Every other `path` under `volumes:` | the same | As for any directory of yours |
| **Workspace templates** | `<data>/workspace-templates/` | the same | Saved templates cannot be used |
| **Workspaces** | `<data>/workspaces/` with `workspace.mode: local`; with remote workers, `LOOMCYCLE_WORKSPACE_ROOT` on each worker's machine | the same | Durable workspaces lose their files |
| **Files some settings write** | The audit file (`LOOMCYCLE_AUDIT_LOG_PATH`), retention exports (`retention.export_dir`) | the same | The copies are gone; the store keeps its own audit chain |
| **Config** | Your yaml files, the compose file, the non-secret environment file | the same | You write them again |
| **Secrets file** | `LOOMCYCLE_SECRET_KEY`, the tokens, the connection strings, the provider keys | the same | See below |

`<data>/conversion-spool/` and `<data>/webui/` are working copies. The runtime makes them again.

Two things live outside loomcycle and need a backup of their own: the state of a chat bridge (its own data volume), and copies of traces or logs you sent elsewhere.

### The secret key

`LOOMCYCLE_SECRET_KEY` is not in the database, and nothing can compute it from a backup. With the database restored and a different key:

- stored credentials and Crypto keys cannot be opened;
- operator tokens minted under the old key are refused;
- `loomcycle audit verify` reports the chain as broken;
- passwords and authenticator codes of a password gate do not verify.

Documents, chats and memory still read, because they are not encrypted with it.

Keep the secrets file in a password manager or a secrets store, **not beside the dumps**: a dump and its key together open everything. If `LOOMCYCLE_SECRET_KEY_PREVIOUS` or the older `LOOMCYCLE_OPERATOR_TOKEN_PEPPER` is set, keep that value too.

### One moment for all parts

A document is split: its structure is in SQL Memory, its text is in the main store. Two dumps taken while people write can disagree. A document can then come back with an empty piece. The hourly clean-up also deletes text whose piece is missing from the structure. So the steps here **stop the runtime** for the length of the backup.

If you cannot stop it, dump SQL Memory first, then the main store, then the files. That order loses the least, and it is not tested under load. `loomcycle pause` is not enough: it parks runs, and people and API clients can still write.

## Personal profile (SQLite)

The commands assume the layout [`loomcycle init`](configuration/start-personal.md) makes: config in `~/.config/loomcycle`, and `LOOMCYCLE_DATA_DIR` set to an absolute path. If you never set it, the data is in `data/` under the directory you start `loomcycle` in. Use that path instead.

### Back up

Stop loomcycle first. Then:

```sh
umask 077
b="$HOME/loomcycle-backups/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$b"
tar -czpf "$b/data.tar.gz" -C "$LOOMCYCLE_DATA_DIR" .
cp -R "$HOME/.config/loomcycle" "$b/config"
```

Start loomcycle again.

- `config` holds `auth.env`, your secrets file. Move it to your password manager, or keep the whole backup on an encrypted disk.
- Directories you named under `volumes:` are not in this archive. Back them up as you do your other files.
- Do not copy `loomcycle.db` alone while loomcycle runs. The latest writes are in `loomcycle.db-wal`, and the copy misses them.

### Restore

Install the **same loomcycle version** that made the backup. Set `LOOMCYCLE_DATA_DIR`, and set `b` to the backup's directory. The data directory and `~/.config/loomcycle` must not exist yet: move old ones aside.

```sh
mkdir -p "$LOOMCYCLE_DATA_DIR" "$HOME/.config"
chmod 700 "$LOOMCYCLE_DATA_DIR"
tar -xzpf "$b/data.tar.gz" -C "$LOOMCYCLE_DATA_DIR"
cp -R "$b/config" "$HOME/.config/loomcycle"
find "$LOOMCYCLE_DATA_DIR" -name '*.db' -exec sqlite3 {} 'PRAGMA integrity_check' \;
loomcycle doctor
```

`sqlite3` prints `ok` once for each database file. `loomcycle doctor` must end with `0 failures`. Then start `loomcycle` and open a document and a chat you know.

## Server profile (Postgres in compose)

For [`examples/profiles/server/`](../examples/profiles/server/). Its `postgres-init.sh` makes a role `loomcycle` that is not a superuser. Each SQL Memory scope then gets its own login roles, and those roles own the tables. This is what keeps one scope's agent out of another's data, and it has two effects on a backup:

- **`pg_dump -U loomcycle loomcycle_sqlmem` fails** with `permission denied for table …`, exit status 1, and an empty file. The same command on the main database works, so a nightly job can look half healthy. Use `-U postgres`.
- **The scope roles are not in a database dump.** Save them with `pg_dumpall --roles-only`, also as `postgres`.

### Back up

Save this as `backup.sh` in the deployment's directory and run it there with `sh ./backup.sh`. It stops the runtime while it works and starts it again at the end, also after an error. It uses `sudo` for one step, because `data` and `dynamic` belong to the container's user.

```sh
#!/bin/sh
# Backs up the server profile. Run it in the deployment's directory.
set -eu
umask 077
dc() { docker compose --env-file env.local "$@"; }

b="backups/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$b"

trap 'dc start loomcycle' EXIT
dc stop loomcycle

dc exec -T postgres pg_dumpall -U postgres --roles-only      > "$b/roles.sql"
dc exec -T postgres pg_dump -U postgres -Fc loomcycle        > "$b/loomcycle.dump"
dc exec -T postgres pg_dump -U postgres -Fc loomcycle_sqlmem > "$b/loomcycle_sqlmem.dump"
sudo tar -czpf - data dynamic > "$b/files.tar.gz"
tar -czf "$b/config.tar.gz" docker-compose.yaml postgres-init.sh env.insecure config

# A dump that cannot be listed is not a backup.
dc exec -T postgres pg_restore --list < "$b/loomcycle.dump"        > /dev/null
dc exec -T postgres pg_restore --list < "$b/loomcycle_sqlmem.dump" > /dev/null
echo "backup complete: $b"
```

A backup without the last line, `backup complete`, is not one. In a scheduled job, check the exit status.

- `env.local` is left out on purpose. Keep a copy in your secrets store. It names the release too (`LOOMCYCLE_VERSION`), and a restore needs that release.
- `roles.sql` holds password hashes, and the dumps hold every chat. Keep the directory private.
- Volumes you mounted yourself (a `./work`, for example) are not in `files.tar.gz`. Add them to the `tar` line.
- Copy the backup to another machine. This one is on the disk it protects.
- With more than one replica, stop all of them, not only this one.

### Restore into an empty deployment

You need an empty directory, the backup, and your copy of `env.local`. Keep the **same `LOOMCYCLE_SECRET_KEY`, the same database passwords and the same `LOOMCYCLE_VERSION`**.

**1. Files and config.** In the new directory, with `b` set to the absolute path of the backup:

```sh
tar -xzf "$b/config.tar.gz"
sudo tar -xzpf "$b/files.tar.gz"
```

Put `env.local` beside them and `chmod 600` it. There must be no `pgdata` directory yet.

**2. Postgres, alone.** It makes the runtime's role and two empty databases on this first start.

```sh
dc() { docker compose --env-file env.local "$@"; }
dc up -d postgres
until dc exec -T postgres pg_isready -q -h 127.0.0.1 -U postgres; do sleep 1; done
```

**3. Roles, before the databases.** Two errors are expected: `role "loomcycle" already exists` and `role "postgres" already exists`. Any other error is not.

```sh
dc exec -T postgres psql -q -U postgres -d postgres < "$b/roles.sql"
```

**4. Both databases.** Each command replaces the empty database with the one in the dump. It must print nothing and return 0.

```sh
dc exec -T postgres pg_restore -U postgres -d postgres --clean --if-exists --create --exit-on-error < "$b/loomcycle.dump"
dc exec -T postgres pg_restore -U postgres -d postgres --clean --if-exists --create --exit-on-error < "$b/loomcycle_sqlmem.dump"
```

**5. Start, and check.**

```sh
dc up -d
dc exec -T loomcycle /usr/local/bin/loomcycle doctor
dc exec -T loomcycle /usr/local/bin/loomcycle migrate status
dc exec -T loomcycle /usr/local/bin/loomcycle audit verify --all
```

`doctor` ends with `0 failures`, `migrate status` says `dirty:   false`, and `audit verify` says `ok` for every chain. The last one also proves that the secret key is the right one. Then sign in and open a document you know: that is the one check that needs both databases and the roles.

**If something is wrong:**

| You see | Cause |
|---|---|
| `password authentication failed for user "loomcycle"` | `roles.sql` put back the old database password and `env.local` has another. Use the old `env.local`, or set the role's password to the new one as `postgres`: `ALTER ROLE loomcycle PASSWORD '…'`. The scope roles need nothing: the runtime gives each its password when it next uses it |
| `role "sqlmem_…" does not exist` from `pg_restore` | Step 3 was skipped or failed |
| `must be owner of table …` when you open a document | The databases were restored without the roles. Stop the runtime, then do steps 3 and 4 again |
| `audit verify` says `BROKEN at row 1`, and tokens are refused | `LOOMCYCLE_SECRET_KEY` is not the one the backup was made under |

**Before you start a restored copy, think about the original.** A restored deployment is live. It fires its schedules, answers its webhooks and holds the same credentials. Do not run it beside the original on a network where both can act. It also brings back everything as it was: a user you erased, a token you retired and a permission you took away since the backup are all back. Do those again.

If the copy shares a Postgres cluster with the original, its SQL Memory database needs [`loomcycle sqlmem new-installation`](SQL_MEMORY.md#postgres-tier--per-installation-names) first. Use a separate cluster if you can.

## Other deployments

### A Postgres of your own

Run the client tools from any machine that reaches the server. Their version must be at least the server's: an older `pg_dump` refuses. Connect as a superuser, and stop the runtime first.

```sh
export PGHOST=db.example.com PGUSER=postgres     # the password: PGPASSWORD or ~/.pgpass
pg_dumpall --roles-only           > roles.sql
pg_dump -Fc loomcycle             > loomcycle.dump
pg_dump -Fc loomcycle_sqlmem      > loomcycle_sqlmem.dump
```

To restore into an empty cluster:

```sh
psql -q -d postgres < roles.sql
pg_restore -d postgres --clean --if-exists --create --exit-on-error loomcycle.dump
pg_restore -d postgres --clean --if-exists --create --exit-on-error loomcycle_sqlmem.dump
```

- `roles.sql` holds the roles of **every** application on the cluster, and sets the superuser's password too: after it, the old server's superuser password is the valid one. On a cluster with other applications, take out the lines that are not loomcycle's before you restore it: keep the runtime's role and the `sqlmem_…` roles, with their `GRANT` lines.
- pgvector must be installed on the new server if the old one had it.
- A managed service that gives you no superuser cannot run this for the SQL Memory database. Use the provider's own backup of the whole instance. This is not tested.

### TrueNAS

The app has no database of its own, so a TrueNAS backup is two things:

1. **The Postgres you connected it to**: both databases and the roles, as above.
2. **The datasets**: `data`, `config`, `work` and `dynamic` under the app's directory. A ZFS snapshot of them covers the files. It covers the database only if Postgres keeps its data in the same snapshot.

`config` holds the secrets file, so a copy of that dataset is a copy of your keys. Stop the app in the TrueNAS UI before you take both parts. The Postgres commands were tested against a server over the network; the dataset steps were not tested on TrueNAS.

### The cloud-deployment stack

[`cloud-deployment/`](../cloud-deployment/) names its Postgres **superuser** `loomcycle`, so there `-U loomcycle` reads everything and `-U postgres` does not exist. In the commands of the server profile, use `-U loomcycle` everywhere, and give compose that stack's three environment files. Step 3 of the restore then prints one expected error, not two.

`deploy/loomcycle-cloud-deploy` dumps both databases before each deploy, and keeps the last 10. That guards a deploy. It is not the whole backup: it saves no roles, no `data`, `work` or `dynamic` directory and no secrets file, it runs only when there is a deploy, and it writes to the same host.

## Upgrading and going back

**Take a backup before every upgrade.** Restoring it is the only supported way back.

- `loomcycle migrate down` is not a way back. It undoes **every** migration, not the last one, and drops every table with the data in it.
- **An older version may start on the newer data without a warning.** On Postgres the runtime accepts a main database whose schema is newer than its own. SQLite has no schema version, so nothing is compared. A clean start does not mean the old version understands the data. Some releases have changed data in a way that an older one damages: see [`SQL_MEMORY.md`](SQL_MEMORY.md) on the `.doc.db` files.
- In the server profile you usually are stopped: the `loomcycle-migrate` service of the older release ends with `no migration found for version …`, and the runtime is not started. Do not work around it by starting the runtime alone.
- SQL Memory on Postgres refuses a version older than the first one that served the database, and only that.

### Upgrade the server profile

```sh
sh ./backup.sh
# change LOOMCYCLE_VERSION in env.local, then:
docker compose --env-file env.local up -d
```

### Go back

Everything written since the backup is lost. Move the failed state aside rather than deleting it:

```sh
docker compose --env-file env.local down
mv pgdata pgdata.failed
mv data data.failed
mv dynamic dynamic.failed
```

Set `LOOMCYCLE_VERSION` in `env.local` back to the old release, and do the [restore](#restore-into-an-empty-deployment) in the same directory. Delete the `.failed` directories when you no longer need them.

On the personal profile: stop loomcycle, move the data directory and `~/.config/loomcycle` aside, install the old version, and [restore](#restore).

## Snapshots are not the backup

`loomcycle snapshot` writes running state into one JSON file. Use it to **move definitions, memory and documents to a new, empty deployment**, or to another version. It leaves out, among others:

- chats, unless you ask for them on both the capture and the restore;
- stored credentials (an OAuth credential travels without its tokens and must be connected again), operator tokens, passwords and other sign-in data, and sessions;
- the files of volumes: a restored volume is an empty directory;
- app client definitions, guest memberships, open questions to a person (interrupts), uploaded fonts, egress routes, workspace files, the usage ledger and the audit trail.

**It does not repair a running deployment.** SQL Memory is restored one table at a time, and a table that already holds any row is skipped. If you lost some documents and restore yesterday's snapshot, the documents table is not empty, so none of the lost ones come back. The restore still counts the scope as restored (`sqlmem_scopes`) and prints no warning. Tables that happen to be empty are filled, so a tag or a link can come back without its document.

For one deleted document, use `Document op=restore_document` while it is still listed by `op=list_deleted`. For more, restore a backup into an empty deployment and copy what you need out of it.

To move a deployment, on the old one and then on the new one:

```sh
loomcycle snapshot --description "move"       # prints the snapshot's id
loomcycle snapshots export --out move.json <id>
loomcycle restore move.json
```

`Context op=help topic=pause-resume-snapshot` has every section and what a restore checks.

## Checklist and schedule

A suggestion. Change it to what you can afford to lose.

| When | Do |
|---|---|
| Every night | The backup of your profile, and a copy on another machine |
| Before every upgrade | A backup, and a look at the release's notes in [`REVISIONS.md`](../REVISIONS.md) |
| When a secret changes | A new copy of the secrets file in your secrets store |
| Every week | Look at the newest backup: it ended with `backup complete`, and no file in it is empty |
| Every three months, and after a change to the setup | A real restore on another machine, up to opening a document |

Keep some older backups, not only the newest: a loss is often noticed days later. Old backups also hold the data of people you erased since, so delete them after a fixed time.

**How much can be lost, and how long a restore takes.** loomcycle promises neither. You lose what was written since the last backup, so that depends on how often you take one. No restore of a full-size deployment has been timed. Time your own.

## What was tested

On 2026-12-28, with v1.195.0, on small test data:

- **Server profile:** the shipped compose file and role layout on Postgres 18. A document with text, a SQL Memory table, a file in a volume, a Crypto key and a minted token were made. `backup.sh` ran, the deployment was wiped, and the steps above were done in an empty directory. The document, the row and the file read back, a value encrypted before the backup decrypted, the token signed in, and the audit chains verified. New writes to the restored scope and to a new one worked.
- **The failures in the table above:** each was made on purpose.
- **Going back:** v1.194.0 with data, upgraded to v1.195.0, then returned by restoring the backup.
- **Personal profile:** backed up, wiped and restored on macOS.
- **The cloud-deployment role layout:** Postgres and the runtime only, not the full stack.
- **A Postgres reached over the network:** dump and restore with Postgres 18 tools.
- **Snapshots:** a restore into a live SQLite deployment (the lost document stayed lost) and into an empty one (it came back).

Not tested: a large database, several replicas, a backup taken while the runtime writes, TrueNAS itself, managed Postgres services, and workspace workers' files.
