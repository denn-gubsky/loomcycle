# 9d. Filesystem Volumes — per-agent ro/rw scopes (RFC AH)

[All configuration pages](../CONFIGURATION.md)

The file/exec tools (Read / Write / Edit / Glob / Grep / Bash / NotebookEdit) used to share a single per-instance jail (`LOOMCYCLE_READ_ROOT` / `WRITE_ROOT` / `BASH_CWD`). **Phase 3 retired that jail** — a **Volume** (a named, per-agent, read-only-or-read-write root) is now the *sole* filesystem mechanism, the filesystem analog of the caller-authoritative `allowed_hosts` host policy. Two ensembles in one runtime can be confined to separate working trees, and **disk access is sandbox-by-default**: an agent bound to no volume has none.

**Top-level `volumes:` map** — the universe of bindable roots (the filesystem analog of registered tools). Declared once by the operator:

```yaml
volumes:
  default:   { path: /work/sandbox,     mode: rw, default: true }
  shared-ro: { path: /work/reference,   mode: ro }
  repo-a:    { path: /work/ensembles/a, mode: rw }
  reports:   { path: /work/reports,     mode: rw, downloads: true }
```

- `mode` is `rw` (read+write) or `ro` (read-only); empty defaults to `rw`.
- Each `path` **must already exist and be a directory** — validated at config-load (static volumes map existing infrastructure; the runtime never `mkdir`s them). Paths are resolved to absolute.
- At most one volume may be `default: true` — it's the one a tool call uses when it omits the `volume` argument.
- `downloads: true` opens the volume's files to `GET /v1/volumes/{volume}/files/{path}` ([Downloading a file of a volume](run-inbox.md#downloading-a-file-of-a-volume)); off by default. A static volume may map any host path and is shared by every tenant, so this is your consent per volume: never set it on a volume that holds secrets or configuration. It is refused on the `dynamic_root` volume, on a volume whose path holds the dynamic root, and on one whose path is inside it, `<dynamic_root>/<tenant>/<name>` for example (each would open tenants' dynamic volumes to the route under a name every tenant shares). The server then does not start, and the error names the volume to move. Dynamic volumes need no flag.

**Per-agent `volumes:` binding** — which volumes an agent's tools may use, validated against the map above (exactly like `tools` against registered tools):

```yaml
agents:
  ensemble-a-lead:
    tools: [Read, Write, Edit, Glob, Grep, Agent]
    volumes: [repo-a, shared-ro]   # confined to these; cannot touch default or repo-b
```

- An agent that declares **no** `volumes` is implicitly bound to `[default]` — *if* a `default` volume exists. With no `default` volume declared, an unbound agent has **no filesystem access** (sandbox-by-default).
- An agent that declares volumes is confined to **exactly those** — it does *not* implicitly also get `default`.

**ro / rw enforcement.** Read / Glob / Grep operate on any bound volume. Write / Edit / NotebookEdit require a `rw` volume (a `ro` target is refused).

