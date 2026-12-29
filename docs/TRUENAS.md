# Running loomcycle on TrueNAS SCALE

**Why a packaged app, not hand-rolled compose-over-SSH?** TrueNAS operators expect
to install from a form, edit it later in the UI, and let dataset snapshots back it
up — not SSH in to hand-edit YAML. What made that practical is **embedded presets**
(RFC AQ): the binary ships the provider/tier matrix and the built-in agents inside
itself, so the install form only collects the *thin, deployment-specific* overlay —
which presets, the secrets, your Postgres DSN, and which datasets the agents may
touch. This is the first entry in loomcycle's operator-cookbook of deployment
postures. **The thesis: on TrueNAS, loomcycle is install-the-app-fill-the-form, and
everything provider-shaped already lives in the image.**

Applies to **TrueNAS SCALE Electric Eel 24.10+** (the Docker-Compose app engine;
also 25.04 Fangtooth). The pre-24.10 Helm/k8s app format does not apply.

---

## What you provide vs. what the image provides

| The image (RFC AQ) | You (the form / overlay) |
|---|---|
| All providers + tiers (`LOOMCYCLE_PRESETS=base`), OAuth/local overlays, the `document-agent` Document Assistant | Which presets to enable |
| The runtime, Web UI, MCP server, all tools | The bearer token + provider API key(s) |
| Migrations (`loomcycle migrate up`) | A Postgres ≥ 14 connection (the app bundles **no** DB) |
| — | The ZFS datasets agents may read/write (RFC AH Volumes) |

Secrets are **TrueNAS-managed env**, never written to a YAML layer. loomcycle does
not source `.env.local` in a container — only real env + the mounted overlay.

---

## Prerequisites (on the TrueNAS host)

1. **Postgres ≥ 14** reachable from the apps network (your existing instance,
   DB-per-service — see [`POSTGRES.md`](POSTGRES.md)). Create the databases:
   ```sql
   CREATE DATABASE loomcycle;
   CREATE DATABASE loomcycle_sqlmem;   -- only if you enable SQL Memory
   -- CREATEROLE is required for SQL Memory: each scope gets its own login role,
   -- provisioned at runtime by the SQL-Memory DSN's role. Without it Documents
   -- fail with "permission denied to create role". Omit if you don't use SQL Memory.
   CREATE ROLE loomcycle LOGIN PASSWORD '…' CREATEROLE;
   GRANT ALL PRIVILEGES ON DATABASE loomcycle TO loomcycle;
   GRANT ALL PRIVILEGES ON DATABASE loomcycle_sqlmem TO loomcycle;
   ```
   SQL Memory's per-scope roles also connect through `PUBLIC`'s `CONNECT` on
   `loomcycle_sqlmem` (the default). If your Postgres revokes it, run
   `GRANT CONNECT ON DATABASE loomcycle_sqlmem TO PUBLIC;`, or every Document op
   fails with `permission denied for database`. The runtime logs this at boot.
2. **Datasets**, owned by the distroless uid (the image is fixed at **65532**):
   ```sh
   mkdir -p /mnt/tank/loomcycle/{data,config,work}
   chown -R 65532:65532 /mnt/tank/loomcycle
   ```
   - `data` → loomcycle's own state (SQL-Memory cache, snapshots).
   - `config` → the thin overlay (`loomcycle.yaml`).
   - `work` (and any more) → agent filesystem Volumes (RFC AH).
   - The `dynamic_root` host directory (run inboxes, `_ephemeral/r_<run>`) must
     be owned by 65532 too. If it isn't, every File download and kept tool result
     fails with `file not kept: mkdir … permission denied`; the runtime logs an
     error at boot naming the path and the `chown`.
3. The **config overlay**: copy
   [`deploy/truenas/loomcycle.overlay.example.yaml`](../deploy/truenas/loomcycle.overlay.example.yaml)
   to `/mnt/tank/loomcycle/config/loomcycle.yaml` and edit its `volumes:` block so
   each entry's `path` is the **in-container** mount point you'll map below.

---

## Two routes

| Route | How | When |
|---|---|---|
| **A — custom app** | Apps → Discover → ⋮ → *Install via YAML*, paste the compose | Fastest, works today; edit the compose directly. |
| **B — catalog app** | Install wizard from a published train | Formal — a form you re-open to edit; needs render-validation first. |

