# Server profile

loomcycle as a shared installation: Postgres, traces to an OpenTelemetry
collector, sign-in gates, cloud and local models, and one tenant per team or
customer.

| File | What it holds |
|---|---|
| `loomcycle.yaml` | `presets: [server]`, the dynamic volume and the sign-in gates. Goes in `config/`. |
| `env.insecure.example` | Settings that are not secrets: the addresses, the collector. |
| `env.local.example` | Secret names with empty values, and the release to run. Seven are required. |
| `docker-compose.yaml` | The runtime, a one-shot schema migration, and Postgres. |
| `postgres-init.sh` | Creates the runtime's database role and its two databases, once. |

The `server` preset supplies the rest: the provider matrix, the chat, document
and memory agents, and the metrics sampler. `loomcycle presets show server`
prints it. The yaml selects it with `presets: [server]`; that key is read from
`config/loomcycle.yaml` only, and `LOOMCYCLE_PRESETS`, when set, is used
instead.

## Start

```sh
cp env.insecure.example env.insecure
cp env.local.example env.local && chmod 600 env.local
mkdir -p config data dynamic && cp loomcycle.yaml config/
sudo chown -R 65532:65532 data dynamic        # the runtime's user in the image
```

Fill in `env.local`: the token, the secret key, the two Postgres passwords,
the two database URLs that carry the second one, at least one provider key,
and `LOOMCYCLE_VERSION` (the image tag to run). In `env.insecure`, set
`LOOMCYCLE_PUBLIC_URL` to the address people will use.

```sh
docker compose --env-file env.local up -d
docker compose --env-file env.local exec loomcycle /usr/local/bin/loomcycle doctor
```

Every `docker compose` command takes `--env-file env.local`: compose reads the
file each time, and stops with the name of any required value that is still
empty. The runtime is published on
`127.0.0.1:8787` only: put your reverse proxy or tunnel in front of it.

Sign in at `<LOOMCYCLE_PUBLIC_URL>/ui` by pasting `LOOMCYCLE_AUTH_TOKEN`.

## What you still decide

**Who signs in.** The yaml ships with the token gate alone. For people, pick
one interactive gate and uncomment it in `config/loomcycle.yaml`: `password`
(accounts loomcycle keeps; you send invite links) or `oidc` (your identity
provider). A chat bridge or a website adds one `kind: external` gate; the
bridge is its own service with its own settings, described in
[`packages/bridge-telegram`](../../../packages/bridge-telegram/).

