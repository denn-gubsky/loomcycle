# Deleting and not keeping runs

[All configuration pages](../CONFIGURATION.md)

## Deleting a run tree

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
             "interrupts": 0, "evaluations": 1, "memory_pending": 0, "review_verdicts": 0, "trace_index": 2},
  "kept": {"usage_ledger": "kept by design: ..."},
  "not_reached": [
    {"name": "snapshots", "count": 0, "reason": "..."},
    {"name": "retention_exports", "reason": "..."},
    {"name": "derived_facts", "count": 4, "reason": "..."}
  ]
}
```

## No-trace runs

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

### Debugging a no-trace agent: a timed override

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
