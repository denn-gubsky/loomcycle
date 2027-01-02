# 9l. Environment variable reference — knobs not covered above

[All configuration pages](../CONFIGURATION.md)

The other pages document each feature's variables where the feature is explained. This page lists the rest: the variables the runtime reads that no other page names. A test (`TestEnvCensus_EveryReadNameIsDocumented` in `internal/config`) fails when the code reads a `LOOMCYCLE_*` name these pages do not mention, so a new knob lands with its row.

Conventions unless a row says otherwise: `1` turns a flag on and anything else leaves it off; a duration ending in `_MS` is milliseconds; a value that does not parse keeps the default. These stop the load instead, with an error that names the variable and not its value, when set to something that is not a whole number in range (or, for the last two, not a known value or a host name): `LOOMCYCLE_MCP_SPAWN_RUN_TIMEOUT_MS`, `LOOMCYCLE_CONTEXT_WAIT_CAP_MS`, `LOOMCYCLE_SUGGESTION_TIMEOUT_MS`, `LOOMCYCLE_OPERATOR_TOKEN_ROTATION_GRACE_SECONDS`, `LOOMCYCLE_AUTH_CACHE_TTL_SECONDS`, `LOOMCYCLE_USER_TOKEN_MAX_TTL_SECONDS`, `LOOMCYCLE_RUN_RATE_PER_MINUTE` (and `LOOMCYCLE_RUN_RATE_BURST` beside it), `LOOMCYCLE_LIMITS_ENFORCE`, `LOOMCYCLE_GIT_SOURCE_HOSTS`. `loomcycle validate` and `doctor` report the same error. For the byte caps marked *0 disables*, a value of `0` or less removes the cap.

## Server, storage and cluster

