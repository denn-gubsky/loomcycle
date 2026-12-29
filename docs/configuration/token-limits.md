# Limiting tokens and agents

[All configuration pages](../CONFIGURATION.md)

## Limiting a token to certain agents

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

### Granting the speech routes

A chat bridge's user token is limited to the bridge's agent, but the bridge also needs to transcribe that person's voice notes and read replies aloud as that person, so the usage is billed to them (RFC GA), to put the files the person sends into the inbox of the person's own run (RFC HE), and to fetch the files the person's runs kept for them (RFC HS). A token with an `agents` list may be granted these off-run **surfaces** as well:

| Surface | Opens |
|---|---|
| `speech` | `POST /v1/audio/speech` and `GET /v1/_speech` |
| `transcription` | `POST /v1/audio/transcriptions` and `GET /v1/_speech` |
| `inbox_put` | `PUT /v1/runs/{run_id}/inbox/{name}` and the gRPC `PutInboxFile`, into a run the token's own subject started ([Putting a file into a run's inbox](run-inbox.md#putting-a-file-into-a-runs-inbox)) |
| `volume_files` | `GET`/`HEAD /v1/volumes/{volume}/files/{path}` and the gRPC `DownloadVolumeFile`, a file the token's own subject wrote ([Downloading a file of a volume](run-inbox.md#downloading-a-file-of-a-volume)) |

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

## Locking a token's per-run settings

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

## Locking an agent's per-run settings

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

### Asking which settings a run may set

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

## Limiting how often a token starts runs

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

## Strict token budgets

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
- **It is the same counter as the default mode**, so the same limits hold: exact on one replica, best effort across several. Each replica counts its own calls at once and re-reads the shared usage ledger every minute for the others', so a budget can be passed by what the other replicas spent in about the last minute. The budgets themselves reach every replica within a minute of being written, too. On Postgres the upgrade that adds the usage ledger's time index (migration 0196) holds back ledger writes while it builds the index; on a large ledger, run `CREATE INDEX CONCURRENTLY IF NOT EXISTS token_usage_ts ON token_usage (ts);` before upgrading and the migration does nothing. If that command fails or is cancelled it leaves an invalid index, which the migration's `IF NOT EXISTS` accepts: drop it (`DROP INDEX token_usage_ts;`) and run the command again before upgrading. On one replica, a counter that could not be loaded at boot refuses nothing.
- **Not covered:** a compaction summary and the model calls a tool makes on a run's behalf (an evaluation, a decision, memory consolidation) are not checked one by one. The run's own next call is.
- **A gateway call that ends without a usage report is counted by an estimate**, in either mode: the caller hung up, the provider failed first, or it reported zero. The estimate comes from the size of what was sent and returned and errs high. It counts against the budget and survives a restart, but it is not written to the usage ledger, so `/v1/_usage` and cost reports show only what a provider measured.
- **A run's model call that ends before its usage report is counted by an estimate too**, in either mode: the run or the turn was cancelled while the model was answering, or the provider failed mid-stream before a retry, a fallback or the run's failure. Each such call is counted once. The input is the prompt size the provider had already reported where it reports one early (Anthropic, Gemini), else an estimate from what was sent; the output is estimated from what came back. As for the gateway, it counts against the budget of the run's user and survives a restart, and it is not written to the usage ledger or to the run's own usage.
- **Any value other than `strict` stops the server at boot**, so a misspelled setting cannot leave a deployment unenforced.