**Tenants.** A tenant is a name carried by a token. Mint one token per person
or service, at one of the levels in
[What each token level can do](#what-each-token-level-can-do).

**Models.** Every provider is wired; one with no key is skipped. To add local
models, set `OLLAMA_BASE_URL` in `env.insecure`; they are tried first.

**Retention.** Nothing is deleted with age until `retention:` in the yaml says
`enabled: true` and names a family with its `max_age`. The block is there,
commented out.

**Memory.** The `memory` agents are loaded, their hourly schedule is not
running: it calls a model for every user with new chats. Uncomment
`scheduled_runs` in the yaml to start it.

**Tools that reach outside.** The bundled chat agents list `Workspace`,
`Write`, `Edit`, `HTTP`, `WebFetch`, `WebSearch` and `Agent` in their tools,
and any user of any tenant may run them. What those tools can do is decided by
the commented lines at the end of `env.insecure`, and each of those is one
switch for the whole server, not per tenant:

- `LOOMCYCLE_HTTP_HOST_ALLOWLIST` is a single list: the hosts every tenant's
  agents may fetch from. Name hosts; `*` lets any user's agent fetch any
  public URL. Private addresses stay blocked either way.
- `LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS=1` lets an agent that an MCP client
  registers ask for `Write`, `Edit` and `Workspace`. On a server those
  clients are remote and hold tenant tokens; leave it off.

No preset can turn any of these on: they exist only in the environment.

`Workspace` does nothing until the yaml sets `workspace:`. On a shared server
run commands on workspace workers on the `container` engine, never
`workspace.mode: local`, whose worker runs commands as the runtime's own
user, able to read its data and secrets (`docs/WORKERS.md`, "Workspace
workers"). The `Bash` and
`Bashbox` tools were removed in v1.172.0.

### What each token level can do

Pick the narrowest level that does the job.

| Level | `--scopes` | Meant for |
|---|---|---|
| Isolated member | `substrate:user` | Someone who should only chat and see their own things |
| Member | `runs:create,runs:read,channel:publish,channel:read` | A teammate you trust with the tenant's shared data |
| Tenant operator | `substrate:tenant` | Whoever runs the tenant |

```sh
docker compose --env-file env.local exec loomcycle \
  /usr/local/bin/loomcycle operator-token create --name alice --tenant example \
  --subject alice --scopes substrate:user
```

The token is printed once. For the other two levels, change `--scopes`. No
level sees another tenant.

**An isolated member** starts runs with the tenant's agents. They see only
their own runs, chats, documents and memory, and manage only their own
credentials. They cannot add agents or other definitions.

**A member** also reads only their own runs and chats, but shares the
tenant's data. A member can:

- read, change and delete the tenant's shared documents and memory;
- add their own agents, skills, teams, MCP servers, hooks, schedules,
  webhooks and volumes;
- use the tenant's stored credentials;
- manage the tenant's channels;
- call the raw model endpoints.

A member is trusted with the tenant's shared data, so give that level only to
people you would trust with it. The
[access control](../../../docs/security/access-control.md) page says what is
protected from members.

**A tenant operator** has full control of the tenant.

> **Warning.** `substrate:tenant` reads every member's runs and chats and
> changes anything in the tenant.

Only a tenant operator (or the server's admin) can manage users, their tokens,
invites, groups and access rules; erase a person's data; set budgets; rule on
the ontology; set the model providers, telemetry, egress routes, outbound
webhooks, app clients, fonts and design systems; use the crypto routes; export
the audit trail; read the change feeds; and run the maintenance jobs.

Access rules can narrow a member further. A `deny` rule holds in the default
`compat` mode and in `enforce` mode
([access control](../../../docs/security/access-control.md)).

People who sign in through a gate get their tenant from the gate's
`identity_map`. Their user's `access_mode` makes them a member (`tenant`) or an
isolated member (`isolated`), not an operator. The one exception is the first
owner of a new tenant at a password gate
([Password gate](../../../docs/configuration/password-gate.md)).

Do not mint a `substrate:admin` token unless you mean it to replace
`LOOMCYCLE_AUTH_TOKEN`: the first one retires it.

## Traces and metrics

Traces are off until you uncomment `OTEL_EXPORTER_OTLP_ENDPOINT` in
`env.insecure` and set it to your collector's address (the example value is a
placeholder). The other standard OpenTelemetry variables work too; a
collector that needs credentials gets them from `OTEL_EXPORTER_OTLP_HEADERS`
in `env.local`. [`examples/observability`](../../observability/) has a
collector with Grafana and Tempo, and wiring for two hosted backends. The
preset's metrics sampler feeds the Web UI's metrics page; `/metrics` serves
Prometheus.

## Upgrading

Take a backup first: restoring it is the only supported way back.
[`docs/BACKUP.md`](../../../docs/BACKUP.md) has the script and the restore. (Dump as
`postgres`, not as `loomcycle`, which cannot read the Documents database.)

Then change `LOOMCYCLE_VERSION` in `env.local` and run `up -d` again. The
`loomcycle-migrate` service applies the new schema before the runtime starts.

## The database role

The runtime does not connect as the Postgres superuser. `postgres-init.sh`
runs once, as the superuser, and creates the role `loomcycle`: not a
superuser, allowed to create roles, owner of the two databases. SQL Memory
needs the create-role right because it makes one login role per scope, each
confined to its own schema. `POSTGRES_PASSWORD` is the superuser's and is used
for that initialisation only; `LOOMCYCLE_DB_PASSWORD` is the runtime role's
and is the one in the two database URLs.

## An external Postgres

Remove the `postgres` service and its `depends_on`, and point both URLs at
your server. Run the SQL in `postgres-init.sh` there as a superuser: it needs
two databases, and the role in `LOOMCYCLE_SQLMEM_PG_DSN` must sign in with a
password and be allowed to create roles (`ALTER ROLE … CREATEROLE`). [`docs/POSTGRES.md`](../../../docs/POSTGRES.md) has the details.