The run limits are the yaml `concurrency:` block and have no variables: `max_concurrent_runs` (8), `max_queue_depth` (32), `max_concurrent_runs_per_user` (0 = no per-user cap), `max_queued_runs_per_user` (16: how many runs one (tenant, user) may queue behind its per-user cap; `0` refuses a run over the cap at once; per replica in cluster mode), `max_concurrent_runs_per_tenant` (0 = no cap: the runs of one tenant that work at once, over all replicas; idle chats do not count), `max_concurrent_sub_runs` (0 = no cap: the sub-agents that work at once on one replica; one over it waits and is never refused; 4 × `max_concurrent_runs` is a starting point), `max_queued_walks_per_group` (100: how many team walks may wait in one walk group; `0` refuses a walk over its group's limit at once), `max_parked_runs` (512, below) and `provider_queue_depth` (0 = `max_queue_depth`). `max_concurrent_runs` counts the runs that work. A run that waits for a person (an interactive run waiting for its operator's next message, a run held for review, a run waiting for the answer to an `Interruption` question) lends its slot for that time and takes one back before it goes on, whether or not a client is attached to it, so idle chats do not stop other runs. Chats that wake together take turns with new runs and do not count against `max_queue_depth`. Its sub-agents work under its slot, so it keeps the slot while one of them runs. An interactive run counts against `max_concurrent_runs_per_user` until it ends, also after its client has left: with that cap set, a person's open chats, closed tabs included, use up places in it. That cap is also what keeps one person from filling the `max_parked_runs` places per process for waiting runs that lend their slots; past those a waiting run keeps its slot. Each parked run is a conversation in memory, so raise it with the memory of the host in mind. `loomcycle_concurrency_parked` and `loomcycle_concurrency_parked_max` on `/metrics` show how full it is. Details in [Fairness](../../internal/help/builtin/fairness.md).

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_PG_MAX_OPEN_CONNS` | `32` | Postgres pool size. |
| `LOOMCYCLE_PG_MIN_IDLE_CONNS` | `4` | Warm idle connections kept in the Postgres pool. |
| `LOOMCYCLE_PG_AUTOMIGRATE` | off | `1` applies pending Postgres schema migrations at boot. Off, boot refuses a database behind the binary's migrations until `loomcycle migrate up` runs. It wins over the yaml's `storage.pg_automigrate` both ways: `0` keeps it off under `pg_automigrate: true`. The value is `1` or `0` (spaces around it do not count); anything else, `true` and `false` included, stops the load. Empty or unset leaves the yaml's value. |
| `LOOMCYCLE_REPLICA_ID` | unset | Turns on cluster mode and names this replica; also labels the Prometheus metrics. See [MULTI-REPLICA.md](../MULTI-REPLICA.md). |
| `LOOMCYCLE_SECRET_KEY_PREVIOUS` | unset | The old `LOOMCYCLE_SECRET_KEY`, only while the key is being changed. Remove it when `loomcycle secrets status` says that it is no longer needed. See [Changing the secret key](../CREDENTIALS.md#changing-the-secret-key). |
| `LOOMCYCLE_REPLICAS_STALE_AFTER_MS` | `90000` | A replica whose heartbeat is older than this is presumed dead: its in-flight runs fail with `replica_died` and its quota is reclaimed. Keep it well above the 30 s heartbeat. |
| `LOOMCYCLE_HEARTBEAT_STALE_MS` | `600000` | A run with no heartbeat for this long is swept. Keep it at least twice a slow iteration (a long tool call). |
| `LOOMCYCLE_MAX_REQUEST_BYTES` | 16 MiB | Body cap on run requests (large enough for an inline image). A non-positive value keeps the default; over the cap answers 413. |
| `LOOMCYCLE_CONFIGURED_RUN_TTL_MS` | 24 h | How long a configured (created, not started) run is kept before it and its session are discarded. `0` keeps them. |
| `LOOMCYCLE_MAX_CONFIGURED_RUNS_PER_USER` | `100` | How many configured runs one (tenant, user) may hold; `0` = no cap. |

## Providers

Stream timeouts, the Ollama `num_gpu` and hosted `num_ctx`, and the code-agent budgets are provider options in the yaml (`providers.<id>.options`), not variables: see [6b](local-models.md#6b-local-models-ollama--configuring--slow-model-advice) and the table below. `LOOMCYCLE_OLLAMA_NUM_CTX` and `LOOMCYCLE_OLLAMA_LOCAL_NUM_GPU` are no longer read, and one still set to a positive number stops the boot while the yaml does not name `providers.ollama.options.num_ctx` or `providers.ollama-local.options.num_gpu`: dropped silently, the context window would shrink to the model's own or the offload fall back to the CPU. Where the yaml names the option, its value was already the one in use (a yaml option always replaced the variable), so the variable is only reported. The local context window is the one Ollama setting that is still a variable: `LOOMCYCLE_OLLAMA_LOCAL_NUM_CTX` is read, and wins over `providers.ollama-local.options.num_ctx` when both are set (boot reports it when the two differ).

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
| `LOOMCYCLE_MOCK_STREAM_TOKENS` | `500` | Mock provider: tokens in an answer of its streaming models (`mock-chat`, `mock-fanout`, `mock-docwrite`). |
| `LOOMCYCLE_MOCK_STREAM_RATE` | `20` | Mock provider: tokens a second those models stream. `0` streams without a pause. |
| `LOOMCYCLE_EMBEDDER_STUB` | off | `1` registers the deterministic `stub` embedder used by tests. Not a real embedder; never set it in production. |
| `LOOMCYCLE_CLASSIFIER_API_KEY` | — | Not a process variable: the credential name a tenant or user credential uses to key the memory classifier when its block sets `base_url` without `api_key_env`. |
| `LOOMCYCLE_RERANKER_API_KEY` | — | The same, for the memory reranker. |
| `LOOMCYCLE_UNIT_GENERATOR_API_KEY` | — | The same, for the memory unit generator. |

## Tools and sandboxing

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_BASH_ENABLED` | — | Removed in v1.172.0 with the `Bash` tool, as were `LOOMCYCLE_BASH_ALLOWED_CREDS` and the four `LOOMCYCLE_BASHBOX_*` variables. Each set to a non-empty value refuses the start, naming the line to remove. Turn on workspaces (`workspace.mode`) and give the agent the `Workspace` tool instead; see [MIGRATING-FROM-BASH.md](../MIGRATING-FROM-BASH.md#environment-variables). |
| `LOOMCYCLE_HTTP_CALLER_AUTHORITATIVE` | off | `1` makes a request's `allowed_hosts` the whole host policy for that run instead of a narrowing of `LOOMCYCLE_HTTP_HOST_ALLOWLIST` (which then applies only to runs that send no list). |
| `LOOMCYCLE_HTTP_MAX_RESPONSE_BYTES` | 256 KiB | The most response body one `HTTP` call may ask for with `max_bytes`, and one `WebFetch` call with `max_raw_bytes` (for `WebFetch`, never below its own 2 MiB). A call that asks for more is lowered to it and its cut reads `[truncated at N bytes; ceiling]`. Raising it changes no call that does not ask; a value below 256 KiB lowers the `HTTP` default too. At most 64 MiB; a value above that, or one that is not a positive number of bytes, refuses the start. See [TOOLS.md](../TOOLS.md). |
| `LOOMCYCLE_HTTP_USER_AGENT` | `loomcycle/<version> (+https://github.com/denn-gubsky/loomcycle)` | The `User-Agent` that `HTTP`, `WebFetch`, `File`'s downloads and uploads and the `WebSearch` providers send when a request names none. Set, it replaces the default whole. The default tells every fetched site the loomcycle version; set this to hide it. A value with a control character (CR, LF, tab) refuses the start. An `HTTP` call's own `User-Agent` header still wins. See [TOOLS.md](../TOOLS.md). |
| `LOOMCYCLE_CODE_AGENTS_ROOT` | `./agent_code` | Where code-js agents live (`<root>/<name>/index.js`). These files are the operator's own code: do not bind a volume an agent may write over this directory. |
| `LOOMCYCLE_CODEJS_AUTHORING` | `admin`, or `member` until the deployment first has more than one principal | Who may store new or changed code in an agent definition (`code_body`), a team's own agent or a `code-js` hook: `admin`, `tenant` (tenant operators too) or `member` (everyone who may author the definition, runs included). Anyone else is refused `403 code_authoring_restricted`; stored code keeps running, and saving it unchanged is allowed. The default does not reopen when the second principal goes: set the value. Read at start; any other value refuses the start. The same value on every replica. See [Who may store code](operator-tokens.md#who-may-store-code). |
| `LOOMCYCLE_KMS_VAULT_ALLOW_HTTP` | off | `1` accepts a plain `http://` Vault address for Vault Transit keys (a dev server). Off because the Vault token travels in a header. |
| `LOOMCYCLE_WEBSEARCH_PROVENANCE` | off | `1` appends a `(via <provider>)` footer to WebSearch results, naming the search provider that answered and any fallover. |
| `LOOMCYCLE_HELP_ROOT` | unset | Directory of `<name>.md` files that override or add to the bundled `Context op=help` topics. Unset, `<LOOMCYCLE_CONFIG_DIR>/help` when that directory exists; set to the empty string for bundled topics only. |
| `LOOMCYCLE_AUDIO_MAX_INFLIGHT` | `2` | Engine requests each audio route (`/v1/audio/speech`, `/v1/audio/transcriptions`) keeps in flight server-wide; more wait for a slot. One value sizes both routes' queues. |

## MCP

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

**How many connections a server gets.** A server whose headers name a credential gets one connection per caller, and a replica keeps up to 64 of them per server. Past that the one unused longest is closed, and its caller opens another at its next call. With more than 64 people using one server at a time, raise it (read at start):

```yaml
mcp:
  max_connections_per_server: 256
```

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

An `MCPServerDef` takes the same key in its overlay. What a run is told when a server's tools cannot be listed: [`MCP_INTEGRATION.md` 2.4.1](../MCP_INTEGRATION.md#241-whose-credential-lists-a-servers-tools).

## Triggers and background work

| Variable | Default | Effect |
|---|---|---|
| `LOOMCYCLE_SCHEDULER_TICK_SECONDS` | `30` | How often the scheduler checks for due schedules. |
| `LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED` | off | `1` lets a webhook with `auth.kind: none` run without a signature. Only for receivers reachable solely over an authenticated network; off, such a webhook answers 503. |
| `LOOMCYCLE_A2A_SERVER_CARD` | — | Name of the `A2AServerCardDef` to serve. Setting it turns A2A on: the server surface is mounted and the outbound `a2a__*` tools are registered. A name with no such card stops the boot. |
| `LOOMCYCLE_A2A_TENANCY_ROUTING` | `none` | How an A2A request picks its tenant: `none`, `host` or `path`; never from the request body. |
| `LOOMCYCLE_A2A_PUBLIC_BASE_URL` | unset | Externally reachable base URL advertised in the agent card; unset advertises a relative path. |
| `LOOMCYCLE_MAX_CONSOLIDATION_TARGETS` | `32` | Memory consolidation: targets one fan-out tick dispatches; the rest wait for the next tick. |
| `LOOMCYCLE_MAX_CONSOLIDATION_CONCURRENCY` | `4` | Memory consolidation: parallel consolidation runs when the model is not local (a local model always runs them one at a time). |

## Fixed limits

These are constants of the runtime; no setting changes them.

| Limit | Value | Applies to |
|---|---|---|
| Agent definition | 128 KiB | An `AgentDef` create or fork's serialised definition. The `system_prompt_base` kept beside the prompt counts only when it differs from `system_prompt`. The inline code body has its own limit. |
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
| Captured base64 | 4 KiB | The shortest base64 string a `binary_results: capture` server's text is searched for, unless the server sets `binary_results_min_bytes` ([9d.2.3](run-inbox.md#9d23-the-run-inbox-files-tools-return)). |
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

## Memory, documents and channels

The embedder's batch size and call timeout are `memory.embedder.batch_size` (default `100`; provider limits still apply) and `memory.embedder.timeout_ms` (default `30000`) in the yaml. The document projection's cadence is `memory.projection.interval` ([9k](memory.md#9k-document-projection--the-3d-chunk-map-memoryprojection)).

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
| `LOOMCYCLE_SUGGESTION_TIMEOUT_MS` | `15000` | Longest one [suggested-next-message](suggested-next-message.md#suggested-next-message) call takes (RFC IS) before the run drops it and shows no suggestion. At least `1`: `0` or a value that is not a whole number stops the load. |

## SQL Memory

Overrides of the `storage:` SQL Memory settings (the variable wins; see [which one wins](where-settings-live.md#when-a-setting-is-in-both-the-environment-and-the-yaml)); see [SQL_MEMORY.md](../SQL_MEMORY.md). The directory of the sqlite files, the query guardrails (row and byte caps, statement and transaction timeouts, open-transaction caps, savepoint depth), the collection cadence and the snapshot scope cap have no variable: each is a `storage: sqlmem_*` yaml key with a default. A raw Document `query_chunks` `sql` statement is stopped at 5 s, below the statement timeout: on SQLite a scope has one connection, and a long statement holds up every Document op of the scope.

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

## Retention and usage

What the runtime deletes with age is set in the yaml `retention:` block, not in the environment: see [9m](retention.md#9m-retention--what-is-deleted-with-age-retention). The `LOOMCYCLE_RETENTION_*` variables, `LOOMCYCLE_USAGE_DETAIL_RETENTION_MS` and `LOOMCYCLE_MEMORY_TRACE_MAX_AGE_MS` are no longer read. So is `LOOMCYCLE_RETENTION_ENABLED`: the switch is `retention.enabled`. One that is still set is reported at boot. `LOOMCYCLE_RETENTION_ENABLED` stops the boot when it disagrees with `retention.enabled`. Beside `LOOMCYCLE_RETENTION_ENABLED=1`, a family mode, age, kept-version count, export directory or interval set to something other than its default stops the boot while the yaml does not name its key, because the deployment would otherwise keep or delete data differently from before; without it the sweeper never ran and the variable is only reported. The usage-detail age is judged the same way whatever the switch, and the trace age while `LOOMCYCLE_MEMORY_TRACE_INDEX` is on.
