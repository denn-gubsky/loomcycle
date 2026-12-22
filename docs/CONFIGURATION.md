# Configuration

This guide has two parts. The opening gets an instance running and says where each setting lives. The reference after it (sections 0 to 11) documents every setting in detail.

| You want to | Read |
|---|---|
| Run loomcycle for yourself, on one machine | [Start: personal profile](#start-personal-profile) |
| Run a shared installation | [Start: server profile](#start-server-profile) |
| Know whether a setting is an environment variable or a yaml key | [Where each setting lives](#where-each-setting-lives) |
| Know which value applies when a setting is given twice | [When a setting is in both the environment and the yaml](#when-a-setting-is-in-both-the-environment-and-the-yaml) |
| Know which file holds your secrets | [The secrets file](#the-secrets-file) |
| Upgrade from a release that read more environment variables | [`SETTINGS_MIGRATION.md`](SETTINGS_MIGRATION.md) |

Four terms are used with one meaning throughout:

- A **preset** is a named stack of yaml config built into the binary. `loomcycle presets` lists the presets, and `loomcycle presets show <name>` prints one.
- A **profile** is one of the two presets that stand for a whole installation: `personal` and `server`. Each has a start page below and a directory of ready files under [`examples/profiles/`](../examples/profiles/).
- A **plane** is one of the two places a setting can live: the environment, or the yaml config.
- **The secrets file** is the environment file that holds your secrets. Its name depends on how you installed loomcycle; [The secrets file](#the-secrets-file) lists the names.

## Start: personal profile

For one person on one machine. The store is SQLite, the server listens on `127.0.0.1:8787`, and the models are local (Ollama), cloud, or both. The `personal` preset supplies the model routing and four agents: `chat/medium`, `chat/local`, `chat/local-small` and `doc/manager` (the document agent).

Do these in order.

**1. Write the config and the secrets file.**

```sh
loomcycle init
```

This writes two files to `~/.config/loomcycle/`: `loomcycle.yaml`, and the secrets file `auth.env` (mode `0600`) with a generated `LOOMCYCLE_AUTH_TOKEN`. loomcycle finds both without a flag. The yaml has one active line, and that line is the whole minimum yaml:

```yaml
presets: [personal]
```

Everything else in the file is commented out and is yours to turn on. Anything you write there is merged over the preset, key by key.

**2. Give it a model.** One of these, or both:

- **A cloud key.** Add one line to the secrets file: `ANTHROPIC_API_KEY=…`, or the `OPENAI_API_KEY`, `DEEPSEEK_API_KEY` or `GEMINI_API_KEY` line. A provider with no key is skipped.
- **Local models.** Run [Ollama](https://ollama.com) on `http://localhost:11434` and pull a model that the preset's patterns match (`loomcycle presets show local` lists the patterns). If your Ollama is at another address, set `OLLAMA_BASE_URL` in your shell profile.

With both, local models are tried first and the cloud is the fallback. The minimum secrets file is therefore two lines:

```sh
# ~/.config/loomcycle/auth.env
LOOMCYCLE_AUTH_TOKEN=          # written by init
ANTHROPIC_API_KEY=             # or another provider's key; no key line at all with Ollama
```

**3. Decide where the data goes.** Unless you set `LOOMCYCLE_DATA_DIR`, the SQLite store is created in `./data`, relative to the directory you start `loomcycle` in. To have one store whatever directory you start from, set an absolute path in your shell profile, for example `export LOOMCYCLE_DATA_DIR="$HOME/loomcycle-data"`.

**4. Check, then start.**

```sh
loomcycle doctor     # config, storage, port, and which provider keys are set
loomcycle            # starts on 127.0.0.1:8787
```

`loomcycle doctor` must end with `0 failures`. A provider with no key is a warning, not a failure.

**5. Open the Web UI** at <http://127.0.0.1:8787/ui>, paste the token from the secrets file, and start a chat with `chat/medium`.

With `loomcycle init --no-token` in step 1 there is no token and no secrets file: the server accepts every caller, which it allows only on a loopback address. It still refuses a request a web page sends from another site, a request for a host name that is not this server's, and a write that is not `application/json` ([`SECURITY.md`](../SECURITY.md)).

The profile turns on nothing that reaches outside the runtime. Each of these is something you add yourself:

| To add | Set | Details |
|---|---|---|
| Files for the agents | A `volumes:` entry in `loomcycle.yaml` that names a directory | [9d](#9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah) |
| Web access | `LOOMCYCLE_HTTP_HOST_ALLOWLIST` in the environment, and `BRAVE_API_KEY` in the secrets file for search | [`TOOLS.md`](TOOLS.md), [`SEARCH.md`](SEARCH.md) |
| A shell | `workspace.mode: local` in `loomcycle.yaml`, and the `Workspace` tool with a `workspace` grant for the agent. Commands run on this machine as your user, which is not a sandbox. (`Bash` and `Bashbox` were removed in v1.172.0.) | [`WORKSPACES.md`](WORKSPACES.md) |
| A larger local context window | `providers.ollama-local.options.num_ctx` in `loomcycle.yaml` | [6b](#6b-local-models-ollama--configuring--slow-model-advice) |
| Durable memory | `presets: [personal, memory]`, and `scheduled_runs.memory-consolidation.enabled: true` | [`MEMORY-ARCHITECTURE.md`](MEMORY-ARCHITECTURE.md) |
| Postgres instead of SQLite | Three things. `LOOMCYCLE_PG_DSN` in the secrets file selects Postgres. `LOOMCYCLE_SQLMEM_PG_DSN`, the connection string of a second database, keeps SQL Memory and Documents on; without it they are off on Postgres. The schema is not applied at start, and the server stops on an empty database: run `loomcycle migrate up --config ~/.config/loomcycle/loomcycle.yaml` once (with `--config` the command reads the secrets file beside that yaml; without it, it reads the connection string from the environment only), or set `LOOMCYCLE_PG_AUTOMIGRATE=1` | [`POSTGRES.md`](POSTGRES.md) |

[`examples/profiles/personal/`](../examples/profiles/personal/) has the same configuration as three files to copy, for running from a directory of your own with `--config`.

## Start: server profile

For a shared installation: Postgres, tokens and sign-in gates, one tenant per team or customer, cloud and local models, traces to an OpenTelemetry collector, and chat bridges. The `server` preset supplies the model routing and the chat, document and memory agents, and turns the process metrics sampler on. It sets no volume, no sign-in gate, no retention and no secret: you set those, in the steps below.

[`examples/profiles/server/`](../examples/profiles/server/) has every file named here, and a compose file that runs the runtime, the schema migration and Postgres. Its README is the same procedure with the compose commands. The steps below name what has to be set, with or without compose.

**1. Postgres.** The runtime needs two databases, one for the store and one for SQL Memory (which Documents use), and a role that owns both and may create roles. The example's `postgres-init.sh` creates them in the bundled Postgres. On a Postgres of your own, do as a superuser what that file does. It is a `psql` script, not plain SQL: it takes the role's password as a `psql` variable and switches database with `\connect`. Its two `CREATE EXTENSION vector` statements fail on a server that has no pgvector, which is optional. [`POSTGRES.md`](POSTGRES.md) has the details. Give each deployment its own Postgres cluster for SQL Memory if you can. Scope role names are cluster-wide. A new SQL Memory database derives them from its own installation id, so two deployments on one cluster get different roles. An existing one keeps the legacy names, shared by every deployment, until you stop its servers and run `loomcycle sqlmem migrate-names`. A copied SQL Memory database needs `loomcycle sqlmem new-installation`. If two deployments must share a cluster, give each its own admin role and never a superuser; see [`SQL_MEMORY.md`](SQL_MEMORY.md#postgres-tier--per-installation-names).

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

What the server profile leaves for you to decide:

| Decision | Set | Details |
|---|---|---|
| Who signs in | One interactive gate under `auth.gates`: `password` or `oidc` | [Web UI sign-in](#web-ui-sign-in--sessions-authmode-and-gates-rfc-fa) |
| Tenants | A tenant is a name carried by a token. Mint one token per person or service with `loomcycle operator-token create`, or declare a fixed one under `principals:` | [9b](#9b-multi-tenant-authentication-rfc-l) |
| Chat bridges | One `kind: external` gate per bridge; each bridge is a service of its own with its own settings | [External gate](#external-gate--kind-external-rfc-fa-p4), [`packages/bridge-telegram`](../packages/bridge-telegram/) |
| Models | A key in the secrets file for each cloud provider; `OLLAMA_BASE_URL` for local models, which are then tried first in the low and middle tiers (the high tier has no local candidate) | [`PROVIDERS.md`](PROVIDERS.md), [6b](#6b-local-models-ollama--configuring--slow-model-advice) |
| Traces | `OTEL_EXPORTER_OTLP_ENDPOINT` in the non-secret environment file; collector credentials in `OTEL_EXPORTER_OTLP_HEADERS` in the secrets file | [Observability](#observability) |
| Metrics | Nothing for the Web UI's metrics page (the preset turns the sampler on). `/metrics` serves Prometheus with the token; `LOOMCYCLE_METRICS_LISTEN` adds an unauthenticated scrape listener | [Scraping /metrics](#scraping-metrics) |
| What is deleted with age | A `retention:` block in the yaml. Chats, old definition versions and memory are kept until it says `enabled: true` and names a family with its `max_age`. Four things are deleted whatever the block says: per-call usage rows are rolled up into daily totals after 30 days, consumed consolidation-queue rows after 7 days, process metrics samples after 7 days (the preset turns the sampler on), and unreachable chunk references hourly (`LOOMCYCLE_DEADLINK_GC`, on by default) | [9m](#9m-retention--what-is-deleted-with-age-retention) |
| Durable memory | `scheduled_runs.memory-consolidation.enabled: true` in the yaml. The agents are loaded; their hourly schedule is off | [`MEMORY-ARCHITECTURE.md`](MEMORY-ARCHITECTURE.md) |
| Whose provider keys a tenant's runs spend | `LOOMCYCLE_OPERATOR_KEY_RESTRICTION=1` confines a tenant to the keys it supplied itself. It is off by default, so every tenant's runs use your provider keys | [`CREDENTIALS.md`](CREDENTIALS.md) |
| A reverse proxy in front | `auth.trusted_proxies` in the yaml. Sign-in throttling counts per client address, and without this every person has the proxy's address | [Web UI sign-in](#web-ui-sign-in--sessions-authmode-and-gates-rfc-fa) |
| A proxy that limits how long a response may take | Nothing to set; choose how runs are started. A run started with `POST /v1/runs` and not interactive streams its answer to that request and is cancelled when its client goes away, by design, so a run that takes longer than the proxy's limit is cut off. Start a long run so it outlives the request: `interactive: true` (or `review: true`) on `POST /v1/runs` runs it in the background, and `GET /v1/runs/{run_id}/stream` attaches to it again; over MCP, `spawn_runs` with `mode: "detach"` returns at once and `get_run` reads the run later. A session whose run was cut off mid-tool-call continues normally: its next turn answers the cancelled calls | [`MCP_SERVER.md`](MCP_SERVER.md) |
| Access-control rules | `LOOMCYCLE_ACL=shadow`, then `enforce` once the log is quiet | [Config-declared access control](#config-declared-access-control-rfc-ey) |
| What the agents' tools may reach | `LOOMCYCLE_HTTP_HOST_ALLOWLIST` for web access. On a server with more than one tenant, run commands only on workspace workers with the `container` engine | [`WORKSPACES.md`](WORKSPACES.md), [`TOOLS.md`](TOOLS.md) |
| More than one replica | `LOOMCYCLE_REPLICA_ID` on each process | [`MULTI-REPLICA.md`](MULTI-REPLICA.md) |

## Where each setting lives

Each setting has one plane. The rule:

- **The environment** holds secrets (keys, tokens, database connection strings), what identifies this process on this host (listen addresses, directories, public URLs, the replica id), and security gates. A security gate is a switch that decides what the runtime may do or whom it admits, and that only the environment can set: it has no yaml form, so no config file and no preset can change one. Most gates open something and are off unless you set them; some tighten (`LOOMCYCLE_AUTH_MODE`, `LOOMCYCLE_ACL`, `LOOMCYCLE_OPERATOR_KEY_RESTRICTION`, `LOOMCYCLE_LIMITS_ENFORCE`). The table says so where a default is on.
- **The yaml config** holds policy and tuning: routing, agents, retention, concurrency, provider options, timeouts. Policy is the same on every replica, can be reviewed, and can be carried by a preset. A few tuning values are still variables with no yaml key, for example `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT`, `LOOMCYCLE_BATCH_JOIN_TIMEOUT` and `LOOMCYCLE_MAX_CONSOLIDATION_TARGETS`; [9l](#9l-environment-variable-reference--knobs-not-covered-above) lists them.
- **Nothing** holds a value that no deployment needed to change. It is a constant of the runtime, listed under [Fixed limits](#fixed-limits).

Some settings are **inferred**: the runtime decides them from another setting, and there is nothing to switch on.

The table says, for each area, what is set in which plane and what is inferred. It names the main variables and keys of each area, not every one: the full list of variables is in [9l](#9l-environment-variable-reference--knobs-not-covered-above) and in the annotated `.env.insecure.example`, and the section linked in the first column documents the yaml keys.

| Area | Environment | Yaml | Inferred |
|---|---|---|---|
| Config files and presets ([9e](#9e-config-layering--stacking-multiple-config-files-rfc-an), [9f](#9f-embedded-presets--bundles-rfc-aq)) | `LOOMCYCLE_CONFIG_DIR`, `LOOMCYCLE_PRESETS`, `LOOMCYCLE_CONFIG_STRICT`, `LOOMCYCLE_NO_DEFAULT_PROVIDERS`; the `--config` and `--preset` flags | `presets:`, in the primary config file only | With no `--config` and no yaml file in `LOOMCYCLE_CONFIG_DIR`, `loomcycle.yaml` is looked for in the working directory, then in `$XDG_CONFIG_HOME/loomcycle/`, then in `~/.config/loomcycle/` |
| Listeners and addresses | `LOOMCYCLE_LISTEN_ADDR`, `LOOMCYCLE_GRPC_ADDR`, `LOOMCYCLE_METRICS_LISTEN`, `LOOMCYCLE_PUBLIC_URL` | none | none |
| Authentication ([9b](#9b-multi-tenant-authentication-rfc-l)) | `LOOMCYCLE_AUTH_TOKEN`, `LOOMCYCLE_SECRET_KEY`, the variables that `token_env` and `client_secret_env` keys name; gates: `LOOMCYCLE_AUTH_MODE`, `LOOMCYCLE_ALLOW_OPEN_MODE` | `auth:` (`mode`, `gates`, `clients`, `login_origins`, `trusted_proxies`), `principals:` | Open mode (every caller accepted) when no token, principal or admin token exists; allowed on a loopback address only |
| Access control | Gates: `LOOMCYCLE_ACL`, `LOOMCYCLE_OPERATOR_KEY_RESTRICTION`, `LOOMCYCLE_LIMITS_ENFORCE` | `acls:`, `groups:`, `acl_bindings:`, `acl_modes:` | none |
| Providers and routing (sections [1](#1-the-four-resolution-axes-overview) to [8](#8-conflict-resolution--what-wins-when), [`PROVIDERS.md`](PROVIDERS.md)) | Provider keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `DEEPSEEK_API_KEY`, `GEMINI_API_KEY`, `OLLAMA_API_KEY`); endpoints (`OLLAMA_BASE_URL`); `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` | `providers:` (with each provider's `options`), `models:`, `tiers:`, `provider_priority:`, `user_tiers:`, `timeout_scaling:`, `pricing:`, `decision:` | A provider whose key is not set is skipped |
| Agents, skills and help topics ([7](#7-agent-md-frontmatter-reference)) | Directories: `LOOMCYCLE_AGENTS_ROOT`, `LOOMCYCLE_SKILLS_ROOT`, `LOOMCYCLE_HELP_ROOT`, `LOOMCYCLE_CODE_AGENTS_ROOT` | `agents:`, `skills:`, `defaults:` | When `LOOMCYCLE_CONFIG_DIR` is set, its `agents/`, `skills/` and `help/` subdirectories are used where they exist and the variable is unset. A variable set to the empty string declines that. A `loomcycle.yaml` found by discovery brings no such directories |
| Storage ([`POSTGRES.md`](POSTGRES.md)) | `LOOMCYCLE_PG_DSN`, `LOOMCYCLE_DATA_DIR`, `LOOMCYCLE_PG_AUTOMIGRATE`, the Postgres pool sizes | `storage:` (`backend` pins the store) | The store is Postgres when a connection string is set, SQLite otherwise |
| SQL Memory and Documents ([`SQL_MEMORY.md`](SQL_MEMORY.md)) | `LOOMCYCLE_SQLMEM_PG_DSN`, `LOOMCYCLE_SQLMEM_ROOT`; data-keeping settings such as `LOOMCYCLE_SQLMEM_SCOPE_TTL_MS` (off by default; each also has a `storage.sqlmem_*` key) | `storage.sqlmem_*` (query limits; `sqlmem_enabled: false` turns it off) | On with a SQLite store; on with a Postgres store when the SQL Memory connection string is set |
| Memory ([`MEMORY-ARCHITECTURE.md`](MEMORY-ARCHITECTURE.md)) | Gates: `LOOMCYCLE_MEMORY_TRACE_INDEX`, `LOOMCYCLE_MEMORY_CHANGES_ENABLED`, `LOOMCYCLE_PGVECTOR_ENABLED`. Not a gate: `LOOMCYCLE_DEADLINK_GC`, the collection of unreachable chunk references, which is `on` by default | `memory:` (`embedder`, `projection`, `fulltext`), `memory_backends:`, `change_subscriptions:`, `document_sources:` | none |
| Retention ([9m](#9m-retention--what-is-deleted-with-age-retention)) | `LOOMCYCLE_AUDIT_RETENTION_DAYS` and `LOOMCYCLE_METRICS_RETENTION_DAYS` only | `retention:` | The retention sweeper deletes nothing until `retention.enabled` is `true`. The usage rollup (`retention.usage_detail.max_age`, 30 days) and the fixed housekeeping of [9l](#9l-environment-variable-reference--knobs-not-covered-above) run whatever it says |
| Concurrency and run limits | Sizes that follow the host: `LOOMCYCLE_MAX_REQUEST_BYTES`, `LOOMCYCLE_AUDIO_MAX_INFLIGHT`; the default run rate, `LOOMCYCLE_RUN_RATE_PER_MINUTE` | `concurrency:` | none |
| Traces and logs ([Observability](#observability)) | The standard `OTEL_*` variables, `LOOMCYCLE_LOG_LEVEL`, `LOOMCYCLE_LOG_FORMAT`, `LOOMCYCLE_ENVIRONMENT`; gate: `LOOMCYCLE_TENANT_TELEMETRY` | `observability:` (per-tenant sampler ratios, the hosts a tenant's collector may name) | Tracing is on when `OTEL_EXPORTER_OTLP_ENDPOINT` is set |
| Process metrics | `LOOMCYCLE_METRICS_LISTEN`, `LOOMCYCLE_METRICS_RETENTION_DAYS` | `metrics:` (`enabled`, `collect_system`, `sample_interval`) | none |
| Audit ([Audit trail](#audit-trail)) | `LOOMCYCLE_AUDIT_STORE`, `LOOMCYCLE_AUDIT_LOG_PATH`, `LOOMCYCLE_AUDIT_RETENTION_DAYS` | none | The store-backed audit stream is on when a sign-in gate, strict mode, a `LOOMCYCLE_ACL` other than `compat`, or more than one principal is configured |
| Triggers: schedules, webhooks, A2A | `LOOMCYCLE_SCHEDULER_TICK_SECONDS`, `LOOMCYCLE_A2A_SERVER_CARD`; gates: `LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED`, `LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST`, `LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST` | `scheduled_runs:`, `webhooks:`, `channels:`, `channel_listen:` ([9q](#9q-channel-listening-channel_listen)), `a2a_server_cards:`, `a2a_agents:` | The scheduler and the webhook receiver always run. A2A is served when `LOOMCYCLE_A2A_SERVER_CARD` names a card |
| Files ([9d](#9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah), [`WORKSPACES.md`](WORKSPACES.md)) | Gates: `LOOMCYCLE_GIT_SOURCE_HOSTS`, `LOOMCYCLE_GIT_PUSH_HOSTS` | `volumes:` | An agent with no volume has no disk access. Commands run only in a workspace: `Bash`, `Bashbox` and their variables were removed in v1.172.0, and a variable still set refuses the start ([`MIGRATING-FROM-BASH.md`](MIGRATING-FROM-BASH.md#environment-variables)) |
| Outbound network ([`TOOLS.md`](TOOLS.md)) | Gates: `LOOMCYCLE_HTTP_HOST_ALLOWLIST`, `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`, `LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE`; search keys such as `BRAVE_API_KEY` | `search_providers:` (with per-provider `defaults:`, see [`SEARCH.md`](SEARCH.md)), `search_priority:`, `hooks.private_host_allowlist` | With no allowlist the HTTP tools reach no host |
| MCP servers ([`MCP_INTEGRATION.md`](MCP_INTEGRATION.md)) | Gates: `LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS`, `LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO` (both off by default), `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS` (on by default) | `mcp_servers:`, `local_api:` | none |
| Hooks, interruptions and context plugins | none | `hooks:`, `interruption:`, `context_plugins:` | none |
| Teams ([9o](#9o-teams-in-the-configuration-teams)) | none | `teams:` | none |
| Speech, transcription and conversion ([9h](#9h-transcription--ocr-and-speech-to-text), [9i](#9i-speech--text-to-speech), [9n](#9n-conversion-workers-conversion)) | `LOOMCYCLE_AUDIO_MAX_INFLIGHT` | `transcription:`, `speech:`, `conversion:`, `worker_endpoint:`, `workspace:` | none |
| Cluster ([`MULTI-REPLICA.md`](MULTI-REPLICA.md)) | `LOOMCYCLE_REPLICA_ID`, `LOOMCYCLE_REPLICAS_STALE_AFTER_MS`, `LOOMCYCLE_HEARTBEAT_STALE_MS` | none | Cluster mode is on when `LOOMCYCLE_REPLICA_ID` is set |

A row with entries in both planes does not mean a setting is given twice: the two columns hold different settings of the same area. The few settings that do exist in both planes are listed next.

### When a setting is in both the environment and the yaml

**The environment wins.** A variable that is set replaces the yaml's value, so one yaml can serve several hosts and a secret can stay out of it. A variable that is empty is not set. (The three content-root variables of the table above have no yaml form and differ here: set to the empty string, one declines the default directory.)

There are two exceptions:

1. **`auth.mode` takes the stricter** of the yaml's value and `LOOMCYCLE_AUTH_MODE`, so neither plane can lower the other.
2. **A provider's endpoint is taken from the yaml.** A yaml `providers.<id>.base_url` is used in place of that provider's variable (`OLLAMA_BASE_URL`, `OLLAMA_CLOUD_BASE_URL`, `DEEPSEEK_BASE_URL`, `GEMINI_BASE_URL`), which supplies the endpoint only when the yaml names none.

These are the settings that have both forms:

| Yaml key | Variable | When both are set |
|---|---|---|
| `presets:` | `LOOMCYCLE_PRESETS`, and the `--preset` flag | the flag, else the variable; the yaml's list is then not layered, and an advisory names both when they would give different stacks |
| `storage.pg_dsn`, `storage.pg_max_open_conns`, `storage.pg_min_idle_conns` | `LOOMCYCLE_PG_DSN`, `LOOMCYCLE_PG_MAX_OPEN_CONNS`, `LOOMCYCLE_PG_MIN_IDLE_CONNS` | the variable |
| `storage.pg_automigrate` | `LOOMCYCLE_PG_AUTOMIGRATE` | the variable: `1` on, `0` off; any other non-empty value stops the load |
| `storage.sqlmem_root`, `sqlmem_pg_dsn`, `sqlmem_quota_bytes`, `sqlmem_audit_mode`, `sqlmem_scope_ttl_ms`, `sqlmem_total_max_bytes`, `sqlmem_shared_schemas` | the `LOOMCYCLE_SQLMEM_*` variable of the same name | the variable |
| `providers.ollama-local.options.num_ctx` | `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` | the variable; boot reports it when the two differ |
| `auth.mode` | `LOOMCYCLE_AUTH_MODE` | exception 1: the stricter of the two; an advisory (boot, `validate`, `doctor`, reload) says which one decided when they differ, and `validate` prints the mode in force with its source |
| `providers.<id>.base_url` | the provider's `*_BASE_URL` variable | exception 2: the yaml |

For the numeric variables above, a value that is not a number is not set either: the yaml's value (or the default) stays.

Every other setting has one plane. The settings that used to have a variable beside a yaml key (retention, provider options, timeout scaling, concurrency, the embedder limits, the two `hooks:` lists) are yaml-only now. A variable for one of them that is still set is reported at boot, and stops the boot when it is set to something other than the default while the yaml does not name its key (for the two `hooks:` lists: when it names an entry the yaml list lacks). [`SETTINGS_MIGRATION.md`](SETTINGS_MIGRATION.md) has the rule and the table of variables.

Inside the yaml plane, files are layered and a later layer wins: the presets first, then every `*.yaml` in `LOOMCYCLE_CONFIG_DIR`, then each `--config` file in the order given. [9e](#9e-config-layering--stacking-multiple-config-files-rfc-an) has the merge rule.

## The secrets file

The secrets file is an environment file: lines of `NAME=value`, given to the loomcycle process as environment variables. It holds what must not be in a file that is reviewed, shared or committed: provider keys, `LOOMCYCLE_AUTH_TOKEN`, `LOOMCYCLE_SECRET_KEY`, database connection strings, collector credentials, and the values of the variables that your yaml names in keys such as `token_env`. Keep it readable by its owner only (mode `0600`) and out of version control. The yaml should never hold a secret: a key that needs one names the variable. Two keys do accept a literal connection string, `storage.pg_dsn` and `storage.sqlmem_pg_dsn`; use `LOOMCYCLE_PG_DSN` and `LOOMCYCLE_SQLMEM_PG_DSN` instead.

The file has a different name in each install path, for historical reasons. The content and the rule are the same in all of them.

| Install path | The secrets file | Who reads it | Non-secret environment file beside it |
|---|---|---|---|
| `loomcycle init` with the personal profile, or `init --with-token` (a Homebrew or downloaded binary) | `auth.env`, beside `loomcycle.yaml` | loomcycle itself. The server and the commands that load the config read it at start, and set only the variables the environment does not already set | none; use your shell profile |
| [`examples/profiles/personal/`](../examples/profiles/personal/) | `env.local` | Your shell, before you start loomcycle: `set -a; . ./env.local; set +a` | `env.insecure` |
| [`examples/profiles/server/`](../examples/profiles/server/) | `env.local` | Docker Compose, with `--env-file env.local` on every command; the compose file passes each secret to the container by name | `env.insecure` |
| A source checkout, started with `loomcycle.sh` or `loomcycle-mcp.sh` | `.env.local` | The launcher script, which sources it after `.env.insecure` | `.env.insecure` |
| `docker-compose.example.yaml`, [`examples/cluster/`](../examples/cluster/) | `.env` | Docker Compose: automatically when the file is beside the compose file, otherwise with `--env-file` | none |
| The cloud deployment kit, `cloud-deployment/` | `.env.secure` | `make`, which passes it to Docker Compose with `--env-file` | `.env.insecure` |
| The TrueNAS app, [`deploy/truenas/`](../deploy/truenas/) | `loomcycle.secrets.env` | Docker, through the compose file's `env_file:` entry | the app's own settings |

`auth.env` is the only one of these files that loomcycle reads itself. In every other install path the file is read by a shell, a launcher script or Docker, and loomcycle sees only the resulting environment. Any supervisor that can set environment variables can take that role: a systemd `EnvironmentFile=`, a container secret store, a CI secret store.

[9c](#9c-environment-files--secrets-vs-config-envlocal--envinsecure) describes the two-file layout of a source checkout in detail, and how definitions refer to secrets by name.

---

**The reference starts here.** Sections 0 to 8 cover model routing: providers, tiers, the `models:` alias map, the `user_tiers:` overlay and the agent `.md` frontmatter. Section 9 covers validation and reload, and sections 9b to 9o each cover one area: authentication (9b), environment files (9c), volumes (9d), config layering (9e), presets (9f), then the features with their own yaml block, the environment variable reference (9l), retention (9m), conversion workers (9n) and teams (9o). MCP servers are in [`MCP_INTEGRATION.md`](MCP_INTEGRATION.md) and Postgres in [`POSTGRES.md`](POSTGRES.md).

---

## 0. Why this doc exists

Loomcycle's resolver runs **four nested decision layers** to pick the `(provider, model)` for any given agent run:

```
            ┌───────────────────────────────────────────┐
            │  4. Explicit pin on the agent             │  (highest)
            │     agent.provider + agent.model          │
            └─────────────────┬─────────────────────────┘
                              │ falls through if no pin
            ┌─────────────────▼─────────────────────────┐
            │  3. Per-agent override                    │
            │     agent.providers / agent.models[tier]  │
            └─────────────────┬─────────────────────────┘
                              │ falls through if no override
            ┌─────────────────▼─────────────────────────┐
            │  2. user_tier overlay                     │
            │     user_tiers.<tier>.provider_priority   │
            │     user_tiers.<tier>.tiers[agent.tier]   │
            └─────────────────┬─────────────────────────┘
                              │ falls through if user_tier
                              │ not set or has no tiers map
            ┌─────────────────▼─────────────────────────┐
            │  1. Library defaults                      │  (lowest)
            │     provider_priority / tiers             │
            └───────────────────────────────────────────┘
```

The doc's job is to make you confident about **which layer to touch when**. Most operators only need layer 1 (library defaults) and stop there. As your deployment grows — multi-tenant, multi-plan, mixed-provider — you climb the layers.

**One sentence**: configure routing top-down for the common case (library defaults), then push specific exceptions UP the precedence stack (user_tier overlay for plan-tier policy, per-agent override for "this agent is special," explicit pin for unambiguous "exactly this model").

The doc presents this as **four cookbook patterns**. Find the pattern matching your setup, copy the yaml, adjust to your providers.

---

## 1. The four resolution axes (overview)

| Axis | Yaml field | Purpose | When you touch it |
|---|---|---|---|
| **Library `provider_priority`** | top-level `provider_priority:` | The walk order across providers when nothing else overrides | Always — every config sets this |
| **Library `tiers`** | top-level `tiers:` | Per-task-tier (`low`/`middle`/`high`) ordered candidate lists | Always — every agent that uses `tier:` reads this |
| **`models:` alias map** | top-level `models:` | Aliases like `sonnet → {anthropic, claude-sonnet-5-5}`. Reference by name in tier candidate lists (`- sonnet`), per-agent pins (`model: sonnet`), and per-agent `models[tier]` — define the model once, single-source the id | The recommended way to name models — always; raw `{provider, model}` pairs still work but repeat the id |
| **`user_tiers:` overlay** | top-level `user_tiers:` | Per-user-class policy (free/low/medium/high). Restricts which providers + models a user's runs may touch | When your app has multiple plan tiers OR multi-tenant cost/privacy boundaries |
| **Per-agent `providers:`** | agent .md `providers:` | Replaces the priority order for THIS agent only | When one agent must skip certain providers (privacy, capability) |
| **Per-agent `models[tier]:`** | agent .md `models:` | Replaces the tier candidate list for THIS agent | When one agent needs specific models in its tier slot |
| **Explicit pin** | agent .md `provider:` + `model:` | Hard-pin to exactly one `(provider, model)` | When the agent has a sensitive-paths reason to never fall through |

The resolver walks **top-down** through this table on every request. The first axis that has something to say wins. See § 2 for the exact decision tree.

---

## 2. Resolution precedence — decision tree

The resolver is `Resolve` in `internal/resolve/matrix.go` (`Resolve(req AgentRequest) (Decision, error)`). The precedence is:

```
Given:  AgentRequest{ Name, Tier, PinProvider, PinModel, Providers, Models, UserTier }

   1. PinProvider AND PinModel both set?
      → resolvePin()
        - Looks up the matrix to confirm (provider, model) is reachable.
        - Returns Decision{provider, model} or ErrPinUnavailable.

   2. Only ONE of (PinProvider, PinModel) set?
      → ErrInvalidArgument (half-pin is config error, caught at load too)

   3. Tier required from here on. If Tier == "":
      → ErrInvalidArgument

   4. Build the candidate list (candidatesFor):
      a. agent.Models[tier] set?  use it. (per-agent override; full replacement)
      b. user_tier.Tiers[tier] set?  use it. (overlay)
      c. library tiers[tier] set?  use it.
      d. otherwise →                ErrTierUnavailable

   5. Build the provider walk order (priorityFor):
      a. agent.Providers AND user_tier.ProviderPriority both set?
         → intersection in agent-order
         → empty intersection → ErrTierAgentNotAvailable  (policy refusal)
      b. only agent.Providers set?               → agent.Providers
      c. only user_tier.ProviderPriority set?    → user_tier order
      d. neither set?                            → library provider_priority

   6. Walk the provider order; for each provider, take its candidates in
      list order, skipping any pair whose:
      - provider is excluded (no API key) OR
      - provider is unreachable (probe failed) OR
      - model is stalled (recent driver error) OR
      - model is rate-limited (until the limit window passes) OR
      - model is not listed by the provider's /v1/models (or equivalent)

   7. First survivor →  Decision{provider, model, effort, ...}
      No survivor    →  ErrTierUnavailable
```

Two error classes worth remembering, because they have different operator semantics:

| Error | When | Caller should |
|---|---|---|
| `ErrTierUnavailable` | Matrix-side problem — every candidate stalled / unreachable | Retry with backoff; surface as 503 |
| `ErrTierAgentNotAvailable` | **Policy-side** — agent's `providers:` and user_tier's `provider_priority` have no overlap, or none of the tier's candidates names a provider the user_tier grants | NOT retry — return 403/"upgrade your plan"; the user genuinely doesn't have access |

This distinction matters because a transient outage and "your plan doesn't allow this agent" are operationally different. Loomcycle separates them at the resolver layer so the app server can map them to different HTTP responses.

### Mutual exclusion at config-load

`ValidateRoutingMode` in `internal/config/config.go` enforces **pin XOR tier**. Config-load calls it for every agent:

```go
func ValidateRoutingMode(provider, model, tier string) error {
	if (provider != "" || model != "") && tier != "" {
		return errors.New("cannot set both explicit provider/model pin and tier (pick one)")
	}
	return nil
}
```

If you set both `tier: middle` AND `model: claude-sonnet-5-5` in an agent's frontmatter, loomcycle refuses to start (`agent "<name>": cannot set both explicit provider/model pin and tier (pick one)`). Pick one path.

---

## 3. Pattern 1 — Single provider, model tiers + model aliases

**Setup:** You have one provider (Anthropic). You want agents to declare `tier: low/middle/high` and pick the matching Anthropic model automatically. You also want short aliases (`sonnet`) so agents can pin a specific model without typing the full ID.

```yaml
# loomcycle.yaml — single-provider, tier-driven

# Aliases FIRST — name every model once; reference it by name everywhere
# (tier candidates, agent pins). Editing one right-hand side re-points
# every agent/tier that uses the alias.
models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

provider_priority:
  - anthropic

# Tier candidates are bare ALIASES (v0.35.0+) — `- haiku` is the same as
# `- { provider: anthropic, model: claude-haiku-5-5 }`, single-sourced from
# the models: map above. A raw {provider, model} pair still works too.
tiers:
  low:    [haiku]
  middle: [sonnet]
  high:   [opus]

# Default for agents without tier or explicit pin (rare; back-compat path).
# NOT alias-expanded — pin a concrete provider+model (an alias name here is
# sent to the provider verbatim, not resolved).
defaults:
  provider: anthropic
  model:    claude-sonnet-5-5

concurrency:
  max_concurrent_runs: 8
  max_queue_depth: 32
```

### Agent .md examples in this pattern

**Tier-driven** — let the resolver pick the model:

```markdown
---
name: ats-filter
description: Score CV bullets against a job posting; return JSON.
tier: low
tools: [Read]
---
You are an ATS filter...
```

→ resolves to `(anthropic, claude-haiku-5-5)` via `tiers.low`.

**Alias pin** — agent specifically wants sonnet:

```markdown
---
name: cv-rewriter
description: Rewrites CV text in the user's voice.
model: sonnet
tools: [Read]
---
You rewrite text while preserving voice...
```

→ resolves to `(anthropic, claude-sonnet-5-5)` via the `models:` alias.

**Full pin** — bypass aliases entirely:

```markdown
---
name: cv-rewriter
provider: anthropic
model: claude-sonnet-5-5
tools: [Read]
---
```

Same effective result. Use whichever reads more naturally to your team.

### Why this pattern

Operators who only use Anthropic still benefit from the tier abstraction: when Anthropic ships a new model family (haiku-5, sonnet-5), you change ONE place (the `tiers:` block) and every tier-driven agent picks up the new model. Aliases give you the same benefit for explicitly-pinned agents.

---

## 4. Pattern 2 — Multiple providers, model tiers + model names

**Setup:** Anthropic + DeepSeek + Gemini. You want a cost-floor cascade: try DeepSeek first (cheapest), fall through to Gemini, fall through to Anthropic. Some agents (privacy-sensitive ones) override that order.

```yaml
# loomcycle.yaml — multi-provider, cost-floor-first

provider_priority:
  - deepseek          # cost floor
  - gemini            # cheap quality alternative
  - anthropic         # last-resort fallback

tiers:
  low:
    - { provider: deepseek,  model: deepseek-flash }      # cost floor
    - { provider: gemini,    model: gemini-2.5-flash-lite }
    - { provider: anthropic, model: claude-haiku-5-5 }    # baseline
  middle:
    - { provider: deepseek,  model: deepseek-v4-pro }
    - { provider: gemini,    model: gemini-2.5-pro }
    - { provider: anthropic, model: claude-sonnet-5-5 }
  high:
    # Premium-privacy: anthropic only at high tier.
    - { provider: anthropic, model: claude-sonnet-5-5 }
    - { provider: anthropic, model: claude-opus-5-5 }

models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

defaults:
  provider: anthropic
  model:    claude-sonnet-5-5
```

### Cascade behaviour

A `tier: low` agent resolves to `deepseek-flash` first. What happens when DeepSeek then returns a retryable error (429, 5xx, a network timeout, a stream-idle deadline) depends on `fallback_on_error`, which is a `user_tiers` setting (§5) and is **off unless you set it**. The yaml above has no `user_tiers:` block, so as written there is no mid-run fallback: the error surfaces to the caller. The candidate order still matters when a run starts — a provider the availability probe has marked unreachable, or one with no API key, is skipped and the run begins on the next candidate.

To get the mid-run cascade, add an overlay that turns it on:

```yaml
user_tiers:
  default:
    fallback_on_error: true
```

With that set, the resolver marks the failed `(provider, model)` pair stalled and re-picks from the same candidate list, this time selecting the next provider (`gemini`). This continues until a candidate succeeds, the candidates run out, or the run has switched providers `max_fallback_attempts` times (default 3); the run then fails with the original provider error.

### Agent .md: per-agent `providers:` override

For one agent that must skip DeepSeek (e.g., a CV-handling agent where you don't want CV text leaving the Anthropic boundary):

```markdown
---
name: cv-adapter
description: Adapts a CV to a target job posting.
tier: middle
providers: [anthropic]         # ← full replacement of provider_priority
tools: [Read]
---
```

The resolver now walks `[anthropic]` only, so this agent always resolves to `claude-sonnet-5-5` (the only middle-tier anthropic candidate). It never touches DeepSeek or Gemini.

### Agent .md: per-agent `models[tier]:` override

If you want full control over the candidate list (e.g., an analytical agent that benefits from opus, not sonnet):

```markdown
---
name: research-analyst
description: Deep analytical reasoning for the high-tier slot.
tier: high
models:
  high:
    - { provider: anthropic, model: claude-opus-5-5 }
    - { provider: anthropic, model: claude-sonnet-5-5 }   # fallback
tools: [Read, WebFetch]
---
```

The library `tiers.high` is ignored for this agent; the resolver walks the agent-declared list instead.

### Per-agent `routing:` — skip a busy provider

The cascade takes the first *available* candidate, however busy its provider is. With a capped local model (`providers.<id>.max_concurrent`), a run can then wait minutes for a slot while a cloud candidate further down the tier sits idle. `routing.queue_aware` lets an agent go past it:

```yaml
agents:
  triage:
    tier: middle
    routing:
      queue_aware: true
      switch_after_ms: 20000   # default 20000
```

When a run of this agent starts (a new run, a session continuation, a sub-agent), each available candidate's estimated wait is checked in cascade order, and one over `switch_after_ms` is passed over for the next. If every available candidate is over, the one with the shortest wait wins. The estimate is the provider's chat lane: nothing while a slot is free; otherwise the calls queued ahead that could take a freed slot (not those held back by their own model's `model_caps`), shared over the lane's slots, times the model's median call time (measured by `timeout_scaling`, which is on by default) — or, for a model at its own `model_caps` cap, the calls queued for that model shared over its cap, slots free or not — plus one call when `max_models_in_flight` is reached without this model. A model with no measured call yet counts as no wait, so it is never passed over on a guess. A pass-over is logged (`queue-aware routing: agent "triage" runs on …, passing over …`).

- After the start, a run moves at most once more, and only when it has lost its place: at a call boundary after its first turn, if it holds no slot of its provider's chat lane (its `affinity_hold_ms` reservation was preempted by `quantum_calls` or expired, or the lane keeps none) and its next call there would wait past `switch_after_ms`, the cascade is resolved again as at a run start, and the run moves if that picks another candidate. A run that still holds its slot never moves — the slot is its warm prompt cache. The move is a provider switch like a fallback: an `EventProviderFallback` with reason `queue_wait`, the reasoning trace stripped from history, and the prompt cache lost on the new provider. It does not happen under `fallback.pin_after_success` once a turn has succeeded, nor to a provider without vision for a run that carries an image (an `EventFallbackSuppressed` instead).
- A resume or a compaction summary resolves the run where it is, and a retune of the model or tier is adopted at the next operator turn as usual; a retuned routing block (below) governs the move above from the next call boundary.
- Tier-routed agents only. Setting it on an agent with a provider/model pin is refused (config load and AgentDef create/fork), and a fork that pins a model drops the block.
- It is part of the agent's content hash, like `sampling`. It is set in yaml or through AgentDef create/fork; agent `.md` frontmatter does not carry it.
- Estimates are per replica, like the lanes they read.

**Per run.** A run may set its own block, on every run-start surface: `routing` on `POST /v1/runs`, `POST /v1/sessions/{id}/messages`, each `POST /v1/runs:batch` child and a configured run's draft; the `routing` argument of the MCP `spawn_run` / `spawn_runs` tools; `RunRequest.routing` / `ContinueRequest.routing` (a `RunRouting` message) over gRPC; `routing` in the TypeScript and Python clients. It works on an agent with no block of its own:

```json
{"agent": "triage", "prompt": "…", "routing": {"queue_aware": true, "switch_after_ms": 15000}}
```

- It replaces the agent's block whole, like `tool_choice`: fields it leaves out take their defaults, not the agent's values. `"routing": {}` turns queue-aware routing off for that run.
- It chooses only among the candidates the definition declares, so it reaches nothing the agent could not. `queue_aware: true` on an agent pinned to a provider or model — or on a run that pins one itself with `model` (or `provider` on an agent without a tier) — is refused with 400 (gRPC `INVALID_ARGUMENT`, an MCP tool error) naming `routing.queue_aware`. A negative `switch_after_ms` is refused the same way.
- It is a per-run override like the others: an agent with `allow_overrides: false`, or a token whose `overrides` policy does not list `routing`, refuses it (403 `override_not_allowed`). The run's spec records it as `queue_routing`, and `GET /v1/runs/{id}/effective-config` reports it under `routing` with source `run`.
- Untrusted trigger surfaces (webhooks, A2A, schedules) cannot set it, as they cannot set the model.
- **A sub-agent of the same definition inherits it**, as it inherits a per-run model, and records it; a child of another definition runs on its own. A child's provider and model are resolved after inheritance, so whatever it inherits — a model, a tier, a routing block — is what it runs on.
- **It can be retuned while the run is going**: `routing` on `POST /v1/runs/{id}/retune` (and in `overrides` on `POST /v1/runs/{id}/input`), `RetuneRunRequest.routing` / `RunInputRequest.routing` over gRPC, the MCP `retune_run` tool, and `retuneRun` / `retune_run` in the TypeScript and Python clients. It replaces the run's block whole (`{}` turns it off), is validated as at start, and is read at the run's next call boundary — it decides whether the run moves after losing its lane slot. The start is not decided again.

### Why this pattern

This is the most common production setup for operators with multiple provider keys. The library `provider_priority` does the cost-cascade work; per-agent overrides handle the exceptions (privacy, capability, cost-cap-on-sensitive-paths).

---

## 5. Pattern 3 — Single provider, multiple user tiers

**Setup:** Only Anthropic, but per-plan model gating: free users get haiku, medium gets sonnet, high gets opus. The agent's `tier:` field stays the same; what changes is **which user's run is asking**, conveyed via the `user_tier` field on the run request.

```yaml
# loomcycle.yaml — single-provider, multi-user-tier

provider_priority:
  - anthropic

tiers:
  low:
    - { provider: anthropic, model: claude-haiku-5-5 }
  middle:
    - { provider: anthropic, model: claude-sonnet-5-5 }
  high:
    - { provider: anthropic, model: claude-opus-5-5 }

models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

# v0.8.2+: per-user-class policy overlays.
user_tiers:
  default:
    # Inherits library tiers. Used when a caller omits user_tier.
    provider_priority: [anthropic]
    fallback_on_error: true

  free:
    # Free users get haiku only — regardless of agent's tier:.
    provider_priority: [anthropic]
    fallback_on_error: true
    tiers:
      low:    [{ provider: anthropic, model: claude-haiku-5-5 }]
      middle: [{ provider: anthropic, model: claude-haiku-5-5 }]   # locked down
      high:   [{ provider: anthropic, model: claude-haiku-5-5 }]   # locked down

  medium:
    # Medium users get haiku + sonnet (no opus).
    provider_priority: [anthropic]
    fallback_on_error: true
    tiers:
      low:    [{ provider: anthropic, model: claude-haiku-5-5 }]
      middle: [{ provider: anthropic, model: claude-sonnet-5-5 }]
      high:   [{ provider: anthropic, model: claude-sonnet-5-5 }]   # cap at sonnet

  high:
    # High users get the full menu.
    provider_priority: [anthropic]
    fallback_on_error: true
    tiers:
      low:    [{ provider: anthropic, model: claude-haiku-5-5 }]
      middle: [{ provider: anthropic, model: claude-sonnet-5-5 }]
      high:   [{ provider: anthropic, model: claude-opus-5-5 }]

defaults:
  provider: anthropic
  model:    claude-sonnet-5-5
```

### How the caller picks a user_tier

The app server includes a `user_tier` field on the run request:

```http
POST /v1/runs
{
  "agent": "my-tier-middle-agent",
  "user_id": "u_42",
  "user_tier": "free",          ← caller-supplied; loomcycle reads it
  "segments": [...]
}
```

Loomcycle looks up `user_tiers.free` in the operator yaml, applies the overlay, and resolves. With the yaml above, a `tier: middle` agent run on `user_tier: free` resolves to `claude-haiku-5-5`. The same agent on `user_tier: high` resolves to `claude-opus-5-5`. The agent .md file doesn't change; the user's plan controls the model.

### Required: the `default` user_tier

If you set `user_tiers:` at all, you must include a `default:` entry — config-load fails without it. It's the overlay used when the caller omits `user_tier` from the run request (e.g., legacy callers).

An unrecognized name (`"premium"` when you only defined `"high"`) does **not** fall back to `default`: `POST /v1/runs` refuses it with `400 unknown user_tier "premium"`.

### `fallback_on_error`

Per overlay. When `true`, a retryable provider error (429, 5xx, a network timeout, a stream-idle deadline) triggers fallback to the next candidate. When `false`, the error surfaces directly to the caller.

**The default is `false`.** The loader applies no default, on `default` or on any other overlay, so an overlay that omits the key has no mid-run fallback — and neither does a config with no `user_tiers:` block at all (the §3 and §4 examples as written). Write `fallback_on_error: true` on every overlay that should cascade.

Leave it off on the free tier if you want a strict no-cascade behaviour (the operator doesn't want a free-tier user accidentally falling into a more expensive provider during an outage). Set to `true` everywhere else for resilience.

### Why this pattern

The simplest "SaaS with plan tiers" shape: one provider, but the cost/capability boundary lives in the user_tier overlay rather than in agent .md frontmatter. Adding a new agent: just give it a `tier:` and you don't have to touch each plan's gating — the overlay already handles it.

---

## 6. Pattern 4 — Multiple providers + multiple user tiers (production-grade)

**Setup:** All the providers, all the plan tiers, with a privacy boundary on the top tier. This is what real production loomcycle deployments look like.

```yaml
# loomcycle.yaml — multi-provider, multi-user-tier

provider_priority:
  - ollama-local    # local first when available (denn-desktop.local)
  - ollama          # Ollama Cloud (subscription billing — counts as cost floor)
  - gemini
  - deepseek
  - anthropic
  - openai

# Library tiers — the "default user_tier" backstop.
tiers:
  low:
    - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
    - { provider: ollama,       model: glm-4.7 }
    - { provider: deepseek,     model: deepseek-flash }
    - { provider: gemini,       model: gemini-2.5-flash-lite }
    - { provider: anthropic,    model: claude-haiku-5-5 }
  middle:
    - { provider: ollama,       model: deepseek-v4-pro }   # cloud-ollama subscription path
    - { provider: deepseek,     model: deepseek-v4-pro }   # per-token fallback
    - { provider: gemini,       model: gemini-2.5-pro }
    - { provider: anthropic,    model: claude-sonnet-5-5 }
  high:
    # Premium-privacy: anthropic only at library high.
    - { provider: anthropic,    model: claude-sonnet-5-5 }

models:
  haiku:  { provider: anthropic, model: claude-haiku-5-5 }
  sonnet: { provider: anthropic, model: claude-sonnet-5-5 }
  opus:   { provider: anthropic, model: claude-opus-5-5 }

user_tiers:
  default:
    # Inherits library priority + tiers. Local-first cascade.
    provider_priority: [ollama-local, ollama, gemini, deepseek, anthropic, openai]
    fallback_on_error: true

  free:
    # Cost cap: subscription-billing only. NO per-token providers.
    # Ollama-local + Ollama Cloud (subscription) + Gemini cloud.
    provider_priority: [ollama-local, ollama, gemini]
    fallback_on_error: true
    tiers:
      low:
        - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
        - { provider: ollama,       model: glm-4.7 }
        - { provider: gemini,       model: gemini-2.5-flash-lite }
      middle:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }
      high:
        # Defined for safety; free-tier high-tier agents should be
        # blocked at the app's route layer, not just here.
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }

  low:
    # Cheapest paid tier. Local floor → cloud subscription → per-token → anthropic.
    provider_priority: [ollama-local, ollama, deepseek, gemini, anthropic]
    fallback_on_error: true
    tiers:
      low:
        - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
        - { provider: ollama,       model: glm-4.7 }
        - { provider: deepseek,     model: deepseek-flash }
        - { provider: gemini,       model: gemini-2.5-flash-lite }
        - { provider: anthropic,    model: claude-haiku-5-5 }
      middle:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: deepseek,     model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }
        - { provider: anthropic,    model: claude-sonnet-5-5 }
      high:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: deepseek,     model: deepseek-v4-pro }
        - { provider: anthropic,    model: claude-sonnet-5-5 }

  medium:
    # Same cost-floor pattern as low, plus anthropic-premium for high-tier agents.
    provider_priority: [ollama-local, ollama, deepseek, gemini, anthropic, openai]
    fallback_on_error: true
    tiers:
      low:
        - { provider: ollama-local, model: glm-4.7-flash:q4_K_M }
        - { provider: ollama,       model: glm-4.7 }
        - { provider: deepseek,     model: deepseek-flash }
        - { provider: gemini,       model: gemini-2.5-flash-lite }
        - { provider: anthropic,    model: claude-haiku-5-5 }
      middle:
        - { provider: ollama,       model: deepseek-v4-pro }
        - { provider: deepseek,     model: deepseek-v4-pro }
        - { provider: gemini,       model: gemini-2.5-pro }
        - { provider: anthropic,    model: claude-sonnet-5-5 }
      high:
        # Medium tier IS allowed anthropic-premium for the high slot.
        - { provider: anthropic,    model: claude-sonnet-5-5 }
        - { provider: anthropic,    model: claude-opus-5-5 }

  high:
    # PREMIUM-PRIVACY. NO third-party LLMs touch user data, EVER.
    # provider_priority alone enforces this — no ollama / gemini /
    # deepseek anywhere. Falls back from anthropic → openai (if key)
    # → hard fail. Never escapes the anthropic/openai boundary.
    provider_priority: [anthropic, openai]
    fallback_on_error: true
    # No tiers: override — library tiers are filtered to anthropic+openai
    # by the provider_priority intersection. With library high tier =
    # [sonnet], high user_tier traffic gets sonnet.

defaults:
  provider: gemini
  model:    gemini-2.5-flash
```

### Routing table for this yaml

| `agent.tier` | `user_tier=free` | `user_tier=low` | `user_tier=medium` | `user_tier=high` |
|---|---|---|---|---|
| `low` | `ollama-local/glm-4.7-flash` | same | same | `anthropic/sonnet` (library high) |
| `middle` | `ollama/deepseek-v4-pro` | `ollama/deepseek-v4-pro` | `ollama/deepseek-v4-pro` | `anthropic/sonnet` |
| `high` | `ollama/deepseek-v4-pro` | `ollama/deepseek-v4-pro` | `anthropic/sonnet` | `anthropic/sonnet` |

(First-pick on a healthy resolver matrix. Stalled candidates fall through to the next entry in the list.)

### Privacy boundary on user_tier=high

The `high` user_tier deliberately omits `tiers:` so the library tiers are inherited — BUT `provider_priority: [anthropic, openai]` filters them. Any candidate whose provider isn't in `[anthropic, openai]` is skipped at resolve time. So a library `tiers.low` that lists `ollama-local/glm` first will, for `user_tier=high`, walk past it and land on `anthropic/haiku`.

This is the **strict privacy boundary**: no matter what library tiers say, a high-tier user's run never touches a third-party cloud. If both anthropic and openai are down, the user gets a hard 503 — never a silent fallback to deepseek.

### Per-agent overrides intersect with user_tier

An agent with `providers: [anthropic]` on a request with `user_tier=free` (whose `provider_priority` is `[ollama-local, ollama, gemini]`) produces an **empty intersection** → `ErrTierAgentNotAvailable`. The app server sees this as "this user's plan doesn't cover this agent — upgrade required." The same agent on `user_tier=high` resolves cleanly.

This is the load-bearing security property: the resolver enforces "the agent can use anthropic" AND "the user is allowed to use anthropic" at the same gate.

### Why this pattern

It's what real production deployments look like. The library is the backstop; user_tiers carve out specific cost/privacy/capability boundaries; per-agent overrides handle the exceptions. Most agents stay tier-driven and inherit from this matrix.

### Prompt caching: the conversation

On Anthropic, every request of an agent's run asks the provider to cache the conversation as well as the system prompt (RFC IL). Each turn then reads the earlier turns from cache and writes only what it added, instead of paying full input price for the whole history again. On a 12-turn tool loop on Claude Sonnet 5.5 this cut the input cost by 71% (from $0.287 to $0.084).

The driver places up to four `cache_control` breakpoints per request, in this order:

1. The last cacheable system block. Tools come before the system prompt, so this caches the tool list too.
2. The last block of the last message.
3. A lookback breakpoint, when the messages added since the previous call's breakpoint span more than 15 positions. Without it, a wide turn (say 25 tool results and notes at once) falls outside the provider's 20-position lookback, and the call reads only the system prompt back. A run of `tool_use` blocks, or of `tool_result` blocks, counts as one position.
4. A `cacheable: true` flag the caller put on a prompt segment, latest first, while a slot is free. Flags beyond the four slots are dropped (logged at Debug).

The breakpoints are placed afresh on every request, so a compaction or a switch to another model simply starts a new cached prefix. A prefix below the model's minimum cacheable size (512 tokens on current models) writes nothing and costs nothing.

```yaml
agents:
  reviewer:
    prompt_cache:
      conversation: auto   # auto (default) | off
      ttl: 1h              # 5m (default) | 1h
```

- **`conversation: off`** asks for the system prompt alone, as before RFC IL, and drops caller flags on message blocks.
- **`ttl: 1h`** makes every breakpoint 1h. It suits an interactive agent people answer slowly: a run parked longer than the TTL starts its next turn cold. A 1h write costs 2× input instead of 1.25×; price it with `cache_write_long`.
- **What it costs.** Each call writes only the last turn, at 1.25× input, and reads the rest at the model's cache-read price. A run of a single call pays the write premium on its user message and reads nothing back.
- The block is not part of the definition's `content_sha256`: two agents that differ only here hash alike. It is set in yaml, through AgentDef create/fork, or per run (below).
- **Per run.** `prompt_cache` is also a per-run field: on `POST /v1/runs`, `POST /v1/runs:batch` (each child) and `POST /v1/sessions/{id}/messages`, on the gRPC `RunRequest`/`ContinueRequest`, on the MCP `spawn_run`/`spawn_runs`, and on the `@loomcycle/client` (`promptCache`) and Python (`prompt_cache`) adapters. It merges per field, run over agent over default, so `{"prompt_cache": {"ttl": "1h"}}` keeps the agent's `conversation`. Any other value is refused (400 / `INVALID_ARGUMENT`); in a batch, only the child that sent it fails, in its own slot, and the batch still answers 200. It is set when the run starts, not by a retune, and a resumed run keeps it. A token or agent locked to its definition refuses it ([token](#locking-a-tokens-per-run-settings) and [agent](#locking-an-agents-per-run-settings) locks).
- **Sub-agents inherit it**, as they do `compaction`: a field the parent run resolved (from its request or its agent's block) wins, and the child's own block fills what the parent left unset. A child whose definition sets `allow_overrides: false` keeps its own block.
- Not yet applied: OpenAI's `prompt_cache_key` and explicit breakpoints, Ollama's `keep_alive` (later phases of RFC IL). The stateful loop (`context.mode: stateful`) rebuilds its conversation on every call, so it caches the system prompt alone.

### Prompt caching usage and `pricing:`

Every call's usage splits the prompt into disjoint buckets, the same way for every provider (RFC IL):

| Field (SSE usage event / ledger) | Meaning |
|---|---|
| `input_tokens` | The uncached remainder of the prompt. OpenAI, DeepSeek, vLLM, Gemini and Ollama report a prompt total that includes the cached part; loomcycle subtracts it. |
| `cache_read_input_tokens` / `cache_read_tokens` | Tokens read from the provider's cache. |
| `cache_creation_input_tokens` / `cache_creation_tokens` | Tokens written to the cache, all TTLs. |
| `cache_write_5m_tokens`, `cache_write_long_tokens` | The writes split by TTL: 5 minutes, and the long TTL (Anthropic's 1h). A write whose TTL the provider does not report counts as 5m. |
| `cache_unknown` | The provider did not say how much of the prompt came from cache (an Ollama without `prompt_eval_cached_count`): the whole prompt is in `input_tokens`, and the cache fields read 0 for "not reported", not for "no hit". |

The prompt is `input + cache read + cache write`; this is what the token budgets and the loop's context footprint count. `GET /v1/runs/{id}`, the gRPC `Usage` and `AgentUsage` messages and `GET /v1/_usage` carry `cache_write_long_tokens` beside the other buckets.

`pricing:` bills each bucket once, per 1M tokens:

```yaml
pricing:
  currency: USD
  models:
    "anthropic/claude-sonnet-4-6": { input: 3, output: 15, cache_write: 3.75, cache_write_long: 6, cache_read: 0.3 }
    "ollama-local/qwen3":          { input: 0, output: 0 }   # self-hosted: a genuine zero
```

`cache_write` prices the 5-minute writes and `cache_write_long` the long-TTL ones. A cache price left out (or 0) falls back rather than making the bucket free: `cache_read` and `cache_write` to `input`, `cache_write_long` to `cache_write`.

List `cache_read` and `cache_write` (and `cache_write_long` if you use 1h writes) for every Anthropic model in `pricing:`: an unlisted cache price bills at the `input` price, which overstates the cost of cache reads about tenfold.

The OpenAI-compatible `/v1/chat/completions` keeps OpenAI's contract: its `prompt_tokens` is the whole prompt, with the cached part in `prompt_tokens_details.cached_tokens`. The OpenTelemetry GenAI figures (`gen_ai.usage.input_tokens`, the `gen_ai.client.token.usage` input point) also count the whole prompt, as the semantic convention asks; `loomcycle.input_tokens` and the `loomcycle.tokens` input series are the uncached bucket.

### Suggested next message

An interactive run can suggest what its operator is likely to type next (RFC IS). When the run has answered and parks, it makes one more model call that predicts the next message, and sends the result as a `prompt_suggestion` event. A chat client shows it as grey text in the empty input; the operator takes it or types something else. Nothing is ever sent on its own.

It is off by default, because each suggestion is a paid model call.

```yaml
agents:
  assistant:
    suggestions:
      enabled: true    # default false
      max_words: 12    # 2..30, default 12: a longer suggestion is dropped
```

- **Where it is set.** In the yaml `agents:` map and through AgentDef create/fork. It is not a frontmatter key: in a `.md` file it does nothing. It is not part of the definition's `content_sha256`, and sub-agents do not inherit it. The `chat` bundle's agents carry the block with `enabled: false`; set `enabled: true` on `chat/medium` or `chat/local-small` in your own config to turn it on.
- **Per run.** `suggestions` is also a field of `POST /v1/runs` and `POST /v1/sessions/{id}/messages`, of the gRPC `RunRequest`/`ContinueRequest`, and of the `@loomcycle/client` and Python adapters. It merges per field over the agent's block. A run may turn suggestions off. It may turn them on only for an agent that has the block; otherwise it is refused (400 / `INVALID_ARGUMENT`) naming `suggestions`. It is set when the run starts, not by a retune, and a resumed run keeps it. The children of a batch ignore it, and the MCP `spawn_run`/`spawn_runs` do not take it. A token or agent locked to its definition refuses it, `enabled: false` included ([token](#locking-a-tokens-per-run-settings) and [agent](#locking-an-agents-per-run-settings) locks); `skip_suggestion` (below) works under either lock.

**The event.** It follows the park's `awaiting_input`, on the run's stream:

```json
{"type": "prompt_suggestion", "prompt_suggestion": {"text": "run the tests again", "since_turn": 7}}
```

A new park, or any input, makes the last suggestion stale. A suggestion is never stored: it is not in the transcript, a snapshot or a replay. A client that re-attaches with `GET /v1/runs/{id}/stream` gets the current one again, but only from the replica that runs the run.

**What the client says back.** Two optional fields of `POST /v1/runs/{id}/input`, beside `text` or `content`:

| Field | Meaning |
|---|---|
| `suggestion_used: true` | This message is the suggestion shown. It resets the count of unused ones (below). |
| `skip_suggestion: true` | Make no suggestion at the next park. Send it with each message while the person has suggestions turned off. |

**When a park makes no call:**

- the run is not interactive, or is `stateful` (`context.mode: stateful`, as `chat/local` is), or runs on the `code-js` provider;
- the agent has an `output_format`;
- the last message carried `skip_suggestion`;
- the last turn did not end in an answer, or was served by a fallback provider;
- the run's owner is over a soft or hard token budget;
- the operator left 20 suggestions in a row unused: the run then asks at every other park until one is used.

**When a call shows nothing.** New input, a cancel, a pause or a compaction stops the call. So does its timeout, `LOOMCYCLE_SUGGESTION_TIMEOUT_MS` (15 seconds by default). A reply is dropped when it is empty, longer than `max_words` or 200 characters, more than one sentence, written in the assistant's voice ("Would you like…"), or the same as the operator's last message or the last unused suggestion. When the next message is not clear, the model is told to answer with nothing. So a client must treat a park without a suggestion as normal.

**What it costs.** The call is the run's next request with one short instruction added: same provider, model and effort, and at most 256 output tokens. The conversation is therefore read from the provider's cache where the provider has one ([prompt caching](#prompt-caching-the-conversation)). In our measurements one suggestion cost about 15–20% of a turn on Claude Sonnet and 25–30% on `deepseek-flash`. On `ollama` and `ollama-local` the call turns thinking off, since a local reasoning model would spend the 256 tokens on its trace. The tokens are charged to the run and count against its token budgets; the usage ledger and `loomcycle.model.purpose` name the call `suggest`.

---

## 6b. Local models (Ollama) — configuring + slow-model advice

Local models change the economics. A frontier cloud model prefills a 100k-token context in about a second; a single consumer GPU can take minutes. The knobs below exist because of that. For a ready-to-run config, see [`loomcycle.local-interactive.example.yaml`](../loomcycle.local-interactive.example.yaml).

### Two Ollama providers

| Provider id | What it is | Auth | Set |
|---|---|---|---|
| `ollama-local` | Ollama on your workstation / LAN / Tailscale host | none | `OLLAMA_BASE_URL=http://<host>:11434` |
| `ollama` | Hosted Ollama cloud (ollama.com) — for models too big to run locally | Bearer | `OLLAMA_API_KEY` |

`OLLAMA_BASE_URL` is the **host**, not a model — the model comes from a `models:` alias (`local-coder: { provider: ollama-local, model: qwen3-coder-next }`). Name your aliases to match what `ollama list` shows on that host.

### The context window (`num_ctx`) — the knob that bites

`LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` controls the window for **all** `ollama-local` models (`providers.ollama.options.num_ctx` in the yaml does the same for the hosted `ollama` provider, and `providers.ollama-local.options.num_ctx` sets the local window when the variable is unset; set in both, the variable wins and boot reports the difference). It is sent as `options.num_ctx`, so it both **caps the window the model loads** and **is what the UI context gauge reports**.

- **Set** → that value is forced for every local model and reported verbatim. Ollama's `/api/ps` is not consulted at all, so this is also the way to override a window you don't want.
- **Unset** → the driver asks Ollama what the model is currently loaded with (`/api/ps`) and **sends that back** as `options.num_ctx`, so the window it reports is the window it requested. Echoing the loaded window is a no-op for a model already running at that size.
- **Unset and the window is unknowable** (model not in VRAM yet, a different model resident, an Ollama too old to report it) → `num_ctx` is omitted, exactly as before, so Ollama still applies the model's Modelfile `num_ctx`; the gauge reports Ollama's documented **4096** default as a floor. One turn later `/api/ps` knows the real window and the case above takes over.

**Per agent — `max_context_tokens`.** The env/provider `num_ctx` above is one window for *every* agent on the registration. Setting `max_context_tokens` on an agent def overrides it for **that agent only** — it is sent as `options.num_ctx` for that agent's runs, winning over both `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` and any `providers.<id>.options.num_ctx`. So a fetch-heavy `researcher` can hold 128K while `chat` stays at 16K on the same host without a second provider registration:

```yaml
agents:
  researcher: { model: qwen3.6-local, max_context_tokens: 131072 }
  chat/local: { model: local-medium }   # unset → env/provider window
```

On a **cloud** model the window is fixed by the model, so there `max_context_tokens` cannot enlarge it — it instead caps the agent's *effective* window (a compaction budget the gauge + `autocompact_at_pct` use), clamped to the model's maximum (it can only lower). It is distinct from `max_tokens` (the OUTPUT cap). Caveat: a bigger window costs KV-cache memory, and Ollama keeps a separate resident copy per `(model, num_ctx)`, so mixing windows for one model on one host means duplicate residency.

**Per run.** The same knob is also a per-run override: `max_context_tokens` on `POST /v1/runs` (and on a continuation's `POST /v1/sessions/{id}/messages`), on the gRPC `RunRequest`/`ContinueRequest`, on the MCP `spawn_run`, and on the `@loomcycle/client` (`maxContextTokens`) + Python (`max_context_tokens`) adapters. A per-run value `> 0` wins over the agent's own `max_context_tokens`; `0`/omitted inherits the agent's (which itself falls through to the provider/driver default). It mirrors the per-run `sampling`/`compaction` overrides exactly. Sub-agent spawns and resumed runs deliberately use the agent-def value only (a per-run override is not inherited by children, nor snapshotted). An agent can read the resolved cap for its own run via `Context op=self` (`max_context_tokens`); the *effective* window after the first turn also shows up there as `context.max_tokens`.

> **What changed (and why you may see a different number).** Before this, an unset `NUM_CTX` meant loomcycle *advertised* the `/api/ps` window while sending **no `num_ctx` at all** — it reported a window the request never asked for. That matters beyond the gauge: `autocompact_at_pct` is a percentage **of the advertised window**, so an over-claim both let Ollama truncate the prompt (it drops the overflow silently — no error, just a model answering from a partial view) and kept compaction from firing. The two numbers are now one number.

**When a prompt doesn't fit**, the server log now says so, once per call:

```
ollama: prompt ~7104 tokens exceeds the 4096-token context window (assumed) for model "glm-4.7-flash" on ollama-local — Ollama silently truncates the overflow; raise the window with LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX
```

The size is an estimate (bytes/4) and gates nothing. `(assumed)` means the window is the 4096 floor above, `(loaded)` that it came from `/api/ps`, `(pinned)` that you set it via env/provider, `(request)` that an agent's `max_context_tokens` set it. Watch for this after a model pull or a restart: a truncated prompt otherwise looks like a model that has simply gone stupid.

Pick a value **every** local model you use can handle (it's global), e.g. `131072`. Too low starves long sessions; too high blows up prefill time and VRAM on a slow GPU. ~128K is a sane middle for a 24GB+ card. A model's *training* context (e.g. 256K) is an upper bound, not what you must load — load only what your GPU can prefill in reasonable time.

> **Symptom:** the gauge shows a small window (e.g. 32K) you didn't expect. Almost always `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` is pinned low in the launch env — it's global and overrides the Modelfile. A model also stays resident at whatever window it was first loaded with until it unloads/reloads, so a stale low-context load can linger until the next fresh load. A gauge reading exactly **4096** with nothing pinned is the third case above — Ollama couldn't tell us the window, so that is the floor being reported, not a measurement; it resolves itself once the model is loaded.

### Slow models — timeouts + heartbeat

A big prefill can take a long time before the first token. Two budgets, set under `providers.ollama-local.options` in the yaml (defaults 600000 ms each; raise for very large contexts on slow hardware):

- `header_timeout_ms` — **time to first byte** (the prefill). Exceeding it surfaces as `net/http: timeout awaiting response headers`.
- `idle_timeout_ms` — max gap **between** streamed tokens.

```yaml
providers:
  ollama-local:
    options:
      header_timeout_ms: 900000
      idle_timeout_ms: 900000
      num_gpu: 99        # layers offloaded to the GPU, where Ollama's detection falls back to CPU
```

Every other provider takes the same two options, with defaults 60000 and 90000. Neither timeout can be disabled, and a value that is not a positive number leaves the default.

A slow-but-alive call no longer trips the stale-run sweeper: the loop pulses the run heartbeat throughout a model call, so a long prefill won't be reaped as `heartbeat_timeout`. The HTTP timeouts above remain the authority on a genuinely stuck call.

### Measured model speed (`timeout_scaling`)

How slow is a local model, really? Every wall-clock budget that wraps model work is sized for a fast hosted model, and guessing a local model's speed is how those budgets end up cutting healthy work. So loomcycle measures it: every model call is timed (wall time, time to first token, and — on Ollama — the server's own load / prompt-eval / generation durations), and per **(provider, model)** it keeps a **slowdown** against a reference machine:

```
T_ref    = ttft_ms/1000 + uncached_input / prefill_tps + output / decode_tps
slowdown = (wall − model load − queue wait) / T_ref        # 1 = reference speed
```

On a decode-heavy call the slowdown is just `decode_tps / your model's tok/s`; on a prefill-heavy one (an extractor reading a long transcript) it carries the prefill cost too. Samples are smoothed like a TCP round-trip time, in log space, and clipped to the model's cap; a cold model load and time spent queued behind other calls are recorded but not counted as slowness. On Ollama the queue time is the wall time outside the server's own load / prompt-eval / generation phases, so a call that waited inside Ollama for the runner (two concurrent calls to one model are served one after the other) has the wait counted as queue, not as work. The **multiplier** it implies is `clamp(exp(mean + deviation), 1, cap)` — exactly 1 for a model at or above the reference. The cap is `max_multiplier`, or the model's own `max_multiplier` under `models:` when you set one. Until a model has `min_samples` calls, the multiplier comes from your `decode_tps` / `multiplier` override for it, else the provider's other measured models, else `local_prior` for a local provider (1 for a hosted one).

Each model is tracked under its **concrete** name: a call reported under a `models:` alias (say `local-medium: { provider: ollama-local, model: qwen3.6:latest }`) counts toward the model the alias names (`qwen3.6:latest`), which is what the routing view lists. A `model_pattern` alias is left as reported, since the model it names depends on the live catalog.

**This version only measures.** The slowdown and the would-be multiplier show on `GET /v1/_routing` (a `throughput` block per candidate; the queue-time median is admin-only), on `/metrics` (`loomcycle_model_slowdown`, `loomcycle_model_timeout_multiplier`, `loomcycle_model_decode_tps`, `loomcycle_model_throughput_samples`), and in `Context op=self` (`timeouts`). **No timeout changes.** The estimate lives in memory per replica and is re-seeded at boot from the per-call timing now recorded on the usage ledger (`token_usage.duration_ms` and friends; the latest 200 calls per model from the last 7 days).

```yaml
timeout_scaling:
  mode: measure            # measure (default) | off. `on` is refused: scaling is not available yet.
  reference:
    decode_tps: 100        # output tokens/s that count as slowdown 1
    prefill_tps: 2000      # prompt tokens/s
    ttft_ms: 1000          # fixed first-token cost
  max_multiplier: 8        # ceiling; also clips each sample
  min_samples: 5           # a model's own estimate is used from this many calls
  local_prior: 4           # assumed multiplier for a local provider before that
  models:                  # per model, keyed provider/model or by a `models:` alias
    ollama-local/qwen3.6:latest: { decode_tps: 20 }   # → ×5 until measured
    local-medium: { multiplier: 6 }                   # a `models:` alias works too
    ollama-local/qwen3.8:latest: { max_multiplier: 24 } # its own cap, always
```

A model's `decode_tps` / `multiplier` (at most one) is a starting estimate, used only until the model has `min_samples` calls. Its `max_multiplier` is a **bound**, not an estimate: it replaces the global cap for that model at every sample count — both the clip on each sample and the clamp on the multiplier — so a model you know runs ~20× slower than the reference (a few tokens/s on a small box) can be measured as 20× instead of saturating at the global 8. It must be between 1 and 100, the same ceiling as the global `max_multiplier`, so every scaled budget stays bounded; a `multiplier` beside it must not exceed it. The routing view's `throughput` block and `Context op=self` `timeouts` report the cap in effect as `max_multiplier`. (When timeouts are scaled in a later version, the per-purpose clamps — e.g. a tighter one for scheduler fires — still apply on top of this cap.)

The block is the only source: the `LOOMCYCLE_TIMEOUT_SCALING*` variables that used to override it are no longer read. One still set is reported at boot, and stops the boot when it is set to something other than the default (`off`, a reference speed other than `100`, a multiplier other than `8`) while the yaml does not name its key. A change to the block needs a restart (a reload reports it `restart_required`).

### Compaction — tune it for the prefill cost

On a slow model, the prefill cost of a near-full window is what times you out — so compact **early** and keep a **small** verbatim tail. In a per-agent `compaction:` block:

- `autocompact_at_pct: 55` — compact well before the window fills (vs. the 80% default).
- `keep_last_n: 3` — a tool-heavy agent's tail (big file reads) dominates the post-compaction prefill, so fewer kept turns is the real lever.

When the provider reports a window, the loop also caps the kept tail to ~half the window automatically — folding an over-window tail into the summary — so a compaction always actually relieves pressure (it won't "succeed" yet leave you still over the window).

#### `memory_flush` — keep what a compaction throws away

```yaml
agents:
  assistant:
    memory_scopes: [user]        # REQUIRED — see below
    compaction:
      enabled: true
      memory_flush: true
```

A compaction replaces the conversation with a summary and drops the turns behind it. `memory_flush: true` queues those dropped turns for the memory consolidator first, so durable facts are extracted from them on its next pass.

It exists for a **coverage** gap rather than a capability one. Consolidation selects sessions whose runs are *all terminal* — so an interactive agent that compacts repeatedly and parks at `end_turn` instead of finishing is never consolidated from transcript at all. This is what puts those conversations in front of the consolidator. The bundled `chat/*` agents set it for exactly that reason.

It **banks; it does not flush.** Nothing is extracted at compaction time — the span goes on the same queue `Memory op=add infer=true` uses, and facts appear when the consolidator next runs. Recall will not see them immediately.

**`user` must be in `memory_scopes`, or the flag does nothing useful.** Consolidation drains user scopes only, so a span banked elsewhere would be queued and never read. Rather than fail silently, the runtime names it: every compaction marker then carries a `memory_banked.error` saying the agent has no user scope. Same when the run carries no `user_id`.

What gets banked is **dialogue only** — user and assistant text. Tool calls and tool results are filtered out by block type (a user turn that happens to contain JSON is content and survives verbatim), because feeding the extractor the runtime's own scaffolding is measurably what makes it extract scaffolding.

Reading the outcome: the `context_compaction` transcript event gains a `memory_banked` block with the queue-row id and turn count, or the reason nothing was banked. A failure there **never** fails the compaction — keeping the run alive outranks banking — and an oversized span is refused and named rather than silently truncated.

Once consolidated, a fact records where it came from. `Memory op=get` with `include_provenance: true` returns `origin: compaction` plus the originating run/session and an `origin_available` flag — `false` once retention has deleted that chat. The fact itself is never pruned for having a dead origin; see [§ retention](#9b-multi-tenant-authentication-rfc-l) for the chat clocks.

### `history_preload:` — a new chat starts with recent history

An agent people talk to again and again (a bridge's chat agent, the `/run` terminal) can start each **new** chat knowing the same person's latest chats with it:

```yaml
agents:
  assistant:
    history_preload:
      sessions: 3            # this user's latest chats with this agent, newest first (default 3, at most 20)
      within: 14d            # how recent a chat's last activity must be (default 14d)
      include: summary       # summary (default) | summary+tail
      tail_turns: 4          # summary+tail: the newest chat's last turns (default 4, at most 20)
      max_tokens: 1500       # cap on the whole block (default 1500, at most 8000)
```

`history_preload: {}` turns it on with every default; leaving the block out turns it off. Out-of-range values are refused at load (and at AgentDef create/fork) with the field named.

- **When.** Only the first run of a **new** top-level session. A continuation (`session_id` on the run) is never preloaded, and neither is a sub-agent.
- **What.** One `untrusted-block` of kind `recent_history`, placed after the system prompt, listing each chat's `session_id`, title, last activity and stored summary (a chat with no summary is listed by title). With `summary+tail` it adds the newest chat's last `tail_turns` turns — the user's and the agent's own words, never an untrusted block that chat received. The block is cut at `max_tokens` (four characters a token): later chats are dropped whole, then the oldest tail turns. It is what the model is sent, not part of the stored transcript, so History and later recaps do not read it back as this chat's text.
- **Whose.** The run's own user, resolved from the run identity, and the agent **by name** (its forks and versions count as one), in the run's tenant. Never another user's or another agent's chats; archived chats are left out. A run with no `user_id` gets nothing.
- **Summaries.** When a top-level run of the chat ends — completed, failed, cancelled or ended idle — the chat is recapped in the background with History's recap (the agent's `compaction.model` when set) and stored as its summary. The run's completion never waits for it; at most four recaps run at once per replica, one per chat, each bounded to three minutes, and a failure is logged and leaves the chat listed by title. A chat whose summary is already newer than its last run, and a no-trace chat, are not recapped.
- **Per run.** `POST /v1/runs` (and the MCP `spawn_run` / `spawn_runs` tools) take `"history_preload": "off"` to start one new chat without it (the bridges' `/new clean`). A run may only switch it off, never on; a token whose overrides are locked cannot send it.

The block is content-identifying: a fork that sets it mints a distinct hash.

### `context:` — reasoning-recap retention (a lighter-weight alternative to compaction)

Compaction summarizes the *whole* span it drops — including tool results — into one prose blob at a threshold. On a **long-horizon** run against a **weak or local** model that is exactly where quality suffers: a bloated append-only history poisons the model, and a lossy prose summary throws away the structured facts (which value, which file, which result) the next step needs. The `context:` block offers a different retention strategy tuned for that regime — it keeps the recent structured turns *verbatim* and distils only the older, verbose reasoning into a running note:

```yaml
agents:
  long-runner:
    context:
      mode: recap          # "append" (default, unchanged) | "recap"
      keep_last_n: 6        # recent tool_use/tool_result pairs kept VERBATIM
      reasoning: recap      # recap (default) | drop | keep
      recap_max_chars: 512  # bound on the running recap note
      autorecap_at_pct: 80  # recap when used/window crosses this % (50..95)
```

In `mode: recap` the loop, at an iteration boundary once the footprint crosses `autorecap_at_pct`, rebuilds what it FEEDS the model as: the pinned task + a bounded **running progress recap** + the last `keep_last_n` `tool_use`/`tool_result` pairs verbatim. The recap folds forward incrementally each time (the prior recap is rolled into the next), so the fed prompt stays flat — cost grows with the horizon linearly, not quadratically. Choosing `recap` mode turns auto-recap on; it takes precedence over the `compaction:` auto-trigger (the two are mutually exclusive per run). `Context op=compact` (and the manual compact control) trigger a recap instead of a compaction while in this mode.

- `reasoning: drop` — the cheapest policy: drop the evicted span with **no** recap call (keeps only the preamble + the last-N tail). No extra model round-trip.
- `reasoning: keep` — a no-op control (distils nothing); useful only to A/B the recap's contribution.

As with compaction, the **full transcript is always retained** — audit, replay, resume, and memory facts-extraction see the complete trajectory; only the fed window is distilled. The block is content-identifying (a fork that sets it mints a distinct hash), it is a per-run override on `POST /v1/runs` (`context`), and it flows down the spawn tree (a sub-agent inherits the parent's mode; its own def fills any gaps). An agent reads the resolved policy for its run via `Context op=self` (`context_policy`).

> **Which one?** `append` (+ `compaction`) stays the default and is right for most runs. Reach for `mode: recap` on a **local / weak model doing long procedural work**, where a growing prompt measurably degrades answers — that is the regime where keeping recent observations verbatim while recapping old reasoning wins on both cost and quality. On a frontier model at short horizons the two are quality-equivalent, so the motivation there is cost alone.

#### `mode: stateful` — structured execution state

The strongest retention mode. Instead of a history (full, recapped, or otherwise), the model is fed only three things each step: the preamble, a **structured state object** it maintains, and the **latest observation**. It responds with a single `emit_state` call carrying a *patch* to the state and the *next action*:

```yaml
agents:
  procedural-runner:
    context:
      mode: stateful
      state_schema:              # optional — the shape the state (and every patch) must hold
        type: object
        additionalProperties: false
        properties:
          discovered: {type: array, items: {type: string}}
          current_dir: {type: string}
          done: {type: boolean}
      on_invalid_patch: retry    # retry (default) | fail
      max_patch_retries: 2
```

Each step the runtime: validates the patch against `state_schema` (a subset — object with typed properties + `additionalProperties`; `required` is not enforced per-step since the state accretes), merges it into the state with **JSON merge-patch** semantics (a `null` value deletes a key), records the new state on the transcript (a `context_state` event — a full audit of how the state evolved), then runs the named action to produce the next observation. The agent finishes by omitting the action (or `done: true`) and putting its answer in `final`. Because only the state + one observation is ever fed, the prompt stays **flat** and cost is linear in the horizon — the same O(T) property as recap, but the model carries an explicit, typed working memory instead of prose.

- **Actions, not tool calls.** A stateful agent does not call its tools directly — it *names* one in `action: {tool, input}` and the runtime dispatches it. The agent's tool catalog + the state schema are described to it in the preamble. It can read its own state back mid-run by naming `Context` with `op: state`.
- **Invalid patches** are rolled back and retried (the model is shown its rejected `emit_state` and the reason) up to `max_patch_retries`; `on_invalid_patch: fail` ends the run instead. `state_schema` is optional — omit it and patches are accepted unvalidated (useful before a schema is settled).
- **Model-proposed schemas (curation flow).** You don't have to hand-author `state_schema` up front. Run a new domain with no schema (or a rough one) and the model can **propose** one via `emit_state`'s optional `propose_schema` field — the shape it thinks the state should hold. A proposal is **inert**: it is recorded on the run's transcript (a `context_state` event with `proposed_schema`, and on the run result) for you to review, and it does **not** change validation for that or any run. To **adopt** one, fork the agent def with the proposed schema — `AgentDef fork name=<agent> overlay={"context":{"state_schema": …}}`, then promote it — and subsequent runs validate against it. This is the same propose-then-adopt curation as the ontology, reusing loomcycle's versioned agent-def substrate rather than a bespoke store; nothing an agent proposes takes effect until an operator promotes it.
- **When to use it:** long-horizon procedural work whose progress is a well-defined *state* (files discovered, hypotheses tested, a working directory) rather than a conversation. On loomcycle's benchmark it was the top arm at long horizon on a weak local model. It is **not** for open-ended conversation — the state must be a sufficient summary of the task, which a chat is not. It is opt-in per agent, like every other retention mode.
- **Multi-agent hand-off (the biggest win).** When a fan-out parent spawns a stateful sub-agent (via the `Agent` tool's `spawn` / `parallel_spawn`), the parent receives that child's **final state Σ** as the structured result — not its whole transcript. A single spawn folds the Σ (as JSON) into the child's `tool_result`; a `parallel_spawn` carries each child's Σ as a `state` field on its envelope entry (`{"results":[{"agent":…,"ok":true,"state":{…}}]}`). So a research team of N stateful children hands the parent N compact structured results instead of N growing transcripts — turning an O(T²)-per-agent × N blow-up into N independent O(T) streams. Non-stateful (append/recap) children return their text as before. (Team-orchestrator members still hand results up as text today — the `Team` path is a separate follow-on.)
- **Interactive runs, pause and resume.** An interactive stateful run parks at the end of each turn and waits for the operator, exactly like an append run: the turn boundary on the wire is `awaiting_input`, and the run emits a single `done` only when it actually ends. The operator's message reaches the model as the next **observation**, prefixed `operator:` — it is never written into Σ; the model decides what to record. A runtime pause parks a stateful run between steps, and a resumed or restored run starts from its last recorded Σ and the observation it was waiting on (an action's result, or the operator's message) — never from a replayed transcript. A session continuation of a stateful agent starts from the session's last Σ the same way. An action that was mid-flight when the process stopped is reported to the model as interrupted and is **not** re-run. Manual compaction (`POST /v1/runs/{id}/compact`) is refused with 409 `stateful_run`: Σ is bounded by eviction, not by summarising. Not yet wired: turn-cancel (`POST /v1/runs/{id}/cancel` 409s on a stateful run) and a per-turn step budget. The design rationale lives in RFC DH in the doc store.

#### `mode: auto` — let the resolved provider pick

Rather than hand-picking recap vs stateful per deployment, set `mode: auto` and loomcycle resolves it at run start from the **provider the run actually landed on**:

```yaml
agents:
  worker:
    context:
      mode: auto            # local backend → recap · frontier API → stateful
```

A **local** backend (`ollama-local`, `vllm`, `llamacpp`) resolves to **recap** — schema-free, safe for a weaker model; a **frontier** API resolves to **stateful** — which needs reliable structured output. An **interactive** run takes recap regardless of tier — kept deliberately while interactive stateful chats are being proven in the field (stateful is the less forgiving mode for a model that fumbles its structured reply); an explicit `mode: stateful` is honoured for interactive runs. This is opt-in: an agent with no `context` block, or `mode: append`, is unchanged; an explicit `mode: recap` / `mode: stateful` always wins over `auto`. The mode is fixed at run start from the initially-resolved provider (a mid-run provider fallback keeps the chosen mode). So the same agent runs recap when it lands on your local Ollama and structured state when it lands on a frontier model, with one setting.

The per-run `context` override is available on `POST /v1/runs` and on the MCP `spawn_run` (and fan-out `spawn_runs`); the per-agent block reaches every transport via the resolved def.

#### `recall` — fetch back a detail a distillation dropped

Every retention mode above is **lossy**: compaction summarizes the span it drops, recap keeps only a running note, stateful feeds only the state + the latest observation. That is the point — it keeps a long run affordable — but it means a specific value mentioned early (a token, a file path, a number, a decision) can be gone from what the model sees by the time it needs it. Growing the fed context back is the thing these modes exist to avoid.

`recall: true` closes that gap without regrowing the prompt. As a run distils, each evicted span is embedded into a small **run-scoped index**; the agent gains a `Recall` tool that takes a **free-text** question and returns the most similar *original* spans verbatim:

```yaml
agents:
  long-runner:
    context:
      mode: recap
      recall: true          # off by default; harvest evicted spans + grant the Recall tool
```

So distillation now *shrinks* the fed context while *growing* a searchable index of what it dropped — a needle buried past a distillation boundary stays reachable by asking for it. The query is free text (not an id or exact wording) on purpose: models query fluently in plain language but barely reproduce identifiers, which also makes the tool far likelier to actually be used. `Recall` also transparently searches the agent's **durable memory**, so a fact learned in an earlier session may surface through the same call — the model needn't know where a fact lives.

Notes:
- **The `Recall` tool is auto-granted.** Setting `recall: true` adds `Recall` to the run's toolset automatically — you do **not** also have to list it in `tools:`. (An agent's `tools:` allowlist is otherwise default-deny: an empty list grants *no* tools, so without this a recall agent would have the index but no way to query it.) Recall is read-only over the run's own evicted spans and the agent's own memory, so the auto-grant widens the allowlist but not the trust boundary. Needs an embedder (below); with `recall` off, nothing is granted.
- **Needs an embedder.** The index keys and queries on embeddings, so `memory.embedder` must be configured; without one recall is inert — the index is not built and the tool is not granted.
- **Works in every mode** (`append` + `compaction`, `recap`, `stateful`) — it hooks the same distillation boundary each uses.
- **Off is byte-identical.** `recall` unset/false changes nothing; a resumed run does not re-index (it replays its past distillations).
- Available per-agent and as a per-run `context.recall` override on the same surfaces as the rest of the block.

#### `harvest_to_memory` — keep an evicted span's facts across runs

`recall` (above) keeps an evicted span reachable *within the run*. `harvest_to_memory` is its cross-run sibling: as any distillation mode evicts a span, that span is **banked for the memory consolidator**, which extracts its durable facts into the agent's long-term memory — so a fact the agent learned mid-run survives into future runs:

```yaml
agents:
  long-runner:
    memory_scopes: [user]     # required — consolidation drains user scopes
    context:
      mode: recap
      harvest_to_memory: true # off by default
```

It **generalizes `compaction.memory_flush`** (which banks only on L0 compaction) to the other distillation modes — `recap` evicts spans that `memory_flush` never saw, and a long-lived session that never terminates is one the background consolidator's session scan would otherwise skip entirely; banking its evicted spans gets them consolidated regardless.

Why banking (deferred) rather than extracting inline at each boundary: a measurement (the fact-harvest-quality probe) showed that extracting facts from each distillation span *in isolation* loses the coreference-dependent ones — a fact whose subject was named two spans earlier ("my project *Streaky*" … later "*it* hit 500 users") can't be named from the later span alone, so a per-span extractor drops it while the consolidator's whole-transcript extraction keeps it. Banking hands the consolidator that broader context, so no facts are lost to fragmentation, and it adds no model call to the run's own hot path.

Notes:
- **Needs `user` in `memory_scopes` and a `user_id` on the run** — same prerequisite as `memory_flush` (the consolidator only drains user scopes). A misconfigured agent surfaces a non-fatal error rather than silently never harvesting.
- **Only the conversation is banked.** A span's trusted caller text, the model's replies and operator steers reach the consolidator. Untrusted blocks, tool output (WebFetch, HTTP, MCP results) and the recap or summary text the runtime composed do not. In `stateful` mode an evicted span is tool observations and evicted state, so nothing is banked.
- **Deferred, not immediate.** Facts appear after the consolidator's next pass, not mid-run — which is what cross-run harvest wants (within-run immediacy is `recall`'s job).
- **Off is byte-identical**; a resumed run does not re-bank (it replays its past distillations).
- Available per-agent and as a per-run `context.harvest_to_memory` override.

### Interactive local agents

For a terminal you steer turn-by-turn:

- `unbounded_iterations: true` — an interactive run is operator-driven and Cancel-bounded; don't let the 16-iteration runaway guard end a live session (each steer + each end_turn park burns an iteration).
- add `Interruption` to the agent's `tools` — lets the operator answer the agent's questions inline. Listing the tool enables it; the older separate `interruption: { enabled: true }` flag is no longer required (`kinds` / `max_pending` remain optional policy under `interruption:`).
- `max_tokens: 8192` — the local default (4096) truncates large output.
- `suggestions: { enabled: true }` — optional: offers the operator's likely next message at each park, for one extra model call. See [Suggested next message](#suggested-next-message).

All of this is wired together in [`loomcycle.local-interactive.example.yaml`](../loomcycle.local-interactive.example.yaml), except `suggestions`, which you add yourself.

---

## 6c. Config-driven providers — add a 3rd-party or self-hosted provider

The built-in providers (anthropic / openai / gemini / deepseek / ollama / ollama-local) need no declaration — they ship as an embedded default layer prepended to every config. To add a **3rd-party or self-hosted** provider (vLLM, groq, together, a second Ollama), declare it in a top-level `providers:` map; the id then becomes a valid `provider:` everywhere the patterns above use one — a `models:` alias, a tier candidate, a `provider_priority` entry, an agent pin.

```yaml
# loomcycle.yaml
providers:
  my-vllm:                    # the id you reference in provider:
    driver: openai            # the wire family it speaks (see below)
    base_url: http://vllm.local:8000/v1
    api_key_env: MY_VLLM_KEY  # env-var NAME; OMIT for a keyless endpoint
    max_concurrent: 4         # optional per-provider concurrency cap

models:
  qwen-big: { provider: my-vllm, model: qwen2.5-72b }
tiers:
  high: [qwen-big]            # my-vllm now serves the high tier
```

- **`driver`** picks the compiled-in wire family: `openai` (OpenAI-compatible — groq / together / most self-hosted), `anthropic`, `gemini`, `deepseek`, `ollama`, and the dedicated local drivers **`vllm`** and **`llamacpp`** (both OpenAI-compatible under the hood, with a distinct id so cost rollups + logs read cleanly — default endpoints `http://localhost:8000/v1` and `http://localhost:8080/v1`; keys via `VLLM_API_KEY` / `LLAMACPP_API_KEY` if secured). A typo lists the compiled-in set at `loomcycle validate`.
- **Keyless** endpoints omit `api_key_env` — declaring the provider *is* the opt-in.
- **A vendor's key goes only to that vendor.** On the `openai`, `anthropic`, `gemini`, `deepseek` and `ollama` drivers, a provider that names no `api_key_env` is keyed by the vendor's key name (`OPENAI_API_KEY`, …: a tenant's own stored credential of that name) only while its `base_url` is unset or the vendor's own API host (`api.openai.com`, `api.anthropic.com`, `generativelanguage.googleapis.com`, `api.deepseek.com`, `ollama.com`; scheme, host and port must match, the path does not count). At any other host it gets no key name: no tenant credential is looked up and the call carries no key. A proxy or gateway that needs the vendor key (Azure, an OpenAI-compatible gateway, a regional host) names it: `api_key_env: OPENAI_API_KEY`. The built-in ids (`openai`, …) already name theirs, so re-pointing one keeps its key. `vllm` and `llamacpp` keep `VLLM_API_KEY` / `LLAMACPP_API_KEY`, which are those servers' own.
- Operator entries **deep-merge over** the built-ins, so you can also override a built-in (re-point `ollama-local`'s `base_url`, add a `max_concurrent`) without restating it. `LOOMCYCLE_NO_DEFAULT_PROVIDERS=1` drops the built-ins and declares only your own.
- **Per-provider stream timeouts in YAML** — `options: { header_timeout_ms: 600000, idle_timeout_ms: 600000 }` on any `providers:` entry tunes that provider's first-token and idle windows (a slow local backend's cold model load can exceed the global 60s/90s default). The timeouts are set here only; the `LOOMCYCLE_OLLAMA_LOCAL_*_TIMEOUT_MS` and `LOOMCYCLE_PROVIDER_*_TIMEOUT_MS` variables are no longer read. One still set to a positive number other than the default (raised or lowered) stops the boot until the option is in the yaml: on `ollama-local` for the local pair, and for the global pair on every declared provider that is registered (its key variable is set, or it names none) other than `ollama-local`, `code-js` and the mock provider; the refusal lists the provider ids that lack it. The `anthropic-oauth-dev` provider has no options and always waits 60 s and 90 s.
- **Advertise a local model's window.** vLLM (`--max-model-len`) and llama.cpp (`-c`) fix the context window at server launch — there is no per-request `num_ctx` for them. Set `capabilities: { max_context_tokens: <window> }` on the provider entry so loomcycle's compaction budget, the context gauge, and `Context op=self` match the served window (otherwise it advertises the openai default and can over-claim → truncation). The **`local` preset** (`LOOMCYCLE_PRESETS=base,local`) ships `vllm-local` / `llamacpp-local` templates carrying exactly these settings, commented out, to copy into your own config (`providers:` line included) — `loomcycle presets show local`.

**Per-provider concurrency (`max_concurrent`)** caps the model **calls** in flight to one provider, not its runs: a slot is taken just before a call and given back when the response ends, so nothing is held while a run executes a tool, awaits a sub-agent or waits for its operator. Calls over the cap queue inside loomcycle and never time out, and every call is counted — sub-agents, interactive runs, compaction, the LLM gateway. Its point is a **local model on one GPU**: with `ollama-local: { driver: ollama, max_concurrent: 2 }` the host computes two requests at a time and the agents waiting take turns call by call. Leave cloud providers uncapped.

`max_concurrent` is shorthand for the **chat lane**. A provider can cap each kind of model separately and shape the queue:

```yaml
providers:
  ollama-local:
    driver: ollama
    max_models_in_flight: 1          # different models computing at once (0 = unlimited)
    model_switch_max_wait_ms: 30000  # how long a waiting model can be held off (default)
    lanes:
      chat:     { max_concurrent: 4, quantum_calls: 4, affinity_hold_ms: 5000 }
      decision: { max_concurrent: 2 }
      embedder: { max_concurrent: 2, background_share: 0.25 }
```

- **`affinity_hold_ms`** is the lease: a slot stays reserved that long for the **run** that just used it, so its next call lands on a warm prompt cache. The lease is the run's — it ends when the run does, or when the run stays away longer than the hold. `0` (default) = no reservation.
- **`quantum_calls`** is how many consecutive calls a run may make on its reserved slot while others wait (`0` = unlimited).
- **`background_share`** is the least share of a lane's turns given to background work while live runs also wait (`0` = live runs first).
- **`model_caps`** caps the calls in flight of one model inside a lane — `model_caps: { qwen3.6:latest: 1, ornith-1.5:35b: 1 }` beside `max_concurrent: 4` — for a host that runs some models one request at a time whatever its own parallelism says (on Ollama 0.40.3: the qwen35moe / qwen35 models) next to models that run several. A call to a model at its cap waits in loomcycle's queue rather than inside the host, and calls to other models take the free slots. Keys are model names or `models:` aliases of the provider and cover every context size of the model; each cap is `>= 1` and at most the lane's `max_concurrent` ([details](PROVIDERS.md#lanes-a-queue-per-kind-of-model)).
- **Every model call takes a lane**: a run's calls, the listwise reranker and the unit generator the `chat` lane; the `decision:` block and a `kind: decision` reranker the `decision` lane; the embedder the `embedder` lane; a generated picture (§9r) the `image_generator` lane. Consolidation passes and the operator-run sweeps (re-index, backfill, re-embed, derived units, image descriptions) queue as background work ([details](PROVIDERS.md#lanes-a-queue-per-kind-of-model)).
- **`decision.max_concurrent` and `memory.reranker.max_concurrent` are removed.** A config that still sets either fails to load and names the lane that replaces it. Their built-in bound stays as a floor: while a provider has no lane for them, decisions to it and reranks are each held to 4 in flight. A lane you configure (`max_concurrent` / `lanes` on that provider) replaces the floor, higher or lower.
- **`max_models_in_flight`** stops several models computing at once on a host that cannot take it. For Ollama a model at two different `num_ctx` sizes counts as two. **`models_in_flight_exempt_kinds: [embedder]`** leaves embeddings out of that count, so they do not wait for the chat model; their lane still caps them.
- **`concurrency.provider_queue_depth`** (default: the global `max_queue_depth`) bounds only requests sent directly, outside any run — the LLM gateway (including the OpenAI-compatible routes), `POST /v1/embeddings`, `POST /v1/_decide` and the image-describe route — which are refused (`provider_concurrency_exhausted`; HTTP 429 on the gateway and `/v1/embeddings`) once that many calls wait on the provider. A run's calls always wait.

Full field reference (dialect, `options`, capability overrides) + the concurrency internals: [`docs/PROVIDERS.md`](PROVIDERS.md#config-driven-providers-providers-map).

---

## 7. Agent `.md` frontmatter reference

Agent files live under `LOOMCYCLE_AGENTS_ROOT` (set in the env file; unset, `<LOOMCYCLE_CONFIG_DIR>/agents` when that directory exists). Each `<name>.md` has YAML frontmatter between `---` delimiters; the body is the system prompt.

### Frontmatter fields

Parsed into the `frontmatter` struct by `parseAgent` in `internal/agents/loader.go`:

| Field | Type | Purpose | Notes |
|---|---|---|---|
| `name` | string | Agent identifier | Defaults to filename minus `.md`. If set, must match the filename. |
| `description` | string | Human summary | Surfaces in operator tooling; not sent to the LLM as part of the prompt. |
| **Model resolution** | | | |
| `provider` | string | Explicit provider pin | XOR with `tier:`. With `model:` forms the pin path. |
| `model` | string | Model alias OR full model ID | Aliases expand via the `models:` map (`ExpandModelAlias` in `internal/config/config.go`). |
| `tier` | string | `low` / `middle` / `high` | XOR with `provider`/`model`. Triggers tier-driven resolution. |
| `providers` | `[]string` | Per-agent provider priority | Full replacement of library `provider_priority` for this agent. |
| `models` | `map[tier][]TierCandidate` | Per-agent tier candidate lists | Full replacement of library `tiers[]` for this agent. |
| `effort` | string | `low` / `medium` / `high` | Reasoning-effort hint; each driver maps it to its provider's thinking control. On Ollama `medium` / `high` send `think: true` and `low` sends `think: false`, so the model must be thinking-capable. |
| `max_tokens` | int | Per-iteration assistant output cap | 0 = provider default. |
| `max_context_tokens` | int | Per-agent context WINDOW | RFC CJ. 0 = unset. Local (Ollama) → `options.num_ctx`, winning over the env/provider window. Cloud → caps the effective window (a compaction budget clamped to the model max — can only lower). Distinct from `max_tokens` (output). Content-identifying. |
| **Tool fields** | | | |
| `tools` | string OR `[]string` | Tool allowlist | A comma-string (the Claude Code shape) or a YAML list. Absent or empty = no tools but the defaults (`Context`, `Calc`). This is the only key read: the older `allowed_tools:` spelling is not recognised and is silently ignored, so a file that still uses it loads with no tools. An entry `-Name` removes a tool the runtime adds by default instead of granting one: `Context` (`tools: [Read, -Context]` is Read without Context, the same as `disable_context: true`) and `Calc` (`tools: [Read, -Calc]`). The removal applies after pattern matching, so `["*", -Context]` does not grant Context, and a removal alone grants nothing. `Calc` is added when a run's tools are resolved, never into the stored list: the list a definition is hashed and forked from does not carry it, every tools ceiling treats it as held, and the listings (`list_agents`, `GET /v1/_library/agents`, `loomcycle agents list --json`) show it in `effective_tools`. A tenant's version of a static agent takes the static agent's removals when it resolves. A removal of any other tool is refused at load and at AgentDef create/fork and `register_agent` (leave the tool out instead; the Skill auto-add is governed by `skills: [-*]`). A fork keeps its lineage root's removals. |
| `skills` | `[]string` | Skill access allowlist (RFC BA) | Pattern allowlist governing which skills the agent may list / use / author (on-demand via the `Skill` tool — NOT bundled into the prompt). Entries are `/`-globs with an optional `+`/`-` sign: `doc/*` allow, `-doc/secret` deny, `-*` deny all. Empty/absent = allow all. The `Skill` tool is auto-added unless `skills: [-*]`. |
| **System prompt** | | | |
| (body) | string | Inline system prompt | Everything after the closing `---` line. |
| `system_prompt_file` | string | External prompt path | Mutually exclusive with body. Useful for sharing prompts across agents. |
| **Capability fields** | | | |
| `memory_scopes` | `[]string` | Memory tool scope gate | `agent` / `user` / `tenant`. Unset = the caller's own data: `user`, plus `tenant` when the run belongs to a tenant and is not isolated. A declared list is used as written, never widened. See "Unset scope gates" below. |
| `memory_quota_bytes` | int | Per-agent memory byte cap | 0 = global default. |
| `channels` | object | Channel tool ACL | `{publish: [...], subscribe: [...], listen: [...]}`. `listen` names the channels a run of the agent may listen to (`Channel op=listen`); it does nothing while `channel_listen` is off. See §9q. |
| `agent_def_scopes` | `[]string` | AgentDef tool scope | `self` / `named:<name>` / `any`. Empty = default-deny. `descendants` is refused at load and in an AgentDef create or fork overlay (`descendants is not supported; use self, named:<name> or any`), as it is in `schedule_def_scopes`, `a2a_server_card_def_scopes` and `a2a_agent_def_scopes`: it never walked the lineage it promised and granted every name, as `any` does. A definition stored before carrying it keeps loading and that grant authorises nothing (logged when it refuses). |
| `evaluation_scopes` | `[]string` | Evaluation tool scope | `submit_self` / `submit_siblings` / `submit_descendants` / `submit_any` / `read_any`. Unset = `[submit_self]`: the agent may evaluate its own run and nothing else. See "Unset scope gates" below. |
| `tool_modes` | map | Narrow a granted tool to its read operations, or to every operation but its deletes | `{Document: read, Path: read}`: a tool in `read` mode runs only its read ops, and a write op (`import_md`, `update_chunk`, Path `mkdir`, …) is refused before the tool runs, with an error naming the op and the mode; nothing is changed. The refusal is at dispatch, so it holds for every call the run makes: the model's, a `code-js` agent's, a hook's. `Document` takes `read` or `no_delete`, `Path` takes `read`, `Memory` takes `no_delete`, and each tool must be in `tools`; anything else fails config load and AgentDef create/fork. **`no_delete` mode** (`{Document: no_delete, Memory: no_delete}`) runs every op except the ones that delete stored data: `Document` `delete_document`, `delete_chunk` and `move_documents` with `dangling: drop`; `Memory` `delete`, and a `sql_exec` whose statement starts with `DROP`, `ALTER` or `TRUNCATE`. Writes and overwrites still run: `update_chunk` keeps its revisions, but `Memory op=set` and SQL `DELETE` or `UPDATE` are not refused. The bundled `chat` agents hold both tools in `no_delete` mode; to let one delete, set `tool_modes: null` on it in an operator overlay. Where two modes meet (a parent run and its child, an operator's static agent and a tenant's version, an author and the agent it writes, a fork and its parent), the stricter one holds: `read` over `no_delete` over the whole tool. Each op's class is listed beside the tool (`internal/tools/builtin/toolmode_ops.go`); an op that can write in any case is a write, except `classify` with `write: report`, `find_duplicates` without `propose: true` and `resolve_anchor` without `create_placeholder: true`, which are reads. Unset = every tool whole. A sub-agent holds its own modes plus every read mode of the run that spawned it, so a read-mode run cannot write through a child whose definition holds the tool whole; a resumed sub-run is held to them again. Not per-run overridable. The tools hold the mode themselves too, so a write another tool makes through them in-process is refused the same way: `File op=import`, a `Crypto` result written `to: document:…`, and a `TeamDef op=run` with `board_chunk_id` (which writes the board chunk's status) are refused for a run holding `Document` in read mode. A runtime-defined agent: an author holding a tool in read mode may grant it only in read mode, whatever version it forks; a fork may add a read mode, and no create, fork or promote may drop one the lineage holds (its active or newest version, or the operator's static definition of the agent) unless the call is made on the operator plane; a tenant with no active version of its own is also held to the shared tier's lineage, whose agent its runs resolve; a team's own agent is held to the read modes of the agent of the same name in the team's active version and in the newest team version that declares it; an operator's read mode on a static agent also holds over a tenant's own version of it. **What a read mode does not cover:** writes other tools make by their own means, not through `Document` or `Path` — `Memory op=set` with a `path` registers a Path-tree name, `Document` held whole writes its own Path-tree names (so `Path: read` alone does not stop them), and `Write`, `Edit`, `Workspace` or `Git` reach files; and the runtime's own prompt assembly, which may provision the operator's user-root, tenant-root and ontology templates on first reference. Reported by `Context op=permissions`. Authority, not content: not part of `content_sha256`. |
| `shell_credentials` | — | Removed in v1.172.0 | With no shell there is nothing to narrow. The key, `[]` included, refuses the start in yaml and in a markdown agent; a stored definition that holds it runs without it. A workspace reaches an API through an egress route instead. See [MIGRATING-FROM-BASH.md](MIGRATING-FROM-BASH.md#shell_credentials). |
| `git_remote` | `[]string` | Git tool network operations | `fetch` (clone, fetch, pull, ls_remote) and `push`; `push` needs `fetch` alongside it, so `[push]` alone is refused, as is any other value. Unset or `[]` = none: the `Git` tool works on local repositories only. A push also needs its host in `LOOMCYCLE_GIT_PUSH_HOSTS` (a boot warning says so when that is empty). A sub-agent may perform an operation only when both it and its parent may. Not per-run overridable. An agent defined at runtime may be given only operations its author's run holds (plus those of the version it forks). |
| `document_sync` | `[]string` | Document sync directions (RFC IC) | `pull` and `push`, each at most once; any other value stops the load and AgentDef create/fork. Inside a run, Document `set_remote`, `sync`, `diff_remote` and `unbind` need the binding's direction listed (for `sync`, the direction it runs in) (`both` needs both), asked before the remote is reached. Unset or `[]` = none from a run, whatever the run may write. Off-run callers (operator, HTTP, MCP) need no grant; the document's `sync` and `write` checks still apply. Separate from `git_remote`. A sub-agent holds a direction only when both it and its parent run hold it. Not per-run overridable; not part of `content_sha256`. An agent defined at runtime may be given only directions its author's run holds (plus those of the version it forks). |
| `workspace` | object | Workspace access (RFC GW) | `{ops, open, share, egress, engine}`: `ops` is a subset of `read`, `write` and `exec` (each at most once); `open: true` lets the agent open workspaces of its own (default false); `share: true` lets it share a workspace it owns with another run of its user, handing over only operations it holds and never commands (default false); `egress` names the routes (`workspace.egress.routes`, or a tenant's) a workspace it opens may reach the network through, each once (unset = none; alone it grants nothing); `engine` is the least isolating engine it accepts, `host` or `container` (unset = any). Any other key is refused. Unset = no workspace access. A sub-agent holds only the operations both it and its parent run hold, may open (or share) only when both may, keeps only the routes both list, and is held to the stricter engine. Not per-run overridable. An agent defined at runtime may be given only what its author's run holds (plus what the version it forks holds); a member may not set it. Inert until the `Workspace` tool exists (a boot warning says so when the tool is not in `tools`). |
| `statement_methods` | `[]string` | Methods a code agent may stamp on the document relations it writes | `rule` (code found the relation) and/or `extractor` (a model the code drives found it), and/or `judge` (the run may record a judge's verdicts on the proposals the review policy routes to the judge, and rule on them at or above the policy's floor, through `judge_statements`; it stamps no method and alone grants neither `maintain_statement` nor the lease); `link` (a run's `link_chunks` in the tenant scope is asserted rather than filed as a proposal for review), and/or `remember` (a run may call `Document op=remember`); any other value, or one listed twice, fails config load. Unset or `[]` = none: a relation the agent's run writes is stamped `agent`, and in the tenant scope filed for review. With `rule` or `extractor`, a run names its method per write (`method: rule:<name>` on `propose_statement`, `maintain_statement`, or `upsert_chunk`'s `relation`), may call `maintain_statement`, and may take a document `lease`. `rule`, `extractor` and `judge` are honoured only for `provider: code-js`: refused at config load and at AgentDef create/fork for a model-driven agent; `link` and `remember` stamp no method and are accepted on any provider. A fork may narrow it, never widen it. Not per-run overridable; a sub-agent holds only its own definition's grant. Authority, not content: not part of `content_sha256`. See "`statement_methods` — code agents that maintain relations" below and [DOCUMENTS.md](DOCUMENTS.md), "Relations as statements". |
| `volume_def_scopes` | `[]string` | VolumeDef tool scope | `any` / `named:<volume>`. Empty = default-deny. Gates create/delete/purge of dynamic volumes; get/list are tenant-scoped reads. See §9d.1. |
| `design_def_scopes` | `[]string` | DesignSystemDef tool scope | `any` / `named:<design>`. Empty = default-deny. Gates create/fork/retire/promote of the tenant's stored FluidUI design systems (RFC HM Amendment 4); reading one and naming it as a surface's `design.system` need no grant. A sub-agent holds it only where its parent does. See [FLUIDUI.md](FLUIDUI.md#a-tenants-own-design-systems). |

**`statement_methods` — code agents that maintain relations.** Every document relation is a statement that records how it was made. A person's write is `manual`, and later passes never undo it; a run's own `link_chunks` is `agent`. A rule that found a citation in an imported law is something else. The store must say so: only a `rule:` proposal can be asserted without review (for a kind the tenant's vocabulary marks auto-asserting), and a maintenance pass may expire, demote or merge a relation only when a person did not write it. `statement_methods` grants that standing:

```yaml
agents:
  citation-linker:
    provider: code-js                  # required: the grant is refused on any other provider
    tools: [Document]
    memory_scopes: [tenant]            # the tenant scope needs both grants
    sql_scopes: [tenant]
    statement_methods: [rule, extractor]
```

- **code-js only.** A `rule:` method claims that code made the relation, and only a code-js body is code. The field is refused at config load, and at AgentDef create or fork when the merged definition's provider is not `code-js`, so a fork that moves a code agent onto a model cannot keep it. A definition that reaches a run some other way holds no grant unless it runs code. The code agent itself needs its `agent_code/<name>/index.js` (or an inline `code:` body); see `Context op=help topic=code-agents`.
- **What it unlocks.**
  - **Stamping a method:** a run names `method: rule:<name>` or `extractor:<name>` (the name is 1–64 of `a-z 0-9 _ . / -`) on `propose_statement`, `maintain_statement` and an `upsert_chunk` `relation`. A method outside the grant, or a malformed one, is refused with `method_not_granted`.
  - **Upkeep:** the `maintain_statement` op (verify, expire, demote, merge, mark or re-point evidence, flag), which no other agent may call.
  - **Exclusive passes:** a named document `lease` (and `release`), so two passes of one kind never work a scope at once.
  - **Auto-assert:** a `rule:` proposal of a kind the tenant's vocabulary marks auto-asserting, with every quote in a chunk, is asserted directly.
- **`link` and `remember` (any provider).** In the tenant scope, which every user and agent of the tenant reads, a relation a run chooses is filed as a proposal for review unless the agent holds `link`: its `link_chunks` (method `agent`, the run's agent as actor), the relation an `upsert_chunk` fact states (a code agent's granted `rule:` relation holds; an `extractor:` one is always filed for review in the tenant, `link` or not), the links an `import_md` trailer or edition (`amends`) and an `import_canvas` write, and the relations `copy_documents` / `move_documents` carry into the tenant scope (their rulings are not carried either). In the user and agent scopes they are asserted. The memory bundle's consolidator holds `link`. A run may call `remember`, which files a fact as something a person said, only with `remember`; without it the call is refused and the run is pointed at `propose_statement` / `upsert_chunk`. A person's off-run call (the operator, a member over HTTP or MCP) needs neither.

  An `extractor:` proposal is never auto-asserted: a model found it, so a person reviews it — unless the tenant's review policy (the ontology's Review section; see [DOCUMENTS.md](DOCUMENTS.md#review-policies)) says otherwise. With a Review section, the policy decides every proposal and `@auto_assert` does not apply.
- **Fork narrows, never widens.** A definition authored from inside a run may list only methods its author's run may stamp; a fork may list only what the version it forks already holds, even when the author holds more. The grant is what lets a body's writes skip review, so the operator decides which bodies hold it.
- **Not per-run overridable**, and a sub-agent holds only its own definition's grant.
- **Authority, not content.** Not part of `content_sha256`: granting or narrowing it does not change the agent's content hash.

**`document_sources.<name>.trust` — what a sync pull files.** A document source (a peer loomcycle a document is bound to with `Document op=set_remote`) declares how a `sync` pull files the statements it carries:

```yaml
document_sources:
  hq-docs:
    config: { base_url: "https://hq.example:8787", api_key_env: LOOMCYCLE_HQ_DOC_KEY }
    trust: asserted      # default proposed
```

- **`proposed` (the default, also when unset):** each pulled statement is filed for review here, with `attributes.origin_method: peer:<name>` and the peer's own method and status kept as `peer_method` / `peer_status`. A statement that already holds here is never changed by such a pull: its envelope is kept and the peer's quotes are not added.
- **`asserted`:** the peer's asserted statements stay asserted (still recorded as `peer:<name>`, never as a person's), and a statement an earlier pull wrote follows the peer's changes.
- Only the operator plane may declare `asserted` on a runtime `DocumentSourceDef` (an admin, the legacy token, or a tenant operator in its own tenant); a run or a member authors sources as `proposed`, and must say so when it forks a trusted one (the Web UI sends `proposed` for them). Any other value fails config load.

**`document_sources.<name>.kind: git` — a repository as a sync source (RFC IC P2).** A document or a folder bound to it syncs with a file or a directory of the repository (see [DOCUMENTS.md](DOCUMENTS.md#sync-with-a-git-repository)):

```yaml
document_sources:
  handbook-repo:
    kind: git
    config:
      base_url: "https://git.example.com/acme/handbook.git"
      api_key_env: "$cred:handbook-forge"   # or $ghapp:<name>; empty = anonymous
      allow_default_branch: false           # default; true lets bindings push to the default branch
```

- `base_url` is the repository's https URL; `api_key_env` is empty or a `$cred:` / `$ghapp:` reference (an env-var name is refused). The credential resolves at each sync for the binding's subject, user over tenant, and only for a repository its `allowed_urls` cover.
- The host must be in `LOOMCYCLE_GIT_SOURCE_HOSTS` (and `LOOMCYCLE_GIT_PUSH_HOSTS` to push); the HTTP peer allowlists do not apply. Limits are the Git tool's.
- `allow_default_branch` (git only, default off): a push to the branch the remote's HEAD names is refused without it. On a runtime `DocumentSourceDef` only the operator plane may set it.
- `tenancy_strategy`, `trust` and `api_version` are refused on a git source.

**`document_sources.<name>.kind: skybits` — a Skybits doc as a sync source (RFC IC P5).** A document bound to it syncs with one Skybits doc, by section, through a mounted MCP server (see [DOCUMENTS.md](DOCUMENTS.md#sync-with-a-skybits-doc)):

```yaml
document_sources:
  skybits:
    kind: skybits
    config:
      mcp_server: skybits      # the mcp_servers entry (or a tenant's MCPServerDef) to sync through
```

- `mcp_server` is required; `base_url`, `api_key_env`, `api_version`, `allow_default_branch`, `tenancy_strategy` and `trust` are refused. The server carries its own credential (an `$oauth:` or `$cred:` header), resolved at each sync for the binding's subject.
- The server must be mounted for the binding's tenant (static `mcp_servers`, or the tenant's own) and its tools filter must show `read_document`, `document_history` and `edit_document`; a sync calls no other tool. The binding's subject needs `invoke` on `mcp:<server>/<tool>` where access-control rules are in force.

**`document_sources.<name>.kind: google_docs` — a Google Doc as a sync source (RFC IC P5).** A document bound to it syncs with one Google Doc, by section, through a mounted Google Docs MCP server (see [DOCUMENTS.md](DOCUMENTS.md#sync-with-a-google-doc)):

```yaml
document_sources:
  gdocs:
    kind: google_docs
    config:
      mcp_server: gdocs        # the mcp_servers entry (or a tenant's MCPServerDef) to sync through
```

- `mcp_server` is required; `base_url`, `api_key_env`, `api_version`, `allow_default_branch`, `tenancy_strategy` and `trust` are refused, as for a skybits source. The server carries its own credential, resolved at each sync for the binding's subject.
- The server's tools filter must show `read_doc` and `update_doc`; a sync calls no other tool and needs no Drive tool. The binding's subject needs `invoke` on `mcp:<server>/<tool>` where access-control rules are in force.

**The server it names.** Google's own Docs MCP server is `https://docsmcp.googleapis.com/mcp/v1`. It needs two headers:
- `Authorization: Bearer <token>`, a Google access token with the `documents` or `drive` scope;
- `X-Goog-User-Project: <project-id>`, a Google Cloud project with `docs.googleapis.com` and `docsmcp.googleapis.com` enabled. Without it, every call is refused with HTTP 403.

```yaml
mcp_servers:
  gdocs:
    transport: streamable-http
    url: https://docsmcp.googleapis.com/mcp/v1
    headers:
      Authorization: "Bearer $oauth:gdocs"
      X-Goog-User-Project: <project-id>
```

`$oauth:gdocs` is an OAuth credential with a static client (RFC IM): an OAuth client you create in the Google Cloud console, connected once by the authorization code flow, after which loomcycle refreshes the access token itself. Its redirect URI is `<LOOMCYCLE_PUBLIC_URL>/v1/_oauth/credential/callback`, so `LOOMCYCLE_PUBLIC_URL` must be set. See [CREDENTIALS.md](CREDENTIALS.md#a-client-you-registered-yourself--registration-static-and-the-code-flow-rfc-im) for the credential and [DOCUMENTS.md](DOCUMENTS.md#sync-with-a-google-doc) for the setup end to end. A Google access token stored as a `$cred:` also works, for a one-hour test only.

**Unset scope gates.** `memory_scopes` and `evaluation_scopes` used to deny everything when empty. They now resolve, at run time, to what the caller already owns: `memory_scopes` to `user` (plus `tenant` for a non-isolated tenant member) and `evaluation_scopes` to `[submit_self]`. Two yaml-only gates follow the same rule: unset `sql_scopes` resolves to `[user]` and unset `history_scope` to `[user]`. The three `user` defaults need a `user_id` on the run; a run without one gets nothing. `agent_def_scopes` and `volume_def_scopes` are unchanged: empty still denies.

To grant none, set the gate to `["-*"]` in a definition overlay (AgentDef create / fork). The config loader does not accept that value: in a `.md` file or the operator yaml it fails config-load as an unknown scope. For a static agent, leave the tool itself (`Memory`, `Evaluation`, `History`) out of `tools:`.

**Not frontmatter keys.** The loader reads only the fields of the `frontmatter` struct and silently ignores any other key. `sampling`, `compaction`, `context`, `tool_choice`, `output_format`, `prompt_cache`, `volumes`, `sql_scopes` and `history_scope` are not in that struct, so in a `.md` file they do nothing. Set them on the agent's entry in the operator yaml `agents:` map (below) or in a definition overlay.

- `sampling` — `temperature` / `top_p` / `top_k` / `frequency_penalty` / `presence_penalty` / `seed` / `stop`. Each driver applies what its provider supports, drops the rest. `temperature: 0.0` is deterministic (≠ unset). Overridable per-run on `/v1/runs` (`sampling`), merged per field (per-run wins). See `Context op=help topic=sampling`. Anthropic drops temperature/top_p when `effort` engages thinking, and drops temperature/top_p/top_k outright on the models that reject non-default sampling (Opus 4.7 and later, Sonnet 5.x, Haiku 5.x, Fable, Mythos — direct or on Bedrock).
- `prompt_cache` — `conversation` (`auto` / `off`) and `ttl` (`5m` / `1h`): what the provider is asked to cache. Unset = the conversation is cached, for 5 minutes. Merged per field. Not part of `content_sha256` (it changes cost, not output). Overridable per-run on `/v1/runs` (`prompt_cache`), and inherited by sub-agents. See [Prompt caching](#prompt-caching-the-conversation).
- `volumes` — names of top-level `volumes:` entries the agent's file/exec tools may use. Empty = implicitly bound to `[default]`. Confines the agent to exactly the named volumes (does NOT also grant `default`). See §9d.

### Worked examples (real agents from jobs-search-agent)

**Bare tier-driven** — resolver picks everything:

```yaml
---
name: feedback-triage
description: Triage free-form feedback...
tier: low
tools: []
---
```

**MCP tools + tier**:

```yaml
---
name: qa-agent
description: Q&A answer generator for job applications.
tier: middle
tools:
  - mcp__jobs__getAgentContext
  - mcp__jobs__getApplication
  - mcp__jobs__postApplicationQaAnswers
---
```

Note: write `tools:` once. A comma-string (`tools: Read, Grep`, the Claude Code shape) and a YAML list are read the same way, so one key serves both consumers. A file that carries the key twice does not load: the frontmatter parse fails with `mapping key "tools" already defined`.

**Alias pin with skills** — privacy-sensitive agent locked to sonnet:

```yaml
---
name: cv-rewriter
description: Rewrites CV or Cover Letter text...
tools:
  - mcp__jobs__getAgentContext
  - Read
  - Skill
skills:
  - voice-applier
  - cv-voice-applier
model: sonnet
---
```

No `tier:` — uses pin path. `model: sonnet` expands via `models:` alias to `(anthropic, claude-sonnet-5-5)`. This agent never falls through to a non-Anthropic provider.

**Defining skills inline (the top-level `skills:` map)** — instead of a `LOOMCYCLE_SKILLS_ROOT` directory of `SKILL.md` files, you can define skills directly in YAML, at the same level as `agents:` and `models:`:

```yaml
skills:
  voice-applier:
    description: Apply the house voice to drafted copy.   # informational
    tools: [Read]     # must be a SUBSET of the invoking agent's tools (enforced at invoke)
    body: |
      When rewriting, prefer active voice and short sentences …
agents:
  cv-rewriter:
    tools: [Read]              # `Skill` is auto-added (RFC BA)
    skills: [voice-applier]    # allowlist: this agent may list/use/author `voice-applier`
    model: sonnet
```

Inline skills join the on-demand catalog alongside `LOOMCYCLE_SKILLS_ROOT` (inline wins on a name collision); either source alone is fine — **no skills root is required** when every skill is defined inline. Inline skills **merge by key across config layers** (§9e), exactly like `agents:` — so a bundled config layer can ship an agent *and* its skills together, and a later layer can override a skill by re-declaring its key. The agent's `skills:` field is a **pattern allowlist** (RFC BA), not a bundle list: it governs which skills the agent may list / use / author. Bodies are loaded on demand via the `Skill` tool, never baked into the prompt. The security invariant holds at **invoke time**: a skill's `tools` must be ⊆ the invoking agent's, or the load is refused. (`SKILL.md` frontmatter uses the hyphenated `allowed-tools`; the inline map uses `tools` to match the rest of the loomcycle YAML.)

**Multi-tool research agent**:

```yaml
---
name: company-researcher
description: Researches ONE company for a job application...
tier: middle
tools:
  - WebSearch
  - WebFetch
  - mcp__brave-search__brave_web_search
---
```

Mix of built-in tools (WebSearch, WebFetch) and an MCP tool. Tier-driven resolution applies.

### Claude-Code compatibility

The same `.md` file works in both Claude Code and loomcycle. **Claude-Code-honoured fields**: `name`, `description`, `tools`, `model`. **Loomcycle extensions**: `tier`, `models`, `providers`, `effort`, `max_tokens`, `max_context_tokens`, `skills`, `system_prompt_file`, `memory_scopes`, `memory_quota_bytes`, `channels`, `agent_def_scopes`, `evaluation_scopes`, `tool_modes`, `git_remote`, `workspace`, `statement_methods`. Claude Code ignores unknown keys; loomcycle treats the format as a superset. One `tools:` key serves both: write it as a comma-string (the Claude Code shape) or as a YAML list, and loomcycle reads either. The older `allowed_tools:` key is no longer read — rename it to `tools:`.

### Operator-yaml `agents:` overlay

The operator yaml's `agents:` map can override any frontmatter field at the deployment level. Useful when you want different model resolution per deployment without forking the .md files. Merge logic is `mergeAgentDef` in `internal/config/config.go` (called from `discoverAgents`):

- Scalar fields (string, int): YAML non-zero value wins
- Boolean fields: YAML `true` switches the field on; YAML `false` is the zero value, so an overlay cannot switch off what the .md enabled
- Slice/map fields: YAML `nil` keeps the discovered value; YAML non-nil (even `[]`) is an explicit override
- `system_prompt` and `system_prompt_file` are mutually exclusive — setting one in YAML clears the other from the merged struct

Example overlay:

```yaml
# loomcycle.yaml
agents:
  cv-rewriter:
    # Override the agent's pin for THIS deployment only.
    # The .md says `model: sonnet`; this deployment runs it on another alias.
    model: opus
```

An overlay replaces a value; it cannot clear one. `model: ""` is the zero value, so it reads as "not set" and the discovered `sonnet` stays. That is why a `.md` that pins `model:` cannot be moved onto a tier from yaml: adding `tier: high` leaves both the pin and the tier on the merged definition, and config-load fails with `cannot set both explicit provider/model pin and tier (pick one)`. Change the routing mode in the `.md` itself.

### System-prompt placeholders

A `system_prompt` may contain placeholders the server expands at run start, before the first model call. Two closed-set families; anything outside the set **fails config load** rather than silently rendering nothing. Each family has a no-argument form any definition may use, and an argument form (a second colon) only an operator-written definition may use.

| Placeholder | Expands to |
|---|---|
| `{{tool:Context.tools}}` | the framed result of calling `Context op=tools` — the agent's own resolved tool inventory, one compact line per tool |
| `{{tool:Context.guide}}` | the framed result of `Context op=guide` — a per-tool call digest (the `op` enum, required arguments, and a one-line usage hint) for the agent's resolved tools: *how* to call each one |
| `{{tool:Context.capabilities}}` | the framed result of `Context op=capabilities` — what the deployment supports (memory, documents, search, sandbox, …) plus its numeric limits; carries no secrets or infrastructure detail |
| `{{memory:core_blocks}}` | every attached core memory block's value (auto-appended if blocks are attached and no placeholder is placed) |
| `{{memory:user_info}}` | the operator-authored user-root document + the learned `human` block |
| `{{memory:search_request}}` | an LLM-free retrieval against the run's initial user input |
| `{{memory:consolidation_bands}}` | the deployment's duplicate-detection similarity bands |
| `{{identity}}` | the person the run acts for, from its access-control set: display name and status (from their user record in the run's tenant), group names, and the tools their access rules withheld — a snapshot at run start, framed as data, with a runtime line after it when the account is `pending`. Renders nothing when the run acts for nobody (open mode, a trigger with no owner) and in a team node's templates. Values are folded onto one line and bounded (16 groups / 16 tools, then a count), and the block is exempt from `memory_inject_max_tokens` |
| `{{help:<topic>}}` | the call examples of that help article (`Document/search`, `Path/ls`, `scopes`, …), one `<Tool> <arguments JSON>` line per call, results and prose left out — the examples built into the server, checked against each tool's schema, so a prompt's call card does not drift from the tool. Any spelling `Context op=help` accepts for a built-in topic works (case, alias, `.` or space as separator); topics from `LOOMCYCLE_HELP_ROOT` cannot be named. Unframed; 8 KiB per prompt text (the agent's system prompt and each team template are expanded, and budgeted, separately). An unknown topic, a topic with no call examples or a malformed placeholder is refused where the prompt is written (config load, AgentDef create/fork, register_agent, team templates); a stored definition is never refused over it — a dropped topic renders nothing |
| `{{tool:WebFetch:<url>}}` | the framed body of that page, fetched once at run start — **operator-written definitions only**, host must be on `http_host_allowlist` |
| `{{tool:WebSearch:<query>}}` | the framed results of that search — **operator-written definitions only** |
| `{{memory:key:<key>}}` | one stored memory entry, under the run's own scope — **operator-written definitions only** |
| `{{memory:search:<query>}}` | the top matches for that query, under the run's own scope — **operator-written definitions only** |

```yaml
agents:
  assistant:
    tools: [Read, Write, Grep, WebSearch, Memory]
    system_prompt: |
      You are a helpful assistant.

      ## Tools
      {{tool:Context.tools}}

      Choosing among them:
      - Files: Grep to locate first, then Read.
```

**`{{tool:<Tool>.<op>}}` is limited to an allowlist of read-only calls — `Context.tools`, `Context.guide`, `Context.capabilities`.** Prompt assembly runs at every run entry, sub-agent spawn and resume, so a placeholder naming a mutating tool would write on each one, and one naming `Agent` would spawn during its own parent's assembly. A runtime-authored agent's system prompt is model-writable, so what may be called from a prompt is deliberately not model-chosen. `{{tool:Bash.run}}` is a boot error that lists what is allowed.

**The ARGUMENT forms — a second colon — are gated on who WROTE the definition.** `{{tool:WebFetch:<url>}}`, `{{tool:WebSearch:<query>}}`, `{{memory:key:<key>}}` and `{{memory:search:<query>}}` are available to a definition an **operator** wrote (static YAML, or one authored through an operator's own session — `operator_authored` on the row). A definition an agent wrote may use every no-argument placeholder above; its argument forms render nothing and the refusal is logged with the reason. Existing definitions are unaffected: the gate covers only the argument forms, so nothing that worked before stops working on upgrade. `{{tool:Bash:...}}` is a boot error, like the no-argument form.

**In a TeamDef node's `system` / `input` templates the author is the TEAM**, so it is `operator_authored` on the *teamdefs* row that decides — not the agent the node dispatches to. The two are independent: an operator-written team may use the argument forms while dispatching to an agent-written agent, and a team an agent wrote may not, whichever agent it names. A team node's prompt is also the only place `${...}` variables resolve, which makes it the only path where a *parameterised* fetch can happen — and the one the host allowlist below is really guarding.

**A fetch is bounded twice more.** The argument may contain `${...}` so a fetch can be parameterised from workflow variables — but a resolved URL's **host must be on the operator's static `http_host_allowlist`**, so a variable can never aim the runtime at a host the operator did not list; an unlisted host is refused and the refusal names it. And the network work is bounded by one 5-second budget for the whole assembly and **fails soft**: a refused, unreachable, slow or empty page renders nothing and the run proceeds. Write the prompt so it still reads correctly when the section is absent. (`WebSearch` takes a query, not a target, so the host allowlist does not apply to it.)

Use them in place of a hand-written tool list, which cannot be kept in sync with the `tools:` list beside it — the bundled `chat/*` agents had drifted to naming 12 of their 17 tools. Keep the *guidance* hand-written (which tool to prefer, when to reach for one); let the *inventory*, the *call digest*, and the *capabilities* be generated. Note these add no capability: the full schemas are already sent on every request. They exist because smaller local models under-attend to that array and act as though they have no tools — starting "blind" on which op to call and which fields are required — until asked to check.

**`inject_tool_guide: true`** on an agent delivers the runtime knowledge automatically: prompt assembly appends whichever of `{{tool:Context.capabilities}}` and `{{tool:Context.guide}}` the prompt does not already place (mirroring how `core_blocks` auto-appends). It defaults **off**, so an agent that never sets it is byte-identical to before. The bundled `chat/*` and `doc/manager` agents enable it.

Shared rules: a leading backslash escapes (`\{{tool:Context.tools}}` renders literally); names are case-insensitive; expanded content is framed as reference data and cannot forge its own delimiter; a placeholder appearing *inside* expanded content stays literal; each family has an independent token budget (memory's is `memory_inject_max_tokens`, default 1024, and it also covers the argument forms' content, so a fetched page cannot truncate the tool inventory) so the two never compete on prompt order; expansion is deterministic, so provider prompt-caching still hits. Agents can read the same reference at runtime via `Context op=help topic=system-prompt-placeholders`.

---

## 8. Conflict resolution — what wins when

Single reference table:

| Conflict | Winner | Where enforced |
|---|---|---|
| `tier:` AND (`provider:` / `model:`) both set | **Config-load fails** (an AgentDef create / fork is refused the same way) | `ValidateRoutingMode` in `internal/config/config.go` |
| `tools:` AND the old `allowed_tools:` both set | `tools:` is read; `allowed_tools:` is an unknown key and is ignored, with or without `tools:` | the `frontmatter` struct in `internal/agents/loader.go` (it has no such field) |
| Body AND `system_prompt_file:` both set | **Config-load fails** when one definition ends up with both. A YAML overlay that sets either one clears the other first, so an overlay never trips this | `resolveSystemPromptFiles` (the refusal) and `mergeAgentDef` (the clear) in `internal/config/config.go` |
| Agent `providers:` AND user_tier `provider_priority` both set | **Intersection** (agent-order); empty → `ErrTierAgentNotAvailable` | `priorityFor` in `internal/resolve/matrix.go` (`Resolve` returns the error) |
| Agent `models[tier]:` set | Replaces library `tiers[tier]` AND user_tier `tiers[tier]` for this agent | `candidatesFor` in `internal/resolve/matrix.go` |
| user_tier `tiers[tier]:` set (no agent override) | Replaces library `tiers[tier]` | `candidatesFor` in `internal/resolve/matrix.go` |
| Discovered .md field AND operator-yaml `agents:` overlay both set | YAML non-zero wins; nil slice keeps .md value | `mergeAgentDef` in `internal/config/config.go` |
| `model: sonnet` (alias) AND `models:` map has `sonnet` | Alias expands to `{provider, model}` from the map | `ExpandModelAlias` in `internal/config/config.go` |
| `model: claude-sonnet-5-5` (literal, no alias) | Used as-is as the model ID | `ExpandModelAlias` in `internal/config/config.go` (a non-alias passes through) |
| Probe says provider unreachable | Resolver skips all that provider's candidates | `isAvailableLocked` in `internal/resolve/matrix.go` |
| Provider has no API key set | Marked excluded, treated like unreachable | `runResolveProbeOnce` in `cmd/loomcycle/main.go` calls `SetExcluded` in `internal/resolve/matrix.go` |

---

## 9. Validation + verification

### At config-load

Loomcycle validates the yaml at startup. Common errors:

| Error message | What's wrong |
|---|---|
| `agent "X": cannot set both explicit provider/model pin and tier (pick one)` | `tier:` AND `provider:`/`model:` both present on the same agent |
| `agent "X": no model, no tier, and no defaults.model` | Agent has neither and operator has no `defaults.model` fallback. An agent that declares only capability grants gets a longer form of this message, pointing at a bundle missing from `LOOMCYCLE_PRESETS` / `LOOMCYCLE_CONFIG_DIR`. |
| `user_tiers: a "default" entry is required when the user_tiers block is populated (…)` | You set `user_tiers:` but didn't include `default:` |
| `provider_priority[N]: unknown provider "X" (known: […])` | A `provider_priority` entry doesn't match a registered provider. Per overlay: `user_tiers.<name>.provider_priority[N]: unknown provider "X"`; per agent: `agent "X": providers[N]: unknown provider "X"`. |
| `tiers.<tier>[N]: unknown provider "X"` | A tier candidate names an unregistered provider. Per overlay the path is `user_tiers.<name>.tiers.<tier>[N]`; per agent, `agent "X": models.<tier>[N]`. |
| `models.<alias>: unknown provider "X"` | A `models:` alias names an unregistered provider |

Every message is prefixed `config: `. There is no alias-cycle error: an alias expands once, to the literal `model` it names, so aliases cannot chain.

### At runtime — inspect the resolver matrix

`/v1/_resolver` returns the live availability matrix (auth-gated by `LOOMCYCLE_AUTH_TOKEN`):

```sh
curl -s -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  http://localhost:8787/v1/_resolver | jq .
```

Shows: which providers are reachable, which models each lists, which models are stalled, the last probe time. Useful for confirming "is ollama-local actually probing successfully?"

### At runtime — force an immediate re-probe

The resolver re-probes every provider every 15 minutes. If a transient outage (DNS hiccup, brief upstream blip, the VM losing egress for a few seconds) stalls every provider mid-probe, runs can 503 for up to a full interval until the next tick. `POST /v1/_resolve/probe` triggers an immediate, synchronous re-probe so an operator can unstick the matrix without a restart (a restart drops in-flight runs):

```sh
curl -s -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  http://localhost:8787/v1/_resolve/probe | jq .
```

Returns the **post-probe** matrix in the same shape as `GET /v1/_resolver`. A provider still unreachable after the probe comes back as `reachable: false` with its `last_error` set — that's data, not an error (200). The endpoint only 503s when it can't probe at all: `resolver_unavailable` (degraded startup, no resolver) or `probe_unavailable` (no probe loop wired, e.g. a degraded startup). Also handy for post-deploy / post-config validation before serving traffic.

The same operation is available through every transport that consumes the Connector: gRPC `ResolveProbe`, the MCP meta-tool `resolve_probe`, and the TypeScript client's `client.resolveProbe()`.

### At runtime — reload changed config (`POST /v1/_config/reload`)

Edited a config file and want it live without a restart (which drops in-flight runs)? `POST /v1/_config/reload` **re-assembles** the layered stack the server booted with (presets → `LOOMCYCLE_CONFIG_DIR` → `--config`), re-globbing the `loomcycle.*.yaml` section siblings and re-reading `LOOMCYCLE_CONFIG_DIR` fresh — so a config or section file **added or removed** since boot is picked up too — validates it, and applies the sections it can apply live — reporting the rest.

```sh
# Preview the diff without applying:
curl -s -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  'http://localhost:8787/v1/_config/reload?dry_run=1' | jq .
# Apply:
curl -s -X POST -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  http://localhost:8787/v1/_config/reload | jq .
# → { "dry_run": false, "applied": ["providers"], "restart_required": [] }
```

- **Validate-before-apply.** A candidate that fails to load or validate (a YAML typo, a bad driver) is rejected whole — `422 config_invalid` with the parse/validation error, and the **running config is left untouched** (the server keeps serving). A reload never crashes a live server.
- **Applied live (this build):** `providers`, `models`, `tiers`, `provider_priority`, `user_tiers`, `agents`, `defaults`, `channels`, `concurrency`, `scheduled_runs`. Two mechanisms back them:
  - *Rebuilt in place* — a changed `providers` / `models` / `tiers` / `provider_priority` rebuilds the provider set + resolver policy; a changed `concurrency` retunes the global semaphore caps + per-user cap + the providers' call caps (`max_concurrent` / `lanes` / `max_models_in_flight`); a changed `scheduled_runs` re-materializes the static schedules into the store (the sweeper picks them up next tick). In-flight runs keep the global slot and the provider they already hold; the new values apply to subsequent admissions, and a changed provider cap to the next model call.
  - *Live off the config holder* — `user_tiers` / `agents` / `defaults` (read at run admission) and `channels` defs/scope/ACL are read through an atomic config pointer, so the reload's one swap makes the next run see them.
- **`restart_required` (with reasons):** `memory` — the embedder is captured by-value in many consumers and changing its model/dimension invalidates every stored vector (use the `/v1/_memory/reembed` migration, then restart); `skills` — three aliased holders plus runtime skill authoring make a live swap unsafe; the **queue timeout** and **scheduler tick/allowlist** knobs, **heartbeat-channel timing**, the **listen address**, and the **store DSN**. Host allowlists are **ENV-only** (`LOOMCYCLE_HTTP_HOST_ALLOWLIST`), so a YAML reload can't change them at all. Also: a static `scheduled_runs` entry **removed** from YAML keeps its store row (add/change reload; remove needs a restart).
- **A reload never loosens how the server authenticates.** Both checks read the config alone — a minted admin operator token in the store never counts, because it can be retired right after the reload (from another replica, say). A candidate that would turn auth off (it declares no principals and sets no `LOOMCYCLE_AUTH_TOKEN` while the running config turns auth on) is refused `422 config_invalid`, and so is one that would drop the last **admin credential in config** (no `substrate:admin` principal that can log in and no `LOOMCYCLE_AUTH_TOKEN`, while the running config has one). To drop the admin principal of a deployment that will rest on minted admin tokens, restart, or set `LOOMCYCLE_AUTH_TOKEN` in the new config. A dry run reports the same refusals.
- Admin-token-gated. The response's `applied` / `restart_required` are the top-level config sections that changed since the last successful reload (or boot).

Every run's SSE stream includes an early event carrying the resolved pair. Smoke run:

```sh
curl -N -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"agent":"<your-agent>","user_tier":"free","segments":[{"role":"user","content":[{"type":"trusted-text","text":"hello"}]}]}' \
  http://localhost:8787/v1/runs
```

The first `event: started` (or `event: resolved`) frame carries `provider=...` and `model=...`. Confirms your config picked what you expected.

The model is also persisted at run start, so `GET /v1/users/{user_id}/agents` shows it during the run, not just at completion.

### `GET /v1/config`

The out-of-band twin of the in-band `Context op=capabilities`: what this instance is and what it can do, without starting a run. Both share one probe (`internal/capabilities`), so they cannot report different answers to the same question.

```sh
curl -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" http://localhost:8787/v1/config
```

It returns the build identity, the feature matrix, the **live** provider/model cascade flattened and deduplicated across plans (`active` = at least one tier would route there now; `selected` = it is what actually runs), and the search-provider cascade.

Three disclosure levels, named in the response as `view` so a consumer can tell "this deployment has none" from "you weren't shown them":

| | `public` | `authenticated` | `admin` |
|---|---|---|---|
| version, features, providers, models, search | ✅ | ✅ | ✅ |
| commit, build_time, `url`, `limits`, `user_tiers` | — | ✅ | ✅ |
| `features.storage` (backend kind) | — | — | ✅ |

**Publishing it.** Set `LOOMCYCLE_PUBLIC_CONFIG=1` to allow a **bearer-less** read, which returns the `public` view — intended for a hosted instance whose landing page shows which providers and models are live. Default OFF, so upgrading never makes a deployment's inventory world-readable without asking. A presented-but-**invalid** bearer still `401`s: a bad credential is an error, not a request for less detail.

The public view never carries a provider error string, a plan name, a request ceiling, the storage backend, or any URL. Its `features` are reduced to plain booleans by reading only each capability's `available` field — a whitelist by **shape**, so a field added to the capability probe later cannot reach a public reader without someone choosing to expose it.

Notes: `active`/`selected` come from the resolver's in-memory snapshot, so a read costs no upstream probe. Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a non-admin (and a public) caller sees only providers it could key itself, exactly as on `/v1/_routing`. `/v1/_routing` remains the per-caller operator view, with `last_error` and the full per-tier cascade.

---

## 9b. Multi-tenant authentication (RFC L)

By default every authenticated caller presents the single shared `LOOMCYCLE_AUTH_TOKEN` — correct for one operator or a single trusted team. For a team or small-VPS service fronting users who don't trust each other's claims, **OperatorTokenDef** issues per-principal bearer tokens, each bound to an **authoritative `(tenant, subject, scopes)`** that the middleware resolves *from the token* and stamps over the wire `tenant_id`/`user_id`. The token's `subject` becomes the run's `user_id` (the fairness key); its `tenant_id` is the memory-isolation boundary.

```sh
# Mint a per-developer token (shown once). Needs an existing admin bearer.
loomcycle operator-token create --name alice --tenant acme --subject alice \
  --scopes runs:create,runs:read
loomcycle operator-token rotate --name alice   # zero-downtime roll (grace window)
loomcycle operator-token retire --name alice   # immediate revoke
```

Migrate the existing shared secret in place — it keeps working as an admin token after the legacy fallback disables:

```sh
loomcycle operator-token create --name ops --tenant default --subject ops --copy-from-env
```

`create` requires `--name` and `--tenant`. It also requires `--scopes`, except with `--copy-from-env`: binding the existing shared secret already says the token is admin. A `create` with no scope list is refused rather than minting an admin token.

Config knobs (full reference: `loomcycle context help operator-tokens` or the `Context.help operator-tokens` tool topic):

| Env var | Purpose |
|---|---|
| `LOOMCYCLE_OPERATOR_TOKEN_PEPPER` | **Legacy; do not set on a new deployment.** The token pepper is derived from `LOOMCYCLE_SECRET_KEY` (HKDF-SHA256). Beside that key, an explicit pepper only lets the tokens it hashed log in, and each moves onto the derived pepper at its next login; remove the variable once the boot log reports no row left under it. Alone, it still hashes as before, with a boot warning. With neither, tokens are hashed with no pepper and the server warns at boot when auth is on. See [Token pepper](#token-pepper). |
| `LOOMCYCLE_AUTH_CACHE_TTL_SECONDS` | Per-replica resolution-cache TTL (default 30; `0` = direct lookup, immediate revocation). Worst-case revocation lag if a cross-replica invalidation is dropped. |
| `LOOMCYCLE_ACL` | **RFC EY access control rollout mode** — `compat` (default), `shadow` or `enforce`. Under `compat` the scope gates above decide exactly as before and an explicit ACL **deny** bound to the caller (by user, group, token or tenant-wide) is honoured on top; under `shadow` the scope gates decide and every divergence from the engine's answer is logged (`authz: acl_shadow_diverged …`) and audited; under `enforce` the engine decides — a question no rule allows is refused (`403 acl_denied`), and a request whose ACL set could not be read is refused with `503 acl_unavailable` rather than admitted. Under `shadow` a run also keeps every grant its agent definition gives, and each narrowing `enforce` would apply at its start (a tool withheld, a volume made read-only or dropped, a memory, SQL-memory or history scope dropped, a memory or SQL-memory scope made read-only, a skill deny appended to the agent's `skills:` patterns, or every skill when no rule allows one) and each `spawn agent:<child>` it would refuse is logged and audited as `acl_shadow_diverged` with the run's `run_id` (`acl_run_id` in the audit record), once per question per run tree: a sub-agent does not repeat what its parent's start recorded, and a resumed run records again. Every token class carries a built-in baseline list (`builtin:admin`, `builtin:tenant-operator`, `builtin:member`, `builtin:isolated`, plus `builtin:run-plane` for an agent-allowlisted token, `builtin:metrics-reader` for a `metrics:read` token and `builtin:worker-attacher`, a deny of everything, for a `workers:attach` token) that reproduces today's reach, so `enforce` with no lists authored behaves like `compat` — a test holds each list to its class's scope gates on every HTTP route, gRPC RPC and MCP meta-tool. A baseline grants the widest reach of its class and the token's scopes stay the ceiling (the isolated list allows the model gateways, which an isolated token still reaches only with `llm:gateway` granted by name); the one deliberate difference is that under `enforce` an isolated user may not list its tenant's users (`GET /v1/_users`). The gates run on HTTP, gRPC and the MCP meta-tools; a run intake additionally asks `run agent:<name>`. A twin asks what its HTTP route asks: each MCP meta-tool asks its HTTP twin route's question besides `invoke mcp-tool:<name>`, a Memory write op over gRPC or MCP asks `write memory:*` (`write sqlmem:*` for `sql_exec`/`sql_begin`), and every channel op over gRPC or MCP asks the channel it names (`publish`, `subscribe` for subscribe and peek, `ack`, `manage` for release; `await` and `broadcast` ask every channel and each one named), an unknown channel op being refused. A meta-tool whose ops are separate routes asks each op its own route's question: `channeldef` asks `manage channel:<name>` for create, update, delete and purge (the operation asks it on HTTP too, so a create is held to a deny on the name it would take), `retention_override` asks `read runtime:retention` for list and `manage` for set and clear (the operation asks `manage` itself as well), `erasure` asks `read runtime:erasure` for a report and `manage` for execute (asked by the operation too); an op such a tool does not map is refused (`unknown_op`), and an argument object naming `op` or `name` twice — a repeated key or another spelling of it — is refused (`ambiguous_arguments`). Releasing a team channel's held messages asks `manage` on every transport, and a memory search (`POST /v1/_memory/search`) asks `read`. Where a run's model is resolved — its start, a sub-agent's, a provider fallback, a resume, a manual compaction, a replay's compaction or a recap (their `compaction.model` too; an automatic compaction's own model inside a run is not asked yet), OCR, image description, the LLM gateway (`/v1/_llm/chat`, `/v1/chat/completions`) — `use tier:<tier>` and `use model:<model>` are asked of the caller's rules: a denied tier refuses, a denied model is passed over for the tier's next candidate and the call is refused when none is left, and a pinned model has no other candidate; a decision model and the embedding model (`/v1/embeddings`) are asked `use model:` too. The Git tool asks `fetch` or `push` of `git:<host>/<path>` (lowercase, no `.git` or trailing `/`; a URL with a `.`, `..`, bare `.git` or other empty path segment is refused, which a stored remote carrying one now fails) after the operator's host lists and the agent's `git_remote`; a git workspace's open and network ops ask the same, and so does a VolumeDef `create` with a git source, which asks `fetch` of its URL's repository after the host list (refused `acl_denied`, before any credential is resolved or request made). In `compat` mode a request whose rules cannot be read keeps its class baseline's explicit denies (the isolated user's tenant-wide data stays out of reach), and each such failure is counted in `loomcycle_acl_resolution_failures_total` and audited as `acl_resolution_failed`. **Inside a run the agent definition's grants are intersected with the caller's rules** (RFC EY §3.7): a tool the caller may not `invoke` (built-in, or a mounted MCP / A2A / client tool — `tool:Bash`, `mcp:jobs/patch*`) is withheld from the model's schema and reported once at run start as a `capability_inert` event with gate `acl`; a volume the caller may not `write` is bound read-only and one it may not `read` is dropped; memory, SQL-memory and history scopes the caller may not `read` are dropped, and a memory or SQL-memory scope it may read but not `write` stays readable and becomes read-only (every Memory op that changes it — `set`, `delete`, `merge`, `add`, `pending_ack`, the consolidation cursor, `sql_exec`, `sql_begin` … — is refused, `Context op=permissions` lists it under `read_only_scopes` / `sql_read_only_scopes`, and an agent the run authors cannot be granted it); skill denies are appended to the agent's `skills:` patterns; and the `Agent` tool asks `spawn agent:<child>` before it starts a child. The Document, Path and CredentialDef tools also ask on EVERY call — in a run and on their off-run HTTP, gRPC and MCP surfaces — about the instance the call resolves to (RFC EZ §1.5): a Document op asks `read`, `write`, `delete` or `link` of `document:<scope>:<path>` at each Path-tree name the document is filed under (a document filed nowhere answers to the rules on its whole scope; a new document asks `write` of the name it is about to get); a bulk ruling on proposed relations (`POST /v1/_statements/rule`, and its revert) asks a member's `review` — held only by a rule that names it, never by a baseline, whatever the mode — or an operator's `write` of each statement's from-document; a Path op asks the same verb of the name it touches (a memory entry asks `memory:<scope>`, a volume mount `volume:<name>`, and a move or a recursive `rm` asks about every name it reaches, old and new); an op that reaches a scope's documents without naming them (`list_facts`, `graph_recall`, `query_chunks`, `upsert_chunk`, `backlinks`, …) is refused when any rule denies part of that scope or carries a condition only a document can answer; `query_documents`, `documents_summary`, `search`, Path `ls` and CredentialDef `list` leave out what the caller may not read; CredentialDef asks `use credential:<scope>:<name>` for `get` and `manage` for every write, rotate, retire or export, an operator's placement for a named user or agent asks `place` (held by the operator and admin baselines only), and a KMS key's `$cred:` references are each asked `use`. The originating caller's rules bind every sub-agent (`Context op=self` reports the `acl` block: mode, groups, removed tools). The run's set is taken at its start and kept for the whole run, unless `LOOMCYCLE_ACL_LIVE` (below; unset, on under `enforce`) makes it follow the caller's rules as they change. A run that is paused and resumed — for a snapshot, after a crash, or across a restart — is narrowed again, with each of its sub-agents, by its caller's CURRENT rules (the run records whose rules bound it, never the rules themselves or a credential), so a binding revoked during the pause holds after it; if those rules cannot be read, the run stays paused (`acl_unavailable`) rather than resume with its agent's full grants. A run still queued when the server restarts starts under its caller's current rules the same way — a `run agent:` deny bound while it waited refuses it, and unreadable rules leave it queued. A run a trigger fires is narrowed by the rules of the trigger's owner as they stand at each fire — a ScheduleDef's or WebhookDef's author (recorded on the definition; a hook edit rebinds it to the editor), or an A2A peer's own credential — and `run agent:` is asked for that owner: a deny refuses the fire (a webhook answers `403`), unreadable rules refuse it with `acl_unavailable` (a schedule fires the slot again on the next tick, a webhook answers `503`), and a yaml trigger, which has no owner, fires as before. A `delivery: team` schedule or webhook binds the walk it starts the same way: `run team:<name>` is asked for the owner, with the same refusals, and every member the walk spawns is narrowed by the owner's rules and asked `spawn agent:` for them. A `delivery: sync` schedule or webhook (RFC IC P4) syncs a bound document as its owner, as if the owner called `Document op=sync`: the owner's `sync` and `write` on the document are asked, and the binding's subject is asked again as on every sync; a yaml one, which has no owner, acts as the binding's subject. A walk started on the plane with no enclosing run (`POST /v1/_teamdef` `op=run`, the gRPC `TeamDef` RPC, the MCP `teamdef` tool) binds its members by its starter's rules the same way, so an operator's own denies bind the walks it starts; a team subscription's walk is not bound (its promoter is recorded without a subject). A channel hook's run is not narrowed: it is only a record that files the hook's asks and decisions, with no model loop and no tools, and a channel records no author whose rules could bind it. `GET /v1/_me` reports `acl_mode`, the caller's `groups` and `acl_version`, and `effective.surfaces`: for each Web UI page (`run`, `runs`, `channels`, `access`, `users`, …), whether a request to the route that page loads first would pass the gates it would face — the scope gate with its member and self-service admissions, the run-plane limit, and the route's ACL question in the current mode (every page is `true` in open mode). The Web UI's nav and Settings tabs show exactly those pages. The rule lists, groups and bindings are store rows (migration 0109), authored over HTTP by a tenant operator (admin focuses another tenant with `?tenant=`; members are refused, and learn their own reach from `/v1/_me` and `/v1/_authz/explain`): `GET/POST /v1/_groups`, `GET/DELETE /v1/_groups/{name}`, `POST /v1/_groups/{name}/members` `{kind: user|group, id}`, `DELETE /v1/_groups/{name}/members/{kind}/{id}`; `POST /v1/_acldef` with `op` ∈ `create` (`name`, `rules`, `description`), `get`, `list` (+ the built-in baselines), `retire`, `validate`, `catalog` (every type, scope and enforced verb a rule may name; a type's `type_level_only` lists the verbs a rule must name every instance of, as below) and `GET /v1/_acldef/names`; `GET/POST /v1/_aclbinding` (`acl`, `subject_kind` ∈ user/group/token/tenant, `subject_id`, `expires_at`) and `DELETE /v1/_aclbinding/{id}`. Every write is audited (`acl_written`, `group_written`, `binding_written`, …) and invalidates the cached sets on every replica. An `_acldef` op asks its own question of the list it names: `create`, `update` and `put` need `author def:acl/<name>`, `retire` needs `retire def:acl/<name>` and `get` needs `read`, so a deny on authoring a list holds for a tenant operator too — the way to stop an operator lifting a list that binds it. Retiring a binding, deleting a group and removing a member from a group each ask `retire def:acl/<name>` of every list the binding or group carries (for a group, the lists bound to it and to every group that contains it), so the same deny keeps the binding, the group and the membership in place too (`403 acl_denied`); deleting, re-enabling or erasing a user, and setting a group's `external_id`, refuse the same way when the caller's set denies retiring a list they would drop, and the removal policy's unbind, a SCIM re-enable and an identity provider's group sync keep (and the erase stage defers on) a list that only denies and is locked — by any rule in a tenant operator's set, or by a rule naming that exact list in the removed user's own — while an allow list is never kept and an operator's re-enable resets the user to the floor, and `explain` on `principal:group:<name>` names those lists to a caller who may read lists (`governed_by`). Every other definition family asks the same of the definition an op names, on every transport and inside a run: a write (`create`, `fork`, `promote`, or any op not listed here) needs `author def:<family>/<name>` (`def:agent/…`, `def:skill/…`, `def:team/…`, `def:volume/…`, …), `retire`, `delete` and `purge` need `retire`, and `get`, `list` and `verify` need `read`, an op by `def_id` being asked of that definition's own name. A team walk's ops ask the team: TeamDef `run` needs `run team:<name>` (of its `def_id`'s team too, and, with `read`, of the team whose walk a reused `idempotency_key` answers with), `poll` needs `read` and `cancel` needs `cancel` of each walk's team, as do Agent `poll` and `cancel` of a walk and every cancel of a walk from outside a run (`POST /v1/runs/{run_id}/cancel`, the `CancelTurn` RPC, MCP `cancel_run` of `team:<name>`). A token limited to certain agents (`builtin:run-plane`) is denied `run team:*`, so its runs cannot start team walks. The AuthZEN-shaped questions are open to any principal for ITSELF, and to a tenant operator for any subject of its tenant: `POST /v1/_authz/evaluation` `{subject?:{id}, action:{name}, resource:{type,id?,owner?}, context?:{transport,interactive,agent,depth,source_ip}}` → `{decision, outcome: allow|deny|no_match, reasons, mode}` (`decision` is true only when a rule allowed; a `no_match` in compat or shadow means the scope gate decides), `POST /v1/_authz/evaluations` (a batch with `options.evaluations_semantic` ∈ `execute_all`/`deny_on_first_deny`/`permit_on_first_permit`), `POST /v1/_authz/explain` (every rule of the type and why it did or did not match, the applied bindings, the groups), and `POST /v1/_authz/simulate` (`acls` and `bindings` as a DRAFT merged over the stored state, `requests` evaluated `now` and `with_draft`; nothing is written). The rule shape: `{"effect":"allow|deny","actions":[verbs],"resources":["type:selector", …],"when":{…}}` — selectors are `/`-globs (`agent:chat/*`, `agent:chat/**`), scoped names (`memory:tenant`, `document:tenant:/kb/**`, `def:agent/chat/*`, `principal:user:support-*`) or enums (`gateway:chat`, `history:self`). The run verbs (`read`, `delete`, `steer`, `cancel`, `compact`, `retune`, `review` on `run:`), `read agent:`, `read skill:` and `read evaluation:` are asked only of every instance, never of a named one — which runs a caller reaches is decided by who started them (a member its own), not by a rule — so a rule on one of them must name `<type>:*`: a selector naming some instances (`run:own`, `run:tenant`, `agent:secret/*`) would refuse nothing as a deny and admit every instance as an allow, and is refused at write and in the simulator's draft (`400 rule_not_enforceable`), as is an evaluation or explanation of such a named instance; one stored earlier is reported at boot (`type_level_only`) and flagged in `explain`'s trace (`note`), and keeps its effect; `when` is the closed set `transport`, `time{days,between,tz}`, `interactive`, `tier`, `user_tier`, `source_cidr`, `owner_is_self`, `agent`, `depth{max}`, each filled by the surface that decides: `transport` is `http`, `webui` (a Web UI session cookie), `mcp` (`/v1/_mcp` and the stdio server), `grpc`, `a2a`, `webhook`, `schedule` or `surface` (a run a member's event on a parked persistent surface started, RFC IH P4b; stamped by the runtime, never the event's own transport, so a deny meant to block such runs must name `surface`: one on `http` or `webui` does not reach them); `source_cidr` reads the client address (the HTTP peer, or the client a peer in `auth.trusted_proxies` names; the gRPC peer, or the client a peer in `auth.grpc_trusted_proxies` names); `agent`, `depth` and `interactive` describe the run the question is asked in or about to start (outside any run: no agent, depth 0, not interactive; a resident child is interactive). The client address of the request that started a run is kept with it and read again when the run is resumed or a queued run starts after a restart; a webhook delivery and an A2A call carry their sender's address. A run with no client by nature — a schedule's fire — has no address to match, so a `source_cidr` condition holds for neither a deny nor an allow; on a request whose address should be known and is not (a client run recorded before this release), a `source_cidr` deny holds and an allow does not, as for any other fact a surface could not supply (no clock, no transport). `tier` and `user_tier` are named by the run request itself and nothing binds them to the caller, so no surface fills them: a rule using either is refused at write, and one stored earlier is inert — skipped whole, as it was before (no surface ever filled them). A `transport` value no surface stamps (`bridge`, `bridge:<name>`) is refused at write. **Only what some surface evaluates may be written**: a rule naming a (verb, type) pair no gate, tool or resolver asks, or an unfilled condition, is refused by every write (`create`, `update`, `put`, `validate`, the simulator's draft, on every transport) with `400 rule_not_enforceable` naming it, an evaluation or explanation of such a question is refused the same way, and the boot (and every snapshot restore) logs every stored or yaml rule whose meaning this release changed — one naming what no surface evaluates, an inert tier rule, a `source_cidr` deny (now enforced), a rule on transport `http` (which no longer covers `/v1/_mcp`, now `mcp`, or Web UI requests, now `webui`) — capped at 100 lines per kind, within 30 s; the lists keep loading. Not asked today, so refused: `steer`/`cancel`/`review agent:` (a run is asked as `run:`), `provision volume:`, `author skill:`/`team:`/`a2a:` (asked as `def:`), `read mcp:`, `expose a2a:`, `invoke client:`/`localapi:` (asked as `tool:`), `recall memory:`, `manage crypto:`. `mount volume:<name>` is asked of each volume a member's agent definition grants (a deny keeps that volume out of the member's agents). `browse memory:user` and `browse document:user` are asked when a member names another subject with `?scope_id=` off-run: the member baseline allows only its own (`owner_is_self`), so an explicit allow is how an operator lets a reviewer read a colleague's scope (see [Who acts as the operator](#who-acts-as-the-operator--the-four-caller-tiers)). Removed from the catalog: `use search:`, `submit evaluation:`, `raise`/`resolve interruption:`. Explicit deny beats any allow; order never matters. The same operations are op-dispatched on gRPC (the `GroupDef`, `AclDef`, `AclBinding` and `Authz` RPCs), on the MCP server (the `groupdef`, `acldef`, `aclbinding` and `authz` meta-tools) and on the command line (`loomcycle acl groups|policies|bindings|check|explain|simulate`): the input is the route's JSON body plus `op` (and an admin's `tenant` focus), and every transport calls the one implementation the routes call, which holds every gate above, so a member is refused management and a deny on authoring lists holds on each. None is reachable from inside a run. The TS/Python adapter and Web-UI twins follow. **Config-declared access control** (the same shapes in yaml, validated at load by the engine's own strict parser so a bad entry fails `loomcycle validate` and the boot): `acls:` (name → `{description, rules}`), `groups:` (name → `{tenant, description, external_id, members: [subjects], groups: [member groups]}`) and `acl_bindings:` (a list of `{acl, user | group | token | tenant_wide: true, tenant, expires_at}`). The resolver merges them with the store's rows, a yaml list resolving BEFORE any stored list of its name: a stored list may not take a yaml list's name, nor a tenant's list a shared-tenant list's (`409 acl_name_reserved`); one stored before that refusal applies nowhere (the yaml list wins), and boot and a config reload warn of each (with its tenant) so the operator can rename it; a tenant's list still resolves before a shared-tenant list of its name, and a binding in a tenant to a name that tenant holds AND a yaml or shared list holds is refused as ambiguous (`409 acl_name_shadowed`; a shared list written over a name tenants already hold answers `shadowed_in_tenants`, a count), a yaml list is reachable from a binding of any tenant, a yaml group or binding belongs to the tenant it names (`""` = the shared tenant); a config reload is honoured on the next evaluation. An example follows the table. |
| `LOOMCYCLE_ACL_CACHE_TTL_SECONDS` | How long a replica trusts a principal's compiled ACL set before re-reading the tenant's `acl_version` (default 5; `0` = re-read on every request). A write on another replica also invalidates it over the cluster bus, so this is the worst-case lag when a bus message is dropped. |
| `LOOMCYCLE_ACL_LIVE` | `1` or `true` makes a run in flight follow its caller's access-control rules as they change (RFC EY §3.7); `0` or `false` keeps the rules it started with until it ends (any case; any other value stops the boot with an error naming the variable). Unset, it is on for a tenant whose rollout mode is `enforce` (the deployment's `LOOMCYCLE_ACL`, or that tenant's `acl_modes` entry) and off under `compat` and `shadow`, where a binding removed mid-run reaches a long interactive run only when that run is over. When on, a run reads its caller's rules again before each model call and before each tool call — a cached lookup that costs nothing while the tenant's `acl_version` has not moved; a change is seen as soon as `LOOMCYCLE_ACL_CACHE_TTL_SECONDS` or a bus invalidation lets the replica see it. Whatever the current rules no longer allow is taken away for the rest of the run: a tool leaves the schema of the next model call and a call to it is refused with `acl_denied` before it runs; a volume becomes read-only or is dropped; a memory, SQL-memory or history scope is dropped, and a memory or SQL-memory scope the caller may read but no longer write becomes read-only; skill denies are added; and the Document, Path, CredentialDef, definition and `spawn agent:` questions are asked of the current rules. Each change is reported once on the run's transcript as a `capability_inert` event with gate `acl` (one per tool, one for the volumes, scopes and skills), and each refused call is audited as `acl_denied`. A run never gains more than it started with: a binding added mid-run grants it nothing new, and a binding restored after a removal gives back only what the run started with. A tool call already running when the rules change finishes; the next call is checked. Sub-agents follow the same rules, each from what it was spawned with, and report on their own transcripts. If the rules cannot be read again, `compat` and `shadow` keep the last reading, and `enforce` refuses every tool call with `acl_unavailable` (retryable) until a read succeeds. `shadow` refuses nothing, as at the start. A stateful (`context.mode: stateful`) run still lists a withdrawn tool in its prompt, and a `code-js` agent keeps it in its script (the script replays against the tools it started with), but a call to it is refused. |
| `LOOMCYCLE_OPERATOR_TOKEN_ROTATION_GRACE_SECONDS` | Default rotation grace window (default 24h). |
| `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS` | The longest lifetime a per-user token may be minted with. Unset = no cap. When set, a mint asking for more is refused, and a mint asking for no lifetime gets this one. See [Token lifetime](#token-lifetime). |
| `LOOMCYCLE_TOKEN_AUTHORITY_INHERIT` | `1` mints per-user tokens (`POST /v1/_users/{subject}/tokens` and every gate-issued token) with authority `inherit`: their scopes follow the user's **current** `access_mode` on every request, so a promotion or demotion needs no re-mint. Unset (default) = minted `frozen`, exactly as before; a mint may ask for either with `"authority"`. Operator tokens and config principals are always frozen; existing tokens keep their mode. See [Token authority](#token-authority-frozen-or-inherit). |
| `LOOMCYCLE_RUN_RATE_PER_MINUTE` / `LOOMCYCLE_RUN_RATE_BURST` | A default rate for run starts, for a caller whose token carries none. Unset = no default. Operators are not bound by it. See [Limiting how often a token starts runs](#limiting-how-often-a-token-starts-runs). |
| `LOOMCYCLE_LIMITS_ENFORCE` | `strict` makes a hard token budget also stop runs in flight and refuse sub-agents. Unset = checked only when a run starts. See [Strict token budgets](#strict-token-budgets). |
| `LOOMCYCLE_AUDIT_LOG_PATH` | A JSONL file of every audit record (token mints, sign-ins, ACL denials and edits, erasures, …; never a token or hash). Per replica, unsigned; beside the store-backed stream it is a mirror. See [Audit trail](#audit-trail). |
| `LOOMCYCLE_AUDIT_STORE` | `1` turns on the store-backed, hash-chained audit stream where the posture does not already require it; `0` is refused where it does. See [Audit trail](#audit-trail). |
| `LOOMCYCLE_AUDIT_RETENTION_DAYS` | How long the store-backed audit stream keeps rows (default `0`: forever). Older rows are pruned behind a signed anchor. Needs `LOOMCYCLE_SECRET_KEY`. |
| `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` | **RFC AX** deployment gate (default OFF). When `1`, a run whose principal lacks `providers:operator-key` may not use the operator's host provider key — resolution routes it only to providers the tenant can key itself (an RFC AR CredentialDef) and refuses `403 operator_key_restricted` if none; an LLM-gateway chat call is held to the same rule; `/v1/embeddings` refuses a restricted principal outright. OFF ⇒ byte-identical for every existing token. |
| `LOOMCYCLE_PUBLIC_CONFIG` | Deployment gate (default OFF). When `1`, `GET /v1/config` may be read with **no bearer**, returning a narrowed public view — for a hosted instance whose landing page shows which providers and models are live. OFF ⇒ the endpoint requires auth like every other `/v1` read, so upgrading changes nothing. A presented-but-**invalid** bearer still `401`s rather than downgrading to the public view. See [§ GET /v1/config](#get-v1config). |
| `LOOMCYCLE_ALLOW_OPEN_MODE` | `1` lets the server start in **open mode** on a listener beyond loopback. Open mode is no `LOOMCYCLE_AUTH_TOKEN`, no config `principals:` and no admin operator token, so every route, token minting included, is unauthenticated. Without this, such a boot **exits with an error** when `LOOMCYCLE_LISTEN_ADDR` or `LOOMCYCLE_GRPC_ADDR` binds anything but `127.0.0.0/8`, `::1` or `localhost` (`:8787`, `0.0.0.0` and `::` bind every interface; any other hostname counts as public too). Open mode on loopback needs no opt-in. While open, the server logs a warning every 10 minutes and the Web UI shows an "unauthenticated" banner. Use it only for a throwaway test harness on a private network; anything reachable should set `LOOMCYCLE_AUTH_TOKEN` or declare `principals:`. |
| `LOOMCYCLE_AUTH_MODE` | The fleet's sign-in mode: `token` (default — today's paste-a-token sign-in) or `strict` (a person signs in to the Web UI only through a gate listed in `auth.gates`). The effective mode is the stricter of this and the yaml's `auth.mode`, so neither can lower the other: `auth.mode: token` under `LOOMCYCLE_AUTH_MODE=strict` runs strict, and so does `auth.mode: strict` under `LOOMCYCLE_AUTH_MODE=token`. When the two differ, boot logs which one decided. `open` is not a value — open mode is what a server with no credential runs as, and strict mode with no credential refuses to boot. See [Web UI sign-in](#web-ui-sign-in--sessions-authmode-and-gates-rfc-fa). |
| `LOOMCYCLE_UI_INSECURE_COOKIES` | `1` lets **strict** mode start Web UI sessions over plain HTTP, with a session cookie that is not `Secure`, on any host — for a private network such as a tailnet. Warned at boot. Token mode needs no opt-in (it issues the plain `lc_session` cookie over HTTP and warns). |
| `LOOMCYCLE_WEBUI_DIR` | Serve the Web UI from an unpacked UI bundle in this directory instead of the UI built into the binary, so a UI fix can reach users without a new binary. Read once at startup. The directory holds the built SPA and a `manifest.json`: `{"ui_version": "…", "api_level_min": N, "api_level_max": M, "files": {"<relative path>": "<sha256 hex>", …}}`. The bundle is served only if the server's UI API level (`ui_api_level` in `/healthz`) is within `[api_level_min, api_level_max]`, every listed file is present and matches its digest, the directory holds no other file (`manifest.json` aside) and no symlink, `index.html` is listed, and it fits the limits (manifest 1 MiB, bundle 64 MiB, 10,000 files). The verified files are held in memory, so a later change to the directory has no effect until a restart. On any failure the server logs the reason and serves the built-in UI. `/healthz` reports `ui_bundle`: `source` (`embedded` or `dir`), `ui_version`, and `fallback_reason` after a refusal (a fixed code such as `digest_mismatch` or `api_level_unsupported`; the file and path are only in the log). The session, login and logout routes stay in the server, so a bundle cannot change cookie handling, but a bundle runs with the signed-in operator's session: point this only at a directory only the operator can write. |
| `LOOMCYCLE_WEBUI_BUNDLE_URL` | Serve the Web UI from a bundle **archive** fetched by URL instead of an unpacked directory — the `.tar.gz` a Web UI release publishes, whose top level is the bundle (`manifest.json` at the root of the tar, no leading directory). Set together with `LOOMCYCLE_WEBUI_BUNDLE_SHA256`, and not with `LOOMCYCLE_WEBUI_DIR`; the load **fails** otherwise, as it does for a URL that is not `https`, has no host or carries user info. At startup the server uses `<LOOMCYCLE_DATA_DIR>/webui/<sha256>/` if it exists (no network; still fully re-verified), else downloads the archive: `https` only (redirects too, at most 5), through the egress guard (a host on a private network needs an entry in `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`, and no proxy from the environment is used), within 60 s and 96 MiB. The archive's SHA-256 must match before anything is unpacked. The unpack accepts only regular files and directories with clean relative names (no links, devices, absolute paths, `..`, backslashes or duplicate members) within the bundle limits, into a temporary directory that is renamed into place only after the bundle passes every `LOOMCYCLE_WEBUI_DIR` check; a refused archive leaves nothing in the cache. On any failure the server logs the reason and serves the built-in UI — a bad download never stops the boot. `/healthz` reports `ui_bundle.source` `url`, or `embedded` with a `fallback_reason` such as `download_failed`, `archive_too_large`, `archive_digest_mismatch`, `archive_invalid`, `cache_unusable` or one of the directory codes. Neither `/healthz` nor the log carries the URL's path or query string (the log names its host), so a signed URL's token stays out of both — but the variable itself is not treated as a secret. Old digests are not pruned from the cache. |
| `LOOMCYCLE_WEBUI_BUNDLE_SHA256` | The SHA-256 of the archive `LOOMCYCLE_WEBUI_BUNDLE_URL` names — of the `.tar.gz` bytes, not of its contents — as 64 lowercase hex characters (the `.sha256` asset published with the release). Required with the URL. It is what makes the download trustworthy: TLS and the egress guard only decide where the bytes come from. To move to a new UI release, change both variables and restart. |

Routes enforce a scope from a closed catalog; an under-scoped token gets `403` with the JSON body `{"code":"insufficient_scope","error":"insufficient scope","required_scope":"…"}` and the same scope in `WWW-Authenticate: Bearer scope="…"`. The legacy `LOOMCYCLE_AUTH_TOKEN` is disabled only once an admin-scoped token exists (the no-lockout gate). The catalog:

| Scope | Grants |
|---|---|
| `substrate:admin` | **Superuser** — satisfies every scope, incl. token minting, runtime admin (pause/resume/snapshot), and **cross-tenant** focus. ⚠️ **Never implicit.** A mint with no `scopes` used to default here; it is now refused, because that made a mistyped key hand out a full-power token — and minting one also disables the legacy `LOOMCYCLE_AUTH_TOKEN` login, so the accident could lock a deployment out of its own API. Ask for it by name. |
| `substrate:tenant` | **Tenant operator (RFC AF/AG)** — FULL power WITHIN the token's own tenant: runs, channels, authoring all 8 substrate Def families (incl. `_mcpserverdef`, the dynamic-MCP-ingestion surface), registering tool-use hooks, and opening a **tenant-confined** loomcycle-as-MCP-server session (`/v1/_mcp`, RFC AG) — but NOT the operator plane (no minting, no runtime admin, no cross-tenant access). Lets a self-provisioning tenant author its own surface without admin. |
| `runs:create` / `runs:read` | Create/continue runs · read runs, agents, sessions. |
| `channel:publish` / `channel:read` | Publish/ack · subscribe/peek on the per-user + system channel surface. |
| `runs:delete` | Delete a run tree: a run, the runs it spawned and what is stored about them (see [Deleting a run tree](#deleting-a-run-tree)). **Tenant-implied** (`substrate:tenant` and `substrate:admin` already have it). **Not** implied by `substrate:user`, and not among the scopes a member's delegated token gets: grant it by name when the token is minted. |
| `providers:operator-key` | **RFC AX** — permits a run to fall back to the operator's HOST provider key. **Tenant-implied** (`substrate:tenant` and `substrate:admin` already have it), and **inert unless** `LOOMCYCLE_OPERATOR_KEY_RESTRICTION=1`. To make a tenant pay its own way: set the gate, mint that tenant's principals with granular scopes that OMIT this one (e.g. `runs:create,runs:read`), and give the tenant its own key (an RFC AR CredentialDef). |
| `llm:gateway` | Permits the raw model endpoints: `/v1/_llm/chat`, `/v1/chat/completions` and `/v1/embeddings`. They reach a model with no agent in the way and trust the provider and model the caller names. **Tenant-implied**, and a non-isolated member is admitted without it, so every token that could use them before still can — **except an isolated user's** (`substrate:user`), which gets `403` unless the scope is granted by name when the token is minted. Since v1.112.0; before it, any authenticated token could call them. From the same version a chat call through them is refused at the caller's hard token limit and written to the usage ledger, as a run's calls are (an embeddings call is also written to the ledger, with the characters sent and the tokens when the provider counts them; when it does not, the call's size is counted against the budget as an estimate). |
| `metrics:read` | A Prometheus scraper's credential: `GET /metrics` (and `HEAD`) and **nothing else** — not whoami, not the MCP transport, not the `/v1/_metrics/*` dashboards, no gRPC RPC, no Web UI sign-in. It must be the token's **only** scope and implies nothing. An admin mints it; a tenant operator may mint one for its own tenant, which reads only that tenant's series (`tenant_metrics`). See [Scraping /metrics](#scraping-metrics). |
| `workers:attach` | A **workspace worker's** credential (RFC GW): it attaches a worker to the core's worker endpoint and reaches **nothing else** — no HTTP route (not even `GET /metrics` or whoami), no gRPC RPC, no MCP tool, no Web UI sign-in; under `LOOMCYCLE_ACL` its baseline `builtin:worker-attacher` denies every question, so no bound list opens one. It must be the token's **only** scope and implies nothing; `substrate:admin` and the legacy secret are refused at attach (a worker runs model-chosen commands, and one can read its token). A worker token serves its own `tenant_id`'s runs; an admin may mint it **shared** with `"worker_shared": true` (`operator-token create --worker-shared`), and it then serves every tenant — but only on an isolating engine: a shared worker on the `host` engine is refused at attach, and runs on the `container` engine (RFC GW P3). `worker_shared` is refused on any other scope set and from a tenant operator, which cannot mint a worker token through the token tool. |

`substrate:tenant` satisfies the within-tenant scopes (`runs:*`, `channel:*`, and the def/hook gate) but never `substrate:admin` — so a tenant operator passes the def + hook routes yet is refused runtime-admin and every mint but its own tenant's scrape tokens ([Scraping /metrics](#scraping-metrics)). Mint one with `--scopes substrate:tenant`. Confinement is automatic: a non-admin principal's def writes are stamped with its authoritative tenant, cross-tenant reads return an opaque `404`, and a tenant-registered hook fires only on that tenant's runs.

### Reserved subjects

A subject that starts with `_` is reserved for the runtime's own names (`_system`, `_admin`, `_operator`). A token `create` (every transport), a new user (`POST /v1/_users`) and a new personal token for a user (`POST /v1/_users/{subject}/tokens`) refuse such a subject. A token or user stored with one before this rule keeps working, and the boot logs a warning naming each. Rotating such a token is still allowed: the new token keeps the old subject.

### Scraping /metrics

`GET /metrics` is the Prometheus text endpoint. It needs a token, and two kinds reach it: `substrate:admin` (the legacy `LOOMCYCLE_AUTH_TOKEN` counts as one) and the single-purpose **`metrics:read`**. Give Prometheus the second: it opens no other route, so a leaked scrape file exposes the metrics and nothing more.

```bash
loomcycle operator-token create --name prometheus --tenant ops --scopes metrics:read
```

(`POST /v1/_operatortokendef {"op":"create","name":"prometheus","tenant_id":"ops","scopes":["metrics:read"]}` with an admin token does the same.) Point Prometheus at a file holding the token, not at the token itself; Prometheus re-reads `credentials_file` on every scrape:

```yaml
scrape_configs:
  - job_name: loomcycle
    metrics_path: /metrics
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/loomcycle.token
    static_configs:
      - targets: ["loomcycle:8787"]
```

**Rotating it** needs no restart on either side:

1. Mint a new `metrics:read` token (a new name, or `operator-token rotate`, which keeps the old secret working for its grace window).
2. Write the new token into the file Prometheus reads. The next scrape uses it.
3. Retire the old token (`operator-token retire`). Both work in between, so no scrape fails.

**A tenant's own scrape token.** A `metrics:read` token holding the **`tenant_metrics`** restriction reads only its own tenant's series: the instrument series labelled with its tenant (`loomcycle_runs_total`, `loomcycle_tokens_total`, cost, provider and tool calls …) and none of the runtime-wide ones — no process, concurrency, lane, throughput, pool, export-pipeline or `build_info` series, and no other tenant's. A tenant operator (`substrate:tenant`) may mint one, and only that, for its own tenant, over HTTP, gRPC or MCP:

```bash
curl -fsS -H "Authorization: Bearer $TENANT_OPERATOR_TOKEN" -H "Content-Type: application/json" \
  -d '{"op":"create","name":"prom","scopes":["metrics:read"]}' \
  https://loomcycle.example/v1/_operatortokendef
```

The token lands in the operator's own tenant with `tenant_metrics` set; `tenant_id`, when given, must be that tenant, and `tenant_metrics: false` is refused. Its name is stored as `u-metrics-<name>` (names in that namespace may repeat across tenants, so a create is never refused for a name another tenant holds), and its subject is a machine's: it defaults to `metrics-<name>`, an explicit one must start with `metrics-`, and one a user of the tenant holds is refused. A tenant holds at most **32** live scrape tokens (a retired one frees its place). Its lifetime (`ttl_seconds`) is held to the minting token's own: a lifetime past it is refused, an unasked one ends with it. The same operator lists (`op:"list"`, every scrape token of its tenant, or one name's history), reads (`get`), rotates and retires them by `def_id` or name; a rotation keeps the tenant and the restriction, ends no later than the rotating token, and takes a `grace_seconds` no longer than the server's default. A retired token cannot be rotated (on every path, an admin's too), and neither a rotation nor a retire moves a token's end later. Every other token — an admin's, another tenant's, or a `metrics:read` token without the restriction — answers as a token that does not exist, and every other scope set or field is refused. A member token is refused the route. Under `LOOMCYCLE_ACL` each op asks its own verb of `principal:token:metrics` (`mint` for create and rotate, `manage` for retire, `read` for get and list); the tenant-operator baseline allows them, and an explicit deny refuses that op. An admin's token ops ask the same verbs of `principal:token:*`, and the route itself (and the `OperatorTokenDef` RPC) asks only `read principal:token:*`. **Changed:** the route used to ask `mint principal:token:*`, so a `deny mint principal:token:*` refused every op; it now refuses create and rotate, while `get` and `list` of token metadata (never a secret) stay open to that subject — add a `deny read principal:token:*` to refuse those too. An admin may also mint a confined scrape token by passing `"tenant_metrics": true` (`operator-token create --tenant-metrics`), which is refused on any token whose scopes are not exactly `["metrics:read"]`. A `metrics:read` token without the restriction keeps the full view whatever its tenant, so a scrape token minted earlier is unchanged. The Web UI's Tokens page stays the admin's: it lists every token. A single-purpose credential (`metrics:read`, `scim:provision`, `auth:manage`), whoever mints it, is no person: its create provisions no identity documents for its subject and does not close the subject's manager-issued password links.

**The scope gate comes before the access-control rules.** A route's scope is checked first and the ACL is asked only of a request the scope admitted. So under `LOOMCYCLE_ACL` an explicit deny on `read runtime:metrics` refuses `/metrics` to a token holding `metrics:read` or `substrate:admin`, but no rule can grant `/metrics` to a token holding neither: an allow on `runtime:metrics` bound to a member or tenant token changes nothing. Under `enforce` a `metrics:read` token needs no rule of its own: its class baseline, `builtin:metrics-reader`, allows `read runtime:metrics`.

**Without a token.** `LOOMCYCLE_METRICS_LISTEN=<host:port>` opens a second plain-HTTP listener that serves only `GET`/`HEAD /metrics`, with **no authentication**; nothing else is served there. It is for a scraper on the same host (`127.0.0.1:9464`) or on a network only it reaches (`0.0.0.0:9464` inside a compose network that publishes no port). Boot fails when the address cannot be bound, logs the address, and warns when it is not loopback, since anyone who reaches the port reads it. It serves the operator-wide view **less every series that names a user**: `loomcycle_concurrency_per_user` (its `user_id` label) appears only on the authenticated `/metrics`. The main listener's `/metrics` keeps its token either way.

### Who acts as the operator — the four caller tiers

A scope says which routes a token may call. What a call may decide *for the tenant* depends on who is calling, which every transport (HTTP, gRPC, MCP) works out from the principal and stamps on the call. There are four tiers:

| Tier | Who | What only it may do |
|---|---|---|
| **operator plane** | `substrate:admin`, the legacy `LOOMCYCLE_AUTH_TOKEN`, open mode, and `substrate:tenant` acting in its own tenant — each calling from **outside a run** | Confirm or adopt the tenant ontology (`POST /v1/_ontology`, `/adopt`, `/proposals`), write the review policy, define a tenant-wide type, rule on proposals in any scope of its tenant, give, rename or remove the reserved tenant names (`/memory/ontology`, `/memory/entities`, `/memory/tenant_root`), name any subject with `?scope_id=`, record a definition as operator-authored, and grant operator-grade capabilities to an agent it authors. |
| **member** | A non-isolated tenant member (a `runs:*` / `channel:*` user token) admitted to the tenant routes | Work in its own user scope as the operator does there: rule on proposals, accept a classification, lease it. It reads and acts on only its own runs, sessions and user-scoped channels (below). In other users' memory and documents it reads only what its access-control rules let it `browse`, and it proposes ontology entries (`propose_entity`, `propose_subject`) instead of deciding them. |
| **isolated** | An isolated member (`access_mode: isolated`, `substrate:user`) | Its own user scope only; it never browses another subject. |
| **run** | Anything a model does inside a run, whatever token started it, and any call no transport stamped | Only what its agent's grants and its caller's rules allow. Operator authority is never exercised from inside a run (below). |

A `substrate:tenant` token counts as the operator plane only in its own tenant. A tenant operator's call is the operator plane on HTTP, gRPC and MCP alike.

**Whose conversations a caller reads.** A member and an isolated member read only the runs and sessions they started: a run's result, prompt, transcript and event stream, its questions and resident sub-agents, the per-user run lists and run-state streams, and their rows of the audit view (`GET /v1/_events`). Another user's run, and a tenant-level run no user started (an operator's, a schedule's, a webhook's), answer as a missing one does, on HTTP, gRPC, MCP and A2A (a peer authenticated with a member's token gets, lists and cancels only its own tasks). A bridge's group conversation runs as the conversation's own subject, so no person's member token reads it. Acting on a run (cancel, steer, compact, retune, review, answer a question, delete) follows the same rule, and so does continuing a session: a member continues only its own (a continuation runs as the session's user). A user-scoped channel (`scope: user`) is its user's too: a member peeks, subscribes, acks, awaits, publishes and broadcasts only on its own subject's, on every transport, and may not purge or delete a user-scoped channel. The triggers a member writes run as itself: a schedule's `user_id` must be its own (unset, it becomes its own), a fork or hook edit of a schedule that runs as someone else is refused, a webhook it writes may not map `user_id`, and it runs now, pauses or resumes only its own schedules. A tenant operator reads and acts on every run of its tenant, and continuing a member's session runs as that member, without the member's stored credentials; an admin on every run, with the `?tenant=` focus. Inside a run, an agent reads another user's chats only through a `history_scope` of `tenant` that an operator granted it. A non-isolated member used to read every run of its tenant.

**What `?scope_id=` a member may pass.** On the off-run memory, Document, Path, feed and asset routes, a member may name:

- itself;
- a subject its rules let it `browse` (`browse memory:user` or `browse document:user` with `owner_is_self: false`), and then only to read;
- an agent it may run, again only to read.

A member's write to any scope but its own user scope is refused, and it has no off-run agent scope of its own. A memory browse grant does not read the colleague's documents unless a document browse grant is held too. Anything else answers an opaque `404 not_found`, the same for every subject. The full rule is in [the external API](EXTERNAL_API.md#authentication).

**Agents a member authors** are held to a ceiling, field by field. The fields its own rules decide (tools, volumes, memory, SQL and history scopes, user and agent crypto, decision models) may be granted up to what those rules allow. Operator-grade fields (`statement_methods`, `git_remote`, `document_sync`, `workspace`, every `*_def_scopes`, tenant and run crypto) must be left unset. If its rules cannot be read, nothing is granted. A member also may not make active, retire or delete a version of an agent or team an operator holds, or `register_agent` under such a name.

**Operator authority is never exercised from inside a run.** What the definition tools reserve for the operator — a `${NAME}` in an MCP server definition (and, with it, the MCP egress-guard exemption), a free `api_key_env` on a remote memory backend or document source, a `$cred:` webhook secret, `user_bearer` or hook signing secret the author's tenant does not hold yet, a trigger whose runs execute in another tenant, a tenant-less consolidation fan-out, a schedule that resolves `$cred:` in another user's scope — belongs to a `substrate:admin` principal, or the operator of an unauthenticated (open-mode / stdio) surface, calling from **outside a run**: the HTTP and gRPC substrate routes, the Web UI, an MCP session's own tool calls. A run started with an admin token carries the admin's principal into its model's tool calls, but those calls are the model's, so a definition tool reached from inside a run checks them like any tenant author's — a run `spawn_run` starts from an admin MCP session included. (The tools that write these definitions are given only to the operator surfaces today, not to agents; the rule keeps that safe if one is ever wired into a run.) The same holds for an admin's cross-tenant reach in the tools agents do hold (AgentDef, SkillDef, TeamDef, Evaluation, Context): inside a run an admin token's principal is a tenant caller. Every tenant caller, in a run or not, gets two tiers of agent, skill and team definitions — **its own tenant's**, which it may read (get, list, Context `op=lineage`, a TeamDef `run` or `render_diagram` by `def_id`), fork, retire and promote; and the **shared `""` tier** (defined with no tenant: in open mode or before the first token, by a yaml schedule or webhook, or through the stdio `loomcycle mcp`), which it may read and fork from but **not retire or promote**. A team named by its name — TeamDef `run`, `verify` and `render_diagram`, and a `delivery: team` schedule or webhook — resolves to the tenant's own active version, else the shared tier's, so a shared team runs in any tenant (as the caller, in the caller's tenant) unless the tenant has a version of its own; a shared team that declares agents, schedules or webhooks of its own runs only for the shared tier, and a tenant forks it to run it. Both tiers number their versions from 1, so `get` and `list` mark a shared-tier row `"shared": true` (on every transport: the in-run tools, `POST /v1/_agentdef` / `_skilldef` / `_teamdef`, the gRPC def RPCs and the MCP `agentdef` / `skilldef` / `teamdef` tools); every other row omits the field, and a caller whose own tenant is `""` (open mode, the stdio MCP server) owns that tier and sees no mark. Another tenant's definitions read as not found. Evaluation reads are confined to the caller's own tenant's runs, so a run started with the legacy `LOOMCYCLE_AUTH_TOKEN` (tenant `default`) does not see the evaluations of runs fired by a yaml schedule or webhook (tenant `""`). Only an admin calling from outside a run reaches every tenant. One way around the rule is yours to avoid: an agent whose MCP server points at loomcycle's own `/v1/_mcp` with an admin bearer arrives there as a fresh, off-run operator session — **don't hand agents admin bearers**.

On the **loomcycle-as-MCP-server transport** (`/v1/_mcp`, RFC AG) a `substrate:tenant` bearer may now OPEN a session — but the route scope decides only that. Inside the session a per-tool gate still withholds the admin-only meta-tools (token minting, runtime admin, snapshot capture/restore, cross-scope channel listing): they are hidden from the tenant's `tools/list` and refused on `tools/call`. The tools a tenant *can* call (def authoring, run lifecycle, memory/channel/path/document, hooks) are tenant-confined exactly like their HTTP twins. `substrate:admin` sees + may call the full meta-tool set. The thin client (`loomcycle mcp --upstream`) forwards the caller's bearer verbatim, so a tenant bearer there drives a tenant-confined session — see `docs/MCP_SERVER.md`.

### Config-declared access control (RFC EY)

The three blocks, as a tenant `acme` might declare them:

```yaml
acls:
  support-tier-1:
    description: Support staff
    rules:
      - { effect: allow, actions: [run],       resources: ["agent:chat/*", "agent:support/**"] }
      - { effect: allow, actions: [read],      resources: ["agent:*"] }   # the library is read whole
      - { effect: allow, actions: [read],      resources: ["volume:shared-ro"] }
      - { effect: deny,  actions: [invoke],    resources: ["tool:Workspace"] }
      - { effect: deny,  actions: [run],       resources: ["agent:admin/**"] }
groups:
  support:
    tenant: acme
    members: [alice, bob]
    groups: [support-contractors]
  support-contractors:
    tenant: acme
    members: [carol]
acl_bindings:
  - { acl: support-tier-1, group: support, tenant: acme }
```

#### A tenant's own mode (`acl_modes:`)

`LOOMCYCLE_ACL` sets the mode for the whole deployment. `acl_modes:` raises it for the tenants it names (RFC EZ P5), so tenants can move to `enforce` one at a time before the operator sets `enforce` everywhere:

```yaml
acl_modes:
  acme: enforce      # acme's requests and runs are decided by the engine
  beta: compat       # under LOOMCYCLE_ACL=shadow: beta's explicit denies hold
# every other tenant, and the legacy token and open mode (no tenant): LOOMCYCLE_ACL
```

- **Only stricter.** The modes are ordered by what they refuse: `shadow` < `compat` < `enforce`. Shadow comes first because it enforces no deny (it only logs one), while compat honours every explicit deny. An entry may only raise a tenant above `LOOMCYCLE_ACL`. One below it fails the load, so `loomcycle validate` and a reload refuse it too:
  - under `compat`, a tenant may go to `enforce`;
  - under `shadow`, a tenant may go to `compat` or `enforce`;
  - under `enforce`, every tenant is `enforce`.

  A tenant never loses an explicit deny through this map. An empty tenant id or an unknown mode is refused too.
- **Whose tenant.** Requests are decided under the mode of their principal's tenant, on HTTP, MCP (`/v1/_mcp`) and gRPC. A run that outlives its request is decided under the mode of the tenant its start recorded: a resumed or queued run, and a schedule, webhook or A2A fire. An admin is held to its own tenant's mode, not to the tenant it focuses with `?tenant=`. The legacy `LOOMCYCLE_AUTH_TOKEN` and open mode have no tenant, so they keep `LOOMCYCLE_ACL`.
- **Reading it.** `GET /v1/_me` reports `acl_mode` for the caller's tenant, and the Access console shows the same. The map is read from the live config, so a config reload applies it on the next request.
- **Audit.** A tenant above `compat` makes the store-backed audit stream mandatory, as `LOOMCYCLE_ACL` above `compat` does (below).

#### One subtree for one group (`except_groups`, RFC HT)

A `tenant_wide` or `group` binding may name the groups it does not apply to. Bound tenant-wide, a list that only denies then keeps one part of the tree for one group. A worked example, from the group to a website that manages it, is in [One subtree for one group: a worked example](RESTRICTED-SUBTREE.md).

```yaml
acls:
  restricted:
    description: Only restricted-readers reach /kb/restricted
    rules:
      - { effect: deny, actions: [read, write, delete], resources: ["document:tenant:/kb/restricted/**"] }
groups:
  restricted-readers:
    tenant: acme
    members: [dana]
acl_bindings:
  - { acl: restricted, tenant_wide: true, tenant: acme, except_groups: [restricted-readers] }
```

- **It fails closed.** Every member of `acme` outside `restricted-readers` is denied, a user an operator creates by hand or any gate provisions later included, until someone adds them to the group. Membership counts through nesting: a member of a group nested in `restricted-readers` is exempt too.
- **Deny `write` and `delete` too.** A document is readable only when every Path name it is filed under allows the read, so moving or removing a name (Path `mv`, `rm`) and naming the document elsewhere (Document `set_path`) ask `read` on it as well as `write` or `delete`: a deny on `read` alone is not lifted by moving the name out of the subtree. Without `write` and `delete` in the list, a member outside the group may still change or delete what it cannot read.
- **The group must exist.** Each `except_groups` name must be a group the tenant has, stored or config-declared, when a binding is written (`400 except_group_not_found`): create the group first. A yaml binding naming a group no yaml group of its tenant declares loads with a warning, since the store may hold that group. A name left dangling (a group deleted since, which takes its members with it, or a row written before this rule) exempts nobody, and `POST /v1/_authz/explain` flags it to a caller who may read lists (`dangling_exemptions`). Recreating a deleted group restores no exemption by itself: adding members to it asks the retire question below.
- **Only a list that only denies.** An exemption can only lift refusals an operator made liftable, never withhold or hand out a grant. A binding with `except_groups` on a list holding an allow rule is refused (`400 exemption_on_allow_list`; a yaml one fails the load), and a list that such a binding names may not gain an allow rule (`409 list_has_exemptions`, on `create`, `update` and `put`, whether the binding is stored or in yaml; for a shared-tenant list, a binding in any tenant counts). If a list holds an allow anyway (a yaml list edited after a stored binding was written, a restored snapshot), the exemption is void when the rules are evaluated: the binding applies to everyone, and explain marks it `void`.
- **Where it is allowed.** On a `tenant_wide` or `group` binding only; a `user` or `token` binding is retired instead, and a built-in baseline takes none. At most 16 names, each a valid group name.
- **Joining the group is lifting the list.** Adding a user or a group to `restricted-readers`, or to a group nested in it, asks `retire def:acl/restricted` of the caller, as removing a member from a group that carries a list does (`403 acl_denied`). Setting `external_id` on such a group asks the same, and so does issuing an invite (`POST /v1/_authgate/{gate}/invites`) whose `groups` name it. The steps no operator stands behind — an identity provider's group sync, SCIM and an invite's redemption — leave the user out of such a group when the list is locked against retiring (audited `auth_join_kept_out_locked`; the rest of the sync or redemption goes on), and add them otherwise. A sync never creates a group under a name an exemption lists, locked or not, and does not join the user to it (audited `auth_exempt_group_not_provisioned`), so a user who can sway the provider cannot claim a name no group holds. A user joining a gate's floor groups (`new_user.groups`) is not asked: the floor is the operator's config, and a load warns, as a stored binding create audits (`binding_exempts_floor_group`), when an exemption names a floor group, which would exempt every new user.
- **Locking the list.** A tenant operator's baseline allows `retire def:acl/restricted`, so until the list is locked any tenant operator may add members. The lock is a deny on that question; put it in a second list bound tenant-wide with no exemption (`deny retire` on `def:acl/restricted` and on the lock list itself). A lock rule inside `restricted` binds only those the exempting binding applies to, so a tenant operator who is in `restricted-readers` could still add others. An admin is not held by a lock.
- **Under `shadow` no deny is enforced**, with or without an exemption: the read is admitted and the deny is only recorded as a divergence. Use `compat` or `enforce` where the subtree must stay closed.
- **The rest of the scope.** A member denied part of the tenant document scope loses the ops that read the scope without naming a document (`graph_recall`, `list_facts`, `query_chunks`, `backlinks`, `related`, …) on the whole scope, as with any partial deny; `search`, `query_documents` and Path `ls` leave the denied documents out instead. `query_chunks` with a `document_id` and no `sql` (a document's chunk list, as the document viewer loads it) names its document, so it is asked about that document as `get_document` is: it opens for a readable document and is refused for a denied one.
- **Reading it.** To a caller who may read lists, explain lists the bindings an exemption took off the subject as `exempted_bindings`, each with the group that exempted it, and shows each applied binding's `except_groups`; any other caller (a member explaining themself) gets the same decision without either, since the names say who may pass the deny. `simulate` takes `except_groups` on a draft binding and holds it to the allow-rule refusals a write gets (`exemption_on_allow_list`, `list_has_exemptions`); a name no group has is not refused there, and exempts nobody in the answer. The bindings list and a snapshot carry `except_groups`, and the audit record of a binding write (`binding_written`) names them. A binding with none has no `except_groups` key.

#### Which agents a run may spawn (`spawn agent:`)

A run that holds the `Agent` tool may spawn any registered agent. The child runs with its own definition's tools, memory, skills and definition rights, which may be wider than its parent's. It takes from the parent, as a narrowing, only the host list, crypto scopes, git remote, workspace, tool modes, fan-out limit and access rules, and the volumes when the parent has any. So an agent that reads untrusted text (the `chat` bundle reads the web) can reach every stronger agent you register.

The bound is an access rule. `spawn agent:<child>` is asked before each child starts, in every mode (`compat` honours an explicit deny). A rule's `when.agent` names the parent:

```yaml
acls:
  chat-spawn:
    description: The chat agents spawn no other agent
    rules:
      - { effect: deny, actions: [spawn], resources: ["agent:*"], when: { agent: "chat/*" } }
acl_bindings:
  - { acl: chat-spawn, tenant_wide: true, tenant: acme }
```

- **Deny only what they must not reach** with a narrower resource, for example `agent:agent/**` for the `agent-teams` bundle's agents. An allow cannot carve an exception out of a deny: an explicit deny always wins.
- **A rule binds a caller.** Bind the list tenant-wide, or to the users and groups whose runs it should hold. The rules of the caller who started a run bind every sub-agent in its tree. Open mode has no caller, so no rule applies there: set a token.

**On the definition: `spawn:`** (RFC HV). An agent's own `spawn:` list bounds its `Agent` tool without a rule, so it holds in open mode too and sits beside the agent it is about. Set it in the operator yaml `agents:` map or a definition overlay (AgentDef create or fork); it is not a markdown frontmatter key:

```yaml
agents:
  chat/medium:
    tools: [Agent]
    spawn: [chat/*]          # may start chat/local and chat/local-small; nothing else
  orchestrator:
    spawn: [worker/*, reviewer, -worker/admin]
  leaf:
    spawn: []                # keeps Agent for poll and cancel; starts no child
```

- **Unset is any agent**, as before the field. The list is checked before the access rules; both must allow a child.
- **The `chat` bundle** sets `spawn: [chat/*]` on `chat/medium`, `chat/local` and `chat/local-small`: they hand work to each other and reach no other agent. Re-declare `spawn` on them in an operator overlay to widen it (last layer wins per field).
- **Each agent's own list.** A child is bound by its own `spawn:`, not its parent's. A team walk's members are the team definition's, not bound by the list of the run that starts the walk; `run team:<name>` bounds that.
- **A team authored inside a run** (TeamDef create or fork) by an agent with a `spawn:` list may name only members that list allows: each state's `agent`, `agents` and `consolidator`, and each starter's fan-out agent. The team's own `./x` agents are exempt. A fork is judged on the team it would store, so it may not keep a member outside the list either. The refusal names the state and the agent (`verify` reports it as `spawn_authority`). A team an operator writes, and `TeamDef op=run`, are not affected.
- **Entries** are agent names or `/`-globs (`*` one segment, `**` any number). A `-pattern` entry denies and beats every allow entry. A list of deny entries alone allows nothing; this differs from `skills:`, where a deny-only list allows every skill it does not deny. `[]` starts no child, and the tool keeps `poll` and `cancel`.
- **Where it holds:** `spawn`, each `parallel_spawn` index (a forbidden index fails alone), a resident `open` and a code agent's `Agent.<op>`. It is matched against the name the child runs under (a team-local `./x` is resolved first), before the access rules are asked and before the child's row exists.
- **A refused child** is the tool error `agent_spawn_refused` on the parent's transcript. It names the child and the parent, never the list. It writes no audit record.
- **An agent authored inside a run** (AgentDef create or fork) may not start more agents than its author may. An author bound by a list grants only a list within it (each allow entry within one of its own, every deny entry of its own kept), and may not leave `spawn` unset, since unset is any agent. This holds for a fork too, even one that only rewrites the prompt: a fork that would keep a list wider than the author's, or keep it unset, is refused, not narrowed; the author sends a `spawn` list within its own. An author with no list may write any list, or none, and its fork keeps the lineage's list. An operator, and a member authoring outside a run, are not held to it.
- **Checks:** a malformed entry fails config load and AgentDef create or fork. An entry that matches no agent the config declares is a `loomcycle validate` advisory, since the agent may be registered later. Not per-run overridable. Authority, not content: not part of `content_sha256`. `Context op=permissions` reports the list, or `unbounded`.
- **Lending a credential** (RFC IK). The list also bounds which children an agent lends its agent-scope credentials to (a stored credential's `lend_to`): in a run with no user scope, only a child the list allows records a lend at its start, and an agent with no list lends to no one. See [`CREDENTIALS.md`](CREDENTIALS.md#lending-an-agents-credential-to-the-children-it-starts--lend_to-rfc-ik).

### Audit trail

Every audit record — token mints and revocations, sign-ins and gate management, approvals and links, ACL denials and edits, erasures, run-tree deletes, statement rulings, crypto and git operations, directory lookups, document moves — goes to one sink: a **store-backed stream**, the JSONL file of `LOOMCYCLE_AUDIT_LOG_PATH`, or both. SQL Memory's per-statement records go to the file only.

**When the stream is on.** A sign-in gate (`auth.gates`), `auth.mode: strict`, a `LOOMCYCLE_ACL` or an `acl_modes:` entry other than `compat`, or **more than one principal** turns it on with no setting. Principals are counted from what load and boot can see: the legacy `LOOMCYCLE_AUTH_TOKEN`, each `principals:` entry whose `token_env` is set, and, at boot, each live operator token name in the store (more than one tenant implies more than one principal). A token minted later on a single-operator deployment takes effect at the next start. A config reload whose posture would require the stream on a server that started without it is refused (`candidate invalid … restart instead of reloading`). Config load (and so `loomcycle validate`) refuses such a deployment without `LOOMCYCLE_SECRET_KEY`, and the server **refuses to start** if it cannot open the stream: no store, or a store that cannot serve the tables. `LOOMCYCLE_AUDIT_STORE=0` is refused there. A single-operator deployment (the legacy token, no gate, `compat`) keeps the file-or-nothing behaviour unless `LOOMCYCLE_AUDIT_STORE=1`.

**Upgrading (multi-principal).** A deployment with more than one principal — the legacy token beside a config principal or a minted operator token, two config principals, or several minted tokens — and no `LOOMCYCLE_SECRET_KEY` no longer starts (nor loads, when config principals alone make two): set `LOOMCYCLE_SECRET_KEY`. `LOOMCYCLE_AUDIT_STORE=0` is refused there too. Token mints, user creates and re-enables and access-control writes on such a deployment now fail with `503 audit_unavailable` when their audit row cannot be written (below).

**Upgrading.** A deployment that configures any sign-in gate (`auth.gates`, of any kind: `token`, `password`, `passkey`, `oidc`, `oauth`, `external`, `header`, `device`, `scim`, `awsiam`) or runs `auth.mode: strict` (`LOOMCYCLE_AUTH_MODE=strict`) or `LOOMCYCLE_ACL=shadow` / `enforce`, and has not set `LOOMCYCLE_SECRET_KEY`, no longer starts: set it (a base64 32-byte key, as for credentials) before upgrading. Password and device gates already required it. `LOOMCYCLE_AUDIT_RETENTION_DAYS` needs it too.

**What it guarantees.** Every replica appends through the store (`audit_events`; Postgres migration 0131) to one chain per tenant — an event goes to the chain of the tenant it acted on, else the actor's, else the **operator chain** (tenant `""`: failed sign-ins before a tenant is known, gate syncs, app-client refusals). An append locks the chain's head, so replicas never fork a chain. Each row's `hash` is SHA-256 over the previous row's hash and the row's exact stored bytes; each row, the head and the retention anchor carry an HMAC under a key derived from `LOOMCYCLE_SECRET_KEY`. Rotating it: keep the old key as `LOOMCYCLE_SECRET_KEY_PREVIOUS`; it verifies rows signed before the rotation, never a row after one the new key signed. A database writer without the key cannot edit, remove, reorder or rewrite rows without verification naming the first bad row, and a tenant chain's first append is recorded in the operator chain (carried forward through retention), so deleting a whole tenant chain is caught too. The `payload` is the record (the event as JSON); `actor`, `action` and `subject` are display fields taken from it. A field holding a NUL or invalid UTF-8 is stored escaped (`\\`, `\x00`, `\xHH`), so it is still recorded. Each tenant chain's signed head is checkpointed into the operator chain (`audit_chain_checkpoint`: seq, hash, head MAC) every 100 rows, every 5 minutes while rows are uncovered, and at a clean shutdown; verification breaks when a tenant head is behind its newest checkpoint or a row at a checkpointed position has another hash, so a rollback to an older signed head is caught. A prune of a tenant chain checks the same and is refused while the operator chain does not verify. A prune of the operator chain carries the checkpoints it removes in its anchor and drops one only below its tenant chain's own signed retention anchor, so the carried set is bounded by the tenant chains' retention. What needs an outside witness: deleting every chain at once, rolling the operator chain back too, or removing the rows written since a tenant's last checkpoint — keep exports (below) or the JSONL mirror for that.

**Recorded before, or refused.** Token mints, rotations and retirements (`POST /v1/_operatortokendef` and its gRPC and MCP twins, `/v1/_users/{subject}/tokens`, a token's own retirement, a token a gate issues at sign-in), access-control writes (lists, bindings, groups, memberships, on every transport) and the user lifecycle (`POST/PATCH/DELETE /v1/_users`, SCIM create, deactivate, delete and re-enable) write their audit row **before** the change, with `change_status: "intent"`, and a `failed` row after one that then fails — or `partial`, with `change_counts` (kind → rows applied), when it stopped after applying some of it (a snapshot restore). If the row cannot be written, a change that grants access (a token mint or rotation, including the token a gate issues at sign-in; a user create, approval, re-enable or other update, a disable that also raises the access mode or renames among them; a SCIM create, re-enable or attribute update; a snapshot restore; any access-control write, since each can drop a deny) is not made: `503 audit_unavailable` (HTTP, SCIM), a transient `audit_unavailable` error (gRPC, MCP). A change that only takes access away (a token retirement, a user disable or delete, a SCIM deactivation or delete) goes ahead so a compromised credential stays revocable; its record is retried after it and the miss is logged at error and counted in `loomcycle_audit_unrecorded_total{action}` — alert on it. With no audit sink at all nothing is recorded or refused. Sign-in events stay best-effort, as do the changes made inside one and the token retirements that end a user's access during a disable, removal or erasure.

**What waits, what is queued.** A state change (tokens, rules, users, approvals, erasure, a sign-in that succeeded, a gate sync that ran, a git pull or push), a high-signal detection (`auth_login_locked`, `oauth_code_reuse`, `oauth_refresh_reuse`, `oauth_client_mismatch`, `auth_downgrade_refused`) and a refused privileged attempt (`auth_manage_refused`, `auth_gate_sync_refused`) is written before the request goes on. An observation is queued and written by one writer, so a flood of them cannot hold the database: what an unauthenticated request causes (`auth_login_failed`, `auth_assertion_refused`, `oauth_refused`, `oauth_token_refused`) in one queue, what an authenticated caller or run causes (ACL denials and divergences, lookups, key use, git clone, fetch, ls-remote and submodule update, link refusals) in another, where one tenant's chain may hold at most an eighth of the queue, so one tenant's flood cannot drop another's. A full queue drops the event and counts it; an `audit_events_dropped` row in the affected chain then names the counts per action and the top sources.

**Verify.** `loomcycle audit verify --tenant <tenant>` (or `--operator`, or `--all`; `--json`) with the server's config and environment walks each chain from its anchor to its head; exit `0` all verify, `1` a break (`BROKEN at row N — why`) or a read failure, `2` a usage error. It writes no audit rows (opening the store applies its schema, as the server does).

**Verify an export.** `loomcycle audit verify --export <file>` checks an export offline, with no store: every row links to the one before (hash recomputed), the first follows the anchor (or the file says it starts later, for a `since`/`after_seq` export), and the rows reach the trailer's head. With `LOOMCYCLE_SECRET_KEY` (and `_PREVIOUS`) in the environment it also checks every row's, the head's and the anchor's signature, which shows the file is the deployment's chain, unaltered and not cut short as of the export; a file with no signed head (an empty chain's export) is then not OK, since nothing in it was verified. Without the key it shows only that the file is consistent, which anyone can forge. A file that starts after the chain's start (a `since` or `after_seq` export) is not OK unless `--allow-partial`, since rows could be missing in front of it. It cannot show the store was not rolled back before the export; `--tenant` checks that against the operator chain.

**Export.** `GET /v1/_audit?tenant=&since=<RFC3339>&after_seq=<n>&format=jsonl` streams one chain as JSON Lines, oldest first, each line with `seq`, `ts`/`ts_ns`, `actor`, `action`, `subject`, `payload` (the recorded event, as the exact string hashed), `prev_hash`, `hash` and `mac`, up to the head read when the export began; the last line is a trailer (`{"trailer":true,…}`) with that head and the retention anchor, signed. An export with no trailer was cut short. `substrate:tenant`: a tenant operator gets its own tenant's chain whatever `?tenant=` says; an admin names one, none being the operator chain. Members get `403`, and the route asks its own ACL question (`read runtime:audit`). It is not `GET /v1/_events`, which is the run event log.

**Shutdown.** The two queues drain at shutdown after the runs are paused, for at most 5 s; a drop summary the store will not take then is written to the JSONL mirror when there is one. Give the process a stop grace of about 30 s (`stop_grace_period: 30s` in Docker Compose, `terminationGracePeriodSeconds: 30` in Kubernetes) instead of Docker's default 10 s.

**Retention.** `LOOMCYCLE_AUDIT_RETENTION_DAYS` prunes each chain's older rows on the retention sweeper's tick (it runs even with `retention.enabled` off) and leaves a signed anchor, so the rest still verifies. Rows are numbered in commit order but timed by each replica's clock, so a prune can take a few rows slightly newer than the cutoff. Each prune checks, inside its transaction, the anchor it extends, the head, and every row it removes, and refuses (logged at error, rows left) when any does not verify or contradicts the operator chain's checkpoints, so it never re-signs tampering; it does not walk the rest of the chain, so its cost is bounded by what it removes. Full verification is `loomcycle audit verify`. Each chain gets its own one-minute budget per tick. The operator chain's anchor carries every checkpoint of a tenant chain that lies at or above that tenant's own retention anchor (about one per 100 rows, or one per 5 minutes of activity): it grows with each tenant chain's unpruned length, so keep the tenant chains under the same `LOOMCYCLE_AUDIT_RETENTION_DAYS` (the sweeper prunes every chain) rather than pruning the operator chain alone.

### Token pepper

A token row stores `SHA-256(pepper ‖ token)`, never the token. The pepper is what stops someone with write access to the database — but not to the server's environment — from inserting a row for a token they chose. The effective pepper is, in order:

1. one derived from `LOOMCYCLE_SECRET_KEY` (`HKDF-SHA256(key, info="loomcycle/operator-token-pepper/v1")`). Its hashes are stored as `p1:<pepper fingerprint>:<HMAC-SHA256(pepper, token)>`, so a row on any other form can be told apart;
2. else the legacy `LOOMCYCLE_OPERATOR_TOKEN_PEPPER`, if set — hashes exactly as before, with a boot warning;
3. else none, with a boot warning when auth is configured. `loomcycle doctor` reports which one applies.

**Leaving `LOOMCYCLE_OPERATOR_TOKEN_PEPPER`.** The explicit pepper is legacy and will be removed in a later release. Set `LOOMCYCLE_SECRET_KEY` beside it (most deployments already have it) and keep the pepper set for now. From then on new tokens are minted under the derived pepper, and a token minted under the old one still logs in: that login moves its row onto the derived pepper. At every start the server logs how many live rows are still under the old pepper, by `def_id` (`auth: LOOMCYCLE_OPERATOR_TOKEN_PEPPER is legacy: …`). When that count is 0, remove the variable. A token nobody used meanwhile can't be moved without its value: re-mint it, or use it once before you remove the variable. `loomcycle tokens rewrap` refuses while the variable is set, since an untagged row may then be one of its tokens. Web UI sessions end once at the switch (sign in again); tokens are unaffected. **Upgrade every replica before anyone logs in, and do not roll back once rows have moved.** An older release reads a moved row as unknown: it refuses that token and, once no admin row it can read is left, turns the shared `LOOMCYCLE_AUTH_TOKEN` back on as an admin credential. A mixed fleet and a rollback both do this. If you must roll back, rotate or unset `LOOMCYCLE_AUTH_TOKEN` first and plan to re-mint the moved tokens. While the variable is set, every untagged admin row counts as usable for the last-admin guard, as it did under the explicit pepper; an unpeppered row never moves, so retire any row the boot log keeps listing that you did not mint.

**Tokens minted before the pepper: review, then rewrap.** A token row minted with no pepper stores `SHA-256(token)`, which anyone who can write the database could compute for a token of their own, so under a derived pepper such a row never authenticates as it is. The server does not change these rows. At every start it logs how many there are, by `def_id`, and they are refused at login until you move the ones you minted onto the pepper with `loomcycle tokens rewrap`, run with the server's own config and environment — the same `--config` and `--preset` flags, or, in a container, `docker exec <container> /usr/local/bin/loomcycle tokens rewrap`, which already has them:

1. `loomcycle tokens rewrap` prints the derived pepper's fingerprint, then lists each **live** unpeppered row — `def_id`, name, tenant, subject, scopes (an admin token is flagged), created / retired / expiry times, and a per-row fingerprint — then the row count and a digest of the exact set. It writes nothing. Retired or expired unpeppered rows are listed apart as not rewrappable: they can never log in, so they are never wrapped (a rotation grace window still counts as live). Every field is printed quoted, with control characters escaped, so a row cannot redraw the terminal to hide itself. A row no mint writes — a `def_id` other than `def_` + 16 lowercase hex, or control or non-printable characters in a field — is flagged **SUSPICIOUS** and cannot be rewrapped; non-ASCII in a name, tenant or subject draws a lookalike warning.
2. Rewrap the rows you recognise, naming each with the fingerprint the review printed: `loomcycle tokens rewrap --def-id <def_id>@<fingerprint> [--def-id ...]`, or every listed row with `--all-listed <digest>`. Either is refused if a named row was added, retired or changed since the review. The fingerprint covers the row's `def_id`, stored hash, tenant, subject, scopes, retired and expiry times. A row you did not mint was written into the database: retire it (`loomcycle operator-token retire --def-id <id>`) rather than name it; a retired row leaves the rewrap set. `--dry-run` with either checks the selection and writes nothing. The result re-prints each rewrapped row, and lists any named row that changed in between as not moved (exit 1).

**Run it with the server's key.** The fingerprint the command prints must match the one in the server's boot log (`auth: operator tokens use a pepper derived from LOOMCYCLE_SECRET_KEY, fingerprint …`). Rows wrapped under a different key cannot log in. The command refuses when it finds rows under another key and none under its own, the usual sign of the wrong key. If a rewrap did run under the wrong key, set that key as `LOOMCYCLE_SECRET_KEY_PREVIOUS` on the server: those rows then log in and move onto the current key at their next login.

A rewrapped row's stored hash becomes `w1:<pepper fingerprint>:<HMAC-SHA256(pepper, "w1" 0x00 ‖ that hash's hex text)>`, which the lookup recomputes from the presented token; its first login moves it onto the `p1:` form. Only the rows you name are rewrapped, in one transaction; a row nobody named stays refused. The command is safe while servers run: each write is a compare-and-set against the hash the row was listed with, two runs at once wrap a row once, and a server that started with those rows present logs their tokens in as soon as they are rewrapped, with no restart.

**Upgrade note.** A deployment that already started v1.119.0 with `LOOMCYCLE_SECRET_KEY` set had its rows rewrapped by that start and has nothing to do. One upgrading from a release before v1.119.0 straight to a later one must run the command once, or its pre-pepper tokens stop working. While unusable, an admin token row does not switch the shared `LOOMCYCLE_AUTH_TOKEN` off, so that secret keeps working meanwhile (to retire a row you did not mint, for one).

A key rotation works the same way at login: with the old key in `LOOMCYCLE_SECRET_KEY_PREVIOUS`, a token on either form under the pepper it derived still logs in and is moved onto the new one. Those rows cannot be rewrapped without the token; the boot log counts how many are left, so you know when `LOOMCYCLE_SECRET_KEY_PREVIOUS` can go.

**What this does not stop:** the listing shows what a row grants, not whose token it holds. Someone who can write the database and replaces the hash of a genuine pre-pepper row before you review it gets that row rewrapped for a token of their choosing. A change after the review is caught: both the per-row fingerprint and the digest pin the hash. Rewrapping soon after upgrading keeps that window short. Nothing they do makes the server rewrap a row on its own, and without the pepper they cannot write a row that authenticates any other way.

**Upgrade every replica together, and plan a rollback as a re-mint.** A release without the derived pepper cannot read the `p1:` form, and a release before the rewrap cannot read `w1:`. In a mixed-version cluster, a rewrapped token gets `401` from every old replica, and a token minted on an old replica without `LOOMCYCLE_SECRET_KEY` after a new replica has started is refused by the new ones; upgrade all replicas at once. Rolling back to such a release, or removing `LOOMCYCLE_SECRET_KEY`, logs out every token minted, rewrapped or rehashed since; plan to re-mint them.

**What still invalidates tokens:** changing or removing an explicit pepper (rewrapping those rows under a derived pepper does not bring them back: a rewrap keeps only tokens minted with no pepper working); setting an explicit pepper on a deployment that used a derived one; removing `LOOMCYCLE_SECRET_KEY` when the pepper is derived from it; and dropping `LOOMCYCLE_SECRET_KEY_PREVIOUS` before every token has logged in once under the new key.

### Deleting a run tree

**Since v1.112.0.** A run can be deleted together with every run it spawned. Before this, stored run content could be removed only for a whole user (`POST /v1/_erasure`) or by age (the retention sweeper).

| Route | Deletes |
|---|---|
| `DELETE /v1/runs/{run_id}/tree` | The run and every descendant run. |
| `DELETE /v1/sessions/{session_id}?cascade=children` | Every run of the session, each with its descendants. `cascade=children` is required. |

`DELETE /v1/runs/{run_id}` without `/tree` is a different route: it discards a configured run that never started.

| Stored | What happens |
|---|---|
| The runs and their events (the transcript) | Deleted. |
| A session | Deleted when none of its runs is left. A session that was continued holds several runs; it stays while one remains. |
| Interrupts and evaluations of the deleted runs, queued memory rows from them | Deleted. |
| Indexed conversation turns (the trace index) | Deleted. |
| The usage ledger (tokens, model, cost) | **Kept.** It holds no content. |

- **Who may call it.** The caller needs the `runs:delete` scope and must be able to read the run. An admin and a tenant operator have the scope. A member token and an isolated user do not, unless it was granted when the token was minted. A token limited to certain agents cannot delete at all.
- **A live tree is refused.** If any run in the tree is still running, awaiting input or paused, the answer is `409` with code `run_tree_live` and the id of that run, and nothing is deleted. Cancel it first.
- **Unknown is not an error.** A run that does not exist, was already deleted, or is not the caller's to read answers `200` with every count at zero. So a repeated call is safe, and the answer does not reveal whether a run exists.
- **The answer says what it could not reach.** `not_reached` names where a copy may remain: stored snapshots taken while a run was paused, export files a sweep already wrote, facts that memory consolidation derived from the sessions, and — when the tree was started by another run — that run's transcript, which holds the prompt it sent and the answer it got back (`ancestor_transcripts`; delete from that run to remove them). Each has a count where one is cheap to compute.
- **One call deletes at most 10,000 runs.** A larger tree is refused with `run_tree_too_large`; delete its sub-trees first.
- **Each call is recorded** in the audit log when `LOOMCYCLE_AUDIT_LOG_PATH` is set: who called, which root, and the row counts. Never content. Without an audit path the delete still runs and is written to the process log.

The same operation is the `DeleteRunTree` RPC, the `delete_run_tree` MCP tool, `deleteRunTree` / `deleteSession` in the TypeScript client and `delete_run_tree` in the Python client.

```bash
curl -X DELETE -H "Authorization: Bearer $TOKEN" http://127.0.0.1:8787/v1/runs/r_4f2a/tree
```

```json
{
  "run_id": "r_4f2a",
  "deleted_runs": 3,
  "counts": {"runs": 3, "events": 41, "sessions": 3, "session_embeddings": 0,
             "interrupts": 0, "evaluations": 1, "memory_pending": 0, "trace_index": 2},
  "kept": {"usage_ledger": "kept by design: ..."},
  "not_reached": [
    {"name": "snapshots", "count": 0, "reason": "..."},
    {"name": "retention_exports", "reason": "..."},
    {"name": "derived_facts", "count": 4, "reason": "..."}
  ]
}
```

### Token lifetime

**Since v1.112.0.** A token can be given a fixed lifetime when it is minted. It stops authenticating when the lifetime runs out, with the same `401` a retired token gets. This is for a token that lives somewhere you do not control, such as a developer's machine: a copy that leaks stops working on its own.

| Where | How |
|---|---|
| A per-user token | `POST /v1/_users/{subject}/tokens` with a body: `{"ttl_seconds": 86400}` |
| An operator token | `loomcycle operator-token create … --ttl-seconds N`, or `ttl_seconds` on the `create` op |

The per-user mint takes three optional fields. With no body it behaves as before.

| Field | Meaning |
|---|---|
| `ttl_seconds` | The token's lifetime. The answer carries `expires_at`. |
| `name` | A label for the token (`[a-zA-Z0-9_-]{1,62}`). It is stored as `u-<name>`: every per-user token's name carries that prefix, so one can never take an operator token's name. Names behind `u-` are not unique across tenants: `operator-token create` refuses them, and `rotate` / `retire` reach such a token by `--def-id`, not by `--name`. Default: `u-<subject>`. |
| `max_active` | Keep at most this many of the user's tokens alive. After the mint, the oldest beyond the count are retired at once, and the answer lists them in `retired`. |

```sh
curl -X POST "$LOOMCYCLE_BASE_URL/v1/_users/alice/tokens" \
  -H "Authorization: Bearer $TENANT_OPERATOR_TOKEN" \
  -d '{"ttl_seconds": 86400, "max_active": 2}'
```

Rules worth knowing:

- **A rotation does not extend a lifetime.** The replacement token expires when the original would have. A token that has already expired cannot be rotated; mint a new one.
- **A token cannot mint one that outlives it.** When the token doing the mint has a lifetime of its own, a longer `ttl_seconds` is refused, and a mint that asks for none ends when the minting token does.
- **Nor one less restricted than itself.** A minted token — a per-user token, or an operator token from `create` — carries the stricter of each restriction of the minting token and of the request: `retention: none` if either has it, the lower `rate`, only the `overrides` both allow, only the `agents` both list (none in common is refused). A `rotate` of a token less restricted than the rotating token in any field is refused (the caller would get its secret), and never narrows the token, which would take reach from its owner. A minter with no restrictions (an unrestricted admin, the legacy token, open mode) changes nothing.
- **A token holding `substrate:admin` cannot have a lifetime.** One admin token turns the legacy `LOOMCYCLE_AUTH_TOKEN` login off, so an admin token that expires would lock the deployment out on a date.
- **An unknown field in the mint body is refused** (`400`). A misspelled `ttl_seconds` that was silently dropped would hand back a token that never expires. Before v1.112.0 the body was ignored entirely.
- **Expiry holds through the resolution cache.** A token stops at its own end, not up to `LOOMCYCLE_AUTH_CACHE_TTL_SECONDS` later. The same now applies to a rotated-out token at the end of its grace window.
- **Expired rows are cleaned up.** A token's row is deleted 7 days after it expired. A token minted without a lifetime is never deleted this way.
- **Mints and revocations of per-user tokens are written to the audit log** when `LOOMCYCLE_AUDIT_LOG_PATH` is set, as operator-token changes already are.

Token listings (`GET /v1/_users/{subject}/tokens`, `operator-token show` / `list`) show `expires_at`, and `active` is false once a token has expired.

### Token authority: frozen or inherit

A per-user token is minted in one of two authority modes (RFC EY §8):

| Mode | The token's scopes | Minted by default for |
|---|---|---|
| `frozen` | The grant of the user's `access_mode` **at mint**, fixed for the token's life. | Every token, unless `LOOMCYCLE_TOKEN_AUTHORITY_INHERIT=1`. Operator tokens and config `principals:` are always frozen. |
| `inherit` | The grant of the user's **current** `access_mode`, re-read on every request the token authenticates. Promote a user from `isolated` to `tenant` and its token reaches the tenant plane on the next request; demote it and the token narrows the same way — no re-mint. | With `LOOMCYCLE_TOKEN_AUTHORITY_INHERIT=1`: per-user tokens a tenant mints (`POST /v1/_users/{subject}/tokens`) and every token an auth gate issues (password, OIDC, OAuth, external gates and the bridges that sign in through them). |

The mint body takes an optional `"authority": "inherit" | "frozen"` to ask for either mode whatever the default; any other value is a `400`. It names no scope: an inherit token's ceiling is still exactly what the user's `access_mode` grants a delegated token, never an operator scope. The mint answer and the token listing carry `"authority": "inherit"` for an inherit token (absent for a frozen one, so a mint with the switch off answers as before), and `scopes` there is the grant at mint. `GET /v1/_me` and `Context op=self` report the caller's `authority` (`inherit` or `frozen`).

Rules worth knowing:

- **An inherit token stands only while its user exists and is `active`.** A disabled, pending or deleted user's inherit token is refused on its next request, on every replica, whatever the resolution cache holds — the user row is read on each request, as for a gate-issued token.
- **Restrictions still only narrow.** `agents`, `overrides`, `rate` and `retention` stay on the token; a promotion widens the scopes, never the restrictions.
- **A rotation keeps the mode.** `rotate` of an inherit token (by `--def-id`) mints an inherit token.
- **Existing tokens keep their mode.** Turning the switch on or off changes only what is minted afterwards; every token minted before this mode existed is frozen.
- **Cost:** an inherit token costs one indexed user-row read per request; a frozen token costs none.

### A token on a browser WebSocket

A browser cannot set an `Authorization` header on a WebSocket, so the client-tools connection (`GET /v1/client-tools`, the `client-tools` help topic) also accepts the bearer as a `bearer.<token>` entry in `Sec-WebSocket-Protocol`. loomcycle reads that entry only on a WebSocket upgrade to that one path; on every other request it is ignored. The server answers with its own subprotocol and never echoes the token. In strict mode (`auth.mode: strict`) the subprotocol entry is not read: a browser authenticates the socket by its Web UI session, from the server's own origin, or by a one-time ticket.

**A one-time ticket (every mode).** A browser client that is not the Web UI, such as an extension signed in with an app token, opens the socket with a ticket instead of its bearer. It calls `POST /v1/client-tools/ticket` with its credential as usual (`Authorization: Bearer`, or a Web UI session with the CSRF header) and gets `{"ticket": "...", "expires_at": "..."}`; it then opens the socket with `Sec-WebSocket-Protocol: loomcycle.client-tools.v1, ticket.<ticket>`. A ticket:

- lives 30 seconds and opens one socket: it is spent on first presentation, on every replica (the store's one-time table);
- is bound to the tenant, the subject and the credential that minted it (the token, config principal, legacy secret or Web UI session), and for an app token to its app; at the handshake loomcycle checks that credential again as a request carrying it would be checked now, and refuses the ticket whenever the credential would be refused (a token retired or expired, a session ended, an app token's user disabled or removed) or its scopes or restrictions changed since the mint;
- is accepted only as the `ticket.` entry on the upgrade to `/v1/client-tools`, and is no bearer anywhere: `Authorization: Bearer <ticket>` is refused;
- is minted only for a credential that could open the socket itself (`runs:create`, the same agent restriction and access-control question), and the mint is recorded in the audit trail (`client_tools_ticket_issued`, with the ticket's id, never the ticket);
- needs `LOOMCYCLE_SECRET_KEY` (its signing key is derived from it): without it the mint answers `503 ticket_unavailable`, and in open mode, where the socket takes no credential, so does the mint.

A ticket socket skips the same-origin check, as a bearer socket does. A refused ticket is a plain `401`; the server log says why (`spent`, `expired`, `bad_signature`, `credential_ended`, …) without the ticket. The TypeScript client (`connectClientTools`) mints a ticket before every connect and reconnect, and falls back to the `bearer.` entry only on a server without tickets that does not run strict sign-in.

Without a ticket, the token still travels in a request header that many reverse proxies, load balancers and CDNs log, and it sits in browser JavaScript where any script on the page can read it. Give a browser client a per-user token with a short `ttl_seconds` and only the scopes and agents it needs (see [Token lifetime](#token-lifetime) and [Limiting a token to certain agents](#limiting-a-token-to-certain-agents)), never an operator or admin bearer, and keep `Sec-WebSocket-Protocol` out of proxy access logs where you can. A client that can set headers, such as Node or a CLI, should send `Authorization: Bearer` instead.

### Limiting a token to certain agents

**Since v1.112.0.** A token can be limited to starting particular agents. This is for a token held by a client you do not control: it states the token's one purpose on the token itself, so it holds on every transport and not only behind a proxy route.

| Where | How |
|---|---|
| A per-user token | `POST /v1/_users/{subject}/tokens` with `{"agents": ["score"]}` |
| An operator token | `loomcycle operator-token create … --agents score,review`, or `agents` on the `create` op |
| A declared principal | `agents: [score]` under the principal in `principals:` |

A token with an `agents` list:

- **Starts only the listed agents** as top-level runs. Any other agent is refused with `403 agent_not_allowed`, whether or not it exists. This covers `POST /v1/runs`, `runs:batch`, continuing a session, a configured run, a session replay, and the gRPC and MCP equivalents.
- **Is limited to the run endpoints.** It can start, continue, read and control runs, and is refused everywhere else with `403 restricted_token`, whatever its scopes.
- **Does not limit what a listed agent spawns.** A sub-agent follows the parent agent's own definition. A token for an orchestrating agent reaches the agent that does the work this way.

| A restricted token may use | It is refused |
|---|---|
| `/v1/runs`, `/v1/runs:batch`, `/v1/runs/{id}/…` | every definition route (`/v1/_agentdef`, `_skilldef`, `_teamdef`, `_scheduledef`, …) |
| `/v1/sessions/{id}/…` | starting a team walk; firing or pausing a schedule |
| `/v1/agents/{agent_id}` and its `cancel` | the model gateways (`/v1/_llm/chat`, `/v1/chat/completions`, `/v1/embeddings`) and `/v1/_decide` |
| `GET /v1/users/{id}/agents`, `…/agents/stream`, `…/interrupts` | channels, memory, documents, paths, usage, the credential store |
| `GET /v1/_runnable-agents` (lists only its agents), `GET /v1/_me`, `GET /v1/config` | A2A: such a token is not accepted as an A2A peer |
| `/v1/_mcp` (run tools only) | anything added later, until it is listed as a run endpoint |
| the speech routes, the inbox put and the volume file download, **only when granted** (below) | the same, when not granted |

#### Granting the speech routes

A chat bridge's user token is limited to the bridge's agent, but the bridge also needs to transcribe that person's voice notes and read replies aloud as that person, so the usage is billed to them (RFC GA), to put the files the person sends into the inbox of the person's own run (RFC HE), and to fetch the files the person's runs kept for them (RFC HS). A token with an `agents` list may be granted these off-run **surfaces** as well:

| Surface | Opens |
|---|---|
| `speech` | `POST /v1/audio/speech` and `GET /v1/_speech` |
| `transcription` | `POST /v1/audio/transcriptions` and `GET /v1/_speech` |
| `inbox_put` | `PUT /v1/runs/{run_id}/inbox/{name}` and the gRPC `PutInboxFile`, into a run the token's own subject started ([Putting a file into a run's inbox](#putting-a-file-into-a-runs-inbox)) |
| `volume_files` | `GET`/`HEAD /v1/volumes/{volume}/files/{path}` and the gRPC `DownloadVolumeFile`, a file the token's own subject wrote ([Downloading a file of a volume](#downloading-a-file-of-a-volume)) |

| Where | How |
|---|---|
| A per-user token | `{"agents": ["chat"], "surfaces": ["speech", "transcription"]}` on `POST /v1/_users/{subject}/tokens` (TS: `mintUserToken(subject, { agents, surfaces })`) |
| An operator token | `surfaces` on the `OperatorTokenDef` `create` op |
| A declared principal | `surfaces: [speech, transcription]` beside `agents:` in `principals:` |
| A token an external gate is issued | `token.surfaces` in the assertion, held to the gate's `issued_token.surfaces` ceiling |

- **Only beside `agents`.** A token with no `agents` list already reaches every route its scopes allow, so `surfaces` without `agents` is refused.
- **Held to the minter.** A token limited to certain agents can grant only the surfaces it holds itself. A gate whose `issued_token` names `agents` and no `surfaces` issues none: the bridge sees `speech` and `transcription` false in `GET /v1/_me` and stays on text.
- **Opens nothing else.** The model gateways, `/v1/_decide` and every other off-run route stay refused.
- **Every other check still applies:** the scope (`runs:create`, or `runs:read` for the download), the ACL (`use gateway:speech` / `use gateway:transcription` / `use gateway:inbox_put`, and `read volume:<name>` for the download, so a deny bound to the user or the token wins), the hard token budget, the token's run rate (each speech or transcription call takes one start from it), and the usage row under the token's own user.
- `GET /v1/_me` reports the result in `effective.surfaces.speech` / `.transcription`, and `GET /v1/_speech` shows only the granted directions.

Rules worth knowing:

- **The list is fixed at mint.** A rotation carries it over unchanged, `surfaces` included.
- **An empty list is refused.** Omit `agents` for a token with no limit.
- **A token holding `substrate:admin` cannot have a list.** It could no longer administer, and would still switch the legacy login off.
- **A run started by a schedule, a webhook or a channel hook is not gated.** It runs under the definition's own identity; there is no token there to limit.
- **A token whose stored restrictions this version cannot read is refused at login.** This matters after a downgrade: a newer version may have written a restriction this one does not know how to enforce, `surfaces` among them.
- `GET /v1/_me`, token listings and `Context op=self` show a token's `restrictions`.

### Locking a token's per-run settings

**Since v1.112.0.** A token can be locked out of the per-run overrides, so every run it starts uses its agent's own settings. Use it where results must be comparable, or cost predictable, whoever holds the token: a caller cannot pick another model, a lower effort, a different temperature or a higher limit.

| Where | How |
|---|---|
| A per-user token | `POST /v1/_users/{subject}/tokens` with `{"overrides": "none"}` |
| An operator token | `loomcycle operator-token create … --overrides none`, or `overrides` on the `create` op |
| A declared principal | `overrides: none` under the principal in `principals:` |

`"none"` locks every override. A list names the ones the token may still set, for example `{"overrides": ["effort"]}`.

| Group | Locked settings |
|---|---|
| Which model answers | `model`, `provider`, `tier`, `effort`, `user_tier` |
| How much it may spend | `max_tokens`, `max_iterations`, `unbounded_iterations`, `max_concurrent_children`, `run_timeout_seconds` |
| How it is asked | `sampling`, `compaction`, `context`, `max_context_tokens`, `tool_choice`, `output_format`, `web_search_filter`, `retry_attempts`, `memory_inject_max_tokens`, `memory_index_max_bytes`, `inject_tool_guide`, `prompt_cache` |
| How the run is driven | `interactive`, `review`, `review_ttl_seconds`, `interruption`, `hooks`, `tool_hooks`, `suggestions` |
| What a new chat starts with | `history_preload` |

Rules worth knowing:

- **A locked setting is refused, not ignored.** The request gets `403 override_not_allowed` naming the field. A dropped override would let a client believe it got the model it asked for.
- **It applies wherever a setting can be set:** a run start, `runs:batch`, a session continuation, a configured run (create, edit and start), and a retune of a run that is going (`POST /v1/runs/{id}/retune`, `/input` with `overrides`), on HTTP, gRPC and MCP.
- **Not locked:** fields that can only narrow a run (`tools`, `allowed_hosts`), bound it (`max_wall_seconds`), or name and deliver it (`agent_id`, `idempotency_key`, `metadata`, `user_bearer`, `user_credentials`).
- **A sub-agent runs on its own definition.** A locked request carries no overrides for a child to inherit.
- **The lock is fixed at mint** and carried over by a rotation.
- It combines with an agent allowlist: `{"agents": ["score"], "overrides": "none"}` is a token that can start one agent, exactly as defined.

### Locking an agent's per-run settings

**Since v1.112.0.** A token's lock protects one credential. An agent whose settings are meant to be fixed — a judge whose model and effort are part of what it measures — can still be re-tuned by every other caller. `allow_overrides: false` on the agent's definition closes that: every run of the agent uses the definition as written.

```yaml
agents:
  judge:
    tier: middle
    effort: high
    allow_overrides: false
```

It is also a key in a markdown agent's frontmatter and in the `AgentDef` create and fork overlay (`"allow_overrides": false`).

Rules worth knowing:

- **It refuses the same settings a token lock does** (the table above), and for every caller: an admin, the legacy token, a schedule, a webhook and a parent agent included. The request gets `403 override_not_allowed` naming the field.
- **It applies at the same places:** a run start, `runs:batch`, a continuation, a configured run and a retune. In the `Agent` tool it refuses a parent's per-spawn `compaction` override and a resident (interactive) spawn of the agent.
- **A spawn that pins a version (`def_id`) is locked if either the pinned version or the agent's active definition carries the lock.**
- **Not locked:** the fields that only narrow, bound, name or deliver a run, as for a token.
- **Compaction and context settings a parent passes down by inheritance still reach the agent.** Only a parent's explicit per-spawn override is refused. Give the agent its own `compaction:` block if it must not depend on its parent's.
- **A run of the agent that spawns itself passes no overrides down.** A child of the same definition normally inherits its parent's overrides; a locked definition inherits none, including for a parent that started before the lock was added.
- **A schedule or webhook definition that sets an override for this agent fails when it fires**, not when it is saved.
- **To change the agent, change its definition.** A new version (a config change, or an `AgentDef` fork) is the way to re-tune it.
- **A fork can add the lock and cannot remove it.** A fork that does not send `allow_overrides` keeps its parent's; one that sends `true` on a locked parent is refused. The lock comes off where it was put on.
- **A lock written in the server config holds over a tenant's own version of the agent**, including one forked before the lock was added. It is removed in the config and nowhere else.
- **For an agent defined only at runtime, only an operator may remove the lock** (an admin, or a tenant operator, calling from outside a run): by a fresh `create`, by forking a version from before the lock, or by promoting one. The check looks at the agent's static definition, its active version and its newest version, and, for a tenant with no version of its own, the shared one its runs fall back to. A tenant member or an agent inside a run is refused. Each removal is written to the audit log (`allow_overrides_lock_removed`, with who, the agent and the tenant) when one is configured, and is refused if that record cannot be written.
- **It is not part of the definition's content hash**, so adding or removing it does not change `content_sha256`. A create that changes only the lock still writes a new version.
- Unset or `true` leaves the overrides to the caller, as before.
- **A team's own agents hold the lock across the team's versions.** Each agent in a `TeamDef`'s `local.agents` is checked against the agent of the same name in the team's active version and in the newest team version that declares it (and, when the tenant's active team does not declare it, the shared team's), so a team create, fork or promote cannot drop the lock, and dropping the agent from the team and declaring it again later does not either. Only an operator may remove it there (an admin, or a tenant operator, calling from outside a run); the removal is audited as for a stored agent (`allow_overrides_lock_removed`), under the agent's full name (`<team>/<name>`), and refused if that record cannot be written.

#### Asking which settings a run may set

**Since v1.113.0.** A client that builds a run form needs to know which per-run settings it may offer before it sends anything. `GET /v1/_agentdef/{name}/overridable` answers it for the calling token (TypeScript: `getAgentOverridable(name)`):

```json
{
  "agent": "judge",
  "allow_overrides": false,
  "restricted_by_token": false,
  "fields": {
    "model": {"overridable": false, "reason": "agent_locked"},
    "effort": {"overridable": false, "reason": "agent_locked"}
  }
}
```

- **One entry per setting a token lock can name** (the table above), keyed by its run-request field name.
- **The answer is the caller's.** It folds the agent's `allow_overrides` with the token's own `overrides` policy, through the same checks a run is refused with, so it cannot report a setting as open that a run is then refused. `reason` names the lock a run would cite: `token_locked` or `agent_locked` (the token is named when both apply). `restricted_by_token` says the token's policy took part; do not reuse the answer for another token.
- **An open setting may say what the run accepts:** `narrow_only` (`max_concurrent_children`, `interruption` can only be lowered), `max` (the fan-out ceiling), and `values` where the check is against a closed set — the efforts, the configured tiers, and the `providers` and `models` the definition declares. No `values` means any value the deployment accepts (`GET /v1/_models`, `GET /v1/_routing`), not anything at all.
- **It resolves the agent as a run does:** the server config, then the tenant's active `AgentDef` version (`def_id`, absent for an unversioned agent). An unknown agent and another tenant's are the same `404 agent_not_found`. An admin may name another tenant with `?tenant=`.
- **Who may ask:** `substrate:tenant` and a tenant's non-isolated members. A token limited to certain agents may ask about those agents only; any other is `403 agent_not_allowed`, as for a run. An isolated user token may not.

### Limiting how often a token starts runs

**Since v1.112.0.** A token can carry a rate for run starts. A concurrency cap bounds how many runs a caller has going at once; a rate bounds how often it starts one. One run at a time still allows thousands of short runs an hour, and each start costs the server an authentication, a session row and a run row even when the run then does nothing.

| Where | How |
|---|---|
| A per-user token | `POST /v1/_users/{subject}/tokens` with `{"rate": {"per_minute": 6, "burst": 20}}` |
| An operator token | `loomcycle operator-token create … --rate-per-minute 6 --rate-burst 20`, or `rate` on the `create` op |
| A declared principal | `rate: {per_minute: 6, burst: 20}` under the principal in `principals:` |
| Every other caller | `LOOMCYCLE_RUN_RATE_PER_MINUTE` (and `LOOMCYCLE_RUN_RATE_BURST`): a default for a token that carries no rate |

`per_minute` is the steady rate. `burst` is how many starts are allowed at once from idle; it defaults to `per_minute`. The example allows a client that was offline to catch up with 20 runs, then one every ten seconds.

Rules worth knowing:

- **A start past the rate is refused with `429 rate_limited` and a `Retry-After` header** (gRPC `ResourceExhausted`). Nothing is read from the request and no row is written.
- **What counts as a start:** `POST /v1/runs` (a draft included), each child of `runs:batch`, a session continuation, a session replay, starting a configured run, a direct decision, a team walk started directly, and their gRPC and MCP equivalents. Reads, steering and retunes do not count.
- **What does not count:** a sub-agent, a call an agent makes from inside its run, and a run started by a schedule, a webhook or a channel hook.
- **The rate is per user, not per token.** Two tokens of one user share one bucket, so minting a new token does not refill it.
- **The server default does not bind operators.** An admin, a tenant operator and the legacy token are not limited by `LOOMCYCLE_RUN_RATE_PER_MINUTE`. A rate set on such a token by name still applies.
- **It is per replica.** With N replicas a caller's effective rate is up to N times the setting.

### Strict token budgets

**Since v1.112.0.** A hard token budget (`PUT /v1/_limits`) is checked when a run starts: a caller over its budget is refused a new run with `429 token_limit_exceeded`. A run that is already going is not stopped, and neither are the sub-agents it spawns, so one long run can spend well past the budget. Setting `LOOMCYCLE_LIMITS_ENFORCE=strict` closes that:

| Where the budget is checked | Default | `strict` |
|---|---|---|
| A new run, a continuation, a team walk, a direct decision, a gateway or embeddings call | yes | yes |
| Before each model call of a run in flight | no | yes |
| Before a run starts a sub-agent | no | yes |
| A paused run being resumed (after a restore or a restart) | no | yes |

Rules worth knowing:

- **A run stopped in flight ends `failed` with `stop_reason` `token_limit`.** Its error is `token_limit_exceeded: …`, on its stream and on its run row. What it had written is kept, and the session can be continued once the budget allows.
- **A refused sub-agent is the parent's tool error**, in the `business` category and not retryable. No row is written for the child. The parent is then stopped at its own next model call.
- **The overshoot is bounded by one model call per run in flight.** The check runs between calls; a call that has started is not cut off.
- **Runs that take no model call are stopped too.** A code agent over its budget stops at its next step.
- **It is the same counter as the default mode**, so the same limits hold: exact on one replica, best effort across several, and a counter that could not be loaded at boot refuses nothing. The budgets themselves reach every replica within a minute of being written; the usage counted against them stays per replica.
- **Not covered:** a compaction summary and the model calls a tool makes on a run's behalf (an evaluation, a decision, memory consolidation) are not checked one by one. The run's own next call is.
- **A gateway call that ends without a usage report is counted by an estimate**, in either mode: the caller hung up, the provider failed first, or it reported zero. The estimate comes from the size of what was sent and returned and errs high. It counts against the budget and survives a restart, but it is not written to the usage ledger, so `/v1/_usage` and cost reports show only what a provider measured.
- **A run's model call that ends before its usage report is counted by an estimate too**, in either mode: the run or the turn was cancelled while the model was answering, or the provider failed mid-stream before a retry, a fallback or the run's failure. Each such call is counted once. The input is the prompt size the provider had already reported where it reports one early (Anthropic, Gemini), else an estimate from what was sent; the output is estimated from what came back. As for the gateway, it counts against the budget of the run's user and survives a restart, and it is not written to the usage ledger or to the run's own usage.
- **Any value other than `strict` stops the server at boot**, so a misspelled setting cannot leave a deployment unenforced.

### No-trace runs

**Since v1.112.0.** By default loomcycle keeps everything a run says: transcripts are what make resume, continuation, the console and debugging work. A **no-trace run** is for content that has one purpose and one reader. What it says is delivered to whoever is waiting for it and stored nowhere. "Deleted within the hour" depends on a sweeper and a setting; "never written" does not.

The mode is called `retention`, and it has two values: `none`, and the default.

| Set on | How |
|---|---|
| A run | `"retention": "none"` on `POST /v1/runs`, a `runs:batch` child, gRPC `Run` / `SpawnRunBatch`, MCP `spawn_run` / `spawn_runs` |
| An agent | `retention: none` in the yaml, a markdown agent's frontmatter, or the `AgentDef` create/fork overlay |
| A token | `--retention none` on `operator-token create`, `retention` on the `create` op, `{"retention": "none"}` on `POST /v1/_users/{subject}/tokens`, or `retention: none` on a declared principal |
| A parent run | every sub-agent of a no-trace run is a no-trace run |

**The strictest wins, and nothing loosens it.** A request for `default` under a `none` token or agent runs as `none`. A child of a no-trace run is no-trace whatever its own definition says. An unknown value is refused, so a misspelled `none` cannot become a run that stores everything.

**What is kept, and what is not:**

| Kept | Not stored |
|---|---|
| The run and session rows, their links, agent, user, tenant | Prompts, the system prompt, model text, reasoning |
| Status, a stop reason from the runtime's own list, the error's class | Tool arguments and results, a sub-agent's answer |
| Model, provider, token counts, cost, timings; the usage ledger | The final answer, the error's text, a cancel reason somebody typed |
| A marker for every event: its type, time, size, tool name, ids | The run's settings record, a title or summary, trace-index rows, banked turns |

**What is still delivered:** a caller holding the connection gets the full stream and the full error text, and a parent gets its child's answer. An ordinary parent of a no-trace child stores a marker where its transcript would hold that answer (the tool result, and the copy kept to resume it); its model still reads the answer, and what the parent itself says afterwards is the parent's own content. A detached run returns its id and nothing readable afterwards, so its agent must deliver its own result (a tool call, a channel message).

**What a no-trace run cannot do.** Each needs its content stored, so each is refused with `retention_none_unsupported` and not quietly degraded:

- be interactive or held for review (400); a resident sub-agent of one is refused too;
- join an existing session, be continued, replayed, compacted or recapped (409);
- be configured as a draft (409), sent a message or retuned (409);
- ask a person through the `Interruption` tool, or be evaluated;
- start a team walk (403) — also refused for any caller whose token is `none`.
- be a member of a team walk (403): a walk records its members' answers.

**A token whose runs are no-trace** is held to that on every route it can reach, not only where it starts a run: it cannot create or edit a draft, send a message into a run, answer an interrupt, or attach feedback to a review (each `retention_none_unsupported`), and a reason it types with a cancel is dropped while the cancel goes ahead.

Rules worth knowing:

- **Tools that write on purpose are unchanged.** `Memory`, `Channel`, `Document`, `Write` and MCP tools store what the agent tells them to. Give a no-trace agent only the tools it should be able to write with.
- **Hooks are unchanged.** A hook you configured is sent what it was always sent, including the final answer on `run_end`. That is your endpoint and your choice, which is why only an operator may add or change the `hooks` or `tool_hooks` of a runtime-defined no-trace agent (create, fork or promote; the same rule and audit as taking the mode off, recorded as `retention_none_hooks_changed`). The same holds for a HookDef such an agent names without a version (`name`, not `name@3`): creating, forking, promoting, retiring or deleting it changes the hook the agent runs, so it is an operator's, recorded as `retention_none_hookdef_changed`. Only agents of the HookDef's own tenant count. A HookDef in the shared layer — written with no tenant, and what every tenant's definitions fall back to — may only be changed by an operator at all, whatever names it.
- **A fork can add the mode to an agent and cannot remove it.** A mode written in the server config holds over a tenant's own version of the agent. Only an operator (an admin, or a tenant operator, calling from outside a run) may take the mode off a runtime-defined agent — by creating it anew, forking a version from before it was set, or promoting one; a tenant member or an agent inside a run is refused. Each such removal is written to the audit log (`retention_none_removed`, with who, the agent and the tenant) when one is configured, and is refused if that record cannot be written. A tenant with no active version of its own runs the shared tier's agent, so its first version is held to the shared lineage's mode. A team's own agents (`local.agents` on a `TeamDef`) are held to the mode too: each is checked against the agent of the same name in the team's active version and in the newest team version that declares it, so a team create, fork or promote cannot drop it, and dropping the agent from the team and declaring it again later does not either. A removal there is recorded under the agent's full name (`<team>/<name>`).
- **A pause does not park a no-trace run.** It keeps running, a snapshot leaves it out, and the pause result counts it in `unpausable_runs_count`.
- **A restart loses it.** At boot the no-trace runs that were in flight are failed with stop reason `not_resumable`, and their idempotency keys are released so a retry with the same key starts a new run. A run whose replica never comes back is failed as `heartbeat_timeout` and keeps its key; vary the key per attempt if that matters.
- **Its chat is deleted at its age and never exported** by the retention sweeper.
- **The console shows the run** with its metadata and the line "content not retained".
- **To remove what an ordinary run did store, delete its run tree** (see [Deleting a run tree](#deleting-a-run-tree)).

#### Debugging a no-trace agent: a timed override

An agent whose runs store nothing cannot be debugged from its transcript. An operator can switch storage back on for **one agent, in one tenant, for a limited time**:

```sh
# Store the runs of `judge` for the next two hours.
curl -X PUT "$LOOMCYCLE/v1/_retention/overrides" -H "Authorization: Bearer $TOKEN" \
  -d '{"agent": "judge", "until": "2026-10-12T18:00:00Z"}'

curl "$LOOMCYCLE/v1/_retention/overrides" -H "Authorization: Bearer $TOKEN"      # what is in force
curl -X DELETE "$LOOMCYCLE/v1/_retention/overrides?agent=judge" -H "Authorization: Bearer $TOKEN"   # end it early
```

Runs of that agent started inside the window are ordinary stored runs. When the debugging is done, remove them with a [run-tree delete](#deleting-a-run-tree).

Rules worth knowing:

- **`until` is at most 24 hours ahead.** Setting one for an agent replaces the last. One that has run out is the same as none.
- **It lifts a mode that came from the agent's definition or from the run request.** It never lifts one that a caller's **token** requires: a developer's own runs stay unstored whatever an operator switches on.
- **It does not lift a child's inherited mode.** A sub-agent of a no-trace run stays no-trace; to store a whole tree, set the override on the parent agent (and on each child whose own definition says `none`).
- **Who may set one:** an admin, for any tenant (`"tenant": "…"` in the body, `?tenant=` on the delete and the list) and for its own when it names none — which, with the single `LOOMCYCLE_AUTH_TOKEN`, is the tenant every run is in; a tenant operator, for its own tenant only. A tenant member, an isolated user and a token limited to certain agents may not set, clear or list them.
- **It is audited.** Setting and clearing each write a record (`retention_override_set`, `retention_override_clear`) to `LOOMCYCLE_AUDIT_LOG_PATH` with who, the agent, the tenant and until when. With an audit log configured, an override whose record cannot be written is not set. Both are also written to the process log.
- **Every transport has it.** HTTP as above; gRPC `RetentionOverride` (`op`: `list`, `set`, `clear`); the MCP tool `retention_override`; `listRetentionOverrides` / `setRetentionOverride` / `clearRetentionOverride` in the TypeScript client and `list_retention_overrides` / `set_retention_override` / `clear_retention_override` in the Python one. All of them call one implementation, so who may use it, what it lifts and what is audited are the same everywhere.
- **The console shows a banner** for as long as one is in force, and `GET /v1/_retention` lists them as `no_trace_overrides` to those who may list them (an empty list for anyone else).
- **It is not carried by a snapshot**, and it is checked when a run starts: a run already going keeps the mode it started with.

### Web UI sign-in — sessions, `auth.mode` and gates (RFC FA)

**Browser security headers.** Every response carries `X-Frame-Options: DENY`, `X-Content-Type-Options: nosniff` and `Referrer-Policy: same-origin`, plus `Strict-Transport-Security: max-age=31536000` when `LOOMCYCLE_PUBLIC_URL` is `https` (no `includeSubDomains`). The Web UI (`/ui`, its assets, and the sign-in, invite, reset and pending pages) is served under `Content-Security-Policy: default-src 'self'; script-src 'self' <hash of each inline script in the shell>; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; font-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; frame-ancestors 'none'` (the hashes are taken from the `index.html` being served, so a UI bundle loaded from disk gets its own). Images from other origins are refused, so a rendered document cannot make the browser call out. `/v1/docs` has its own policy of the same shape; every other route answers with `default-src 'none'; frame-ancestors 'none'`. Nothing may frame loomcycle: a console that signs people in hands the token to a window it opened (`auth.login_origins`), not to a frame.

**Why sessions, not the token in a cookie.** The Web UI used to keep the pasted bearer in its cookie: the browser held the API credential itself, nothing proved who pasted it, and logging out ended nothing on the server. Now a sign-in creates a **server-side session**. The browser holds an opaque, HttpOnly session cookie and never the token; the server stores only the SHA-256 of the session id, so a database read yields no cookie that works. Signing out ends the session on every replica.

```yaml
auth:
  mode: token                     # token (default) | strict; the stricter of this and LOOMCYCLE_AUTH_MODE holds
  session: { idle: 8h, absolute: 168h, reauth_window: 15m }
  gates:                          # the sign-in options the login page offers
    paste: { kind: token, label: "Access token" }
```

- **`auth.login_origins`** is a list of the first-party origins the login page may take a bearer from over `postMessage` (a landing page that mints tokens: `login_origins: ["https://landing.example"]`). Empty, the default, leaves the receiver off, so no page can hand the login page a token. It is offered in token mode only. One origin per list item: an item holding a comma or a space stops the load. The yaml is the only source: `LOOMCYCLE_UI_LOGIN_ORIGINS` is no longer read, and stops the boot if it lists an origin while the yaml does not name `auth.login_origins`.
- **`auth.mode: token`** (the upgrade default) is today's behaviour: the login page offers the token paste box (and the `auth.login_origins` postMessage handoff) whether or not gates are listed; listing a gate never switches the mode. A browser still holding the old `loomcycle_session` bearer cookie keeps working **for this release only** (logged); signing in again moves it to a session.
- **`auth.mode: strict`** offers only the listed gates. The paste box exists only if a `kind: token` gate is listed, the handoff is off, the old bearer cookie and the WebSocket subprotocol bearer are not read, and Web UI sessions need HTTPS (see below). Strict mode with no interactive gate fails the load (nobody could sign in); strict mode with no credential at all refuses to boot. A config reload cannot lower the mode (audited `auth_downgrade_refused`); that takes a restart. API bearers are unaffected.
- **Gates.** `kind: token` (paste a loomcycle token), `kind: password` (a login and password loomcycle keeps — see [Password gate](#password-gate--kind-password-rfc-fa-p2)), `kind: oidc` (sign in with an identity provider — see [OIDC gate](#oidc-gate--kind-oidc-rfc-fa-p1)), `kind: oauth` (GitHub, GitLab, Gitea or a generic OAuth provider — see [OAuth gate](#oauth-gate--kind-oauth-rfc-fa-p5)), `kind: external` (a separate process, such as a chat bridge, that signs who it is talking to — see [External gate](#external-gate--kind-external-rfc-fa-p4)), `kind: header` (a signed assertion from a proxy in front: Cloudflare Access, an AWS ALB, a forward-auth proxy) `kind: awsiam` (AWS workloads, API tokens only) — see [Header and AWS IAM gates](#header-and-aws-iam-gates--kind-header-kind-awsiam-rfc-fa-p3), `kind: device` (device login for the CLI), `kind: passkey` (a password-less passkey sign-in — see [Passkeys](#passkeys--second-factor-and-kind-passkey-rfc-fa-p6)) and `kind: scim` (an identity provider's SCIM provisioning, never a sign-in — see [SCIM 2.0](#scim-20-provisioning--kind-scim-rfc-fa-p6)). A gate name is lowercase letters, digits, `-` and `_` (at most 32); at most one `kind: token` gate.
- **`auth.session`.** `idle` (default 8h) ends a session after that long without a request; `absolute` (default 7 days) caps it whatever the activity. Shortening either applies to sessions already issued. `reauth_window` (default 15m) is validated now and used once sensitive actions ask for a recent sign-in.
- **A session never outlives or out-reaches its token.** A session made from a pasted token re-checks that token on every request: retiring or expiring a minted token, changing a principal's secret, removing it, or changing `LOOMCYCLE_AUTH_TOKEN` ends the session on its next request, and the session always carries the token's **current** scopes. A changed token pepper (`LOOMCYCLE_OPERATOR_TOKEN_PEPPER` / `LOOMCYCLE_SECRET_KEY`) ends every session. A browser that presents the cookie with a different User-Agent ends it too.

**The cookie, and HTTPS behind a proxy.** Over HTTPS the cookie is `__Host-lc_session` (`Secure; HttpOnly; SameSite=Strict; Path=/`, no `Domain`, no expiry beyond the browser session). Behind a TLS terminator the server sees plain HTTP, so it relies on `LOOMCYCLE_PUBLIC_URL`: when that is an `https://` URL, a request whose `Host` is that URL's host, or that comes from a loopback peer (a terminator on the same machine), counts as HTTPS. No forwarded header is trusted. Over plain HTTP the cookie is `lc_session`, without `Secure`: issued with a warning in token mode, refused in strict mode unless `LOOMCYCLE_UI_INSECURE_COOKIES=1`.

| Deployment | Set |
|---|---|
| Cloudflare Tunnel (TLS at the edge, plain HTTP to loomcycle) | `LOOMCYCLE_PUBLIC_URL=https://<public host>`; the tunnel must forward the public `Host` (its default; do not set `httpHostHeader`). |
| `tailscale serve` (tailscaled terminates HTTPS, proxies to `localhost`) | `LOOMCYCLE_PUBLIC_URL=https://<machine>.<tailnet>.ts.net`; the proxied request comes from loopback. |
| A tailnet name or IP over plain HTTP (WireGuard encrypts the path) | Token mode: nothing. Strict mode: `LOOMCYCLE_UI_INSECURE_COOKIES=1`. |
| A LAN install on `http://host:8787` | Token mode: nothing (warned). |

**CSRF.** A request a session cookie authenticates that changes state must carry `X-Loomcycle-UI: 1` and come from the server's own origin (`Sec-Fetch-Site: same-origin`, or an `Origin` naming this host); a WebSocket upgrade it authenticates needs the same origin. The login route needs a same-origin request too. Requests with an `Authorization` header are not affected. **A UI bundle built for an older server (`LOOMCYCLE_WEBUI_DIR` / `LOOMCYCLE_WEBUI_BUNDLE_URL`) does not send the header**, so the server's UI API level is now 2 and such a bundle is refused in favour of the embedded UI.

**Routes.** `POST /ui/session` (the token gate; `Authorization: Bearer`; 204 + cookie, or an opaque `401 invalid_credentials`), `POST /v1/_auth/logout` (revokes the session, clears the cookies, sends `Clear-Site-Data`), `GET /ui/login-config.json` (the mode, the gates' names, kinds and labels, the handoff origins, and `session_refused` when this request cannot sign in), and `GET /v1/_me`'s `auth` block (`mode`; for a session also `gate`, `amr`, `auth_time`, `session_expires_at`). `GET /ui?token=…` no longer signs anyone in: it redirects to the login page. With `LOOMCYCLE_AUDIT_LOG_PATH` set, `auth_login`, `auth_login_failed`, `auth_logout`, `auth_session_expired` and `auth_session_revoked` are recorded with the gate, tenant, subject and source address, never a token or session id. Ended sessions are deleted hourly.

### OIDC gate — `kind: oidc` (RFC FA P1)

Sign people in to the Web UI through Google Workspace, Microsoft Entra, Okta, Keycloak, Cognito, IAM Identity Center, Auth0 or any OpenID Connect provider. loomcycle is a confidential client: it redeems the code, verifies the ID token and keeps the provider's tokens to itself; the browser only gets loomcycle's session cookie.

```yaml
auth:
  lifecycle:
    new_user: { access_mode: isolated, groups: [everyone, new-users], status: active, token_ttl: 12h }
  gates:
    google:
      kind: oidc
      preset: google
      label: "Sign in with Google"
      client_id: 1234.apps.googleusercontent.com
      client_secret_env: LOOMCYCLE_GATE_GOOGLE_SECRET   # an env var NAME; a literal or $cred: secret is refused
      allowed_domains: [acme.com]                     # the hd claim; email_verified must be true too
      end_session: false                              # true: logout also visits the provider's end-session page
      identity_map:
        tenant: acme                                  # or tenant_claim: <claim> + allowed_tenants: {<value>: <tenant>}
        provision: auto                               # never | known (default) | auto
```

- **Redirect URI.** Register exactly `<LOOMCYCLE_PUBLIC_URL>/v1/_auth/complete/<gate>` at the provider. `LOOMCYCLE_PUBLIC_URL` is required.
- **Presets.** `google` (issuer fixed, `allowed_domains` required: the `hd` claim, never the e-mail's domain; or `allow_any_account: true`, see below), `entra` (`allowed_tids`: one GUID uses that tenant's issuer; several use the `organizations` endpoint and each token's own issuer), `cognito` (`issuer: https://cognito-idp.<region>.amazonaws.com/<pool>`; `token_use` must be `id`), `okta`, `keycloak`, `identity-center`, `auth0` (each needs `issuer`), `generic` (`issuer`, optional `discovery_url`). Other keys: `scopes` (default `openid email profile`), `token_auth: basic|post`, `allowed_return_to` (absolute URLs a login may return to, matched exactly; a `/ui` path is always allowed), `trusted`.
- **Personal Google accounts (`allow_any_account`).** A personal `@gmail.com` account has no `hd` claim, so `allowed_domains` never admits it. `allow_any_account: true` (preset `google` only, never together with `allowed_domains`) admits every Google account with a verified e-mail. Because anyone in the world can then reach the gate, it loads only when a stranger's first sign-in can at most wait for approval: `provision: known`, or `provision: auto` with new users `pending` (`identity_map.new_user.status: pending`, or the same in `auth.lifecycle.new_user`). Google through any other preset (an `issuer` or `discovery_url` on `accounts.google.com`) is refused, so the `google` preset's rule cannot be bypassed.

  ```yaml
  google:
    kind: oidc
    preset: google
    client_id: 1234.apps.googleusercontent.com
    client_secret_env: LOOMCYCLE_GATE_GOOGLE_SECRET
    allow_any_account: true
    trusted: true                                   # needed for new_user.access_mode: tenant
    identity_map:
      tenant: acme
      provision: auto
      new_user: { access_mode: tenant, status: pending }
  ```
- **Checks.** Code flow with PKCE S256 only; `state` bound to a ten-minute `__Host-lc_login` cookie (`lc_login` over plain HTTP) and a single-use server row; `nonce`; `iss`/`aud`/`azp`; `exp` and `iat` within 5 minutes; asymmetric signature algorithms only; the key by `kid`, refetched on rotation at most once a minute. Starting a login is throttled to 30 per client source per 10 minutes.
- **Identity map.** The subject is `<gate>:<value of the subject claim>`, and the subject claim is `sub` unless `identity_map.subject` names another. That claim must be one the provider never gives to another person: `sub` on every gate, also `oid` on the `entra` preset and `arn` on an `awsiam` gate. Any other claim (`email`, `preferred_username`, an employee id) fails to load unless the identity map also says `subject_claim_immutable: true`, the operator's word that their provider never reassigns it; check that at your identity provider first, because whoever the provider puts in that claim signs in as the user an operator made for that value. A subject that is an address — the claim is `email` or `upn`, or the value holds `@` (a `preferred_username`, `mail` or custom claim set to an address) — keys a sign-in only when the provider says that address is verified (`email_verified: true` on the assertion's own e-mail, the same address); otherwise the sign-in is refused, audited `auth_login_failed` with the reason `subject_unverified`, and nothing is linked. A declared claim holding a plain username (`alice`) signs in on the declaration alone. On Entra, key on `oid`, since Entra tokens do not say an address is verified. On a Cloudflare Access header gate the address is treated as verified because Access vouches for it, so key on `email` only when every identity provider configured in Access verifies addresses; otherwise key on `sub`. The OAuth gate's subject is always `sub` and the SCIM gate's is the SCIM id: neither takes the declaration. An identity lands in the configured tenant or, with `tenant_claim`, in the tenant `allowed_tenants` maps its claim to; anything else is refused, never the shared tenant. `provision: known` admits only users an operator created (subject `<gate>:<value>`); `auto` creates them at `auth.lifecycle.new_user` (the floor, which may not be tenant reach). A gate's `identity_map.new_user` may go beyond the floor (tenant reach, more groups, `active` over a `pending` floor) and its `groups` block may sync groups only with `trusted: true`.
- **Group sync.** `identity_map.groups: {claim: groups, provision: true, map: {hr-admins: admins}}` adds and removes the user's memberships, at every login, in the groups whose `external_id` is `<gate>:<provider name>` only; local groups and other gates' groups are never touched. Audited `auth_groups_synced`.
- **A budget for each new user.** `new_user.budget: { soft_limit: 500000, hard_limit: 1000000 }` (tokens per calendar month, UTC; set either tier or both) is written as the user-scope token limit (the `PUT /v1/_limits` row with `scope: user`; see [Strict token budgets](#strict-token-budgets)) of every user the gate creates, so a gate that admits strangers (an open chat bot, `allow_any_account`) does not make uncapped users. It is written only when the user is made: a limit an operator set for that subject first is kept, an existing user gets none, and `PUT /v1/_limits` changes it afterwards. Set in `auth.lifecycle.new_user` it is every new user's default — written for the users an identity gate (OIDC, external, SCIM, AWS IAM) creates, a password gate creates at invite redemption, and an operator creates with `POST /v1/_users` (a create that conflicts with an existing user writes none); a gate's `identity_map.new_user.budget` replaces it for that gate's users, and on a gate that is not `trusted` it may only be tighter: a tier the deployment sets cannot be left off or raised, so a gate that tightens only `hard_limit` under a deployment budget that also sets `soft_limit` is refused until it states `soft_limit` too. The limit reaches the replica that made the user at once and the others within a minute, as a `PUT /v1/_limits` does.
- **Approval queue.** `new_user.status: pending` (recommended for strict deployments) lets a new person sign in to an "awaiting approval" page and nothing else, until an operator approves them in the Users console (`POST /v1/_users/{subject}/approve`).
- **Linking.** A user links another gate's account from the account page, within `auth.session.reauth_window` of signing in, through a fresh provider sign-in; never inferred from an e-mail. Only a password or identity-gate session may link (not a pasted-token session). `DELETE /v1/_users/{subject}/identities/{gate}` unlinks.
- **Issued tokens.** Tokens a gate issues for non-browser clients are tagged `issued_by_gate`, live at most `new_user.token_ttl` (and `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS`), and cannot be rotated.

### Password gate — `kind: password` (RFC FA P2)

**Why a password gate, and why loomcycle never takes the password over its API.** A website that runs its own sign-up (loomcycle.cloud) and a tenant that adds its own people both need accounts that are not pasted tokens. loomcycle keeps those passwords itself, to the current standard, but the person always types theirs into **loomcycle's own pages** — the login form, an invitation page, a reset page. A website or an operator only ever handles **links**: loomcycle issues them, the caller delivers them (loomcycle sends no mail), and no management route accepts a password.

```yaml
auth:
  trusted_proxies: [127.0.0.1]      # see "The client address behind a proxy" below
  gates:
    local:
      kind: password
      label: "Sign in"
      require_mfa: true             # default: true in strict mode, false in token mode
      trusted: false                # true: an operator's invite may grant access_mode tenant and groups
      invites: { default_ttl: 168h, max_ttl: 720h }   # max at most 30 days
      resets: { ttl: 1h }                              # at most 24h
      allowed_return_to: ["https://www.example.com/welcome"]
      password: { denylist_file: /etc/loomcycle/denylist.txt, max_failures: 10, lockout_minutes: 15 }
      new_user: { access_mode: isolated, groups: [everyone, new-users], status: active }   # the provisioning floor (these are the defaults)
      manager_may_recover_owners: false
      manager_groups: []            # groups the website may give a user (RFC HT, below)
```

A password gate needs **`LOOMCYCLE_SECRET_KEY`** (the password pepper and the key that seals authenticator secrets derive from it) and **`LOOMCYCLE_PUBLIC_URL`** (invite and reset links are built from it); without either the config fails to load, so `loomcycle validate` reports it. A password gate is an interactive gate, so strict mode may list it alone.

- **Storage.** Argon2id (`m=19456, t=2, p=1`) in a PHC string whose digest is an HMAC under a pepper derived from `LOOMCYCLE_SECRET_KEY` and never stored, so a copy of the database verifies nothing. `LOOMCYCLE_SECRET_KEY_PREVIOUS` keeps verifying during a key rotation, and a password is re-hashed on its next sign-in. Authenticator secrets are sealed with the same key the credential store uses, bound to the user; recovery codes and every invite and reset code are kept only as hashes.
- **Policy** (NIST SP 800-63B-4): at least 15 characters when the password is the only factor, 8 with an authenticator; no composition rules, no expiry, paste allowed, Unicode-normalised. Refused: the built-in list of the 10,000 most common passwords (SecLists, MIT), the lines of `password.denylist_file` (one per line, `#` comments, compared case-insensitively), and the person's own login or e-mail.
- **Logins** are unique per gate across every tenant, compared after Unicode normalisation and case folding (`Alice@Example.com` and `alice@example.com` are one login), so the login form asks for no tenant. A user the gate creates gets the subject `<gate>:<random>`; the login is an attribute and can be renamed without moving the user's data.
- **Sign-in and throttling.** An unknown login, a wrong password, a locked account and a disabled user get the same `401 invalid_credentials`, after the same Argon2id work. Failures are counted per account (a short backoff from the fourth, then a lockout of `lockout_minutes` at `max_failures`, audited `auth_login_locked`), per client address, and per client address and login together (so a client guessing one account slows itself there first); invite and reset links are throttled per link too. The counters are in the store, so every replica sees them. An account with an authenticator is asked for its 6-digit code (or a recovery code) only after the password was right; a code is accepted once.
- **The client address behind a proxy.** Throttling (and the audit's source address) needs the real client, not the proxy every request arrives from. `auth.trusted_proxies` lists the proxies allowed to say who the client is, and `auth.client_ip_header` the header they say it in; without a header, the right-most `X-Forwarded-For` entry that is not a trusted proxy is used. A request from any other peer is taken at its own address, whatever headers it sends. The server warns at boot when a password gate runs with an `https` `LOOMCYCLE_PUBLIC_URL` and no `trusted_proxies`. Trust only the proxy's own fixed address: any other container that can reach loomcycle could otherwise forge the header (`cloud-deployment/` pins cloudflared on a dedicated `edge` network for this). An entry that trusts every address (`0.0.0.0/0`, `::/0`), or a set of entries that together cover all of IPv4 or all of IPv6 (`0.0.0.0/1` with `128.0.0.0/1`, a v4-mapped entry counted as IPv4), is refused at load, in `auth.trusted_proxies`, `auth.grpc_trusted_proxies` and a header gate's `trusted_proxy_cidrs` alike, and a range wider than a `/16` (IPv4) or a `/48` (IPv6) loads with a warning: every address in the list may name its own client address, which the sign-in throttles, the audit trail and access-control `source_cidr` rules all read.

  | Deployment | Set |
  |---|---|
  | Cloudflare Tunnel (`cloudflared` in its own container) | `auth.trusted_proxies: [<cloudflared's fixed address>/32]`, `auth.client_ip_header: CF-Connecting-IP` |
  | `tailscale serve` on the same machine | `auth.trusted_proxies: [127.0.0.1, "::1"]` (it sends `X-Forwarded-For`) |
  | Direct (browsers connect to loomcycle itself) | nothing |

  The gRPC listener has its own list, `auth.grpc_trusted_proxies` (empty by default): a call from a peer in it names its client in the `x-forwarded-for` metadata (the right-most entry that is not itself such a proxy); a call from any other peer is taken at the peer's address. `auth.trusted_proxies` is never consulted for gRPC, because an HTTP proxy that overwrites `X-Forwarded-For` passes gRPC metadata through untouched, so a client behind it could name any address. List a proxy in `auth.grpc_trusted_proxies` only if it is an L7 gRPC proxy that overwrites `x-forwarded-for` on every call. The client address is what an access-control `source_cidr` condition reads.
- **Authenticator (TOTP).** Enrolled on the invite page when `require_mfa` is set (optional otherwise), or later on `/ui/account`. Ten single-use recovery codes are shown once. `require_mfa` on a gate refuses a sign-in without one, and the authenticator cannot be removed there. Elsewhere removing it leaves the password as the only factor, so a password that was long enough only beside it (8–14 characters) must be replaced in the same request.
- **Lost the authenticator and the recovery codes.** A reset never clears the authenticator (the link alone must not get past the second factor). An account with a passkey confirms a reset link with the passkey (or a code from its authenticator); such an account is never offered a new authenticator on the link, and a link-holder's own TOTP enrolment is refused (`400 second_factor_exists`). When its passkey cannot be used on this server, the link fails closed (`403 second_factor_unavailable`). So the way back is two operator steps: `DELETE /v1/_authgate/{gate}/credentials/{subject}` removes the password, authenticator and recovery codes (the login stays reserved), then `POST /v1/_authgate/{gate}/resets` issues a link on which the person sets a new password and, where the gate requires one, enrols a new authenticator.
- **Approval for website sign-ups.** `new_user.status: pending` makes a user that a website's `auth:manage` invite creates start **pending**: it signs in with its password to the "awaiting approval" page and nothing else (`GET /v1/_me` reports `auth.status: pending`; every other request is refused) until a tenant operator or an admin approves it in the Users console (`POST /v1/_users/{subject}/approve`). Use it where anyone who passes the website's own sign-in may ask for an account, as loomcycle.cloud does. An operator's or an admin's own invite is the approval, and a tenant's bootstrap owner is the one who approves the rest, so those users start active; an attach invite never changes an existing user's status. A disabled user is still refused at the password, like a wrong one.
- **Sessions.** A password sign-in ends in the same Web UI session as a pasted token, bound to the stored password: a reset, a password change or a removed password ends every session made from the old one. **A credential change ends every other way in too**: a reset (`POST /v1/_auth/reset`) ends all of the person's sign-ins — app sign-ins (refresh-token families and the access tokens issued through them), delegated tokens including device-login (`loomcycle login`) tokens, and every Web UI session, a passkey or identity-gate one included — and the browser that reset gets a new session. A self-service change (`POST /v1/_auth/password`, or `DELETE /v1/_auth/totp` with a new password) ends the same set and keeps only the browser that made it signed in, with a new session. An operator's `DELETE /v1/_authgate/{gate}/credentials/{subject}` and `DELETE /v1/_users/{subject}` end them as a disable does. Connected apps then sign in again. Removing a passkey (`DELETE /v1/_auth/passkeys/{id}`) or the authenticator app (`DELETE /v1/_auth/totp`) ends the person's app sign-ins and delegated tokens; removing a passkey also ends the Web UI sessions signed in with that passkey at once, and other Web UI sessions follow their binding, so the browser that removed it stays signed in unless it signed in with that passkey. A code exchange or device-code redemption that the change overtakes re-checks its approving session once its sign-in is written and ends it; a code exchange also refuses a code approved by a passkey session whose passkey is gone or flagged. **A reset removes the passkeys added since the password was last set** — someone who knew that password could have added one through the passkey step-up — and keeps those from before the last password change (a login that re-hashes the password does not move that time; an account that never had a password keeps every passkey). It also keeps the passkey that answered the reset's own second-factor check, however new: whoever completes the reset holds it and the link, and on a gate that requires a second factor it may be the account's only one (audited as `auth_passkey_kept`, reason `used_for_reset`). A reset answered by an authenticator app, or by no factor, removes by the rule alone. The reset answer names both: `removed_passkeys` (name, added) and `passkeys` (the kept ones: name, added, last used, and `used_for_reset: true` on the one that confirmed the reset), and the reset page shows them; each removal is audited as `auth_passkey_removed` with the reason `password_reset`. A passkey registration (`POST /v1/_auth/passkeys/register/finish`) whose step-up passed before the password was set again is refused with `409 credentials_changed` and its passkey removed. Upgrading: after a password reset, passkeys registered since the previous password change are removed and must be registered again. Operator and tenant-operator tokens and config principals of the same subject are not ended by any of these. The session carries the user's own reach — the scopes its `access_mode` grants a delegated token, and its access-control set — never more, with one exception: a tenant's **bootstrapped owner** (below) holds a user binding to the built-in `builtin:tenant-operator` list, and its session is its tenant's operator (`substrate:tenant`, confined to that tenant). The binding is listed in the Access console; retiring it takes the operator plane away on the owner's next request. Only the bootstrap writes it: member invites, attach invites and recoveries never do.

**Links.** An invite or reset link is `https://<LOOMCYCLE_PUBLIC_URL>/ui/invite#lci_…` or `/ui/reset#lcr_…`. The code is in the fragment, so it reaches no server log or `Referer`; the page sends it in a POST body and drops it from the address bar. A code is single-use, expires, and is stored only as its SHA-256.

**Management API** (`/v1/_authgate/{gate}/…`; `{gate}` must be a password gate). None of these takes a password; a body field the route does not know is refused.

| Route | Does |
|---|---|
| `POST invites {tenant?, subject?, access_mode?, groups?, login?, email?, ttl?, return_to?, app?}` | A single-use invite → `{invite_id, url, expires_at}`. With `subject`, attaches a password to that existing user (no login or password at the gate yet; its access mode and groups are kept and never raised); when that user already has a passkey or an authenticator, redeeming the invite needs it, as a reset does. `login` fixes the login; `email` suggests one. |
| `GET invites`, `DELETE invites/{id}` | List (never a code); revoke a live one. |
| `POST resets {tenant?, subject, app?}` | A one-time reset link for a user with a login at the gate; a newer one supersedes it. Completing it ends the user's sessions and retires its delegated tokens; an account with an authenticator must also give a code from it, and an account with a passkey confirms with the passkey. |
| `DELETE credentials/{subject}` | Removes the password, authenticator, recovery codes and passkeys; the login stays reserved, so a reset restores it. |
| `PATCH logins/{subject} {login}` | Renames the login. |
| `GET identities?subject=` | The user's logins at every gate, and whether it has a password and an authenticator. |
| `GET tenant-status?tenant=` | `has_users`, `bootstrapped` (ever had a user) and `bootstrap_invite_live` — what a website needs for an owner bootstrap. |
| `GET users/{subject}/groups`, `PUT`/`DELETE users/{subject}/groups/{group}` | The user's memberships among the gate's `manager_groups`; add or remove one. See [Groups a website may give](#groups-a-website-may-give--manager_groups-rfc-ht). |

**Who may call.** A `substrate:tenant` operator for its own tenant (`tenant` defaults to it; another is `403 tenant_mismatch`); an admin for any tenant; and an **`auth:manage`** token — a website's user-management credential, minted alone (`scopes: ["auth:manage"]`), which reaches only these routes and the `/v1/_users` list, create, update and delete, in any tenant it names with `tenant` / `?tenant=` (it must name one), and nothing else: no runs, no data, no whoami, no token minting, no groups or ACLs (beyond the gate's `manager_groups`), no gRPC.

**The floor.** What a user the gate provisions gets unasked is `new_user` (default `isolated` in `[everyone, new-users]`). On a gate that is not `trusted`, an invite may grant no more, besides the gate's `manager_groups`. A user is **above the floor** when its access mode is higher, it is in any other group (stored or config-declared, directly or through nesting; a gate's `manager_groups` excepted), an access-control binding applies to it other than tenant-wide ones and those on the floor groups, or it holds a token with a scope the floor does not grant; a store error counts as above. What an `auth:manage` token may do:

| Action | Floor user | Above the floor | Above, with `manager_may_recover_owners: true` |
|---|---|---|---|
| Invite a new user | at the floor (any gate, `trusted` or not) | — | — |
| Owner bootstrap (`access_mode: tenant` invite or `POST /v1/_users`) | only for a tenant that never had a users row and has no live owner invite; operator tokens in the tenant do not count, so a tenant created by the old cloud mint path gets its owner exactly once. The owner is bound to `builtin:tenant-operator` in the same transaction (audited `auth_owner_bound`), which puts it above the floor | — | — |
| Attach a password (invite with `subject`) | yes | refused | yes, if the user has no login or password at the gate yet (audited `auth_recovery`) |
| Reset link | yes | refused | yes (audited `auth_recovery`) |
| Delete, disable, re-enable, change `access_mode`, remove the password, rename the login | yes (`access_mode` never raised) | refused | refused |
| Add to or remove from a manager group | yes | refused | refused |
| Change `display_name` | yes | yes | yes |

Refusals are `403 target_beyond_floor`, audited `auth_manage_refused`. A link an `auth:manage` token issued is checked against the floor **again when it is used**, and any write that raises the user's authority (a group membership, a binding on it or its token, `access_mode: tenant`, a new token) revokes it at once. **`manager_may_recover_owners` makes the website's credential able to take over any owner's account** — the website then owns the accounts, which is loomcycle.cloud's trust model; keep it `false` everywhere else. Deleting every user of a tenant does not re-open its bootstrap: a tenant that ever had a user stays marked, and the marker travels in snapshots.

**Person-facing routes** (loomcycle's own pages call them; each is same-origin with `X-Loomcycle-UI: 1`): `POST /v1/_auth/complete/{gate}` (sign in: `login`, `password`, `otp`), `POST /v1/_auth/invite/info` and `POST /v1/_auth/invite`, `POST /v1/_auth/reset/info` and `POST /v1/_auth/reset`, and on a password session `GET /v1/_auth/account`, `POST /v1/_auth/password`, `POST /v1/_auth/totp/begin`, `POST /v1/_auth/totp/confirm`, `DELETE /v1/_auth/totp` — each change re-asks the current password (and code). The pages are `/ui/login`, `/ui/invite`, `/ui/reset` and `/ui/account`.

**Audit** (with `LOOMCYCLE_AUDIT_LOG_PATH`): `auth_invite_created`, `auth_invite_revoked`, `auth_invite_redeemed`, `auth_reset_issued`, `auth_password_set`, `auth_credential_removed`, `auth_login_renamed`, `auth_totp_enrolled`, `auth_totp_removed`, `auth_login_locked`, `auth_manage_refused`, `auth_manage_recovery`, `auth_owner_bound`, `auth_manage_group_added`, `auth_manage_group_removed`, besides the sign-in events above — with the gate, tenant, subject and caller, never a code, link or password. Dead invites and resets are deleted a week after they stop working; idle throttle counters hourly.

#### Invite and reset links for an app — `app`

`POST invites` and `POST resets` take an optional **`app`**: the id of an app client (`auth.clients` or a ClientDef) that serves the link's tenant. The link then names it in its query — `/ui/invite?app=<id>#lci_…`, `/ui/reset?app=<id>#lcr_…`, the code still in the fragment — and the page shows that app's name, and for a config client with `branding` its logo and accent (see **Branding** under App sign-in). An unknown id and a client of another tenant are the same `400 invalid_app`. Nothing is stored: the page reads `app` from its own address and sends it with `POST /v1/_auth/invite/info` or `/v1/_auth/reset/info`, which answer the app's public `app` block (`label`, `logo_url`, `accent`) when the client serves the link's tenant, and nothing otherwise — never a refusal, so an edited link only loses its branding. Where the person lands after an invite is still `return_to`; a reset has no `return_to` and lands on the Web UI. The TypeScript client sends it as `CreateInviteBody.app` and `createPasswordReset(gate, subject, { app })`.

#### Groups a website may give — `manager_groups` (RFC HT)

A password gate may list groups its `auth:manage` credential (a website) may add a user to and remove one from, so the website can keep a loomcycle group in step with a role of its own:

```yaml
auth:
  gates:
    staff:
      kind: password
      trusted: true                 # access_mode tenant in new_user needs it
      new_user: { access_mode: tenant, groups: [everyone, new-users] }
      manager_groups: [kb-editors]
acls:
  kb-closed:
    rules:
      - { effect: deny, actions: [read, write, delete], resources: ["document:tenant:/kb/closed/**"] }
acl_bindings:
  - { acl: kb-closed, tenant_wide: true, tenant: acme, except_groups: [kb-editors] }
```

Every member of `acme` is denied `/kb/closed/**` except those in `kb-editors`, and the website moves people in and out of `kb-editors` with its manager token. (`kb-editors` itself must be a stored group of the tenant, made with `POST /v1/_groups`: a manager never creates a group, and a group declared only in yaml `groups:` is not found by these routes.) [One subtree for one group: a worked example](RESTRICTED-SUBTREE.md) walks through the whole setup, the lock on the list included.

| Route (`/v1/_authgate/{gate}/…`, `?tenant=`) | Does |
|---|---|
| `GET users/{subject}/groups` | The user's memberships among the gate's `manager_groups` → `{tenant_id, subject, gate, groups}`; no other group. |
| `PUT users/{subject}/groups/{group}` | Adds the user → `{…, group, member: true, changed}`. Idempotent. |
| `DELETE users/{subject}/groups/{group}` | Removes the user → `{…, member: false, changed}`. Idempotent. |

- **Who.** The gate's `auth:manage` token, a tenant operator in its own tenant, an admin. For every caller the group must be one of **this** gate's `manager_groups` (`403 beyond_floor`), exist in the store (`404 group_not_found`) and be inert (below); the user must exist (`404 user_not_found`) and not be erased (`409 user_erased`). An `auth:manage` caller acts only on a user at the gate's floor (`403 target_beyond_floor`). The user need not have a login at this gate: any user of the tenant at the gate's floor will do, whichever gate provisioned it. The manager token reaches nothing more: `/v1/_groups` stays closed to it.
- **A manager group must be inert.** No binding names it (other than in an `except_groups` entry), it is in no group and holds none, and it has no `external_id`. Its only effect is then through an exemption, which only lifts a deny an operator made liftable. A yaml group or binding that breaks this fails the load (`manager_group_not_inert`); a grant of a group that is not inert — through these routes, an invite, or an invite's redemption — is refused (`409 manager_group_not_inert`); and while a group is listed, binding a list to it, nesting it either way or giving it an `external_id` is refused on every transport (`409 group_is_manager_group`), and an identity provider's group sync does not create a group of its name. A stored violation (one written before the group was listed) is logged at boot and refused at every grant.
- **Not asked as a join.** Adding a member to a group an exemption names ordinarily asks `retire def:acl/<list>` of the caller; these routes do not: the gate's `manager_groups` is the operator's authorization.
- **The floor tolerates it.** Being in a manager group does not put a user above the floor, so the website keeps managing a user it gave the group to, and can take the group away. On the gate's routes (these, invites, resets) the gate's own `manager_groups` count; on the gate-less `/v1/_users` routes (disable, delete, change access mode), every password gate's. A binding on a manager group, or a group it nests in, still counts. `/v1/_users` judges the deployment's floor (`auth.lifecycle.new_user`, `isolated` by default), not the gate's: a user with `access_mode: tenant`, as the gate above provisions, is beyond the website there whether or not it holds a manager group (`403 target_beyond_floor`), and an operator disables or deletes such a user.
- **Invites.** `POST invites` may name the gate's manager groups beside the floor's groups. Any other group in a website's invite is `403 beyond_floor`, on a `trusted` gate too (`trusted` lifts the floor for an operator's invite only). A website's invite is checked again when it is redeemed: a group no longer listed, or no longer inert, refuses the redemption as the floor re-check does (the invite is revoked, the link reads as invalid, audited `auth_manage_refused`).
- **What it gives the website.** Whoever holds the manager token can invite an account it controls into a manager group and read what the group is exempt for — that is what assigning the role means. It is bounded by the groups an operator listed and the denies an operator made liftable for them; `new_user.status: pending` puts an operator's approval between a website's invite and a working account.
- **Audit:** `auth_manage_group_added` and `auth_manage_group_removed` (gate, tenant, subject, the group in `target_name`, and the caller with its token suffix), recorded before the change; a no-op writes none.
- At most 16 names, each a valid group name; only on `kind: password`.
- The TypeScript client has `listGateUserGroups`, `addGateUserGroup` and `removeGateUserGroup`.

### OAuth gate — `kind: oauth` (RFC FA P5)

**Why a separate kind, not OIDC.** GitHub, GitLab and Gitea sign people in with OAuth 2.0 but issue no signed ID token, so there is nothing to verify the way the OIDC gate does. The OAuth gate runs the same redirect login (code + PKCE, a `state` bound to the browser's login cookie, `GET /v1/_auth/login/{gate}` → the provider → `GET /v1/_auth/complete/{gate}`), then asks the provider's API who the person is. Everything after that — `identity_map`, provisioning, group sync, the Web UI session — is the OIDC gate's, unchanged.

```yaml
auth:
  gates:
    gh:
      kind: oauth
      preset: github                  # github | gitlab | gitea | generic
      label: "Sign in with GitHub"
      client_id: Iv1.0123abcd
      client_secret_env: LOOMCYCLE_GATE_GH_SECRET   # an env var NAME; a literal is refused
      # base_url: https://ghe.example # GitHub Enterprise / self-hosted GitLab; required for gitea
      allowed_orgs: [acme]            # only these orgs (and their teams, as acme/<team>) become groups
      require_org: true               # refuse a person in none of them
      trusted: true                   # needed for identity_map.groups
      identity_map: { tenant: acme, provision: auto, groups: { provision: true } }
    sso:
      kind: oauth
      preset: generic
      client_id: loomcycle
      client_secret_env: LOOMCYCLE_GATE_SSO_SECRET
      auth_url: https://sso.example/authorize
      token_url: https://sso.example/token
      userinfo_url: https://sso.example/userinfo
      claims: { subject: sub, email: email, email_verified: email_verified, name: name, groups: roles }
      allowed_orgs: [staff]           # generic: the group values admitted
      identity_map: { tenant: acme, provision: known }
```

- **The subject** is `<gate>:<the provider's numeric user id>` — never the login name, which its owner can rename and someone else can then take. An `identity_map` may use only `sub`, a verified e-mail's domain and the gate's own groups; one that names `login`, `name` or `username` fails to load.
- **E-mail** is recorded only when the provider says it is verified: on GitHub the primary *and* verified address from `/user/emails` (the public profile address is ignored); on GitLab the primary address only when `/api/v4/user/emails` lists it with its own `confirmed_at` (the account's `confirmed_at` is not enough); for `generic` only a JSON `true` in the `email_verified` claim. And only when `trust_email` is on: its default is on for github.com and gitlab.com and **off** for a self-managed instance (`base_url`) and for `generic`, whose address confirmation loomcycle cannot see. An `identity_map` that picks the tenant from the e-mail domain (`tenant_claim: email_domain`) is only as safe as the provider's confirmation: use it only with a provider that enforces it.
- **Who may sign in.** On public github.com or gitlab.com anyone has an account, so a `github` or `gitlab` gate without `base_url` refuses to load unless it sets `allowed_orgs` with `require_org: true`, or says `allow_any_account: true` to admit any account there on purpose (as the OIDC `google` preset requires `allowed_domains`). A self-managed instance (`base_url`) controls its own accounts and is not held to this.
- **Groups.** An organisation, team or group becomes a loomcycle group only when `allowed_orgs` lists it (GitHub/Gitea: the org and `org/team`; GitLab: a group path under a listed top-level group; generic: the listed values of `claims.groups`). With no `allowed_orgs` the gate asserts no groups and does not even read memberships. Syncing them into loomcycle groups needs `trusted: true` and `identity_map.groups`, as on the OIDC gate. GitLab asks for `read_api` only when `allowed_orgs` is set.
- **Needs** `LOOMCYCLE_PUBLIC_URL` (the redirect URI is `<public URL>/v1/_auth/complete/<gate>` — register exactly that with the provider) and an `identity_map`. `base_url`, `auth_url`, `token_url` and `userinfo_url` must be `https` (http only on loopback). `scopes` replaces the preset's; `token_auth: basic | post` picks how the client authenticates at the token endpoint.
- **Account linking** through an OAuth gate is refused: an OAuth provider cannot prove that the person signed in afresh, which linking requires. Link through an OIDC or password gate.

### External gate — `kind: external` (RFC FA P4)

**Why.** A chat bridge, a website or a broker in front of an identity provider loomcycle has never heard of already knows who it is talking to. As an external gate it says so in a JWT signed with its own key, and loomcycle does the rest: it checks the signature, provisions the user by the gate's `identity_map`, and issues the token. The gate holds no loomcycle token, so a stolen bridge cannot act as an operator. It can only assert people inside its own `identity_map`.

```yaml
auth:
  gates:
    telegram:
      kind: external
      public_key: { kty: OKP, crv: Ed25519, x: "<the gate key's public x>" }   # or P-256 (ES256)
      # hmac_secret_env: LOOMCYCLE_GATE_TG_SECRET   # instead of public_key, for a co-located gate
      issued_token: { ttl: 12h, agents: [chat], overrides: [interactive], rate: { per_minute: 6, burst: 10 }, max_active: 2 }   # required
      # for voice messages through the bridge (RFC GA), add to issued_token: surfaces: [speech, transcription]
      identity_map: { tenant: acme, provision: auto }
      # on_removed: { unbind_after: 72h }           # this gate's removal policy, over auth.lifecycle.on_removed
    hr:
      kind: external
      public_key: { kty: EC, crv: P-256, x: "…", y: "…" }
      callback_url: https://hr-sso.example/loomcycle/login   # a browser login starts here
      allowed_return_to: [https://app.example/welcome]
      issued_token: unrestricted   # written out: its users' tokens get their whole member reach
      identity_map: { tenant: acme, provision: known }
```

- **Routes.** None takes a bearer: the gate's signature is the authentication. Each verifies under that gate's key only, checks `aud` (`LOOMCYCLE_PUBLIC_URL`, required), a lifetime of at most five minutes, the route's purpose (`lc_use`) and a single-use `jti` shared by every replica. Failures are throttled per client source and refused with one opaque error, and audited; a request the gate's key signed still goes through from a throttled source.
  - `POST /v1/_auth/assert {gate, assertion}` — the person's issued token, held to `issued_token` (an assertion can only narrow it). This is what a bridge does per person.
  - `POST /v1/_auth/revoke {gate, request}` — the person is gone; they are removed by the removal policy below. A gate can revoke only users linked to it. With `on_revoke: unlink` on the gate, a revoke means the gate is gone rather than the person (a bot uninstalled): a user who also holds an identity at another gate loses only this gate's link — its identity, the tokens it issued and the user's memberships of its own groups — audited as `auth_identity_unlinked` with the reason `revoked`, and stays active; a later assertion from the gate links them again. A password or a passkey does not keep a user this way (one could be enrolled from a session the gate itself signed in), so such a user is removed. The default, `on_revoke: remove`, removes every revoked user.
  - `POST /v1/_auth/sync {gate, request}` — bulk provisioning and group sync. With `complete: true`, from a gate whose `identity_map` says `authoritative_for_users`, the users it omits are removed — or, on a gate with `on_revoke: unlink`, unlinked as a revoke does (counted in `removed` and against `max_sync_removals` alike). A complete sync of nobody is refused, and so is one that would remove more than `max_sync_removals` (a count, `25`, or a share of the gate's linked users, `20%`; default 10%, never fewer than 5): `409 sync_removal_limit`, and nothing changes. One sync lists at most 10,000 users, so a gate with more cannot send a complete sync yet.
  - With `callback_url`: `GET /v1/_auth/login/{gate}` sends the browser to the gate with a one-time `login_state`, and the gate sends it back to `/v1/_auth/complete/{gate}` with the assertion. The state is bound to the browser that began the login.
  - `GET /v1/_authgate` (admin) lists the gates with each key's fingerprint, never the key; `?probe=1` also reads each gate's `/.well-known/loomcycle-authgate`.
- **What a gate may not say.** The tenant and the reach come from the `identity_map`, not the assertion. Only a gate marked `trusted: true` may assert an `access_mode` or groups, and only its own `<gate>:` groups. The sign-in method it reports is not taken: its sessions and tokens show `amr: [ext]`, so a gate can never stand in for a second factor. Its `auth_time` is never later than when it signed.
- **Keys.** `public_key` is an Ed25519 or P-256 public JWK. `hmac_secret_env` names a `LOOMCYCLE_*` env var holding an HS256 secret (at least 32 bytes); a literal or a `$cred:` reference is refused. A key is its gate's alone: two gates with the same key (one public key, or one secret under one env var or two) fail the load, since the gate's name is only a claim the key holder writes, and so does an `hmac_secret_env` that also holds a principal's `token_env` or a gate's `client_secret_env`. A gate is registered in config only: its key is a trust anchor, and one an API call could add is one a stolen admin token could add too.
- **The ceiling is required.** `issued_token` is the most any token the gate gets issued may do, and whoever holds the gate's key can ask for exactly that much, for any of its users. It bounds the tokens the gate issues, not a browser sign-in: on a gate with `callback_url`, the key holder can sign any of the gate's users in to the Web UI, and that session has the user's whole member reach (from which the person can start an app sign-in or a device login). Treat the key of a gate with `callback_url` as able to act as any of its users; only a gate without `callback_url` (a bridge) is held to `issued_token` alone. A gate without it fails the load, and so does one that names neither `agents` nor `overrides` (a `ttl` or `rate` alone limits no reach). `issued_token: unrestricted` loads: the tokens then carry their user's whole member reach (every agent the user's access control allows, every per-run override), now a choice written in the config rather than what a missing key means. To keep a lifetime, a rate or `max_active` with it, write the mapping form, `issued_token: { unrestricted: true, ttl: 12h, rate: { per_minute: 6, burst: 10 } }`; `unrestricted` with `agents`, `overrides` or `surfaces` is refused (an unrestricted token is not confined to agents, so it already reaches the speech routes). Before RFC FZ an omitted `issued_token` meant exactly that, so a config that relied on it must now say `unrestricted` or name a ceiling.
- **Issued tokens** stop the moment their user is not `active` (disabled, revoked, pending), or their gate is taken out of the config, checked on every request on every replica. `issued_token.ttl` is at most 30 days; `max_active` (0–100) caps a user's live tokens, retiring the oldest. `issued_token.surfaces` (`speech`, `transcription`, `inbox_put`, only beside `agents`) is the most a token from this gate may be granted of the off-run surfaces ([Granting the speech routes](#granting-the-speech-routes)): `inbox_put` lets a chat bridge put the files a person sends into that person's run: an assertion's `token.surfaces` is narrowed to it, and with `agents` set and no `surfaces`, an issued token gets none.
- **Removal.** A revoke, an authoritative sync, or (with `auth.lifecycle.dormant_after`) no sign-in through any gate for that long starts a removal in three stages that never skip:

  ```yaml
  auth:
    lifecycle:
      on_removed: { disable: at_once, unbind_after: 7d, erase_after: never, reactivate: operator }
      dormant_after: never     # or e.g. 90d; at least 24h
  ```

  **Disable** at once: sessions end, app sign-ins end, issued tokens retire, the user's live runs in the tenant are cancelled (`owner removed: user disabled`), nothing is deleted. **Unbind** after `unbind_after`: gate-managed group memberships and the user's own ACL bindings go, and the login identities stay, so a returning person is recognised. **Erase** after `erase_after` (at least 24h): the subject erasure, by default never (an operator runs it), and only with an audit sink (the store-backed stream, on whenever a gate is configured, or `LOOMCYCLE_AUDIT_LOG_PATH`). The due times are fixed when the removal starts. An operator who sets the user `active` again re-enables them at the new-user defaults, not their old groups, and restarts none of their cancelled runs — and a user that was awaiting approval when it was removed comes back pending, never active. That re-enable is refused (`409 removal_in_progress`) while a stage runs, after an erasure, or when the removal changed while it was being re-enabled (a revoke landing meanwhile stands). A stage is claimed in one database write that re-checks the user is still disabled, so nothing is unbound or erased under a user who is active again. Disabling a pending user (its rejection) runs as a removal that remembers it is pending, so a later re-enable brings it back pending. **A locked list holds through a removal.** A list that only denies (no allow rule) and whose retiring is denied — by any rule bound tenant-wide, or by a rule naming that exact list bound to the user or a group it is in — is kept by the unbind (audited `auth_unbind_kept_locked`) and defers the erase: the stage is re-checked on each hourly sweep and every deferral is audited (`erase_deferred_locked`, naming the lists). So a locked list postpones an `on_removed` erase for as long as it is bound, and only an admin lifts it, by retiring the lock or erasing the subject with `POST /v1/_erasure`. An allow list is never kept.
- **A bridge as a gate.** `@loomcycle/bridge-core` 0.3 and later can run a bridge this way: its README lists the `BRIDGE_GATE*` settings. A person is the loomcycle user `<gate>:<platform id>`.
- **Keeping a bridge's existing users.** A bridge that ran with a loomcycle token made its users as `<platform>-<id>` (`telegram-42`, a group chat `telegram-conv-<hash>`). Set `identity_map.legacy_subject_prefix: telegram-` on its gate and a person's first login links that user instead of making `telegram:42`, so their runs, memory and documents stay theirs; the link is audited as `auth_identity_linked` with the reason `legacy subject`. The legacy subject is the prefix plus the platform id with `:` read as `-`. It links only a user in the gate's tenant that has no way to sign in of its own (no password, no passkey and no identity at any gate), so a person's own account is never taken; such a user gets a new `<gate>:<id>` user instead. The prefix ends in `-` and holds no `:`, and only an external gate takes it. Add the gate with the prefix before switching the bridge to it: a login without the prefix makes a new user, and the old one is not linked afterwards. Once everyone has signed in through the gate, the prefix can go: the links stay.
- **One user across two gates (`same_subject_as`).** When a bridge and a sign-in gate key the same person on the same identifier — the Teams bridge asserts the Entra object id, and an Entra OIDC gate with `identity_map.subject: oid` keys its users on it too — set `identity_map.same_subject_as: <that gate>` on the external gate. A first login for `<value>` then links to the user `<that gate>:<value>` instead of making `<gate>:<value>`, so one person keeps one history, memory, runs list and set of groups across both; the link is audited as `auth_identity_linked` with the reason `same subject`, and after it the gate's identity answers directly.

  ```yaml
  auth:
    gates:
      entra:
        kind: oidc
        preset: entra
        allowed_tids: [<one Entra tenant id>]
        identity_map: { tenant: acme, subject: oid, provision: known }
      teams:
        kind: external
        trusted: true
        public_key: { ... }
        issued_token: { ... }
        identity_map:
          tenant: acme
          provision: known          # "has been let in through Entra"
          same_subject_as: entra    # "<oid>" signs in as entra:<oid>
      on_revoke: unlink             # an uninstall ends the Teams link, not the person's Web UI access
  ```

  It links only a user that signed in through the named gate (holds an identity there): a user an operator made under that name and never signed in is not linked, and the login goes on as without the key. A disabled user is refused and stays disabled (no `<gate>:<value>` user is made to get round it), and an erased one is not linked. A user already linked to this gate under another value is refused. The issued token is still held to this gate's `issued_token`, and group sync from this gate still touches only its own `<gate>:` groups. Only an external gate takes the key, and the configuration does not load unless: the gate is `trusted: true`; the named gate exists, has an identity map, does not itself use `same_subject_as`, and maps the same single `tenant`; the named gate keys on a claim other than `sub` (a `sub` can differ per application, as on Entra — use `subject: oid`); and an OIDC named gate admits exactly one issuer (one Entra tenant in `allowed_tids`), since an object id is unique only within one directory. The bridge must be fenced to that same directory. Values compare exactly: Entra issues `oid` lower-case and the Teams bridge lower-cases the object id it asserts. `same_subject_as` may sit beside `legacy_subject_prefix`; it is tried first. It acts only on a first login: a person this gate already linked (an existing `teams:<oid>` user) keeps signing in as that user. To move them, unlink the gate's identity (`DELETE /v1/_users/{subject}/identities/{gate}`); their next login links to the named gate's user. The old user's history is not merged into it.

### Header and AWS IAM gates — `kind: header`, `kind: awsiam` (RFC FA P3)

**Why a signed assertion, never an identity header.** A proxy in front of loomcycle (Cloudflare Access, an AWS ALB, Traefik/nginx forward-auth, oauth2-proxy) has often already signed the person in. Trusting a plain `X-Forwarded-User` from it is how the 2026 ForwardAuth header-smuggling CVEs happened: the proxy strips `X-Forwarded-User`, the client sends `X_Forwarded_User`, and a backend that merges the two believes the client. So a header gate believes only a **signed** assertion, only from the proxy's own addresses, and strips every alias of its header (any spelling that differs only in case, `-`, `_`, `.` or other punctuation) from every request before any handler runs.

```yaml
auth:
  gates:
    cloudflare:
      kind: header
      preset: cloudflare-access          # Cf-Access-Jwt-Assertion, RS256, the team's JWKS
      team_domain: acme.cloudflareaccess.com
      audience: 9f3c…                    # the Access application's AUD tag
      trusted_proxy_cidrs: [172.18.0.0/16]   # the cloudflared container's network
      identity_map: { tenant: acme, provision: known }
    alb:
      kind: header
      preset: aws-alb                    # x-amzn-oidc-data, ES256, key per kid from AWS
      alb_arn: arn:aws:elasticloadbalancing:eu-west-1:123456789012:loadbalancer/app/web/50dc6c495c0c9188
      issuer: https://login.acme.com     # optional: the IdP the ALB is configured with
      client_id: loomcycle-web           # optional: the ALB's OIDC client id
      trusted_proxy_cidrs: [10.0.0.0/20] # the ALB's subnets
      identity_map: { tenant: acme, provision: auto }
    proxy:
      kind: header
      preset: forward-auth-hmac
      secret_env: LOOMCYCLE_GATE_PROXY_SECRET   # the operator's environment only
      trusted_proxy_cidrs: [127.0.0.1]
      identity_map: { tenant: acme, provision: auto }
    ci:
      kind: awsiam
      server_id: loomcycle.acme.internal        # default: LOOMCYCLE_PUBLIC_URL's host
      allowed_arns: ["arn:aws:iam::123456789012:role/ci-*"]
      sts_regions: [eu-west-1]                  # regional STS hosts accepted besides sts.amazonaws.com
      identity_map: { tenant: acme, subject: arn, provision: auto }
```

- **Every key is required where it guards something.** `trusted_proxy_cidrs` is required for every header preset (a header from any other peer is refused, and `0.0.0.0/0` is refused at load). `aws-alb` needs `alb_arn`: the regional key endpoint serves keys for **every** ALB in the region, so a valid signature from an ALB in someone else's account verifies unless its `signer` is checked (the "ALBeast" bypass). `awsiam` needs `allowed_arns` with a literal 12-digit account in each pattern, because STS answers for every AWS account in the world (`*` may appear only after the account). Both kinds need an `identity_map`: the gate says who someone is, never which tenant they belong to. An unknown preset, a key of another preset, and a literal secret are load errors (`loomcycle validate` reports them), and so are two header gates of one preset with different `trusted_proxy_cidrs`: they read the same headers, and a header one gate does not trust from a peer is removed before the other gate sees it.
- **forward-auth-hmac**, the format your proxy implements: on each request it sets `X-Loomcycle-Identity` to a JSON object (`sub` required; `email`, `email_verified`, `name`, `groups`, `tenant` optional) and `X-Loomcycle-Identity-Signature: t=<unix seconds>,n=<nonce>,v1=<hex>`, where `v1` is HMAC-SHA256 under the shared secret of `"loomcycle-identity-v1\n" + t + "\n" + n + "\n" + <the identity header, byte for byte>`, `n` is 16–128 random `[A-Za-z0-9_-]` characters, new per request, and `t` within five minutes of the server's clock. A nonce is accepted once. The secret is at least 32 bytes; `secret_env` must be a `LOOMCYCLE_*` (or allowlisted) name that is not one of loomcycle's own secrets. It is never a literal in the file and never a stored credential (`$cred:`): a secret that verifies identities must be the operator's, since a tenant able to set it could forge any identity the gate maps into that tenant.
- **How a browser signs in.** The login page shows "Continue as signed in by *label*" (the label defaults to "Cloudflare Access", "your AWS load balancer", or the gate's name). The button's same-origin `POST /v1/_auth/complete/<gate>` carries the proxy's assertion; a verified one is mapped through `identity_map` (provisioned per `provision`, with the `auth.lifecycle` defaults and group sync for a `trusted` gate) and becomes a session. The page never signs in by itself when it opens. **The session stays bound to the proxy:** every request it authenticates must carry a valid assertion of the same gate that maps to the same tenant and subject, or the session ends. Signing out of Cloudflare Access ends the loomcycle session on the next request, and a copied cookie does nothing without the person's edge session. When the gate itself cannot check an assertion (the JWKS or the ALB key endpoint unreachable, the replay record down) the request is refused but the session is kept, and a sign-in answers `503 gate_unavailable`: an outage does not sign everyone out. Cloudflare Access issues a token only after its identity provider (or its one-time PIN) authenticated the person, so the gate treats the token's e-mail as verified; with `tenant_claim: email_domain`, put an identity provider behind Access that verifies addresses.
- **How a machine gets a token (`kind: awsiam`).** The workload SigV4-signs an `sts:GetCallerIdentity` request (with `X-Loomcycle-AWS-Server-ID: <server_id>` among the signed headers) and posts it, unsent, to `POST /v1/_auth/assert` as `{"gate": "ci", "iam_http_request_method": "POST", "iam_request_url": b64, "iam_request_headers": b64(JSON), "iam_request_body": b64}` — Vault's AWS login field names, so its client helpers produce the body. loomcycle sends it only to `sts.amazonaws.com` or an `sts_regions` host (never to the URL the client names), accepts each signature once on every replica, and maps the answered ARN (an assumed role as its role ARN) through `allowed_arns` and `identity_map`. The answer is an issued token: the user's access_mode scopes, tagged with the gate, living at most an hour (GetCallerIdentity does not say when the caller's credentials expire, so it takes an assumed-role session's default), and never beyond `identity_map.new_user.token_ttl` or `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS`. A refusal is the external gates' opaque `401 invalid_assertion`, whatever the reason, so the route does not say which gates are AWS IAM gates; refused attempts are throttled per client address (`429 throttled`) in the same count as the external gates' refusals. A throttled address is still verified, because workloads share egress addresses (a NAT gateway), and one failing must not lock the others out; it may hold only two STS checks at a time on each replica. A signed request whose signed headers include a hop-by-hop or encoding header (`Accept-Encoding`, `Connection`, `Transfer-Encoding`, …) is refused before STS is asked. If the replay record cannot be written, the login answers `503 gate_unavailable` and is not counted. STS puts no authorization in front of GetCallerIdentity, so MFA cannot be required here: this gate is for machines, and it never appears on the login page.
- **Restart, not reload.** Like the password gate, the edge gates are built at boot; a reload that adds one leaves it refusing until a restart.
- **`loomcycle doctor`** asks each endpoint an edge gate reaches at sign-in time (a `cloudflare-access` team's JWKS, which must answer 200; the ALB region's key host; STS, globally and in each `sts_regions` region) and warns about one it cannot reach.

### Passkeys — second factor and `kind: passkey` (RFC FA P6)

**Why passkeys, and why loomcycle keeps only public keys.** A passkey (a WebAuthn credential) is a key pair the person's device or security key holds; the private key never leaves it, and it signs only for this site's origin, so it cannot be phished onto a look-alike page. loomcycle stores the credential id and the **public** key (plus the authenticator's model, a signature counter and flags): a full read of the table signs nobody in. Every cryptographic check — attestation and assertion parsing, the COSE key, challenge, origin, RP ID, user verification and signature — is done by [go-webauthn](https://github.com/go-webauthn/webauthn) (BSD-3-Clause).

```yaml
auth:
  gates:
    local: { kind: password }             # passkeys are a second factor here
    keys:  { kind: passkey, label: "Sign in with a passkey" }   # password-less sign-in
```

- **The relying party is `LOOMCYCLE_PUBLIC_URL`.** Its host is the RP ID and its origin the only accepted origin; it must be `https://` with a domain name (`http://localhost` for development). A `kind: passkey` gate without a usable public URL fails the load; a password gate without one simply offers no passkeys. Changing the public URL's host orphans every passkey registered under the old one.
- **Registering.** From `/ui/account`, a person signed in through a password, identity or passkey gate adds a passkey (discoverable, with user verification — a PIN or biometrics). Never from a pasted token's session: a narrow token must not be able to mint a sign-in with the user's full reach. Adding or removing one is a step-up in the same request: a password account confirms its current password and the second factor a sign-in would ask for; a passkey-only account confirms with one of its passkeys; an identity-provider account must have signed in within `auth.session.reauth_window`. At most ten passkeys per account; the last way into an account, and the last second factor of a password a gate requires one for, cannot be removed. Neither can a password account's last usable passkey while flagged ones remain and it has no authenticator app (`409 flagged_passkeys_remain`): flagged passkeys still require a second factor at the password sign-in, so remove them, or add an authenticator, first. A way in is a password or an identity at a gate the login page offers — a SCIM, device or non-interactive gate's identity signs nobody in and does not count — and two removals at once cannot take the last usable passkey between them.
- **As a second factor.** At a password gate, an account with a passkey answers a right password with `401 second_factor_required` and a passkey offer; the login page prompts for the passkey. `require_mfa` is met by a passkey. An account that has a passkey **never signs in on its password alone**: if the server cannot use passkeys now (the public URL changed, or every passkey was refused) and the account has no authenticator app, the login is refused (`403 second_factor_unavailable`).
- **Password-less (`kind: passkey`).** The login page's button asks the browser for any passkey this site has; the challenge is bound to the browser that asked, single-use and five minutes long, and user verification is required. The session is bound to the passkey: removing it ends the session. The gate takes only a `label`, there is at most one, and it does not count as a strict deployment's interactive gate (a passkey is registered from another gate's session).
- **Cloned authenticators.** A signature counter that does not move forward refuses the sign-in and flags the passkey for good (`auth_passkey_flagged`); the person removes it.
- **Operators.** `DELETE /v1/_authgate/{gate}/credentials/{subject}` (a lost phone or key) removes the passkeys with the password and TOTP. Deleting a user removes its passkeys. Passkeys do not travel in snapshots.
- **Audit.** `auth_passkey_registered`, `auth_passkey_removed`, `auth_passkey_flagged`, and `auth_login_failed` with the reason; never a key or a challenge.

### SCIM 2.0 provisioning — `kind: scim` (RFC FA P6)

**Why SCIM goes through a gate.** An identity provider (Okta, Entra ID, OneLogin, JumpCloud) pushes who joins, moves and leaves. loomcycle treats that push exactly as an external gate's sync: the same identity map decides the user, the floor and the groups, and the same removal policy handles a leaver. SCIM never hard-deletes anyone.

```yaml
auth:
  gates:
    okta:
      kind: scim
      trusted: true                     # may assert accessMode and sync groups
      identity_map:
        tenant: acme                    # optional: serve only this tenant
        groups: { provision: true, map: { sales-emea: sales } }
        new_user: { access_mode: tenant, groups: [staff] }
        authoritative_for_users: true   # DELETE / active:false remove users
      max_sync_removals: "10%"          # removals per rolling 24 hours (default 10%, at least 5)
      max_sync_creates: 1000            # creates per rolling 24 hours (default 1000)
      on_removed: { unbind_after: 168h }
```

- **The credential.** Mint a token holding `scim:provision` **alone** for the tenant (`OperatorTokenDef create … scopes: [scim:provision]`) and give the provider `https://<public URL>/scim/v2` with it as the bearer. It reaches `/scim/v2/*` and nothing else, gRPC refuses it, and it acts in its own token's tenant only; no other token reaches `/scim/v2`. The routes ask their own ACL questions (`read|manage principal:scim:users`, `principal:scim:groups`), which the token's `builtin:scim-provisioner` baseline allows. At most one `kind: scim` gate; it is never offered as a sign-in and cannot be named in `auth.tenant_policies`.
- **Users.** `POST /Users` provisions `<gate>:<SCIM id>` (the server's id; never a userName, e-mail or externalId, which a provider can rename) at the identity map's `new_user` floor. `identity_map.provision` is always `auto`; `tenant_claim`, `subject`, `subject_claim_immutable` and `legacy_subject_prefix` do not apply. A user created `pending` (an approval queue) reads `active: false` and stays pending whatever SCIM sends — approval is an operator's. The loomcycle extension's `accessMode` needs `trusted: true`; on an untrusted gate it is refused (403), not ignored.
- **Leavers.** `DELETE /Users/{id}` and `active: false` need `authoritative_for_users`, and run the removal policy: the user is disabled at once (sessions end, delegated tokens retire) and kept, unbound after `unbind_after`, erased only per `erase_after`. At most `max_sync_removals` removals per gate and tenant in 24 hours — counted and recorded in one database transaction, so concurrent requests cannot pass it (`429` beyond). A percentage is of the gate's users in the tenant who existed, and were not disabled, when the 24 hours began: users the provider creates inside the window never raise its own ceiling, and its removals there do not shrink it (a count needs no base). A request whose status change is refused (403, 429) writes none of its other attributes. `active: true` re-enables only a user SCIM itself disabled, back to the status it had then, at the new-user floor; an operator's or another gate's disable stands (403). Re-enables count against the same ceiling per 24 hours (`429` beyond), and a user re-enabled inside the window is left out of the percentage base. While the removal runs a stage (the sweeper unbinding or erasing), or once the user was erased, a re-enable is `409`. An operator's removal takes SCIM's over, and an operator's plain disable (`PATCH /v1/_users/{subject}` with `status: disabled`) takes the user from SCIM in the same database write.
- **Joiners.** At most `max_sync_creates` users per gate and tenant in 24 hours (`429` beyond; default 1000 — raise it for a larger directory's first import), counted and recorded in one database transaction.
- **Groups.** Need `identity_map.groups` on a trusted gate (otherwise group writes are 403). A SCIM group's members are synced, added and removed, into the loomcycle group whose external id is `<gate>:<displayName as a slug>` ("Sales EMEA" is `sales-emea`, the key for `groups.map`), created when `groups.provision`. A local group and another gate's groups are never touched, and deleting a SCIM group leaves the loomcycle group (its bindings are yours) and re-syncs the former members. One request names at most 10,000 member references across all of its operations.
- **Supported:** Users and Groups CRUD and PATCH, `eq` filters on `userName`, `externalId` and `displayName`, `startIndex`/`count` paging (at most 100), `excludedAttributes=members`, ServiceProviderConfig, ResourceTypes, Schemas. Not supported: bulk, sort, ETags, password changes.

### Strict mode: personal tokens only from a gate — `auth.strict.user_tokens` (RFC FA §4)

```yaml
auth:
  mode: strict
  strict:
    user_tokens: gate_only     # any (default) | gate_only
```

In strict mode a hand-minted **per-user** token (a minted token, frozen or inherit, no gate issued, with no operator-plane scope, whose subject is a registered user) is never a Web UI sign-in. With `user_tokens: gate_only` it is refused on every transport too (HTTP, gRPC, A2A, MCP), checked on each request, and `POST /v1/_users/{subject}/tokens` refuses to mint (`403 user_tokens_gate_only`): a person's API token comes only from a gate — `loomcycle login` (device login), an app sign-in, an external or AWS IAM gate. Operator and tenant tokens, service tokens (a subject that is no user), `auth:manage`, `scim:provision`, declared principals and `LOOMCYCLE_AUTH_TOKEN` are machine credentials and unaffected. A user created later for a service token's subject makes that token per-user. `gate_only` outside strict mode fails the load.

### Guests — a user of another tenant works in yours: `auth.guests` (RFC IP)

```yaml
auth:
  guests:
    sources: [engineers]   # home tenants guests may come from; empty (the default) turns guests off
    max_ttl: 0             # cap on a membership's life, e.g. 30d or 720h; 0 = no cap
```

A **guest** is a user of one tenant (the home tenant) whom an operator of another tenant (the admitting tenant) admits to work there. It is an ordinary user of the admitting tenant with the subject `guest:<home tenant>:<home subject>`: that tenant's access-control lists, groups, token budgets, usage report and audit stream apply to it, and nothing of the home tenant does. A guest reaches the admitting tenant only, and never holds more than a member's scopes: an operator or `auth:manage` token made for a guest's subject is refused.

With `sources` empty every route below answers `404`, and nothing else changes.

| Route | What it does |
|---|---|
| `GET /v1/_users/guests` | `{"guests": [...]}`, the tenant's memberships that were not ended. `live: false` marks one that has lapsed and is not ended yet. |
| `POST /v1/_users/guests` | Admits. Body: `home_tenant`, `home_subject`, `access_mode` (`tenant` or `isolated`) and, all optional, `groups`, `expires_at` (RFC 3339), `note` (one line, at most 500 characters). `201` with the guest. |
| `PATCH /v1/_users/guests/{subject}` | Changes `groups` (the whole list), `expires_at` (`null` removes it) or `note`; an absent field stays. |
| `DELETE /v1/_users/guests/{subject}` | Ends the membership. `204`, also when repeated: a repeat ends whatever a failed call left. |

```bash
curl -X POST "$LOOMCYCLE_BASE_URL/v1/_users/guests" \
  -H "Authorization: Bearer $OPERATOR_TOKEN" -H 'Content-Type: application/json' \
  -d '{"home_tenant":"engineers","home_subject":"alice","access_mode":"tenant","groups":["deployers"],"expires_at":"2027-03-01T00:00:00Z","note":"March release"}'
```

- **From the Web UI and the TypeScript client.** The Users page marks guests, shows where each comes from and until when, and admits, changes and removes them; its **+ Guest** button is there only while guests are on. `@loomcycle/client` has `listGuests`, `admitGuest`, `updateGuest` and `removeGuest`, and `listMyTenants` for an app's tenant picker.
- **What an agent is told.** A guest's run reads `identity.guest` (`home_tenant`, `home_subject`, `expires_at`) in `Context op=self`; the `Identity` tool shows the same for a person the caller may read.
- **Who may call.** A `substrate:tenant` operator for its own tenant, or an admin for any (`?tenant=`). Not a member, a guest or an `auth:manage` token. Setting `groups` asks the same access-control questions as the group member routes.
- **What an admission checks.** The home tenant is in `sources` (`403 guest_source_not_allowed`) and the home user exists, is active and is not itself a guest (one answer for all three, `404 home_user_not_found`). A user who is already a guest is `409 guest_exists`; a local user that holds the guest's subject is `409 user_exists`. While guests are on, `POST /v1/_users` refuses a subject that starts with `guest:`; a user made under such a name earlier stays an ordinary local user.
- **What listing a source means.** Every tenant's operator may then admit any active user of that tenant, without asking its operator, and by doing so learns that the user exists and their display name. List only tenants whose people you are ready to show to the others.
- **`access_mode` is a real choice.** `isolated` keeps the guest to its own documents, memory and runs, so it cannot see the tenant's work. `tenant` lets it work with the tenant's data as a member does; narrow that with a list bound to the tenant or to a group the guest is in.
- **Entering.** The person signs in at home as always; an app then asks for the admitting tenant with `tenant=<id>` on the authorize request and gets the guest's tokens there (see **Entering another tenant as a guest** under App sign-in). An operator can also give the guest a token with `POST /v1/_users/{subject}/tokens`. A guest has no login of its own in the admitting tenant.
- **In the built-in Web UI** a person with at least one membership gets a tenant list in the top bar (`GET /v1/_me/tenants`); picking one loads the UI there, as the guest, with no second sign-in, and picking their own goes back. It is `POST /v1/_me/tenant` `{"tenant_id": "<id>"}` (their own tenant, or an empty id, goes home), for a Web UI session only; `403 guest_entry_refused` is the one answer for a tenant that is unknown or did not admit the person, and for a gate its policy does not take.
  - The choice is a cookie of that browser, bound to the session. The home session, the membership and the gate policy are checked on every request, so ending any of them stops the guest at once. Such a request is `403 guest_access_ended` and is never served from the home tenant instead; the page says so and offers the way back.
  - All tabs share the choice. A tab still showing another tenant is refused (`409 tenant_switched`) and asks for a reload.
  - The account itself (password, passkeys, linked sign-ins, approving a device) is managed at home: `403 home_tenant_required` elsewhere. An app's authorize request without `tenant=` signs in the home user whichever tenant the browser is in.
- **Expiry.** The membership stops at `expires_at` on every replica, with no sweep needed. `max_ttl` is counted from the admission: with no `expires_at` the membership gets the cap, and a later one is `400 expires_at_beyond_max_ttl`. Changing `max_ttl` affects new admissions and changes only.
- **How it ends.** By the delete, the expiry, a disable or delete of the guest's own user, or a disable, delete or erasure of the home user. Tokens and app sign-ins stop at once; live runs are cancelled (`owner removed: guest membership ended`). Runs of an expired guest are cancelled by the hourly lifecycle sweep; new ones are refused from the instant it expires. The user row stays, disabled. To bring the person back, admit them again: the same user returns with the groups you name, and its old tokens do not. Enabling the user with `PATCH /v1/_users/{subject}` is `409 guest_membership_ended`, and re-enabling a home user restores none of its memberships.
- **Taking a tenant out of `sources` suspends its guests:** their tokens are refused while it is missing and work again when it is back. End a membership to make it final.
- **Audit.** `guest_admitted`, `guest_changed`, `guest_removed` and `guest_expired` in the admitting tenant's stream, with the actor and `guest_home_tenant`, `guest_home_subject`, `guest_note`, `guest_expires_at`. The first two are refused when they cannot be recorded. `guest_entered` is one token issued to a guest's app sign-in (a code exchanged, a refresh), with the app and the home gate, or one entry from the Web UI (`auth_reason: web_ui`, no app); it is written to the admitting tenant's stream and to the home tenant's, and `guest_tenant` names the tenant entered. It never carries a token.
- **A snapshot does not carry memberships.** After a restore a guest's user is an ordinary row with no membership, no expiry and no token. Delete the row (`DELETE /v1/_users/{subject}`), then admit the person again.

### App sign-in — `auth.clients` and ClientDef (RFC FL)

**Why loomcycle signs its apps in, and not each app.** An app such as loomboard (web, Chrome extension, desktop) should not ask a person to paste a token, nor carry its own copy of every gate and its secrets. loomcycle is an **OAuth 2.0 authorization server for its own registered apps**: the app sends the person to loomcycle's sign-in page, which offers exactly the gates configured above, and gets back a short-lived token for that same user in that same tenant. The app never sees a password, a provider secret or the gate configuration, and every call it makes is authorized as the user is anywhere else (`access_mode`, groups, ACL bindings, `pending`/`disabled`). For a client registered `oidc: true` it is also an OpenID Connect provider (see **OpenID Connect clients** below), and it has no consent screen: only clients the operator registered exist.

```yaml
auth:
  clients:
    loomboard:
      kind: public                      # no secret; PKCE S256 is mandatory (or confidential, below)
      label: loomboard                  # what the sign-in page shows
      redirect_uris:
        - https://board.example.com/auth/callback       # web: exact match
        - https://<extension-id>.chromiumapp.org/        # Chrome extension
        - http://127.0.0.1/callback                       # desktop: loopback, any port, exact path
        - loomboard://auth/callback                       # desktop: private-use scheme
      allowed_origins: [https://board.example.com]      # CORS on /v1/_oauth/token and /revoke only
      access_token_ttl: 1h              # 1m–24h
      refresh: { idle: 7d, absolute: 30d }   # Go durations or whole days; absolute ≤ 365d
      restrictions: {}                  # narrows every token of this client (agents, overrides, rate, retention)
      allowed_gates: [entra, people]    # optional: only these gates sign people in to this app (absent = every gate)
      guest_tenants: false              # true: the app may enter a tenant its person is a guest of (below)
```

**The `loomboard` preset.** `LOOMCYCLE_PRESETS=…,loomboard` declares the `loomboard` client with the addresses that are the same on every install: the desktop app's loopback callback `http://127.0.0.1/auth/callback` (any port) and its private-use scheme `com.loomboard.app:/auth/callback`, plus the origins a Tauri webview stamps on its token calls (`tauri://localhost` on macOS/Linux, `http://tauri.localhost` on Windows). The two addresses that differ per install are yours to add:

- **the web app** — the exact callback of the origin you serve it from (`https://board.example.com/auth/callback`; the host must answer that path with the app's `index.html`), and that origin in `allowed_origins`. A dev server or the standalone `loomboard` CLI on `127.0.0.1` needs no redirect entry — the preset's loopback callback matches any port — only its origin, e.g. `http://127.0.0.1:5173` (Vite) or `http://127.0.0.1:4173` (CLI), in `allowed_origins`: the proxy forwards the page's `Origin` to the token endpoint. Open it at `127.0.0.1`, not `localhost`: plain `http` redirects are accepted only to a loopback IP literal;
- **the Chrome extension** — `https://<extension-id>.chromiumapp.org/` (what `chrome.identity.getRedirectURL()` returns; the extension shows it on its sign-in screen) and `chrome-extension://<extension-id>` in `allowed_origins`. The ID depends on how the extension was installed (a store install and an unpacked one differ), which is why the preset cannot ship it.

Add them in your own config with `!append` — a plain list in a later layer **replaces** the preset's:

```yaml
auth:
  clients:
    loomboard:
      redirect_uris: !append
        - https://board.example.com/auth/callback
        - https://<extension-id>.chromiumapp.org/
      allowed_origins: !append
        - https://board.example.com
        - chrome-extension://<extension-id>
```

Sign-in also needs `LOOMCYCLE_PUBLIC_URL` (the issuer; metadata is a 404 without it, and loomboard then offers only the pasted-token path) and an interactive gate in `auth.gates`. loomboard signs in only when the issuer is on the origin of the Base URL the person entered, with no override: it sends the code exchange to the Base URL, so a server naming another server's issuer would receive that server's code. People enter `LOOMCYCLE_PUBLIC_URL` itself as the Base URL. The desktop app also opens only an `https` issuer, or `http` to the same machine.

**Redirect URIs** are `https` with a host; `http` only to the loopback literals `127.0.0.1` or `[::1]` (any port at sign-in, path exact — a desktop app listens where the OS lets it); or a private-use scheme that names the app (`loomboard://…`, `com.example.app:/…`). Never `http` to another host, a fragment, a wildcard, userinfo, or a browser scheme (`javascript:`, `data:`, …). They are matched **exactly**. A redirect URI decides where a person's sign-in code goes: list only addresses the app really owns.

**The flow** (authorization code with PKCE; RFC 6749, 7636, 8252, 9700):

1. The app opens `GET /v1/_oauth/authorize?response_type=code&client_id=…&redirect_uri=…&code_challenge=<S256>&code_challenge_method=S256&state=…`. An unknown client or an unregistered `redirect_uri` ends on loomcycle's own error page — it never redirects there.
2. With no session in this browser, loomcycle sends the person to `/ui/login?oauth=<the request>`; the page names the app and where the sign-in goes, offers the configured gates, and returns to the authorize step once they are signed in. A browser already signed in to the Web UI goes straight through (single sign-on).
   **A gate hint skips the login page.** `&gate=<name>` on the authorize request names an `oidc` or `oauth` gate: when no session is visible on the request, loomcycle starts that gate's login itself and the person sees only the identity provider and the app. The gate's callback (`/v1/_auth/complete/<name>`) signs the person in to the Web UI as any gate login does and then issues the app's code, with the same checks as step 3. The app's request (client, registered `redirect_uri`, PKCE challenge, `state`) waits in the server-side login state, bound to the browser that started the sign-in, and the client is resolved again at the callback: one retired or no longer registering the `redirect_uri` meanwhile gets no redirect at all. A refusal after the provider returns goes back to the app as `redirect_uri?error=…&state=…&iss=…` — `access_denied` for a provider refusal, a refused identity, an unknown person under `provision: known` or a disabled user, `access_denied` with `error_description=pending` for a user awaiting approval, `temporarily_unavailable` for a provider or store fault — except a person of another tenant than a tenant client's, who stops on loomcycle's page as at authorize. A callback that cannot be tied to this browser (no state, an expired one, another browser's) ends on loomcycle's login page and is audited, as for any gate login. A hint naming an unknown gate, a gate of another kind (`password`, `passkey`, `token`, `external`) or a gate the client's `allowed_gates` does not list is ignored: the request continues to `/ui/login?oauth=` as without one. With a session visible on the request the hint is ignored too. Starting the gate is throttled per client address as `/v1/_auth/login/{gate}` is, on top of authorize's own throttle; a start that cannot go ahead (that throttle, a provider that cannot be reached) goes back to the app as `error=temporarily_unavailable`, while a server that may not start sessions over plain HTTP in strict mode answers on loomcycle's login page (`insecure_transport`), as for any gate login.
3. loomcycle redirects to `redirect_uri?code=…&state=…&iss=…`. The code is single-use, lives 60 s, and is bound to the client, the exact `redirect_uri`, the PKCE challenge, the user and the session. A `pending` user gets `error=access_denied&error_description=pending` and no code.
4. The app exchanges it: `POST /v1/_oauth/token` (form-encoded, nothing in the URL) with `grant_type=authorization_code, code, redirect_uri, client_id, code_verifier` → `{access_token, token_type: Bearer, expires_in, refresh_token}`, `Cache-Control: no-store`.
5. Every `/v1/*` call carries `Authorization: Bearer <access_token>`; `GET /v1/_me` reports `auth.app`, `auth.gate` and `auth.amr`.
6. `grant_type=refresh_token` rotates the refresh token. Presenting a used one again revokes the whole sign-in (every token it issued). A refresh is refused for a revoked or expired sign-in, a user who is no longer `active`, a client that was removed or retired, and a gate taken out of the config.
7. `POST /v1/_oauth/revoke` (RFC 7009) — a refresh token ends its sign-in, an access token is retired. Signing out of the Web UI does **not** end app sign-ins; a password reset or change does (see the password gate's **Sessions**).
8. **Disabling a user ends its app sign-ins for good.** An operator's `PATCH /v1/_users/{subject}` `status: disabled`, a removal-policy disable and a SCIM deprovision revoke every sign-in of the user and retire the access tokens issued through them, before the user's other tokens. Re-enabling the user restores none of them: the person signs in to each app again. A subject erasure deletes them.
9. **Listing and ending app sign-ins.** `GET /v1/_users/{subject}/app-sign-ins` lists the apps a user is signed in to — `family_id`, `client_id`, `client_name` (the app's label), `gate`, `created_at`, `last_used_at`, `expires_at` (the earlier of the idle and absolute expiry), never a token — and `DELETE /v1/_users/{subject}/app-sign-ins/{family_id}` ends one: the sign-in is revoked and the access tokens issued through it retire on every replica, recorded as `oauth_revoked`. They are the tenant operator's, like the other `/v1/_users/{subject}` routes (`substrate:tenant`, not a member's; an admin focuses a tenant with `?tenant=`), and ask `read` / `manage principal:user:<subject>`. `GET /v1/_me/app-sign-ins` and `DELETE /v1/_me/app-sign-ins/{family_id}` are the signed-in person's own: any credential that names a person lists and ends its own sign-ins, and only those. An app's own token (one an app sign-in issued) is refused by all four routes and their gRPC twins (`403 app_token_refused`), so one app cannot sign the person out of the others. Ending a sign-in that a fault left half-ended (revoked, its access tokens not yet retired) finishes the job on a retry. A family that is not a live sign-in of that user answers `404 app_sign_in_not_found`. The gRPC twins are `ListUserAppSignIns` / `EndUserAppSignIn` and `ListMyAppSignIns` / `EndMyAppSignIn`; the TypeScript client has `listUserAppSignIns` / `endUserAppSignIn` / `listMyAppSignIns` / `endMyAppSignIn`, the Python client `list_user_app_sign_ins` / `end_user_app_sign_in` / `list_my_app_sign_ins` / `end_my_app_sign_in`.

**Entering another tenant as a guest** (RFC IP). With `guest_tenants: true` on the client and at least one tenant in `auth.guests.sources`, the app may add `tenant=<id>` to the authorize request. When the signed-in person has a standing membership in that tenant, the code and every token are for their guest user there (`guest:<home tenant>:<home subject>`); it is a sign-in of its own beside the home one.

- **Refusals.** `error=access_denied&error_description=tenant` when the tenant does not exist, never admitted the person, or the membership is over: one answer for all. `error_description=gate` when the admitting tenant's gate policy does not take the gate the person used at home.
- **A client without `guest_tenants`** has the parameter ignored and signs the person in to their home tenant, so a crafted link cannot move an app that does not show which tenant it is in. The same holds while guests are off. The setting is for `auth.clients` only; a ClientDef that sets it is refused. Taking it away ends refreshes of the guest sign-ins the app has; an access token already issued runs out on its own `access_token_ttl`.
- **What the guest may do** is the membership's `access_mode`, whatever the person's mode at home. A home session narrower than its user (opened with a narrow pasted token) still caps the guest at the scopes it holds, and its restrictions carry over.
- **The membership is asked at the exchange, at every refresh and on every request.** Signing out of the Web UI voids a code not yet exchanged and leaves the app signed in, as for anyone. A password reset or change, a removed factor and a gate's unlink at home end the guest sign-ins made with that credential too; the membership stands and the person signs in again.
- **With `tenant=` a `gate=` hint is not used:** a person with no session gets the login page, which returns to the same request.
- **`GET /v1/_me/tenants`** is what an app builds its tenant picker from: `{"tenants": [{"tenant_id", "home", "subject", "groups", "expires_at"}]}`, the caller's home tenant first, then the tenants of their standing memberships. It answers any credential that names a person, for that person only; a guest's token reads only the tenant it is for, and a token of an app without `guest_tenants` only the home one. `404` while guests are off.

**Confidential clients** (RFC ID part C). A server-side app — a self-hosted forge, say — keeps a client secret on its server and authenticates with it at the token and revoke endpoints, `client_secret_basic` (HTTP Basic, both halves form-urlencoded, RFC 6749 §2.3.1) or `client_secret_post` (`client_secret` in the form). PKCE is optional for it and checked in full when sent; a `code_verifier` for a code that had no challenge is refused (`invalid_grant`), so PKCE cannot be stripped from the authorize request unnoticed. A wrong or missing secret answers `401 invalid_client` with `WWW-Authenticate: Basic` before the code is touched (a wrong secret never burns a code), audited `oauth_client_auth_failed` with the reason; a public client that sends a secret is refused the same way rather than ignored; sending both methods at once, or a form `client_id` naming another client than the Basic header, is `invalid_request`. The metadata lists `token_endpoint_auth_methods_supported: [none, client_secret_basic, client_secret_post]`, and the same for revocation.

```yaml
auth:
  clients:
    forge:
      kind: confidential
      label: Forge
      secret_env: LOOMCYCLE_FORGE_CLIENT_SECRET          # at least 32 characters; read at load, kept only as a hash
      previous_secret_env: LOOMCYCLE_FORGE_OLD_SECRET    # optional: the secret being replaced, accepted too
      redirect_uris: [https://forge.example.com/user/oauth2/loomcycle/callback]
```

A config client's secret comes from the environment, never the yaml: `secret_env` names the variable (`LOOMCYCLE_*` or an allowlisted name, never one of loomcycle's own infrastructure secrets), and the value is hashed at load and never interpolated into a definition. To rotate it, set the new secret in `secret_env` and the old one in `previous_secret_env`, restart, move the app over, then drop `previous_secret_env`. A ClientDef with `kind: confidential` gets a **generated** secret instead (256 bits, prefixed `lccs_`): the `create` answer carries it as `client_secret`, **once** — only its SHA-256 is stored, and `get`, `list` and the audit records never show it. `op: rotate_secret` (`name`, optional `overlap`: a Go duration or whole days, default `24h`, at most `30d`, `0s` ends the old secrets at once) returns a new `client_secret` and `previous_secret_expires_at`, the moment the secrets it replaced stop working; it is audited `client_def_secret_rotated`. An `update` that makes a client confidential returns a new secret the same way; one that makes it public ends its secrets, and so does `retire`. A ClientDef may not set `secret_env`. Every comparison is constant-time and checks every live secret. A snapshot never carries client secrets: the `client_secrets` table is never in an envelope, like the sign-ins themselves, and ClientDefs are not restored either, so a client registered again on the target gets a new secret (or `rotate_secret` makes one).

**`allowed_gates`** names the gates a person may sign in to this app through: a session from any other gate (the pasted-token box, say) gets `error=access_denied&error_description=gate` at authorize and no code (audited `oauth_refused` with reason `gate`), and an authorize gate hint is honoured only for a listed gate. Narrowing the list also refuses a code issued before the change at its exchange, and a refresh of a sign-in made through a gate no longer listed (`oauth_token_refused`, reason `gate`); access tokens already issued run out on their own `access_token_ttl`. The login page an app sign-in lands on (`/ui/login?oauth=…`) offers only the listed gates, and does not continue on its own with a Web UI session from another gate (which the authorize step would refuse): it says the app needs a different sign-in and shows the listed gates, and signing in through one of them continues to the app. Without `allowed_gates` the page offers every gate, as before. Absent means every gate; an empty list is refused, as is a name that is not a gate-name slug or a list longer than 32. A name that matches no gate in `auth.gates` (checked once the config layers are merged) is a load warning, not an error, so a list may name a gate another layer declares or one added later; a ClientDef's list is not checked against the gates.

**Branding (config clients only).** A config client may carry a `branding` block — a logo and one accent colour. loomcycle's own sign-in page for the app (`/ui/login?oauth=…`), and the invite and reset pages of a link that names the app (the password gate's `app`), then show the logo beside the app's `label` and use the accent on the primary button and the links. The loomcycle mark stays and nothing else about the pages changes: the person still types the password into loomcycle's page, and the pages post the same forms to the same routes.

```yaml
auth:
  clients:
    loomboard:
      label: Loomboard
      branding:
        logo_file: branding/loomboard.png   # PNG, JPEG, WebP or SVG, at most 256 KiB
        accent: "#1f6feb"                   # #rrggbb
```

- `logo_file` is read when the config loads and kept in memory: relative to the directory of the last config file of the stack (as `system_prompt_file` is), or absolute. A missing file, one over 256 KiB, or one that is not a PNG, JPEG or WebP (decided by its first bytes, not its name) or an SVG (an XML document whose root element is `<svg>`) fails the load, so `loomcycle validate` reports it. A config reload (`POST /v1/_config/reload`) re-reads the file even when the yaml did not change.
- The logo is served at `GET /v1/_oauth/clients/{id}/logo`, unauthenticated like the other `/v1/_oauth` routes, with its own `Content-Type`, `X-Content-Type-Options: nosniff`, a sandboxed `Content-Security-Policy` that runs no script (so an SVG opened on its own is inert), a content-hash `ETag` and `Cache-Control: public, max-age=300`. A client with no logo, a runtime client and an unknown id are the same 404. The pages load it only as an `<img>`; an SVG is never inlined.
- `accent` must be `#rrggbb`. The pages apply it only through a CSS custom property, and pick black or white button text by the colour's luminance, so the label reads in both themes.
- The login page's `/ui/login-config.json` carries `app.logo_url` and `app.accent` only for a valid `?oauth=` request, exactly as it carries the label.

**The token never exceeds the user**: it is an ordinary gate-issued user token (scopes from the user's `access_mode`, named `u-app-<client>`, tagged with the gate that signed the person in), capped by the signing-in session's own scopes and restrictions and by the client's `restrictions`. The tenant is the session's, never the request's. It stands only while its client does: removing a client from the config or retiring its ClientDef stops its tokens on their next use.

**OpenID Connect clients** (RFC ID part C). An app that signs people in to itself with OpenID Connect — a self-hosted forge, say — is registered with `oidc: true`, public or confidential:

```yaml
auth:
  clients:
    forge:
      kind: confidential
      secret_env: LOOMCYCLE_FORGE_CLIENT_SECRET
      redirect_uris: [https://forge.example.com/user/oauth2/loomcycle/callback]
      oidc: true
      oidc_groups: true                  # optional: the person's groups in the groups claim
      oidc_email_gates: [entra, google]  # optional: whose verified address may fill email (absent = every gate)
      oidc_fallback_email: true          # optional: else the git.author fallback address, email_verified false
```

- **It needs** `LOOMCYCLE_PUBLIC_URL` (the issuer) and `LOOMCYCLE_SECRET_KEY` (the signing keys are sealed with it). Without both, `GET /.well-known/openid-configuration` and the JWKS answer 404 `oidc_unavailable`, an OIDC client's authorize goes back to the app as `error=temporarily_unavailable`, and a ClientDef with `oidc: true` is refused.
- **Discovery** is at `GET /.well-known/openid-configuration`, the keys at `GET /v1/_oauth/jwks`, userinfo at `GET /v1/_oauth/userinfo`. Authorization code only (`response_type=code`), PKCE as for any client of its kind.
- **The authorize request must ask for `openid`** (else `error=invalid_scope`); `profile`, `email` and `offline_access` are honoured, other values ignored. A `nonce` (at most 512 printable ASCII characters) comes back in the id_token. A gate hint (`&gate=`) is not used for an OIDC request: the person goes through the login page, which keeps the scope and nonce. `prompt` and `max_age` are refused rather than ignored, so a relying party that asks for a fresh sign-in never gets an old session's code: `prompt=none` goes back as `error=login_required`, any other `prompt` value or a `max_age` as `error=invalid_request` (discovery lists `prompt_values_supported: []`, and `auth_time` is not a claim).
- **The token answer** carries an ES256 `id_token` (`iss`, `aud` = the client id, `sub`, `exp`, `iat`, `nonce`, `loomcycle_tenant`; `name` with `profile`; `email` and `email_verified` with `email`; `groups` for an `oidc_groups` client), the granted `scope`, and an `access_token` good **only** for userinfo — never a loomcycle API token, which an OIDC client does not get at all (an API token it held from before it was marked `oidc` stops working too). A refresh token comes only with `offline_access`, and each refresh returns a new id_token.
- **`sub`** is the tenant and the subject together, `<tenant>:<subject>`, each with every character outside `A-Z a-z 0-9 - . _ ~ @ +` percent-escaped (so `acme:google%3A100`). The same person has the same `sub` at every client, and one subject in two tenants is two people.
- **`email`** is only ever a verified address: the one most recently used to sign in among the person's verified sign-in identities of the gates `oidc_email_gates` lists (every gate when absent) — the same choice the Git tool makes for a commit author. With none, `email` is left out — unless the client sets `oidc_fallback_email: true`: then `email` is the fallback address commits name the person by (the `git.author` rule above: `domain` and `tenant_in_address`, applied whatever `git.author.mode` is) with `email_verified: false`, so the account a forge creates holds the address its commits are made under. A forge that links accounts on an unverified address does so by its own setting; leave it off there. Each login through an identity gate replaces the stored address and its verified flag with what the provider asserts then, so an address the provider dropped or stopped verifying is no longer asserted after the person's next login. An empty `oidc_email_gates` is refused, and `oidc_groups`/`oidc_email_gates`/`oidc_fallback_email` without `oidc: true` are refused.
- **Throttling**: userinfo counts only tokens that fail to verify, per client address (3,000 per 10 minutes), so junk tokens from a shared proxy cannot lock out the relying parties behind it; a verified token is then throttled per client and address as the token endpoint is.
- **Userinfo** answers the same claims as the id_token while the sign-in still stands: the access token's signature, issuer, audience and expiry are checked, then that the sign-in is not revoked, the client still exists, is still OIDC and serves the tenant, the gate is still allowed and the user active; otherwise `401` with `WWW-Authenticate: Bearer error="invalid_token"`. Revoking the access token (or the refresh token) at `/v1/_oauth/revoke` ends the sign-in.
- **A sign-in keeps its kind**: a code or a refresh token issued while the client was OIDC is refused once it is not (and the reverse), `invalid_grant`, audited `oauth_token_refused` with reason `client_kind`.
- **Signing keys** are generated by loomcycle, one deployment-wide P-256 key at a time, private half sealed in the store. A key signs for 30 days; its successor is published in the JWKS 24 hours before it starts signing, and the old key stays published 7 days after it stops, so a relying party that caches the JWKS (served with `max-age=300`) never meets an unknown `kid`. Replicas rotating at once mint one key between them. A key sealed under a `LOOMCYCLE_SECRET_KEY` the server no longer has is replaced at the next signature once it is an hour old, rather than at its next rotation. Signing keys are never carried in snapshots: a restored one would let the target sign tokens relying parties trust as the source's.

**Metadata** (RFC 8414) is published at `GET /.well-known/oauth-authorization-server` with `issuer` = `LOOMCYCLE_PUBLIC_URL` (404 until that is set). The endpoints are throttled per client and client address. Audit actions: `oauth_code_issued`, `oauth_token_issued`, `oauth_code_reuse`, `oauth_refresh_reuse`, `oauth_client_mismatch`, `oauth_revoked`, `oauth_refused`, `oauth_token_refused`. A replayed code or refresh token, or a refresh token presented by another client, ends its sign-in and is recorded once, on the first replay even when the sign-in had already ended for another reason; replaying the same stale token again is recorded as `oauth_code_reuse_repeat` or `oauth_refresh_reuse_repeat`, and an app revoking a sign-in that had already ended as `oauth_revoke_repeat` — queued observations.

**Runtime clients (ClientDef).** A client can also be registered at runtime, with the same fields under `client`, through `POST /v1/_clientdef` (`op`: `create`, `update`, `get`, `list`, `retire`, `verify`, `rotate_secret`; `GET /v1/_clientdef/names`), the MCP `clientdef` tool and the gRPC `ClientDef` RPC:

```json
{"op": "create", "name": "acme-board", "description": "Acme's board",
 "client": {"kind": "public", "redirect_uris": ["https://board.acme.example/cb"], "allowed_origins": ["https://board.acme.example"]}}
```

- **Who**: an admin for any tenant (`"tenant": "acme"`), or for every tenant (no `tenant`); a tenant operator (`substrate:tenant`) for its own tenant only, asked the ACL verb `author def:client/<name>`. A member cannot. Config clients are listed read-only and are never changed or retired through the API.
- **Whom**: a tenant's client signs in only that tenant's people. Anyone else — including a person already signed in to another tenant — is stopped on loomcycle's page and gets no code. Config and every-tenant clients serve every tenant; the token is always confined to the user's own tenant.
- **The name is the `client_id`**, which travels in every authorize link, so it belongs to one tenant across the deployment: another tenant's create of a taken name (even a retired one) is refused.
- **No branding**: a `branding` block is refused at create and update (`client.branding: …`). A tenant operator must not be able to make loomcycle's password page look like another organisation's, so a runtime client shows its label only.
- **After**: `update` writes a new version and voids the client's unused codes; `retire` also revokes every sign-in made through it and retires their access tokens at once, on every replica. Every create, change and retire is audited (`client_def_created|changed|retired`) with its author and redirect URIs.
- ClientDefs are not carried in snapshots: a restored one would send this deployment's sign-in codes to the source's apps.

### Declared principals — static `(tenant, user)` logins (RFC AO)

Beyond the legacy `LOOMCYCLE_AUTH_TOKEN` (one identity, subject `default`) and runtime-minted `OperatorTokenDef` tokens, you can **declare** stable service identities in the YAML:

```yaml
principals:
  marketing:                                   # informational handle (the map key)
    tenant: acme                               # authoritative tenant — required unless the principal is substrate:admin
    subject: marketing                         # authoritative user id (= scope_id for user-scoped tools)
    scopes: [runs:create, runs:read, substrate:tenant]
    token_env: LOOMCYCLE_TOKEN_MARKETING       # env var holding the SECRET (in .env.local)
  ops-admin:
    subject: ops
    scopes: [substrate:admin]                  # admin is EXPLICIT — declared principals aren't admin by default
    token_env: LOOMCYCLE_TOKEN_OPS
```

- **The yaml carries only `token_env` (a name), never the secret.** The bearer value lives in `.env.local` (e.g. `LOOMCYCLE_TOKEN_MARKETING=lct_…`). `token_env` must be `LOOMCYCLE_*`-prefixed (or an allowlisted third-party name) and may **not** name one of loomcycle's own infra secrets (the DSN / pepper / `LOOMCYCLE_AUTH_TOKEN` / upstream MCP token).
- **`tenant` / `subject` / `scopes`** become the resolved `Principal` — authoritative, server-side, never from the wire. `tenant` may be omitted only for a `substrate:admin` principal (whose empty tenant is the all-tenants view); any other principal without one is a config-load error, because list queries read an empty tenant as *every* tenant. `scopes` is validated against the closed catalog above; an empty/missing `scopes` authenticates but is gated out of everything.
- **A `subject` may not start with `_`.** That prefix is reserved for the runtime's own names (`_system`, `_admin`, `_operator`); such a principal fails config load.
- **Declaring a principal turns authentication on.** With at least one entry in `principals:`, the server is not in open mode even with no `LOOMCYCLE_AUTH_TOKEN` and no minted admin token: a request without a valid bearer gets `401` (HTTP, gRPC, A2A), `GET /v1/_me` reports the caller's own principal (no `open_mode`), and the server boots on `0.0.0.0`. An **inert** principal counts too: it authenticates nobody, but the declaration says a bearer is required, so a missing env var never opens the server. A config reload that would drop the last principal is refused unless the new config sets `LOOMCYCLE_AUTH_TOKEN`; a minted admin token does not count, because it can be retired right after (from another replica, say) and leave the server open. To move a deployment from principals to minted tokens alone, restart.
- **Who is admin.** Only a principal that lists `substrate:admin` (or the legacy token, or a minted admin token) can mint tokens and use the admin routes. A deployment whose principals are all tenant-scoped has no admin: add an admin principal or set `LOOMCYCLE_AUTH_TOKEN` when you need one. Declaring principals does **not** retire the legacy token (only a minted admin token does). Retiring the last minted admin token stays refused unless the legacy token is set or an admin principal can log in — both judged on the current config, so a reload that adds either one lifts the refusal at once — and a config reload that drops the last admin principal is refused unless the new config sets `LOOMCYCLE_AUTH_TOKEN` — a minted admin token does not count, for the same reason as above; to move admin to minted tokens alone, restart.
- **Resolution order:** minted `OperatorTokenDef` → **declared principal** → legacy token. A token value shared by two declared principals is a config-load error; an empty `token_env` at boot makes that principal **inert** (a startup warning, not an open door).
- **The payoff — alignment by construction.** Use one declared token for **both** the Web UI login (`/ui/login`) and an MCP thin client (`LOOMCYCLE_MCP_UPSTREAM_TOKEN`); both resolve to the same `(tenant, subject)`. Combined with the per-principal `/v1/_mcp` transport (RFC AG), an MCP agent's user-scoped Documents/Memory land under the same user the UI reads — no synthetic-operator mismatch.

**Trigger-spawned runs choose their tenant in the def (RFC N).** An interactive run inherits its tenant from the caller's token, but a scheduler- or webhook-spawned run has no inbound bearer — so the run-execution tenant is declared in the def via `tenant_id:` on a `scheduled_runs:` entry or a `webhooks:` entry. The spawned run then resolves that tenant's agents/skills/MCP and isolates its memory/runs. It is operator-authored def-content (`""` = shared/default). **Security: for webhooks the tenant comes from the static def ONLY — never from the inbound `payload_mapping`** (the attacker-influenceable body must not be able to select another tenant). See `Context.help scheduled-runs` / `Context.help input-webhooks`.

**The webhook def itself is tenant-isolated too (RFC N completion).** Beyond the run-execution `tenant_id` above, every substrate Def's *active pointer* is keyed on `(tenant_id, name)` — a webhook authored by a tenant principal is owned by that tenant and addressed on its own inbound route: `POST /v1/_webhooks/{tenant}/{name}`. The bare-root `POST /v1/_webhooks/{name}` resolves under the shared `""` tenant, so an existing single-tenant deployment (everything `tenant_id=""`) keeps using the unprefixed URL unchanged. A multi-tenant downstream that authors webhooks under a non-empty tenant **must register its delivery URL with the `/{tenant}/` prefix** for inbound deliveries to resolve. (The admin-only triage endpoints — the dry-run `POST /v1/_webhooks/{name}/test`, `GET /v1/_webhooks/{name}/recent-deliveries` and `GET /v1/_webhooks/{name}/delivery-counts` — resolve under `?tenant=` when given, else the bearer's own principal tenant; pass `?tenant=<tenant>` to reach a tenant-owned webhook.)

---

### Managing groups, ACL lists and bindings

The access-control management surface (the `LOOMCYCLE_ACL` row above lists its routes) is served on four transports through one implementation: the HTTP routes, the gRPC `GroupDef` / `AclDef` / `AclBinding` / `Authz` RPCs, the MCP meta-tools `groupdef` / `acldef` / `aclbinding` / `authz`, and the `loomcycle acl` CLI. The twins take the route's JSON body plus `op` (and an admin's `tenant` focus) and answer with the route's JSON body; every gate — tenant confinement, the tenant-operator floor for management, each op's own access-control question, the list lock on bindings, groups and memberships, audit and cross-replica invalidation — is held by that implementation, so no transport can reach the logic around it, and none of it is reachable from inside a run.

| Family | Ops (twins) | HTTP |
|---|---|---|
| groups | `list`, `get`, `effective`, `create`, `delete`, `add_member`, `remove_member` | `/v1/_groups`, `/v1/_groups/{name}`, `/v1/_groups/{name}/effective`, `/v1/_groups/{name}/members[/{kind}/{id}]` |
| lists | `create`, `update`, `put`, `get`, `list`, `retire`, `validate`, `catalog`, `names` | `POST /v1/_acldef`, `GET /v1/_acldef/names` |
| bindings | `list`, `create`, `delete` | `/v1/_aclbinding`, `/v1/_aclbinding/{id}` |
| questions | `evaluation`, `evaluations`, `explain`, `simulate` | `POST /v1/_authz/*` |

- **`GET /v1/_groups/{name}/effective`** returns every user the group holds, through the groups nested in it at any depth, config-declared members included: `{"group", "users": [...], "groups": [nested groups walked]}`.
- **Config-declared entries are listed.** The list of ACL lists (and `names`, and `get`), of groups and of bindings include what `acls:` / `groups:` / `acl_bindings:` declare, each marked `"source": "config"` and read-only (a stored row carries no `source`). A config list is shown only where a binding would resolve to it: a live stored list of the same name — in the tenant or the shared tenant — shadows it, as the resolver does. A config group whose name the store also has is shown as the stored row; the resolver unions the two groups' members.
- **A binding that could never be in force is refused** (`400 acl_binding_invalid`): one to a list no layer has (not stored live in the tenant or the shared tenant, not declared in config; a retired list and a built-in name count as missing), and one whose `expires_at` has already passed. `"expires_at": ""` means no expiry.
- **A group synced from an identity provider** (`external_id` set) is read-only here: a member add or remove, and an upsert over the group, are refused with `409 group_external`; manage its members at the provider.
- **A manager group is named as one** (RFC HT). The groups `list` and `get` carry `manager_of_gates` on a group a password gate lists in `manager_groups`: the gate names, sorted, read from the live gate settings (absent when no gate lists it). While it is listed, binding a list to the group, nesting it either way or giving it an `external_id` is refused (`409 group_is_manager_group`); the Web UI uses the field to say so before the write.
- **Unset times are omitted.** A live list has no `retired_at`; a binding with no expiry has no `expires_at` (they used to read `0001-01-01T00:00:00Z`).
- `GET /v1/_me` reports `acl_mode` in open mode too.
- **Erasure does not reach exported trace spans.** A span already exported to a tracing backend stays there for that backend's retention; nothing loomcycle runs can delete it. A span names its user only by `loomcycle.user_hash` (unless `LOOMCYCLE_OTEL_RAW_USER_ID=1`, or no `LOOMCYCLE_SECRET_KEY` is set) and carries no content; `loomcycle otel user-hash <tenant> <user>` prints the hash to search the backend for. See [Users on spans](#users-on-spans).
- **Subject erasure removes a user's memberships, bindings and member tokens.** `GET /v1/_erasure` (and the `erasure` MCP tool / gRPC twin) counts them in `tier2_uncovered` as `acl_memberships`, `acl_bindings`, `operator_tokens` and `acl_token_bindings` — retired bindings included, since they still name the user — and names them in the structured `access` field: `{groups, lists, tokens: [{def_id, name}]}` (never a bearer); a note says the same in prose. A live `POST /v1/_erasure` first revokes the user's member tokens — the ones user delete/disable retire — so the bearer stops authenticating at once on every replica, then deletes the memberships, the user's bindings and the bindings to its revoked tokens in one transaction, bumps the tenant's `acl_version`, drops the cached sets on every replica and records `subject_access_erased` in the audit log, as a management write does; `access` names what went. A dry run revokes and writes nothing and names what would go. A token holding `substrate:tenant` or `substrate:admin` that shares the subject is a role, not the member's credential: it is left, and named under `retained.operator_tokens_privileged` — retire it with `operatortokendef`. Revoked token rows are retired, not deleted (`retained.operator_token_rows`). The groups and lists themselves and group-kind bindings stay. Memberships and bindings declared in `groups:` / `acl_bindings:` cannot be erased from the store: they are listed in the report's notes and in the result's `retained.access_control_config` — remove them from the config file. Every live erasure, over HTTP, gRPC or MCP, writes the `erase_intent` / `erase_result` audit pair, and is refused (HTTP 503, gRPC `Unavailable`, an MCP tool error) when the intent cannot be recorded. A live erasure also **ends the account**, before the tokens: the user's app sign-ins end and their access tokens retire, then every sign-in row is deleted — login identities (e-mail, issuer, external subject), password, TOTP and recovery codes, passkeys and passkey ceremonies, Web UI sessions, approved device logins, invites and resets naming the user, identity-link logins, app sign-ins (refresh families, refresh tokens, authorization codes) and SCIM resources and memberships — counted per family as `sign_in_*` in the report's `tier2_uncovered`, in a dry run and in the result's `deleted`, and so in the `erase_result` audit record. The user record is **kept as a tombstone** (`account`: 1 when this erasure made it): display name cleared, status `disabled`, `erased_at` set; subject id, tenant, access mode and creation time stay, so the id is never registered again and audit records keep a referent. A tombstone cannot sign in through any gate (a principal declared under `principals:` with the same tenant and subject is a config bearer, not a sign-in of the account: it still authenticates, and the erasure names it under `retained.config_principal` — remove it from the config), be re-enabled, renamed or deleted (`PATCH`/`DELETE /v1/_users/{subject}` answer `409 user_erased`), take a login from an invite, or be created again (`POST /v1/_users` conflicts). The user record and the users list carry `erased_at` for a tombstone (the Web UI shows it as erased, with no edit or delete), a snapshot carries it and restores the row as a tombstone (a snapshot that has a user erased while the target has it live keeps the live row and warns: run the erasure there), and re-enabling any disabled user also ends app sign-ins left live. `retained` names the tombstone (`account_tombstone`), the removal-policy record the sweeper keeps (`auth_removal_record`), and the person's account at an external identity provider (`identity_provider_accounts`), which this deployment cannot reach.
- **Removing a user ends their live runs.** A user delete (`DELETE /v1/_users/{subject}`), a disable (`PATCH` with `status: disabled`, a gate's or SCIM's removal, the removal policy) and a live erasure cancel every running, queued, parked or paused run of that user in that tenant, through the cancel registry and the cluster cancel coordinator (sub-agents go with their parent; a row no loop holds is ended in the store), with the stop reason `owner removed: user deleted`, `owner removed: user disabled` or `owner removed: user erased`, and record a `user_runs_cancelled` audit event naming the run ids. The disable's `PATCH` answer carries `runs_cancelled`; so does the erasure result (a dry run: how many it would cancel). A run started or resumed for a removed user (a schedule, a webhook, a surface start, a paused run restored from a snapshot) checks its owner once it is registered and ends the same way, before any model call; a paused run whose owner cannot be read stays paused. Re-enabling restarts nothing. Another tenant's runs under the same subject are never matched. A team walk (including a schedule's or webhook's `delivery: team`) and every sub-agent spawn for a removed user are refused, an admin or legacy token naming that `user_id` included. A delete that could not end every run answers `500 run_cancel_failed` (the user is deleted): retry the `DELETE`, which ends them even though the row is gone and answers `404 user_not_found` once they are. The gRPC `ErasureExecuteResponse` does not carry `runs_cancelled` yet.

#### Exemptions on a binding (`except_groups`)

`POST /v1/_aclbinding` (and the `aclbinding` twins' `create`, `loomcycle acl bindings create --except-groups g1,g2`) takes `except_groups`, the groups a `tenant` or `group` binding does not apply to; the bindings list returns it, and leaves the key out of a binding that has none. Each name must be a group the tenant has, stored or config-declared (`400 except_group_not_found`). A binding with one is refused on a list holding an allow rule (`400 exemption_on_allow_list`), and such a list may not gain an allow rule while the binding is live (`409 list_has_exemptions`). Adding a member to a group an exemption names, or to a group nested in one, asks `retire def:acl/<list>` of every list it exempts the member from, and so does issuing an invite whose `groups` name such a group (a gate's floor groups excepted). `POST /v1/_authz/explain` shows, to a caller who may read lists, the bindings an exemption took off the subject (`exempted_bindings`), each applied binding's `except_groups`, and the names no group has (`dangling_exemptions`); another caller gets the decision without them. `simulate` takes `except_groups` on a draft binding. The rules and a worked example are in [One subtree for one group](#one-subtree-for-one-group-except_groups-rfc-ht).

## 9c. Environment files — secrets vs. config (`.env.local` / `.env.insecure`)

Which settings are environment variables, and which value applies when a setting is in both planes, is in [Where each setting lives](#where-each-setting-lives). The name the secrets file has in each install path is in [The secrets file](#the-secrets-file). This section describes the layout a source checkout uses: the variables are split across **two files** by sensitivity, so that the half with secrets can be locked down independently of the half without:

| File | Holds | Git posture | Safe to read/diff/share? |
|---|---|---|---|
| **`.env.local`** | **Secrets** — provider API keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, …), the sidecar bearer `LOOMCYCLE_AUTH_TOKEN`, `BRAVE_API_KEY`, the operator-token pepper, and the secret **values** behind any trigger-credential env names. | **git-ignored**, never committed | **No** — surfacing it leaks credentials |
| **`.env.insecure`** | **Non-secret config** — `LOOMCYCLE_LISTEN_ADDR`, `LOOMCYCLE_DATA_DIR`, host allowlists, the security gates (`LOOMCYCLE_ACL`, `LOOMCYCLE_HTTP_HOST_ALLOWLIST`, …), sizes that follow the host, and the trigger-credential allowlist **names** (`LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST` / `LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST`). (Filesystem sandboxing moved to the YAML `volumes:` block — RFC AH Phase 3 retired the `READ_ROOT`/`WRITE_ROOT`/`BASH_CWD` env vars.) | git-ignored in *this* repo; commit it in your own deployment repo if you wish | **Yes** — nothing here is a secret |

**Why split.** The two halves have different blast radii. `.env.insecure` is the part you want in code review, in a config-management repo, in a teammate's hands when they ask "what's your sandbox set to?" — none of it is dangerous to expose. `.env.local` is the part one accidental `cat` in a screen-share burns. Keeping them in one file forces the whole thing to the secret tier and makes the operational config needlessly hard to share. The split also matches the security rule in `CLAUDE.md` — agents (and Claude Code) must never open `.env.local`, but `.env.insecure` is freely readable.

**The allowlist-name vs. secret-value seam.** A webhook's `signing_secret_env: LOOMCYCLE_GITEA_WEBHOOK_SECRET` names an env var. The **name** is non-secret and is authorized in `.env.insecure` (`LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST=…`, or auto-allowed when `LOOMCYCLE_*`-prefixed — see §9b / `Context.help input-webhooks`). The **value** — the actual HMAC secret — lives in `.env.local`. This is exactly why the two files are sourced together: the allowlist in one, the secret it authorizes in the other. loomcycle's own secrets (`LOOMCYCLE_AUTH_TOKEN`, `LOOMCYCLE_PG_DSN`, `LOOMCYCLE_SECRET_KEY`, …) can never be a webhook's secret, whatever the allowlist says. A webhook can instead name a stored credential, `auth.secret: "$cred:<name>"`, which needs neither file and rotates without a restart (`docs/CREDENTIALS.md`). For a forge — GitHub, Gitea or GitLab — set up end to end (events, filters, `dedup_key`, a stored secret, the run's bearer), see `docs/FORGE_WEBHOOKS.md`.

**Bootstrap.** Two committed templates carry the full annotated reference:

```sh
cp .env.local.example     .env.local      # then fill in the secrets
cp .env.insecure.example  .env.insecure   # then adjust paths/flags
```

**How they're loaded.** `loomcycle.sh` and `loomcycle-mcp.sh` source **`.env.insecure` first, then `.env.local`** (config first, secrets last — so a stray config line can never shadow a secret) before exec'ing the binary; either file may be absent. Set `LOOMCYCLE_ENV_FILE=<path>` to collapse the pair back to a single explicit file (the pre-split single-file flow). loomcycle itself reads only process env — it does not parse these files — so any supervisor (systemd `EnvironmentFile=`, Docker `--env-file`, a CI secret store) can substitute for the launcher scripts.

**Secrets at rest (F32).** Two mechanisms keep resolved credentials out of the on-disk state:

- **Definition plane — store the reference, resolve at use-time.** A substrate def persists the `${ENV_NAME}` reference, never the expanded value. Webhook defs store `signing_secret_env` / `bearer_token_env` (env-var *names*) or `auth.secret` / `auth.previous_secret` (`$cred:<name>` references, resolved when a delivery arrives and kept 5 seconds per replica), and a dynamic MCP server's `url` / `headers` keep their `${LOOMCYCLE_*}` placeholders in `mcp_server_defs.content` — the secret is resolved only when the pool dials the server (mirroring how a yaml `mcp_servers.*` entry is expanded at config load). `content_sha256` is computed over the reference, so it stays stable when the token rotates. Only an admin (or the open-mode / stdio operator) may store a `${NAME}` in a dynamic MCP server def: a `substrate:tenant` author or an agent uses `${run.credentials.<name>}` or `$cred:<name>`, and a stored version holding a `${NAME}` that an admin did not save (an *unattributed* one: written before this rule, restored from an older snapshot, or hand-edited) is **refused** when the pool would dial it: the refusal and a boot `WARNING` name the def, version, tenant and fields (never the value). To restore one, an admin acting in that tenant re-saves it (`create` with the same overlay mints an attributed version); otherwise retire it. `LOOMCYCLE_MCP_REFUSE_UNATTRIBUTED_ENV=0` is a temporary upgrade escape hatch that dials such versions anyway (with a `WARNING` once per version); unset, `1`, or any unrecognised value refuses.
- **Transcript plane — redact before persisting (`LOOMCYCLE_REDACT_SECRETS`, default ON).** Tool I/O (tool_call inputs + tool_result outputs) is scanned for secret-shaped substrings and masked before it reaches the events store (and thus snapshots + the `/v1/_events` audit API): the exact values of secret-named env vars (`*_KEY` / `*_TOKEN` / `*_SECRET` / `*_AUTH` / `*_PASSWORD` / `*_CREDENTIAL`) become `[redacted:NAME]`, plus conservative heuristics for `Authorization:` headers, `sk-`/`AKIA`/`xox` keys, GitHub tokens (`ghp_`, `gho_`, `ghu_`, `ghs_`, `ghr_`, `github_pat_`), GitLab tokens (`glpat-`), and `*_API_KEY=` assignments. The value of a signed-URL credential parameter in a URL query is masked too, with its name kept (`tempauth=[redacted:signed-url]`): `tempauth`, `sig`, `X-Amz-Signature`, `X-Amz-Credential`, `X-Amz-Security-Token`, `X-Goog-Signature`, `X-Goog-Credential`, `access_token` and `token`, plus CloudFront's `Signature` beside `Key-Pair-Id` or `Policy` and an OAuth `code` beside `state`; the same words outside a URL query are left alone. The live SSE stream is **not** redacted (the caller already holds the secret). Set `LOOMCYCLE_REDACT_SECRETS=0` to disable. This is defense-in-depth — agents should still pass secrets out-of-band (env / stdin / credential helper), never inline on a cmdline.

**Secrets on read.** A yaml `mcp_servers.*` entry's `${NAME}` references are expanded on the raw yaml before it is parsed, so the running config holds the values, not the references. The Library read (`GET /v1/_library/mcp-servers`, and the Web UI Library page over it) therefore masks every header value (keeping an auth scheme: `Bearer ****`), every `env` value, and the `url`'s userinfo, query values and fragment as `****`, then applies the redactor above to the rest (a secret-named env var's value in `args`, `command` or the URL path becomes `[redacted:NAME]`). The Library editor refuses to save a fork that still holds a `****`: enter the value, or a `$cred:<name>` / `${run.credentials.<name>}` reference.

**Interactive runs.** A top-level interactive run, and an interactive session continuation, waits parked at `awaiting_input` for its operator's next message. One that waits longer than the idle timeout ends: status `completed`, stop reason `idle_timeout` on the run and on its `done` event, so a client can show "ended after being idle — send a message to continue". Its session lock, run slot and goroutine are released and its session is kept, so the next message continues it (`POST /v1/sessions/{id}/messages`, or `POST /v1/runs` with `session_id`), with its history. A message sent to the ended run (`POST /v1/runs/{id}/input`) is refused 404 and says to continue the session; one that arrives as the deadline passes is taken and the run goes on. Each park gets the full window, and a deadline that passes while the runtime is paused waits for the resume. A run restored after a restart or a snapshot gets the window again from its resume. Review holds (`review_ttl_seconds`) and resident sub-agents (30 minutes idle, below) keep their own bounds.

**Waking when a background child ends** (RFC IA). By default a parked interactive run hears about a background child that finished (one it started with `Agent` `mode: "poll"` and `notify`) only at its operator's next message. Started with `wake_on_child_end: true` beside `interactive: true`, the parked run takes a turn of its own as soon as such a child ends: the turn's first event is the `children_note`, marked `"wake": true`, and the run parks again when the turn is done. Several children that end close together are reported in one note and one turn. A child the run's own turn end cancelled (`cancel_on_parent_end`), a resident child, a child started with `notify: false`, and a child whose result the run already read with `poll` do not wake it. A child that ended before the park wakes the run at once. Each wake counts against the same 100-turn bound as channel wakes (below, §9q) and is refused while a hard token budget is used up; a refused wake is not retried until the operator's next message, which then carries the note. A wake does not restart the idle window, waits while the runtime is paused, and is audited as `child_wake`. The setting is ignored on a run that is not interactive and on a stateful run. It is kept with the run, so a resumed run keeps it, and a retune (`wake_on_child_end` in `POST /v1/runs/{id}/retune` or the `overrides` of `POST /v1/runs/{id}/input`) arms or disarms it from the run's next park. gRPC: `RunRequest` / `ContinueRequest` / `RunInputRequest` / `RetuneRunRequest` `wake_on_child_end`, `ChildrenNote.wake`; MCP: `spawn_run`, `spawn_runs` and `retune_run`; TS: `wakeOnChildEnd`; Python: `wake_on_child_end=`.

**A message with untrusted content.** A message into a live run (`POST /v1/runs/{id}/input`) is normally `{"text": "..."}`, the operator's own words. It may instead be `{"content": [...]}`, the turn as content blocks: `trusted-text` for the person's words and `untrusted-block` (with a `kind`) for text from elsewhere, each untrusted-block fenced exactly as one in a run's prompt (`<kind>…</kind>`, its body escaped). A chat bridge sends a file the person attached this way, as kind `attached_file` naming its inbox ref (RFC HE). `text` and `content` are exclusive, an `image` block is refused (`422`), a caller's `run_metadata` kind is demoted to `untrusted` as at every intake, and the gates are the plain message's. The blocks are what the transcript stores, so a resumed run fences them again. gRPC: `RunInputRequest.content`; TS: `sendRunInput(runId, blocks)`; Python: `run_input(run_id, content=[...])`.

| Env var | Default | Bounds |
|---|---|---|
| `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT` | `1h` | How long a parked interactive run waits for a message before it ends. A Go duration (`30m`, `2h`); `0` waits forever. A value that does not parse is refused at startup. |
| `LOOMCYCLE_BATCH_JOIN_TIMEOUT` | `1h` | How long a batch in mode `join` (`POST /v1/runs:batch`, MCP `spawn_runs`, gRPC `SpawnRunBatch`) waits for its children when the request gives no `timeout_ms`; a request's `timeout_ms` replaces it, larger or smaller. When it passes the join only stops waiting: no child is cancelled. Each child still going comes back in its slot with its current status (`running`, or `queued`), its `run_id` and an `error` saying the join timed out, and goes on after the call returns (read it by `run_id`, stop it with cancel); the finished children are reported as usual. Only a request's own `timeout_ms` cancels the batch's unfinished children; a child joined to an existing run by `idempotency_key` is never cancelled. It also bounds a single blocking `spawn_run` (MCP, connector) whose `idempotency_key` joins a run another request started, when the caller set no deadline of its own (no `timeout_ms`, no `LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS`): at the bound that run is reported as it is, with the same "join timed out … the run goes on" `error`, and is never cancelled. A Go duration; `0` = no server bound (the join still ends when the caller's deadline or connection does). A value that does not parse is refused at startup. |

**Sub-agent limits.** Bounds on the children an agent starts with the `Agent` tool. Each is per run, not per tree (a child's own children count against the child); unset or `0` means the default.

| Env var | Default | Bounds |
|---|---|---|
| `LOOMCYCLE_MAX_LIVE_CHILDREN_PER_RUN` | 32 | Children one run has alive at once, across every `Agent` op that starts one; a spawn past it is refused. |
| `LOOMCYCLE_MAX_INTERACTIVE_CHILDREN` | 8 | Resident (`op=open`) children one run holds open; `op=open` past it is refused. |
| `LOOMCYCLE_MAX_AGENT_DEPTH` | 5 | How deep a chain of sub-agents may go. A top-level run is depth 0, its children depth 1. An agent at depth N, this limit, starts no child: `spawn`, `parallel_spawn`, `open` and a `TeamDef op=run` walk are refused. So the deepest agent is at depth N, and a chain holds at most N+1 agents. A team walk counts as one level. Unlike the two above, it bounds the tree, not one run. A whole number from 1 to 16; anything else, `0` included, refuses the start. |

Fixed: a resident child is reaped after 30 minutes with no send (an `open` may name its own `idle_ttl_seconds`) or when its current turn has run 2 hours; one `Agent` poll with `wait` `any`/`all` blocks at most 60 s (a larger `wait_ms` is cut to it); a spawn's `timeout_ms` has no ceiling.

**Logging.** Log lines go to stderr. Exact values of secret-named env vars are masked in them, as in the transcript plane above.

| Env var | Default | Values |
|---|---|---|
| `LOOMCYCLE_LOG_FORMAT` | `text` | `text`: the familiar `2006/01/02 15:04:05 message` line, with `WARN`/`ERROR`/`DEBUG` before the message and structured fields appended as `key=value`. `json`: one JSON object per line (`time`, `level`, `msg`, fields), plus `run_id`/`tenant`/`agent`/`user` and `trace_id`/`span_id` where the line belongs to a run. An unknown value warns and uses `text`. |
| `LOOMCYCLE_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`; lines below it are dropped. Every runtime line is levelled, so `warn` or `error` also hides the Info lines, "listening on" among them; fatal and startup errors are logged at `ERROR` and show at every level. An unknown value warns and uses `info`. `debug` is also where the per-request diagnostics live: the reason for a rejected credential (the 401 stays opaque), each channel publish with its commit time, and each Ollama request's model, effort and `think` flag. |

**Network guard: trust no DNS.** An entry of `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` is a host name (suffix-matched: it vouches for whatever that name's DNS answers) or a CIDR range (it vouches for the addresses inside it, whatever name reached them); `docs/TOOLS.md` has the full rules. A deployment that must not let a DNS answer open a private address states it with the mode, and the load checks the list against it.

**The same list lets a restricted credential travel over http** (RFC IG). A credential's `allowed_urls` entry, and the send it covers, may be `http://` only when the host is on `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`: a host name only when an entry names it exactly (the list's suffix matching does not apply here, so an entry `internal` does not qualify `git.internal`), an IP address when it is inside a listed range; under `cidr_only` only an IP address. The send must connect to a private, loopback or link-local address, judged on the connection it is written to. This is how a `$cred:` header reaches an MCP server on plain http inside the deployment's own network; no proxy is used for such a request. Today only MCP server connections send a credential over http; the other senders (hooks, remote memory and document peers, git, outbound webhooks, egress routes, tenant telemetry) refuse it. Listing a host for it accepts that the credential crosses that network segment unencrypted; removing the host stops every such send. See [`CREDENTIALS.md`](CREDENTIALS.md).

| Env var | Default | Values |
|---|---|---|
| `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST_MODE` | `any` | `any`: host-name and CIDR entries. `cidr_only`: CIDR entries only; a host-name entry fails startup, and so does an IP literal written as a host entry (the error names the `/32` or `/128` entry that admits the same address). Any other value fails startup. It is one policy over every private-address exemption: the yaml's `hooks.private_host_allowlist` is held to it as this list is (a host-name entry fails startup); a remote memory backend or document source the operator declared in yaml is no longer vouched for by its `base_url` host name (an IP-literal `base_url` still is, as that address), so a peer on a private address needs its range in this list; and the operator's own MCP servers dial through the guard and this list, as with `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS=0`, which becomes the default (an explicit `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS=1` fails startup). In `any` mode the operator's MCP servers dial private addresses freely while `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS` is on (the default). |

**Shutdown.** On SIGTERM or SIGINT, loomcycle pauses this replica's runs in flight before it exits, so the next boot resumes them instead of the stale-run sweeper failing them. It is the [pause](ARCHITECTURE.md#pause--resume--snapshot-v0817) the operator can request, made local and bounded:

1. New runs are refused (503) and each run in flight parks at its next iteration boundary, its row `pause_state='paused'`. The HTTP and gRPC listeners drain alongside, each for at most 5 s.
2. At three quarters of the bound, the runs not yet parked have their tool calls interrupted: a running `Workspace op=exec` command is stopped, the call fails with a note that the runtime shut down while it ran, and the run parks at the boundary after it. An interactive or resident run not yet parked has its current turn stopped as well, as the operator's turn cancel stops it, so it parks waiting for its next message even from inside a model call. A run already parked is left alone.
3. Then the background work stops, the counters and traces flush, and the process exits.

The next boot re-dispatches every paused row. In a cluster, every replica also runs that resume pass periodically (at `LOOMCYCLE_REPLICAS_SWEEP_INTERVAL_MS`, one replica at a time), so a replica that was already running picks up the runs a stopped one parked once that one has gone — the case of a rolling update that starts the new replica first. A resumed run reads the interrupted call's failure in its transcript and decides whether to run it again — the call may have done part of its work. The pause is this replica's alone: nothing is written to the cluster's runtime state and nothing is sent to the other replicas, which keep serving, and the restarted process comes up running.

| Env var | Default | Values |
|---|---|---|
| `LOOMCYCLE_SHUTDOWN_PAUSE_TIMEOUT_MS` | 7000 | Longest the shutdown waits for runs to park, interrupt included; capped at 5 min. `0` skips the pause: runs are abandoned to the stale-run sweeper and their commands keep running, as before. |

The drains run alongside the pause, so the default leaves about 3 s of Docker's default 10 s stop grace for the flushes and closes that follow it. That covers the common case; it is not a guarantee, since each of those steps has a longer worst-case timeout of its own. A non-interactive run still waiting on its model call when the bound runs out is not paused — its partial answer is already in the transcript — and is ended by the stale-run sweeper as before; neither is a no-trace run, which has nothing stored to resume from.

What an interrupt does to a run that is waiting rather than working:

- **A fan-out parent** (an `Agent` `parallel_spawn` still collecting its children) keeps its children: the parent is parked where it waits, the interrupt leaves it alone, and the resume reconciles the children's results.
- **A blocking tool call** — an `Interruption` waiting for a person's answer, a `Channel` await, an `Agent` wait or poll — is interrupted like any other call and fails. The resumed run may ask again, so a person can see the same interruption twice: the first one, from before the shutdown, is no longer waited on.
- **A run a background sweep started** — a memory-consolidation fan-out pass, a team subscription's walk — is cancelled once the pause is over, even if it parked (the shutdown log counts it among the paused): the sweep holds a cluster lock, a pinned database connection, until the run returns, and a run left parked would hold the shutdown until the container is killed. The next tick or sweep does the work again. A consolidation pass can still come back through a resume — the process was killed before that cancel was stored, or a snapshot taken during an operator pause was restored — and then runs outside the sweep that started it; the next tick leaves its target alone while that pass's run has not ended — for at most 4 hours while it sits parked waiting for a resume, after which a warning names the stuck run and the target is consolidated again. The hold is by consolidator agent and user: two schedules running the same consolidator agent for one user hold each other off. In a cluster, a parked run keeps the `concurrency.max_concurrent_runs_per_user` slot its admission took until its resume gives it back; a run admitted with that cap off took none, and its resume gives nothing back ([MULTI-REPLICA.md](MULTI-REPLICA.md) item 10). On slow models, raise the bound **together with** the platform's grace period, leaving a few seconds over it: `stop_grace_period: 40s` in Docker Compose, `terminationGracePeriodSeconds: 40` in Kubernetes, `TimeoutStopSec=40` in systemd, with `LOOMCYCLE_SHUTDOWN_PAUSE_TIMEOUT_MS=30000`.

---

## 9d. Filesystem Volumes — per-agent ro/rw scopes (RFC AH)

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
- `downloads: true` opens the volume's files to `GET /v1/volumes/{volume}/files/{path}` ([Downloading a file of a volume](#downloading-a-file-of-a-volume)); off by default. A static volume may map any host path and is shared by every tenant, so this is your consent per volume: never set it on a volume that holds secrets or configuration. It is refused on the `dynamic_root` volume and on a volume whose path holds the dynamic root (either would serve every tenant's dynamic volumes). Dynamic volumes need no flag.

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

### 9d.1 Dynamic volumes — the `VolumeDef` substrate (RFC AH Phase 2a)

Static volumes (above) require the operator to pre-declare every volume in yaml. The **`VolumeDef`** tool adds runtime-mutable, tenant-scoped, **confined** volumes so a tenant can provision a working tree per job without a config change.

**The dynamic root.** Mark exactly one static volume `dynamic_root: true` — the operator-blessed parent under which all dynamic volumes are provisioned and confined:

```yaml
volumes:
  default: { path: /work/sandbox, mode: rw, default: true }
  pool:    { path: /work/dynamic, mode: rw, dynamic_root: true }
```

At most one volume may set `dynamic_root` (config-load error otherwise), and like any static volume its `path` must already exist and be a directory. With no `dynamic_root` declared, `VolumeDef create` refuses.

**A static volume does not reach the dynamic root.** No agent needs the dynamic root bound: `VolumeDef` finds it from the config, and an agent reaches a dynamic or ephemeral volume by its own name. When a static volume's root is the dynamic root or a directory above it (say `default: /work` with the dynamic root at `/work/dynamic`), `Read`, `Write`, `Edit`, `NotebookEdit`, `Glob` and `Grep` refuse paths under the dynamic root through that volume, and `Glob` and `Grep` skip it when walking. Otherwise such a binding would reach every tenant's dynamic volumes and write into a read-only ephemeral one. The comparison is on real paths, so a symlinked layout is covered.

**The `VolumeDef` tool.** A per-agent in-loop tool (also reachable over the MCP server and the `POST /v1/_volumedef` admin endpoint). Ops:

| op | effect |
|----|--------|
| `create {name, mode}` | Derive `path = <dynamic_root>/<tenant-segment>/<name>` (tenant-segment = the tenant id, or `_shared` for the shared tenant), `mkdir` it (`0700`), persist the mapping. `mode` is `rw` (default) or `ro`, caller-chosen. **Idempotent** — same mode is a no-op, a different mode updates. Refused on a static-name collision (yaml is ground truth) or when no `dynamic_root` is configured. |
| `create {name, mode, ephemeral:true}` | Provision a **run-scoped ephemeral** volume instead (see §9d.2): `path = <dynamic_root>/_ephemeral/<root_run_id>/<name>`, auto-purged when the top-level run finishes. Requires an active run. |
| `get {name}` / `list` | Tenant-scoped reads — another tenant's volume is reported as not-found. |
| `delete {name}` | Remove the mapping, **LEAVE files on disk** (unmap). |
| `purge {name}` | Remove the mapping **AND** delete the directory tree (the destructive op). |

**The path is runtime-derived — never caller-supplied.** `create` takes a name + mode only; the path is derived. Names must match `^[a-z0-9][a-z0-9_-]{0,63}$` (no slashes/dots), so a name can't inject a path component. `purge` re-derives the path (it never trusts the stored value), `EvalSymlinks` it, and refuses unless the resolved real path is strictly inside the dynamic root under the tenant's segment — so a recursive delete can only ever target the tenant's own volume directory.

**Capability gate — `volume_def_scopes`.** The tool is default-deny. Grant it per-agent (closed set: `any` or `named:<volume>`):

```yaml
agents:
  ensemble-launcher:
    tools: [VolumeDef, Agent, Read, Write]
    volume_def_scopes: [any]        # may create/delete/purge any dynamic volume
    # volume_def_scopes: [named:repo-a]   # or only the named volume(s)
```

Without a grant, create/delete/purge are refused; `get`/`list` are tenant-scoped reads available to any agent the tool is attached to. The `POST /v1/_volumedef` endpoint is bearer-authed under the RFC AF `substrate:tenant` scope (the operator-trust admin caller is granted `any`).

**Binding.** After `create`, an agent binds to a dynamic volume by name exactly like a static one (`volumes: [repo-a]`). Run-start resolves the name static-first, then the agent's own tenant's dynamic volumes, then the shared tenant's — an operator static volume can never be shadowed by a dynamic one. Spawn narrowing is unchanged.

> **Not in Phase 2a:** gRPC / MCP-meta-tool parity for the authoring surface; Web UI; versioning. The in-loop tool and the HTTP endpoint are the Phase 2a authoring surfaces. Ephemeral run-scoped volumes shipped in Phase 2b (§9d.2).

### 9d.2 Ephemeral (run-scoped) volumes (RFC AH Phase 2b)

A dynamic volume (§9d.1) is tenant-shared; an **ephemeral** volume is scoped to the creating run **tree** and torn down when the top-level run finishes — per-ensemble scratch with no cross-run collision, even for two concurrent runs in one tenant.

Create one with `ephemeral: true`:

```jsonc
{"op": "create", "name": "work", "mode": "rw", "ephemeral": true}
```

- **Path.** Derived as `<dynamic_root>/_ephemeral/<root_run_id>/<name>`. `_ephemeral` is a reserved first segment under the dynamic root — a tenant id literally equal to `_ephemeral` is rejected (like `_shared`), and the name charset forbids a leading underscore, so the two purge fences never blur. Run ids are globally unique, so two runs (any tenant) never collide.
- **Lifetime.** Resolvable by the whole creating run tree (parent + sub-agents). Auto-**purged when the top-level run completes** — an inline run-completion hook fenced-`RemoveAll`s `<dynamic_root>/_ephemeral/<root_run_id>/` and drops the rows. A sub-agent completing never purges (the tree belongs to the top-level run). There is no `delete`/`purge` op for ephemeral volumes — the lifetime *is* the run.
- **Mode, and who gets it.** Every agent of the run tree reaches an ephemeral volume by name and gets the mode it was created with. A sub-agent's own `volumes:` list neither grants nor narrows it. `Context op=self` lists the run's ephemeral volumes with their mode under `ephemeral_volumes`.
- **Read-only, one way — `set_mode`.** `{"op": "set_mode", "name": "work", "mode": "ro"}` makes the volume read-only for the whole run tree at once: the caller, and sub-agents already running, are refused on their next `Write`, `Edit` or `NotebookEdit`; `Read`, `Grep` and `Glob` go on working. Nothing turns it back: `mode: "rw"` is refused. So it only takes access away, and any agent holding the `volume_def_scopes` grant for the name may call it. The mode is stored on the volume's row, so a resumed run keeps it. It also holds across replicas: before a write to an ephemeral volume that the local process believes writable, the row is read, and a volume another replica made read-only is refused here. That is one indexed read per write-type tool call on such a volume; reads cost nothing extra. If the row cannot be read the write is refused. A volume a run **creates** on one replica after the tree's runs were resumed on several is not visible to the tree's runs on the others.
- **Read-only for one agent — `ephemeral_volumes: ro`.** An agent whose definition says `ephemeral_volumes: ro` gets every ephemeral volume of its run read-only, whatever mode the volume has, and so does every agent it spawns. Other agents of the run are not affected, and the agent's own `volumes:` bindings keep their modes. It is a key of an agent in the config, of a markdown agent's frontmatter and of the `AgentDef` create and fork overlay. The only value is `ro`: a fork that does not send it keeps its parent's, none can clear it, and a setting in the operator's config holds over a tenant's own version of the agent. A child resumed after a pause keeps what it inherited, and a sub-run with no spawn record resumes read-only. Use it for agents that read material others prepared, such as reviewers.
- **From a git repository — `source`.** `{"op":"create","name":"repo","ephemeral":true,"mode":"ro","source":{"git":{"url":"https://github.com/acme/app","commit":"<40-digit sha>","credential":"$cred:repo-acme-app"}}}` fills the new volume with one commit, fetched inside the runtime. No agent holds the token: an agent that ran `git clone` through a shell tool would, and any text it read could ask it to print it. See §9d.2.1.
- **Requires an active run.** `ephemeral: true` is refused outside a run (no root run id) and on a static-name or in-run-duplicate collision. Same `volume_def_scopes` gate as the persistent op.
- **Crash backstop.** A singleton sweeper (every **60s**; the inline purge runs regardless) purges ephemeral volumes whose owning run is terminal **and not paused/pausing** (a paused run is parked, not crashed — its volumes survive to be reused on resume; a resumed run rehydrates its in-memory set from the persisted rows). Cluster-gated, so one replica per tick does the work. Skipped when no `dynamic_root` is configured.

### 9d.2.1 A volume from a git source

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

**Who may ask.** An agent needs `VolumeDef` in its tools, the usual grant for the volume's name, and `source:git` in `volume_def_scopes`. `any` does not include `source:git`. The access-control rules of the user who started the run must also allow `fetch` of `git:<host>/<path>`, the same question the Git tool asks (§9b); a run with no rules on it asks nothing.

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

### 9d.2.3 The run inbox (files tools return)

The runtime makes one ephemeral volume of its own per run tree: **`inbox`**, at `<dynamic_root>/_ephemeral/<root_run_id>/inbox`. A file that a tool returns is kept there instead of reaching the model as bytes; this covers an MCP image/audio/blob block, base64 from a server with `binary_results: capture`, and a binary HTTP or WebFetch body. The model gets a one-line reference such as `volume:inbox:documents/report.pdf` that Read, Crypto and the `File` tool take (see [TOOLS.md](TOOLS.md), "Files tools return").

- **Base64 in a server's text is opt-in, per server.** `binary_results: capture` on a yaml `mcp_servers.<name>` entry or an `MCPServerDef` keeps a file the server returns as base64 inside a text block. Only a string of at least `binary_results_min_bytes` characters is a candidate (default `4096`), and it is kept only when it decodes to a recognisable file or to readable text. Lower the minimum on a server that returns small files, such as short text notes, as base64:

  ```yaml
  mcp_servers:
    files:
      transport: stdio
      command: npx
      args: ["-y", "some-files-mcp-server"]
      binary_results: capture
      binary_results_min_bytes: 256   # default 4096
  ```

  A value under `128` refuses the load (or the def's create or fork), and so does the key on a server without `binary_results: capture`, where it would do nothing. A `MCPServerDef` takes it in its overlay; like `binary_results`, it is part of the def's content hash, and `4096` hashes as its absence. It replaces `LOOMCYCLE_FILE_BASE64_MIN_BYTES`, which was global ([SETTINGS_MIGRATION.md](SETTINGS_MIGRATION.md), table A).
- **Requires a `dynamic_root` volume.** Without one, nothing is kept and every file becomes a refusal line. It is made on the first capture, recorded like any ephemeral volume, and purged with the tree, with the same crash sweeper; an interactive run's is its chat's and outlives the run ([A chat's inbox](#a-chats-inbox)). The TrueNAS app ships one (a `dynamic` volume on its own dataset, mounted at `/mnt/dynamic`); a hand-written deployment must declare one.
- **The name is reserved.** `VolumeDef op=create` refuses `inbox`, persistent or ephemeral. A tenant's existing persistent volume, or a configured `volumes:` entry, named `inbox` makes every capture refuse rather than be shadowed: rename it.
- **Runtime writes are not agent writes.** Captures, downloads and extractions are written by the runtime, so a sub-agent whose ephemeral volumes are read-only still has its results kept. Its own `File rm`/`clear` are refused, like any write.
- **Visible to operators.** The Volumes page lists a live inbox with its tenant's ephemeral volumes, and the MCP `file` tool reads, imports or copies out of a run's inbox by `run_id` (changing it needs the run's owner or an admin).
- **Caps** (refuse the boot on a bad value):

| Variable | Default | Bounds |
|---|---|---|
| `LOOMCYCLE_FILE_MAX_BYTES` | 64 MiB | one kept or downloaded file |
| `LOOMCYCLE_FILE_INBOX_MAX_BYTES` | 1 GiB | the tree's whole inbox, or the chat's for an interactive run (a resumed tree, or a continued chat, counts what it already holds) |
| `LOOMCYCLE_FILE_SESSION_INBOX_TTL` | `7d` | how long a chat's inbox outlives the chat's last run: a Go duration with an optional day count (`7d`, `36h`, `1d12h`); zero or a bad value refuses the boot |
| `LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES` | 20 MiB | one file a run's owner puts into its inbox (`PUT /v1/runs/{run_id}/inbox/{name}`); never above `LOOMCYCLE_FILE_MAX_BYTES` |
| `LOOMCYCLE_MCP_MAX_FRAME_BYTES` | 16 MiB | one MCP response: a stdio JSON-RPC line, or an MCP HTTP body |
| `LOOMCYCLE_EXTRACT_CONCURRENCY` | GOMAXPROCS | `File` extractions the process runs at once: `extract`, `import` and the PDF page cuts OCR makes. The rest wait for a slot (at most 60 s, then a busy answer the model may retry) and a caller that goes away stops waiting. Zero or negative takes the default; a value that is not a whole number refuses the boot. Read at boot: a change takes a restart. `/metrics` reports `loomcycle_extractions_limit`, `_inflight` and `_waiting`. One extraction can take up to about 700 MiB (an Office file at every cap at once; an HTML page about 280 MiB), so size the container's memory at 1 GiB plus about 750 MiB per slot, or lower this |

Since RFC FF, `/loomcycle/rfcs/files-by-reference`.

#### Putting a file into a run's inbox

A run's owner can put a file of their own into the run's inbox, so the agent reads it with the `File` tool by reference, as it reads a file a tool returned (RFC HE F1). This is how a chat bridge hands the agent a document the person attached.

```
PUT /v1/runs/{run_id}/inbox/{name}      raw body, Content-Type = the file's media type
→ 201 {"ref": "volume:inbox:documents/Pasport.docx", "name": "Pasport.docx", "bytes": 37736, "sha256": "…", "media_type": "application/vnd.openxmlformats-officedocument.wordprocessingml.document"}
```

The same over gRPC is the client-streaming `PutInboxFile` RPC; the TS client's `putInboxFile(runId, name, data, { contentType })` and the Python client's `put_inbox_file(run_id, name, data, media_type=…)` call them.

- **Who.** Only the run's owner (the principal whose subject is the run's user, in its tenant) or an admin, a tenant operator counting as one for its own tenant's runs. Anyone else, another user of the same tenant included, gets the not-found a missing run gets. Scope `runs:create`; ACL `use gateway:inbox_put`. The route is off the run plane, so a token limited to certain agents (a bridge's per-user token) needs the `inbox_put` surface ([Granting the speech routes](#granting-the-speech-routes)); for an external gate, `inbox_put` in `issued_token.surfaces`.
- **When.** Only while the run and its tree's top-level run are live (`409 run_not_live` once either ended), and only on the server that runs it (`503 run_elsewhere` otherwise: the inbox is that server's disk). An interactive run's file lands in its chat's inbox ([A chat's inbox](#a-chats-inbox)) and outlives the run; a one-shot run's goes with its tree.
- **Caps.** `LOOMCYCLE_FILE_CLIENT_PUT_MAX_BYTES` (default 20 MiB, never above `LOOMCYCLE_FILE_MAX_BYTES`) and the inbox quota (the tree's, or the chat's). Over either is `413` with the code `client_put_max_bytes` or `inbox_full`. The body is streamed through the inbox's writer and counted as it is read; nothing partial is kept.
- **The name** is the person's own, in its own script: `Паспорт.docx` is kept as `Паспорт.docx`. It is normalised to NFC; letters, marks, digits, spaces and `. _ - ( )` are kept and any other character becomes `-`; it is cut to 120 bytes on a character boundary, the extension kept. A name with `/` or `\`, `.` or `..` as the whole name, a leading dot, or a control or format character (the bidi overrides U+202A–U+202E and isolates U+2066–U+2069 among them) is refused with `400 bad_name`. It goes under `documents/` (or `images/` for a picture), with `-2`, `-3` on a clash; the response's `name` is the kept name, and a download names it URL-escaped (`GET /v1/runs/{run_id}/inbox/documents/%D0%9F…`). Files a tool returns keep the ASCII names described in [TOOLS.md](TOOLS.md).
- **What is recorded.** The file's record says `origin: client`, `uploaded_by` (the caller's subject) and `uploaded_at`; `File op=stat` returns them while the bytes still hash to the record. The record is held in the server's memory, as every inbox record is. The put writes the `file_captured` event to the run's transcript (a re-attached stream and the run views show it), and the audit action `run_inbox_put` with the caller, the run, the bytes, the media type and the sha256, never the file's name. When the audit record cannot be written the file is removed and the put refused (`503 audit_unavailable`).
- **Trust.** A client file is the person's upload, not verified data: the `File` tool's help says so to the agent.

#### A chat's inbox

A one-shot run's inbox goes with its run tree. A top-level **interactive** run (a chat) keeps its files in its **session's** inbox instead, so they outlive the run: a chat that idles out, or is cancelled, and is then continued finds the files it had (RFC HE F2, RFC HS S4).

- **Where.** `<dynamic_root>/_ephemeral/session/<session_id>/inbox/`, beside the per-run trees. Its sub-agents share it, as they share a tree's inbox.
- **Continuing.** A run that continues the session (`POST /v1/sessions/{id}/messages`, or a new interactive run on the session) attaches the same inbox before it keeps anything, so an earlier `volume:inbox:` reference still opens. `GET /v1/runs/{run_id}/inbox/{path…}` and `POST /v1/runs/{run_id}/file` serve a chat's file by any run of the chat, ended or not, to the run's owner and the tenant's operators, as before; `PUT /v1/runs/{run_id}/inbox/{name}` on a live interactive run puts into the chat's inbox.
- **Quota.** `LOOMCYCLE_FILE_INBOX_MAX_BYTES` counts the whole chat: a continued run counts what the inbox already holds.
- **Removal.** Not at the run's end. A chat's inbox is removed when the session is deleted (`DELETE /v1/sessions/{id}`, a run tree delete that takes the session), and by a sweeper on every replica, once a minute, when the session is gone (an erasure, a retention prune) or when no run of the session is live and its last run started or ended longer ago than `LOOMCYCLE_FILE_SESSION_INBOX_TTL` (default `7d`; `36h`, `1d12h` and other Go durations with an optional day count). `keep` a file into a volume to hold it longer.
- **Several replicas.** The inbox is the disk of the replica that received the file. A chat continued on another replica without shared storage does not find it there; the `File` tool then answers "this file was received by another server of this deployment; ask the person to send it again", and the inbox route answers `404` with the code `received_elsewhere`, rather than a bare not-found. Which replica ran the chat is read from the runs table (`runs.replica_id`). Mount the `dynamic_root` volume on storage every replica shares and every replica finds the files.
- **Upgrading.** An interactive run paused or snapshotted before this release had its files in its tree's inbox; resumed now, it looks in its chat's inbox and does not find them.

#### Downloading a file of a volume

A run's inbox goes with the run (or with its chat), so a file an agent made for a person outlives it only as a copy the agent kept in a volume (`File op=keep`, `copy`, or `render` with `to`). A client reads that copy back here, after the run has ended (RFC HS S2):

```
GET  /v1/volumes/{volume}/files/{path}     the file's bytes
HEAD /v1/volumes/{volume}/files/{path}     its headers alone
```

`path` is relative to the volume's root, each segment URL-escaped: a keep to `volume:docs:board/minutes.pdf` is `GET /v1/volumes/docs/files/board/minutes.pdf`. The TS client's `downloadVolumeFile(volume, path, { range, head })` takes either form.

**Over gRPC** (RFC HS P4) the same download is the server-streaming `DownloadVolumeFile` (`volume`, `path`, optional `offset` and `length`), and the inbox download's twin is `DownloadRunInboxFile` (`run_id`, `path`, `offset`, `length`). The first message carries `info` — what the HTTP headers say: `name`, `media_type` (the served type), `size` and `sha256` of the whole file, `origin`, `modified_at` (Unix nanoseconds), and the `offset` and `length` the data covers — and every later message up to 64 KiB of `data`, in order. `offset`/`length` are the counterpart of `Range` (`length` 0 = to the end; an `offset` past the end is `OutOfRange`); there is no `HEAD` counterpart. Both RPCs decide through the routes' own code, so every rule below holds as written, and they answer `NotFound` where the route answers 404 (the same text for a refusal and a missing file), `InvalidArgument` for 400, `ResourceExhausted` (`file_too_large`) for 413 and `Unavailable` for 503 (`audit_unavailable` in `ErrorInfo.reason` when the audit is down). `DownloadVolumeFile` asks `read volume:*` at its gate and the connector then asks `read volume:<name>` of the volume the request names; a deny of either is answered as the missing file (`NotFound`, the same text and `not_found` reason), never `PermissionDenied`, and is still logged as `acl_denied` (access rules that cannot be evaluated stay `Unavailable`); a token limited to certain agents needs `volume_files` for it. The Python client's `download_volume_file(volume, path, offset=, length=)` and `download_run_inbox_file(run_id, path, ...)` return the bytes with that info as one dict (`data` beside it), and `iter_volume_file` / `iter_run_inbox_file` yield the info and then each piece, for a file too large to hold; both take a `volume:<volume>:` reference as the path.

A client learns of the copy from the run's `file_stored` event (RFC HS S3), put on the run's stream and in its transcript after each file a `keep`, `copy` or `render` with `to` writes into a named volume (not the inbox, which `file_captured` reports, and not an ephemeral volume). A folder copy reports the first 100 files it placed one by one, and the rest in one summary event (below). Its `file` payload names the copy and the route, never the bytes:

```json
{"type": "file_stored",
 "file": {"ref": "volume:docs:board/minutes.pdf", "volume": "docs", "path": "board/minutes.pdf",
          "media_type": "application/pdf", "size": 48211, "sha256": "…", "run_id": "…",
          "from": "volume:inbox:rendered/minutes.pdf", "op": "keep",
          "download_path": "/v1/volumes/docs/files/board/minutes.pdf"}}
```

`op` is `keep`, `copy` or `render` (a render has no `from`). The same payload rides gRPC `Event.file` (type `file_stored`), the TS `AgentEvent.file` and the Python `AgentEvent.file` (`from` as `from_ref`). The event grants nothing: the route decides whether the viewer may read the file, so a card shown to someone else answers 404.

`download_path` is left out when the file went into a static volume whose entry does not say `downloads: true`: the route would answer 404 for it, so the event names the copy without a dead link. Dynamic volumes and static volumes with `downloads: true` keep it.

A folder copy that placed more than 100 files adds ONE summary event after its 100 per-file ones, so a large copy does not flood the stream (every file still gets its provenance record). `ref` (ending in `/`) and `path` name the destination folder, `from` the source folder, `size` is the total bytes of the files not reported one by one and `more_files` how many they are; `sha256` and `media_type` are empty and there is no `download_path` (gRPC, TS and Python carry `more_files` too):

```json
{"type": "file_stored",
 "file": {"ref": "volume:docs:in/batch/", "volume": "docs", "path": "in/batch",
          "media_type": "", "size": 9000, "sha256": "", "run_id": "…",
          "from": "volume:inbox:batch/", "op": "copy", "more_files": 250}}
```

- **Which volumes.** A dynamic volume (`VolumeDef`) of the caller's own tenant, served only at the path the runtime derives for it, or a static volume whose entry says `downloads: true` ([9d](#9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah)). Never the `dynamic_root` volume, an ephemeral volume, or the inbox (that is `GET /v1/runs/{run_id}/inbox/{path}`).
- **Who.** The file's **writer** and **operators**. The writer is the user whose run kept, copied or rendered the file there (or who uploaded it, when the keep carried a person's upload), as the file's provenance record says, and only while the file's bytes still hash to that record: a file changed since by any other path (Write, Edit, a workspace sync, someone on the host) has no writer. An admin may read any file. A tenant operator may read any file of its tenant's dynamic volumes; in a static volume, which every tenant shares, only a file whose record is its own tenant's. A file with no writer on record is an operator's only, and in a static volume an admin's only.
- **Everyone else gets 404**, the same body as a missing file: another user of the tenant, another tenant, a volume not opened to downloads, and a caller whose access rules deny `read volume:<name>` (not `403 acl_denied` on this route, nor `PermissionDenied` on `DownloadVolumeFile`; the deny is still audited as `acl_denied`). The route never says that a file exists to someone who may not read it.
- **Scope and tokens.** `runs:read`; ACL `read volume:<name>`. The route is off the run plane, so a token limited to certain agents needs the `volume_files` surface ([Limiting a token to certain agents](#limiting-a-token-to-certain-agents)).
- **The path** is relative and plain: a `..` segment, a leading `/`, a hidden segment, a backslash or a control character is `400`. The file is opened inside the volume's root; a symlink anywhere in the path, a directory or anything not a regular file is `404`.
- **The response** carries the inbox download's headers, from the same code: `Content-Type` only from a list of types a browser cannot run (anything else is `application/octet-stream`), `Content-Disposition: attachment`, `nosniff`, `Content-Security-Policy: sandbox; default-src 'none'`, `Cache-Control: private, no-store`, `ETag` and `X-Loomcycle-SHA256` (the sha256 of the bytes served), and `X-Loomcycle-Origin` (the record's source, `run` or `client`, else `unknown`). Ranges and conditional requests work.
- **Exactly the bytes allowed.** Where the answer rests on the file's hash (a writer, or a tenant operator in a static volume), the bytes are copied while they are hashed and the copy is served, so a write to the file in the meantime cannot reach the caller. A file larger than `LOOMCYCLE_FILE_MAX_BYTES` is not copied: such a caller gets `413 file_too_large`; an admin, or the tenant operator of a dynamic volume, is served the file itself. A file that changes while it is read is `503`.
- **Audit.** Each `GET` (and each gRPC download) is recorded as `volume_file_downloaded` with the caller, the volume, the size and the sha256, never the file's path or name. A download the audit cannot record is refused (`503 audit_unavailable`).
- **Several servers.** A dynamic volume lives under the `dynamic_root` and a static one where you mapped it. With storage every server shares, any server answers; without it, a server that does not hold the file answers `404`.

### 9d.3 Volumes console tab (RFC AH Phase 4)

The embedded Web UI (`/ui`) has a dedicated **Volumes** tab (admin-gated, alongside Library / Integrations / Channels / Schedules) to view and manage volumes for the operator's tenant. It's a thin client over the HTTP surface — no new runtime behaviour.

- **Persistent.** A flat table of static volumes (read-only — the operator yaml is ground truth, including the `dynamic_root`) plus the tenant's dynamic `VolumeDef`s. Dynamic rows support **Delete** (non-destructive — unmaps the volume, keeps files) and **Purge** (destructive — `RemoveAll`s the directory tree). A **Create** button provisions a dynamic volume by name + mode (the runtime derives the path). A **bound by** column shows which agents bind each volume.
- **Ephemeral.** A read-only table of the tenant's live ephemeral volumes (auto-purged at run completion), polled every ~10s.
- **Purge is type-to-confirm** — the operator must type the volume's name to enable the confirm button, distinct from the one-click Delete. The server-side `RemoveAll` fence (§6 of the RFC: re-derive, EvalSymlinks, strictly-inside, expected-prefix) remains the real guard.
- **Backed by two read-only endpoints** — `GET /v1/_volumes` (merged static + tenant dynamic) and `GET /v1/_volumes/ephemeral` (the tenant's live ephemeral volumes). Both are tenant-scoped from the authoritative principal (gated at `substrate:tenant`; admin satisfies). CRUD reuses `POST /v1/_volumedef`.

### 9d.4 Bashbox memory: `LOOMCYCLE_BASHBOX_OVERLAY_MAX_BYTES` (removed in v1.172.0)

Bashbox and `LOOMCYCLE_BASHBOX_OVERLAY_MAX_BYTES` were removed in v1.172.0. The variable set to a non-empty value refuses the start; remove the line. Nothing replaces it: a workspace runs commands on a worker with a disk quota of its own (`workspace.disk_quota_mb`). See [MIGRATING-FROM-BASH.md](MIGRATING-FROM-BASH.md#environment-variables).

## 9e. Config layering — stacking multiple config files (RFC AN)

`--config` is **repeatable**, and the files are **deep-merged left→right, last
wins** — so you can compose a bundled config with your own without copy-paste:

```sh
loomcycle --config bundles/document-agent/loomcycle.yaml \
          --config ~/.config/loomcycle/loomcycle.yaml
```

Put your authoritative file **LAST**: the bundle contributes its `agents:` (e.g.
`doc/manager`), and your file wins on `provider_priority` / `tiers` / `volumes` /
`defaults` — so the bundle's agent runs on *your* routing and reads *your*
`default` Volume. Containers/systemd that cannot pass flags mount the files into
`LOOMCYCLE_CONFIG_DIR` instead (layered in lexical order, before any `--config`).
The `LOOMCYCLE_CONFIG_FILES` variable that used to list files is no longer read:
set to a file list it stops the boot, since those files would silently not load.
Pass each file as `--config`, in the same order, or place them in the config dir.

**Section-per-file (`loomcycle.*.yaml`).** For a large config, split it by section
into sibling files next to `loomcycle.yaml` and they auto-layer with **no flags or
env** — run `loomcycle` (no `--config`) in the directory and it loads the base
`loomcycle.yaml` **plus every `loomcycle.*.yaml`** beside it, deep-merged in
lexical order after the base:

```
loomcycle.yaml            # defaults, agents — the small "main" file
loomcycle.providers.yaml  # providers: / models: / tiers: / provider_priority:
loomcycle.memory.yaml     # memory:
loomcycle.channels.yaml   # channels:
```

Because it's the same deep-merge, a section file simply *owns* its section (put
`providers:` in `loomcycle.providers.yaml` and leave it out of `loomcycle.yaml`).

**A `loomcycle.yaml` base brings its siblings however it's reached** — by
auto-discovery or by `--config loomcycle.yaml` — so
`loomcycle validate loomcycle.yaml` / `doctor` see the *same* split config the
server runs (no lockstep drift). `LOOMCYCLE_CONFIG_DIR` is unaffected: it already
layers every `*.yaml` in the directory.

**The CLI loads what the server loads.** `loomcycle validate`, `doctor`,
`agents list`, `migrate --config`, `tokens` and `audit` assemble their stack with
the same function the server boots and reloads with: presets (the primary
file's `presets:` key included, §9f), the config dir, the
named files, section files and the `auth.env` beside the last file. `--config` is
repeatable in each (and `validate` takes several paths), layered in the order
given, as the server's own flag is. With no file named (`loomcycle validate`,
`loomcycle doctor`, `loomcycle agents list`) they load what a bare `loomcycle`
would: the auto-discovered file, or the presets and config dir alone. A file
named explicitly must exist, as at boot. Each says which layers it loaded.

Two exceptions (`loomcycle hash agent --config <file>` is no longer one: it
loads that file's whole stack, so an agent that comes from a preset the file
names with `presets:` is found and hashes as deployed):

- `memory-calibrate`, `memory-eval-live` and `memory-eval-judge` use the same
  assembly without the auto-discovery: presets, the config dir and the files
  named with `--config`. They measure what ships, so a `loomcycle.yaml` that
  happens to be in the working directory is not loaded unless it is named.
- `tokens rewrap`, `audit verify` and `migrate` load the same stack, but warn
  where the server would refuse to start over a retired variable or a bad value
  in a variable they do not read, so that they still run when the server will
  not. A `LOOMCYCLE_PG_AUTOMIGRATE` that is neither `1` nor `0` is a warning
  for them too, and is read as `0`: they do not migrate the schema under a
  value they cannot read. They stop, as the server does, on anything about
  which store is opened.

A command given a file answers for a server started with `--config <that file>`
under the same environment, not for a server started without it. Two things
follow. The named file is the primary file, so a `presets:` key in the config
directory's `loomcycle.yaml` is refused when you name another file, exactly as
the server refuses it with that `--config`; to check a config-directory
deployment as it runs, name nothing (`loomcycle validate`). And a server started
with several `--config` flags is checked by naming the same files in the same
order: `loomcycle validate a.yaml b.yaml`. `doctor --config` takes one file.

Files are compared by resolved path. The config directory's `loomcycle.yaml`
named again with `--config` (by a relative path, another spelling or a symlink)
is one file: it is layered once, at its `--config` position, and stays the file
`presets:` is read from.

This pairs with runtime reload: edit a section file present at boot and
`POST /v1/_config/reload` picks it up. **Adding or removing** a section file after
boot is also picked up on reload — the reload re-globs the `loomcycle.*.yaml`
siblings (and re-reads `LOOMCYCLE_CONFIG_DIR`) fresh each time, so a newly-dropped
section file takes effect and a removed one is dropped, with no restart. (If a
removal leaves the candidate invalid, the reload fails `422` and the running
config is kept, never corrupted.)

Notes: a base `loomcycle.yaml` must exist (it may be minimal); `*.example.yaml`
siblings are ignored (so the shipped `loomcycle.example.yaml` left beside a live
config can't silently override it), but any *other* `loomcycle.*.yaml` in the
directory is loaded — mind dated backups like `loomcycle.2026-08.yaml`.

**The merge rule (one rule, all sections).** Files are merged at the YAML-tree
level *before* typed unmarshal, so a key's presence is explicit:

> **mapping ⊕ mapping → merge keys recursively. Otherwise (scalar, sequence, or
> type mismatch) → the later layer replaces.**

| Section | Merge result |
|---|---|
| `agents`, `models`, `mcp_servers`, `channels`, `volumes`, `user_tiers`, `webhooks`, `a2a_*`, `memory_backends`, `scheduled_runs`, `principals` | **by key** — a new entry is added; a same-named entry **field-merges** (last wins per field, matching the `LOOMCYCLE_AGENTS_ROOT` / `mergeAgentDef` precedent) |
| `tiers` | per-tier **by key**; each tier's candidate list **replaces** wholesale (or composes when the overlay tags it `!prepend` / `!append` — see below) |
| `provider_priority`, `context_plugins` | **replaced** wholesale by default; an overlay can **compose** instead by tagging the sequence `!prepend` / `!append` (RFC AQ — see below) |
| `defaults`, `concurrency`, `storage`, `interruption`, `hooks`, `memory` | **field-by-field** (a layer may override one field) |
| top-level scalars | last layer wins |

**Composing sequences — `!prepend` / `!append` (RFC AQ).** An overlay sequence
tagged `!prepend` merges its items in FRONT of the accumulated sequence;
`!append` merges them AFTER; an **untagged** sequence still replaces wholesale.
Duplicates (deep-equal) are dropped keeping the **first** occurrence — so
`!prepend`-ing a re-listed provider promotes it. A tagged merge is a deliberate
compose, so it is **not** a cross-layer conflict (no override warning, never trips
`LOOMCYCLE_CONFIG_STRICT`). This is what lets the embedded `oauth` / `local`
presets (§9f) be one-provider-per-file:

```yaml
# an overlay that puts OAuth on top WITHOUT restating the base matrix:
provider_priority: !prepend [anthropic-oauth-dev]
tiers:
  middle: !prepend [oauth-sonnet]
```

**Conflicts are explicit.** Every leaf a later layer *replaces* (a key set
differently in an earlier layer) is logged at startup
(`config layer override: <dotted.path> (set by <file>, …)`). Set
**`LOOMCYCLE_CONFIG_STRICT=1`** to make any cross-layer conflict a **fatal load
error** (recommended for production — an accidental clobber of `provider_priority`
or a host allowlist can't slip through silently). Adding a new key or re-setting a
key to the *same* value is not a conflict.

**An empty key replaces.** A key with nothing under it — typically a section whose
entries are all commented out — is a YAML null, not "no change", and by the rule
above it **replaces** what an earlier layer set there: a bare `providers:` in any
layer drops every built-in provider (it shows as `config layer override: providers`).
Comment the key out along with its entries.

**Notes.** Each file keeps its own `${ENV}` expansion (a later layer can't inject
into an earlier layer's text). The merged whole runs the **same `validate()`** as a
single file — layering only *assembles* a config, it can't produce one a single
file couldn't. A single `--config` is byte-identical to before. This is orthogonal
to the `.env.local` / `.env.insecure` split (§9c) — that's env vars; this is YAML.
Relative `system_prompt_file` paths resolve against the **last** file's directory
(bundles should inline the prompt or use an absolute path). An `include:` key
works only inside a preset built into the binary (§9f); in your own config file
it stops the load.

---

## 9f. Embedded presets & bundles (RFC AQ)

The binary ships a curated set of config layers so an install resolves a sane
base — and built-in agents — **without a source checkout**. Two kinds:

- **Presets** — pure provider/tier/model config (no agents, no secrets — only
  `token_env` *names*). `base` is the full provider matrix (mirrors the provider
  half of `loomcycle.example.yaml`); `oauth` and `local` are one-provider-per-file
  overlays that `!prepend` their provider onto `base` (§9e) — `oauth` puts
  Anthropic OAuth-dev on top, `local` puts Ollama on top, each keeping base's
  matrix as fallback. `bedrock` adds two Amazon Bedrock providers that
  authenticate with AWS credentials for `LOOMCYCLE_BEDROCK_REGION`, and routes
  nothing to them on its own (see "Amazon Bedrock with AWS credentials" in
  [PROVIDERS.md](PROVIDERS.md)). `workspace` declares the egress routes
  `pypi`, `pypi-files` and `npm` (GET and HEAD, no credential) for
  workspaces whose agents name them, and turns nothing on itself (see
  "Workspace workers").
- **Profile presets** — `personal` and `server` each stand for a whole stack,
  so a deployment selects one name instead of a list. A preset may list other
  presets and bundles under a top-level `include:` key; these two do:

  | Preset | Includes | Sets itself |
  |---|---|---|
  | `personal` | `base`, `local`, `chat`, `document-agent` | nothing: SQLite, SQL Memory on it and the loopback address are already the defaults |
  | `server` | `base`, `chat`, `document-agent`, `memory` | `metrics: {enabled: true, collect_system: true}` |

  Neither sets a volume, a sign-in gate, retention, a listen address or a
  secret: those are a host path, a decision about who gets in or what is
  deleted, or a credential, and stay yours. Their agents list tools such as
  `HTTP` and `WebFetch`, which stay idle: the switch that enables
  them (`LOOMCYCLE_HTTP_HOST_ALLOWLIST`) exists only
  in the environment, so no preset can set it. [`examples/profiles/`](../examples/profiles/) has a complete
  configuration for each, and `loomcycle init [--profile server]` writes its
  yaml, which names the preset with `presets:` (below).
- **Bundles** — a preset that *also* defines an agent and its skills **inline**
  (the top-level `skills:` map, §7). `document-agent` ships the `doc/manager`
  Document Assistant agent + its four skills — no skills directory, no
  `LOOMCYCLE_SKILLS_ROOT`. A bundle may also ship pure *declarations* rather
  than agents — `system-channels` is one.
- **`knowledge-base`** (opt-in) ships the links agent. `kb/linker` is a
  `code-js` pass that builds and maintains statements between a document's
  passages and the rest of the store, from rules the tenant ontology
  declares. Its layers:
  - the document's class, by the ontology's rules (the runtime's `classify`:
    one class by rule is applied, anything less certain is proposed); with
    `file: {root}`, a classified document also gets a name in its class's
    home;
  - anchors (report);
  - citations from the class grammar;
  - a concept scheme's terms, as `uses_term`, or `defines` in a definitions
    passage;
  - semantic relations judged by the tool-less `kb/verdict`, against
    candidates of `target_types` when given (else of the ontology's `@norm`
    classes, when it marks any) and never a copy or version of
    the document, after headings, contents lines, legends and short
    passages are skipped. A kind the tenant ontology declares itself may be
    proposed, with both quotes verbatim and outside the class's
    `@boilerplate`; `elaborates`, `conflicts_with` and `stricter_than` stay
    in the report. A pass whose verdict calls mostly failed ends `failed`,
    and `time_budget_seconds` (25 minutes) stops it `budget_stopped` with
    its report;
  - with `check_against`, a comparison of each passage with the norms it
    answers to, written as a report document (not a legal opinion), never
    as statements;
  - upkeep of the statements already there: verify, expire, demote, merge,
    re-point or flag, and with `rejudge: true` a second verdict on a
    model-made statement whose text changed. A person's statement is only
    verified or flagged.

  It runs on one document, drains the `documents/ingested` queue (`queue:
  documents`, user scope by default, or tenant scope on a deployment that
  re-declares the channel `scope: tenant` because its documents live there)
  or the `memory/subjects` queue of adopted, merged, re-typed, removed and
  erased subjects (`queue: subjects`, tenant scope), checks one subject's statements, or sweeps a Path subtree least recently verified
  first. A sweep reports the expired statements a purge may delete and deletes
  them only with `purge: true`; a rejected statement is never purged. `write:
  report` (the default) only counts, while `write: propose` takes a scope
  lease and writes. The bundle installs no schedule. It needs
  SQL Memory and a confirmed ontology; the
  semantic layers also need an embedder on the Postgres vector tier and a
  `low` tier. Input, report and limits:
  [`bundles/knowledge-base/README.md`](../bundles/knowledge-base/README.md).
- **`skybits-sync`** (opt-in) keeps tenant Documents under `/skybits` in
  step with one Skybits account, read through a tenant MCP server named
  `skybits`. `skybits/sync` (`code-js`) lists and diffs the account against a
  manifest in tenant SQL Memory and, in `apply` mode, spawns one
  `skybits/import` (`code-js`) per changed item: DOCX/XLSX export or download,
  extract with heading recovery, OCR for images, speech-to-text for
  recordings, a heading outline from the tool-less `skybits/structure`
  (validated line by line), then File import onto the work key
  `skybits:<id>` with `source.kind: skybits`. Items that cannot become text
  are `SourceStub` documents; removed and trashed items are marked with
  `mark_source`, never deleted; copies are proposed as `duplicate_of`. No
  Skybits write tool is on any agent. It needs
  SQL Memory and tenant `memory_scopes`/
  `sql_scopes` on the two code agents in an overlay, and installs no
  schedule. See [`bundles/skybits-sync/README.md`](../bundles/skybits-sync/README.md).

### A Starter that fans out over a document

A `starter` state reads its work from its `source`. By default that is one
channel; with `kind: document` it is one document, and its **top-level
sections** — the root's direct children, in document order — are the wave's
items:

```json
{"state": "review", "handler": {"kind": "starter",
  "source": {"kind": "document", "path": "/specs/acme", "scope": "user"},
  "fanout": {"agent": "reviewer", "per": "chunk", "max": 20},
  "prompt": {"input": "Review this section:\n{{starter.message}}"},
  "sink": {"channel": "verdicts"}}}
```

- **`path`** is a fixed absolute Path-tree path; variables are not supported.
- **`scope`** is `user` (default — the tree of the person the walk runs as, so a
  path in another user's tree reads as not found) or `tenant` (needs the same
  `memory_scopes` and `sql_scopes` tenant grants a Document read does).
- **`fanout.per`** is `chunk` (one run per section; `max` required) or `once`
  (one run holding every section).
- The document is **read once, when the wave dispatches**: an edit during the
  wave does not change the items, and a later visit to the state reads it again.
- Each run gets `{document_id, chunk_id, index, title, markdown}` in
  `{{starter.message}}` (`{{starter.messages}}`, an array, for `per: once`). The
  markdown is the section's whole subtree, rendered like `export_md` without
  metadata. It is data: a `{{…}}` written inside a section is never expanded.
  `binds` project from it (`title: $.title`).
- **More sections than `max` fails the walk**, naming both numbers — a document
  has no cursor, so dispatching the first `max` would drop the rest silently.
  Zero sections fails it too.
- `ack`, `source.wait` / `n` / `wait_ms` / `batch` and `per: message` are refused
  at create/fork: a document has no cursor and nothing to wait for.
- Sink, review, hooks, `timeout_ms` and walk stamping behave as for a channel
  Starter.

### Watching a team walk live

A team walk is a run, and its **`run_id` is also its walk id** — the correlation
stamped on the `parent_context` of every agent run the walk spawns. So one
handle answers "which walk is this" everywhere:

```sh
# start it and keep the handle
curl -XPOST …/v1/_teamdef -d '{"op":"run","name":"triage","mode":"detach"}'
# → {"run_id":"r_4325…","status":"running"}

# watch that walk, and its agents appear and finish, live
curl -N "…/v1/users/{user_id}/agents/stream?walk_id=r_4325…"
```

The filtered stream carries the walk's own run, its members and the runs its
members start. The walk's run is
`running` when the walk starts and ends `completed`, `failed` or `cancelled`.
While the walk is paused at a breakpoint — or on an iteration cap it escalated
to a person — its run is `running` with `awaited_state: "interrupted"`
(`awaited_on: "question"`), and a frame without `awaited_state` follows when
the pause ends, however it ends. `GET /v1/runs/{run_id}` reports the same
`awaited_state` while the walk is paused, and the walk's transcript records the
pause as an `Interruption` `ask` call and its result.

The same filter is on the `stream_user_run_states` MCP tool (`walk_id`). The
`stream_open` event echoes `filter_walk_id`, so a mistyped id shows up as a
wrong echo rather than as a workflow that quietly produced nothing.

The stream shows what happens from the moment you subscribe. To read the walk
as it stands — every run it has started so far, finished or not — list it:

```sh
curl "…/v1/runs?walk_id=r_4325…&limit=100"
# → {"agents":[{"run_id":"r_4325…",…}, …], "next_cursor":"run_…"}
curl "…/v1/runs?walk_id=r_4325…&limit=100&cursor=run_…"   # the next page
```

It returns the walk's own run, every member, and every run a member started
(its sub-agents, at any depth), oldest first, in pages of up to
1000 (default 100); `next_cursor` is empty on the last page. Unlike the user
listing (`/v1/users/{user_id}/agents`, 100 rows) it is not capped, and it needs
no client-side filtering. You may list a walk if you may read the walk's own run
(`GET /v1/runs/{run_id}`); otherwise it is the same 404 an unknown walk gets. The
same listing is `list_runs` with `walk_id` over MCP, the `ListWalkRuns` RPC over
gRPC, `listWalkRuns` in the TypeScript client and `list_walk_runs` in Python.

The walk's own row carries its `result`, as `GET /v1/runs/{run_id}` does:
`final_text` is the last state's output, and `terminal` names the end state the
walk reached — absent when it failed or was cancelled — so a team with two ends
(say `published` and `abandoned`) tells you which one it took. Member rows leave
`result` out, like every listing.

#### One run's children

Any run, in a walk or not, can be asked for the runs it started itself:

```sh
curl "…/v1/runs?parent_run_id=r_0d07…&limit=100"
# → {"agents":[{"run_id":"r_2452…","parent_run_id":"r_0d07…",…}, …], "next_cursor":""}

curl -N "…/v1/users/{user_id}/agents/stream?parent_run_id=r_0d07…"
```

The listing returns the run's direct children, the runs whose `parent_run_id`
is that run, of every status, oldest first, paged like the walk listing. The
run itself is not in it, and neither are its grandchildren: ask again with a
child's id for those. You may list a run's children if you may read the run;
otherwise it is the 404 an unknown run gets. Pass `walk_id` or `parent_run_id`,
not both. It is `list_runs` with `parent_run_id` over MCP, the `ListChildRuns`
RPC over gRPC, `listChildRuns` in the TypeScript client and `list_child_runs`
in Python.

The stream filter is the same rule, live: only events whose `parent_run_id` is
that run. The `stream_open` event echoes it as `filter_parent_run_id`. It is on
`stream_user_run_states` over MCP and gRPC (`parent_run_id`), `parentRunId` in
the TypeScript client and `parent_run_id` in Python. With `walk_id` as well, an
event must pass both.

Every run a walk state starts — an agent and its consolidator, each parallel
member, a standalone consolidator, a starter's wave — carries `walk_id` plus
`state` (the state id it ran in) and `state_visit` on its `parent_context`.
`state_visit` is the walk's own ordinal of state visits (1, 2, …): the runs of
one visit share it, and a revisit of the same state — a pushback loop, or a
`continue` on an iteration cap — gets a new one. A starter's wave members also
carry `wave_id` and `wave_index`, so a client can group a fan-out by wave and
order it by position. The walk's own run is the one whose `run_id` equals the
`walk_id`.

A run a member starts with the `Agent` tool, and any run that one starts, is
not a member and still belongs to the walk. It carries the member's `walk_id`,
`state` and `state_visit`, so it is in the walk's listing and on its stream.
Tell the two apart by `parent_run_id`: a member's is the walk's `run_id`, a
sub-agent's is the run that started it. The wave fields and the board fields
stay the member's alone, so a wave's width is the runs its starter dispatched.
A walk a member starts is such a run too: its own run carries the outer walk's
fields, and the runs it starts carry its own `walk_id`.

### Armed subscriptions — a promoted team that runs itself

`LOOMCYCLE_TEAM_SUBSCRIPTIONS=1` (default **off**) drives a **promoted** team
whose entry state is a `starter`: when its source channel has work, the walk
starts, with nobody asking for it.

⚠️ **This is the only part of the runtime that starts agent runs unprompted.**
Turning it on turns the definition plane into a spend commitment — every message
on a subscribed source becomes a wave of agent runs. Arrive at it deliberately.

- **Promote arms, retire disarms.** There is no arming bookkeeping: each tick
  asks the store what is promoted, so a retired, deleted or unpromoted team is
  simply not in the answer — nothing to leak, nothing to reconcile after a
  crash. `TeamDef op=retire` reports `sources_released` so you can see which
  wires the workflow was reading.
- **A Starter that reads a document is never armed.** It has no channel to wake
  on and no cursor to say what is new; promoting it only selects the version
  `op=run` resolves by name.
- **The source must be `scope: tenant` or `scope: global`.** A sweep has no user
  and no agent, so an `agent`- or `user`-scoped source is refused rather than
  guessed at — picking one of its per-user queues would silently drive one and
  let every other accumulate.
- **One replica at a time.** Cluster deployments gate each team behind a
  Postgres advisory lock held for the whole walk, so two replicas never dispatch
  the same wave concurrently. Single-replica needs no coordinator.
- **A walk runs as its promoter.** Nobody asks for a subscribed walk, so it is
  confined by whoever last promoted the team: that caller's operator-key
  restriction and isolation, and (with access control, `LOOMCYCLE_ACL`) that
  caller's rules as they stand at each walk — `run team:<name>` is asked for
  the promoter, and every member is narrowed by the promoter's rules and asked
  `spawn agent:` for them. A deny, or rules that cannot be read, starts no walk
  and leaves the message on the source. Promoting is what arms a team, so
  re-promoting is how you change whose authority it runs under. A team promoted
  before the promoter's confinement was recorded runs isolated, and one promoted
  before the promoter's identity was recorded runs without rules; both log once,
  and promoting the team again fixes either.
- **A failing walk backs off** (exponential, capped at 10 minutes, cleared by a
  success). A failed walk does not ack its source, so without this a poison
  message would drive the same failure every tick.
- The sweep runs every 15 seconds: the worst-case latency between a message
  landing and its wave starting.

**`system-channels` — the runtime's own `_system/*` channels.** Declares the
five a workflow can actually read, so a Starter can source a clock or an
interruption feed without hand-written yaml:

| channel | kind | publisher |
|---|---|---|
| `_system/heartbeat-1m` / `-5m` / `-1h` | cadence, `period:` | the heartbeat goroutine |
| `_system/interrupts/pending` | event | `Interruption` op=ask |
| `_system/interrupts/resolved` | event | the resolve endpoint + sweeper |

⚠️ **A ticker writes a row every period, on every deployment, forever** — the
1-minute one is 1,440 rows a day whether or not anything reads it. That is why
this is a bundle rather than an always-on default: `LOOMCYCLE_PRESETS=base,system-channels`
opts in, and an install that never selects it starts no heartbeat goroutine and
declares no `_system/` channel. Each ticker's `default_ttl` is **twice its
period** and `max_messages` is 5, so a clock keeps no history — a heartbeat
means *now*, and a long TTL would let a Starter that was down fire immediately
on a stale tick.

Agents can never publish to a `_system/` channel regardless of ACL; the prefix
is reserved for the internal publisher and the admin endpoint. Declare a
consumer, not a producer.

Two names in the runtime's event-driven registry are deliberately **absent**:
`_system/runtime-state` and `_system/provider-events` have no publisher in the
runtime today, so declaring them would ship channels that can only ever be
empty — which reads as a broken feature rather than an unused one. They stay
reserved; wire a publisher before wiring a consumer.

List + read them (works on any install, no source tree):

```sh
loomcycle presets                  # name / kind / includes / description table
loomcycle presets show base        # print a unit's YAML (read or fork it)
loomcycle presets show server      # the same, led by the stack it expands to
loomcycle env-template             # print the embedded .env.insecure.example
```

On a no-shell deployment the same three are read-only in the **Web UI Settings
hub** (the top-right gear → **Presets**, admin-only) — backed by
`GET /v1/_presets`, `/v1/_presets/{name}`, `/v1/_env_template`.

**Selecting them.** Three ways, the first that is set wins: the repeatable
`--preset` flag; `LOOMCYCLE_PRESETS=base,document-agent` (comma-separated,
ordered); a top-level `presets:` list in your primary config file. Each layers
the named units as the **base** of the config stack, under your files:

```yaml
# loomcycle.yaml
presets: [personal]
```

- **Which file.** `presets:` is read from one file: the last `--config`, else
  the auto-discovered `loomcycle.yaml`, else `loomcycle.yaml` in
  `LOOMCYCLE_CONFIG_DIR`. In any other layer (another file of the config
  directory, an earlier `--config`, a `loomcycle.*.yaml` section file) it stops
  the load and names the file, so the selection never depends on layer order.
- **The environment wins**, as for every setting that has both forms. When
  `--preset` or `LOOMCYCLE_PRESETS` is set, the file's list is not layered; if
  the two would give different stacks, an advisory at boot, in `loomcycle
  validate` and in `loomcycle doctor` names both.
- **Read at every load.** A config reload re-reads the key.
- **Trust.** A preset named in the file is trusted exactly as the file is,
  because a preset is yaml and yaml carries things that matter: agents and
  their tools, MCP servers, sign-in clients. What a preset cannot do is turn
  on one of the switches that exist only in the environment: dynamic
  stdio MCP servers, privileged tools for MCP-registered agents, the HTTP
  tools' host allowlist, the operator-key restriction, the access-control
  mode, open mode. None has a yaml form, so no layer of yaml can set one. The
  units built into the binary are further held, by a test, to a closed list
  of keys: none sets `volumes`, `principals`, `retention`, `storage`, `hooks`,
  access-control lists, anything under `auth` except `auth.clients` (the
  `loomboard` preset registers its desktop app as a sign-in client; that
  admits no one without a gate), or anything under `workspace` except a
  route's `url` under `workspace.egress.routes` (the `workspace` preset's
  public registries). A name the binary does not carry stops the
  load, naming the key and the file.
- The key selects layers; it is not a setting. It does not appear in the
  merged config and does not count as an override under
  `LOOMCYCLE_CONFIG_STRICT`.

```sh
# OAuth-first base + the Document Assistant, under your thin overlay:
LOOMCYCLE_PRESETS=base,oauth,document-agent loomcycle --config ~/.config/loomcycle/loomcycle.yaml
```

Because `oauth` / `local` `!prepend` (§9e), `base,oauth` resolves to OAuth on top
with base's providers retained as fallback — no restatement of the matrix.

**`include:`.** A preset that lists others is expanded where it is selected:
its includes are layered first, depth-first and in the order written, then the
preset itself, so its own keys win over what it includes. Each unit is layered
once, and a preset decides the order of what it stands for: a unit you select
by name that a preset selected after it also includes is layered where that
preset places it, and an advisory says so. `LOOMCYCLE_PRESETS=local,personal`
therefore layers `base, local, chat, document-agent, personal`, the same as
`personal` alone (were `local` layered first, `base`'s plain tier lists would
replace what `local` prepends). A unit a preset selected earlier already
brought in is not layered again: `server,chat` gives one `chat` layer, under
`server`. A unit no selected preset includes keeps its written position. To
override a bundle a profile includes, do it in your own config file, which is
layered over every preset. An include cycle or an unknown name stops the load and
names the chain. The boot log line `config: layering N embedded
preset(s)/bundle(s) as base: …` names the layers after expansion.

`include:` works only inside a preset built into the binary. In your own
config file it is refused with an error that says so: the schema ignores an
unknown top-level key, so an `include: [base]` there would load nothing and
say nothing. Compose your own stack with `presets:` (or `LOOMCYCLE_PRESETS`)
and `--config`.

The **full precedence chain** (base → top, last wins, RFC AN merge):

```
embedded presets (--preset, else LOOMCYCLE_PRESETS, else presets: in the primary file; in order)
  → LOOMCYCLE_CONFIG_DIR/*.yaml   (a dir of layers, lexical order)
  → --config flags                (your authoritative overlay, wins)
```

`LOOMCYCLE_CONFIG_DIR` (RFC AQ) is a directory whose `*.yaml` / `*.yml` files
layer as a group in lexical filename order (so prefix them `10-`, `20-`, …) —
handy for a mounted overlay dir or an image-baked drop-in set. A set-but-missing
dir is a fatal error; an empty dir is fine.

The directory is also where content is looked for by default: its `skills/`,
`agents/` and `help/` subdirectories, when they exist, are the skills root, the
agent-file root and the help-topic overlay. `LOOMCYCLE_SKILLS_ROOT`,
`LOOMCYCLE_AGENTS_ROOT` and `LOOMCYCLE_HELP_ROOT` override them, and setting one
to the empty string declines the default (where a blank value cannot be
entered, such as an install wizard, point it at an empty directory). The boot
logs each root it adopted this way. In an adopted `agents/` directory a `.md`
file with no frontmatter is skipped, and logged: such a file is a prompt body
or a README, not an agent definition. A directory named by
`LOOMCYCLE_AGENTS_ROOT` loads every `.md` file, as before. Only top-level
`*.yaml` files are layers, so nothing in a subdirectory is read as config.

So `base` supplies the provider matrix, `document-agent` registers `doc/manager`
with its skills, and your `--config` wins on anything it sets (e.g. retarget the
agent's tier, narrow its `tools` — you can't *widen* it past the def's
ceiling, or swap a skill body by re-declaring its key). Selecting presets with
**no config file at all** boots from the embedded base alone (the bare-start
case). An unknown unit name is a **fatal** error listing the available names.

**Opt-in.** With `LOOMCYCLE_PRESETS` unset, no `--preset` and no `presets:` in
the primary file, boot is exactly as before (no presets) — embedded presets are
a deliberate opt-in, not a silent new base. `document-agent` needs SQL Memory + a
`middle` tier to actually run; absent those it's a registered-but-idle def.

---

## 9g. Model kinds and the `decision:` block

**Model kinds.** A `models:` alias can declare what the model is for:

```yaml
models:
  local-medium:    { provider: ollama-local, model: qwen3.8 }                 # kind: chat (the default)
  local-embedding: { provider: ollama-local, model: bge-m3, kind: embedder }
  decide:          { provider: ollama-local, model: nimble, kind: decision }
```

| where an alias is used | kind it must have |
|---|---|
| an agent's `model:`, a tier candidate, the listwise memory reranker, the unit generator, `memory.classifier.chat` | `chat` |
| the `decision:` block, a memory reranker with `kind: decision`, `memory.classifier.decision` | `decision` |
| `memory.embedder.model` | `embedder` |
| `transcription.stt.model` (§9h) | `transcriber` — the tag is required here; an untagged alias is refused |
| `speech.voices.<language>.model` (§9i) | `synthesizer` — the tag is required here; an untagged alias is refused |
| `media.profiles.<name>.model` (§9r) | `image_generator` — the tag is required here; an untagged alias is refused |

- A tagged alias in the wrong place **fails config load**; the error names the alias, its kind and the place.
- An **untagged** alias used as a decision model or an embedder still loads, with a warning at boot and in `loomcycle validate` naming the alias and the tag to add. A later release will make this a failure, so tag them now.
- An untagged alias used as a chat model says nothing. A plain model name (not an alias) is never checked.
- `GET /v1/_models` reports a tagged alias's kind. The kind is never a routing input.

**The `decision:` block** lists the decision models a deployment may ask:

```yaml
decision:
  default: decide                 # required when the block is set
  models: [decide, decide-deep]   # optional; omitted = every alias tagged kind: decision, plus the default
  provider: ollama-local          # only for plain model names in the list
  timeout_ms: 30000               # default 30000; one call, not its wait for a slot
```

- The block has no cap of its own. How many decisions are in flight to a provider is that provider's decision lane: `providers.<id>.lanes.decision.max_concurrent`; with no lane set, a built-in floor holds them to 4 in flight. (`decision.max_concurrent` was removed; a config that sets it fails to load.)

- Config load fails on: a `model_pattern` alias, an undeclared provider, a provider with no decision support (only Ollama has it today), a plain model name with no `decision.provider`, an alias tagged another kind, or an unknown key in the block.
- With `models` omitted, every alias tagged `kind: decision` must be buildable, or load fails.
- No block means the capability is off. Changing the block needs a restart.
- The embedded `local` preset (§9f) ships a `local-decide` alias (`ollama-local` / `nimble`) and no block: add `decision: { default: local-decide }` to your own config to turn it on.
- An agent narrows its own list with `agents.<name>.decision: {default, models}`; it can only narrow.

**Seeing them at run time.** `GET /v1/_routing` and the Web UI's routing page show both kinds under "service models", beside the media profiles (§9r):

- **The embedder**, with the alias `memory.embedder` names and what its calls have done since boot: `untried` (nothing embedded yet, so unknown), `ok` or `failing`, with counts. This is observed, not probed, because the embedder may call a host other than its provider's.
- **Each decision model**, with its provider's reachability and whether the provider lists the model. For Ollama, listed means pulled; a bare name also matches its `:latest` tag.
- Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a tenant sees only the decision models it can key.

See [`docs/DECISION-MODELS.md`](DECISION-MODELS.md) for the request and answer formats, the four surfaces and billing.

## 9h. Transcription — OCR and speech-to-text

> **OCR and speech-to-text both run.** OCR on `File op=extract`, speech-to-text on `File op=transcribe` (and `extract` on a recording); see the `File` tool in `docs/TOOLS.md`. The `command`, `http` and `gemini-audio` engines arrive in a later release.

Scans, photos of documents and recordings carry no text an extractor can read. The `transcription:` block names the engines that turn them into text, and what a run may spend. Absent, both engines are off.

```yaml
providers:
  whisper-local:              # any server with the OpenAI /v1/audio/transcriptions shape
    driver: openai
    base_url: http://speaches:8000/v1   # includes /v1
models:
  whisper: { provider: whisper-local, model: <the model id your server serves>, kind: transcriber }

transcription:
  ocr:
    engine: vision            # required: vision | off
    tier: middle              # default middle; resolved like the describe-images pass
    model: ""                 # optional models: alias (kind: chat); pins the model, tier is then ignored
    language: uk+ru           # default uk+ru; up to three codes joined by +
    max_pages_per_call: 100   # default 100 (never above max_pages_per_run)
    max_pages_per_run: 300    # default 300
    ocr_min_chars_per_page: 40   # default 40; below this a page counts as a scan
    max_tokens_per_page: 2000    # default 2000
    rasterize: { command: "pdftoppm -r 150 -png {in} {out_prefix}" }   # optional; must contain {in}
    prompt_template: ""       # optional; replaces the built-in OCR instruction (operator-only)
  stt:
    engine: openai-audio      # required: openai-audio | off
    provider: whisper-local   # required for openai-audio: a provider on the openai driver
    model: whisper            # required for openai-audio: an alias tagged kind: transcriber, naming a model
    language: uk              # default uk (or the first of languages); exactly one code
    languages: [uk, ru, en]   # optional; the only languages a request may name, language among them
    vocabulary: ""            # optional names and terms; folded to one line, at most 400 characters
    diarize: auto             # auto | on | off, default auto
    max_minutes_per_call: 120 # default 120 (never above max_minutes_per_run)
    max_minutes_per_run: 300  # default 300
    chunk_minutes: 10         # default 10 (never above max_minutes_per_call)
    chunk_overlap_seconds: 2  # default 2; 0 means the default
    timeout_s: 1800           # default 1800; one engine request and one conversion
    accepts: [audio/wav]      # optional; the types the engine reads whole (default: OpenAI's list); WAV is always read
    media: { command: "ffmpeg -nostdin -loglevel error -i {in} -ac 1 -ar 16000 -f wav {out}" }   # optional; must contain {in} and {out}
```

- `loomcycle validate` fails on an unknown key, a missing `engine`, a negative number, a per-call cap above its per-run cap, an unknown language code, an empty or repeating `languages` list or a `language` not on it, an OCR `model` that is not a chat alias, an STT `provider` not on the `openai` driver, an STT `model` not tagged `kind: transcriber` (or served by another provider, or given as a `model_pattern`), an OCR helper command without `{in}`, and a `media` command without `{in}` and `{out}`.
- `command` and `http` (both engines) and `gemini-audio` (STT) are refused as not available yet.
- Whether the OCR model can read images is checked when the engine is built, not at load.
- **Speech-to-text, how a recording is sent.** A PCM WAV is cut by the runtime into `chunk_minutes` pieces under 25 MB each, every piece after the first reaching `chunk_overlap_seconds` back; the overlap's repeat is removed. With `media.command` every other format is converted to a mono 16 kHz WAV first (the converter runs without a shell, scrubbed env, on a copy in a scratch folder of the inbox), then cut. Without it, a file goes whole only if the engine reads its format (OpenAI's list: wav, mp3, mp4/m4a, ogg, flac, webm; or `accepts` when set), it is under 25 MB and within `max_minutes_per_call`; otherwise the call is refused naming `transcription.stt.media.command` — never truncated.
- **An engine that reads only WAV.** Ollama's `/v1/audio/transcriptions` (Qwen3-ASR, Gemma) reads WAV and nothing else. Set `accepts: [audio/wav]` so `GET /v1/_speech` does not offer webm and a browser recording is converted first (with `media.command`) or refused with 415, not sent and answered 502.
- **Engines without timestamps.** A model that answers with plain text (Qwen3-ASR, `gpt-4o-transcribe`) gives the runtime nothing to place the overlap by, so the overlap between pieces is removed by text: the longest run of two or more words that ends one piece and starts the next is kept once. Qwen3-ASR's `language <Name><asr_text>` header is removed from each piece; `language None` with nothing after it is no speech, and the name fills the response's `language` when the request named none.
- **Minutes.** A WAV is measured from its samples (a header whose byte rate disagrees with its sample format is refused). Anything else counts at least its size at 8 kbit/s and at least its header's claim, so a header can only over-count; the counter and the ledger are then reconciled to the duration the engine reports. Minutes are reserved on the run and the run tree before the first request and given back for pieces never sent.
- **A CPU-only whisper host.** The audio request uses a client with no response-header timeout, bounded by `timeout_s` (default 30 minutes); a 10-minute piece can take several minutes on CPU. A `large-v3-turbo` model (int8) is the CPU choice, `large-v3` with a GPU; the model id is whatever the whisper server lists. In containers, the converter and the PDF renderer run in conversion workers from the `denngubsky/loomcycle-worker:<version>` image (the same binary on Debian slim with `ffmpeg` and `poppler-utils`, amd64 and arm64; [WORKERS.md](WORKERS.md)). The runtime image itself stays distroless; `loomcycle-media` is retired.
- **The helper commands run as the loomcycle user.** `transcription.ocr.rasterize`, `transcription.stt.media` and `speech.encode` start without a shell, in a scratch folder, with a scrubbed environment and a timeout, but they parse untrusted files and can read whatever the loomcycle process can. To confine them, set `LOOMCYCLE_HELPER_WRAPPER` to a command that runs its arguments in a sandbox. Every helper starts in its own job folder (its working directory), and its `{in}`, `{out}` and `{dir}` paths are all inside that folder, so a sandbox needs only that one folder writable: not the inbox root, not other jobs' folders, not `TMPDIR`. Because the wrapper is split into words with no shell, put the sandbox in a small script that binds its own working directory. Example `/usr/local/bin/loomcycle-helper-sandbox` (Linux, bubblewrap, mode 0755; `LOOMCYCLE_HELPER_WRAPPER=/usr/local/bin/loomcycle-helper-sandbox`):

  ```sh
  #!/bin/sh
  # Runs in the job's scratch folder: bind only that folder, hide the rest.
  exec bwrap --ro-bind /usr /usr --ro-bind-try /bin /bin --ro-bind-try /lib /lib --ro-bind-try /lib64 /lib64 \
    --ro-bind-try /etc/fonts /etc/fonts --proc /proc --dev /dev --tmpfs /tmp \
    --bind "$PWD" "$PWD" --chdir "$PWD" --unshare-all --die-with-parent --new-session -- "$@"
  ```

  The host's `/tmp`, home directories, the loomcycle data directory and the other tenants' inboxes are not visible, and the network is off. With the root read-only and nothing bound writable, every conversion fails at `{out}`. (This example is not exercised by the test suite; try it with your helpers before relying on it.) The wrapper is split into words by the same rules as a helper command (quotes, no shell, no placeholders), loaded and checked at startup, and every helper then runs as `<wrapper words> <helper program, by its resolved path> <helper arguments>`, each one its own argument. The wrapper must exist on the host; a missing one fails the helper call, naming it. An `ffmpeg` command always gets `-nostdin` and, before each `-i`, `-protocol_whitelist file,pipe`, so a recording that is really a playlist or a concat list cannot fetch a URL or open another protocol; an option already in the template is kept as written. Local files a demuxer opens (an HLS playlist naming a file segment) are still within ffmpeg's own extension checks only; the wrapper is what limits them.
- Speech-to-text is priced per minute of audio: `pricing.models."<provider>/<model>": { per_minute: 0.006 }`, billed by the second, plus token prices for a model that reports tokens (e.g. `gpt-4o-transcribe`).

**Per agent.** An agent opts in to OCR, may lower the caps, and may name its own OCR model:

```yaml
agents:
  doc-reader:
    transcription:
      ocr: auto                # auto | always | never — default never (OCR is billed per page)
      ocr_model: local-vision  # optional models: alias (kind: chat): this agent's OCR model
      stt: on                  # on | off — default on when the operator configured an engine
      max_pages_per_run: 50    # at most transcription.ocr.max_pages_per_run
      max_minutes_per_run: 60  # at most transcription.stt.max_minutes_per_run
```

- A cap above the operator's is **refused** at config load and at AgentDef create/fork, naming both values. At run time the lower of the two applies, so an operator who lowers a cap later still binds stored agents.
- `ocr_model` (RFC GV D9) must be a `models:` alias of kind chat, checked at config load and at AgentDef create/fork. The agent's OCR passes, dry runs included, use it before the operator's `transcription.ocr.model` or tier, so one agent can be held to a local model while the rest of the deployment reads scans elsewhere. A model that cannot read images is refused, naming the setting that chose it. If the alias stops resolving, the call is refused; it never falls back to the operator's model.
- With no engine configured, the agent's setting is accepted and has no effect.
- The block is set in yaml or the AgentDef overlay, merges per field on a fork, and is part of the agent's content hash. A run cannot override it.

**What a run reports.** Each OCR or speech-to-text pass a `File` tool call makes emits one `transcription` event: on the SSE stream, as a transcript row, on gRPC as `Event.transcription` (`TranscriptionInfo`), typed in the TS and Python clients (`AgentEvent.transcription`), and as one line in the Web UI's run views (`⟲ OCR scan.pdf · 12 pages · claude-haiku-5-5 · $0.04 · ok`). It carries the source `ref` and the `out` ref of the Markdown written, `purpose` (`ocr` | `stt`), `engine`, the `provider` and `model` called, `pages` or `seconds`, `input_tokens` and `output_tokens`, `cost` and `currency` (absent when the pair is unpriced, which is not the same as free), `status` (`ok`; `partial` when a cap or an engine error stopped it after some units, and what was written stays; `failed`), `dry_run` (an estimate: no engine was called and nothing was spent), `error` (why the pass failed or stopped early: set on `failed`, and on `partial` when a cap or an engine error stopped it; never a secret, a URL's query or the file's content) and the `run_id` whose tool call made it. Never the text. It is a record for the operator, not model input: a resumed run's conversation does not include it.

**What it costs.** OCR and speech-to-text calls land in the same usage ledger as chat calls, tagged with a `purpose` (`ocr` | `stt`; the full list is below). `GET /v1/_usage?group_by=purpose` returns one row per purpose; purpose combines with the other dimensions (`group_by=tenant,purpose`, `provider,model,purpose`, …), and the rolled-up archive keeps purposes apart, so older windows split too. Every row also carries `audio_seconds` — the audio its speech-to-text calls transcribed — and a row with none omits the key, so a chat-only report reads as before. The gRPC `UsageReport` RPC (`UsageAggregate.purpose` / `audio_seconds`), the TS `usageReport({ groupBy: ["purpose"] })` and Python `usage_report(group_by=["purpose"])` clients, and the Web UI Usage pages (below) all carry it. Allowed dimensions: `tenant,user,provider,model,source,purpose,tier,user_tier,agent,class,function_key`.

**Reports for charts.** `GET /v1/_usage` also takes:

- `bucket=hour|day|week|month` — split the window into UTC periods (weeks start on Monday); every row then carries `period`, its start. The archive keeps whole days, so `hour` is refused for a window that starts before `detail_since` (the oldest instant the per-call ledger still holds, returned on every report while the sweeper runs).
- `top=N` (at most 50) and `top_by=cost|tokens|calls` — keep the N largest values of the first `group_by` dimension over the whole window and fold the rest into rows marked `"other": true`, so a chart gets a handful of series and a remainder.
- A filter per dimension, by its own name: `model=a,b`, `tier=high`, `class=background`, `user=…`, and so on (values OR'd, dimensions AND'd). `tenant` is not a filter: it stays the admin's focus, and a tenant operator's report is confined to its own tenant whatever it filters on.
- `group_by=tier,user_tier,agent,class` — `class` is `foreground` or `background`, derived from the purpose; `agent` reads only the per-call detail, since the archive keeps no agent.
- `group_by=function_key` and `function_key=…` (RFC HZ) — the `parent_context.function_key` of the run each call was charged to: a run's own turns, its sub-agents' turns (they inherit the key) and the background calls charged to it (compaction and recap summaries, a tool's OCR or speech pass, a rerank, an embedding). A call charged to no run (a gateway call, an operator route's document job) has no key, and calls with no key form the row whose `function_key` is empty (the key is then absent from the row). The filter is an exact match, at most 256 bytes like the field; a comma separates values here, so a key containing one cannot be named in this query (the gRPC `filters` can). The archive keeps the key, so a key's figures reach past `detail_since`: `GET /v1/_usage?function_key=app:project:alpha&group_by=model` is one piece of work's spend by model. Who sees what is unchanged: a member still gets only its own rows, and a key never reaches past the caller's tenant. **The key is caller-set: it names a bucket and grants nothing, so anyone who may start a run may book spend under any key in their tenant; use a key that many runs share (a project, a feature), not one per run, which would keep the archive from folding days together.** Rows written before this version have no key.

Rows also carry `input_chars`, the characters text-to-speech and embedding calls sent. The gRPC `UsageReport` RPC (`bucket`, `top`, `top_by`, `filters`), the TS `usageReport({ bucket, top, topBy, filters })` and the Python `usage_report(bucket=…, top=…, top_by=…, filters=…)` take the same parameters.

**The Usage pages.** The Web UI's usage report (left menu, *cost & models → usage*) is a tab per report — overview, models, providers, tiers (model or user), users, tenants (admin) and background — each with headline figures, a donut of shares (the five largest and "other"), use over time per hour, day, week or month (lines or stacked bars, optionally against the previous period) and a ranked table. One filter bar sets the period (UTC), the step, the measure (cost, tokens, calls, audio minutes, characters) and the currency when a window holds more than one. Clicking a slice, a legend entry or a row adds a filter that narrows every tab; the whole state is in the URL, so a report can be linked, and any table exports as CSV. The Users and Tenants tabs show each one's month-to-date tokens against its budget (the soft limit as a tick, a straight-line projection to the month's end, and whether it is over the soft or at the hard limit); the Models tab shows how fast each model answered.

**How fast each model answered.** `GET /v1/_usage/speed` (same `from`, `to`, `tenant` and dimension filters as the report, and the same tenant scoping) returns, per provider and model, over its latest 500 timed calls in the window: `duration_p50_ms`, `duration_p95_ms`, `ttft_p50_ms` (time to the first token) and `output_tokens_per_s` (output tokens per second of decode). Timings are kept in the per-call detail only, so the window stops at `detail_since`.

**What every usage row was for, and its tier.** Every model call the runtime makes on someone's behalf is a usage row, and its `purpose` says why. *Foreground* — what a person or caller asked a model for: `chat` (an agent's own turns) and `gateway` (a call through `/v1/_llm/chat` or `/v1/chat/completions`). *Background* — what the runtime asked a model for to serve it: `consolidation` (the turns of an `internal:` agent, i.e. memory consolidation), `rerank` (a Memory or Document search's rerank), `decision` (the Decision tool and `POST /v1/_decide`), `compaction` and `recap` (summaries), `unit_generation` and `image_description` (Document jobs), `embedding` (every embedder call: memory and document writes, search queries, re-embeds and `/v1/embeddings`), and `ocr`, `stt`, `tts`. Compaction and recap summaries, unit generation, image description and embeddings were not billed before this version; they now count against the token budgets like any call. An embedding row carries `input_chars` and the tokens when the provider reported them (OpenAI, Voyage, Ollama and Bedrock do; Gemini does not). It is priced by tokens from the model's `input` price, else by `per_million_chars`, else left unpriced rather than free. A summary is charged to its run (or, for a chat's recap, to the chat's tenant and user); a Document job started from an operator route to the tenant and user whose documents it worked on. Each row also records the run's **user tier** and, on an agent's own turns and gateway calls, the **model tier** it was resolved through (`pinned` for an agent or gateway request that names its model; empty on rows from before this version and on background calls, whose model the tier did not choose). The rolled-up archive keeps both tiers apart.

### DjVu books (`transcription.ocr.djvu`, RFC GV)

`File op=extract` reads a DjVu book's text layer, its outline and its metadata through DjVuLibre's programs, `djvutxt` and `djvused`. With OCR it also renders the pages that need it with `ddjvu`. Go reads only the file's container structure: the page count, which pages carry text, and whether the file is one the runtime will hand to a helper.

```yaml
transcription:
  ocr:
    djvu:
      text:      { command: "djvutxt --detail=page --page={pages} {in}" }               # {in}, {pages} (e.g. 1-3,7)
      inspect:   { command: "djvused -e {script} {in}" }                               # {in}, {script}: print-outline | print-meta
      rasterize: { command: "ddjvu -format=tiff -page={page} -size={size} {in} {out}" } # {in}, {page}, {size} (1568x1568), {out}
```

- **Where it runs.**
  - On a conversion worker the commands above are the defaults when the programs are on its `PATH`; the `loomcycle-worker` image carries `djvulibre-bin`. Such a worker carries the `djvu` label, plus `djvu_render` when `ddjvu` is there, and a DjVu extraction goes only to a worker that has the labels it needs. A worker's own `LOOMCYCLE_WORKER_DJVU_TEXT_COMMAND` / `_INSPECT_COMMAND` / `_RASTERIZE_COMMAND` replace them (§9n).
  - In the server's own process DjVu is read only when this block sets `text`, and its pages are rendered only when it sets `rasterize` (RFC GV D8). The runtime writes no default here, because DjVuLibre is a C++ parser with a history of memory-safety bugs; a worker is the recommended place.
  - Without either, an extraction answers that this server cannot read DjVu.
- **Checks.** Each command is checked at load: its placeholders must be the ones above, and it runs without a shell under `LOOMCYCLE_HELPER_WRAPPER`. `{script}` is always one of the two fixed scripts, never text from a file or a caller. Every placeholder is filled with the runtime's own numbers and scratch paths.
- **What is refused before any helper runs.**
  - An indirect DjVu, whose pages are separate files.
  - A single page that includes another file (`INCL`, `NDIR`).
  - A bundle whose included component names a path (`/`, `\`, `:`, `..`, a control character).
  - Any top-level form other than one page or a bundle.

  DjVuLibre opens included files by name next to its input, so these are refused rather than handed over. The input is copied alone into a fresh scratch folder.
- **How it reads.**
  - The text helper is asked only for the pages that carry a text chunk, and only the ones `pages` names. It is asked in batches of 16, with 30 seconds and 1 MiB of output per page; a failed batch is retried page by page.
  - Each page is written as `## Page N`, after the outline's headings for that page.
  - A page with little or no text is listed in `low_yield_pages`, as a PDF's is.
  - Reading stops at the extraction's output cap.
  - The book's title, author, year and the rest come back as `metadata`.
- **OCR of DjVu pages (RFC GV P4).**
  - **Which pages:** with `ocr: auto` the pages below `ocr_min_chars_per_page` are rendered as the book is read; with `always`, every page read.
  - **Rendering:** each page is rendered with `rasterize` into a 1568 px box, the vision engine's image edge, as TIFF. Its size is checked from the header before a pixel is decoded, and it goes on as PNG, one page per OCR call.
  - **Budgets:** the run's and the run tree's page budgets are reserved before the extraction, and no more pages are rendered than were reserved. Bounds: 32 MiB per TIFF, 16 MiB per PNG, 128 MiB and 1,000 pages per extraction.
  - **Result:** the agent's own `transcription.ocr_model` applies. The pages read replace the thin text under `## Page N`, below the outline headings.
  - **Dry run:** renders nothing.
  - **The book itself is never sent to a model.**
  - **Without a renderer** (no worker with `djvu_render`, nothing configured in process): the text layer is still read, and the result says page OCR is not available here. A dry run reports `pages: 0` with a note.
- **Known limit.** Rendering happens inside the extraction's 60-second bound, so one call renders about the first few dozen pages: enough for a book's opening, not a whole scanned book. A run's page reservation is held for that time, so a sibling run in the same tree may meet the page cap meanwhile.

## 9i. Speech — text-to-speech

> **Speaks through the gateway.** `POST /v1/audio/speech` reads text aloud outside a run, for a chat client's read-aloud button; `docs/SPEECH.md` covers the route, its gate and the client methods. An agent's `File op=speak` arrives in a later release.

The `speech:` block names the engine that turns text into audio, which model and voice speak each language, the output format and what a run may spend. Absent, speech is off.

```yaml
providers:
  speech-local:               # any server with the OpenAI /v1/audio/speech shape (speaches, ptts, Kokoro-FastAPI, Ollama, OpenAI)
    driver: openai
    base_url: http://speaches:8000/v1   # includes /v1
  phonon-local:
    driver: openai
    base_url: http://ptts:8880/v1
models:
  tts-uk: { provider: speech-local, model: speaches-ai/piper-uk_UA-ukrainian_tts-medium, kind: synthesizer }
  phonon: { provider: phonon-local, model: phonon, kind: synthesizer, license: commercial }

speech:
  engine: openai-speech       # required: openai-speech | off
  default_language: uk        # required for openai-speech; one code, and it must have a voices entry
  voices:                     # language → model + voice; the only list a model may choose from
    uk: { model: tts-uk, voice: ukrainian_tts }
    en: { model: phonon, voice: Hadley, alternates: [Zoey, Easton, Freya] }
  format: ogg                 # ogg (Opus) | mp3 | wav — default ogg when encode is set, else wav
  encode: { command: "ffmpeg -nostdin -loglevel error -i {in} -c:a libopus -b:a 32k {out}" }   # needed for ogg and mp3; must contain {in} and {out}
  max_chars_per_call: 4000    # default 4000; at most 4096, what one speech request accepts
  max_chars_per_run: 100000   # default 100000
  max_seconds_per_run: 3600   # default 3600
  timeout_s: 600              # default 600; one engine request and one encode
```

- A voice's `model` must be a `models:` alias tagged `kind: synthesizer` that names its `provider` and a `model` (not a `model_pattern`), on a provider using the `openai` driver. `voice` is the engine's own voice id (speaches and ptts list them at `GET /v1/audio/voices`; Ollama with `ollama show <model>`); it is not checked against the engine at load. `alternates` are the other voices a caller may pick for that language.
- Voices are per language because no single self-hosted model speaks every language well; the keys are language codes from the same list as `transcription:` (`uk`, `en`, `fr`, …).
- The runtime asks every engine for WAV and joins the pieces itself, so `wav` needs nothing. `ogg` and `mp3` go through `encode`, which runs without a shell with a scrubbed env like the transcription helpers; `format: ogg` or `mp3` without `encode` **fails config load** naming `speech.encode` — it is never silently written as WAV.
- **One encoder, one encoded format.** There is one `encode` command, and it may fix its codec (the example forces `libopus`), so the runtime offers `wav` plus `format` and nothing else: a request for the other encoded format is refused naming `speech.encode`, never re-encoded behind your back.
- `loomcycle validate` fails on an unknown key (in the block, a voice entry or `encode`), a missing `engine`, `openai-speech` with no voices or no `default_language` (or one with no voices entry), an unknown language code, the same language twice, a voice model of another kind or untagged, with no provider, a pattern, or off the `openai` driver, an empty voice id or one with spaces at its ends or control characters, a repeated alternate, an unknown `format`, an `encode` command without `{in}` and `{out}`, a negative number, `max_chars_per_call` above 4096 or above `max_chars_per_run`.
- **Licences.** A `models:` alias may carry `license: commercial` or `license: noncommercial` (anything else fails load). Nothing refuses a noncommercial model; a speech voice using one adds a load warning naming it, and the Settings panel will show it. The Phonon 40m voices and its multilingual model are CC BY-NC: keep them off a hosted, paid deployment.
- **Pricing.** A speech engine priced per character uses `pricing.models."<provider>/<model>": { per_million_chars: 15 }` (OpenAI `tts-1`); one priced by output time uses `per_minute`, as speech-to-text does. A self-hosted engine is free unless you set a price. A pair absent from the table is unpriced, which is not the same as free.
- **Outside a run.** `POST /v1/audio/speech` reads this block as it is: one request may carry `max_chars_per_run` characters and `max_seconds_per_run` of estimated audio, and engine requests wait in a server-wide queue of `LOOMCYCLE_AUDIO_MAX_INFLIGHT` (default 2). The per-agent block below does not apply to it.

**Per agent.** An agent can switch speech off for itself and lower the per-run character cap:

```yaml
agents:
  briefer:
    speech:
      enabled: true            # default true when the operator configured an engine; false switches it off
      max_chars_per_run: 20000 # at most speech.max_chars_per_run
```

- A cap above the operator's is **refused** at config load and at AgentDef create/fork, naming both values. At run time the lower of the two applies, so an operator who lowers the cap later still binds stored agents.
- With no engine configured, the agent's setting is accepted and has no effect.
- The block is set in yaml or the AgentDef overlay, merges per field on a fork, and is part of the agent's content hash (an agent without it hashes as before). A run cannot override it.

---

## 9j. Memory search — the word leg's language (`memory.fulltext`)

On Postgres with pgvector, a memory or document search fuses a vector leg with a full-text (word) leg. `memory.fulltext` sets the Postgres text search configuration the word leg reduces words with. The default `english` stems English words, so on a corpus in another language an inflected word never matches its other forms.

```yaml
memory:
  fulltext:
    config: english   # any text search configuration Postgres knows; default english
    unaccent: false   # strip diacritics on both the stored and the query side
```

- **Server-wide**, one setting per server: the words live in one generated column shared by every tenant and scope.
- **A change rebuilds that column at the next boot** (server boot, or `loomcycle migrate up --config <yaml>`), locking the table for a time proportional to its rows. A config reload does not apply it. Give every replica the same setting before restarting any of them.
- **Validation.** `config` must be a name (letters, digits and `_`, optionally `schema.name`); any other shape fails config load. A name Postgres does not know fails the boot.
- **Tiers.** Postgres only; sqlite ignores the block.

Languages Postgres does not ship (for example Ukrainian, via a hunspell dictionary), the `unaccent` extension, the role that must own the table, and forcing a rebuild after an in-place configuration change: see [DOCUMENTS.md, "The word leg's language — `memory.fulltext`"](DOCUMENTS.md#the-word-legs-language--memoryfulltext).

## 9k. Document projection — the 3D chunk map (`memory.projection`)

Places each document chunk on its scope's 3D map by meaning, fitted from the
chunks' stored embeddings. `graph_snapshot` serves the coordinates as its
`projection` block and `search` with `with_projection` places the query on the
same map. The vectors never leave the server; only three coordinates per chunk
do.

```yaml
memory:
  projection:
    enabled: true        # default false: nothing runs, nothing is read
    interval: 1h         # background sweeper cadence; empty or 0 = no sweeper
    refit_after: 168h    # a basis this old is refitted ...
    refit_min_new: 500   # ... once this many chunks were placed since its fit
    sample_max: 20000    # vectors a PCA fit samples (also capped at 64 MB of them)
    method: pca          # pca (default) | umap — how a scope's map is fitted
    umap_sample_max: 10000  # chunks a UMAP fit lays out; the rest are placed among them
```

**Which method.** Both draw the same map from the same rows; they differ in
what they keep.

- **`pca`** places each chunk on the scope's top three principal components.
  It is exact and instant, and a new chunk is placed by a formula. On a real
  scope those three components hold little of the variance, so a document's
  chunks tend to scatter: on 137 project documents (2,697 chunks, `bge-m3`),
  only 14% of a chunk's ten nearest chunks on the map came from its own
  document, against 78% in the embedding space.
- **`umap`** keeps neighbourhoods instead: on the same corpus 83% of those
  neighbours were the chunk's own document's. The cost is a heavier fit — at
  the 10,000-chunk sample cap and 1,024 dimensions about 45 CPU-seconds, most
  of it an exact nearest-neighbour graph that runs across all cores — always
  off the request path (the sweeper, or the operator pass, which returns when
  the fit is done). New chunks between fits are placed among the sample's
  chunks without refitting, and a refit starts from the previous map and is
  aligned to it, so the arrangement does not reshuffle.

Changing `method` refits each scope on its next pass. The operator pass takes
`method=` to fit one scope with the other method for comparison; the next pass
under the configured method refits it back.

- **Off by default.** Off, `graph_snapshot` returns the empty block, `search`
  leaves `query_xyz` out, the sweeper does not start and
  `POST /v1/_document/project` answers 409.
- **`interval`** (a Go duration, e.g. `1h`) is how often the sweeper runs;
  unset or `0` keeps the projection on with no sweeper. The block is the only
  source: `LOOMCYCLE_DOCUMENT_PROJECTION_INTERVAL` is no longer read, and set to
  a positive interval it stops the boot until the yaml names both
  `memory.projection.interval` and `memory.projection.enabled` (the variable
  also turned the projection on).
- **Needs** SQL Memory, a vector index (Postgres with pgvector) and
  `memory.embedder`. On plain sqlite there are no vectors to place: the block
  stays empty and the operator pass reports `unsupported`.
- **The sweeper** runs on one replica at a time and walks every scope with
  document chunk vectors. It makes no model call. Each pass places at most
  5000 chunks and fits at most once.
- **Validation.** A duration that does not parse, a negative count, or a
  `method` other than `pca` or `umap` fails config load.

The operator pass and the response: [DOCUMENTS.md, "Projection — the 3D map"](DOCUMENTS.md#projection--the-3d-map).

## 9l. Environment variable reference — knobs not covered above

The sections above document each feature's variables where the feature is explained. This section lists the rest: the variables the runtime reads that no other section names. A test (`TestEnvCensus_EveryReadNameIsDocumented` in `internal/config`) fails when the code reads a `LOOMCYCLE_*` name this guide does not mention, so a new knob lands with its row.

Conventions unless a row says otherwise: `1` turns a flag on and anything else leaves it off; a duration ending in `_MS` is milliseconds; a value that does not parse keeps the default. These stop the load instead, with an error that names the variable and not its value, when set to something that is not a whole number in range (or, for the last two, not a known value or a host name): `LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS`, `LOOMCYCLE_CONTEXT_WAIT_CAP_MS`, `LOOMCYCLE_SUGGESTION_TIMEOUT_MS`, `LOOMCYCLE_OPERATOR_TOKEN_ROTATION_GRACE_SECONDS`, `LOOMCYCLE_AUTH_CACHE_TTL_SECONDS`, `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS`, `LOOMCYCLE_RUN_RATE_PER_MINUTE` (and `LOOMCYCLE_RUN_RATE_BURST` beside it), `LOOMCYCLE_LIMITS_ENFORCE`, `LOOMCYCLE_GIT_SOURCE_HOSTS`. `loomcycle validate` and `doctor` report the same error. For the byte caps marked *0 disables*, a value of `0` or less removes the cap.

### Server, storage and cluster

The run limits are the yaml `concurrency:` block and have no variables: `max_concurrent_runs` (8), `max_queue_depth` (32), `max_concurrent_runs_per_user` (0 = no per-user cap), `max_queued_runs_per_user` (16: how many runs one (tenant, user) may queue behind its per-user cap; `0` refuses a run over the cap at once; per replica in cluster mode) and `provider_queue_depth` (0 = `max_queue_depth`).

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_PG_MAX_OPEN_CONNS` | `32` | Postgres pool size. |
| `LOOMCYCLE_PG_MIN_IDLE_CONNS` | `4` | Warm idle connections kept in the Postgres pool. |
| `LOOMCYCLE_PG_AUTOMIGRATE` | off | `1` applies pending Postgres schema migrations at boot. Off, boot refuses a database behind the binary's migrations until `loomcycle migrate up` runs. It wins over the yaml's `storage.pg_automigrate` both ways: `0` keeps it off under `pg_automigrate: true`. The value is `1` or `0` (spaces around it do not count); anything else, `true` and `false` included, stops the load. Empty or unset leaves the yaml's value. |
| `LOOMCYCLE_REPLICA_ID` | unset | Turns on cluster mode and names this replica; also labels the Prometheus metrics. See [MULTI-REPLICA.md](MULTI-REPLICA.md). |
| `LOOMCYCLE_REPLICAS_STALE_AFTER_MS` | `90000` | A replica whose heartbeat is older than this is presumed dead: its in-flight runs fail with `replica_died` and its quota is reclaimed. Keep it well above the 30 s heartbeat. |
| `LOOMCYCLE_HEARTBEAT_STALE_MS` | `600000` | A run with no heartbeat for this long is swept. Keep it at least twice a slow iteration (a long tool call). |
| `LOOMCYCLE_MAX_REQUEST_BYTES` | 16 MiB | Body cap on run requests (large enough for an inline image). A non-positive value keeps the default; over the cap answers 413. |
| `LOOMCYCLE_CONFIGURED_RUN_TTL_MS` | 24 h | How long a configured (created, not started) run is kept before it and its session are discarded. `0` keeps them. |
| `LOOMCYCLE_MAX_CONFIGURED_RUNS_PER_USER` | `100` | How many configured runs one (tenant, user) may hold; `0` = no cap. |

### Providers

Stream timeouts, the Ollama `num_gpu` and hosted `num_ctx`, and the code-agent budgets are provider options in the yaml (`providers.<id>.options`), not variables: see [6b](#6b-local-models-ollama--configuring--slow-model-advice) and the table below. `LOOMCYCLE_OLLAMA_NUM_CTX` and `LOOMCYCLE_OLLAMA_LOCAL_NUM_GPU` are no longer read, and one still set to a positive number stops the boot while the yaml does not name `providers.ollama.options.num_ctx` or `providers.ollama-local.options.num_gpu`: dropped silently, the context window would shrink to the model's own or the offload fall back to the CPU. Where the yaml names the option, its value was already the one in use (a yaml option always replaced the variable), so the variable is only reported. The local context window is the one Ollama setting that is still a variable: `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` is read, and wins over `providers.ollama-local.options.num_ctx` when both are set (boot reports it when the two differ).

| Yaml key | Default | Effect |
|---|---|---|
| `providers.<id>.options.header_timeout_ms` | `60000` (`ollama-local`: `600000`) | Time to a provider's response headers before the call fails. |
| `providers.<id>.options.idle_timeout_ms` | `90000` (`ollama-local`: `600000`) | Longest silence inside a provider's stream before the call fails. Neither timeout can be disabled. |
| `providers.ollama-local.options.num_gpu` | unset | Sends `options.num_gpu` (layers offloaded to the GPU) on every `ollama-local` request, e.g. `99` for all layers. Unset leaves it to Ollama. |
| `providers.ollama.options.num_ctx` | unset | Context window sent to hosted ollama.com; unset leaves the model's own. |
| `providers.code-js.options.deterministic` | `false` | `true` seeds `Date.now()` and `Math.random()` in code agents so runs are reproducible. |
| `providers.code-js.options.run_timeout_seconds` | `120` | A code agent's budget of active time (waits on children, channels and interruptions do not count). |
| `providers.code-js.options.max_wall_seconds` | `86400` | How long a code-agent run may live, waits included; past it the run and its children are cancelled. Operator-only: no agent or run field can raise it. |

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_FALLBACK_PIN_AFTER_SUCCESS` | off | `1`: once a run has one successful turn, it stays on that provider instead of falling over to another mid-conversation (same-provider retries still apply). |
| `LOOMCYCLE_ANTHROPIC_OAUTH_DEV_ENABLED` | off | `1` registers the `anthropic-oauth-dev` provider and enables the `loomcycle anthropic` login commands. |
| `LOOMCYCLE_CLAUDE_CODE_VERSION` | the pinned version | Overrides the Claude Code version that provider presents, without a rebuild. |
| `LOOMCYCLE_ANTHROPIC_OAUTH_CALLBACK_PORT` | `53692` | Local port of that provider's OAuth login callback. |
| `LOOMCYCLE_MOCK_ENABLED` | off | `1` enables the `mock` and `mock-stable` providers for cost-free load tests. |
| `LOOMCYCLE_MOCK_LATENCY_MS` | `50` | Mock provider: base latency per call. |
| `LOOMCYCLE_MOCK_LATENCY_JITTER_MS` | `25` | Mock provider: random latency added on top. |
| `LOOMCYCLE_MOCK_429_RATE` | `0` | Mock provider: fraction (0–1) of calls answered with a 429. `mock-stable` never fails. |
| `LOOMCYCLE_MOCK_500_RATE` | `0` | Mock provider: fraction (0–1) of calls answered with a 500. |
| `LOOMCYCLE_EMBEDDER_STUB` | off | `1` registers the deterministic `stub` embedder used by tests. Not a real embedder; never set it in production. |
| `LOOMCYCLE_CLASSIFIER_API_KEY` | — | Not a process variable: the credential name a tenant or user credential uses to key the memory classifier when its block sets `base_url` without `api_key_env`. |
| `LOOMCYCLE_RERANKER_API_KEY` | — | The same, for the memory reranker. |
| `LOOMCYCLE_UNIT_GENERATOR_API_KEY` | — | The same, for the memory unit generator. |

### Tools and sandboxing

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_BASH_ENABLED` | — | Removed in v1.172.0 with the `Bash` tool, as were `LOOMCYCLE_BASH_ALLOWED_CREDS` and the four `LOOMCYCLE_BASHBOX_*` variables. Each set to a non-empty value refuses the start, naming the line to remove. Turn on workspaces (`workspace.mode`) and give the agent the `Workspace` tool instead; see [MIGRATING-FROM-BASH.md](MIGRATING-FROM-BASH.md#environment-variables). |
| `LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE` | off | `1` makes a request's `allowed_hosts` the whole host policy for that run instead of a narrowing of `LOOMCYCLE_HTTP_HOST_ALLOWLIST` (which then applies only to runs that send no list). |
| `LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES` | 256 KiB | The most response body one `HTTP` call may ask for with `max_bytes`, and one `WebFetch` call with `max_raw_bytes` (for `WebFetch`, never below its own 2 MiB). A call that asks for more is lowered to it and its cut reads `[truncated at N bytes; ceiling]`. Raising it changes no call that does not ask; a value below 256 KiB lowers the `HTTP` default too. At most 64 MiB; a value above that, or one that is not a positive number of bytes, refuses the start. See [TOOLS.md](TOOLS.md). |
| `LOOMCYCLE_HTTP_USER_AGENT` | `loomcycle/<version> (+https://github.com/denn-gubsky/loomcycle)` | The `User-Agent` that `HTTP`, `WebFetch`, `File`'s downloads and uploads and the `WebSearch` providers send when a request names none. Set, it replaces the default whole. The default tells every fetched site the loomcycle version; set this to hide it. A value with a control character (CR, LF, tab) refuses the start. An `HTTP` call's own `User-Agent` header still wins. See [TOOLS.md](TOOLS.md). |
| `LOOMCYCLE_CODE_AGENTS_ROOT` | `./agent_code` | Where code-js agents live (`<root>/<name>/index.js`). |
| `LOOMCYCLE_KMS_VAULT_ALLOW_HTTP` | off | `1` accepts a plain `http://` Vault address for Vault Transit keys (a dev server). Off because the Vault token travels in a header. |
| `LOOMCYCLE_WEBSEARCH_PROVENANCE` | off | `1` appends a `(via <provider>)` footer to WebSearch results, naming the search provider that answered and any fallover. |
| `LOOMCYCLE_HELP_ROOT` | unset | Directory of `<name>.md` files that override or add to the bundled `Context op=help` topics. Unset, `<LOOMCYCLE_CONFIG_DIR>/help` when that directory exists; set to the empty string for bundled topics only. |
| `LOOMCYCLE_AUDIO_MAX_INFLIGHT` | `2` | Engine requests each audio route (`/v1/audio/speech`, `/v1/audio/transcriptions`) keeps in flight server-wide; more wait for a slot. One value sizes both routes' queues. |

### MCP

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS` | off | `1` lets agents registered through MCP `register_agent` keep Write, Edit and Workspace; otherwise those tools are stripped. |
| `LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO` | off | `1` lets an `MCPServerDef` created at run time use `transport: stdio`. That is host command execution: the definition's command runs on the core's host as the loomcycle user. Only an admin, outside a run, may store a stdio definition (or fork one); a tenant operator, a member and a run are refused. Such a server starts from `PATH` and its own `env:` (below). Static yaml `mcp_servers:` are unaffected. |
| `LOOMCYCLE_MCP_RECIPES_ROOT` | unset | Directory overlay of MCP server recipes for the `loomcycle mcp-registry` and `loomcycle import --emit-recipes` commands. |

**A stdio server's environment.** A stdio MCP server does not inherit loomcycle's environment, which holds the provider keys, `LOOMCYCLE_AUTH_TOKEN`, the database DSN and `LOOMCYCLE_SECRET_KEY`. It starts from `PATH`, then the host variables its `pass_env` list names, then its own `env:` entries, which win over a `pass_env` name of the same name. Name in `pass_env` what the server needs from the host, such as its own token or a proxy setting:

```yaml
mcp_servers:
  github:
    transport: stdio
    command: npx
    args: ["-y", "@modelcontextprotocol/server-github"]
    pass_env: [GITHUB_PERSONAL_ACCESS_TOKEN, HTTPS_PROXY]
```

Config load refuses a `pass_env` name that is one of loomcycle's own secrets (`LOOMCYCLE_SECRET_KEY`, `LOOMCYCLE_AUTH_TOKEN`, the DSNs, a principal's `token_env`, any `LOOMCYCLE_` name ending in a secret suffix such as `_TOKEN` or `_KEY`), an OTLP collector-header variable, a provider or tool key (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `BRAVE_API_KEY`, …), or a variable the config itself names as a credential source (any `*_env` setting, such as a provider's `api_key_env`, and the AWS secrets while a provider signs with them). It refuses `pass_env` on an http server too. An `MCPServerDef` created at run time has no `pass_env`: it starts from `PATH` and its `env:`. Up to v1.177 a stdio server inherited the core's whole environment except `OTEL_*`; a server that relied on an inherited variable now needs it named in `pass_env`.

**Whose credential lists an http server's tools.** `discovery` on an `mcp_servers.<name>` entry is `tenant` (the default: a stored credential resolves for the tenant, never for a user or an agent; a per-run `${run.*}` one is that of the run that starts the discovery) or `anonymous` (no header that names a credential is sent). Set `anonymous` for a server that lists its tools without sign-in. Tool calls always use the run's own credentials. Any other value refuses the load.

```yaml
mcp_servers:
  tracker:
    transport: http
    url: https://tracker.example.com/mcp
    headers:
      Authorization: "Bearer $cred:tracker_token"   # each user stores their own
    discovery: anonymous
```

An `MCPServerDef` takes the same key in its overlay. What a run is told when a server's tools cannot be listed: [`MCP_INTEGRATION.md` 2.4.1](MCP_INTEGRATION.md#241-whose-credential-lists-a-servers-tools).

### Triggers and background work

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_SCHEDULER_TICK_SECONDS` | `30` | How often the scheduler checks for due schedules. |
| `LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED` | off | `1` lets a webhook with `auth.kind: none` run without a signature. Only for receivers reachable solely over an authenticated network; off, such a webhook answers 503. |
| `LOOMCYCLE_A2A_SERVER_CARD` | — | Name of the `A2AServerCardDef` to serve. Setting it turns A2A on: the server surface is mounted and the outbound `a2a__*` tools are registered. A name with no such card stops the boot. |
| `LOOMCYCLE_A2A_TENANCY_ROUTING` | `none` | How an A2A request picks its tenant: `none`, `host` or `path`; never from the request body. |
| `LOOMCYCLE_A2A_PUBLIC_BASE_URL` | unset | Externally reachable base URL advertised in the agent card; unset advertises a relative path. |
| `LOOMCYCLE_MAX_CONSOLIDATION_TARGETS` | `32` | Memory consolidation: targets one fan-out tick dispatches; the rest wait for the next tick. |
| `LOOMCYCLE_MAX_CONSOLIDATION_CONCURRENCY` | `4` | Memory consolidation: parallel consolidation runs when the model is not local (a local model always runs them one at a time). |

### Fixed limits

These are constants of the runtime; no setting changes them.

| Limit | Value | Applies to |
|---|---|---|
| Agent definition | 128 KiB | An `AgentDef` create or fork's serialised definition (the inline code body is counted separately). |
| Agent description | 8 KiB | An `AgentDef` description; also a team's and a hook definition's. |
| Inline code body | 256 KiB | An inline code-js `code_body`. |
| Team definition | 1 MiB | A `TeamDef` definition (it carries its agents' definitions). |
| Skill body | 128 KiB | A `SkillDef` body. |
| Skill description | 8 KiB | A `SkillDef` description. |
| Evaluation judgement | 32 KiB | The structured judgement JSON on `Evaluation.submit`. |
| Evaluation rationale | 8 KiB | The rationale on `Evaluation.submit`. |
| Git push | 100 MiB | The pack one Git tool push may send. |
| Crypto data argument | 1 MiB | Each data argument of one Crypto call. |
| Crypto calls | 100 | Crypto tool calls one run may make. |
| Document image | 8 MiB | A stored document image, and the `POST /v1/_document` body. |
| Search filter | 50,000 ids | The chunk-id list a filtered Document search binds; a wider filter is refused (`filter_too_wide`). |
| Captured base64 | 4 KiB | The shortest base64 string a `binary_results: capture` server's text is searched for, unless the server sets `binary_results_min_bytes` ([9d.2.3](#9d23-the-run-inbox-files-tools-return)). |
| Channel message | 64 KiB | One channel message, on every surface that publishes. |
| Deferred publishes | 10,000 timers | Live timers for deferred publishes; past it a deferred message is still stored but subscribers see it on their next poll. |
| Channel-hook worker | 16 messages, 4 per channel | Messages one replica's hook worker decides at once. |
| Channel-hook wait | 15 min | How long a message waits on fail-closed hooks before it is dropped as "hook unavailable". |
| Registered agent lifetime | 24 h | An MCP-registered agent whose request names no `ttl_seconds`. |
| Client-tool call | 60 s | How long one delegated client-tool call may take. |
| Client-tool frame | 1 MiB | The largest single frame on `/v1/client-tools`. |
| Client-tool connections | 8 | Concurrent connections per principal. |
| Pause wait | 30 s | How long a pause waits for in-flight runs to park when the request names no `timeout_ms` (a request may ask for up to 5 min). |
| Cancel acknowledgement | 5 s | Cluster mode: how long a cancel waits for the owning replica before answering `owner_replica_unreachable`. |
| Pause-state cache | 1 s | Cluster mode: how long a replica caches the shared pause state. |
| Limit reload | 1 min | Cluster mode: how often a replica re-reads the token limit rows, so a budget written on one replica is enforced on all. |
| Expired token rows | 7 days | How long an expired token's row is kept before it is deleted. Only rows that carry an expiry are ever deleted. |
| stdio MCP dispatch | 16 calls | `loomcycle mcp` (stdio): tool calls dispatched at once. |
| Thin-client recovery | 60 s, 5 tries | `loomcycle mcp --upstream`: time to the upstream's response headers (long-running tools are exempt), and retries after a transport error (immediately, then 0.5 s doubling to 4 s). |
| Change feed | 24 h, 5 s | How long change-feed rows are kept, and how often the change-subscription delivery engine reads the feed. |
| Relation evidence | 32 quotes | Supporting quotes kept on one knowledge-base relation. |
| Memory value | 64 KiB | One Memory value per write. |
| Document feed streams | 4 | Concurrent `GET /v1/_document/feed` streams one principal may hold per replica. |
| Tool parallelism | 8 | Tool calls from one assistant turn that run at once. |
| Tenant telemetry | 512 spans, 256 pipelines | Spans each tenant's pipeline holds waiting for export (past it they are dropped and counted), and tenant pipelines open at once on a replica (past it the least recently used is flushed and closed). |

Background work runs on fixed cadences, and none of it can be switched off:

| Work | Cadence |
|---|---|
| Run heartbeat sweeper (fails a run whose heartbeat went stale) | every 60 s |
| Usage rollup (old per-call rows into the daily `usage_archive`) | every hour |
| Session-lock collection | every 5 min, for locks idle 10 min |
| Expired Memory entries | every 15 min |
| Expired channel messages and interruptions | every 15 min |
| Expired registered (dynamic) agents | every 15 min |
| Old process-metrics samples | every 15 min |
| Ephemeral volumes of ended runs | every 60 s |
| Provider re-probe | every 15 min |
| Armed team subscriptions | every 15 s |
| SSE keepalive comment | every 20 s |
| Chats of `internal:` agents (the runtime's own maintenance runs), when chat retention is on | deleted after 3 days |

### Memory, documents and channels

The embedder's batch size and call timeout are `memory.embedder.batch_size` (default `100`; provider limits still apply) and `memory.embedder.timeout_ms` (default `30000`) in the yaml. The document projection's cadence is `memory.projection.interval` ([9k](#9k-document-projection--the-3d-chunk-map-memoryprojection)).

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_MEMORY_MAX_SCOPE_BYTES` | 1 MiB | Memory bytes per scope; an agent's `memory_quota_bytes` overrides it. *0 disables*. |
| `LOOMCYCLE_MEMORY_PENDING_DRAINED_TTL_MS` | 7 days | How long a consolidation-queue row is kept after a pass consumed it; `0` keeps them (and their chat payloads) forever. |
| `LOOMCYCLE_PGVECTOR_ENABLED` | off | `1` enables vector Memory on Postgres; boot fails if the `vector` extension is missing. |
| `LOOMCYCLE_SQLITE_VEC_PATH` | unset | Path to the sqlite-vec extension library. Required by a binary built with the `sqlite_vec` tag; ignored otherwise. |
| `LOOMCYCLE_MEMORY_TRACE_INDEX` | off | `1` (or `true`) stores and embeds each user turn so past conversations are searchable by what was said. Copies personal data into a second place, so it is opt-in. How long a turn stays searchable is `retention.trace.max_age` in the yaml (30 days). |
| `LOOMCYCLE_MEMORY_TRACE_ASSISTANT` | off | `1` also indexes assistant turns (at run completion). |
| `LOOMCYCLE_MEMORY_CHANGES_ENABLED` | off | `1` records a memory change feed (change-data capture) that change subscriptions deliver from. Off, the store is not wrapped and pays nothing. |
| `LOOMCYCLE_DEADLINK_GC` | `on` | The collection of unreachable chunk references (a body whose chunk is gone, an edge to a missing chunk), which runs every hour. `on` collects and deletes them; `dry-run` counts and logs what it would collect without deleting; `off` does not run it. Any other value stops the boot. Replaces `LOOMCYCLE_DEADLINK_GC_MS` and `LOOMCYCLE_DEADLINK_GC_DRY_RUN`: a boot that still sets one of those to off, to a dry run, or to an interval longer than an hour stops until this variable says the same. |
| `LOOMCYCLE_CHANNELS_LONGPOLL_CAP_MS` | `30000` | Longest `wait_ms` a channel subscribe may ask for; `0` disables long-polling. |
| `LOOMCYCLE_CONTEXT_WAIT_CAP_MS` | `60000` | Longest one `Context` `op=wait` blocks; a longer `ms` is clamped to it. `0` turns the op off (it answers `wait_disabled`). At most `600000`; a larger value stops the load. A waiting run keeps its concurrency slot, so a high cap lets idle runs hold slots. |
| `LOOMCYCLE_SUGGESTION_TIMEOUT_MS` | `15000` | Longest one [suggested-next-message](#suggested-next-message) call takes (RFC IS) before the run drops it and shows no suggestion. At least `1`: `0` or a value that is not a whole number stops the load. |

### SQL Memory

Overrides of the `storage:` SQL Memory settings (the variable wins; see [which one wins](#when-a-setting-is-in-both-the-environment-and-the-yaml)); see [SQL_MEMORY.md](SQL_MEMORY.md). The directory of the sqlite files, the query guardrails (row and byte caps, statement and transaction timeouts, open-transaction caps, savepoint depth), the collection cadence and the snapshot scope cap have no variable: each is a `storage: sqlmem_*` yaml key with a default. A raw Document `query_chunks` `sql` statement is stopped at 5 s, below the statement timeout: on SQLite a scope has one connection, and a long statement holds up every Document op of the scope.

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_SQLMEM_ROOT` | `<data dir>/sqlmem` | Directory of the per-scope sqlite files. |
| `LOOMCYCLE_SQLMEM_PG_DSN` | — | Separate database DSN for the Postgres tier (required with a Postgres store). A secret: never interpolated into config. |
| `LOOMCYCLE_SQLMEM_QUOTA_BYTES` | `0` | Size cap of one scope file; an agent's `sql_quota_bytes` overrides it. `0` = none. |
| `LOOMCYCLE_SQLMEM_AUDIT_MODE` | `full` | `full` records the redacted statement in the audit; `metadata` records only op, scope and row counts. |
| `LOOMCYCLE_SQLMEM_SCOPE_TTL_MS` | `0` | Drops agent and user scopes idle this long (checked hourly). It never drops the tenant scope or a scope that holds documents. Off by default: it deletes data. |
| `LOOMCYCLE_SQLMEM_TOTAL_MAX_BYTES` | `0` | When the durable scopes GC may drop together exceed this, the largest idle ones are dropped. The tenant scope and the scopes that hold documents are neither dropped nor counted. Off by default: it deletes data. |
| `LOOMCYCLE_SQLMEM_SHARED_SCHEMAS` | — | Postgres tier: comma-separated read-only schemas added to every scope's `search_path`. Visible to every tenant. |
| `LOOMCYCLE_SQLMEM_DEFINE_IN_RUNS` | off | Enforce the `define` permission (CREATE, ALTER, DROP) inside runs too, so a member's run cannot change the tenant scope's tables. Off a run (MCP, the SQL Memory routes) it is always enforced. |

### Retention and usage

What the runtime deletes with age is set in the yaml `retention:` block, not in the environment: see [9m](#9m-retention--what-is-deleted-with-age-retention). The `LOOMCYCLE_RETENTION_*` variables, `LOOMCYCLE_USAGE_DETAIL_RETENTION_MS` and `LOOMCYCLE_MEMORY_TRACE_MAX_AGE_MS` are no longer read. So is `LOOMCYCLE_RETENTION_ENABLED`: the switch is `retention.enabled`. One that is still set is reported at boot. `LOOMCYCLE_RETENTION_ENABLED` stops the boot when it disagrees with `retention.enabled`. Beside `LOOMCYCLE_RETENTION_ENABLED=1`, a family mode, age, kept-version count, export directory or interval set to something other than its default stops the boot while the yaml does not name its key, because the deployment would otherwise keep or delete data differently from before; without it the sweeper never ran and the variable is only reported. The usage-detail age is judged the same way whatever the switch, and the trace age while `LOOMCYCLE_MEMORY_TRACE_INDEX` is on.

### Observability

| Variable | Default | Effect |
|---|---|---|
| yaml `metrics.enabled` | `false` | Not a variable: `true` samples process metrics (CPU, memory, goroutines, active runs) into the store while a run is active, served at `/v1/_metrics/*`. |
| yaml `metrics.sample_interval` | `5s` | Sampling interval, a duration; under `1s` stops the load. |
| yaml `metrics.collect_system` | `false` | `true` also samples system-wide CPU and memory (Linux only). |
| `LOOMCYCLE_METRICS_RETENTION_DAYS` | `7` | Days of samples kept; `0` keeps them all. |
| `LOOMCYCLE_METRICS_LISTEN` | unset | An address (`127.0.0.1:9464`, or `0.0.0.0:9464` inside a compose network) for a second plain-HTTP listener that serves only `GET`/`HEAD /metrics`, **with no authentication**; nothing else is served there. It omits every series that names a user (today `loomcycle_concurrency_per_user`, whose `user_hash` label the authenticated `/metrics` carries). For a scraper on the same host or a network only it reaches. Boot fails if the address cannot be bound, and warns when it is beyond loopback. The main listener's `/metrics` keeps its token. See [Scraping /metrics](#scraping-metrics). |
| `OTEL_EXPORTER_OTLP_ENDPOINT` | unset | OTLP endpoint, a URL with its scheme (`http://otel-collector:4318`); setting it (or `OTEL_EXPORTER_OTLP_TRACES_ENDPOINT`) turns on tracing (per run, iteration, provider and tool call). |
| `OTEL_EXPORTER_OTLP_PROTOCOL` | `http/protobuf` | Or `grpc`. `OTEL_EXPORTER_OTLP_TRACES_PROTOCOL` wins when set. `http/json` is refused at startup. |
| `OTEL_EXPORTER_OTLP_HEADERS` | — | Collector headers as `key=value,key2=value2`. A secret: never interpolated into config, never nameable as a definition's secret source. |
| `OTEL_TRACES_EXPORTER` | `otlp` | A comma-separated list: naming `otlp` exports over OTLP; `none`, or only exporters loomcycle does not ship (`console`, `zipkin`), turns tracing off. Unsupported names are logged and ignored. |
| `OTEL_SDK_DISABLED` | `false` | `true` turns tracing off, a tenant's own trace export included. |
| `OTEL_TRACES_SAMPLER` | `parentbased_always_on` | `always_on`, `always_off`, `traceidratio`, `parentbased_always_on`, `parentbased_always_off` or `parentbased_traceidratio`. |
| `OTEL_TRACES_SAMPLER_ARG` | `1` | The ratio for the two ratio samplers, 0–1; anything else stops the startup. |
| `OTEL_SERVICE_NAME` | `loomcycle` | Service name on the spans. |
| `OTEL_RESOURCE_ATTRIBUTES` | — | Resource attributes as `key=value,...`; override loomcycle's defaults below. |
| `OTEL_PROPAGATORS` | `tracecontext,baggage` | `none` alone turns propagation off; other propagators (`b3`, `jaeger`, …) are logged and ignored. |
| `OTEL_BSP_MAX_QUEUE_SIZE` | `2048` | Spans waiting for export; past it they are dropped (and counted), never waited on. |
| `OTEL_BSP_MAX_EXPORT_BATCH_SIZE` | `512` | Spans per export call. |
| `OTEL_BSP_EXPORT_TIMEOUT` | `10000` | Milliseconds one export call may take. |
| `OTEL_BSP_SCHEDULE_DELAY` | `5000` | Milliseconds between exports. |
| `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE` | — | A file holding the collector headers (`key=value`, comma- or newline-separated, `#` comments, values URL-decoded), read once at startup so the secret stays out of the process environment. Setting it beside `OTEL_EXPORTER_OTLP_HEADERS` or `OTEL_EXPORTER_OTLP_TRACES_HEADERS`, or an unreadable file, stops the startup. |
| `LOOMCYCLE_OTEL_INBOUND_CONTEXT` | `parent` | What an authenticated caller's `traceparent` does: `parent` joins the run to the caller's trace, `link` starts a new trace linked to it (the caller cannot steer sampling), `ignore` reads nothing. |
| `LOOMCYCLE_OTEL_RAW_USER_ID` | off | `1` also puts the raw `loomcycle.user_id` on spans, beside `loomcycle.user_hash`. See "Users on spans". |
| `LOOMCYCLE_METRICS_CARDINALITY_LIMIT` | `2000` | Series one `/metrics` instrument may hold; past it new label sets fold into one series labelled `otel_metric_overflow="true"`. A value that is not a positive integer stops the startup. See "Metrics". |
| `LOOMCYCLE_METRICS_AGENT_LABEL` | off | `1` adds an `agent` label (the agent name) to `loomcycle_runs_total` and `loomcycle_tokens_total`. Only for a bounded agent catalogue. See "Metrics". |
| `OTEL_METRICS_EXPORTER` | `none` | `otlp` also exports the `/metrics` instruments over OTLP (needs `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`, or the startup stops). A comma-separated list as the specification allows; a name loomcycle does not support (`prometheus`, `console`) is ignored with a warning. See "Metrics". |
| `LOOMCYCLE_ENVIRONMENT` | — | The `deployment.environment.name` resource attribute. |
| `LOOMCYCLE_TENANT_TELEMETRY` | off | `1` lets each tenant export its own traces, and its own series of the in-process metrics, to an OTLP collector of its own, beside the operator's export. Off, the `/v1/_telemetry` routes answer 404 `feature_disabled` and tracing is exactly as without it. See "Tenant telemetry export". |
| `LOOMCYCLE_TENANT_TELEMETRY_ALLOW_HTTP` | off | `1` accepts an `http://` collector endpoint (a lab without TLS). Off, only `https://`. A header credential can be bound only to an https endpoint, so an http one takes no headers. |
| yaml `observability.tenant_telemetry.allowed_hosts` | — | Not a variable: a yaml list of the hosts a tenant's endpoint may name, each exact (`otel.example.com`) or `"*.suffix"` (`"*.grafana.net"`, quoted, which does not match `grafana.net` itself). Empty allows any host the address guard lets through. An entry of any other shape stops the load. |
| `LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO` | `1` | The highest `sampler_ratio` a tenant may set, 0–1. |
| `LOOMCYCLE_TENANT_CONTENT_CAPTURE` | off | `1` lets a tenant turn on content capture: its runs' prompts, answers and tool calls, redacted and cut, on the spans its own collector receives (never the operator's). Read only with `LOOMCYCLE_TENANT_TELEMETRY` on. Off, a policy asking for `content_capture: on` is refused, and one stored with it on exports its traces without content. See "Tenant content capture". |
| `LOOMCYCLE_TRACE_URL_TEMPLATE` | — | An http(s) URL containing `{trace_id}`, e.g. `https://grafana.example/explore?traceId={trace_id}`: the Web UI's run view links each traced run there. Shown to every signed-in user who can see the run. Anything else stops the startup. |

#### Tracing configuration

Tracing takes the standard OpenTelemetry environment. The OTLP exporter
reads `OTEL_EXPORTER_OTLP_*` (and the `_TRACES_` forms) itself:
`_ENDPOINT`, `_HEADERS`, `_TIMEOUT`, `_COMPRESSION`, `_CERTIFICATE`,
`_CLIENT_CERTIFICATE`, `_CLIENT_KEY` and `_INSECURE`, so TLS and mTLS to
the collector are configured there. loomcycle decides only whether tracing
is on, the protocol, the sampler, the resource and the queue bounds.

With tracing on, a value that would make it silently not work stops the
startup with an error naming the variable: an endpoint that is not an
http(s) URL with a host, an unknown protocol or sampler, a ratio outside
0–1, a non-positive batch bound, a malformed collector header (the error
gives the entry's position, never its content), or headers set both in the
environment and in a file. With tracing off, no `OTEL_*` value stops the
startup — the environment may be shared with other OpenTelemetry programs —
and unsupported ones are mentioned in one Info line. The
`LOOMCYCLE_OTEL_*` settings are always checked.

The resource carries `service.name=loomcycle`, `service.version` (the
binary's), `service.instance.id` (`LOOMCYCLE_REPLICA_ID`, the replica label
`/metrics` uses) and `deployment.environment.name` (`LOOMCYCLE_ENVIRONMENT`);
`OTEL_SERVICE_NAME` and `OTEL_RESOURCE_ATTRIBUTES` override any of them.

A caller's trace context is read only from an authenticated request (a
bearer over HTTP or gRPC, a webhook whose signature verified, an accepted
A2A peer); open mode reads none. A run's `traceparent` goes on to the
operator's own MCP servers over HTTP (yaml, or saved with operator
authority), never to a model provider, a server a tenant registered, or the
HTTP and WebFetch tools. A sampled run's trace id is stored on the run and
returned as `trace_id` by get_run and the run's `started` event.

When the collector is unreachable, spans are dropped rather than waited on;
the outage is logged once (`otel: span export failing`), summarised every
five minutes, and its end logged (`otel: span export recovered`). `/metrics`
carries `loomcycle_otel_spans_ended_total`, `loomcycle_otel_spans_exported_total`,
`loomcycle_otel_spans_dropped_total` and
`loomcycle_otel_span_export_failures_total` (zeros while tracing is off). A
dropped span was discarded with the export queue full, sent in a batch whose
export failed, or rejected by a collector that accepted the rest of its batch
(an OTLP partial success: counted as an export that worked, its rejected spans
as dropped, and logged at most every five minutes).

#### Metrics

`GET /metrics` serves two kinds of series in the Prometheus text format.
The substrate (process, concurrency, provider lanes, model throughput,
the trace-export pipeline, build info) is read from live state. After it
come in-process instruments, counted where the work happens: they are
right at any trace sampling ratio (a rate derived from exported spans sees
only the sampled runs), and a scrape still runs no database scan (the one
query it makes is the pre-existing per-user quota snapshot in cluster mode,
bounded by a 1 s timeout).

| Series | Labels | What it counts |
|---|---|---|
| `loomcycle_runs_total` | `tenant`, `status`, `trigger` | Runs that ended. `status` is the stored one: `completed`, `failed`, `cancelled`, `rejected` (`unknown` for a run whose end an internal error path never recorded). `trigger`: `http`, `grpc`, `mcp`, `schedule`, `webhook`, `a2a`, `subagent`, `resume` (a paused run resumed, or a queued run restarted after a reboot), `surface` (a member's event on a parked persistent surface, RFC IH P4b). |
| `loomcycle_run_duration_seconds` | `tenant`, `status` | Histogram of a run's wall time. |
| `loomcycle_runs_active` | `tenant` | Runs started and not yet ended on this replica. |
| `loomcycle_tokens_total` | `tenant`, `provider`, `model`, `type`, `key` | Tokens written to the usage ledger, counted at the ledger write (a row the store refused is in neither). `type`: `input`, `output`, `cache_read`, `cache_write`; `key` is who paid, as the ledger records it: `operator`, `tenant` or `user`. |
| `loomcycle_cost_usd_total` | `tenant`, `provider`, `model` | The ledger's cost, for calls priced in US dollars. |
| `loomcycle_provider_requests_total` | `provider`, `model`, `outcome` | HTTP requests (attempts) to model providers. `outcome`: `ok`, `rate_limited`, `overloaded`, `client_error`, `server_error`, `timeout`, `network`, `cancelled` — the attempt span's `error.type`. |
| `loomcycle_provider_request_duration_seconds` | `provider`, `model` | Histogram of the time to the response headers. |
| `loomcycle_provider_retries_total` | `provider`, `reason` | Requests retried after a rate limit; `reason` is `header` (the provider's Retry-After) or `schedule`. |
| `loomcycle_provider_fallbacks_total` | `from`, `to` | Runs moved mid-run from one `provider/model` to another. |
| `loomcycle_model_call_duration_seconds` | `provider`, `model`, `purpose` | Histogram of a model call from the request to the end of its stream, for every model call: `purpose` is `turn` (a run's own turn), `compaction`, `recap`, `summary`, `emit_state` or `gateway` (the LLM gateway and its OpenAI-compatible routes), as `loomcycle.model.purpose` on the span. |
| `loomcycle_model_ttft_seconds` | `provider`, `model`, `purpose` | Histogram of the time to the first streamed event, counted from the call's provider-lane admission when it finished (as `loomcycle.ttft_ms`). |
| `loomcycle_tool_calls_total` | `tool`, `outcome` | Tool calls. An MCP tool of a server the operator's config declares (yaml `mcp_servers:`) is `mcp:<server>`; one of a runtime-defined server (an `MCPServerDef`, a tenant's included) is `mcp`, so a tenant cannot add series by naming servers; a client tool is `client`, a name the run was not given `unknown`. `outcome`: `ok`, `error` (the tool failed), `is_error` (it answered with an error result). |
| `loomcycle_tool_call_duration_seconds` | `tool` | Histogram of a tool call's time. |
| `loomcycle_db_pool_open`, `_in_use`, `_idle` | `db` | The store's connection pool (`db="store"`; SQLite's `sql.DB`, Postgres's pgx pool). The per-scope SQL Memory databases are not reported. |
| `loomcycle_db_pool_wait_total`, `loomcycle_db_pool_wait_duration_seconds_total` | `db` | Acquires that waited for a free connection, and their total wait. |
| `loomcycle_memory_consolidation_lag_seconds` | `backend` | Now minus the watermark (the newest settled chat folded in) that the latest consolidation pass left its target at. Passes run only for targets with new work, so it also grows on an idle system and stays high just after a catch-up: it is a backlog only while `loomcycle_memory_consolidation_pending` is above 0 (the shipped alert asks for both). |
| `loomcycle_memory_consolidation_pending` | `backend` | Consolidation targets with work at the latest fan-out. |
| `loomcycle_token_budget_used_ratio` | `tenant`, `period` | A tenant's month-to-date use of its token budget (`period="month"`): of the hard limit, else the soft one. Only tenants with a tenant budget. |
| `loomcycle_calc_refusals_total` | `error` | `Calc` tool calls refused, by error code (`syntax`, `domain`, `step_limit`, … — the codes `Context op=help topic=Calc/errors` lists, a closed set). A series appears with its first refusal. A high `syntax` or `type` rate means agents write expressions the language does not take; `step_limit` or `time_limit`, that they compute by brute force. |

A run, a user, a session or (by default) an agent is never a label. A
`model` label (on the token, cost, provider-request and model-call series,
and a fallback's `from`/`to`) names only models the operator configured:
`defaults.model`, the `models:` aliases and the models they point at,
`tiers`, `user_tiers`, yaml agents and the `pricing` table; re-read after a
config reload. A model only a `model_pattern` admits is labelled with the
pattern itself (`model="claude-haiku-*"`), since anyone can name a string
the pattern matches. Any other model — a gateway
caller's pinned model, a tenant-authored agent's — is counted as
`model="other"`, so no caller can grow the series set. A `provider` label is
always one the registry resolved.
`LOOMCYCLE_METRICS_AGENT_LABEL=1` adds `agent` (the agent name) to
`loomcycle_runs_total` and `loomcycle_tokens_total`, for a deployment with a
bounded agent catalogue. Every instrument holds at most
`LOOMCYCLE_METRICS_CARDINALITY_LIMIT` series (default 2000); past it, new
label sets are counted in one series labelled `otel_metric_overflow="true"`,
so totals stay right while the breakdown stops growing. The limit is
permanent for the process: series are cumulative and none expire until a
restart, so once an instrument is full every label set that appears later
lands in the overflow series, a tenant's included. With many active tenants
(roughly the limit divided by the series one tenant adds to an instrument:
for `loomcycle_tokens_total`, one per provider, model, `type` and `key`), the
tenants seen last are counted only in that overflow series, which carries no
`tenant` label: a scrape confined to such a tenant, and its own metric push
(see "Tenant telemetry export"), show nothing for it. Raise
`LOOMCYCLE_METRICS_CARDINALITY_LIMIT` for a deployment with that many
tenants, at the cost of the memory each series holds. Each series also
carries `replica_id` when `LOOMCYCLE_REPLICA_ID` is set, like the substrate
series.

`loomcycle_concurrency_per_user` (emitted only when the per-user cap is on)
names each user by `user_hash`, the keyed hash its spans carry as
`loomcycle.user_hash`, not by `user_id`: a scrape lands in a monitoring
system, outside the reach of erasure. With no `LOOMCYCLE_SECRET_KEY` there
is nothing to key the hash with and the series is left out. A query on
`loomcycle_concurrency_per_user{user_id=...}` must move to `user_hash`
(`loomcycle otel user-hash <tenant> <user>` prints it).

A reader confined to a tenant sees only the series labelled with its own
tenant: none of another tenant's, none of the operator-wide substrate (process,
lanes, semaphore, pools, export pipeline) and none without a tenant label (the
provider, tool and overflow series). Every token that reaches `/metrics` today
is an operator's and sees everything.

**OTLP export.** `OTEL_METRICS_EXPORTER=otlp` also exports the same
instruments over OTLP, plus the OpenTelemetry GenAI semantic-convention
histograms `gen_ai.client.token.usage` and `gen_ai.client.operation.duration`
(those only on this path). Off by default, also when traces are exported. It
needs `OTEL_EXPORTER_OTLP_ENDPOINT` or `OTEL_EXPORTER_OTLP_METRICS_ENDPOINT`,
an absolute http(s) URL, or the startup stops; an unsupported exporter name in
`OTEL_METRICS_EXPORTER` is ignored with a warning. The protocol is `OTEL_EXPORTER_OTLP_METRICS_PROTOCOL`,
else `OTEL_EXPORTER_OTLP_PROTOCOL` (`http/protobuf` or `grpc`); the exporter
reads the rest of `OTEL_EXPORTER_OTLP_*` and its `_METRICS_` forms itself
(headers, TLS, timeout, compression), and the reader
`OTEL_METRIC_EXPORT_INTERVAL` / `OTEL_METRIC_EXPORT_TIMEOUT` (milliseconds,
defaults 60000 / 30000). `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE` applies
too (read once, shared with traces), and is refused beside
`OTEL_EXPORTER_OTLP_HEADERS` or `OTEL_EXPORTER_OTLP_METRICS_HEADERS`; a
malformed header entry stops the startup without quoting it. With export off,
these values are not read and cannot stop the startup. Points carry
exemplars with the `trace_id` of a sampled run (the SDK's trace-based filter,
`OTEL_METRICS_EXEMPLAR_FILTER`). A failing collector is logged once
(`otel: metric export failing`), summarised every five minutes, and its
recovery logged; the next export carries the cumulative totals again.

Dashboards, alert rules and a collector configuration for these series ship
in [`deploy/observability/`](../deploy/observability/).

#### Sampling per tenant

A trace a tenant's work starts can be sampled at a ratio of that tenant's,
in place of the `OTEL_TRACES_SAMPLER` ratio — keep every trace of one
tenant while sampling the rest:

```yaml
observability:
  tracing:
    tenant_sampler_ratios:
      acme: 1      # every acme run
      beta: 0.1    # one beta run in ten
```

The yaml is the only source (a bad tenant id or a ratio outside 0–1 stops the
load). The ratio applies to every span that
starts a trace and names its tenant (`loomcycle.tenant`): a run's span, a
memory consolidation pass, a tool call made outside a run (the MCP, HTTP and
gRPC tool surfaces), and a model gateway call (`/v1/_llm/chat`,
`/v1/chat/completions`). A span with a parent follows the decision already
made for its trace — a run that joins a caller's trace (`traceparent`), a
sub-agent's run, everything under a run — and a tenant not listed uses the
global sampler. Keys are tenant ids, ratios 0–1;
anything else stops the startup. Read at startup; a config reload does not
change it.

To keep failed and slow runs whatever the ratio, sample at the collector
instead (the OpenTelemetry Collector's or Alloy's tail-sampling processor:
keep `status=ERROR`, keep `loomcycle.run` spans longer than your threshold,
sample the rest). A failed or cancelled run's span is an error; a tool call
that returned an error result is not (it sets `loomcycle.tool_is_error`).

#### Users on spans

A span names a run's user by `loomcycle.user_hash`: the first 16 hex
characters of HMAC-SHA256 over the tenant id and the user id, each preceded by
its length in bytes as a 4-byte big-endian number, keyed by a key derived from
`LOOMCYCLE_SECRET_KEY` (HKDF, its own label). The hash is stable, so one
user's traces are still found together, but the trace backend never holds the
user id. To find a user's traces, run the command with `LOOMCYCLE_SECRET_KEY`
set in the environment, as it is for the server (never type the key on the
command line, where the shell history keeps it):

```sh
loomcycle otel user-hash acme alice
```

and search `loomcycle.user_hash=<printed value>`. The command prints the hash
and nothing else; it never prints the key. Rotating the secret key
changes every hash; traces recorded before the rotation keep the old ones.

`LOOMCYCLE_OTEL_RAW_USER_ID=1` adds the raw `loomcycle.user_id` beside the
hash. Without `LOOMCYCLE_SECRET_KEY` there is nothing to key the hash with:
spans carry the raw `loomcycle.user_id` alone, and the startup logs a warning
saying so (only when tracing is on). A query on `loomcycle.user_id` written
before this change matches nothing once a secret key is set.

#### Renamed tracing variables

The four `LOOMCYCLE_OTEL_*` tracing variables are retired, with no fallback:
setting only one of them leaves tracing off. Rename them:

| Retired | Use |
|---|---|
| `LOOMCYCLE_OTEL_EXPORTER_OTLP_ENDPOINT` (retired) | `OTEL_EXPORTER_OTLP_ENDPOINT`. The value now keeps its scheme: `http://otel-collector:4318`, not `otel-collector:4318`. |
| `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS` (retired) | `OTEL_EXPORTER_OTLP_HEADERS`, or a file named by `LOOMCYCLE_OTEL_EXPORTER_OTLP_HEADERS_FILE`. The retired name stays an infrastructure secret: it is never interpolated, in case a stale value is still set. |
| `LOOMCYCLE_OTEL_SERVICE_NAME` (retired) | `OTEL_SERVICE_NAME`. |
| `LOOMCYCLE_OTEL_TRACES_SAMPLER_RATIO` (retired) | `OTEL_TRACES_SAMPLER=parentbased_traceidratio` with `OTEL_TRACES_SAMPLER_ARG=<ratio>`. An out-of-range ratio now stops the startup instead of being clamped. |

#### Tenant telemetry export

With `LOOMCYCLE_TENANT_TELEMETRY=1`, a tenant operator (or an admin, for any
tenant) can point loomcycle at the tenant's own OTLP collector, and that tenant's
spans (and, with `metrics` in `signals`, its own metric series) are exported
there as well as to the operator's collector. Nothing else changes: the
operator keeps its own export, its sampling and its resource.

A tenant's destination receives only spans stamped with its own
`loomcycle.tenant`; a span with no tenant (substrate work) is never sent to a
tenant, and neither is any span of a no-trace run. Each span is sent as the
tenant's copy: the resource is only `service.name`, `service.version` and
`loomcycle.tenant` (never the operator's host, replica or
`OTEL_RESOURCE_ATTRIBUTES`), the attributes are only those classified as the
tenant's (run, agent, model, token and tool attributes and the `gen_ai.*` ones,
not the operator's lane waits or code hashes), and error text is left out.

The endpoint must be `https://` (unless `LOOMCYCLE_TENANT_TELEMETRY_ALLOW_HTTP`)
and, when `observability.tenant_telemetry.allowed_hosts` is set in the yaml, one of those hosts.
The collector's headers live in a tenant credential (`headers_credential`)
whose value is the header block (`authorization=Basic …,x-scope-orgid=…`),
restricted by its `allowed_urls` to the endpoint; a credential that may be
sent anywhere is refused. Every connection goes through the same address guard
as the HTTP tool (`LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST` exempts what it
exempts), redirects are never followed, and the operator's
`OTEL_EXPORTER_OTLP_*` headers and certificates are never sent to a tenant's
collector.

With the operator's own tracing off (no `OTEL_EXPORTER_OTLP_ENDPOINT`), turning
tenant export on installs a recording tracer where there was none: every span
the sampler keeps is built and ended for every run, whether or not its tenant
has a destination, a small CPU and allocation cost per span. Those spans go to
tenants only: runs record no trace id (there is no operator trace to link
to) and no `traceparent` is sent to MCP servers. That tracer samples with the
operator's `OTEL_TRACES_SAMPLER` / `OTEL_TRACES_SAMPLER_ARG`, read and checked
as they are with tracing on (a bad value stops the startup).
`OTEL_SDK_DISABLED=true` turns off tenant trace export as well: no span is
recorded for anyone, and the startup logs a warning saying so.

Each tenant has its own bounded queue; a slow or unreachable collector drops
that tenant's spans (counted) and holds up nobody else's, and no run ever waits
on an export. Exports share 16 slots on a replica, and one tenant holds at most
two of them at once (span batches, metric pushes and tests together), so a few
tenants whose collectors never answer cannot take every slot; an export that
finds no slot within a second is dropped as busy and counted. `/metrics` counts the exports per tenant:
`loomcycle_tenant_telemetry_exported_total`, `…_dropped_total`,
`…_export_failures_total`, and `loomcycle_tenant_telemetry_pipelines`.

With `metrics` in `signals`, the tenant's own series of the in-process
instruments (the `loomcycle_*` families of `/metrics`: runs, tokens and cost,
model and tool calls, its own export counters) are pushed to
`<endpoint>/v1/metrics` (or over gRPC) every 60 seconds, as cumulative OTLP
metrics under the same minimal resource as its spans. They are exactly the
series a tenant's confined `/metrics` scrape shows: a series without a
`tenant` label (database pools, provider attempts, the overflow series),
another tenant's, one naming a user, and the GenAI convention histograms are
never sent, and exemplars are left out. No instrument is added for it: each
interval reads the instruments once and splits them by tenant. A push goes
through the same address guard, header credential, export slots and timeout
as a span export, one in flight per tenant, so a hung collector delays no
other tenant. A tenant whose series have not changed for 10 minutes stops
being pushed (the values it last received stand) until they change again; at
most 256 tenants are pushed at once on
a replica, and the last values are pushed when the process stops. A failed
push counts in `export_failures` and reads `metrics: <category>` in
`last_error`, which only a later successful push clears;
`loomcycle_tenant_telemetry_metric_pushes_total{tenant,outcome}` counts pushes
on `/metrics`. The header credential's `allowed_urls` must cover the URL of
every signal sent: a credential bound to `<endpoint>/v1/traces` alone is
refused for a policy that pushes metrics.

Setting it up, as the tenant operator (an admin adds `"tenant": "<id>"`, or
`?tenant=` on the other routes):

```sh
# 1. The collector headers, as a tenant credential bound to the endpoint.
curl -X POST "$LOOMCYCLE/v1/_credentialdef" -H "Authorization: Bearer $TOKEN" \
  -d '{"op":"create","scope":"tenant","name":"otel-headers","value":"authorization=Basic …,x-scope-orgid=acme","allowed_urls":["https://otlp.example.net/otlp"]}'
# 2. The policy.
curl -X PUT "$LOOMCYCLE/v1/_telemetry" -H "Authorization: Bearer $TOKEN" \
  -d '{"endpoint":"https://otlp.example.net/otlp","headers_credential":"otel-headers"}'
# 3. One test span (and, with metrics, one test metric), answered at once:
#    {"test":{"ok":true,...}} or a category of failure.
curl -X POST "$LOOMCYCLE/v1/_telemetry:test" -H "Authorization: Bearer $TOKEN"
# What is set, and this replica's status (exported, dropped, the last error).
curl "$LOOMCYCLE/v1/_telemetry" -H "Authorization: Bearer $TOKEN"
# Stop.
curl -X DELETE "$LOOMCYCLE/v1/_telemetry" -H "Authorization: Bearer $TOKEN"
```

The same operations are the `TenantTelemetry` gRPC call, the `telemetry` MCP
tool, `getTelemetry` / `setTelemetry` / `deleteTelemetry` / `testTelemetry`
in the TypeScript client, their Python twins, and Settings → Telemetry in the
Web UI. `protocol` is `http/protobuf` (spans posted to `<endpoint>/v1/traces`)
or `grpc`; `signals` is `traces` (the default), `metrics` or both;
`sampler_ratio` (0–1, at most `LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO`, default
1 or the cap) is the share of the tenant's traces it receives (see "Sampling
for two destinations" below; a destination without `traces` has no ratio and
raises no spans). A set is written to the audit log
(`tenant_telemetry_set`) before it takes effect and is refused when the record
cannot be written; a delete is recorded as `tenant_telemetry_delete`.

**Sampling for two destinations.** A trace is sampled once, when it starts,
and each destination then keeps its own share by trace id. A span that starts
a trace of a tenant with a destination is sampled when the operator's sampler
(`OTEL_TRACES_SAMPLER`, or the tenant's ratio in "Sampling per tenant") keeps
it, or when its trace id falls under the tenant's `sampler_ratio`. The
operator's collector receives exactly the spans its own sampler keeps: a trace
sampled only because of the tenant's ratio is marked as such and never
exported to the operator, nor counted in its export statistics, nor linked
from a run (no trace id is recorded) or propagated to an MCP server. The
tenant's collector receives a span only when its trace id falls under the
tenant's ratio, by the same test `traceidratio` uses. Both tests depend on the
trace id alone, so each destination receives whole traces, never fragments
(where the operator's sampler is not parent-based, a child span it would drop
is still kept for the tenant). The operator's volume does not change when a
tenant raises its ratio; what grows is the number of spans recorded in the
process, bounded by `LOOMCYCLE_TENANT_TELEMETRY_MAX_RATIO`. Spans under a
caller's trace (`traceparent`) follow the operator's decision and are only
thinned, never raised; a no-trace run is never raised. A trace is decided at
its root, so a run whose span has a parent the operator's sampler dropped
gets no raise either: a run a webhook starts (its parent is the
`webhook.receive` span, which names no `loomcycle.tenant` and so is sampled
by the operator's sampler alone), and a run under a caller's unsampled
`traceparent`. The tenant's ratio applies to those runs only as far as the
operator's sampler kept their trace. A new ratio applies to
traces that start after it reaches the replica; one in progress keeps its
start-time decision, and may be cut short on the tenant's side if the tenant
lowered its ratio meanwhile.

A failed export, in the test's answer and in the status's `last_error`
alike, is reported as a category only — `blocked` (the address guard refused
every address), `dns`, `connect`, `timeout`, `tls`, `redirect` (never
followed), `http_<status>`, `grpc_<code>`, `rejected` (the collector took the
request and refused the span), `busy` (every export slot was held) or
`export_failed` — never the addresses, the network error's text or the
collector's answer; the operator's log keeps the error itself, scrubbed of
header values. A tenant may run one test every 10 seconds on each replica (a
second is refused, `429 rate_limited`), and a test takes one of the 16 export
slots every tenant shares.

With `LOOMCYCLE_TENANT_TELEMETRY_ALLOW_HTTP` an `http://` endpoint is accepted,
but it can carry no header credential: a credential's `allowed_urls` are
https-only, so none can be bound to it. With the gate off, the Web UI hides the
Telemetry page and the MCP server does not list the `telemetry` tool.

A stored policy is held to the operator's rules every time it is used, not
only when it was set: after the operator removes a host from
`observability.tenant_telemetry.allowed_hosts`, takes the http override away or
lowers the ratio cap, a policy that no longer passes stops exporting and its
status says `policy no longer valid: <reason>`. A snapshot carries the policies
(never the header credential, which stays behind like every sealed
credential); a restore keeps only those the target's rules allow, and a
restored policy that names a header credential exports once the tenant stores
that credential again on the target. The status is per replica; each replica
re-reads the policies and their credentials every minute, so a rotated or
expired header credential is picked up within a minute.

#### Tenant content capture

Off by default, behind two gates: the operator sets
`LOOMCYCLE_TENANT_CONTENT_CAPTURE=1`, and the tenant sets
`"content_capture": "on"` on its policy (optionally `"content_max_chars"`,
256–65536, default 4096). Content travels on spans, so the policy's `signals`
must include `traces`: a metrics-only policy asking for capture is refused, and
one stored that way exports its metrics without content. A run of that tenant then records, on the spans its
collector receives, what the model was given and answered and what its tools
were called with and returned, as the GenAI semantic conventions (release
1.41.0) name them: `gen_ai.system_instructions`, `gen_ai.input.messages` and
`gen_ai.output.messages` on `loomcycle.model.call`, and
`gen_ai.tool.call.arguments` and `gen_ai.tool.call.result` on
`loomcycle.tool.call`.

- **Only the tenant's collector gets it.** The operator's exporter strips every
  one of those keys before export, whatever the tenant's policy; the operator's
  copy of a span is what it was without capture.
- **Redacted, then cut.** Each value passes the same redactor the stored
  transcript does (the operator's secret env values, credentials resolved for
  the tenant's runs, secrets a run observed, the secret-shaped patterns, signed
  URL parameters; a `credentialdef` value and a `crypto` plaintext by field)
  before it is serialised, and each attribute is then cut to
  `content_max_chars` characters with a `…[truncated N chars]` marker (a cut
  value is no longer valid JSON). Images and other binary attachments are
  recorded as `{"type", "media_type", "bytes"}`, never their data. With
  `LOOMCYCLE_REDACT_SECRETS=0` nothing is captured.
- **Not for every run.** A no-trace run captures nothing and sends nothing, and
  neither does content a no-trace sub-run handed its parent (recorded as
  `[content not retained]`). An agent whose definition says
  `telemetry: { content_capture: never }` never captures, whatever its
  tenant's policy; a fork cannot take that away, and no run request can
  change it. It takes its spawn tree with it: a sub-run of a never run (at any
  depth) captures nothing whatever its own agent says, and a never sub-run's
  answer is recorded as `[content not captured]` on its parent's tool span and
  in the parent's later captured model input (the parent still reads and
  stores it). Otherwise a sub-run decides for its own agent. A resumed
  sub-run reads `never` back from its ancestors' runs, and captures nothing
  when any of them cannot be read. Two places can still carry a never
  sub-run's answer, reworded, into what its capturing parent captures: a
  stateful parent's state, which copies what its tools returned, and a
  compaction summary of the parent's history. An agent whose sub-runs'
  answers must never leave belongs under a parent that is `never` itself.
- **Stops when the tenant turns it off.** Whether a run may capture is decided
  when it starts, and every recording then asks again whether the tenant still
  captures: turning capture off (or deleting the policy) stops it at once for
  runs already going too. A span batch leaving for the collector carries
  content only while the destination, as it is then, captures; a destination
  set without capture never receives any, even from a run that started under
  the old one.
- **Outside erasure.** Content in the tenant's backend is beyond loomcycle's
  reach, as content in the operator's is. Each replica records, at most once a
  minute per tenant, that capture was used (a run that cannot be recorded
  captures nothing, and after a failed write the tenant's runs start without
  capture for 30 seconds before it is tried again; a long run moves the
  record's last time while it records, in the background), and a subject erasure's report and result name the window:
  "content exported to the tenant telemetry destination between <first> and
  <last>". The Web UI says so where capture is turned on.
- **Audited.** A set's audit record carries its `telemetry_content_capture`.

Capture costs CPU in proportion to what each model call is shown: every
message of the conversation is redacted and serialised on every call, before
the field is cut.

## 9m. Retention — what is deleted with age (`retention:`)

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

Each family's `mode` is `off` (the default), `prune` or `export+prune`; any other value stops the load. `export+prune` writes what it is about to delete under `export_dir` and then deletes it. That holds for `defs` (each version as JSON), `chats` (each session with its runs and events; chats of `internal:` agents and sessions marked no-trace are deleted without a copy), `mem` (each facet of the retired agent's memory) and `empty_dossier` (the dossier's record). One of those four in that mode with no `export_dir` deletes nothing. `mem_content` has no export: its mode is `off` or `prune`, and `export+prune` stops the load, because it would delete and write no copy. A family whose mode deletes must set `max_age`, or the load stops: with no minimum age the first sweep deletes everything eligible (every finished unpinned chat, for `chats`), so that has to be written as an explicit `max_age: 0s`.

| Key | Default | Effect |
|---|---|---|
| `retention.enabled` | `false` | Starts the retention sweeper. |
| `retention.interval` | `1h` | How often the retention sweeper runs. |
| `retention.export_dir` | none | Where `export+prune` writes what `defs`, `chats`, `mem` and `empty_dossier` delete. |
| `retention.defs.mode` | `off` | Prunes old versions of substrate definitions. |
| `retention.defs.max_age` | required when the mode deletes | Only versions older than this are eligible; `0s` = any age. |
| `retention.defs.keep_last_n` | `5` | Versions kept per (tenant, name) regardless; `0` keeps none. |
| `retention.chats.mode` | `off` | Deletes aged sessions with their runs and events; pinned sessions are exempt. Chats of `internal:` agents are deleted after 3 days whenever this family is on. Nothing is inherited from the removed usage archiver. |
| `retention.chats.max_age` | required when the mode deletes | A session whose runs all finished longer ago than this is eligible; `0s` = every finished unpinned session. |
| `retention.mem.mode` | `off` | Reclaims the memory of fully retired agents. |
| `retention.mem.max_age` | required when the mode deletes | Only agents whose last definition change is older than this. |
| `retention.mem_content.mode` | `off` | Prunes superseded memory content from live scopes (evidential content is exempt). `off` or `prune` only: this family has no export. |
| `retention.mem_content.max_age` | required when the mode deletes | Only content retired longer ago than this. |
| `retention.empty_dossier.mode` | `off` | Deletes subject documents left with no facts and no references. Off by default: one user's erasure could otherwise delete a record others see. |
| `retention.empty_dossier.max_age` | required when the mode deletes | Only dossiers untouched longer than this. |
| `retention.usage_detail.max_age` | `30d` | Per-call usage rows older than this are rolled up and deleted; totals are kept. This rollup always runs and has no mode. |
| `retention.trace.max_age` | `30d` | How long an indexed conversation turn stays searchable (the trace index itself is `LOOMCYCLE_MEMORY_TRACE_INDEX`). |

The audit stream's retention is separate and stays in the environment (`LOOMCYCLE_AUDIT_RETENTION_DAYS`), with the rest of the audit posture.

### Deleted documents (`storage.deleted_retention_days`)

A caller's `delete_document` or `delete_chunk` keeps the rows, marked deleted, so `restore_document` can bring them back (RFC HW; see DOCUMENTS.md, "Deleting and restoring"). The deleted sweeper removes them for good once the window has passed:

```yaml
storage:
  deleted_retention_days: 30   # 1 to 365; unset means 30
```

- The window is in days, from 1 to 365. Unset means 30. Zero, a negative number or a value above 365 stops the load. Zero does not mean "keep forever" or "remove at once": keeping forever is what the window prevents, and an immediate removal is the operator's `delete_document` with `purge: true`.
- The same window applies to Memory: a `set` over a value or a `delete`, through the Memory tool or the Memory routes, keeps the value it replaced as the key's one previous value, which Memory `restore` swaps back. A previous value also ends with the key's own TTL. Previous values count against the scope's Memory quota until they are removed.
- The sweeper runs whenever there is a store, whether or not `retention.enabled` is set: it removes only what a caller already deleted or overwrote. Documents are swept when SQL Memory and the Document tool are on. It runs every `retention.interval` (default 1h), on one replica of a cluster at a time, and removes at most 500 documents, chunk subtrees and previous values per pass.
- A document restored, or deleted again, after the sweep listed it is left alone: the sweep reads each one again inside the transaction that removes it.
- The deleted rows count against the scope's SQL Memory quota until they are removed.

Restoring from a run needs the agent field `restore_scopes`: the scopes (`agent`, `user`, `tenant`) in which its runs may call Document `restore_document` and Memory `restore`. Unset or `["-*"]` grants none; an unknown value stops the load and AgentDef create/fork. A sub-agent holds only the scopes both it and its parent run hold. An in-run author cannot grant a scope it does not hold, and a team's own agents are held to the same rule. Not per-run overridable; not part of `content_sha256`. A run holding `Document` in `read` or `no_delete` mode, or `Memory` in `no_delete` mode (`tool_modes`), is refused that tool's restore whatever its `restore_scopes`. Off-run, the scope's owner, the tenant's operator and the admin restore without it.

### Document sync guard (`storage.sync_max_change_percent`)

A document sync with a git source (RFC IC; see DOCUMENTS.md, "Sync with a git repository") that already has a base, and would change more than this share of a document's parts, or of a folder binding's documents, writes nothing and fails with `mass_change`. The caller runs it anyway with `allow_mass_change: true`, after `diff_remote` has shown what it would do.

```yaml
storage:
  sync_max_change_percent: 30   # 1 to 100; unset means 30
```

- A percent from 1 to 100; unset means 30. Zero, a negative number or a value above 100 stops the load. 100 turns the guard off.
- The limit is never below three parts (or three documents), so a small document can still take a few edits.
- A first sync (no base yet) is not guarded: it takes the side being read by design.

### Document releases (`storage.document_releases`)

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

## 9n. Conversion workers (`conversion:`)

File conversion is the one kind of work whose memory is set by what someone put in a file. One Office document at every extraction cap can take about 700 MiB. Inside the runtime's own process, a file that exhausts memory takes every run on the replica with it. `conversion.mode: local` moves every conversion into **conversion workers**: child processes of the same binary that the runtime starts, supervises and restarts (RFC GO).

**The default is `local` on every OS.** A parser crash or a heap blow-up on a hostile file then kills a child, not the runtime, and the helper programs (pdftoppm, ffmpeg, the speech encoder, Typst, the diagram and DjVu tools) run in the children too. On Linux a child's raised OOM score also makes the kernel kill a worker before the runtime; elsewhere nothing steers the kernel's choice under host memory pressure. `mode: inprocess` keeps conversions and the helpers in the runtime, and is only ever your explicit choice. Local workers that cannot start (no writable temp directory for the socket, for one) stop the boot, whether the mode is written or the default; write `mode: inprocess` to run without them. Up to v1.177 the default was `inprocess` off Linux, and a default that could not start fell back to it. A runtime image without ffmpeg or pdftoppm (the distroless one) has none for its children either: recordings, encoded speech and OCR page rendering then need `remote` workers from the `loomcycle-worker` image.

```yaml
conversion:
  mode: local              # local (default) | inprocess | remote | local+remote
  queue_wait_s: 60         # how long a conversion waits for a free worker before a busy answer
  quarantine_ttl_s: 3600   # how long a file that killed a worker is refused
  local:
    workers: 2             # children kept running (1–64)
    memory_limit_mb: 1024  # each child's GOMEMLIMIT (at least 128)

worker_endpoint:           # where workers of their own attach (modes remote and local+remote)
  listen: ""               # host:port of the worker endpoint, never the API port
  tls:                     # required for a listen address off the loopback, unless insecure
    cert_file: ""
    key_file: ""
    client_ca_file: ""     # optional: workers must present a certificate signed by it (mutual TLS)
  insecure: false          # serve off the loopback without TLS: only on a network the runtime and its workers alone share
```

`worker_endpoint` is the endpoint every kind of worker attaches to, so it is a block of its own rather than part of `conversion`. Its keys were first written as `conversion.listen`, `conversion.tls` and `conversion.insecure`, and those still work: a value `worker_endpoint` leaves unset is taken from them, and a value both blocks set must be the same, or the runtime refuses to start and names both keys. The older keys are still accepted only in modes `remote` and `local+remote`. A `worker_endpoint` written while neither `conversion.mode` nor `workspace.mode` attaches workers of their own is checked and logged as unused at startup. The server behind the endpoint holds each worker stream to a 1 MiB flow-control window and each worker connection to 8 MiB, and the workers dial with the same windows, so a slow reader on either side holds a bounded amount of the other's data.

What `local` does:

- The runtime listens on a Unix socket in a private directory (mode 0700) and starts `local.workers` copies of itself as `loomcycle worker`. Each child has `GOMEMLIMIT` set from `local.memory_limit_mb`, and on Linux raises its own `oom_score_adj` to 1000, so that in a shared cgroup the kernel kills a worker before the runtime. A child exits when the runtime does.
- A child gets a minimal environment: `PATH`, `HOME`, the temp-directory and locale variables, its token, its memory limit, and the runtime's helper command lines (`transcription.ocr.rasterize.command`, `transcription.ocr.djvu.text.command`, `transcription.ocr.djvu.inspect.command`, `transcription.ocr.djvu.rasterize.command`, `transcription.stt.media.command`, `speech.encode.command`, `LOOMCYCLE_RENDER_PDF_COMMAND`, `LOOMCYCLE_RENDER_DIAGRAM_COMMAND`, and `LOOMCYCLE_HELPER_WRAPPER`). It holds no provider key, no store connection and no setting of the runtime's, and it is never given a path. The runtime keeps every grant, fence and inbox write, and sends the worker only the file's bytes, which it spools to its own temp directory.
- Everything that parses a file runs on the workers: `File op=extract`, the page cuts and page rendering of an OCR pass, the conversion of a recording for speech-to-text (the `File` tool and `/v1/audio/transcriptions`), the encoding of synthesized speech (`/v1/audio/speech`), the re-encoding of an image a vision model must have scaled, and the writing of a Document as a file (`File op=render` and the off-run export; a PDF is typeset by `LOOMCYCLE_WORKER_WRITE_COMMAND`, and ODT and EPUB go only to workers of a release that writes them), and the drawing of each Mermaid diagram in such a file as a picture (`LOOMCYCLE_WORKER_MERMAID_COMMAND`). The runtime still makes the model calls; a worker only converts.
- A helper runs in the worker's scratch directory (`LOOMCYCLE_WORKER_SCRATCH`), not in the run's inbox, under the time bound the runtime sets for its job (`transcription.stt.timeout_s`, `speech.timeout_s`, two minutes for an OCR page). A `LOOMCYCLE_HELPER_WRAPPER` sandbox must keep that directory writable rather than the inbox root. A worker offers a helper's jobs only when the helper's program is found on its `PATH`; when no attached worker has it, the call is refused saying the program is not installed where the workers run. A change to a helper setting reaches the workers when they next start.
- A worker that dies mid-job fails that one call, and the file is quarantined for `quarantine_ttl_s`: it is refused with "crashed the file converter" instead of being sent to the next worker. A dead child is started again with backoff (1 s, doubling to 30 s). With every worker busy, a call waits `queue_wait_s` and is then answered as a busy server the model may retry. With no worker attached at all, the call is refused. The runtime never falls back to converting in its own process.
- `LOOMCYCLE_EXTRACT_CONCURRENCY` still bounds `op=import`; extraction is bounded by the workers. The `loomcycle_extractions_*` gauges then report the pool.

`remote` listens on `worker_endpoint.listen` for workers that run as their own containers (the `loomcycle-worker` image) and sends every conversion to them; `local+remote` runs both kinds in one pool. A network endpoint needs `LOOMCYCLE_WORKER_TOKEN` of at least 32 characters in the runtime's environment, or the runtime refuses to start; local children then present the same token. An endpoint off the loopback needs `worker_endpoint.tls` (a certificate and key; with `client_ca_file`, workers must also present a certificate) or an explicit `worker_endpoint.insecure: true`. [WORKERS.md](WORKERS.md) is the guide to running remote workers.

`/metrics` adds `loomcycle_conversion_workers`, `_slots`, `_idle_slots`, `_inflight`, `_waiting`, `_quarantined_files`, and the counters `loomcycle_conversion_jobs_total{kind,outcome}`, `loomcycle_conversion_worker_deaths_total`, `loomcycle_conversion_worker_respawns_total` and `loomcycle_conversion_streams_refused_total{stream,reason}`. The last counts worker streams refused at a bound: a worker holds at most its slots plus 8 `work` streams (`over_limit`), and the endpoint at most 256 `attach` and `work` streams that sent no first frame (`pending`), each for at most 10 seconds (`no_first_frame`, ended with `DeadlineExceeded`). Attaches from the network are paced: 20 may come at once, then one a second (`paced`); every worker presents the one token, so the pace is the endpoint's. The runtime's own children, which attach on its private socket, are not paced. At most 128 workers are attached at once (`over_workers`), and a worker that detaches frees its place. A stream refused at a bound ends with `ResourceExhausted`, and a worker retries it after its backoff.

The runtime reads two render helpers of its own (RFC GR). It runs them when it converts in process, and in `local` mode it hands them to its children as `LOOMCYCLE_WORKER_WRITE_COMMAND` and `LOOMCYCLE_WORKER_MERMAID_COMMAND`. A remote worker reads its own. Each is checked at boot: a command the runner could not run, a placeholder its job does not fill, or a command without `{in}` and `{out}` refuses the boot. Both run under `LOOMCYCLE_HELPER_WRAPPER`.

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_RENDER_PDF_COMMAND` | `typst compile --root {dir} {in} {out}` | The PDF typesetter for `File op=render format: pdf` and the PDF download. Placeholders `{in}` (the Typst source), `{out}` (the PDF) and `{dir}` (the job folder holding the source and its pictures). Set it to pin a Typst binary by path or to confine it. Where the program is not installed, a PDF render answers that this server cannot write PDF. |
| `LOOMCYCLE_RENDER_DIAGRAM_COMMAND` | `merman-cli render -q -s 2 -o {out} {in}` | The Mermaid diagram renderer for a rendered file. Placeholders `{in}` (the diagram's source) and `{out}` (a PNG, drawn at twice the size it is shown). Where the program is not installed, diagrams stay code. |

The worker reads these variables. In `local` mode the runtime sets them for its children; they are listed for an operator who runs `loomcycle worker` by hand:

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_WORKER_TOKEN` | — | The secret a worker presents to the dispatcher, compared in constant time. In `local` mode the runtime makes a new one at each start and passes it to its children only. In `remote` and `local+remote` the runtime reads it too, and refuses to start without one of at least 32 characters. |
| `LOOMCYCLE_WORKER_TLS_CA` | — | Turns TLS on for dispatchers that are not a Unix socket: the CA file the dispatcher's certificate is checked against, or `system` for the system roots. |
| `LOOMCYCLE_WORKER_TLS_CERT`, `LOOMCYCLE_WORKER_TLS_KEY` | — | The worker's client certificate and key, for an endpoint with `worker_endpoint.tls.client_ca_file`. |
| `LOOMCYCLE_WORKER_TLS_SERVER_NAME` | the host dialled (the name, for `dns:///`) | The name the dispatcher's certificate is checked against. |
| `LOOMCYCLE_WORKER_INSECURE` | — | `1` lets a worker dial a dispatcher off its own host without TLS. Without it, and without TLS, such a dispatcher is refused. |
| `LOOMCYCLE_WORKER_DISPATCHER` | — | The runtimes a worker attaches to when `--dispatcher` is not given: comma-separated `host:port`, `unix:///path`, or `dns:///name:port` for every address of a name, looked up again every 30 seconds. |
| `LOOMCYCLE_WORKER_SLOTS` | 1 | Conversions one worker runs at once, 1–64. One means a worker that dies takes exactly the job that killed it. |
| `LOOMCYCLE_WORKER_SCRATCH` | the system temp directory | Where a worker spools each job's input and runs its helpers. Never shared with the runtime. |
| `LOOMCYCLE_WORKER_RASTERIZE_COMMAND` | — | The OCR page rasteriser this worker runs, written as `transcription.ocr.rasterize.command`. Unset: the worker takes no page rendering. |
| `LOOMCYCLE_WORKER_DJVU_TEXT_COMMAND` | `djvutxt --detail=page --page={pages} {in}` when `djvutxt` is on `PATH` | The DjVu text-layer reader (RFC GV P3), written as `transcription.ocr.djvu.text.command`. Placeholders `{in}` (the DjVu file) and `{pages}` (the pages to read, as `1-3,7`); it must write one S-expression per page, as `djvutxt --detail=page` does. Unset and no `djvutxt`: the worker reads no DjVu and does not carry the `djvu` label. |
| `LOOMCYCLE_WORKER_DJVU_INSPECT_COMMAND` | `djvused -e {script} {in}` when `djvused` is on `PATH` | The DjVu outline and metadata reader, written as `transcription.ocr.djvu.inspect.command`. `{script}` is always `print-outline` or `print-meta`, never text from a file or a caller. Unset and no `djvused`: DjVu is read without its outline and metadata. |
| `LOOMCYCLE_WORKER_DJVU_RASTERIZE_COMMAND` | `ddjvu -format=tiff -page={page} -size={size} {in} {out}` when `ddjvu` is on `PATH` | The DjVu page renderer for OCR (RFC GV P4), written as `transcription.ocr.djvu.rasterize.command`. Placeholders `{in}` (the DjVu file), `{page}` (one page number), `{size}` (the box the page is fitted in, `1568x1568`) and `{out}` (the TIFF it must write); every value is the runtime's own. The worker decodes the TIFF only after checking from its header that it fits the box, and sends the page on as PNG. Unset and no `ddjvu`: the worker does not carry the `djvu_render` label, and a DjVu extraction that asks for OCR is read for its text layer only, saying page OCR is not available. |
| `LOOMCYCLE_WORKER_MEDIA_COMMAND` | — | The recording converter, written as `transcription.stt.media.command`. Unset: no media conversion. |
| `LOOMCYCLE_WORKER_ENCODE_COMMAND` | — | The speech encoder, written as `speech.encode.command`. Unset: no encoding. |
| `LOOMCYCLE_WORKER_WRITE_COMMAND` | `typst compile --root {dir} {in} {out}` when `typst` is on `PATH` | The PDF typesetter for `File op=render format: pdf` (RFC GR). Placeholders `{in}` (the Typst source), `{out}` (the PDF) and `{dir}` (the job folder). Unset and no `typst`: the worker takes no PDF renders. |
| `LOOMCYCLE_WORKER_MERMAID_COMMAND` | `merman-cli render -q -s 2 -o {out} {in}` when `merman-cli` is on `PATH` | The Mermaid diagram renderer for a rendered file (RFC GR P4d). Placeholders `{in}` (the diagram's source) and `{out}` (the PNG, drawn at twice its size). Unset and no `merman-cli`: the worker draws no diagrams, and they stay code. |
| `LOOMCYCLE_HELPER_WRAPPER` | — | The sandbox every helper runs under, as for the runtime (§ transcription). |

A worker reads its helper commands from its own environment and never from the dispatcher: a job says what to convert, never what to run.

### Workspace workers (`workspace:`)

A workspace worker (RFC GW) holds an agent's workspaces, directories in which it runs commands and works on files, out of the runtime's process. It attaches to the same `worker_endpoint` as conversion workers, on a service of its own. Agents use it through the `Workspace` tool ([TOOLS.md](TOOLS.md)), with a per-agent `workspace:` grant. A workspace belongs to the run that opened it and is removed when that run ends; a sweeper every 60 seconds removes what runs that ended without the release left (a runtime killed mid-run, a deleted run tree), and marks `lost` the workspaces of a worker no replica has seen for `lost_after_s` (at least 180 seconds: an attached worker's workspaces are marked as seen every 60). The `host` engine is **not a sandbox**: a command runs as the worker's OS user, with no isolation. [WORKERS.md](WORKERS.md#workspace-workers) has the short guide.

```yaml
worker_endpoint:
  listen: 127.0.0.1:7788
workspace:
  mode: remote             # off (default) | local | remote | local+remote
  # local:                 # mode local / local+remote only
  #   tenant: ""           # the one tenant the local worker serves; unset = worked out at boot
  #   root: ""             # default <LOOMCYCLE_DATA_DIR>/workspaces
  max_per_run: 4           # workspaces one run holds at once
  max_per_tenant: 0        # a tenant's workspaces across its runs; 0 = unlimited
  exec:
    default_timeout_s: 120 # a command that names no timeout
    max_timeout_s: 900     # the longest a command may ask for
  lost_after_s: 300        # a worker away this long has its workspaces marked lost
  disk_quota_mb: 2048      # what one workspace may hold on its worker's disk; 1 to 16777216 (16 TiB)
  copy:
    max_files: 2000        # the files a folder copy may move
    max_bytes: 1073741824  # the bytes a folder copy may move (1 GiB)
  checkout:
    max_documents: 500     # the documents one File op=checkout writes; 1 to 100000
    max_bytes: 268435456   # the bytes one checkout writes (256 MiB); 1 byte to 16 TiB
  convert:
    memory_limit_mb: 1024  # the local worker's conversion child; 64 to 1048576
  kernel:
    interrupt_grace_seconds: 5 # a cell interrupted at its timeout, then its interpreter killed; 1 to 300
  checkpoint:
    max_per_workspace: 8   # the checkpoints one workspace may hold; 1 to 100
  push:                    # RFC GW §6.2: what a git workspace's push may do (P11)
    ref_prefixes: [refs/heads/] # where a workspace's own branch may be named; add refs/tags/ to allow pushing new tags
    max_bytes: 67108864    # one push's body (64 MiB); 1 byte to 1 GiB
    adopt_existing: false  # may a workspace be opened on a branch that already exists on the forge
  git:                     # RFC GW P11: a worker's mirror of each repository
    mirror_max_mb: 4096    # one mirror's cap; a fetch that would pass it is refused; 1 to 1048576
    mirror_idle_s: 3600    # a mirror no workspace pins is removed this long after its last use (the local worker; a remote one reads LOOMCYCLE_WORKSPACE_MIRROR_IDLE_S); 1 to 2592000
  personal_workers: false  # RFC GW §4.5: let a user's own machine attach as a worker of that user's runs; local deployments only
  template:
    max_mb: 1024           # one template's archive, in MiB; 1 to 65536
    max_per_tenant: 20     # the templates a tenant holds, user and tenant ones together; 1 to 1000
    max_per_user: 5        # one user's user templates (runs and MCP sessions of the subject together); 1 to max_per_tenant
  egress:                  # RFC GW §6.3: the routes a workspace reaches the network through
    routes:
      pypi: { url: "https://pypi.org/" }   # GET and HEAD, no credential
      crm:
        url: "https://api.crm.example/v2/"
        methods: [GET, POST]               # default GET, HEAD
        credential: "$cred:crm_token"      # a stored credential; never a literal
        auth: bearer                       # bearer (default) | basic | header (with header: <Name>)
    tenant_routes: false   # may a tenant operator write routes of its own (EgressRouteDef)
    # tenant_hosts: [api.crm.example]      # the hosts a tenant's route may name; unset = any public host
    limits:
      rate_per_minute: 600 # requests a minute, per workspace and route
      max_bytes: 4294967296 # request and response body bytes, per workspace and route (4 GiB)
  mcp:                     # the `workspace` tool of loomcycle's MCP server (RFC GW D35)
    enabled: false         # off unless set
    ops: [read, write]     # what a session may do: read, write, exec (exec only when listed)
    idle_release_s: 3600   # released after this long without an op; 1 to 2592000
    max_lifetime_s: 86400  # released this long after it opened; 1 to 2592000
    egress: []             # operator routes a session's workspace may use; empty = none
  expose:                  # RFC GW §5.3: a workspace's server shown to its user as a page
    enabled: false         # off unless set; an agent also needs workspace.expose: true
    max_per_workspace: 2   # ports one workspace may expose at once; 1 to 16
    max_connections: 32    # requests open at once to one workspace's pages, per replica; 1 to 1024
    idle_timeout_s: 900    # a page no request used for this long closes; 1 to 86400
    requests_per_second: 20  # requests started per workspace, per replica (burst twice that); 1 to 10000
    bytes_per_second: 8388608 # answer bytes per workspace, per replica (a socket's, both ways); 1 to 1073741824
    max_message_bytes: 16777216 # one WebSocket message through a page, each way; 1 to 67108864
    socket_lifetime_s: 14400  # a page's WebSocket closes this long after it opened; 1 to 86400
```

**Pages from a workspace** (RFC GW §5.3, P9). With `workspace.expose.enabled`, an agent whose `workspace` grant holds `expose: true` may publish a port its server listens on (`Workspace op=expose`). The page is served at `/v1/workspaces/exposures/<id>/…` to the workspace's own user alone: the bearer in the `Authorization` header (no cookie, no token in the address) of a principal whose tenant and subject are the workspace's. Every other caller, an admin, the legacy token and open mode included, gets the answer an unknown id gets. Every answer carries `Content-Security-Policy: sandbox allow-scripts allow-forms; connect-src 'self'` and `X-Content-Type-Options: nosniff`; `Set-Cookie` is dropped, `Authorization` and `Cookie` never reach the application, and a redirect is rewritten under the prefix. WebSocket is not served yet. Turning the switch off closes every page at its next request. A page's WebSocket authenticates by the bearer as the subprotocol `bearer.<token>` (never a cookie; not read in strict sign-in mode), or by a one-time ticket from `POST /v1/workspaces/exposure-tickets/<id>` presented as `ticket.<t>` (every mode; needs `LOOMCYCLE_SECRET_KEY`), and closes after `idle_timeout_s` without a message, after `socket_lifetime_s`, and within 15 seconds of an `unexpose` or a release.

**Updates from a workspace's servers** (RFC GW P9, `Workspace op=await`). Nothing to configure: each server a workspace starts finds `LOOMCYCLE_UPDATE_URL` in its environment, an address it posts an update to, which the run reads with `await`. It is set by the worker for the workspace's servers only, never read from the runtime's environment. On a container worker it is reachable only inside the session, with a random path and a `Host` check; on a host worker it is a loopback address with a random path, a check and not a boundary. At most 64 pending updates of 64 KiB each per workspace.

**The application link** (RFC HL §2–§5, `workspace.link`). Lets an agent whose `workspace` grant holds `link: true` declare channels on a workspace it opens, the messaging between it and the programs it runs there; see the workspaces guide, "Talking to the programs: workspace channels". Listening to them, and being woken by them, also needs `channel_listen.enabled` (§9q).

```yaml
workspace:
  link:
    enabled: true        # default false: a declaration is refused (link_off)
    max_channels: 8      # channels one workspace may declare, _runtime not counted; default 8, 1 to 32
    max_hold_s: 86400    # a parked interactive run is kept this long while its application runs; default 86400, 0 turns the hold off, at most 2592000
```

`max_hold_s` is counted from the first park after the operator's last turn: while a server the workspace started with `start` is still running and the workspace declares a `from: app` channel that wakes, the run does not end at its idle timeout until the hold runs out. Only an operator's message starts a new window; a turn a channel's wake started parks again on the same one. A run resumed after a restart or a snapshot restore also starts a new window. In a workspace that declares channels, each command, server and kernel the worker starts finds `LOOMCYCLE_LINK_URL` in its environment, the address its application publishes, reads and acks the workspace's channels at (`publish/<channel>`, `read/<channel>?wait_s=&limit=`, `ack/<channel>`, `channels`). It is set by the worker for a linked workspace's processes only, never read from the runtime's environment. The same processes find `loomlink` first on their `PATH`, the four calls as a command (`loomlink publish <channel> '<json>'`, `loomlink read <channel> --wait 30 --ack`, `loomlink ack <channel> <cursor>`, `loomlink channels`). On a host worker the address is a loopback address with a random path and a `Host` check, a check and not a boundary, and the worker writes `loomlink` into its root. On a container worker the address is a relay inside the session (`python3`), on the session's own loopback, with a random path and a `Host` check; the session image carries `loomlink` at `/opt/loomcycle/bin` (`Dockerfile.workspace`), and a container worker whose image lacks it opens no workspace with channels. In a workspace that declares a `from: app` channel named `update`, a post to `LOOMCYCLE_UPDATE_URL` is published on it (with that channel's checks) instead of being queued for `await`; on a container worker a refused post is answered `429`. A post the runtime does not take (the workspace is parked, or the runtime is unreachable or fails for a moment) is queued for `await` as before, and normally not also published (at-least-once: if the runtime's answer is lost after it published the post, the post is also queued). A workspace opened with `channels` is placed only on a worker that reports the link (`no_worker` when none is attached), and `op=channels` on a workspace whose worker lacks it is refused `no_link`.

**Git pushes** (RFC GW §6.2, P11). A git workspace's push moves only that workspace's own branch: never the forge's default branch, never a deletion, never another branch, and never with a push option (a forge that advertises `push-options`, as Gitea and Forgejo do, takes the push with none). A push the core refuses answers `push_refused` with the core's reason. The core reads the push's ref updates before anything reaches the forge, so a refused push sends nothing. `ref_prefixes` bounds what an own branch may be named (a prefix under `refs/heads/` ending in `/`). Listing `refs/tags/` also lets a push create a new tag; an existing tag is never moved. A forced update of the own branch is accepted, because the core cannot tell one from a fast-forward; protect branches at the forge to forbid rewrites. `max_bytes` bounds one push, which the worker holds whole in memory. With `adopt_existing` off (the default), a workspace cannot be opened on a branch that already exists on the forge, so an agent cannot rewrite someone else's branch. [WORKSPACES.md](WORKSPACES.md) "Git workspaces" is the guide.

**Git mirrors** (RFC GW P11). A worker keeps one bare mirror per (tenant, repository), beside its workspaces, which every git workspace of that repository on that worker reads. `mirror_max_mb` caps one mirror: a fetch (an open, `git_fetch` or `git_pull`) that would take it past the cap is refused `mirror_too_large` and leaves it as it was. A mirror no workspace pins is removed `mirror_idle_s` after its last use; on a remote worker the setting is `LOOMCYCLE_WORKSPACE_MIRROR_IDLE_S` in the worker's environment ([WORKERS.md](WORKERS.md)).

**Egress routes** (RFC GW P4). A workspace has no network of its own; it reaches only the routes its agent's `workspace.egress` names, each an upstream URL and optionally a credential the core adds on the way out. A route name is a lowercase letter then up to 62 lowercase letters, digits or `-`. Its `url` is `https`, with no user, query, fragment, percent-encoding, backslash or `.`/`..` segment, written in canonical form (lowercase host, no `:443`, no doubled slash) and ending in `/`. `methods` come from `GET HEAD POST PUT PATCH DELETE OPTIONS`, each once. `credential` is a `"$cred:<name>"` reference, resolved for the run; `auth` needs one, and `header` names the header with `auth: header` (not a hop-by-hop header, `Host`, `Cookie`, `Forwarded`, `X-Forwarded-*`, `Proxy-*` or `Content-Length`). The credential must carry `allowed_urls` covering the route's URL; credentials live in the store, so that is checked when the route is used, not at load. `tenant_hosts` lists bare host names and needs `tenant_routes: true`. The embedded `workspace` preset (`LOOMCYCLE_PRESETS=…,workspace`) declares `pypi`, `pypi-files` and `npm`, read-only and without a credential, and turns nothing else on. An agent naming a route that is no operator route while `tenant_routes` is off is warned about at startup.

**Routes for workspaces opened over the MCP server** (RFC GW D35, P4). `workspace.mcp.egress` lists the operator routes such a workspace may use. Empty (the default), it has none. Each name must be in `workspace.egress.routes`, once, or the load fails. A tenant's routes are not offered there, because a session has no run. `open` may name a subset of the list, never a route off it. The list is applied again at each request. A route's credential resolves for the session's tenant and subject (user scope, then tenant scope), never from an agent scope.

**Tenant routes: `EgressRouteDef`** (RFC GW P4). With `tenant_routes: true` a tenant operator writes routes of its own tenant with the `EgressRouteDef` family: `POST /v1/_egressroutedef`, the gRPC `EgressRouteDef` RPC, the MCP tool `egressroutedef`, `egressRouteDef()` in `@loomcycle/client` and `egress_route_def()` in the Python client. Ops `create` (`name`, `url`, `methods`, `credential`, `auth`, `header`, the same fields and checks as a yaml route), `get`, `list` and `delete`; flat like `VolumeDef`, no versions, and a name the tenant holds is replaced by `delete` then `create`. `get` and `list` mark a route with a method other than `GET`, `HEAD` or `OPTIONS` `writes: true`. It needs `substrate:tenant` (a member token and every agent are refused: it is not an in-run tool, so no model can write its own way out) and access-control action `author`/`retire`/`read` on `def:egressroute/<name>`. `create` is refused while `tenant_routes` is off, for a URL with a port other than 443 (`tenant_hosts` names hosts, not ports; an explicit `:443` is stored without it), for a host not on `tenant_hosts` when that list is set, for the name of an operator route, and for a credential that is not the tenant's own credential of that name restricted (`allowed_urls`) to URLs covering the route's URL; that check reads the credential's metadata, never its value, and the proxy checks the credential the run resolves again at use. Snapshots do not carry tenant routes yet.

Policy and tuning, so yaml only; unknown keys are refused. `remote` needs `worker_endpoint.listen` and opens the endpoint whatever `conversion.mode` is, so the "nothing listens" warning for an unused endpoint is not given then. An agent granted `workspace:` while `workspace.mode` is off is warned about at startup: every `Workspace` call would be refused.

`disk_quota_mb` is sent to the worker when a workspace is opened, and the worker keeps it with the workspace (a workspace opened by an older runtime has the default). The worker counts a workspace's bytes by walking it the first time it is written in a session, bounded in time (past the bound the count is an estimate, and its refusals say so), and keeps the count as files are written. A write that would pass the quota (a `Workspace` `write` counts its content's size, an `edit` what it adds) is refused with `workspace_over_quota` before a byte is written. What a command writes is not stopped while it runs: after every command the worker measures the workspace again, and one found over its quota is marked full, so further writes (the `Workspace` tool's `write` and `edit`, and the `File` tool's files, folder commits and copies and `mkdir`) and the next command are refused with `workspace_over_quota`, while reading, listing and removing still work; the mark clears when a measurement finds the workspace under its quota again. The `container` engine (RFC GW P3) can put a hard file-system limit under it. `copy.max_files` and `copy.max_bytes` bound one folder copy (1 to 1000000 files, 1 byte to 16 TiB); a copy over either is refused before anything is written, naming the bound. `checkout.max_documents` and `checkout.max_bytes` bound one `File op=checkout` of Documents into a workspace (RFC GW P7): what passes either is not written and is listed in the answer's `left_out`, naming the bound. `checkpoint.max_per_workspace` bounds the checkpoints of one workspace (RFC GW P6; `Workspace op=checkpoint`); a checkpoint also counts its full size against its workspace's `disk_quota_mb`, beside the workspace's files, whatever mechanism the worker records it with. `template.max_mb` and `template.max_per_tenant` bound workspace templates (RFC GW P6; `Workspace op=save_template`): one archive, kept under `<LOOMCYCLE_DATA_DIR>/workspace-templates/`, and how many a tenant holds; `template.max_per_user` bounds one user's user templates, so one member cannot fill the tenant's bound (default 5, or `max_per_tenant` when that is lower). `personal_workers` (RFC GW §4.5, D29) lets a user's own machine attach as a worker that serves only that user's runs; it is for a local deployment only, so a configuration that sets it is refused unless `workspace.mode` is `remote` or `local+remote` and `worker_endpoint.listen` is a loopback address (127.0.0.1, ::1 or localhost, D32). The personal worker itself and its token arrive in later P13 changes; until then the switch only holds the deployment to that rule.

`local` starts one workspace worker as the runtime's own child (`loomcycle worker --role workspace`), on a Unix socket in a private 0700 directory, with a random token made at each boot that the runtime accepts on that socket only (never on `worker_endpoint`). It needs no endpoint and no minted token. It serves one tenant, `workspace.local.tenant`; unset, the tenant a run on this install carries when its request names none: the empty tenant in open mode (no legacy token, no config principals; only the local worker ever serves the empty tenant, a network worker never does), `default` under the legacy `LOOMCYCLE_AUTH_TOKEN`, and the config principals' tenant when they share one. Tokens minted into the store are not seen at boot, so write it when runs carry a minted token's tenant. It keeps its workspaces in `workspace.local.root` (default `<LOOMCYCLE_DATA_DIR>/workspaces`), so the next start reconciles what a crash left. The child is restarted with backoff, exits when the runtime does, and takes `LOOMCYCLE_WORKSPACE_CAPACITY`, `LOOMCYCLE_WORKSPACE_IDLE_STREAMS`, `LOOMCYCLE_WORKSPACE_COMMANDS`, `LOOMCYCLE_WORKSPACE_HOST_EGRESS` and `LOOMCYCLE_WORKSPACE_TOOLCHAINS` from the runtime's environment when they are set, and no other variable of it; its conversion child (RFC GW D34) gets `workspace.convert.memory_limit_mb` and this runtime's own conversion helper settings, so a workspace's file converts with the helpers an inbox file does. **It runs every command as the runtime's own user**: a command sees only `PATH`, but can read the runtime's data directory, its config and secrets files and (on Linux, through `/proc`) its environment with the provider keys. The boot log warns of it once. `local+remote` runs the local worker and opens `worker_endpoint` for workers of their own. A `local:` block with a mode that starts no local worker is refused. [WORKSPACES.md](WORKSPACES.md) is the guide.

A workspace worker does not use the conversion worker's shared secret. It presents an operator token whose only scope is `workers:attach` (mint one with `OperatorTokenDef`); the runtime refuses the legacy `LOOMCYCLE_AUTH_TOKEN`, any `substrate:admin` token, a token with other scopes and a person's sign-in credential. A token bound to a tenant serves that tenant only; a token an admin minted with `worker_shared: true` serves every tenant, and must run an isolating engine: a shared worker on the `host` engine is refused at attach (PermissionDenied: "a shared worker must use an isolating engine; the host engine can serve one tenant only"), and the worker exits, since on the host engine every tenant's commands would reach every other tenant's workspaces on its disk. A worker is known by what its token grants and the name it gives itself (`tenant:<tenant>/<name>`, or `shared/<name>`), so a worker restarted on a rotated token keeps its workspaces, and a second worker of the same grant and name is refused while the first is attached. The runtime decides the token again every 60 seconds while the worker stays attached: a token that no longer verifies, or that now serves other tenants, detaches its worker, and an op it is running fails with `worker_revoked`. A token the runtime cannot verify (unknown, revoked, or a store it could not read) is never final: the worker retries with backoff and is served only once the token verifies again. A token that verifies but may not attach a worker is refused for good, and the worker exits.

The workspace worker reads these variables, beside `LOOMCYCLE_WORKER_DISPATCHER`, `LOOMCYCLE_WORKER_TOKEN` (here the `workers:attach` token) and the `LOOMCYCLE_WORKER_TLS_*` and `LOOMCYCLE_WORKER_INSECURE` settings above:

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_WORKSPACE_ROOT` | — (required) | The directory the worker makes its workspaces in, one directory per workspace, named by its id. Made with mode 0700 when missing. |
| `LOOMCYCLE_WORKSPACE_ENGINE` | `host` | How commands run. `host`: as the worker's own user, with no isolation, so only on a trusted machine. `container`: in a container per workspace with no network, a read-only root, no capabilities and the workspace at `/workspace` (RFC GW P3); a shared worker must use it. [WORKERS.md](WORKERS.md#the-container-engine) has what it confines. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_IMAGE` | — | The session image; required with the `container` engine. The published one is `denngubsky/loomcycle-workspace:<version>` (each minor release after v1.165.0; [WORKERS.md](WORKERS.md#the-workspace-session-image) lists what it carries). |
| `LOOMCYCLE_WORKSPACE_CONTAINER_RUNTIME` | the daemon's | The OCI runtime of a session (`runc`, `runsc`, a Kata runtime). |
| `LOOMCYCLE_WORKSPACE_CONTAINER_CLI` | `docker` | The container command (`docker` or `podman`). |
| `LOOMCYCLE_WORKSPACE_CONTAINER_MEMORY_MB` | 2048 | A session's memory, 64–1048576 MiB, with no swap beyond it. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_CPUS` | 2 | A session's CPUs, 0.01–1024. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_PIDS` | 512 | A session's processes, at least 16. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_TMP_MB` | 256 | A session's `/tmp`, a tmpfs counted in its memory. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_HOST_ROOT` | the root | `LOOMCYCLE_WORKSPACE_ROOT` as the container daemon sees it, for a worker that runs in a container itself. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_DIR` | unset | A short absolute directory for the worker's per-workspace egress sockets; set, each session gets a network of its own whose only other member is a gateway answering as `egress` (RFC GW P4). Unset, sessions have no network. Linux daemons only. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_HOST_DIR` | the directory | The egress directory as the container daemon sees it. |
| `LOOMCYCLE_WORKSPACE_CONTAINER_EGRESS_IMAGE` | the session image | The egress gateway's image (needs `python3`). |
| `LOOMCYCLE_WORKSPACE_CAPACITY` | 8 | The workspaces this worker holds at most, 1–10000. An open past it is refused, and the runtime places the workspace on another worker. |
| `LOOMCYCLE_WORKSPACE_IDLE_STREAMS` | 16 | The idle op streams the worker keeps open for the runtime, 1–32. The runtime asks for more when it runs low. |
| `LOOMCYCLE_WORKSPACE_CONVERT_MEMORY_LIMIT_MB` | 1024 | The memory limit (GOMEMLIMIT, MiB, 64–1048576) of the conversion child the worker starts to convert its workspaces' files (RFC GW D34). The runtime's local worker gets `workspace.convert.memory_limit_mb`. The child is this binary run as a conversion worker, with the `LOOMCYCLE_WORKER_*_COMMAND` helper settings and `LOOMCYCLE_HELPER_WRAPPER` of the worker's environment (the local worker gets the runtime's own helper settings); [WORKERS.md](WORKERS.md) has what it converts. |
| `LOOMCYCLE_WORKSPACE_HOST_EGRESS` | unset | `1` gives each workspace of a host-engine worker a loopback port through which its commands reach the egress routes the workspace holds (RFC GW P4): `LOOMCYCLE_EGRESS=http://127.0.0.1:<port>/<secret>/`, with pip and npm pointed at it, as a container session's are at `http://egress/`. The port answers only a request whose `Host` is its own `127.0.0.1:<port>` and whose path starts with the secret, a random value made each time the port opens and given to the workspace's commands only in their environment; anything else gets a bare 403. That keeps out a web page reaching the port through DNS rebinding and other users' processes. **It is not a boundary:** the host engine's commands have the host's own network anyway, and every process of the worker's own user can read a command's environment, the other workspaces on that worker included, and so send requests as the workspace, through its routes, including one that sends a credential. Turn it on only on a machine where the agents are trusted. Ignored by a container worker. A local worker (`workspace.mode: local`) takes it from the runtime's environment. |
| `LOOMCYCLE_WORKSPACE_TOOLCHAINS` | `python,node` | Comma-separated toolchains the worker probes for and, when found, reports to the core, so a workspace asking for them is placed on it (RFC HH). Each entry is a catalog name (`python`, `node`, `go`, `c`, `cpp`, `cmake`, `make`, `rust`, `java`, `dotnet`, `ruby`, `php`) or `name=binary[\|binary…]`, e.g. `python,node,go,cpp,cmake`. Names and binaries are `a-z 0-9 . + _ -` starting with a letter, at most 32 entries; a malformed entry stops the worker at start. A declared toolchain the probe does not find is not reported, and the worker logs a warning naming it. A local worker (`workspace.mode: local`) takes it from the runtime's environment. [WORKSPACES.md](WORKSPACES.md#toolchains) is the guide. |
| `LOOMCYCLE_WORKSPACE_COMMANDS` | — (any) | Comma-separated program names a workspace command may start with, e.g. `python3,node,npm`. Set, a command must be one simple command whose first word is listed: shell control characters (`; & \| < > $ ( )`, backquote, newline) are refused, so `python3 x; rm -rf ~` does not run `rm`. It names programs, not what they do: a listed interpreter runs any code it is given. **Not a sandbox** — the host engine runs every command as the worker's user with no isolation; this only narrows which programs are started. |

The docker filter (`loomcycle worker --role docker-filter --id <the workspace worker's --id>`, RFC HJ) holds the Docker daemon's socket for a workspace worker on the `container` engine, whose `DOCKER_HOST` then points at it. It reads `LOOMCYCLE_WORKSPACE_ROOT` and the `LOOMCYCLE_WORKSPACE_CONTAINER_*` variables above with the worker's own values, and its bind roots (the root or `_HOST_ROOT`, and the egress directory) must be mounted into it read-only at the same path. It speaks plain HTTP with no authentication: give it a network only it and the worker share. Its own variables:

| Variable | Default | Meaning |
|---|---|---|
| `LOOMCYCLE_DOCKER_FILTER_LISTEN` | `:2375` | Where the filter listens: `host:port`, or `unix:///path` for a socket made 0600. |
| `LOOMCYCLE_DOCKER_FILTER_DAEMON_SOCKET` | `/var/run/docker.sock` | The daemon's socket, which only the filter holds. |
| `LOOMCYCLE_DOCKER_FILTER_SESSION_USER` | `65532:65532` | The uid:gid the worker runs its sessions as (its own; the default is the `loomcycle-ws-worker` image's user). A create naming another user is refused. |

`/metrics` adds `loomcycle_workspace_workers`, `loomcycle_workspace_ops_total{op,outcome}` (outcome `ok`, `cancelled` or an error class such as `worker_lost`), `loomcycle_workspace_worker_deaths_total` and `loomcycle_workspace_streams_refused_total{stream,reason}`. The last counts worker streams refused at a bound: an idle `op` stream past those the worker declared and the core asked for, plus 8 (`over_limit`); an `egress` request past the worker's bound of 16 for each workspace it may hold, within 64 and 512 (`over_limit`); an `attach` past 20 at once, then one a second, per worker token (`paced`); more than 256 `attach`, `op`, `egress` and `link` streams of one worker token that sent no first frame (`pending`), each for at most 10 seconds (`no_first_frame`, ended with `DeadlineExceeded`). A stream refused at a bound ends with `ResourceExhausted`, and a worker retries it after its backoff. A rising count is a misbehaving worker, or a leaked worker token.

#### A local worker on a shared install (`workspace.local_shared`)

A local worker (`workspace.mode: local` or `local+remote`) runs every principal's commands as the runtime's own user, so on an install where more than one principal can sign in it hands each of them the runtime's keys, config and store. Config load refuses it there, naming the reason, and the boot checks again after opening the store:

- a sign-in gate is configured (any number of users sign in through it), or
- there is more than one credential: the legacy `LOOMCYCLE_AUTH_TOKEN`, each config principal whose token is set, and the live operator tokens in the store, which only the boot can count.

`workspace.local_shared: true` accepts it: every principal then shares the runtime user's reach, and `loomcycle doctor` says so and names the reason. `local_shared` with a mode that starts no local worker is refused. On a shared install run commands on `container`-engine workers instead (`mode: remote`). A token mint at run time that would make a second principal is refused too, on every mint path (`409 workspace_local_shared` on `POST /v1/_users/{subject}/tokens`), with the same reason.

```yaml
workspace:
  mode: local
  local_shared: true       # accept a local worker where more than one principal can sign in
```

#### Pages a client keeps and frames (RFC HI)

Two `workspace.expose` keys bound what a page's agent and its user's client may ask for:

```yaml
workspace:
  expose:
    max_idle_timeout_s: 900  # the longest idle timeout an agent may ask for one page; default idle_timeout_s; idle_timeout_s to 86400
    max_lease_s: 28800       # the longest lease a client may take on a page; 0 turns leases off; 0 to 86400
```

- **`max_idle_timeout_s`.** An agent may give one page its own idle timeout, `Workspace op=expose {idle_timeout_s}`, from 60 seconds up to this bound; outside it, `expose` is refused `invalid_argument` naming the bound. It defaults to `idle_timeout_s`, so nothing changes until the operator raises it, and a value below `idle_timeout_s` or above 86400 is refused at load.
- **`max_lease_s`.** The user's client may lease a page, `POST /v1/workspaces/exposure-leases/<id>` `{ttl_s}` (and `DELETE` to end it), for at most this many seconds per renewal. While the lease is live the page does not close idle and the parked interactive run that owns it does not end at `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT`, so a lease can hold a run past that timeout by up to `max_lease_s` per renewal. Unset means 28800 (8 hours); an explicit `0` turns leases off (every lease is `403 leases_off`); above 86400 is refused at load.
- **Frames.** `POST /v1/workspaces/exposure-frames/<id>` mints a path, `/v1/workspaces/exposures/<id>/~f/<cap>/`, that serves the page in an `<iframe>` with no header: the one exception to the route's "no token in the address" rule. It needs `LOOMCYCLE_SECRET_KEY`. The capability is valid for 10 minutes on its own, then only while a lease is live, never past its mint plus `max_lease_s`; with leases off, a frame lasts 10 minutes. Answers on a frame path carry `Access-Control-Allow-Origin: *` (never `Allow-Credentials`) and the route answers CORS preflights there itself; the header form sends no CORS header. Every answer of the route carries `Referrer-Policy: no-referrer`.
- **State.** `GET /v1/workspaces/exposures/<id>` and `GET /v1/workspaces/exposures` tell the page's own user whether a page is open, and why it closed; a closed page's row is kept 24 hours, then purged.

The workspace guide's "Showing a page to the user" has the full behaviour.

#### FluidUI surfaces (`workspace.surface`, RFC HM)

A surface is a page an agent shows its user, drawn by the runtime from a UI tree the agent sends with the `Surface` tool and changes while the person uses it. The core serves the whole page from the binary and keeps the tree on the page's exposure row; the person's events reach the run on the workspace's `events` and `input` channels.

```yaml
workspace:
  surface:
    enabled: true          # default false: Surface is refused surface_off
    max_tree_bytes: 262144 # a surface's stored tree; default 262144 (256 KiB); 0 for the default, or 1024 to 1048576
    max_nodes: 2000        # nodes of a surface's tree; default 2000; 0 for the default, or 1 to 10000
    max_data_bytes: 65536  # a surface's stored data model (RFC HR); default 65536 (64 KiB); 0 for the default, or 1024 to 1048576
    max_feeds: 8           # feeds one surface may declare (RFC HR P2); default 8; 0 for the default, or 1 to 64
    feed_min_interval_s: 10 # a route or MCP feed's shortest polling interval (RFC HR P3); default 10; 0 for the default, or 2 to 86400
    max_feed_calls: 16     # route requests and MCP calls in flight per replica (RFC HR P4); default 16; 0 for the default, or 1 to 256
    map_tiles:             # optional: the tile source of surfaces' maps (RFC HR P7); absent, no tile is served
      route: osm           # an operator route of workspace.egress.routes (never a tenant's)
      path: "{z}/{x}/{y}.png" # the tile's path under the route, {z} {x} {y} each once; the default
      attribution: "© OpenStreetMap contributors" # required, one line of at most 200 characters
      max_zoom: 19         # the deepest zoom served; default 19; 0 for the default, or 1 to 22
      cache_ttl_s: 86400   # how long a tile is kept, by the core and the page (at most a day there); default 86400; at most 2592000
      cache_max_bytes: 67108864 # tiles kept per replica; default 64 MiB; 0 for the default, or 1048576 to 4294967296
    snapshot:              # Surface op=snapshot (RFC IE)
      enabled: true        # default false: op=snapshot is refused snapshot_off
      max_height_px: 4000  # full_height's whole page, in CSS pixels; default 4000; 0 for the default, or 200 to 16000
      max_per_minute: 12   # one run's snapshots a minute; default 12; 0 for the default, or 1 to 600
    sharing:               # several people in one surface (RFC IH)
      enabled: true        # default false: no surface has members, op=share is refused sharing_off
      max_members: 32      # member entries a surface holds; default 32; 0 for the default, or 1 to 1000
      max_member_ttl_s: 604800 # an entry's expires_at at most this far ahead; default 604800 (7 days); at most 7776000
      max_events_per_member_per_minute: 30 # each person's posts to a shared surface; default 30; at most 6000
      max_wakes_per_member_per_minute: 6   # each person's waking events; default 6; at most 6000
      max_connections_per_member: 4 # requests one member's pages hold open at once (a stream is one), per replica; default 4; at most 1024
      allow_with_feeds: false # may a surface with feeds be shared (its feeds run with the owner's credentials); default false
    persist:               # a surface that outlives its run (RFC IH §6.13)
      enabled: true        # default false: every surface closes with its run; turning it off closes every parked one at the next sweep
      max_per_user: 4      # persistent surfaces a user keeps, live or parked; default 4; 0 for the default, or 1 to 1000; a soft bound under concurrency
      idle_close_s: 604800 # a persistent surface nobody used this long closes (expired); default 604800 (7 days); at most 7776000 (90 days)
      max_asset_mb: 16     # pictures and component scripts a park copies into the core, together; default 16; at most 256
      max_starts_per_hour: 6 # runs a parked surface's members' events may start (on_event start), per surface, across every replica; refused starts count; default 6; at most 60
    media:                 # pictures, video and audio pinned from the store (RFC IR)
      enabled: true        # default false: a tree's store sources are refused
      video: false         # default false: video and audio sources are refused, pictures only
      max_picture_mb: 8    # one picture; default 8; at most 64
      max_video_mb: 100    # one video; default 100; at most 2048
      max_audio_mb: 32     # one audio file; default 32; at most 512
      max_tenant_mb: 2048  # the tenant's surface media store, every surface's pinned files together; default 2048; at most 1048576
      max_snapshot_mb: 128 # the pinned pictures a runtime snapshot carries for its parked surfaces, all together; default 128; at most 192 (and 3/8 of the capture's max_bytes)
```

- **What else it needs.** A surface is an exposed page with declared channels, so `workspace.expose.enabled` and `workspace.link.enabled` must be on too (else `Surface op=open` is refused `expose_off` or `link_off`), and a workspace worker that reports the label `link`. For the person's events to arrive as turns and to wake a parked interactive run, `channel_listen.enabled` (§9q); without it the agent reads them with `Channel op=await` or `subscribe`.
- **The agent grant.** `workspace: {surface: true}` beside `link: true` and `expose: true` (and `open: true` for the workspace), with `Surface` in `tools`. `surface` defaults to false; a sub-agent holds it only when both it and its parent do; it is authority, not content (not part of `content_sha256`), and not per-run overridable.
- **The bounds.** `max_tree_bytes` and `max_nodes` bound the tree as stored, after every `render` and `patch`; a command that would pass either is refused `invalid_tree`. One command is at most 64 KiB and a patch at most 500 operations, whatever these say. An out-of-range value fails config load. `max_data_bytes` bounds the data model nodes bind to with `from` (RFC HR), as stored after every `Surface op=data` and an `open` or `render` with `data`; a write that would pass it is refused whole, `too_large`.
- **Feeds (RFC HR P2).** A surface may declare up to `max_feeds` feeds (`Surface op=feeds`, or `feeds` on `open`), each filling part of its data model from a channel's messages; one past the cap is refused `too_many_feeds`. They run whenever surfaces are on: one replica runs a surface's feeds under a lease on its exposure row, so a multi-replica deployment needs nothing more. A feed reads only a channel the agent's own `Channel` grant could peek.
- **Route feeds (RFC HR P3).** A feed may instead poll a route the workspace was opened with, every `every_s` seconds, and pick from its JSON answer. `feed_min_interval_s` is the shortest `every_s` an agent may ask for; a shorter one is refused `invalid_feed`. Each request goes through the workspace's egress gate and counts against the route's rate and byte limits (`workspace.egress`), and a feed polls only while its page is open in a browser.
- **MCP feeds (RFC HR P4).** A feed may instead call a tool of an MCP server the run uses, every `every_s` seconds, and pick from its result. It calls only a tool the agent definition lists in `workspace.feed_tools` (below), never one its server marks `destructiveHint: true`, with stored credentials only (`$cred:`, `$oauth:`), never the run's own bearer or per-run credentials. One call at a time per server for a surface.
- **Snapshots (RFC IE).** `Surface op=snapshot` draws a surface in the workspace's browser session and returns its picture. Besides `snapshot.enabled`, it needs a `container`-engine worker whose session image is the browser image (`Dockerfile.workspace --target browser`), which carries the snapshot driver; the worker reports the label `surface-snapshot`. The browser reaches no address: the driver answers the page's every request from what the core sent. `max_per_minute` is counted per run on each replica.
- **`max_feed_calls`** caps the route requests and MCP calls one replica has in flight for feeds, together. A call over the cap waits for a place; raise it for many watched pages on one replica, lower it to spare upstreams.
- **Map tiles (RFC HR P7).** A `map` node draws its markers over tiles the core serves from the page's own origin, so the page keeps `img-src 'self'` and the tile provider sees only the core's address. `map_tiles.route` must be one of your own `workspace.egress.routes` (config load refuses anything else), and the core fetches each tile through it with `path` filled in, for any surface whose tree holds a map: the workspace need not hold the route, and a tenant's route of that name is never used. Each tile counts against the surface's workspace's rate and byte limits for the route (`workspace.egress.limits`), and at most 8 tile requests are in flight per replica. A tile must be PNG, JPEG or WebP of at most 1 MiB. No provider is bundled: choose one whose terms allow your use, and give its `attribution`, which the map shows. Absent, maps draw their markers on a plain ground.
- **The agent's `workspace.feed_tools`.** A list of at most 64 MCP tool names, each exactly `mcp__<server>__<tool>` (no `*` or `?`), that the agent's surfaces may poll as MCP feeds. It grants nothing alone: each tool must also be in the agent's `tools`. Authority, not content (not part of `content_sha256`), not per-run overridable; a sub-agent keeps only the tools both it and its parent list, and an `AgentDef` author may list only feed tools it holds.
- **Channels and limits.** A surface declares three channels on its workspace (`events`, `input`, `state`), counted toward `workspace.link.max_channels`, and its page is one of `workspace.expose.max_per_workspace`. Its page closes idle as any page does (`workspace.expose.idle_timeout_s` and `max_idle_timeout_s`, and leases by `max_lease_s`). The person's events are bounded by each channel's `max_per_minute` and `channel_listen.max_wakes_per_minute`.

- **Sharing (RFC IH).** With `sharing.enabled`, a surface's owner may add members: users and groups of the surface's own tenant, each a viewer or a participant, who open the page with their own credentials. The owning agent shares with `Surface op=share` when its definition grants `workspace: {surface_share: true}` (beside `surface: true`; authority, not content, not per-run overridable; a sub-agent holds it only when both it and its parent do, and an `AgentDef` author may grant it only when it holds it); the owner person shares over `PUT /v1/workspaces/exposure-members/{id}`; a tenant operator lists and removes. Every wake a member causes is a turn of the owner's run, charged to the owner's budget. `max_members` defaults to the same 32 as `workspace.expose.max_connections`, which every open member page counts against: raise both together. One member holds at most `max_connections_per_member` of those connections (default 4), and the members together leave the owner one member's worth (at most half of `max_connections`, at least one, so at `max_connections: 1` the one connection is the owner's); a member's requests are also held to a quarter of `workspace.expose.requests_per_second`, and the members together leave the owner a quarter of the workspace's burst, at least one request. On the link, the members together take at most three quarters (rounded down, at least one) of a channel's `max_per_minute` and of `channel_listen.max_wakes_per_minute`, each counted in that bound's own window: owner and members together never pass either. An open member stream ends within 5 seconds of a revoke. A surface with feeds is shared only when the share passes `with_feeds` and `allow_with_feeds` is on. The access-control type `surface` (`view`, `act`, selector the opening agent's name) narrows who may be a member: the member baseline allows it, the isolated baseline does not. A node may be shown to some people only (`visible_to`), a gesture held to the revision the person saw (`exclusive`) or to the first person (`claim`); a member's theme pick and their close of a dialog several people see are their own page's; waking events of a workspace's `events` channel come up to 20 a turn. The owning agent reads who has the page open (`Surface op=state with_members`: `present`, `last_seen`, `people`, recorded in the store, one row per open page refreshed at most every 15 s and one per person for `last_seen`, kept a day, for a surface with members while sharing is on) and, with `presence_events: true` on `op=open` or `op=share`, is told on `input` with no wake when a member comes (their first page opens) or goes (their last one closes). An agent whose definition grants `workspace: {surface_join: true}` acts on a surface another run opened, as an agent member (`_agent:<run>`, never a person): one its user is a member of, at no more than its user's current role, or one whose owning agent added its run (`{kind: run}`); it reads with `Surface op=state {surface}`, waits with `op=await` (on a change in what it sees, at most 4 waits at once a run) and acts with `op=act`, within its user's own bounds. `surface_join` needs no other workspace grant (it is the one key that grants something without `ops` or `open`), is authority, not content, not per-run overridable; a sub-agent holds it only when both it and its parent do, and an `AgentDef` author may grant it only when it holds it. The owning run's `Surface op=snapshot` takes `as: {role}` or `as: {member}` to draw what that person sees. A host app reaches the member routes through `@loomcycle/client` (`setExposureMembers`, `listExposures({ shared: true })`, …) and shows a member's page with `@loomcycle/fluid-host`'s `SurfaceFrame`, a viewer's page drawing its controls off. See [FLUIDUI.md](FLUIDUI.md#several-people-in-one-surface-rfc-ih-p1-p2-p3).
- **Persistence (RFC IH §6.13).** With `persist.enabled`, a surface on a durable workspace (`workspace.durable`) may outlive its run: `Surface op=open {persist: true}` or `op=persist`, when the agent's definition grants `workspace: {surface_persist: true}` beside `surface: true` and `durable: true` (authority, not content, not per-run overridable; a sub-agent holds it only when both it and its parent do, and an `AgentDef` author may grant it only when it holds it). At the run's end it parks: served to its owner and members as last drawn, its pictures and scripts copied into the core (up to `max_asset_mb`), its feeds stopped, events queued for the next run (at most 256, kept `idle_close_s`). Both `max_per_user` and the 256-event queue are soft bounds: requests that race may each pass the count, so either can be passed by a few for a moment. A later run of the same user and agent opens the durable workspace and adopts it (`Surface op=adopt`). It closes when the run holding it, its owner or a tenant operator closes it (`DELETE /v1/workspaces/exposures/{id}`), when its workspace is discarded or its owner erased, deleted or disabled, after `idle_close_s` unused, and when persistence is turned off. With `on_event: start`, a participant's or the owner's waking event on a parked surface also starts one run of the surface's own agent, as the owner and charged to the owner, one at a time and at most `max_starts_per_hour` an hour. See [FLUIDUI.md](FLUIDUI.md#a-surface-that-outlives-its-run-rfc-ih-p4a-p4b).
- **Pinned media (RFC IR).** With `media.enabled`, a surface's tree may name a picture in a document, a volume or the run's inbox. The runtime reads it with the run's authority, checks it by its signature (PNG, APNG, JPEG, GIF, WebP or AVIF; never SVG), its size, its canvas (at most 16384 pixels a side and 100 megapixels) and its frames (at most 2000), strips its Exif and XMP, keeps it once per tenant by its SHA-256, up to `max_tenant_mb`, and writes the hash into the stored tree. The page loads it from `./_fluid/media/<sha>`, which serves only a hash that the tree, as shown to that person, names. A picture no surface names is removed a day after the last one stops (the idle sweep). An erasure removes at once the pictures that only the erased person's surfaces showed. A runtime snapshot carries a parked surface's pictures, up to `max_snapshot_mb` in all; past that, or on a host with media off, they restore drawing missing. The page draws a picture with the layout props `fit`, `aspect`, `width`, `shape`, `caption` and `poster`; see [FLUIDUI.md](FLUIDUI.md#pictures). With `media.video` on as well, a tree may also show `video` and `audio` nodes: MP4, WebM, MP3, Ogg Opus and WAV, each up to `max_video_mb` or `max_audio_mb` and a day long, stripped of its tags, served with byte ranges and counted in `max_tenant_mb`. A runtime snapshot carries no clip: a restored surface shows one only where the tenant still holds it. See [FLUIDUI.md](FLUIDUI.md#video-and-sound).
- **Tenant fonts (RFC HM Amendment 5).** A tenant operator uploads the tenant's own WOFF2 fonts with `FontDef` (`POST /v1/_fontdef`, the gRPC `FontDef` RPC, the MCP tool `fontdef`, the Web UI's Design systems page). There is nothing to configure and no agent grant: no agent writes a font. The bounds are fixed: 1 MiB a face, 8 faces a font, 32 MiB of font files a tenant. Any agent of the tenant names a stored font in a design as `font:<name>`; the surface serves its faces on its own path under `workspace.surface.enabled`, with nothing more to set. See [FLUIDUI.md](FLUIDUI.md#a-tenants-own-fonts).

Policy and tuning, so yaml only; unknown keys are refused. With `enabled` off every `Surface` call is refused `surface_off`. The FluidUI guide ([FLUIDUI.md](FLUIDUI.md)) is the full reference.

#### Workspace programs calling loomcycle (`workspace.app`, RFC IO)

A program running in a workspace can call loomcycle as the run that owns the workspace (RFC IO): the Document, Path, Memory (with SQL Memory), File and a few more tools, and model calls, through an address the worker puts in its environment as `LOOMCYCLE_API_URL`. The runtime never reads that variable; the worker sets it for a process only when the owning run's agent holds an app grant and the operator has turned the feature on. The workspaces guide's "A workspace program calls loomcycle" has the calls, the refusals and the client libraries.

```yaml
workspace:
  app:
    enabled: true                         # default false: no workspace gets the app address
    allow_host_engine: false              # also on host-engine workers; single-person installs only (default false)
    allow_shared: false                   # let a grant's shared: true take effect (default false); read at every call
    max_model_tokens_per_binding: 5000000 # the most a grant's model_budget.tokens may be; 0 for the default 5,000,000, at most 1,000,000,000
```

- **`enabled`.** Turning it on takes a restart: the runtime wires the app address only at boot, so a reload that turns it on while it was off at the start changes nothing. Off, no workspace process gets the address; turning it off at a reload applies at each binding's next call (`binding_ended`), and turning it back on does not revive one. `allow_host_engine` and `allow_shared` without it are refused at load. An agent granted `workspace.app` while it is off draws a load warning.
- **`allow_host_engine`.** On the `host` engine every program of the worker's user can read a session's environment and reach its loopback port, so the address there is a bearer any program on the machine can use while the run lives. It is for an install where one person can sign in: config load refuses it beside more than one sign-in principal (the legacy `LOOMCYCLE_AUTH_TOKEN`, config `principals:`), the boot counts the live operator tokens the store holds too, and a token mint that would add a second person is refused while it is on. It takes effect only when it was on at boot and is on in the config in force: a reload can turn it off but not on (a reload that sets it warns that it waits for a restart).
- **`allow_shared`.** A program is refused (`app_surface_shared`) while a FluidUI surface on its workspace is shared with other people (RFC IH), because their gestures would drive a program that acts with the run's authority. An agent's grant may set `shared: true` to accept that; it takes effect only while this switch is on.
- **`max_model_tokens_per_binding`.** A grant's `model_budget.tokens` above it is refused when the agent is loaded or written (`app_budget_above_ceiling`).

**The agent grant, `workspace.app`.** Beside the rest of the agent's `workspace` grant:

```yaml
agents:
  report-builder:
    tools: [Workspace, Document, Path, Memory, File, Decision]
    memory_scopes: [user, tenant]
    sql_scopes: [user]
    workspace:
      ops: [read, write, exec]
      open: true
      app:
        tools:                   # each tool the agent holds, with the exact names a program may call
          Document: [get_document, search, create_document, update_chunk]
          Memory: [get, sql_query, sql_exec]
          Decision: [call]       # Read, Grep, Glob, Calc, Recall and Decision have no ops: call
          Llm: [chat]            # a chat completion on the run's own model; no tool to hold
        scopes: [user]           # each in both memory_scopes and sql_scopes
        rate_per_s: 10           # 0 for the default 20; 1 to 100
        model_budget:            # required when a name calls a model
          tokens: 2000000        # 1 to workspace.app.max_model_tokens_per_binding
          usd: 2.00              # optional; 0 is no cost bound
        shared: false            # needs workspace.app.allow_shared too
```

- **Names.** Exact only: a pattern is refused (`app_op_wildcard`), and so is a name the tables do not hold (`app_op_unknown`), one no program may call (`app_op_forbidden`) and one not offered (`app_tool_unsupported`). Each name is a read, a write that only adds, a name that removes or overwrites (named one by one, with qualified names such as `keep:overwrite`, `import:reimport`, `create_document:path` and `define` for SQL DDL), or a model call (Decision `call`, File `extract:ocr` and `transcribe`, Document `classify`, Memory `add:infer`, `Llm` `chat`). At most 32 tools and 128 names a tool; a tool with no names, or a name listed twice, is refused. The tools guide lists them.
- **Held to the agent.** Each tool must be one the agent holds (`app_tool_not_granted`); each scope must be in both its `memory_scopes` and `sql_scopes` as they resolve (`app_scope_not_granted`); Recall needs `agent`, `user` and `tenant`. A grant naming a model call without `model_budget` is refused (`app_budget_required`).
- **Authority, not content.** Not part of `content_sha256`, not per-run overridable. A sub-agent holds only the tools, names and scopes both it and its parent list, the lower rate and budget, and `shared` only when both set it. An `AgentDef` author may grant only within its own app grant.
- **What a binding spends.** The budget is per binding: one workspace held by one run, from the program's first call to the run's end, the workspace's release or park, or a change of the grant. A new binding starts again. The tenant's and user's token limits (`/v1/_limits`, RFC AW) still apply to every model call a program makes, and the run gets a `limit` event, scope `app_binding`, at 80% of the budget.

## 9o. Teams in the configuration (`teams:`)

A team (a `TeamDef`: a graph of states, each handled by an agent, a parallel
group, a consolidator or a starter) can be written in the yaml under a top-level
`teams:` map, as well as made over the API. A team in the configuration
is reviewed with the rest of the config, travels in a bundle, and exists the
moment the server starts (RFC GS).

```yaml
teams:
  marketing:
    description: A writer drafts into the board, an editor polishes it.
    entry: draft
    max_iterations: 4
    states:
      - {state: draft, handler: {kind: agent, agent: marketing/writer}}
      - {state: edit, handler: {kind: agent, agent: marketing/editor}}
      - {state: published, handler: {kind: terminal}}
    transitions:
      - {from: draft, to: edit, on: success}
      - {from: edit, to: published, on: success}
      - {from: edit, to: draft, on: "pushback:revise"}

  release:
    description: Our release train.
    definition_file: teams/release.yaml   # the graph in its own file, JSON or YAML
```

- **The keys are TeamDef create's.** The map key is the team's name. Every key
  other than `description` and `definition_file` is the graph, exactly as
  `TeamDef op=create` takes it (`entry`, `states`, `transitions`,
  `max_iterations`, `local`, …), so there is no second schema to learn. A
  team's own agents (`local.agents`) and schedules (`local.schedules`) are
  written here as well.
- **`definition_file`** holds the graph in a separate file instead, JSON or YAML.
  A relative path is read from the directory of the last config file, as
  `system_prompt_file` is. Give it or the inline keys, not both.
- **Layering merges a team like any other map** (§9e): an overlay can change one
  key of a team a bundle brings, for example `teams.sdlc.max_iterations: 8`.
- **The load checks the graph** with the rules a create applies: the name, the
  size (1 MiB), the states and transitions, the handlers. A broken team stops
  the boot, `loomcycle validate` and a config reload, naming its yaml path
  (`teams.<name>…`). `loomcycle validate` lists each team with its entry,
  states, own agents and source file.

### What the server does with them

At boot the server writes each team into the store's **shared tier** (tenant
`""`) as an ordinary TeamDef version, promoted and ready to run, before any
schedule or subscription starts. Walks, member runs, resume, snapshots and armed
subscriptions all work on it as they do on a team made over the API. Every
tenant can run it by name (`TeamDef op=run name="marketing"`), as it can any
shared team.

- **A restart writes nothing new.** A team whose content is unchanged keeps its
  version. A changed team gets a new version, which becomes the active one.
- **A team removed from the yaml is retired, never deleted.** The walks
  it ran and their runs keep pointing at its version. Put it back unchanged
  and the same version is restored.
- **A name the API already holds is left alone.** If the shared tier's active
  version of a name was made over the API, the boot does not take it over: it
  logs a warning (`config teams: a team of this name is already an operator's
  own in the shared tier; not replaced`) and carries on. Retire or rename one
  of the two.
- **The deployment's checks run at the write.** A team whose own agents break
  the AgentDef rules, or which needs channel or decision authority the
  deployment does not give, is not written. The boot logs it at error and
  carries on with the other teams.
- **A config reload checks the teams but does not write them.** `POST
  /v1/_config/reload` reports a changed `teams` section as `restart_required`.
  The new versions are written at the next start.
- In a cluster, one replica writes the teams per start, under an advisory lock.

**Seeing what the boot did.** `GET /v1/_config/teams` (admin) lists each
configured team with a `status`: `written`, `conflict` (a team made over the API
holds the name) or `not_written` (the boot refused it, or the active version is
retired). `detail` gives the reason. The reason a team was refused is known only
to the replica that ran the reconcile; another replica's `detail` says so, and
`reconciled_at` is present only on the replica that ran it. The Web UI's Health
page shows the same table. `loomcycle doctor` does not report it, because it
does not open the store.

```sh
curl -H "Authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" http://localhost:8787/v1/_config/teams
# → {"teams":[{"name":"marketing","status":"written","active_def_id":"tdf_…"},
#             {"name":"release","status":"conflict","active_def_id":"tdf_…","detail":"…"}],
#    "reconciled_at":"2026-11-17T08:00:00Z"}
```

### Marked as configuration, changed in the configuration

A version the configuration wrote carries **`source: "config"`** on `TeamDef
op=get` and `op=list`, and `active_source: "config"` on the name listing
(`GET /v1/_teamdef/names`). The Web UI marks such a team "· from config" and
shows it read-only, with Run still available.

The configuration owns these teams. While a team's active version in the shared
tier is config-written and not retired, `create`, `fork`, `promote`, `retire` and
`delete` of that name in the shared tier are refused:

```
create: team "marketing" comes from the configuration (teams.marketing); change it there
```

A **tenant** may still fork a configured team into its own tenant
(`TeamDef op=fork name="marketing" overlay={…}` with a tenant token). That fork
is the tenant's and runs in place of the shared team for that tenant. The
configured version is not touched.

### Teams in a bundle

The `team-examples` bundle ships its two starter teams, `sdlc` and
`marketing`, this way (`LOOMCYCLE_PRESETS=base,agent-teams,team-examples`).
A bundle reaches a deployment that nobody has read line by line, so a team
in a bundle built into the binary may not carry `local.webhooks` (an inbound
route), `hooks` or `tool_hooks` (on the team or on a state's handler), or a
`definition_file`. A test holds every built-in unit to this. `local.schedules`
is allowed. Your own config files carry no such limit.

## 9p. Taxonomy node statistics (`memory.node_stats`)

Keeps the statistics of each node of a tenant's taxonomy — every concept of every scheme and every document class — current in the background: member counts and, where the store keeps vectors, spread, exemplars, nearest siblings and distinctive terms. `Document op=node_stats` runs the same pass on demand whatever this block says; `describe_ontology with_stats` reads the result. See the Documents guide, "Node statistics".

```yaml
memory:
  node_stats:
    enabled: true   # default false: no sweeper starts, no lock is taken
    interval: 6h    # how often the sweeper walks the tenant scopes; empty or 0 = no sweeper
```

- **Off by default.** On, the sweeper also needs a positive `interval` (a Go duration). A duration that does not parse stops the boot. There is no environment variable: the yaml block is the only source.
- **What a pass does.** On one replica at a time, it walks every tenant scope that has document tables and a tenant ontology (others are skipped without being provisioned) and recomputes only the nodes whose inputs changed: a node's definition, its members, a member's annotation or the embed model. It makes no model call.
- **Needs** SQL Memory. Without a vector index (Postgres with pgvector) and `memory.embedder` it keeps counts only.

## 9q. Channel listening (`channel_listen:`)

Lets a run listen to a channel: the runtime reads the channel for the run and brings each message in as a turn of its own, and with `wake` a message starts a turn of a parked interactive run (RFC HL). The agent starts it with `Channel op=listen`; see the tools guide, "Listening (`listen` + `unlisten`)".

```yaml
channel_listen:
  enabled: true              # default false: every listen is refused (listen_off)
  max_wakes_per_minute: 20   # per run; default 20, at most 600
  max_per_run: 8             # channels one run listens to at once; default 8, at most 64

channels:
  app/events:   { scope: tenant }
  build/status: { scope: global }

agents:
  assistant:
    tools: [Channel]
    channels:
      listen: [app/events, build/*]   # the allowlist; matched like publish and subscribe
```

- **Off by default.** Off, nothing listens, whatever an agent lists, and runs behave as before. There is no environment variable: the yaml block is the only source. An unknown key in the block, or a bound out of range, fails the load.
- **`max_wakes_per_minute`** bounds the turns waking messages may start in one run each minute, since each is a model call. Over it, the messages wait in their channel and come with the run's next turn. A wake is also refused while the operator's, the run's tenant's or its user's hard token budget (`PUT /v1/_limits`) is used up. This check is made whatever `LOOMCYCLE_LIMITS_ENFORCE` says.
- **At most 100 wakes between two operator turns.** Once a run has taken 100 wakes since its operator's last message (a steer, a continue, a review ruling), further waking messages wait in their channel and come with the operator's next turn, which starts the count again. Wakes by a background child's end (`wake_on_child_end`, §9c "Waking when a background child ends") count against the same 100. The bound is fixed; there is no key for it. The first hold is logged. Wakes also do not restart the run's idle window: `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT` counts from the first park after the operator's last turn.
- **`max_per_run`** bounds the channels one run listens to at once; one more is refused with `limit`.
- **The agent's `channels.listen`** is an allowlist, separate from `publish` and `subscribe`: a channel there can start turns of the run. Its entries are checked at load as theirs are: a declared channel, or a `/*` prefix that matches one. It does not start listening by itself. A tenant member cannot grant it through an AgentDef, and a runtime-authored agent may be given only channels its author's run may listen to, or that the version it forks already held. It is part of the agent's `content_sha256`; an agent without it keeps its hash.
- **Who may listen:** a top-level run only, not a sub-agent or a team member, and not a run with a stateful context. `wake` matters only for a run started interactive (`interactive: true` on the run request): only such a run parks.

## 9r. Generated media — pictures (`media:`)

The `media:` block names the models that make pictures for an agent's `Media` tool, under profile names you choose, and what may be spent on them. Absent, nothing is generated and the tool is offered to no agent.

```yaml
providers:
  media-local:                      # any server with the OpenAI /v1/images shape
    driver: openai
    base_url: http://images:8080/v1 # includes /v1
    lanes:
      image_generator: { max_concurrent: 1 }

models:
  img-local: { provider: media-local, model: z-image-turbo, kind: image_generator, license: commercial }

pricing:
  models:
    media-local/z-image-turbo: { per_piece: 0 }   # your own machine: free, and said so

media:
  defaults: { picture: draft }      # needed only when several profiles make the same thing
  profiles:
    draft:
      model: img-local
      makes: picture
      about: "Quick drafts on our own machine. No transparency."
      sizes: [1k]                   # 1k | 2k; the first is the default; omitted = [1k]
      transparent: false            # true states that the engine returns a real alpha channel
      references: 0                 # pictures a call may send along, 0 to 16; 0 refuses them
      terms: ""                     # your sentence about the licence, copied to the result
  max_pictures_per_run: 20          # default 20
  max_cost_per_run: 2.00            # default 2.00, in pricing.currency; 0 = no limit
  max_cost_per_tenant_month: 20.00  # default 20.00, a UTC calendar month; 0 = no limit
  timeout_s: 300                    # default 300; one call, not its wait for a slot
```

- **A model sees only the profile's name, `about` and limits**, never a provider, a model or a host.
- **`makes: picture`, on the `openai` and `gemini` drivers, is all this version makes.** `vector`, `sound` and `music` are reserved: a profile that uses one fails config load.
- **The per-run limits bound the run and, as the same numbers, its whole tree of sub-agents.** A call is checked against them before anything is made, and variants of one call each count.
- **The monthly limit** counts all generation of one tenant, whoever's key paid. When the month's total cannot be read, the call goes through and a warning is logged; the per-run limits still hold.
- **Prices.** While a money limit is in force, every profile's model needs an entry in `pricing.models`, in the table's default currency, or config load fails. `per_piece` is a price per picture; an engine billed by tokens uses `input` / `output`, with `image_input` / `image_output` where picture tokens cost something else. For a model of your own write `per_piece: 0`.
- **A call whose answer is lost is counted at its estimate**, because it may have been billed. It is never repeated by the runtime.
- **Google's picture models** (`gemini-nano-banana-3`) are called through the Interactions API, with the same `GEMINI_API_KEY` as chat and with storing the exchange turned off. An alias is `{ provider: gemini, model: gemini-nano-banana-3, kind: image_generator, license: commercial }` and its price has three parts, `{ input: 1.50, output: 7.50, image_output: 30 }` at Google's list prices of December 2026: the model thinks before it draws, and thinking is billed at `output`. It can take `transparent: true` and up to 14 `references`. It gets the nearest shape and size Google offers, so a picture's pixels differ a little from another engine's. No seed is sent, since Google does not say that one repeats a picture. Google puts an invisible SynthID watermark in every picture.
- **References leave the deployment**: each one is sent to the profile's provider, which is why the default is 0.
- **Lanes.** Calls take the provider's `image_generator` lane. With none set, a built-in floor holds them to 4 in flight per provider.
- **Keys.** A tenant's or user's own credential goes before yours. Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a profile the caller has no key for is not offered to it.
- **Config load fails on** an unknown key, a profile with no `model` or `makes`, an alias that is untagged, of another kind or a `model_pattern`, an undeclared provider or one on another driver, a missing price, two profiles that make the same thing with no default, or a default that names no fitting profile. An alias with `license: noncommercial` loads with a warning.
- Changing the block needs a restart. A changed lane, key or `base_url` applies to the next call.

**Per agent.** The grant is the `Media` tool in the agent's `tools:`. An optional block narrows it:

```yaml
agents:
  artist:
    tools: [Media, Document]
    media:
      profiles: [draft]             # omitted = every profile
      defaults: { picture: draft }
      max_pictures_per_run: 6       # at most the operator's
      max_cost_per_run: 0.50        # at most the operator's; 0 or omitted = the operator's
```

- A profile you do not offer, or a limit above yours, is **refused** at config load and at AgentDef create/fork.
- The block merges per field on a fork and is part of the agent's content hash; an agent without it hashes as before.

**Seeing the profiles.** `GET /v1/_routing` (`media.profiles`) and the Web UI's routing page, under "services", list each profile with what it makes, its provider and model, whether the provider is reachable, and whether its model list carries the model. An unlisted model is only a hint: the call is made all the same. Under `LOOMCYCLE_OPERATOR_KEY_RESTRICTION` a tenant sees only the profiles it can key.

What an agent does with the tool is in [TOOLS.md](TOOLS.md#the-media-tool--generated-pictures).

## 10. Cross-references

- [`loomcycle.example.yaml`](../loomcycle.example.yaml) — the repo-root reference yaml. All six user_tiers wired, inline comments on every section. Copy-paste and edit.
- [`loomcycle.example.yaml`](../loomcycle.example.yaml) — the comprehensive example config (aliases-first, every tool/feature exercised). Start here.
- [`loomcycle.local-interactive.example.yaml`](../loomcycle.local-interactive.example.yaml) — a focused config for driving interactive agents on local (Ollama) models, with the slow-model knobs from §6b wired together.
- [`.env.local.example`](../.env.local.example) + [`.env.insecure.example`](../.env.insecure.example) — the two env-file templates (secrets vs. non-secret config; see §9c). Every operational env var is documented inline in one or the other.
- [`docs/MCP_INTEGRATION.md`](MCP_INTEGRATION.md) — MCP server configuration (deliberately out of scope for this doc).
- [`docs/ARCHITECTURE.md`](ARCHITECTURE.md) — broader runtime context, provider driver table, probe semantics.
- [`docs/TOOLS.md`](TOOLS.md) — tool policy and built-in tool reference (the `tools` / `tools` axis).
- [`docs/DECISION-MODELS.md`](DECISION-MODELS.md) — decision models: the `kind` tag, the `decision:` block, the request and answer formats.
- [`docs/DOCUMENTS.md`](DOCUMENTS.md) — the memory search settings (`memory.fulltext`, `memory.reranker`, `memory.unit_generator`) and the per-agent `memory_rerank` / `memory_units`, with the document search pipeline they tune.
- [`docs/POSTGRES.md`](POSTGRES.md) — storage backend configuration.
- [`docs/PLAN.md`](PLAN.md) — historical design rationale, including the v0.8.2 `user_tiers` RFC and the precedence design decisions.
- [`examples/observability/`](../examples/observability/) — three drop-in observability profiles (Grafana+Tempo self-hosted / Honeycomb / Datadog) for sending loomcycle's OTEL traces + Prometheus metrics to your existing stack. Five-minute quickstart per profile.
- [`deploy/observability/`](../deploy/observability/) — the Grafana dashboards, Prometheus alert rules and Alloy configuration shipped with loomcycle, checked against what `/metrics` emits.
- MCP spec: https://modelcontextprotocol.io (only relevant if you're also wiring MCP servers — see `MCP_INTEGRATION.md` first).

## 11. Code path index

Single jump-list of the resolver, config-merge and frontmatter code that sections 2, 7 and 8 cite by symbol. The symbol name is the stable handle: grep for it. The line numbers were checked against v1.107.0 and move with every commit, so treat them as a starting point.

| What | Symbol | Where (line at v1.107.0) |
|---|---|---|
| Operator yaml top-level keys | `Config` struct | `internal/config/config.go:34` |
| Alias map value type | `ModelRef` struct | `internal/config/config.go:837` |
| User-tier overlay | `UserTier` struct | `internal/config/config.go:1120` |
| Alias expansion | `ExpandModelAlias` | `internal/config/config.go:5948` |
| Pin-path model resolution (calls the alias expansion) | `ResolveAgentDefModel` | `internal/config/config.go:5985` |
| Agent .md discovery + yaml overlay | `discoverAgents` | `internal/config/config.go:6283` |
| Agent .md / yaml merge logic, including the `system_prompt` / `system_prompt_file` clear | `mergeAgentDef` | `internal/config/config.go:6398` |
| `system_prompt` / `system_prompt_file` mutual-exclusion refusal | `resolveSystemPromptFiles` | `internal/config/config.go:6600` |
| Pin XOR Tier validation | `ValidateRoutingMode` | `internal/config/config.go:6932` |
| Frontmatter struct (every accepted field) | `frontmatter` struct | `internal/agents/loader.go:381` |
| Frontmatter parse | `parseAgent` | `internal/agents/loader.go:433` |
| `tools` comma-string / list coercion | `coerceToolsField` | `internal/agents/loader.go:523` |
| Resolver entry | `Resolve` | `internal/resolve/matrix.go:383` |
| Pin path | `resolvePin` | `internal/resolve/matrix.go:534` |
| Tier candidate-list precedence | `candidatesFor` | `internal/resolve/matrix.go:624` |
| Provider-priority intersection | `priorityFor` | `internal/resolve/matrix.go:653` |
| Per-candidate availability check | `isAvailableLocked` | `internal/resolve/matrix.go:710` |
| Excluded-provider marker | `SetExcluded` | `internal/resolve/matrix.go:921` |
| Provider probe sweep (marks keyless providers excluded) | `runResolveProbeOnce` | `cmd/loomcycle/main.go:3981` |