### Route A — custom app (paste compose)

1. Edit [`deploy/truenas/docker-compose.yaml`](../deploy/truenas/docker-compose.yaml):
   put your **secrets** (`LOOMCYCLE_AUTH_TOKEN` — required: with none, the server
   refuses to start on the container's `0.0.0.0` listener; `LOOMCYCLE_SECRET_KEY`, also
   required because the compose sets `LOOMCYCLE_ACL: "shadow"`, made with
   `openssl rand -base64 32`, and worth keeping a copy of since losing it loses stored
   credentials; the Postgres DSNs, provider keys) in
   the root-only `loomcycle.secrets.env` the compose's `env_file:` points at — never
   inline (TrueNAS's paste-YAML can't resolve `${VAR}`); set the non-secret env
   (`LOOMCYCLE_PRESETS`, `LOOMCYCLE_PUBLIC_URL`, the pool/host placeholders) inline;
   and point the host-path mounts at your datasets. **Pin the image tag** (`:latest`
   is for testing only); for agents that run commands, see "Code execution
   (workspaces)" below and [`INSTALL.md`](../deploy/truenas/INSTALL.md).
2. Apps → **Discover Apps** → the **⋮** menu → **Install via YAML**. Name it
   `loomcycle`, paste the file, install.
3. The `loomcycle-migrate` service runs `migrate up` once; the runtime waits for it,
   then serves on `:8787`. Watch the app logs for `loomcycle listening`.

### Route B — catalog app (wizard)

The catalog source is [`deploy/truenas/catalog/`](../deploy/truenas/catalog/)
(`app.yaml`, `questions.yaml`, `ix_values.yaml`, `templates/`). The install form
groups: **Providers & Presets** (multiselect), **Secrets**, **Storage (Postgres)**,
**Runtime Options**, **Network**, **Storage (Datasets)**, and **Advanced
configuration**.

The **Advanced configuration** group exposes every non-secret knob from the env
catalogue as a documented field (blank = the binary default). It is **generated**
from the embedded `.env.insecure.example`, so it never drifts — regenerate it after
changing the env catalogue:

```sh
loomcycle truenas-questions   # emits the env_options block; splice under `questions:`
```

The template wires it with one generic loop (`for key, val in values.env_options`),
so adding a knob to `.env.insecure.example` + regenerating is all it takes — no
per-knob template edit.

> **⚠️ Validate before publishing.** `templates/docker-compose.yaml` uses the TrueNAS
> Jinja2 + `ix-lib` render library, which the catalog CI vendors at build time (it is
> not committed). Render-test it on **your** TrueNAS version and ix-lib release
> before publishing to a train — confirm in particular the **healthcheck exec form**
> (distroless has no shell, so the test must be `["CMD","/usr/local/bin/loomcycle",
> "health"]`, not a shell string) and the storage model. Until then, use **Route A**.

To publish: add `deploy/truenas/catalog/` as `ix-dev/community/loomcycle/` in a
catalog/train git repo (the `truenas/apps` layout), let its CI vendor the library +
generate the `trains/` output, and point TrueNAS at the catalog.

---

## Postgres & migrations

- `LOOMCYCLE_PG_DSN=…` (store; a set DSN selects Postgres),
  `LOOMCYCLE_SQLMEM_PG_DSN=…` (SQL Memory; setting it turns SQL Memory on).
- **Migrations are decoupled from the image deploy.** Route A runs them in a one-shot
  `loomcycle-migrate` init service (`LOOMCYCLE_PG_AUTOMIGRATE=0` on the runtime).
  Route B exposes an **Auto-migrate on boot** toggle (`=1`, default on for a single
  operator) — or turn it off and run `loomcycle migrate up` yourself before deploy.
- TrueNAS dataset snapshots back up `data` + your agent datasets; that's orthogonal
  to loomcycle's own `/v1/_snapshots`. If SQL Memory runs on the sqlite tier (no
  `LOOMCYCLE_SQLMEM_PG_DSN`), each scope under `data/sqlmem/` is two files,
  `<scope>.db` and `<scope>.doc.db` (the documents); a dataset snapshot covers both.
