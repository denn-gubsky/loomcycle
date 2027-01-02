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

**If you moved any of these, back up the place you moved it to.** The commands below archive the default places only.

| Setting | What is there | Default |
|---|---|---|
| `LOOMCYCLE_SQLMEM_ROOT`, `storage.sqlmem_root` | SQL Memory and Documents on SQLite | `<data>/sqlmem` |
| `workspace.local.root` | Workspaces with `workspace.mode: local` | `<data>/workspaces` |
| The `path` of the volume with `dynamic_root: true` | Runtime-made volumes | none; the server profile uses `./dynamic` |
| `LOOMCYCLE_CONFIG_DIR`, and each file named with `--config` | Your yaml | the profile's config directory |
| `LOOMCYCLE_AGENTS_ROOT`, `LOOMCYCLE_SKILLS_ROOT`, `LOOMCYCLE_HELP_ROOT` | Agent, skill and help files | `agents/`, `skills/` and `help/` in `LOOMCYCLE_CONFIG_DIR` |
| `LOOMCYCLE_CODE_AGENTS_ROOT` | The code of `code-js` agents | `agent_code/` in the directory loomcycle starts in, so **outside** the data and config directories |
| `LOOMCYCLE_AUDIT_LOG_PATH`, `retention.export_dir` | The files those settings write | none |
| Files your yaml names: certificates and keys, a `system_prompt_file`, a `logo_file`, a `denylist_file` | Config | none |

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
- Directories you named under `volumes:` are not in this archive, and neither is anything from the ["if you moved"](#what-to-back-up) list that is outside these two directories. Archive each one beside `data.tar.gz`, before you start loomcycle again. `agent_code/` is one to look for.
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

Unpack anything you archived separately to where it was. `sqlite3` prints `ok` once for each database file. `loomcycle doctor` must end with `0 failures`. Then start `loomcycle` and open a document and a chat you know.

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

**4. Both databases.** Each command **drops** the database of that name and makes it again from the dump. Here that is the empty one. It must print nothing and return 0.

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

**Never run the restore commands on the Postgres cluster that holds the original.** The dumps carry the original's database names, so `--clean --create` drops the original's databases and puts the backup in their place, and `roles.sql` sets its passwords back. Give a copy a Postgres cluster of its own. This guide has no steps for a copy under other names on the same cluster: that was not tested.

## Other deployments

### A Postgres of your own

Run the client tools from any machine that reaches the server. Their version must be at least the server's: an older `pg_dump` refuses. Connect as a superuser, and stop the runtime first.

```sh
#!/bin/sh
# Backs up a Postgres reached over the network. Stop the runtime first.
set -eu
umask 077
export PGHOST=db.example.com PGUSER=postgres     # the password: PGPASSWORD or ~/.pgpass

b="backups/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$b"
pg_dumpall --roles-only      > "$b/roles.sql"
pg_dump -Fc loomcycle        > "$b/loomcycle.dump"
pg_dump -Fc loomcycle_sqlmem > "$b/loomcycle_sqlmem.dump"
pg_restore --list "$b/loomcycle.dump"        > /dev/null
pg_restore --list "$b/loomcycle_sqlmem.dump" > /dev/null
echo "backup complete: $b"
```

Use your own database names if they differ. The files, the config and the secrets file are backed up beside this, as for the server profile.

To restore into an **empty** cluster, with `PGHOST` and `PGUSER` naming it and `b` set to the backup's directory:

```sh
psql -q -d postgres < "$b/roles.sql"
pg_restore -d postgres --clean --if-exists --create --exit-on-error "$b/loomcycle.dump"
pg_restore -d postgres --clean --if-exists --create --exit-on-error "$b/loomcycle_sqlmem.dump"
```

- **Check `PGHOST` first.** On the cluster that holds the original, these commands [replace it](#restore-into-an-empty-deployment). The one time you want that is to [go back](#go-back) after an upgrade.
- `psql` reports `role "postgres" already exists`. On an empty cluster that is the only expected error.
- `roles.sql` also carries the grant that lets the runtime cap each scope's temporary files (`GRANT SET ON PARAMETER temp_file_limit`, Postgres 15 and later). You need not give it again.
- `roles.sql` holds the roles of **every** application on the cluster, and sets the superuser's password too: after it, the old server's superuser password is the valid one. Give `pg_restore` that one. On a cluster with other applications, take out the lines that are not loomcycle's before you restore it: keep the runtime's role and the `sqlmem_…` roles, with their `ALTER ROLE` and `GRANT` lines, `GRANT SET ON PARAMETER` too.
- pgvector must be installed on the new server if the old one had it.
- A managed service that gives you no superuser cannot run this for the SQL Memory database. Use the provider's own backup of the whole instance. This is not tested.

### TrueNAS

The app has no database of its own, so a TrueNAS backup is two things:

1. **The Postgres you connected it to**: both databases and the roles, as above.
2. **The app's storage.** A ZFS snapshot covers the files. It covers the database only if Postgres keeps its data in the same snapshot.

The secrets are in a different place on each install route:

| | Pasted compose ([`INSTALL.md`](../deploy/truenas/INSTALL.md)) | Catalog app (the install form) |
|---|---|---|
| **Storage** | The datasets `data`, `config`, `work` and `dynamic` | What you chose for *Data storage* and *Config overlay*, and every entry of *Agent Volumes*. A choice of *ixVolume* is a dataset TrueNAS made, not one under your own directory |
| **`LOOMCYCLE_SECRET_KEY`**, the tokens, the connection strings, the provider keys | `config/loomcycle.secrets.env`, with other `*.env` files beside it. A copy of `config` is a copy of your keys | The form's own fields: *Secret key*, *Auth token*, *Operator-token pepper*, *Postgres DSN*, *SQL Memory DSN* and the provider keys. **They are in none of the datasets above** |
| **Other settings** | The compose text you pasted | The form's other fields |

**With the catalog app, copy *Secret key* and the other secret fields into your secrets store when you fill in the form, and again when you change one.** Without that copy, a restore from the database and the datasets has no key. Write down the other fields too.

Stop the app in the TrueNAS UI before you take both parts. The Postgres commands were tested against a server over the network. Nothing here was tested on TrueNAS, and the catalog column is read from the app's form and template.

### The cloud-deployment stack

[`cloud-deployment/`](../cloud-deployment/) names its Postgres **superuser** `loomcycle`, so there `-U loomcycle` reads everything and `-U postgres` does not exist. In the commands of the server profile, use `-U loomcycle` everywhere, and give compose that stack's three environment files. Step 3 of the restore then prints one expected error, not two.

`deploy/loomcycle-cloud-deploy` dumps both databases before each deploy, and keeps the last 10. That guards a deploy. It is not the whole backup: it saves no roles, no `data`, `work` or `dynamic` directory and no secrets file, it runs only when there is a deploy, and it writes to the same host.

## Upgrading and going back

**Take a backup before every upgrade.** Restoring it is the only supported way back.

- `loomcycle migrate down` is not a way back. It undoes **every** migration, not the last one, and drops every table with the data in it.
- **An older version may start on the newer data without a warning.** On Postgres, with `LOOMCYCLE_PG_AUTOMIGRATE` off (the default), the runtime accepts a main database whose schema is newer than its own. SQLite has no schema version, so nothing is compared. A clean start does not mean the old version understands the data. Some releases have changed data in a way that an older one damages: see [`SQL_MEMORY.md`](SQL_MEMORY.md) on the `.doc.db` files.
- In the server profile you usually are stopped: the `loomcycle-migrate` service of the older release ends with `no migration found for version …`, and the runtime is not started. Do not work around it by starting the runtime alone.
- With `LOOMCYCLE_PG_AUTOMIGRATE=1`, which the TrueNAS catalog app sets by default, the older runtime itself stops at start with that same message. It changes nothing in the database.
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
mv config config.failed
```

`config` must move too. Unpacking over it would keep every yaml file added since the backup, and each `*.yaml` there is read.

Set `LOOMCYCLE_VERSION` in `env.local` back to the old release, and do the [restore](#restore-into-an-empty-deployment) in the same directory. It also puts back the backup's `docker-compose.yaml`, `postgres-init.sh` and `env.insecure`. Delete the `.failed` directories when you no longer need them.

**With a Postgres of your own**, on the same cluster (here, replacing the databases is what you want):

1. Stop the runtime, and take one more backup, of the failed state.
2. Drop the SQL Memory database and then its scope roles. Without this, a scope made since the backup is refused afterwards (`this scope's database role was created by another deployment`).

   ```sh
   psql -d postgres -v ON_ERROR_STOP=1 -c 'DROP DATABASE loomcycle_sqlmem'
   psql -d postgres <<'SQL'
   SELECT format('DROP ROLE %I', rolname) FROM pg_roles WHERE rolname LIKE 'sqlmem\_%' \gexec
   SQL
   ```

   If another loomcycle uses the cluster, its roles own data and Postgres refuses to drop them (`cannot be dropped because some objects depend on it`). That is right: leave them.
3. Run the [restore commands](#a-postgres-of-your-own). `psql` reports `already exists` for `postgres` and `loomcycle`, and for the roles of any other application.
4. Put the files and the config back, with the present ones moved aside as above, and start the old version.

**On the personal profile:** stop loomcycle, move the data directory and `~/.config/loomcycle` aside, install the old version, and [restore](#restore).

## Snapshots are not the backup

`loomcycle snapshot` writes running state into one JSON file. Use it to **move definitions, memory and documents to a new, empty deployment**, or to another version. It leaves out, among others:

- chats: the `include_history` option adds an empty section today, and a restore writes no chats back. Only the transcripts of paused and queued runs travel, with the verdicts on a run held for review but not who gave them;
- stored credentials (an OAuth credential travels without its tokens and must be connected again), operator tokens, passwords and other sign-in data, and sessions;
- the files of volumes: a restored volume is an empty directory;
- app client definitions, guest memberships, open questions to a person (interrupts), uploaded fonts, egress routes, workspace files, the usage ledger and the audit trail.

**It does not repair a running deployment.** Each SQL Memory scope is restored whole or not at all. If you lost some documents and restore yesterday's snapshot, the documents table still holds rows but not all of the snapshot's, so nothing in that scope is changed and the lost documents do not come back. The restore says so: the scope counts in `sqlmem_scopes_skipped`, not in `sqlmem_scopes`, and `sqlmem_skipped` and a warning name the scope and the tables in the way. A scope an error stopped counts in `sqlmem_scopes_failed` and is in the same list. Its warning holds the database's own error text, which can quote a value of a row; the server's log has the error's code and the table instead.

**Memory is not part of that rule.** The `memory` section is restored first, row by row, and it holds the text of documents. So when a scope is left as it was, the text of its lost documents is back in Memory with no document around it. The dead-link cleanup (on by default) deletes it on a later pass. It does not touch a scope that has no documents at all.

**Check how the restore ended.** `loomcycle restore` exits with:

| Code | Meaning |
|---|---|
| 0 | Everything the snapshot holds is here, or was here already. Definitions this host's rules refused, and workspaces it already has, are on the `not restored` line but do not change the code |
| 1 | The restore failed. Part of it may be written |
| 2 | Wrong use, such as a file that is not there |
| 3 | The restore ran and left something out: a SQL Memory scope (skipped, failed, or left out when the snapshot was made), a section this version does not know, or rows of a team's channels. The last line on stderr says what |

The server finishes a restore it has begun even when the command gives up waiting (`--http-timeout`, 3 hours by default). Then look in the server's log for `snapshot restore finished` (with the counts) or `snapshot restore stopped`, and for one line per SQL Memory scope that was not restored. The warnings are only in the answer; run the restore again to see them.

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
- **Going back:** v1.194.0 with data, upgraded to v1.195.0, then returned by restoring the backup in the same directory; a yaml file added after the backup was gone again. With the Postgres commands, the same on one cluster, with a scope made after the backup and with another role that owns data elsewhere on the cluster. v1.194.0 with auto-migrate on, against the newer schema: it stopped, and the schema version did not change.
- **Personal profile:** backed up, wiped and restored on macOS.
- **The cloud-deployment role layout:** Postgres and the runtime only, not the full stack.
- **A Postgres reached over the network:** dump and restore into an empty cluster with Postgres 18 tools. The runtime then opened the document, and a new scope got its temporary-file limit without a new grant.
- **Snapshots:** a restore into a live SQLite deployment (the lost document stayed lost) and into an empty one (it came back).

Not tested: a large database, several replicas, a backup taken while the runtime writes, TrueNAS itself, managed Postgres services, workspace workers' files, the moved directories of the "if you moved" list, and a copy beside the original on one Postgres cluster.