**Spawn confinement.** A sub-agent inherits its parent's confinement: an *unbound* child gets the parent's policy verbatim; a child that *declares* volumes is **narrowed** to (child-declared) ∩ (parent's active bindings), with ro/rw resolving to the more restrictive. A child can never gain a volume its parent lacks; a child that shares none of the parent's volumes is confined to nothing — its file tools are denied. Mirrors host-allowlist narrowing.

**Sandbox-by-default & migration (RFC AH Phase 3).** The legacy `LOOMCYCLE_READ_ROOT` / `WRITE_ROOT` / `BASH_CWD` jail is **retired** — volumes are the only filesystem mechanism. With no `volumes:` block and no agent bindings, every file/exec tool **refuses** (no disk access), mirroring the network model (no `allowed_hosts` → no egress). **Setting any of the three retired env vars now fails startup** with a migration hint. To restore the old single shared jail, declare one `default` volume:

```yaml
volumes:
  default: { path: /work/sandbox, mode: rw, default: true }
```

Unbound agents then bind to it. (There is no auto-synthesis from the old env vars — a single root can't reproduce three distinct ones, and a `READ_ROOT`-only "writes disabled" deploy must not silently gain write access — so the operator declares the replacement volume once, explicitly.)

**Introspection.** `Context op=self` reports the bound volumes (`volumes.bindings`: name / mode / default — never the host directory), so an agent knows precisely which volumes it may touch and which verb each allows. An agent with no volume bound reports `filesystem: "none — no volume bound"`.

## 9d.1 Dynamic volumes — the `VolumeDef` substrate (RFC AH Phase 2a)

Static volumes (above) require the operator to pre-declare every volume in yaml. The **`VolumeDef`** tool adds runtime-mutable, tenant-scoped, **confined** volumes so a tenant can provision a working tree per job without a config change.

**The dynamic root.** Mark exactly one static volume `dynamic_root: true` — the operator-blessed parent under which all dynamic volumes are provisioned and confined:

```yaml
volumes:
  default: { path: /work/sandbox, mode: rw, default: true }
  pool:    { path: /work/dynamic, mode: rw, dynamic_root: true }
```

At most one volume may set `dynamic_root` (config-load error otherwise), and like any static volume its `path` must already exist and be a directory. With no `dynamic_root` declared, `VolumeDef create` refuses.

**A static volume does not reach the dynamic root.** No agent needs the dynamic root bound: `VolumeDef` finds it from the config, and an agent reaches a dynamic or ephemeral volume by its own name. When a static volume's root is the dynamic root or a directory above it (say `default: /work` with the dynamic root at `/work/dynamic`), `Read`, `Write`, `Edit`, `NotebookEdit`, `Glob` and `Grep` refuse paths under the dynamic root through that volume, and `Glob` and `Grep` skip it when walking. Otherwise such a binding would reach every tenant's dynamic volumes and write into a read-only ephemeral one. The comparison is on real paths, so a symlinked layout is covered. A static volume **inside** the dynamic root is not fenced: agents of any tenant bound to it reach that directory, one tenant's own volume included. The boot warns about it (`path is inside the dynamic_root volume`); move the volume out unless you mean that.

**The `VolumeDef` tool.** A per-agent in-loop tool (also reachable over the MCP server and the `POST /v1/_volumedef` admin endpoint). Ops:

| op | effect |
|----|--------|
| `create {name, mode}` | Derive `path = <dynamic_root>/<tenant-segment>/<name>` (tenant-segment = the tenant id, or `_shared` for the shared tenant), `mkdir` it (`0700`), persist the mapping. `mode` is `rw` (default) or `ro`, caller-chosen. **Idempotent**: creating it again with the same mode changes nothing and succeeds for everyone in the tenant (only the creator or an operator can move its `mount_at`); a different mode updates it, for the creator or an operator. Refused on a static-name collision (yaml is ground truth) or when no `dynamic_root` is configured. |
| `create {name, mode, ephemeral:true}` | Provision a **run-scoped ephemeral** volume instead (see §9d.2): `path = <dynamic_root>/_ephemeral/<root_run_id>/<name>`, auto-purged when the top-level run finishes. Requires an active run. |
| `get {name}` / `list` | Tenant-scoped reads — another tenant's volume is reported as not-found. |
| `delete {name}` | Remove the mapping, **LEAVE files on disk** (unmap). |
| `purge {name}` | Remove the mapping **AND** delete the directory tree (the destructive op). |

**The path is runtime-derived — never caller-supplied.** `create` takes a name + mode only; the path is derived. Names must match `^[a-z0-9][a-z0-9_-]{0,63}$` (no slashes/dots), so a name can't inject a path component. `purge` re-derives the path (it never trusts the stored value), `EvalSymlinks` it, and refuses unless the resolved real path is strictly inside the dynamic root under the tenant's segment — so a recursive delete can only ever target the tenant's own volume directory.

**Only the creator or an operator changes or removes a volume.** The runtime records who created a persistent volume. Re-creating it with another mode, `delete` and `purge` are refused for anyone else in the tenant. Inside a run the volume must be one that a run of the same token subject created, so a run cannot remove a volume a person made by hand, whoever started the run. The rule covers the volume, not its files: every member can still bind it to an agent, and an agent bound to it `rw` can change or delete files in it.

- **"The same token subject" is the subject of the token that started the run, not the run's `user_id`.** An application server that starts the runs of all its users with one token is one subject: those runs can remove each other's volumes. Runs with no recorded caller (open mode, a trigger with no author) can remove each other's too.
- **A volume created before the release that records the creator** (migration 0194) has an unknown creator: only an operator, off a run, changes or removes it. Creating it again with the same mode still works for everyone.
- **A `delete` leaves the files on disk, and they stay whose they were.** Until they are purged, only that creator may create the name again, and gets the files back. Files under a name with no recorded owner are an operator's to take over.
- **An operator's `create` over files somebody else left makes the operator the creator.** The answer carries a `warning` that says so, with the kind of the earlier holder and no name. A snapshot restore onto such files gives the volume to its creator in the snapshot, also with a warning.
- **With several replicas this needs a dynamic root they all share.** Whether files are left under a name is read from the disk of the replica that answers; see [MULTI-REPLICA.md](../MULTI-REPLICA.md).

**Capability gate — `volume_def_scopes`.** The tool is default-deny. Grant it per-agent (closed set: `any` or `named:<volume>`):

```yaml
agents:
  ensemble-launcher:
    tools: [VolumeDef, Agent, Read, Write]
    volume_def_scopes: [any]        # any name; a volume someone else created stays theirs
    # volume_def_scopes: [named:repo-a]   # or only the named volume(s)
```

Without a grant, create/delete/purge are refused; `get`/`list` are tenant-scoped reads available to any agent the tool is attached to. The `POST /v1/_volumedef` endpoint is bearer-authed under the RFC AF `substrate:tenant` scope (the operator-trust admin caller is granted `any`).

**Binding.** After `create`, an agent binds to a dynamic volume by name exactly like a static one (`volumes: [repo-a]`). Run-start resolves the name static-first, then the agent's own tenant's dynamic volumes, then the shared tenant's — an operator static volume can never be shadowed by a dynamic one. Only "no such volume" moves on from one of those to the next. When a stored volume's row cannot be read, the run is not started (and a sub-agent is not spawned), so that another volume of the same name is never used in its place: the answer is `503` with the code `volume_unavailable` (`Unavailable` with the same reason on gRPC), worth a retry, a schedule fires the same slot again on its next tick, and a paused run stays paused until a later resume. Every `VolumeDef` op answers a retryable refusal too, not "not found"; the store's own error is in the server log only. A run still queued when the server restarts stays queued, and each restart tries it once; a snapshot restore names such a run in its warnings as left queued.

A row that is read and is damaged — its definition or its recorded creator cannot be decoded — refuses the run too, and retrying does not help: an operator has to repair it (below). The code is `volume_corrupt`: `500` on HTTP, `Internal` on gRPC, not retryable over MCP, `400` for a webhook delivery (senders resend after a `5xx`), and a schedule's fire counts as a failed one towards `max_fires`. The answer names only the volume the agent asked for; the tenant and the cause are in the server log. A paused run whose volume is damaged stays paused, so it can go on once the row is repaired, on a later resume pass or restart; it is not tried again before that. A webhook's log line for it is an error, not a warning.

How to repair it depends on what is damaged; the server log says which. A damaged definition can be repaired by creating the volume again, or deleting it, only by the volume's creator or an operator; anyone else is refused.

- **The definition:** `VolumeDef op=create` with the same name and the mode you want writes it again and keeps the files. `op=delete` and `op=purge` work too.
- **The recorded creator:** no op can help, an operator's included, because each one first reads who made the volume; and `op=list` fails for the whole tenant while such a row is there. Clear the two columns in the database: `UPDATE volume_defs SET creator_subject = NULL, creator_class = NULL WHERE tenant_id = '<tenant>' AND name = '<volume>'`. The volume then counts as one whose creator is not known, which only an operator may change, delete or purge. When the log names `volume_def_leftovers` instead (the creator of a deleted volume whose files are still there), run the same update on that table.

Spawn narrowing is unchanged.

> **Not in Phase 2a:** gRPC / MCP-meta-tool parity for the authoring surface; Web UI; versioning. The in-loop tool and the HTTP endpoint are the Phase 2a authoring surfaces. Ephemeral run-scoped volumes shipped in Phase 2b (§9d.2).

## 9d.2 Ephemeral (run-scoped) volumes (RFC AH Phase 2b)

A dynamic volume (§9d.1) is tenant-shared; an **ephemeral** volume is scoped to the creating run **tree** and torn down when the top-level run finishes — per-ensemble scratch with no cross-run collision, even for two concurrent runs in one tenant.

Create one with `ephemeral: true`:

```jsonc
{"op": "create", "name": "work", "mode": "rw", "ephemeral": true}
```

- **Path.** Derived as `<dynamic_root>/_ephemeral/<root_run_id>/<name>`. `_ephemeral` is a reserved first segment under the dynamic root — a tenant id literally equal to `_ephemeral` is rejected (like `_shared`), and the name charset forbids a leading underscore, so the two purge fences never blur. Run ids are globally unique, so two runs (any tenant) never collide.
- **Lifetime.** Resolvable by the whole creating run tree (parent + sub-agents). Auto-**purged when the top-level run completes** — an inline run-completion hook fenced-`RemoveAll`s `<dynamic_root>/_ephemeral/<root_run_id>/` and drops the rows. A sub-agent completing never purges (the tree belongs to the top-level run). A team walk that no run started (over HTTP or MCP, by a schedule, a webhook or a subscription) is such a top-level run: its agents share its ephemeral volumes, and its end purges them. There is no `delete`/`purge` op for ephemeral volumes — the lifetime *is* the run.
- **Mode, and who gets it.** Every agent of the run tree reaches an ephemeral volume by name and gets the mode it was created with. A sub-agent's own `volumes:` list neither grants nor narrows it. `Context op=self` lists the run's ephemeral volumes with their mode under `ephemeral_volumes`.
- **Read-only, one way — `set_mode`.** `{"op": "set_mode", "name": "work", "mode": "ro"}` makes the volume read-only for the whole run tree at once: the caller, and sub-agents already running, are refused on their next `Write`, `Edit` or `NotebookEdit`; `Read`, `Grep` and `Glob` go on working. Nothing turns it back: `mode: "rw"` is refused. So it only takes access away, and any agent holding the `volume_def_scopes` grant for the name may call it. The mode is stored on the volume's row, so a resumed run keeps it. It also holds across replicas: before a write to an ephemeral volume that the local process believes writable, the row is read, and a volume another replica made read-only is refused here. That is one indexed read per write-type tool call on such a volume; reads cost nothing extra. If the row cannot be read the write is refused. A volume a run **creates** on one replica after the tree's runs were resumed on several is not visible to the tree's runs on the others.
- **Read-only for one agent — `ephemeral_volumes: ro`.** An agent whose definition says `ephemeral_volumes: ro` gets every ephemeral volume of its run read-only, whatever mode the volume has, and so does every agent it spawns. Other agents of the run are not affected, and the agent's own `volumes:` bindings keep their modes. It is a key of an agent in the config, of a markdown agent's frontmatter and of the `AgentDef` create and fork overlay. The only value is `ro`: a fork that does not send it keeps its parent's, none can clear it, and a setting in the operator's config holds over a tenant's own version of the agent. A child resumed after a pause keeps what it inherited, and a sub-run with no spawn record resumes read-only. Use it for agents that read material others prepared, such as reviewers.
- **From a git repository — `source`.** `{"op":"create","name":"repo","ephemeral":true,"mode":"ro","source":{"git":{"url":"https://github.com/acme/app","commit":"<40-digit sha>","credential":"$cred:repo-acme-app"}}}` fills the new volume with one commit, fetched inside the runtime. No agent holds the token: an agent that ran `git clone` through a shell tool would, and any text it read could ask it to print it. See §9d.2.1.
- **Requires an active run.** `ephemeral: true` is refused outside a run (no root run id) and on a static-name or in-run-duplicate collision. Same `volume_def_scopes` gate as the persistent op.
- **Crash backstop.** A singleton sweeper (every **60s**; the inline purge runs regardless) purges ephemeral volumes whose owning run is terminal **and not paused/pausing** (a paused run is parked, not crashed — its volumes survive to be reused on resume; a resumed run rehydrates its in-memory set from the persisted rows). Cluster-gated, so one replica per tick does the work. Skipped when no `dynamic_root` is configured.

## 9d.2.1 A volume from a git source

Off unless the operator lists the hosts a repository may be fetched from.

| Setting | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_GIT_SOURCE_HOSTS` | unset: the feature is off | hosts, comma-separated, as `host` or `host:port` |

The limits of one clone are fixed:

| Limit | Value | Meaning |
|---|---|---|
| Bytes | 256 MiB | bytes fetched, and bytes written, per clone. A request's `max_bytes` may lower it |
| Object | 64 MiB | the largest single object once inflated. **This is what bounds memory**: a pack is compressed, so the bytes fetched do not. A larger object fails the clone |
| File | 5 MiB | the largest file written. A larger one is left out and listed |
| Files | 100000 | files, links and submodule directories per clone |
| Time | 120 s | time for one clone, waiting for a slot included |
| Concurrency | 1 | clones running at once, per replica |
| History | 500 | commits deep a clone looks for its commit, a diff base, or a merge base |

**Who may ask.** An agent needs `VolumeDef` in its tools, the usual grant for the volume's name, and `source:git` in `volume_def_scopes`. `any` does not include `source:git`. The access-control rules of the user who started the run must also allow `fetch` of `git:<host>/<path>`, the same question the Git tool asks ([§9b](operator-tokens.md#9b-multi-tenant-authentication-rfc-l)); a run with no rules on it asks nothing.

**The Git tool shares these hosts and limits.** Its `clone`, `fetch`, `pull` and `ls_remote` reach only `LOOMCYCLE_GIT_SOURCE_HOSTS`, under the same byte, object, time and concurrency limits; an agent needs `git_remote: [fetch]`. The file-count limit also bounds how many entries a checkout, merge, pull or reset may write (with a 1 GiB byte bound); the per-file limit does not apply to the Git tool. Push and commit identity have their own settings:

| Setting | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_GIT_PUSH_HOSTS` | unset: no push | hosts a push may reach, comma-separated, as `host` or `host:port`. An agent also needs `git_remote: [fetch, push]` |
| `LOOMCYCLE_GIT_AUTHOR_NAME` | the agent's name | author and committer name of every commit the Git tool and a git workspace's `git_commit` make; the committer and tagger alone under `git.author.mode: user` |
| `LOOMCYCLE_GIT_AUTHOR_EMAIL` | `<agent>@loomcycle.invalid` | their email |
| `git.author.mode` (yaml) | `operator` | `operator`: as above. `user`: a commit made for a person names that person as its **author**, and the identity above stays the **committer** (RFC ID part A). Applies to the Git tool's `commit` and a git workspace's `git_commit`; a tag's tagger stays the identity above. A run with no user, or one that may not use its user's scope (a channel-hook run, a run started for another user, a run steered by someone other than its user), commits as `operator` |
| `git.author.domain` (yaml) | `loomcycle.invalid` | the domain of the address used when the person has no verified one: `<local>@<tenant-label>.users.<domain>`, or `<subject>@users.<domain>` with `tenant_in_address: false` |
| `git.author.tenant_in_address` (yaml) | `true` | put the tenant in that fallback address, so two tenants' people with one subject never share an address on a forge the tenants share (RFC IF). `false` keeps `<subject>@users.<domain>` as before |
| `git.author.deployment_label` (yaml) | the stored deployment id's label | the tenant label the shared tenant `""` gets in that fallback address, in place of the one derived from this deployment's stored id (see below). A DNS label: lower-case letters, digits and `-`, 1 to 63, no `-` at either end; anything else fails the load. Set it to keep a chosen, readable label, or to give two deployments the same one on purpose |
| `git.author.email_gates` (yaml) | every gate | the sign-in gates whose verified address may enter a commit. Each gate decides what "verified" means (OIDC and ALB read `email_verified`; the Cloudflare and GitHub-style OAuth gates mark any address verified), so list only the gates you trust for this. An empty list is refused; a name `auth.gates` does not declare is a warning |

Every commit also carries a `Loomcycle-Run: <run id>` trailer. See `docs/TOOLS.md`, "The `Git` tool".

```yaml
git:
  author:
    mode: user              # the person authors, the identity above commits
    domain: people.example  # fallback address <local>@<tenant-label>.users.people.example
    email_gates: [sso]      # only the sso gate's verified address
    # tenant_in_address: false  # keep <subject>@users.people.example (before RFC IF)
```

Under `mode: user` the person's name is their user row's display name, else the subject. The display name is set with `display_name` on `POST /v1/_users` or the user update (`PATCH /v1/_users/{subject}`). Their address is the one on the most recently used sign-in identity whose gate reports it verified, among `email_gates`; with none, or no user row at all (a free-form `user_id`), the fallback above. An address no gate verified never enters history.

**The fallback address** (RFC IF), with `tenant_in_address` on (the default), is `<local>@<tenant-label>.users.<domain>`, computable from the config alone for every tenant but the shared one:

- **The tenant label** is the tenant id lower-cased, `_` turned into `-`, leading and trailing `-` trimmed. When that changed anything, left nothing or is longer than 63, `-` and the first 8 hex digits of SHA-256 of the tenant id are appended, the part before cut to fit 63 (and a `-` left at the cut dropped). So `acme` stays `acme`, `Acme` becomes `acme-<hash>`, `a_b` becomes `a-b-<hash>`.
- **The shared tenant `""`** of a single-tenant deployment has no readable part, and the hash of its empty id would be the same on every deployment. Its label is instead the first 8 hex digits of SHA-256 of the **deployment id**: a random 128-bit value the first boot stores in the database, shared by every replica. So two single-tenant deployments on one forge never share an address. `git.author.deployment_label` replaces it with a label of your choice. A snapshot carries the deployment id and a restore adopts it, so a deployment moved by snapshot keeps its addresses: the restoring replica uses the adopted label at once, other replicas after their next restart. A boot that cannot read or store the id stops. A tenant whose id is that same label (eight hex digits, or the pinned value) would share the shared tenant's addresses; do not name one so. Read the label in use from `git_author` (below) for a person of the shared tenant.
- **The local part** is the subject lower-cased with every character outside `A-Z a-z 0-9 . _ -` turned into `-`. When that changed anything, left nothing or is longer than 64, `-` and the first 8 hex digits of SHA-256 of the subject are appended (cut to fit 64). A subject already lower-case and safe keeps its local part, so `anna` is `anna`, while `Anna`, `anna b` and `anna@example.com` each get their own hashed local part and never meet `anna` or `anna-b`.

With `tenant_in_address: false` the address is `<subject>@users.<domain>` with the subject mapped as above but neither lower-cased nor hashed — the form of v1.183.0. **On upgrade** a deployment in `mode: user` commits under the new address from then on; set `tenant_in_address: false` to keep the old one. A verified address is never changed by the switch.

**Reading the identity.** Under `mode: user`, `GET /v1/_users/{subject}` and `GET /v1/_me` carry `git_author: {name, email, source}`, computed by the code a commit uses; `source` is `verified` or `fallback`. Over gRPC, `DirectoryInspect` (the twin of the user read) carries the same `git_author` message; gRPC has no twin of `/v1/_me`. A run's `Context op=self` carries the same block when the run would commit as its user, and none when it would commit as the operator. It is not secret: it is what every commit by that person shows.

The message also gets a `Loomcycle-Agent: <agent>` trailer, added once (an amend does not repeat it). A git workspace records the two apart only on a worker of this release or later (workspace protocol 5): on an older worker such a commit is refused with `worker_protocol_too_old`, never written with the person as committer. A commit made by `git` in a workspace's `exec` is whatever that session configured.

**The credential.** `$cred:<name>` or `$ghapp:<name>`, resolved for the run. It must carry `allowed_urls` covering the repository's URL (`docs/CREDENTIALS.md`): the URL of a clone can come from untrusted text, and the restriction is what stops the token following it. A credential with no `allowed_urls` is refused. The token is sent as HTTP basic auth. The user name is the credential's own `username` when it has one (`docs/CREDENTIALS.md`); otherwise `oauth2` for a host whose name has a `gitlab` label and `x-access-token` for any other. A `$ghapp:` token always goes with `x-access-token`.

**A GitHub App token is narrowed to the clone.** For `$ghapp:<name>` the runtime asks GitHub for an installation token for the one repository in the URL, with read access to its contents and nothing else. GitHub enforces it: the token cannot reach another repository or write. The narrowing never widens: a config that lists its own `repositories` must include the one being cloned, and a config that lists its own `permissions` must allow `contents` (`read` or `write`); one that leaves contents out is refused. The token request goes through the network guard: a `base_url` on a private network (GitHub Enterprise) must be listed in `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`. That applies to `$ghapp:` in headers too.

**What is fetched and how.** One commit, by its full sha, over HTTPS only, through the same guard as the HTTP tools (no private or metadata address unless `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` vouches for the host). No redirect is followed. Nothing from the repository runs: no hook, no filter, no LFS, no submodule fetch.

**What is in the volume.**

- Regular files, mode `0644`. No file is executable.
- A symbolic link whose target is relative, has `..` only at its start and no more of them than the link is deep. Every other link is left out.
- A submodule is an empty directory.
- `_meta/omitted.json` lists what was left out and why: `symlink`, `submodule`, `too_large`, `unsafe_path`, `collision`.
- No `.git`.

**A diff.** With `"diff_base": "merge-base:default"` (the merge base of the commit and the repository's default branch, as its HEAD names it) or a 40-digit sha, the volume also holds `_meta/diff.patch` and `_meta/numstat.json`, or the names `outputs` gives under `_meta/`. The merge base is found by deepening both histories from 64 commits, doubling, up to the history limit (500); not found within it, the clone fails with `merge_base_not_found`. The patch describes the tree the volume holds: a change to a path left out of the tree is listed in `numstat.json` with the reason and has no body. Renames are a deletion and an addition. The patch applies with `git apply`; its text is not byte for byte what `git diff` prints. The patch counts against the byte limit together with the tree.

**The answer** names the commit and gives counts. It carries no file content, and a failure is one word from a closed list; the remote's own text goes to the operator's log, with the repository's path removed.

**All or nothing.** A clone that fails, or passes a limit, leaves no directory, no object store and no row, and the name can be used again.

**Memory.** A clone holds its pack on disk and at most a few objects in memory, each no larger than the object limit. Budget a small multiple of the object limit (64 MiB) per replica: one clone runs at a time.

## 9d.3 Volumes console tab (RFC AH Phase 4)

The embedded Web UI (`/ui`) has a dedicated **Volumes** tab (admin-gated, alongside Library / Integrations / Channels / Schedules) to view and manage volumes for the operator's tenant. It's a thin client over the HTTP surface — no new runtime behaviour.

- **Persistent.** A flat table of static volumes (read-only — the operator yaml is ground truth, including the `dynamic_root`) plus the tenant's dynamic `VolumeDef`s. Dynamic rows support **Delete** (non-destructive — unmaps the volume, keeps files) and **Purge** (destructive — `RemoveAll`s the directory tree). A **Create** button provisions a dynamic volume by name + mode (the runtime derives the path). A **bound by** column shows which agents bind each volume.
- **Ephemeral.** A read-only table of the tenant's live ephemeral volumes (auto-purged at run completion), polled every ~10s.
- **Purge is type-to-confirm** — the operator must type the volume's name to enable the confirm button, distinct from the one-click Delete. The server-side `RemoveAll` fence (§6 of the RFC: re-derive, EvalSymlinks, strictly-inside, expected-prefix) remains the real guard.
- **Backed by two read-only endpoints** — `GET /v1/_volumes` (merged static + tenant dynamic) and `GET /v1/_volumes/ephemeral` (the tenant's live ephemeral volumes). Both are tenant-scoped from the authoritative principal (gated at `substrate:tenant`; admin satisfies). CRUD reuses `POST /v1/_volumedef`.

## 9d.4 Bashbox memory: `LOOMCYCLE_BASHBOX_OVERLAY_MAX_BYTES` (removed in v1.172.0)

Bashbox and `LOOMCYCLE_BASHBOX_OVERLAY_MAX_BYTES` were removed in v1.172.0. The variable set to a non-empty value refuses the start; remove the line. Nothing replaces it: a workspace runs commands on a worker with a disk quota of its own (`workspace.disk_quota_mb`). See [MIGRATING-FROM-BASH.md](../MIGRATING-FROM-BASH.md#environment-variables).
