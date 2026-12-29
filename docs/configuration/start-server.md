# Start: server profile

[All configuration pages](../CONFIGURATION.md)

For a shared installation: Postgres, tokens and sign-in gates, one tenant per team or customer, cloud and local models, traces to an OpenTelemetry collector, and chat bridges. The `server` preset supplies the model routing and the chat, document and memory agents, and turns the process metrics sampler on. It sets no volume, no sign-in gate, no retention and no secret: you set those, in the steps below.

[`examples/profiles/server/`](../../examples/profiles/server/) has every file named here, and a compose file that runs the runtime, the schema migration and Postgres. Its README is the same procedure with the compose commands. The steps below name what has to be set, with or without compose.

**1. Postgres.** The runtime needs two databases, one for the store and one for SQL Memory (which Documents use), and a role that owns both and may create roles. The example's `postgres-init.sh` creates them in the bundled Postgres. On a Postgres of your own, do as a superuser what that file does. It is a `psql` script, not plain SQL: it takes the role's password as a `psql` variable and switches database with `\connect`. Its two `CREATE EXTENSION vector` statements fail on a server that has no pgvector, which is optional. [`POSTGRES.md`](../POSTGRES.md) has the details. Give each deployment its own Postgres cluster for SQL Memory if you can. Scope role names are cluster-wide. A new SQL Memory database derives them from its own installation id, so two deployments on one cluster get different roles. An existing one keeps the legacy names, shared by every deployment, until you stop its servers and run `loomcycle sqlmem migrate-names`. A copied SQL Memory database needs `loomcycle sqlmem new-installation`. If two deployments must share a cluster, give each its own admin role and never a superuser; see [`SQL_MEMORY.md`](../SQL_MEMORY.md#postgres-tier--per-installation-names).

**2. The secrets file** (`env.local` in the example; give it mode `0600`). The minimum is five lines:

```sh
LOOMCYCLE_AUTH_TOKEN=          # the operator's bearer: openssl rand -hex 32
LOOMCYCLE_SECRET_KEY=          # seals stored credentials and sessions: openssl rand -base64 32
LOOMCYCLE_PG_DSN=              # postgres://loomcycle:<password>@<host>:5432/loomcycle
LOOMCYCLE_SQLMEM_PG_DSN=       # postgres://loomcycle:<password>@<host>:5432/loomcycle_sqlmem
ANTHROPIC_API_KEY=             # at least one provider key, unless every model is local
```

A connection string in `LOOMCYCLE_PG_DSN` is what selects Postgres, and one in `LOOMCYCLE_SQLMEM_PG_DSN` is what turns SQL Memory on. The example's compose file requires three more values in the same file, and stops while one is empty: `POSTGRES_PASSWORD`, `LOOMCYCLE_DB_PASSWORD` and `LOOMCYCLE_VERSION` (the image tag to run).

**3. The non-secret environment file** (`env.insecure` in the example). The minimum is four lines:

```sh
LOOMCYCLE_LISTEN_ADDR=0.0.0.0:8787                    # inside a container; the compose file publishes it on 127.0.0.1
LOOMCYCLE_PUBLIC_URL=https://loomcycle.example.com    # the address people reach it at
LOOMCYCLE_CONFIG_DIR=/config                          # the directory that holds loomcycle.yaml
LOOMCYCLE_DATA_DIR=/data
```

The gate declared in step 4 turns the store-backed audit stream on, so the audit trail needs no setting here. The example also sets `LOOMCYCLE_AUDIT_LOG_PATH`, which adds a copy of it as a file.

**4. The yaml** (`loomcycle.yaml` in the config directory). The minimum names the preset, the directory under which the runtime makes volumes, and the gate the operator signs in through:

```yaml
presets: [server]

volumes:
  dynamic:
    path: /mnt/dynamic        # must exist and be writable by the runtime's user
    mode: rw
    dynamic_root: true

auth:
  gates:
    token: { kind: token, label: "Access token" }
```

**5. Migrate, check, start.** With the example's compose file:

```sh
docker compose --env-file env.local up -d
docker compose --env-file env.local exec loomcycle /usr/local/bin/loomcycle doctor
```

The compose file applies the schema in a service of its own before the runtime starts. Without compose, give the process both environment files and run the same three steps yourself:

```sh
loomcycle migrate up     # applies the schema of the main database
loomcycle doctor         # must end with `0 failures`
loomcycle
```

**6. Sign in** at `<LOOMCYCLE_PUBLIC_URL>/ui` by pasting `LOOMCYCLE_AUTH_TOKEN`.

**7. Set up the backup** before people use it: both databases and the roles (as the Postgres superuser), the files, and a copy of the secrets file kept elsewhere. [`BACKUP.md`](../BACKUP.md#server-profile-postgres-in-compose) has a script, the restore, and how to go back after an upgrade.

What the server profile leaves for you to decide:

| Decision | Set | Details |
|---|---|---|
| Who signs in | One interactive gate under `auth.gates`: `password` or `oidc` | [Web UI sign-in](web-ui-sign-in.md#web-ui-sign-in--sessions-authmode-and-gates-rfc-fa) |
| Tenants | A tenant is a name carried by a token. Mint one token per person or service with `loomcycle operator-token create` (`substrate:user` for someone who should only see their own things, member scopes for a teammate; `substrate:tenant` is full power inside the tenant), or declare a fixed one under `principals:` | [9b](operator-tokens.md#9b-multi-tenant-authentication-rfc-l) |
| How many runs one person may have at once | `concurrency.max_concurrent_runs_per_user` in the yaml. There is no such cap by default, so on a server with several people one person can start enough working runs to use every slot (`max_concurrent_runs`, 8). Set it below `max_concurrent_runs`. A person's open chats count too, also while they are idle and after the browser tab is closed, until they end, so leave room for those | [Fairness](../../internal/help/builtin/fairness.md) |
| Chat bridges | One `kind: external` gate per bridge; each bridge is a service of its own with its own settings | [External gate](external-gate.md#external-gate--kind-external-rfc-fa-p4), [`packages/bridge-telegram`](../../packages/bridge-telegram/) |
| Models | A key in the secrets file for each cloud provider; `OLLAMA_BASE_URL` for local models, which are then tried first in the low and middle tiers (the high tier has no local candidate) | [`PROVIDERS.md`](../PROVIDERS.md), [6b](local-models.md#6b-local-models-ollama--configuring--slow-model-advice) |
| Traces | `OTEL_EXPORTER_OTLP_ENDPOINT` in the non-secret environment file; collector credentials in `OTEL_EXPORTER_OTLP_HEADERS` in the secrets file | [Observability](observability.md#observability) |
| Metrics | Nothing for the Web UI's metrics page (the preset turns the sampler on). `/metrics` serves Prometheus with the token; `LOOMCYCLE_METRICS_LISTEN` adds an unauthenticated scrape listener | [Scraping /metrics](observability.md#scraping-metrics) |
| What is deleted with age | A `retention:` block in the yaml. Chats, old definition versions and memory are kept until it says `enabled: true` and names a family with its `max_age`. Four things are deleted whatever the block says: per-call usage rows are rolled up into daily totals after 30 days, consumed consolidation-queue rows after 7 days, process metrics samples after 7 days (the preset turns the sampler on), and unreachable chunk references hourly (`LOOMCYCLE_DEADLINK_GC`, on by default) | [9m](retention.md#9m-retention--what-is-deleted-with-age-retention) |
| Durable memory | `scheduled_runs.memory-consolidation.enabled: true` in the yaml. The agents are loaded; their hourly schedule is off | [`MEMORY-ARCHITECTURE.md`](../MEMORY-ARCHITECTURE.md) |
| Whose provider keys a tenant's runs spend | `LOOMCYCLE_OPERATOR_KEY_RESTRICTION=1` confines a tenant to the keys it supplied itself. It is off by default, so every tenant's runs use your provider keys | [`CREDENTIALS.md`](../CREDENTIALS.md) |
| Who may store JavaScript | Nothing: once there has been more than one principal, only you, the operator, may store code agents and code hooks. `LOOMCYCLE_CODEJS_AUTHORING=tenant` lets tenant operators do it too; a body they write runs inside the shared process | [Who may store code](operator-tokens.md#who-may-store-code) |
| A reverse proxy in front | `auth.trusted_proxies` in the yaml. The limits on sign-in count per client address, and without this every person has the proxy's address: one person's wrong passwords or tokens then block the others. The server and `loomcycle doctor` warn when they can tell | [The client address behind a proxy](password-gate.md) |
| Whether traffic recorded today stays closed later | The proxy and the database connection, in [Recorded traffic](#recorded-traffic) below | |
| A proxy that limits how long a response may take | Nothing to set; choose how runs are started. A run started with `POST /v1/runs` and not interactive streams its answer to that request and is cancelled when its client goes away, by design, so a run that takes longer than the proxy's limit is cut off. Start a long run so it outlives the request: `interactive: true` (or `review: true`) on `POST /v1/runs` runs it in the background, and `GET /v1/runs/{run_id}/stream` attaches to it again; over MCP, `spawn_runs` with `mode: "detach"` returns at once and `get_run` reads the run later. A session whose run was cut off mid-tool-call continues normally: its next turn answers the cancelled calls | [`MCP_SERVER.md`](../MCP_SERVER.md) |
| Access-control rules | `LOOMCYCLE_ACL=shadow`, then `enforce` once the log is quiet | [Config-declared access control](access-control.md#config-declared-access-control-rfc-ey) |
| What the agents' tools may reach | `LOOMCYCLE_HTTP_HOST_ALLOWLIST` for web access. On a server with more than one tenant, run commands only on workspace workers with the `container` engine | [`WORKSPACES.md`](../WORKSPACES.md), [`TOOLS.md`](../TOOLS.md) |
| More than one replica | `LOOMCYCLE_REPLICA_ID` on each process | [`MULTI-REPLICA.md`](../MULTI-REPLICA.md) |

## Recorded traffic

Someone who records encrypted traffic today could open it once a large quantum computer exists. TLS 1.3 with a hybrid key exchange (`X25519MLKEM768`) closes that. loomcycle's own calls to providers and MCP servers offer it already, and the worker link uses it. Two connections depend on your deployment.

**The proxy in front.** It ends the browser's TLS, so it decides. If it reaches loomcycle over a network, as Cloudflare does, that second connection needs the hybrid too, so check both addresses.

| Proxy | Hybrid key exchange |
|---|---|
| Caddy | On by default from 2.10 |
| Traefik | On by default in current versions. A `curvePreferences` list of your own replaces the default, so it must name `X25519MLKEM768` |
| nginx | On by default with OpenSSL 3.5 or later and TLS 1.3. An `ssl_ecdh_curve` list without `X25519MLKEM768` turns it off, with no warning |
| AWS Application or Network Load Balancer | Only with a security policy that has `PQ` in its name, such as `ELBSecurityPolicy-TLS13-1-2-Res-PQ-2025-09` |
| Cloudflare | On for visitors that offer it. Its connection to your server uses it only if your server supports it |

A distribution's own package may be built without it, so check the running server (OpenSSL 3.5 or later):

```sh
openssl s_client -connect loomcycle.example.com:443 -servername loomcycle.example.com </dev/null 2>/dev/null | grep -E 'group|Temp Key'
# Negotiated TLS1.3 group: X25519MLKEM768   the hybrid is on
# Peer Temp Key: X25519, 253 bits           it is off
# (nothing)                                 the connection failed
```

**Postgres on another host.** Set `sslmode=verify-full` in both connection strings, with `sslrootcert` when the server's certificate is not from a public authority. `sslmode=require` encrypts but does not check who answers, so anyone between the two hosts can pose as the database. Postgres does not use the hybrid key exchange by default. From Postgres 18, on OpenSSL 3.5 or later, turn it on in `postgresql.conf` and reload:

```ini
ssl_groups = 'X25519MLKEM768:X25519:prime256v1'
```

Check it with the command above, adding `-starttls postgres` and the database's address and port. Read the server's log after the reload: with an older OpenSSL the setting is refused there, and Postgres would not start again with it.
