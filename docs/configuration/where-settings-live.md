# Where each setting lives

[All configuration pages](../CONFIGURATION.md)

Each setting has one plane. The rule:

- **The environment** holds secrets (keys, tokens, database connection strings), what identifies this process on this host (listen addresses, directories, public URLs, the replica id), and security gates. A security gate is a switch that decides what the runtime may do or whom it admits, and that only the environment can set: it has no yaml form, so no config file and no preset can change one. Most gates open something and are off unless you set them; some tighten (`LOOMCYCLE_AUTH_MODE`, `LOOMCYCLE_ACL`, `LOOMCYCLE_OPERATOR_KEY_RESTRICTION`, `LOOMCYCLE_LIMITS_ENFORCE`). The table says so where a default is on.
- **The yaml config** holds policy and tuning: routing, agents, retention, concurrency, provider options, timeouts. Policy is the same on every replica, can be reviewed, and can be carried by a preset. A few tuning values are still variables with no yaml key, for example `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT`, `LOOMCYCLE_BATCH_JOIN_TIMEOUT` and `LOOMCYCLE_MAX_CONSOLIDATION_TARGETS`; [9l](environment-reference.md#9l-environment-variable-reference--knobs-not-covered-above) lists them.
- **Nothing** holds a value that no deployment needed to change. It is a constant of the runtime, listed under [Fixed limits](environment-reference.md#fixed-limits).

Some settings are **inferred**: the runtime decides them from another setting, and there is nothing to switch on.

The table says, for each area, what is set in which plane and what is inferred. It names the main variables and keys of each area, not every one: the full list of variables is in [9l](environment-reference.md#9l-environment-variable-reference--knobs-not-covered-above) and in the annotated `.env.insecure.example`, and the section linked in the first column documents the yaml keys.

| Area | Environment | Yaml | Inferred |
|---|---|---|---|
| Config files and presets ([9e](config-layering.md#9e-config-layering--stacking-multiple-config-files-rfc-an), [9f](presets-and-bundles.md#9f-embedded-presets--bundles-rfc-aq)) | `LOOMCYCLE_CONFIG_DIR`, `LOOMCYCLE_PRESETS`, `LOOMCYCLE_CONFIG_STRICT`, `LOOMCYCLE_NO_DEFAULT_PROVIDERS`; the `--config` and `--preset` flags | `presets:`, in the primary config file only | With no `--config` and no yaml file in `LOOMCYCLE_CONFIG_DIR`, `loomcycle.yaml` is looked for in the working directory, then in `$XDG_CONFIG_HOME/loomcycle/`, then in `~/.config/loomcycle/` |
| Listeners and addresses | `LOOMCYCLE_LISTEN_ADDR`, `LOOMCYCLE_GRPC_ADDR`, `LOOMCYCLE_METRICS_LISTEN`, `LOOMCYCLE_PUBLIC_URL` | none | none |
| Authentication ([9b](operator-tokens.md#9b-multi-tenant-authentication-rfc-l)) | `LOOMCYCLE_AUTH_TOKEN`, `LOOMCYCLE_SECRET_KEY`, the variables that `token_env` and `client_secret_env` keys name; gates: `LOOMCYCLE_AUTH_MODE`, `LOOMCYCLE_ALLOW_OPEN_MODE` | `auth:` (`mode`, `gates`, `clients`, `oauth`, `login_origins`, `trusted_proxies`), `principals:` | Open mode (every caller accepted) when no token, principal or admin token exists; allowed on a loopback address only |
| Access control | Gates: `LOOMCYCLE_ACL`, `LOOMCYCLE_OPERATOR_KEY_RESTRICTION`, `LOOMCYCLE_LIMITS_ENFORCE`, `LOOMCYCLE_CODEJS_AUTHORING` | `acls:`, `groups:`, `acl_bindings:`, `acl_modes:` | none |
| Providers and routing (sections [1](model-routing.md#1-the-four-resolution-axes-overview) to [8](model-routing.md#8-conflict-resolution--what-wins-when), [`PROVIDERS.md`](../PROVIDERS.md)) | Provider keys (`ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `DEEPSEEK_API_KEY`, `GEMINI_API_KEY`, `OLLAMA_API_KEY`); endpoints (`OLLAMA_BASE_URL`); `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` | `providers:` (with each provider's `options`), `models:`, `tiers:`, `provider_priority:`, `user_tiers:`, `timeout_scaling:`, `pricing:`, `decision:` | A provider whose key is not set is skipped |
| Agents, skills and help topics ([7](agent-frontmatter.md#7-agent-md-frontmatter-reference)) | Directories: `LOOMCYCLE_AGENTS_ROOT`, `LOOMCYCLE_SKILLS_ROOT`, `LOOMCYCLE_HELP_ROOT`, `LOOMCYCLE_CODE_AGENTS_ROOT` | `agents:`, `skills:`, `defaults:` | When `LOOMCYCLE_CONFIG_DIR` is set, its `agents/`, `skills/` and `help/` subdirectories are used where they exist and the variable is unset. A variable set to the empty string declines that. A `loomcycle.yaml` found by discovery brings no such directories |
| Storage ([`POSTGRES.md`](../POSTGRES.md)) | `LOOMCYCLE_PG_DSN`, `LOOMCYCLE_PG_DIRECT_DSN`, `LOOMCYCLE_DATA_DIR`, `LOOMCYCLE_PG_AUTOMIGRATE`, the Postgres pool sizes | `storage:` (`backend` pins the store) | The store is Postgres when a connection string is set, SQLite otherwise |
| SQL Memory and Documents ([`SQL_MEMORY.md`](../SQL_MEMORY.md)) | `LOOMCYCLE_SQLMEM_PG_DSN`, `LOOMCYCLE_SQLMEM_ROOT`; data-keeping settings such as `LOOMCYCLE_SQLMEM_SCOPE_TTL_MS` (off by default; each also has a `storage.sqlmem_*` key) | `storage.sqlmem_*` (query limits; `sqlmem_enabled: false` turns it off) | On with a SQLite store; on with a Postgres store when the SQL Memory connection string is set |
| Memory ([`MEMORY-ARCHITECTURE.md`](../MEMORY-ARCHITECTURE.md)) | Gates: `LOOMCYCLE_MEMORY_TRACE_INDEX`, `LOOMCYCLE_MEMORY_CHANGES_ENABLED`, `LOOMCYCLE_PGVECTOR_ENABLED`. Not a gate: `LOOMCYCLE_DEADLINK_GC`, the collection of unreachable chunk references, which is `on` by default | `memory:` (`embedder`, `projection`, `fulltext`), `memory_backends:`, `change_subscriptions:`, `document_sources:` | none |
| Retention ([9m](retention.md#9m-retention--what-is-deleted-with-age-retention)) | `LOOMCYCLE_AUDIT_RETENTION_DAYS` and `LOOMCYCLE_METRICS_RETENTION_DAYS` only | `retention:` | The retention sweeper deletes nothing until `retention.enabled` is `true`. The usage rollup (`retention.usage_detail.max_age`, 30 days) and the fixed housekeeping of [9l](environment-reference.md#9l-environment-variable-reference--knobs-not-covered-above) run whatever it says |
| Concurrency and run limits | Sizes that follow the host: `LOOMCYCLE_MAX_REQUEST_BYTES`, `LOOMCYCLE_AUDIO_MAX_INFLIGHT`; the default run rate, `LOOMCYCLE_RUN_RATE_PER_MINUTE` | `concurrency:` | none |
| Traces and logs ([Observability](observability.md#observability)) | The standard `OTEL_*` variables, `LOOMCYCLE_LOG_LEVEL`, `LOOMCYCLE_LOG_FORMAT`, `LOOMCYCLE_ENVIRONMENT`; gate: `LOOMCYCLE_TENANT_TELEMETRY` | `observability:` (per-tenant sampler ratios, the hosts a tenant's collector may name) | Tracing is on when `OTEL_EXPORTER_OTLP_ENDPOINT` is set |
| Process metrics | `LOOMCYCLE_METRICS_LISTEN`, `LOOMCYCLE_METRICS_RETENTION_DAYS` | `metrics:` (`enabled`, `collect_system`, `sample_interval`) | none |
| Audit ([Audit trail](audit-trail.md#audit-trail)) | `LOOMCYCLE_AUDIT_STORE`, `LOOMCYCLE_AUDIT_LOG_PATH`, `LOOMCYCLE_AUDIT_RETENTION_DAYS` | none | The store-backed audit stream is on when a sign-in gate, strict mode, a `LOOMCYCLE_ACL` other than `compat`, or more than one principal is configured |
| Triggers: schedules, webhooks, A2A | `LOOMCYCLE_SCHEDULER_TICK_SECONDS`, `LOOMCYCLE_A2A_SERVER_CARD`; gates: `LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED`, `LOOMCYCLE_WEBHOOKS_ENV_ALLOWLIST`, `LOOMCYCLE_SCHEDULER_ENV_ALLOWLIST` | `scheduled_runs:`, `webhooks:`, `channels:`, `channel_listen:` ([9q](channel-listening.md#9q-channel-listening-channel_listen)), `a2a_server_cards:`, `a2a_agents:` | The scheduler and the webhook receiver always run. A2A is served when `LOOMCYCLE_A2A_SERVER_CARD` names a card |
| Files ([9d](volumes.md#9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah), [`WORKSPACES.md`](../WORKSPACES.md)) | Gates: `LOOMCYCLE_GIT_SOURCE_HOSTS`, `LOOMCYCLE_GIT_PUSH_HOSTS` | `volumes:` | An agent with no volume has no disk access. Commands run only in a workspace: `Bash`, `Bashbox` and their variables were removed in v1.172.0, and a variable still set refuses the start ([`MIGRATING-FROM-BASH.md`](../MIGRATING-FROM-BASH.md#environment-variables)) |
| Outbound network ([`TOOLS.md`](../TOOLS.md)) | Gates: `LOOMCYCLE_HTTP_HOST_ALLOWLIST`, `LOOMCYCLE_HTTP_PRIVATE_HOST_ALLOWLIST`, `LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE`; search keys such as `BRAVE_API_KEY` | `search_providers:` (with per-provider `defaults:`, see [`SEARCH.md`](../SEARCH.md)), `search_priority:`, `hooks.private_host_allowlist` | With no allowlist the HTTP tools reach no host |
| MCP servers ([`MCP_INTEGRATION.md`](../MCP_INTEGRATION.md)) | Gates: `LOOMCYCLE_MCP_ALLOW_PRIVILEGED_TOOLS`, `LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO` (both off by default), `LOOMCYCLE_MCP_ALLOW_PRIVATE_IPS` (on by default) | `mcp_servers:`, `local_api:` | none |
| Keys of the Crypto tool ([`CREDENTIALS.md`](../CREDENTIALS.md)) | `LOOMCYCLE_SECRET_KEY`, which seals them | `crypto.post_quantum` (`allow`, `warn`, `require`; default `warn`) | none |
| Hooks, interruptions and context plugins | none | `hooks:`, `interruption:`, `context_plugins:` | none |
| Teams ([9o](teams.md#9o-teams-in-the-configuration-teams)) | none | `teams:` | none |
| Speech, transcription and conversion ([9h](transcription.md#9h-transcription--ocr-and-speech-to-text), [9i](speech.md#9i-speech--text-to-speech), [9n](conversion-workers.md#9n-conversion-workers-conversion)) | `LOOMCYCLE_AUDIO_MAX_INFLIGHT` | `transcription:`, `speech:`, `conversion:`, `worker_endpoint:`, `workspace:` | none |
| Cluster ([`MULTI-REPLICA.md`](../MULTI-REPLICA.md)) | `LOOMCYCLE_REPLICA_ID`, `LOOMCYCLE_REPLICAS_STALE_AFTER_MS`, `LOOMCYCLE_HEARTBEAT_STALE_MS` | `cluster.session_lock` | Cluster mode is on when `LOOMCYCLE_REPLICA_ID` is set |

A row with entries in both planes does not mean a setting is given twice: the two columns hold different settings of the same area. The few settings that do exist in both planes are listed next.

## When a setting is in both the environment and the yaml

**The environment wins.** A variable that is set replaces the yaml's value, so one yaml can serve several hosts and a secret can stay out of it. A variable that is empty is not set. (The three content-root variables of the table above have no yaml form and differ here: set to the empty string, one declines the default directory.)

There are two exceptions:

1. **`auth.mode` takes the stricter** of the yaml's value and `LOOMCYCLE_AUTH_MODE`, so neither plane can lower the other.
2. **A provider's endpoint is taken from the yaml.** A yaml `providers.<id>.base_url` is used in place of that provider's variable (`OLLAMA_BASE_URL`, `OLLAMA_CLOUD_BASE_URL`, `DEEPSEEK_BASE_URL`, `GEMINI_BASE_URL`), which supplies the endpoint only when the yaml names none.

These are the settings that have both forms:

| Yaml key | Variable | When both are set |
|---|---|---|
| `presets:` | `LOOMCYCLE_PRESETS`, and the `--preset` flag | the flag, else the variable; the yaml's list is then not layered, and an advisory names both when they would give different stacks |
| `storage.pg_dsn`, `storage.pg_direct_dsn`, `storage.pg_max_open_conns`, `storage.pg_min_idle_conns` | `LOOMCYCLE_PG_DSN`, `LOOMCYCLE_PG_DIRECT_DSN`, `LOOMCYCLE_PG_MAX_OPEN_CONNS`, `LOOMCYCLE_PG_MIN_IDLE_CONNS` | the variable |
| `storage.pg_automigrate` | `LOOMCYCLE_PG_AUTOMIGRATE` | the variable: `1` on, `0` off; any other non-empty value stops the load |
| `storage.sqlmem_root`, `sqlmem_pg_dsn`, `sqlmem_quota_bytes`, `sqlmem_audit_mode`, `sqlmem_scope_ttl_ms`, `sqlmem_total_max_bytes`, `sqlmem_shared_schemas` | the `LOOMCYCLE_SQLMEM_*` variable of the same name | the variable |
| `providers.ollama-local.options.num_ctx` | `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` | the variable; boot reports it when the two differ |
| `auth.mode` | `LOOMCYCLE_AUTH_MODE` | exception 1: the stricter of the two; an advisory (boot, `validate`, `doctor`, reload) says which one decided when they differ, and `validate` prints the mode in force with its source |
| `providers.<id>.base_url` | the provider's `*_BASE_URL` variable | exception 2: the yaml |

For the numeric variables above, a value that is not a number is not set either: the yaml's value (or the default) stays.

Every other setting has one plane. The settings that used to have a variable beside a yaml key (retention, provider options, timeout scaling, concurrency, the embedder limits, the two `hooks:` lists) are yaml-only now. A variable for one of them that is still set is reported at boot, and stops the boot when it is set to something other than the default while the yaml does not name its key (for the two `hooks:` lists: when it names an entry the yaml list lacks). [`SETTINGS_MIGRATION.md`](../SETTINGS_MIGRATION.md) has the rule and the table of variables.

Inside the yaml plane, files are layered and a later layer wins: the presets first, then every `*.yaml` in `LOOMCYCLE_CONFIG_DIR`, then each `--config` file in the order given. [9e](config-layering.md#9e-config-layering--stacking-multiple-config-files-rfc-an) has the merge rule.

## The secrets file

The secrets file is an environment file: lines of `NAME=value`, given to the loomcycle process as environment variables. It holds what must not be in a file that is reviewed, shared or committed: provider keys, `LOOMCYCLE_AUTH_TOKEN`, `LOOMCYCLE_SECRET_KEY`, database connection strings, collector credentials, and the values of the variables that your yaml names in keys such as `token_env`. Keep it readable by its owner only (mode `0600`) and out of version control. The yaml should never hold a secret: a key that needs one names the variable. Two keys do accept a literal connection string, `storage.pg_dsn` and `storage.sqlmem_pg_dsn`; use `LOOMCYCLE_PG_DSN` and `LOOMCYCLE_SQLMEM_PG_DSN` instead.

The file has a different name in each install path, for historical reasons. The content and the rule are the same in all of them.

| Install path | The secrets file | Who reads it | Non-secret environment file beside it |
|---|---|---|---|
| `loomcycle init` with the personal profile, or `init --with-token` (a Homebrew or downloaded binary) | `auth.env`, beside `loomcycle.yaml` | loomcycle itself. The server and the commands that load the config read it at start, and set only the variables the environment does not already set | none; use your shell profile |
| [`examples/profiles/personal/`](../../examples/profiles/personal/) | `env.local` | Your shell, before you start loomcycle: `set -a; . ./env.local; set +a` | `env.insecure` |
| [`examples/profiles/server/`](../../examples/profiles/server/) | `env.local` | Docker Compose, with `--env-file env.local` on every command; the compose file passes each secret to the container by name | `env.insecure` |
| A source checkout, started with `loomcycle.sh` or `loomcycle-mcp.sh` | `.env.local` | The launcher script, which sources it after `.env.insecure` | `.env.insecure` |
| `docker-compose.example.yaml`, [`examples/cluster/`](../../examples/cluster/) | `.env` | Docker Compose: automatically when the file is beside the compose file, otherwise with `--env-file` | none |
| The cloud deployment kit, `cloud-deployment/` | `.env.secure` | `make`, which passes it to Docker Compose with `--env-file` | `.env.insecure` |
| The TrueNAS app, [`deploy/truenas/`](../../deploy/truenas/) | `loomcycle.secrets.env` | Docker, through the compose file's `env_file:` entry | the app's own settings |

`auth.env` is the only one of these files that loomcycle reads itself. In every other install path the file is read by a shell, a launcher script or Docker, and loomcycle sees only the resulting environment. Any supervisor that can set environment variables can take that role: a systemd `EnvironmentFile=`, a container secret store, a CI secret store.

[9c](environment-files.md#9c-environment-files--secrets-vs-config-envlocal--envinsecure) describes the two-file layout of a source checkout in detail, and how definitions refer to secrets by name.

---

The [list of pages](../CONFIGURATION.md) has one page per area. MCP servers are in [`MCP_INTEGRATION.md`](../MCP_INTEGRATION.md) and Postgres in [`POSTGRES.md`](../POSTGRES.md).