- A dataset snapshot does **not** cover the Postgres databases unless Postgres keeps
  its data in it. Dump both databases and the roles as well, as a superuser:
  [`BACKUP.md`](BACKUP.md#truenas).

## Web search (SearXNG sidecar)

For a free, self-hosted web-search provider, add a **SearXNG sidecar** on the same
compose network as loomcycle — reachable in-network at `http://searxng:8080`, no
host port. It's the same pattern on TrueNAS as anywhere else: a `searxng` service,
a `searxng/settings.yml` with three required knobs (`secret_key`, `limiter: false`,
`formats: [html, json]`), and `search_providers: { searxng: { base_url: … } }` +
`search_priority:` in the overlay. Full recipe + verification: **[`docs/SEARCH.md`](SEARCH.md)**
(the commented sidecar is in [`docker-compose.example.yaml`](../docker-compose.example.yaml)).

## Code execution (workspaces)

> **Removed in v1.172.0.** The `loomcycle-toolbox` image, the `Bash` and `Bashbox` tools, `LOOMCYCLE_BASH_ENABLED`, the `LOOMCYCLE_BASHBOX_FALLBACK_*` variables and the builder sidecar were removed in v1.172.0 (RFC GW P15). Each of those variables, still set, refuses the start with the line to remove. [MIGRATING-FROM-BASH.md](MIGRATING-FROM-BASH.md#upgrading-to-v11720) lists every line to change.

The app runs the **distroless** image, with no shell and no compilers, and agents do not run commands in loomcycle's container. They run them in a workspace on a workspace worker: give the agent the `Workspace` tool with a `workspace` grant, and attach a worker ([WORKSPACES.md](WORKSPACES.md)).

The [browser + workspace variant](../deploy/truenas/INSTALL.md#browser--workspace-variant) ships it ready to use: a `denngubsky/loomcycle-ws-worker` on the **container engine** runs each workspace's commands in a container of its own (the `loomcycle-workspace-browser` session image: Python, Node, git and Chromium) with a read-only root, no capabilities and no network but the runtime's egress routes, and the `dev-workspace` preset supplies `dev/exec`. The paste compose is [`deploy/truenas/docker-compose.browser.yaml`](../deploy/truenas/docker-compose.browser.yaml).

> Every image is also on GHCR as `ghcr.io/denn-gubsky/…` — same build, same digest.
> Reach for it when a Docker Hub pull fails with `toomanyrequests`: the anonymous
> quota is per source IP (per /64 on IPv6), so a whole network shares one, and
> TrueNAS's periodic per-app update checks spend from it.
> [`deploy/truenas/INSTALL.md`](../deploy/truenas/INSTALL.md) has the full recipe.

## Volumes → datasets (RFC AH)

Each agent Volume is **a host dataset mounted into the container** + **a `volumes:`
entry in the overlay** that names it. The mount's in-container path must equal the
overlay entry's `path`:

```
compose:  /mnt/tank/loomcycle/work : /mnt/work        ┐ same in-container path
overlay:  volumes: { work: { path: /mnt/work, mode: rw, default: true } } ┘
```

An agent bound to `work` (or any agent, if `work` is `default: true`) reads/writes
that dataset, confined by RFC AH. With no `default` and no binding, an agent has no
filesystem access. Adding a Volume = a new mount + a new overlay entry + redeploy.
(Route B turns these into repeating form rows — RFC AR Phase 2.) **All mapped
datasets must be `chown`ed to 65532:65532.**

## Presets & secrets

- **Presets** (`LOOMCYCLE_PRESETS`, comma-separated, ordered): `base` for the full
  matrix; add `oauth` or `local` to prepend a provider on top; add `document-agent`
  to register the Document Assistant (needs SQL Memory, so `LOOMCYCLE_SQLMEM_PG_DSN`, + a `middle`
  tier). Browse them with `loomcycle presets` or the Web UI's **Presets** page.
- **Mint tenant tokens from the Web UI** (no shell needed): sign in with the admin
  (root) token, open **Access → Tokens** in the left menu ([`operator-tokens`](../internal/help/builtin/operator-tokens.md)).
  A `substrate:tenant` token has full power inside its tenant. For another person,
  untick `substrate:tenant` (the form ticks it for you). Tick `substrate:user` for
  someone who should only chat and see their own things, or `runs:create`,
  `runs:read`, `channel:publish` and `channel:read` for a teammate who may also
  change the tenant's shared data, so only to someone you trust with it. See
  [what each level can do](../examples/profiles/server/README.md#what-each-token-level-can-do).

## Access control

From v1.122.0, rule lists, groups and bindings say per user or group which agents,
tools, volumes, scopes and definitions a principal may use, with explicit deny over
allow; token scopes stay the ceiling. Set `LOOMCYCLE_ACL` in the compose (Route A)
or the wizard's *Advanced environment options* (Route B):

- `compat` (default) — the scope gates decide, plus any deny you bind. Nothing
  changes until you write a rule.
- `shadow` — the gates decide; each place the rules would answer differently is
  logged and audited as `acl_shadow_diverged`. The paste compose ships with it.
- `enforce` — the rules decide: `403 acl_denied`, or `503 acl_unavailable` when the
  rules cannot be read. Built-in lists reproduce each token class's reach, so
  `enforce` with no rules written behaves like `compat`.

The mode is read at startup, so restart the app after changing it. Write rules in
the Web UI (the **Access** group in the left menu: groups, policies, bindings) or declare `acls:` / `groups:` / `acl_bindings:`
in the overlay (commented example in
[`loomcycle.overlay.example.yaml`](../deploy/truenas/loomcycle.overlay.example.yaml)).
[`INSTALL.md`](../deploy/truenas/INSTALL.md#access-control--rule-lists-groups-and-bindings)
walks through it, including what changes for an existing install; the full
reference is the `LOOMCYCLE_ACL` row in
[CONFIGURATION.md](configuration/operator-tokens.md#9b-multi-tenant-authentication-rfc-l).

## Health & upgrade

- **Health:** the container `HEALTHCHECK` is `loomcycle health` (GETs the unauth
  `/healthz` — distroless has no `curl`). A reverse proxy in front should check
  `/readyz` instead: it answers `503` while the app is starting or its database
  is away. From a shell, `loomcycle health --ready` asks the same.
- **Upgrade:** [back up](BACKUP.md#truenas) first; then bump the image tag → new binary → refreshed embedded presets
  automatically; your form answers / overlay persist. Run `migrate up` (or leave
  auto-migrate on) if the new version bumped the Postgres schema.
- **Existing installs, upgrading to the release that moved settings to the yaml:**
  the compose and the wizard no longer pass `LOOMCYCLE_OLLAMA_LOCAL_NUM_GPU`,
  `LOOMCYCLE_METRICS_ENABLED` or `LOOMCYCLE_METRICS_COLLECT_SYSTEM`, and the runtime
  no longer reads them. An overlay written for an older release has neither
  setting, so add both to the `loomcycle.yaml` on the config dataset **before** you
  start the new image:

  ```yaml
  metrics:
    enabled: true
    collect_system: true

  providers:
    ollama-local:
      options:
        num_gpu: 99        # leave the key out to let Ollama decide
  ```

  With a refreshed compose and the old overlay the app starts with the metrics
  sampler off and no forced GPU offload, and logs nothing about it. With the old
  compose the app does not start, and the boot log names the three variables and
  the yaml key each needs. See [`SETTINGS_MIGRATION.md`](SETTINGS_MIGRATION.md).
- **Operator tokens minted with no pepper** (by a release before v1.119.0, or
  while `LOOMCYCLE_SECRET_KEY` was unset) are refused until rewrapped. The boot log names
  them; review and rewrap inside the running container, which already has the
  server's env and config: `docker exec <loomcycle-container> /usr/local/bin/loomcycle tokens rewrap`
  lists them and writes nothing, then rerun it with `--def-id <def_id>@<fingerprint>`, as the
  listing prints it, for each row you minted (or `--all-listed <digest>` from the listing). See CONFIGURATION.md, "Token pepper".

## Ingress (out of scope)

loomcycle has no built-in TLS. The container binds `0.0.0.0:8787` on the apps
network; front it with your existing tunnel/proxy (the house posture is a Cloudflare
Tunnel — no exposed host ports). The form does not imply a public bind.

## Version pinning

Pin both the **loomcycle image tag** (a release with RFC AQ) and the **TrueNAS
version** you validated against (`app.yaml: annotations.min_scale_version`, set to
`24.10.2.2`). The `questions.yaml`/`app.yaml` schema is stable across Electric Eel →
Fangtooth; the gating field is `lib_version` (the ix-lib render API). Re-validate on
a major TrueNAS upgrade.
