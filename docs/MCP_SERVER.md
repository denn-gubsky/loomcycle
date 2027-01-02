# Using loomcycle as an MCP server

This page covers the **other direction** of loomcycle's MCP integration: exposing loomcycle itself as a stdio MCP server that **Claude Code, Claude Desktop, and other MCP orchestrators consume**.

> **Why this, not the alternative.** You could write your own orchestration: spin up loomcycle as an HTTP server, write client code that polls `/v1/runs`, manage tokens, parse SSE streams. The MCP server path is one command and a five-line config — every MCP client (Claude Code, Claude Desktop, the model layer of any orchestrator that speaks MCP) discovers loomcycle's meta-tools automatically. The HTTP path stays available for everything else, but for "I want Claude Code to drive a multi-agent loomcycle backend", MCP is the shorter route.

The consumer side (loomcycle's agents calling external MCP servers like `mcp__jobs__getAgentContext`) is documented in [`MCP_INTEGRATION.md`](MCP_INTEGRATION.md). This document is purely about the inverse: loomcycle's own `loomcycle mcp` subcommand.

## What you get

When you register loomcycle as your MCP server, your MCP client gains loomcycle's **meta-tools** for driving it from inside a chat — spawn runs, manage agents, read/write memory, publish/subscribe to channels, register agent definitions, etc. The list your client shows (`tools/list`, or `/mcp` in Claude Code) is the authoritative catalogue: 54 tools at v1.107.0 for an operator, fewer for a token that may not call them all (see *What a token may call* below). The diagram at [`docs/assets/architecture-connector.png`](assets/architecture-connector.png) shows how they dispatch through the Connector.

The most common consumer is Claude Code: you can ask Claude to "spawn a `qa-agent` against this PR and stream the result" and Claude will use loomcycle's `spawn_run` meta-tool transparently.

**v0.33.0 added two run-lifecycle meta-tools:** **`spawn_runs`** — RFC Y external fan-out: spawn up to 32 fresh runs concurrently in one call and get back a combined index-aligned envelope (prefer it over firing N `spawn_run` calls, which serialize over the single stdio connection); and **`compact_run`** — compact a parked run's context by `agent_id` (summarize older turns, continue from the summary). `spawn_run`/`spawn_runs` also now accept per-run `sampling` + `compaction` overrides, and `prompt_cache` (`conversation`, `ttl`), merged per field over the agent's own block.

**Added in v1.112.0:** `retention_override` (store the runs of one no-trace agent for a limited time, to debug it). **Added since:** `list_walk_steps` (what happened at each step of one team walk, with the answers and the verdicts on them, while it runs and after; see [teams.md](configuration/teams.md#finding-a-projects-walks)), `walk_group` (how many team walks of a group run at once: `op: list`, `set`, `delete`; see [CONFIGURATION.md](configuration/teams.md#limiting-how-many-walks-run-at-once)), `telemetry` (send the tenant's own traces, and its own metric series, to an OTLP collector of the tenant's: `op: get`, `set`, `delete`, `test`; tenant operators and admins only, and only when the operator turned tenant export on; see [CONFIGURATION.md](configuration/observability.md#tenant-telemetry-export)), `modelconfig` (read and change which models the tenant's runs use, without a restart: `op: get`, `update` with a `dry_run` that shows what would move, `delete`, `revisions`, `restore`, `test`, `provider_models`, and an admin's `set_policy`; tenant operators and admins only, and never offered inside a run; see [tenant-models.md](configuration/tenant-models.md)), `configured_run` (create a run without starting it, edit it, then start or discard it), `retune_run` (change a running agent's settings without sending it a turn), `review_run` (rule on an answer held for review), `decision` (ask a decision model outside a run), `workspace` (open a workspace on a workspace worker and run commands and file operations in it, outside any run; the workspace belongs to the token's tenant and subject; off unless the operator turns it on; admins and tenant operators, and a member only through an access-control list; see [WORKSPACES.md](WORKSPACES.md#workspaces-over-the-mcp-server)), `calc` (evaluate math exactly outside a run — the in-run `Calc` tool's `expr`, `vars`, `digits` and `seed`, with its answers and refusals; any token may call it but one limited to certain agents, and each call takes one from the token's run rate), `teamdef` and `hookdef` (author teams and reusable hooks), `credentialdef`, `volumedef` and `documentsourcedef` (stored secrets, filesystem volumes, peer document sources), `egressroutedef` (the routes a tenant's workspaces may reach the network through; tenant operators and admins only; see [CONFIGURATION.md](configuration/workspace-workers.md#workspace-workers-workspace)), `designsystemdef` (the tenant's own FluidUI design systems, which every agent names as a surface's `design.system`; tenant operators and admins only; see [FLUIDUI.md](fluidui/design-systems.md#a-tenants-own-design-systems)), `fontdef` (the tenant's own WOFF2 fonts, each face base64 in the call or a stored file's `sha256`, which a design names as `font:<name>`; tenant operators and admins only; see [FLUIDUI.md](fluidui/design-systems.md#a-tenants-own-fonts)), `path`, `document` and `history` (named paths, chunked documents, past chats), `identity` and `erasure` (the tenant directory — people, groups, public profiles, what someone may do and what is held for them; report or erase one subject), `crypto` (encrypt, decrypt, sign and verify outside a run with your tenant's and your own keys; see [CREDENTIALS.md](CREDENTIALS.md)), `clientdef` (register the apps that sign people in through this server's gates; tenant operators and admins only; see [CONFIGURATION.md](configuration/app-sign-in.md#app-sign-in--authclients-and-clientdef-rfc-fl)), `ontology` (`op: merge_subjects` folds one tenant subject into another, `op: bind_principal` binds a subject to the user it stands for so an erasure of that user finds it, `op: releases` lists the copies of the ontology taken when it was confirmed and on each applied change, and `op: release_diff` compares two of them, or one with the ontology as it stands, entry by entry (the same reads as `GET /v1/_ontology/releases` and `/v1/_ontology/releases/diff`), `op: rollback` applies the plan of rolling the ontology back to a release with its fingerprint (`POST /v1/_ontology/rollback`), `op: move_scheme` moves a scheme's concepts into a scheme document or back, keeping every chunk id, with the fingerprint of its plan (`POST /v1/_ontology/schemes/move`), `op: job` reads the class rename or concept re-tag job carrying a change through the stored rows, and `op: resume_job` gives an unfinished one its next slice (it needs the job's `id` from `op: job`; `GET /v1/_ontology/job`, `POST /v1/_ontology/job/resume`), `op: refit_lens_map` refits one lens's 3D map of the documents now instead of waiting for the projection sweeper (it needs `lens`; `POST /v1/_ontology/lenses/refit`); tenant operators and admins only; see [DOCUMENTS.md](documents/classification.md#merging-two-subjects) and [binding a subject to a user](documents/classification.md#binding-a-subject-to-a-user)), and `review` (the statement review queue — `op: queue` lists or summarizes the proposed relations, `op: rule` accepts or rejects up to 1000 at once, dry run first with `expect_count`, `op: revert` undoes a ruling where nothing changed since, `op: rulings` lists past rulings to find one to undo, a judge run's as action `judge`; the filter's `review_route` and `judge_audit` select the judge's queue and its audit sample; for admins, tenant operators and members holding the access-control action `review`; see [DOCUMENTS.md](documents/reviewing-relations.md#reviewing-proposals-in-bulk); `op: apply_policy` runs the tenant's review policy over the queue, dry run first, for admins and tenant operators only; see [review policies](documents/reviewing-relations.md#review-policies)). `register_hook`, `list_hooks` and `delete_hook` were removed in v1.97.0: a run fires the hooks on its agent definition, and reusable ones are authored with `hookdef`.

**`identity` replaced `directory`** (no alias). It is the in-run `Identity` tool on your own principal — `profile`, `user`, `users`, `group`, `groups`, `can`, `explain`, `held`, `whoami` — so an MCP client gets the answers a run gets, behind the same locks (see TOOLS.md, *The `Identity` tool*). `directory op=users` is `identity op=users` (`active_only: true` for the run-activity view, which needs the grant to read principals); `directory op=inspect` is `identity op=held`, which needs the grant to manage principals: a tenant operator holds it by class, a list may withhold it, and a member — who could call `inspect` before — no longer can. `op=tenants` (operator-admin only) stays on this surface. The tenant is still taken from your credentials and cannot be passed.

### Retrying and bounding a run

**Whose run it is: `user_id` in the answer.** A run belongs to the user of the token that starts it. With an authenticated token, a `user_id` in the request that names someone else is ignored, on every transport. The answer names the user the run really belongs to: `user_id` on the `spawn_run` result, on each `spawn_runs`, `POST /v1/runs:batch` and gRPC `SpawnRunBatch` child, and on the `agent` frame of `POST /v1/runs`. A run that never started has none. To start a run as one of your users, mint a short-lived token for that user (`POST /v1/_users/{subject}/tokens`, see [Token lifetime](configuration/operator-tokens.md#token-lifetime)) and start the run with it: the run then has the user's own stored credentials, memory and budget. Only the legacy `LOOMCYCLE_AUTH_TOKEN` and open mode take the `user_id` from the request.

**Retrying a start safely: `idempotency_key`.** `spawn_run`, each `spawn_runs` child, each `POST /v1/runs:batch` child, `POST /v1/runs` and the gRPC `Run` and `SpawnRunBatch` requests take an optional `idempotency_key` (1 to 200 characters of letters, digits and `: . _ -`). A second request with the same key, from the same tenant and user, starts nothing. It is answered with the run the first request started, with `deduplicated: true`:

- In `detach` mode it returns that run's ids and its current status.
- In `join` mode, and on `spawn_run`, it waits for that run to end and returns its result, read from the run's row. The text is the stored (redacted) answer and `limits` is absent. A `spawn_run` with no `timeout_ms` (and no operator default) waits at most the server's join bound, `LOOMCYCLE_BATCH_JOIN_TIMEOUT` (default `1h`), then reports the run as it is: `running`, its ids, and an `error` saying the join timed out and the run goes on.
- On the streaming surfaces (`POST /v1/runs`, gRPC `Run`) the response is the existing run's stream: the `session` and `agent` frames a fresh run sends, the `agent` frame carrying `deduplicated: true`, then the run's events from its first, ending when the run does. Closing the stream does not stop the run.
- A timeout on such a call ends the wait only. The run was not started by this call, so it is not cancelled, and it is reported as `running`. A `join` batch always has such a timeout: its `timeout_ms`, or else the server's join bound (see "Bounding a batch join" below).
- A run that is waiting for a person (parked for input, or held for review) is returned at once as `running`.

The request body is not compared: the same key with a different prompt still returns the first run, so build the key from what makes the work distinct. A key is refused on a continuation (`session_id`), on a configured run, and when two children of one batch share it. It lives as long as the run's session is retained, and travels with a paused run through a snapshot.

**A team walk takes the key too.** `teamdef` `op=run` takes `idempotency_key` with the same grammar and the same owner (tenant and user). A second start with the key starts nothing and is answered with the walk that holds it, with `deduplicated: true`: its `run_id` and `status`, and its `final_state` and `final_output` once it has ended. Three things differ from a run:

- A retry never waits. A walk still running is returned at once as `running`, whether or not the start asked to wait.
- The answer has no `steps`. Read them with `list_walk_steps`, which works while the walk runs and after.
- A run's key and a walk's key are held apart, so one key may name a run and a walk.

It is refused with `board_chunk_id` (a board-bound walk resumes its stored position, so starting it again is already safe).

**Skipping a busy provider at start: `routing`.** `spawn_run` and each `spawn_runs` child take an optional `routing` object — the run's own `routing:` block (`queue_aware`, `switch_after_ms`), as on `POST /v1/runs` and the gRPC `Run` request. It replaces the agent's block whole for that run (`{}` turns queue-aware routing off) and chooses only among the candidates the agent's definition declares. `queue_aware` on an agent or a run pinned to a provider or model, or a negative `switch_after_ms`, is a tool error naming the field; an agent with `allow_overrides: false` refuses it like any other per-run override. See CONFIGURATION.md, "Per-agent `routing:`".

**Bounding a run's lifetime: `max_wall_seconds`.** `spawn_run`, each `spawn_runs` child, each `POST /v1/runs:batch` child, `POST /v1/runs` and the gRPC `Run` and `SpawnRunBatch` requests take an optional `max_wall_seconds` (0 or absent = no bound; at most 30 days). It works for any agent, model-driven or code-js.

- Past the limit the run is cancelled, with everything it started, and ends `cancelled` with `stop_reason: "wall_limit"`.
- Waits count, including an interactive run's time parked for input. Time the runtime is paused does not.
- It belongs to the run, not to the call. It is the time bound for a `detach` child, where `timeout_ms` is refused, and it holds after the caller has gone.
- It survives a restart: the limit is in the run's `spec`, and a resumed run is charged the lifetime it had already used.
- A sub-agent takes no limit of its own from it; it ends because its parent's cancel reaches it.
- A run reads its own limit with `Context op=self`: `run_budget.wall_limit_ms` and `wall_elapsed_ms`.

**Bounding a batch join: `timeout_ms` and the server's join bound.** A `join` batch (`spawn_runs`, `POST /v1/runs:batch`, gRPC `SpawnRunBatch`) never waits forever. Its wait is bounded by the request's `timeout_ms` when set, and otherwise by the operator's `LOOMCYCLE_BATCH_JOIN_TIMEOUT` (a Go duration, default `1h`; `0` = no server bound, so only the caller's own deadline or disconnect ends the wait). The two differ in what happens to a child still going when the bound passes:

- **`timeout_ms`**: the batch's own unfinished children are cancelled, recorded `cancelled`, and their `error` says the join timed out.
- **The server's bound**: the join only stops waiting. The batch's own children keep running and come back with their current status (`running`, or `queued` while they wait for a run slot), their `run_id`, `session_id` and `agent_id`, and an `error` saying the join timed out and the run goes on. Read or stream them by `run_id`.
- **A child joined to an existing run by `idempotency_key`** is never cancelled, under either bound, because another request started it. It comes back with that run's current status and `deduplicated: true`.
- A child that had not been admitted when the bound passed is not started, and comes back `cancelled` with no ids.

Children that finish inside the bound are reported as before. The reason for an unfinished child is in the existing `error` field; there is no new field.

**No-trace runs: `retention`.** `spawn_run`, each `spawn_runs` child, each `POST /v1/runs:batch` child, `POST /v1/runs` and the gRPC `Run` and `SpawnRunBatch` requests take an optional `retention`. `"none"` makes the run a no-trace run: what it says is returned to the caller and stored nowhere. The agent's definition or the caller's token can also make a run no-trace, and the strictest wins. Such a run cannot be interactive, continued, compacted or retuned (`retention_none_unsupported`). See `docs/CONFIGURATION.md`, "No-trace runs".

**Reading what a run was started for: `metadata`.** The single-run read (`get_run`, `GET /v1/runs/{run_id}`, `GET /v1/agents/{agent_id}`, gRPC `GetRun` and `GetAgent`) returns the run's `metadata` in its `spec`, to whoever may read the run. It is the metadata its caller sent, or its webhook's or schedule's own; what a webhook took from a payload is not in it. Secrets the server knows are masked. Metadata over 16 KiB is not kept, and `spec.metadata_omitted` says so. A no-trace run keeps none, a listing leaves `spec` out, and a run started by an older loomcycle has none. It is for reading only: a continuation still sends its own. A sub-agent's run has none of its own: read the root run, which an MCP server can be sent as `${run.root_run_id}`.

A code-js run's `run_timeout_seconds` is a different bound: active time only, waits excluded. A code-js run that outlives the operator's `providers.code-js.options.max_wall_seconds` still ends `failed` with `code_agent_wall_limit`; only the per-run `max_wall_seconds` ends a run `cancelled` / `wall_limit`.

A blocking spawn now reports how its run really ended. A run cancelled from outside (`cancel_run`, or its own `max_wall_seconds`) was reported `completed` by `spawn_run` and by a joined batch; it is reported `cancelled`, as its row says.

**A team's own channels: `list_team_channels`, `peek_team_channel`, `release_team_channel`.** A channel a team declares under `local.channels` is written and read only from inside the team: `list_channels` never shows it, and `peek_channel` refuses it by its stored name and by `./name`. These tools are how the person who runs the team sees it, and how they let a held message through.

- `list_team_channels {team}` returns each channel's definition, which version declares it (`declared_in`: `active`, `inactive` or `retired`) and its counts: `message_count`, `held_count`, `awaiting_hooks_count`.
- `peek_team_channel {team, name}` returns its messages and advances no cursor, so the team still reads every one. Its `next_cursor`, passed as `from_cursor`, reads only what came after. Held messages are counted by the list, not shown by the peek.
- The team is resolved in the caller's tenant. An unknown team, or one in another tenant, is not found.
- A member's token needs `channel:read` for the list and the peek, as `peek_channel` does, and `channel:publish` for a release; a tenant operator's token implies both. The HTTP routes ask the same.
- A user-scoped channel is read at the caller's own user. `user_id` reads another user's only for a caller who may read any user's channel. The list's counts for such a channel are summed over every user.
- A channel only a retired version declares is still listed and readable: its messages belong to the team, not to a version.
- `release_team_channel {team, name, count?}` delivers the oldest held messages on a channel that holds (`count` defaults to 1, at most 1000) and answers `released` (message ids), `released_count` and `still_held`. With nothing held it releases nothing and says so. `user_id` works as for the peek. It works whether or not the active version still declares `hold`, so a message held under an earlier version is never stranded.
- There is no publish, ack or purge for a team's own channel from outside the team.

The same three are `GET /v1/_teamdef/{team}/channels`, `GET /v1/_teamdef/{team}/channels/{name}/peek` and `POST /v1/_teamdef/{team}/channels/{name}/release` over HTTP, `ListTeamChannels` / `PeekTeamChannel` / `ReleaseTeamChannel` over gRPC, `listTeamChannels` / `peekTeamChannel` / `releaseTeamChannel` in the TS client and `list_team_channels` / `peek_team_channel` / `release_team_channel` in the Python client.

### Recoverable deletes (RFC HW)

The `document` tool's `delete_document` and `delete_chunk` keep what they delete for the operator's window; `list_deleted` shows it (with the time left and the space it holds) and `restore_document` brings it back. Off-run, the scope's owner, the tenant's operator and the admin restore; an operator's `delete_document` with `purge: true` removes at once. The `memory` tool keeps one previous value per key the same way: `get` with `previous: true` reads it and `restore` swaps it back (see [TOOLS.md](tools/memory.md#previous-values-and-restore-rfc-hw)). `restore` answers without the value. `register_agent` takes `restore_scopes`, the scopes a run of the registered agent may restore in, held to the caller's own grant like its other grants. See [DOCUMENTS.md](documents/delete-copy-move.md#deleting-and-restoring-rfc-hw).

The `document` tool's `take_release` records a set of documents (`under_path` or `document_ids`) as a named, immutable release, refused whole when the caller may not read every document of it; `list_releases` and `get_release` read the headers; `release_snapshot` reads one release in `graph_snapshot`'s shape, paged by whole documents; `get_chunk`, `get_document` and `export_md` take `release` to read one chunk, one document or its Markdown as the release recorded it; `release_diff` compares two releases, or one with the live documents (`to_release: "current"`), matching documents, chunks and statements by id; none of them writes, and a release the caller may not read in full is answered as missing; and `delete_release` removes one (off-run, the scope's owner, the tenant's operator and the admin). A release is never pruned on its own; the operator's `storage.document_releases` limits refuse a take instead. `register_agent` takes `release_scopes`, the scopes a run of the registered agent may take and delete releases in, held to the caller's own grant like `restore_scopes`. A complete take publishes `{release_id, name, root_path, scope, actor}` on the scope's system-published `documents/released` channel. The operator's `delete_document` with `purge: true` takes `purge_releases: true` to redact the document from every release of the scope; a subject erasure redacts bound subjects' documents from the releases of the tenant and agent scopes.

### The `outboundwebhookdef` tool: endpoints agents may call

`outboundwebhookdef` manages a tenant's outbound webhooks: remote endpoints that agents call through the `Webhook` tool, or that a channel delivers its messages to, with a credential the agent never sees. It is the same operation as `POST /v1/_outboundwebhookdef`.

Its operations are `create`, `fork`, `get`, `list`, `promote`, `retire`, `delete`, `test` (sends one real request) and `deliveries` (the queued deliveries of one webhook, never a body or a parameter). It is for tenant operators and admins.

A definition names credentials as `$cred:<name>` and never holds a value; store the value first with `credentialdef`, with `allowed_urls` covering the webhook's URL. The full description is [Outbound webhooks](OUTBOUND_WEBHOOKS.md).

## Single-runtime invariant: embedded vs thin-client (`--upstream`)

**Never run two loomcycle runtimes against the same state.** A runtime owns the providers, scheduler, sweepers, and an *in-process event bus* that wakes blocked runs (e.g. an agent parked on `Interruption.ask`). Two runtimes sharing one `./data` each have their own bus, so a signal raised on one — a resolved interruption, a cancel — never reaches a run owned by the other: the state row flips, but the agent never wakes. That two-runtime topology is the root of the cross-process interruption hang and the "wedged session" failures.

So there's exactly **one** authoritative runtime per state, and `loomcycle mcp` runs one of two ways:

- **embedded** — `loomcycle mcp --config loomcycle.yaml`. One process that is *both* the runtime and the MCP server. A single process → a single bus → the cross-process problem can't arise. Use this when the MCP server *is* your loomcycle (a laptop, a dev box).
- **thin client** — `loomcycle mcp --upstream http://127.0.0.1:8788` (bearer via `LOOMCYCLE_MCP_UPSTREAM_TOKEN`). Runs as a stdio↔`/v1/_mcp` proxy to an **already-running** runtime and boots **no runtime of its own**. Every call — including `interruption_resolve` — lands on the runtime that owns the run, so it wakes correctly. This is the supported way to add an MCP surface next to a running server or a multi-replica cluster (point `--upstream` at any replica or the load balancer). The proxy returns a clean JSON-RPC error (never hangs) only after self-recovery is exhausted.

> **`--no-http` was removed (v0.23.0).** It only muted the listener while still booting a *full second runtime* — the anti-pattern this whole section replaces. Use `--upstream` (thin client) to add an MCP surface next to a runtime, or plain `loomcycle mcp` for a standalone single-host runtime.

### Connection self-recovery

Claude Code (and MCP hosts generally) **never auto-reconnect a stdio server** — if the proxy surfaces a recoverable fault, you'd have to reload plugins / relaunch. So the proxy owns 100% of recovery and transparently heals the connection so tools keep working across:

- **an idle-reaped keep-alive socket** (the "connection lost a few minutes after the last tool call" symptom — the runtime's HTTP server closes idle connections after 120s). The proxy uses a sub-120s `IdleConnTimeout` so it reopens *before* the server closes, and retries on a fresh connection if one still goes stale.
- **an upstream restart** — a connection refused/reset during the restart window is retried with bounded backoff, and the invalidated session is re-handshaked (replay `initialize` → fresh `Mcp-Session-Id`) then the frame is retried. All single-flighted; the client never sees it.
- **a stalled upstream** — a `ResponseHeaderTimeout` bounds the wait for response *headers* (a streaming `spawn_run` still holds its body open for the whole run) so a hung upstream can't wedge a frame forever.

The bounds are fixed: 60 s for the upstream's response headers before the frame is treated as a transport error, and 5 reconnect attempts after one (immediate, then 500ms → 1s → 2s → 4s backoff).

`loomcycle doctor` WARNs (it doesn't FAIL) when the configured listen address is already in use — that usually means a runtime already owns this state; add an MCP surface with `--upstream`, don't start a second runtime.

## Authentication & tenant confinement (`--upstream`)

The embedded `loomcycle mcp` (stdio) is process-local operator-trust — whoever launched it has full authority, no bearer involved. The thin client is different: it speaks to a running HTTP runtime over `/v1/_mcp`, which is bearer-authed.

- **The bearer is `LOOMCYCLE_MCP_UPSTREAM_TOKEN`** (falls back to `LOOMCYCLE_AUTH_TOKEN`). The proxy forwards it verbatim on every upstream request, so the session authenticates as **that token's principal** — its `(tenant, subject, scopes)` resolved from the token, never the wire.
- **A `substrate:tenant` bearer works (RFC AG).** The `/v1/_mcp` route gate is `substrate:tenant`: a tenant token may open a session, and everything it does is confined to its own tenant — its `agentdef`/`skilldef`/… authoring stamps its tenant, its `memory`/`path`/`document`/`channel` data is keyed under its `(tenant, user)`. User-scoped tools (`document`/`memory`/`path`) key on the bearer's `subject`, so an MCP thin client and the Web UI that authenticate as the *same* principal see the *same* data.
- **Admin-only meta-tools are withheld from a non-admin session.** Token minting (`operatortokendef`), runtime admin (`pause_runtime`/snapshots/…), and cross-scope `list_channels` are runtime-global with no tenant dimension — a `substrate:tenant` session never *sees* them in `tools/list` and is refused (`-32001`) on `tools/call`. A `substrate:admin` bearer sees + may call the full set.
- **Narrower tokens open a session too, and see less.** A tenant member's token reaches `/v1/_mcp` whatever scopes it holds, and an isolated `substrate:user` token is admitted to manage its own credentials. Each tool is then gated on the token's scopes — see *What a token may call* below.

So you can hand a downstream tenant a narrow `substrate:tenant` token and let it drive its own confined MCP session — no admin token required, no cross-tenant reach.

### What a token may call

Since v1.107.0 an MCP session is held to its token's scopes the same way the HTTP API and gRPC are. Which tools a session lists and may call depends on the token:

| Token | Tools |
|---|---|
| No bearer (embedded stdio, or a runtime with no authentication configured) | All of them. |
| `substrate:admin`, including the legacy `LOOMCYCLE_AUTH_TOKEN` | All of them. |
| `substrate:tenant` | The tenant-confinable tools: everything except token minting, runtime pause/resume/state, `resolve_probe`, the snapshot tools and `list_channels`. It satisfies every scope in the next table. |
| A member token (no `substrate:admin` or `substrate:tenant`, and not isolated) | The tenant-confinable tools, minus those whose scope in the next table it does not hold. |
| An isolated `substrate:user` token | `credentialdef` for its own user-scope credentials, `authz` and `evaluation` about itself, and `calc`. |

These tools need a scope of their own:

| Tool | Scope |
|---|---|
| `spawn_run`, `spawn_runs`, `cancel_run`, `compact_run`, `retune_run`, `review_run`, `configured_run`, `interruption_resolve` | `runs:create` |
| `get_run`, `list_runs`, `list_walks`, `list_walk_steps`, `stream_walks`, `stream_user_run_states` | `runs:read` |
| `delete_run_tree` | `runs:delete` (a member token has it only if it was granted at mint) |
| `publish_channel`, `ack_channel` | `channel:publish` |
| `subscribe_channel`, `peek_channel` | `channel:read` |
| `decision` | `runs:create` (it spends tokens) |
| `walk_group` | per operation: `set` and `delete` need `substrate:tenant`; `list` needs none, so every member reads how many walks run and wait |
| `retention_override` | `substrate:tenant` (an admin or a tenant operator; a member may not) |
| `telemetry` | `substrate:tenant` (an admin or a tenant operator; where the tenant's traces and metrics go, with which of its credentials, is not a member's call) |
| `modelconfig` | `substrate:tenant` (an admin or a tenant operator; which provider sees the tenant's text, and at what price, is not a member's call) |
| `crypto` | `substrate:tenant` (a member may not: decrypting with the tenant's keys would let it read whatever the tenant sealed) |
| `ontology` | `substrate:tenant` (an admin or a tenant operator; which of two subjects survives a merge (`op: merge_subjects`), and which user a subject is (`op: bind_principal`), are not a member's call; a release (`op: releases`, `op: release_diff`) keeps text an edit or an erasure removed from the ontology, so a member does not read one; the rename job (`op: job`, `op: resume_job`) rewrites rows in every scope of the tenant; a lens map refit (`op: refit_lens_map`) rewrites the tenant's map; a rollback (`op: rollback`) rewrites its vocabulary) |
| `teamdef` | per operation: `run` and `cancel` need `runs:create`, `poll` needs `runs:read`; the other operations need none |
| `scheduledef`, `webhookdef` | per operation: `create`, `fork`, `add_hook`, `remove_hook` and `retire` with `retired: false` need `runs:create`, because the trigger starts runs; the other operations need none |
| `workspace` | `runs:create`, and for a member an access-control list that allows `invoke` on `mcp-tool:workspace`: it runs commands on a workspace worker, so a tenant operator grants it explicitly (off unless the operator sets `workspace.mcp.enabled`) |

`review` needs no scope by name: a member reaches it, as it reaches the review routes, and each statement it rules asks the member's access-control `review` grant (an operator's `write`); a member holding `review` nowhere is refused `forbidden`. With `scope: "user"`, `scope_id` names another subject's user documents — an admin's or a tenant operator's reach, never a member's; `op: rulings` shows a member only its own rulings. `op: apply_policy` is refused `forbidden` to any member: applying the policy is an operator's act.

The remaining tenant-confinable tools have no scope of their own: the definition tools, `register_agent` / `unregister_agent` / `list_agents`, `memory`, `channel`, `path`, `document`, `history`, `evaluation`, `context`, `identity`, `erasure` and `calc`. `list_agents` shows a tenant's session the operator's own agents and those made with `register_agent` in its tenant or in the shared tier (registered with no tenant); an admin session sees every tenant's registrations. It lists at most 200 registered agents, newest first. It leaves out the agents a tenant created with `agentdef`, and it lists the operator's own even where an access rule refuses the caller a run of them.

`calc` is a pure function here — its `from` and `to` (data by reference) need a run, so its schema leaves them out and it reads and writes nothing in the deployment — so every token reaches it, an isolated `substrate:user` token included, with one exception: a token limited to certain agents may call only the run tools, and `calc` is not one. Each call takes one from the token's run rate, as `crypto` does; past it the call is a failed, retryable tool result that says when to retry. Its HTTP twin is `POST /v1/_calc` and its gRPC twin the `Calc` RPC: the same callers, the same charge and the same answers (see [CALC.md](CALC.md#calc-outside-a-run-mcp-http-and-grpc)).

A tool the token may not call is left out of `tools/list`, and a call to it is refused with `-32001`, naming the scope it needs. `teamdef`, `scheduledef` and `webhookdef` stay listed for a member; an operation it may not run is refused the same way, naming the operation and the scope. So a tool that is "missing" from a session is usually a scope, not a broken runtime. A token minted with `runs:create` alone can start a run and cannot read it back; mint `runs:create` and `runs:read` together for day-to-day use.

### Access-control management tools

Four meta-tools manage access control — user groups, access-control lists (rule lists of allow and deny rules), the bindings that apply a list to a user, group, token or tenant, and the questions those rules answer. Each is the twin of an HTTP surface and of a gRPC RPC, and all three call one implementation, so a session gets exactly the answer the HTTP API gives.

| Tool | Ops | HTTP twin | Who may call it |
|---|---|---|---|
| `groupdef` | `list`, `get`, `effective`, `create`, `delete`, `add_member`, `remove_member` | `/v1/_groups*` | `substrate:tenant` or admin |
| `acldef` | `create`, `update`, `put`, `get`, `list`, `retire`, `validate`, `catalog`, `names` | `POST /v1/_acldef`, `GET /v1/_acldef/names` | `substrate:tenant` or admin |
| `aclbinding` | `list`, `create`, `delete` | `/v1/_aclbinding*` | `substrate:tenant` or admin |
| `authz` | `evaluation`, `evaluations`, `explain`, `simulate` | `POST /v1/_authz/*` | any token, about itself — a member and an isolated `substrate:user` token included |

The arguments are the HTTP body plus `op`; `tenant` is an admin's focus on another tenant and is ignored for anyone else. A member session neither lists nor may call `groupdef`, `acldef` or `aclbinding` (`-32001`, naming `substrate:tenant`). Past the tool gate, each operation asks the caller's own access-control rules its question — a list write needs `author def:acl/<name>`, so a tenant operator bound to a deny on authoring lists is refused with `acl_denied` here as on HTTP and gRPC, and retiring a binding, deleting a group or removing a member asks `retire def:acl/<name>` of each list it carries. `authz` asks about the session's own principal; naming another `subject` needs a tenant operator. A refusal is `isError` with the HTTP error body (`{"code": …, "error": …}`). Every write is audited and takes effect on the next request on every replica. The lists include config-declared entries, marked `"source": "config"` and read-only; `effective` lists every user a group holds through its nested groups.

The same operations are on the command line as `loomcycle acl` (groups, policies, bindings, check, explain, simulate).

## Quickest path — `loomcycle mcp install`

`loomcycle mcp install` prints copy-paste-ready snippets for both Claude Code (CLI) and Claude Desktop (Mac app). It auto-detects whether you have Docker, Homebrew, or a direct binary installed and chooses the lowest-friction transport:

```sh
loomcycle mcp install
```

This prints:

```
Transport: docker
Config:    ~/.config/loomcycle/loomcycle.yaml

── Claude Code (CLI) ───────────────────────────────────────
Register the server (one command):

  claude mcp add-json loomcycle '{"command":"docker","args":["run","--rm","-i", ...]}'

Verify it loaded:

  claude mcp list

── Claude Desktop ──────────────────────────────────────────
Edit your claude_desktop_config.json:

  ~/Library/Application Support/Claude/claude_desktop_config.json

Paste this entry under the top-level "mcpServers" object:

  "mcpServers": {
    "loomcycle": { ... }
  }
```

Flags:

| Flag | Default | Purpose |
|---|---|---|
| `--transport docker\|brew\|binary` | auto-detect | Override the auto-detected transport |
| `--config <path>` | `~/.config/loomcycle/loomcycle.yaml` | Which loomcycle.yaml the MCP server should use |
| `--server-name <name>` | `loomcycle` | Name under which the server registers (useful for running multiple instances, e.g. `loomcycle-prod` vs `loomcycle-staging`) |
| `--docker-image <image>` | `denngubsky/loomcycle:latest` | Pin to a specific image tag |
| `--json` | off | Print just the JSON snippet — useful for piping into `jq` or scripts |

`loomcycle mcp install` never writes to your Claude config file — it prints what you should paste/run, you decide where it goes. Auto-merging into someone else's JSON config is a foot-gun.

## Manual setup

If you'd rather copy-paste from this doc instead of running the install command, pick your transport below.

### Option 1: Docker (recommended for Claude Desktop users)

The Docker image (`denngubsky/loomcycle`, multi-arch since v0.11.2) handles env-var passthrough cleanly via `-e` flags. This is the lowest-friction path if you already have Docker installed.

**Claude Code (CLI):**

```sh
claude mcp add-json loomcycle '{
  "command": "docker",
  "args": [
    "run", "--rm", "-i",
    "-v", "'"$HOME"'/.config/loomcycle:/etc/loomcycle:ro",
    "-e", "ANTHROPIC_API_KEY",
    "-e", "OPENAI_API_KEY",
    "-e", "DEEPSEEK_API_KEY",
    "-e", "GEMINI_API_KEY",
    "-e", "LOOMCYCLE_AUTH_TOKEN",
    "denngubsky/loomcycle:latest",
    "mcp", "--config", "/etc/loomcycle/loomcycle.yaml"
  ]
}'
```

**Claude Desktop:** open `claude_desktop_config.json` (path below) and add this under `"mcpServers"`:

```json
{
  "mcpServers": {
    "loomcycle": {
      "command": "docker",
      "args": [
        "run", "--rm", "-i",
        "-v", "/Users/YOU/.config/loomcycle:/etc/loomcycle:ro",
        "-e", "ANTHROPIC_API_KEY",
        "-e", "LOOMCYCLE_AUTH_TOKEN",
        "denngubsky/loomcycle:latest",
        "mcp", "--config", "/etc/loomcycle/loomcycle.yaml"
      ],
      "env": {
        "ANTHROPIC_API_KEY": "sk-ant-...",
        "LOOMCYCLE_AUTH_TOKEN": "..."
      }
    }
  }
}
```

> Claude Desktop spawns MCP servers with a sparse environment, so you must populate the `env` object with concrete values (or use the Docker `-e` passthrough by exporting them globally on your system). Claude Code (CLI) inherits the parent shell's env, so plain `-e KEY` (no value) works for CLI users.

### Option 2: Homebrew-installed binary

If you've installed loomcycle via `brew install denn-gubsky/loomcycle/loomcycle`, the binary is on your `$PATH`:

```sh
claude mcp add-json loomcycle '{
  "command": "loomcycle",
  "args": ["mcp", "--config", "'"$HOME"'/.config/loomcycle/loomcycle.yaml"]
}'
```

Same env caveat as above for Claude Desktop — populate `"env"` with concrete values, OR wrap with a shell script that sources your `.env` before exec-ing the binary (see [`loomcycle-mcp.sh`](../loomcycle-mcp.sh) in the repo for a reference wrapper).

### Option 3: Direct binary

If you've downloaded a release tarball or built from source:

```sh
claude mcp add-json loomcycle '{
  "command": "/absolute/path/to/loomcycle",
  "args": ["mcp", "--config", "/absolute/path/to/loomcycle.yaml"]
}'
```

## Config file locations

Claude Desktop's `claude_desktop_config.json` location is platform-specific:

| Platform | Path |
|---|---|
| macOS | `~/Library/Application Support/Claude/claude_desktop_config.json` |
| Linux | `~/.config/Claude/claude_desktop_config.json` |
| Windows | `%APPDATA%\Claude\claude_desktop_config.json` |

Claude Code (CLI) stores MCP server registrations differently — use `claude mcp list` to see what's registered, `claude mcp remove <name>` to unregister.

## Verify

After registering:

```sh
# Claude Code
claude mcp list           # should show 'loomcycle' (and any others)

# Or check that loomcycle's meta-tools are visible inside a Claude session:
claude                    # start a chat
> /mcp                    # lists connected MCP servers + tool counts
> use the spawn_run tool from loomcycle to ...
```

Claude Desktop: restart the app after editing the JSON. Open the Settings → Developer panel; loomcycle should appear with a green dot.

## Running multiple instances side-by-side

`--server-name` lets you register multiple loomcycle instances against the same MCP client. Common case: one for staging, one for production, each pointing at a different `loomcycle.yaml`:

```sh
loomcycle mcp install --server-name loomcycle-staging \
  --config ~/.config/loomcycle/staging.yaml | tee /tmp/staging.snippet

loomcycle mcp install --server-name loomcycle-prod \
  --config ~/.config/loomcycle/prod.yaml | tee /tmp/prod.snippet
```

Each `add-json` call uses a distinct server-name so both register cleanly. Note this registers instances against **distinct states** (separate `loomcycle.yaml` / data dirs) — that's fine. To point an MCP client at an *already-running* runtime instead of starting another one, use the thin client (`--upstream`); see the single-runtime invariant above.

## What if loomcycle.yaml uses ${...} env-var placeholders?

MCP clients spawn servers with **sparse environments by design** — they don't inherit your interactive shell. If your `loomcycle.yaml` has lines like:

```yaml
providers:
  anthropic:
    api_key: ${ANTHROPIC_API_KEY}
```

…the `${ANTHROPIC_API_KEY}` expansion will fail because no `ANTHROPIC_API_KEY` is set in the spawned process.

**Three ways to fix this:**

1. **Docker `-e` flags** (recommended). The Docker transport propagates each named env var from the parent shell, no per-client env config needed (Claude Code only — Claude Desktop still needs concrete values in `env`).
2. **Concrete values in the MCP client's `env`.** Edit your `claude_desktop_config.json` and paste the actual API key into the `env` object. Token is then stored in plaintext in the config file — set the file's mode to `chmod 600` and treat it like an SSH private key.
3. **Wrap with a shell script.** See `loomcycle-mcp.sh` in the repo root: it sources `.env.local`, then exec's `loomcycle mcp`. Register the wrapper's path as the `command` instead of the bare binary.

## Troubleshooting

| Symptom | Likely cause |
|---|---|
| `claude mcp list` shows loomcycle as red / not connected | spawn failed — try running the command from your terminal manually; check stderr for missing env vars or config-file path issues |
| Tools listed but every call returns "no provider configured" | API key env vars not reaching the MCP server process; use Docker `-e` or populate the client's `env` block |
| `mcp__loomcycle__spawn_run` not in tool list | server registered under a different name (`--server-name`); MCP tool names are namespaced by server name. A tool provided through the Claude Code plugin is named `mcp__plugin_loomcycle_loomcycle__spawn_run`. If only some tools are missing, the token may not call them — see *What a token may call* |
| Hangs on first call after a fresh install | loomcycle is downloading provider catalog data on first run; subsequent calls warm |
| Claude Desktop config validates but the server never shows up | restart Claude Desktop fully (not just close the window — Quit from the menu bar) |

## Related docs

- [`MCP_INTEGRATION.md`](MCP_INTEGRATION.md) — consumer side: loomcycle's agents calling external MCP servers
- [`ARCHITECTURE.md`](ARCHITECTURE.md) — request flow, where the MCP server fits in the binary
- [`assets/architecture-connector.png`](assets/architecture-connector.png) — the Connector interface and how MCP/gRPC/CLI consumers dispatch through it
