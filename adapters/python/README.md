# loomcycle — async Python client

`loomcycle` is the async Python client for [loomcycle][1]'s gRPC API
(introduced in v0.5.5). As of **v1.1.1 it covers all 42 gRPC RPCs** —
run streaming + continuation, the RFC AI **interactive session**
(`run_input` + `stream_run` + an `interactive=True` flag), batch
fan-out, run compaction, agent metadata + transcript, pause / resume /
state, the snapshot lifecycle, the resolver probe, the full
substrate-def family (incl. RFC AH volume_def), channel publish /
subscribe / peek / ack / await / broadcast, and run-state streaming —
through an ergonomic `LoomcycleClient` class with no need to import
generated protobuf types in your application code.

[1]: https://github.com/denn-gubsky/loomcycle

## Status

- Wraps loomcycle's gRPC server (`LOOMCYCLE_GRPC_ADDR`).
- Async-only (`grpc.aio`). Python 3.9+.
- **Full parity with the gRPC service surface** (42 RPCs).
- The TypeScript adapter (`adapters/ts/`) additionally exposes
  **HTTP-only** operations that have no gRPC RPC — memory-entry admin,
  interruptions, library enumeration, the LLM gateway, whoami /
  list-users, and workspace pages (leases, frames, and a shared or
  persistent FluidUI surface's members, close and persistence, RFC HI and
  RFC IH). Those are not reachable over gRPC and so are not in this
  client; use the HTTP+SSE surface for them. What a run's stream carries
  of them does reach this client: a shared surface's `channel_delivery`
  with `publisher_role` and `acting_for`, and `surface_parked`.
- Production tag: `1.1.1` (42-RPC parity, version-aligned with the
  loomcycle v1.1.x line; ships on the `python-v1.1.1` tag).

## Install

```bash
pip install loomcycle
```

## Quick start

```python
import asyncio
from loomcycle import LoomcycleClient

async def main():
    async with LoomcycleClient(
        target="127.0.0.1:8788",
        auth_token="<LOOMCYCLE_AUTH_TOKEN>",
    ) as client:
        async for ev in client.run_streaming(
            agent="default",
            segments=[
                {
                    "role": "user",
                    "content": [
                        {"type": "trusted-text", "text": "Summarize loomcycle in one sentence."}
                    ],
                }
            ],
        ):
            if ev.type == "text":
                print(ev.text, end="", flush=True)
            elif ev.type == "tool_use":
                print(f"\n[tool_use: {ev.tool_use.name}]", flush=True)
            elif ev.type == "done":
                print(f"\n[done: {ev.stop_reason}]")

asyncio.run(main())
```

## TLS

The default channel is cleartext HTTP/2, fine on a loopback or private link and
nowhere else: the bearer token is sent with every call. For a remote server turn
TLS on:

```python
# System root certificates:
client = LoomcycleClient(target="loomcycle.example.com:443", auth_token=token, tls=True)

# A private CA (PEM bytes); passing root_certificates implies tls=True:
with open("ca.pem", "rb") as f:
    client = LoomcycleClient(target="loomcycle.internal:443", auth_token=token, root_certificates=f.read())
```

The loomcycle gRPC listener itself serves cleartext; terminate TLS in a proxy in
front of it (one that speaks HTTP/2). A bearer token on a cleartext channel to a
non-loopback target raises a `UserWarning`. For other options, such as client
certificates, build the channel yourself and pass `channel=`.

## Capturing the run handle

The gRPC server's first two stream frames are synthetic
registration frames — `LoomcycleClient` swallows them and exposes
the captured IDs via an `on_handle` callback:

```python
from loomcycle import LoomcycleClient, RunHandle

async def main():
    handle: RunHandle | None = None

    def capture(h: RunHandle):
        nonlocal handle
        handle = h
        print(f"agent_id={h.agent_id} session_id={h.session_id} run_id={h.run_id}")

    async with LoomcycleClient(target="127.0.0.1:8788") as client:
        async for ev in client.run_streaming(
            agent="default",
            segments=[...],
            on_handle=capture,
        ):
            ...

    # Use handle.session_id later to continue or read transcript.
```

## API

All methods are coroutine methods on `LoomcycleClient`.

| Method | Returns | Notes |
|---|---|---|
| `run_streaming(agent, segments, ...)` | `AsyncIterator[AgentEvent]` | Server-streams provider events for a fresh run. |
| `continue_session(session_id, segments, ...)` | `AsyncIterator[AgentEvent]` | Continues an existing session. |
| `get_agent(agent_id)` | `dict` | One agent's status + usage. |
| `get_run(run_id)` | `dict` | One run by its run id — `get_agent`'s shape; use it when an agent id names several runs (every walk of a team is `team:<name>`). |
| `cancel_agent(agent_id, reason="")` | `int` | Returns count of agents cancelled (cascades to children). |
| `list_user_agents(user_id, status="", awaited_state=())` | `AgentList` (a `list[dict]`) | `status`: one string (`running`, `completed`, `failed`, `cancelled`, …; `""` = all) or a list of them (a run in any; `["all"]` = all). `awaited_state`: one or more of `channel`, `interrupted`, `review`, `input`, `children` — only running runs blocked on one of those waits; the server reads at most 1,000 running runs and `.truncated` is True when it left some unread. An unknown value raises `InvalidArgumentError`. |
| `list_walk_runs(walk_id, limit=None, cursor=None)` | `dict` | One page of a team walk's runs — its own run and every member, oldest first: `{"agents": [...], "next_cursor": str}`. Pass `next_cursor` back as `cursor`; `""` on the last page. `limit` defaults to 100, at most 1000. |
| `list_walks(labels=None, team=None, statuses=None, tenant=None, limit=None, cursor=None, board_chunk_id=None, board_scope=None)` | `dict` | One page of team walks, newest first, found by the labels they were started with, by team or by status: `{"walks": [...], "next_cursor": str}`. A page can be short; only `next_cursor == ""` is the end. |
| `list_walk_steps(walk_id, limit=None, cursor=None)` | `dict` | What happened at each step of a team walk, in the order the steps ended, while it runs and after: `{"steps": [...], "recorded", "next_cursor", ...}`, each step with the transition taken and its `members`, their answers and `verdicts`. `limit` defaults to 50, at most 200; a page also ends when its texts reach 1 MiB, so only `next_cursor == ""` is the end. |
| `list_walk_groups(tenant="")` / `set_walk_group(name=, max_running=, tenant="")` / `delete_walk_group(name=, tenant="")` | `list[dict]` / `dict` / `None` | How many team walks of a group run at once, and how many run and wait now. Every member lists; the writes are an operator's. A group with walks is not deleted (`reason` `walk_group_in_use`). A team names its group in `walk_limit`; a start over the number is `queued`, or with `"admission": "reject"` raises `SubstrateToolRefusedError` with `reason` `walk_limit`. |
| `stream_walks(labels=None, team="", walks_only=False, tenant="")` | `AsyncIterator[dict]` | Watch many team walks at once: `open`, then `event` per transition, `gap` where events were lost (list the walks again on `open` and `gap`) |
| `list_child_runs(parent_run_id, limit=None, cursor=None)` | `dict` | One page of a run's direct children (the runs it started itself), of every status, oldest first, paged like `list_walk_runs`. Not the run itself, and not its grandchildren. |
| `get_transcript(session_id)` | `list[dict]` | Persisted event log; `payload` is raw JSON bytes. |
| `health()` | `dict` | Liveness + build info. Unauthenticated. |
| `get_config()` | `dict` | v1.38.0 — instance configuration: build identity, the feature matrix, and the live provider/model/search cascade with `active`/`selected`. `view` names the disclosure level (`authenticated` or `admin`; the HTTP surface's narrower `public` level does not exist over gRPC, which authenticates before dispatch). |
| `hook_def(input)` | `dict` | Reusable hook definitions (create / fork / get / list / promote / retire / verify / delete). An agent attaches hooks in its own definition. |
| `close()` | `None` | Idempotent. Use `async with` to do this automatically. |
| `pause_runtime(timeout_ms=0)` | `dict` | v0.8.18 — quiesce the runtime. Returns `{status, duration_ms, force_cancelled_count, paused_runs_count, warnings}`. |
| `resume_runtime()` | `dict` | v0.8.18 — release the quiesce. Returns `{status, resumed_run_count, warnings}`. |
| `get_runtime_state()` | `dict` | v0.8.18 — current state. Returns `{status, paused_at, paused_run_count, snapshots_count}`. |
| `create_snapshot(description="", include_history=False, since_ts=None, max_bytes=0)` | `dict` | v0.8.18 — capture running-state JSON envelope. |
| `list_snapshots()` | `list[dict]` | v0.8.18 — metadata only; up to 200 most-recent. |
| `get_snapshot(snapshot_id)` | `dict` | v0.8.18 — full envelope including `json_content` bytes. |
| `export_snapshot(snapshot_id)` | `dict` | v0.8.18 — canonical bytes via `raw_json` for streaming consumers. |
| `restore_snapshot(snapshot_id=..., raw_json=..., include_history=False)` | `dict` | v0.8.18 — exactly one of `snapshot_id` / `raw_json`. Per-section counters returned. |
| `delete_snapshot(snapshot_id)` | `bool` | v0.8.18 — idempotent; returns True. |
| `spawn_run_batch(spawns, mode="join", timeout_ms=0)` | `dict` | v0.8.0 — spawn up to 32 runs concurrently (RFC Y); index-aligned `{spawned, results}`, per-child failures in-envelope. |
| `compact_run(run_id, reason="")` | `dict` | v0.8.0 — summarize a parked run's context. `{run_id, compacted, before_tokens, after_tokens, applied}`. |
| `delete_run_tree(run_id="", session_id="")` | `dict` | Permanently delete a run and every run it spawned (or, with `session_id`, every run of a session), with what is stored about them. The usage ledger is kept. Needs the `runs:delete` scope. `{run_id, session_id, deleted_runs, counts, kept, not_reached}`; an unknown, already deleted or unreadable root returns `deleted_runs: 0`. A tree with a live or paused run deletes nothing and raises `FailedPrecondition`. |
| `resolve_probe()` | `dict` | v0.8.0 — resolver provider/model availability matrix. |
| `decide(state, questions, model="")` | `dict` | Ask a decision model typed questions (`choice` / `noul` / `score`) about `state`. `{model, provider, served_model, answers, usage}`; each answer is a dict under its question's name. See [Decision models](#decision-models). |
| `list_decision_models()` | `dict` | The decision models a `decide` call may name, and the default: `{"default": str, "models": [{name, provider, model, limits}]}`. |
| `calc(expr, vars=None, digits=None, seed=None)` | `dict` | Evaluate math exactly with the Calc tool, outside a run, over the `Calc` RPC: `{result, type, exact, text, fraction?, assigned?, shape?, truncated?}`. A refusal raises `CalcError` (`.reason`, `.hint`, `.pos`, `.category`). See [Calc](#calc). |
| `agent_def(input)` / `skill_def(input)` | `dict` | Substrate AgentDef / SkillDef tool; op-discriminated body. |
| `mcp_server_def` / `schedule_def` / `a2a_server_card_def` / `a2a_agent_def` / `webhook_def` / `memory_backend_def` / `operator_token_def` `(input)` | `dict` | v0.8.0 — the rest of the substrate-def family; same shape + `SubstrateToolRefusedError` contract. |
| `client_def(input)` | `dict` | RFC FL — the apps that sign people in through this server's gates, over the `ClientDef` RPC; op-discriminated (create / update / get / list / retire / verify), `client` holds the same fields as a config `auth.clients` entry. A tenant operator registers its own tenant's apps, an admin any tenant's; config clients are read only. Same `SubstrateToolRefusedError` contract. The sign-in flow itself is the TypeScript adapter's. |
| `volume_def(input)` | `dict` | v0.9.0 — RFC AH dynamic filesystem-volume substrate; op-discriminated (create / get / list / delete / purge), tenant-confined, same `SubstrateToolRefusedError` contract. |
| `egress_route_def(input)` | `dict` | RFC GW P4 — the egress routes a tenant's workspaces may reach the network through, over the `EgressRouteDef` RPC; op-discriminated (create / get / list / delete), flat like `volume_def`. `get` / `list` mark a route with a write method `writes: True`. Tenant operators only; off unless the operator sets `workspace.egress.tenant_routes`. Same `SubstrateToolRefusedError` contract. |
| `design_system_def(input)` | `dict` | RFC HM Amendment 4 — the tenant's stored FluidUI design systems, over the `DesignSystemDef` RPC; versioned like `skill_def` (create / fork / get / list / retire / promote, plus a read-only `check`). A body is a whole design object, held to the checks a built-in is (contrast included). Tenant operators only. Same `SubstrateToolRefusedError` contract. |
| `font_def(input)` | `dict` | RFC HM Amendment 5 — the tenant's own WOFF2 fonts, over the `FontDef` RPC; versioned like `design_system_def` (create / fork / get / list / retire / promote, plus `face` to read one stored face file). Each face carries its WOFF2 file as base64 (`data`) or a stored file's `sha256`; at most 1 MiB a face, 8 faces a font, 32 MiB a tenant, and a gRPC message stays under 4 MiB. Tenant operators only. Same `SubstrateToolRefusedError` contract. |
| `outbound_webhook_def(input)` | `dict` | RFC HX — the outbound webhooks a tenant's agents may call (an agent's `webhooks` grant names them) and its channels may deliver to, over the `OutboundWebhookDef` RPC. Versioned, owned at `level` `"tenant"` (default) or `"user"` (with `user_id`); op-discriminated (create / fork / get / list / promote / retire / delete / test / deliveries). `definition` is the whole definition and an unknown key is refused; a credential is a `"$cred:<name>"` reference. `test` sends one real request; `deliveries` lists queued sends (state `queued` / `delivered` / `failed` / `dead`), never a body. Tenant operators only. Same `SubstrateToolRefusedError` contract. |
| `group_def(input)` / `acl_def(input)` / `acl_binding(input)` / `authz(input)` | `dict` | Access control (RFC EY / EZ) over the `GroupDef` / `AclDef` / `AclBinding` / `Authz` RPCs. `input` is the HTTP route's JSON body plus `op` (and an admin's `tenant` focus); the answer is the route's body. Ops: groups `list` / `get` / `effective` / `create` / `delete` / `add_member` / `remove_member`; lists `create` / `update` / `put` (one upsert) / `get` / `list` / `retire` / `validate` / `catalog` / `names`; bindings `list` / `create` / `delete`; decisions `evaluation` / `evaluations` / `explain` / `simulate`. Groups, lists and bindings need a tenant operator token; the decisions are open to any principal about itself. Config-declared rows carry `"source": "config"` and are read-only. A refusal raises `AclRefusedError` (`AclDeniedError` when a rule decided) — see [Errors](#errors). |
| `evaluation(input)` | `dict` | The Evaluation tool outside a run — score runs and read the scores back; op-discriminated (submit / get / list_for_run / list_for_def / aggregate). `substrate:tenant` may use every op in its own tenant, admin in every tenant; any other token only `submit_self`, which a call from outside a run cannot use, so each op raises `SubstrateToolRefusedError`. Another tenant's id reads like a missing one. |
| `submit_evaluation(run_id, score, dimensions=None, judgement=None, rationale=None)` / `get_evaluation(eval_id)` / `list_evaluations_for_run(run_id, limit=None)` / `list_evaluations_for_def(def_id, limit=None)` / `aggregate_evaluations(def_id, include_lineage=False)` | `dict` | `evaluation` with keyword arguments; each sends only the options given. |
| `merge_subjects(duplicate, survivor, tenant="")` | `dict` | Fold one ontology subject into another (each a document id or natural key) over the `MergeSubjects` RPC, mirroring `POST /v1/_ontology/subjects/merge`: facts move, statements are copied onto the survivor (originals expired as merged), the duplicate stays retired with `fields.merged_into`, and a user the duplicate is bound to is bound to the survivor (`principal_conflict` when the survivor is bound to another). `{tenant, duplicate, survivor, facts_moved, statements_repointed, statements_retired, statements_left, not_announced}`. Needs `substrate:tenant`; `tenant` is an admin's focus. |
| `bind_subject_principal(subject, principal, tenant="")` | `dict` | Bind an ontology subject (document id, root chunk id or natural key) to the user it stands for, or clear it with `principal=""`, over the `BindSubjectPrincipal` RPC, mirroring `POST /v1/_ontology/subjects/principal`. The user must be registered in the tenant (any status). Erasing that user then reports the subject, unbinds it and announces `erased`; `erasure_report` / `erasure_execute` list such subjects in `bound_subjects`. `{tenant, document_id, root_chunk_id, natural_key, path, principal, previous, changed}`. Needs `substrate:tenant`; a refusal's `.reason` is `subject_not_found`, `not_a_subject`, `binding_conflict`, `principal_not_found`, `forbidden`, `invalid_request` or `unavailable`. |
| `plan_ontology(changes, tenant="", run_questions=False)` | `dict` | Say what changes to the tenant ontology's entries would do before any is made, writing nothing, over the `PlanOntology` RPC, mirroring `POST /v1/_ontology/plan`. `changes` is 1 to 50 dicts `{op, entry, name?, parent?, body?}` — `retire`, `rename` (needs `name`), `move` (needs `parent`), `edit` (needs `body`) or `delete`, each `entry` an ontology chunk id; or `{"op": "proposal", "id": ...}`, an open proposal, planned as the direct changes accepting it makes (an add proposal as op `add`, risk `none`). `{tenant, fingerprint, changes, issues, new_issues, scopes_counted, scopes_skipped, complete}`; each change `{op, entry, risk, counts, subtree, notes, proposal, job}` (`proposal` "" for a direct change; `job` the block of the ontology job the change would start, `kind` `class_rename` or `concept_retag` — a concept rename or move or a scheme rename that moves a tag carries `tag_moves` `[{from, to}]` and the rows per step it would rewrite — `None` for a change with none), each count `{n, effect, tenant_scope, other_scopes, by_status, sample}`. With `run_questions` it also runs the competency questions and returns `questions` (`changes` may then be empty). Needs `substrate:tenant`; a refusal's `.reason` is `invalid_body`, `invalid_request`, `entry_not_found`, `forbidden` or `unavailable`. |
| `list_ontology_releases(tenant="")` | `dict` | The tenant ontology's releases — copies taken on confirm and on each applied or rolled-back change, the newest 50 kept — newest first, over the `ListOntologyReleases` RPC, mirroring `GET /v1/_ontology/releases`. `{tenant, releases}`, each `{seq, content_version, fingerprint, reason, actor, created_at, entries}`. Reading one release with its Markdown export is HTTP only (`GET /v1/_ontology/releases/{seq}`); there is no RPC for it. Needs `substrate:tenant`; a refusal's `.reason` is `forbidden` or `unavailable`. |
| `diff_ontology_releases(from_seq, to_seq=0, tenant="")` | `dict` | Compare two releases, or a release with the ontology in force (`to_seq=0`, HTTP's `to=current`), entry by entry, over the `DiffOntologyReleases` RPC, mirroring `GET /v1/_ontology/releases/diff`. `{tenant, from, to, changes, issues}`; each side `{seq, current, content_version}`, each change `{chunk_id, kind, change, changed, before, after}` (`before`/`after` `None` when absent; their `directives` decoded JSON). Needs `substrate:tenant`; a refusal's `.reason` is `invalid_request`, `forbidden`, `release_not_found` or `unavailable`. |
| `accept_ontology_change(chunk_id, plan_fingerprint="", tenant="", run_questions=False)` | `dict` | Accept an open change or retire proposal, over the `AcceptOntologyChange` RPC, mirroring `POST /v1/_ontology/proposals` with action `accept`: the change is applied to the entry it names. Pass the fingerprint of `plan_ontology([{"op": "proposal", "id": chunk_id}])` when that plan classes it `destroys` or `stales`. `{tenant, change_accepted: {proposal, target, target_name, kind, op, applied, risk, counts, complete, superseded, warnings, job}}`, plus `questions_run` with `run_questions` (none for a refused accept). A proposal of another kind is refused `not_a_change_proposal`. A refusal's `.reason` is `not_a_proposal`, `not_pending`, `not_a_change_proposal`, `plan_required` / `plan_stale` (`.fingerprint` is the current one), `partially_applied` (`.applied` the writes made), `invalid_proposal`, `entry_locked`, `rename_job_pending`, `target_changed`, `invalid_request`, `forbidden` or `unavailable`. |
| `rollback_ontology(seq, plan_fingerprint, tenant="")` | `dict` | Roll the tenant ontology back to release `seq`, over the `ApplyOntologyRollback` RPC, mirroring `POST /v1/_ontology/rollback`: apply the plan of `plan_ontology([{"op": "release", "seq": seq}])` with its fingerprint. `{tenant, rollback: {release, release_content_version, content_version, matches, risk, applied, rename_jobs, rollback_release, notes, warnings}}`. `plan_ontology` takes `seq` on a change (`release`, `add`) and returns each change's `release`. A refusal's `.reason` is `plan_required` / `plan_stale` (`.fingerprint` is the current one), `partially_applied` (`.applied` the writes made), `rename_job_pending`, `entry_locked`, `invalid_request`, `entry_not_found`, `forbidden` or `unavailable`. |
| `move_ontology_scheme(scheme, to, plan_fingerprint="", document_id="", tenant="")` | `dict` | Move a scheme's concepts into a scheme document (`to="document"`, `document_id` an empty tenant document or omitted for a new one) or back into the ontology document (`to="inline"`), keeping every chunk id, over the `MoveOntologyScheme` RPC, mirroring `POST /v1/_ontology/schemes/move`: apply the plan of `plan_ontology([{"op": "move_scheme", "entry": <scheme chunk id>, "parent": <document id>?}])` with its fingerprint. `{tenant, move: {scheme, to, from_document, to_document, document_created, concepts, chunks, content_version_before, content_version, release, notes, warnings}}`. A refusal wrote nothing; its `.reason` is `plan_required` / `plan_stale` (`.fingerprint` is the current one, `.plan` the current plan as the HTTP route's JSON: send the fingerprint back to retry), `scheme_move_refused` (the message says why), `invalid_request`, `entry_not_found`, `forbidden` or `unavailable`. |
| `create_ontology_scheme_document(scheme, title="", path="", plan_fingerprint="", tenant="")` | `dict` | Give an empty scheme a scheme document, over the `CreateOntologySchemeDocument` RPC, mirroring `POST /v1/_ontology/schemes/document`: an empty tenant document is created and `@document <id>` written into the scheme's entry through the ontology's guards (plan gate, `@locked`). `scheme` is an in-force scheme's name with no concepts (`move_ontology_scheme` moves one that has them); `title` defaults to `"<scheme> concepts"`, `path` to the ontology's Path name plus `-schemes/<scheme>`. `{tenant, scheme, document_id, path, content_version}`. Admin or tenant operator only. A refusal left no document; its `.reason` is `scheme_not_found`, `scheme_retired`, `scheme_has_document`, `scheme_not_empty`, `entry_locked`, `entry_write_refused`, `plan_required` / `plan_stale` (`.fingerprint` is the current one), `invalid_body`, `document_refused`, `forbidden`, `ontology_unavailable` or `ontology_write_failed`. |
| `ontology_scheme_tree(scheme, node="", after="", limit=0, include_proposed=False, tenant="")` | `dict` | One level of a scheme as a document tree, over the `OntologySchemeTree` RPC, mirroring `GET /v1/_ontology/schemes/tree`: *node* a concept's chunk id or tag, `"(unplaced)"`, or omitted for the top. `{tenant, scheme: {name, chunk_id, domain, origin, retired, members, unplaced}, node, children, documents, next_cursor}`; `node` (`None` at the top) and each child `{chunk_id, tag, name, members, direct_members, has_children, retired}`; each document `{document_id, title, type, path, brief, placement: {status, method, confidence} or None, also}`. `next_cursor` pages the documents only (pass it back as `after`); `limit` 1..500, 0 the default (100). Only documents the caller may read are listed or counted. Open to members; a refusal's `.reason` is `invalid_scheme`, `invalid_limit`, `forbidden`, `scheme_not_found`, `node_not_found` or `ontology_unavailable`. |
| `ontology_placements(scheme, changes, dry_run=False, tenant="")` | `dict` | Add, remove and move documents' placements under one scheme's concepts in bulk, over the `OntologyPlacements` RPC, mirroring `POST /v1/_ontology/placements`. *changes* is 1..500 `{"document_id", "add"?, "remove"?}`, each concept a chunk id or tag; both is a move. An add asserts a `subject` statement from the document's root (method manual) or accepts its proposed one; a remove expires the live one (reason `removed`) or rejects a proposed one. `{tenant, scheme, dry_run, results: [{index, document_id, add, remove, outcome, reason, detail, add_outcome, remove_outcome, statement_id}], counts}`: `outcome` is `added`, `accepted`, `proposed`, `moved`, `removed`, `rejected`, `exists`, `absent` or `refused` (with `reason` `invalid`, `not_found`, `forbidden`, `not_projected`, `retired`, `run_plane`, `statement_rejected` or `write_refused`). `dry_run=True` writes nothing. Admin or tenant operator only; a refused call's `.reason` is `invalid_request`, `forbidden`, `scheme_not_found`, `ontology_unavailable` or `ontology_write_failed`. |
| `get_ontology_job(tenant="")` | `dict` | The tenant's class-rename or concept re-tag job, over the `GetOntologyJob` RPC, mirroring `GET /v1/_ontology/job`: `{tenant, job}`, `job` the unfinished one, else the one updated last, else `None`; each `{id, kind, entry, from, to, to_tags, state, step, done, error, remaining, scope, scopes_done, scopes_total, created_at, updated_at}`. Needs `substrate:tenant`; a refusal's `.reason` is `forbidden` or `unavailable`. |
| `refit_lens_map(lens=, tenant="")` | `dict` | Refit one lens's 3D map of the tenant's documents now, over the `RefitLensMap` RPC, mirroring `POST /v1/_ontology/lenses/refit`. `lens` is a lens in force or `raw`. Returns `{tenant, lens, status, note, model, version, lens_version, documents, placed, removed, more}`; `status` is `fitted`, `raced` or `skipped` (with a `note`). Operator only. A refusal's `.reason` is `lens_unavailable` (gRPC `FAILED_PRECONDITION`), `invalid_request` (an empty `lens`), `forbidden` or `unavailable`. |
| `resume_ontology_job(id=, tenant="")` | `dict` | Give the unfinished job one slice of work, over the `ResumeOntologyJob` RPC, mirroring `POST /v1/_ontology/job/resume`. `id` (from `get_ontology_job`) is required; the resume is refused unless that job is still the unfinished one. Same shape as `get_ontology_job`. A refusal's `.reason` is `job_not_found`, `job_busy` (gRPC `FAILED_PRECONDITION`), `invalid_request` (an empty `id`), `forbidden` or `unavailable`. `plan_ontology`'s changes carry `job`, a class rename's job block (`None` for other changes). |
| `list_review_queue(filter=None, summarize=False, limit=0, after="", order="", scope="", scope_id="", tenant="")` | `dict` | The statement review queue over the `ListReviewQueue` RPC, mirroring `GET /v1/_statements/review`: proposed relations narrowed by `filter` (`method` prefix, `kind(s)`, `actor`, `from_/to_document_id`, `from_/to_under_path`, `min_confidence`, `created_before/after` as unix ns or an aware `datetime`, `has_judge_verdict`, `judge_verdict`, and the exact `method_exact`, `kind_exact`, `from_path_prefix`, `from_unfiled`; an unknown key raises `ValueError`), or with `summarize=True` counts by kind × method × from-path prefix × judge verdict, each group with the `filter` that selects exactly it. `{tenant, scope, statements, truncated, next_cursor[, summary, total]}`. |
| `rule_statements(action, ids=None, filter=None, reason="", dry_run=True, expect_count=None, max=0, scope="", scope_id="", tenant="")` | `dict` | Accept or reject up to 1000 statements at once over the `RuleStatements` RPC, mirroring `POST /v1/_statements/rule`. A dry run by default (`matched`, `sample`, `breakdown`); rule with `dry_run=False` and `expect_count` = the dry run's `matched` (`.reason == "queue_changed"` otherwise). `reason` is required to reject; each statement records `ruled_by: bulk:<ruling_id>`. For an admin, a tenant operator, or a member holding the access-control action `review` on the from-documents; others' statements are skipped and counted. |
| `revert_ruling(ruling_id, scope="", scope_id="", tenant="")` | `dict` | Undo a bulk ruling, or a review policy's, over the `RevertRuling` RPC, mirroring `POST /v1/_statements/revert`: statements nothing changed since go back to their status before; changed ones are listed in `items` (error `changed`) and left. `{tenant, scope, ruling_id, action, reverted, changed, skipped, items, revert_id}`. |
| `list_rulings(limit=0, after="", scope="", scope_id="", tenant="")` | `dict` | The scope's bulk rulings and reverts, newest first, over the `ListRulings` RPC, mirroring `GET /v1/_statements/rulings` (limit 20 by default, at most 100). Each: action, `ruled_by`, `actor`, reason, counts, `selector` (`filter`, or `ids_count` — never the ids; `reverts` on a revert), `reverted` / `reverted_by`. An operator sees all, a member its own. `scope_id` (with `scope="user"`, also on the three methods above) names another subject's user scope: an admin's or a tenant operator's, within its tenant. |
| `apply_review_policy(filter=None, dry_run=True, expect_count=None, max=0, scope="", scope_id="", tenant="")` | `dict` | Run the tenant's review policy (the ontology's Review section) over the proposals already in the queue, over the `ApplyReviewPolicy` RPC, mirroring `POST /v1/_statements/apply_policy`. A dry run by default (`matched`, `accept` / `reject` / `judge` / `human`, per-rule `rules`, `sample`); apply with `dry_run=False` and `expect_count` = the dry run's `matched`: at most `max` (1000) accepts and rejects as one ruling (`ruling_id`, undone by `revert_ruling`), each recording `ruled_by: policy:<rule>@<ontology version>`. An admin or a tenant operator only (`.reason == "forbidden"` for a member). |
| `create_oauth_credential(scope, name, resource, issuer=None, scopes=None, token_endpoint_auth=None, allowed_urls=None)` / `oauth_connect_start(scope, name)` / `oauth_connect_status(scope, name)` / `oauth_disconnect(scope, name)` | `dict` | OAuth credentials (`usage: "oauth"`) over the `CredentialDef` RPC, keyword arguments only: create one for a protected resource's https URL (`allowed_urls` defaults to `[resource]`; it starts `pending_connect`), start the device-grant connect (`{user_code, verification_uri, verification_uri_complete?, expires_in, interval}` — show the person the URI and code), poll its state (`oauth: {state, connected_as?, access_expires_at?, last_error?}`, `state` one of `pending_connect` / `connected` / `needs_reauth` / `revoked`), and disconnect (revokes the grant, best effort). Outside a run; `scope="user"` is your own, `"tenant"` needs `substrate:tenant`. No answer carries a token or the device code. A refusal raises `SubstrateToolRefusedError`. |
| `crypto(input)` | `dict` | The Crypto tool outside a run — encrypt / decrypt / rewrap / mac / verify_mac / sign / verify / public_key / totp / hash / random with keys the runtime holds; op-discriminated, and key material is never returned. Needs `substrate:tenant`; uses your tenant's keys and your own user keys, never an agent's. An admin may add `tenant` to use another tenant's keys. A refusal (including a failed decrypt, which never says why) raises `SubstrateToolRefusedError`; a spent token rate raises `BackpressureError` (`reason == "rate_limited"`, retryable). |
| `restore_document(id=None, path=None, chunk_id=None, scope=None)` / `list_deleted_documents(scope=None, under_path=None, limit=None)` | `dict` | Recoverable deletes (RFC HW), over `document()`: restore a deleted document (or one chunk subtree), and list what is restorable with `restorable_until`, `chunk_count` and `held_bytes`. A taken name is refused, naming it. |
| `cluster_documents(lens=, levels=None, k=None, min_size=None, runs=None, projects=None, under_path=None, seed=None, name=None, compare_drafts=None, dry_run=None)` | `dict` | Cluster the tenant's documents in one lens of the ontology into a tree (RFC HU P5), over `document()` op `cluster`, and write it as a draft taxonomy at `/taxonomies/.drafts/<name>`; `dry_run=True` writes nothing. Without vectors (SQLite, or no embedder) the answer has `vectors` False and a `note`, and nothing is written. A lens that cannot be used raises `SubstrateToolRefusedError` (`lens_unavailable`). |
| `cluster_edit(draft=, action=, id=None, from_ids=None, into_id=None, new_parent_id=None, groups=None, k=None, seed=None, name=None, meaning=None)` | `dict` | Merge, move, split or rename the clusters of a draft `cluster_documents` wrote (RFC HU P6), over `document()` op `cluster_edit`, keeping each cluster's members and centroid consistent with its chunk; `k` is one int (sent as `[k]`). A failure leaves the draft as it was. A refusal raises `SubstrateToolRefusedError`. |
| `get_previous_memory(scope=, key=)` / `restore_memory(scope=, key=)` | `dict` | A Memory key's one previous value (RFC HW), over `memory()`: read it (`value` None when there is none), or swap it back. `restore_memory` answers `{restored, key, expires_at}`, without the value. |
| `run_input(run_id, text)` | `dict` | v1.1.1 — RFC AI; steer a live interactive run. `{run_id, delivered}`. NotFound (`AgentNotFoundError`) / ResourceExhausted (`BackpressureError`) on a gone run / full queue. |
| `stream_run(run_id, from_seq=0)` | `AsyncIterator[AgentEvent]` | v1.1.1 — RFC AI; re-attach to a run's events (replay-then-tail). Operator turns replay as `steer` events (`user_input.source=="replay"`). Pair with `interactive=True` on `run_streaming` / `continue_session`: such a run (or one held for review) goes on when its client leaves the iterator or disconnects; stop it with `cancel_agent`. |
| `list_channels()` | `list[dict]` | v0.8.0 — declared + runtime channels with aggregate stats. `hooks_json` and `webhooks_json` (RFC HX: the outbound webhooks each message is delivered to, `[{name, params}]`; names only on an operator yaml channel listed to a tenant operator) are JSON bytes, `b""` when none. |
| `publish_channel(channel, payload, scope="global", scope_id="", deliver_at="")` | `dict` | v0.8.0 — publish raw-JSON `payload` (bytes); `deliver_at` defers. |
| `subscribe_channel(channel, ...)` / `peek_channel(channel, ...)` | `dict` | v0.8.0 — long-poll / non-destructive read; `{messages, next_cursor?}`. |
| `ack_channel(channel, cursor, ...)` | `bool` | v0.8.0 — commit a channel cursor. |
| `await_channels(channels, mode="any", n=0, ...)` | `dict` | v0.8.0 — fan-in across channels (any / all / at_least). |
| `broadcast_channels(channels, payload, ...)` | `dict` | v0.8.0 — fan-out one payload to N channels. |
| `stream_user_run_states(user_id, statuses=None, agent="", walk_id="", parent_run_id="")` | `AsyncIterator[dict]` | v0.8.0 — stream a user's run-state transitions. `walk_id` (1.78.0) narrows it server-side to the runs one team walk spawned; each event carries `parent_context` (`None` outside a walk) with `walk_id` / `state` / `state_visit` (every member) and `wave_id` / `wave_index` (a starter's wave). |

`run_streaming` / `continue_session` / each `spawn_run_batch` child also accept
per-run `sampling` and `compaction` dict overrides (v0.8.0); an explicit
`temperature: 0.0` is preserved as deterministic. They accept `prompt_cache`
too (`{"conversation": "auto" | "off", "ttl": "5m" | "1h"}`), merged per field
over the agent's own block.

`run_streaming` and `continue_session` accept `suggestions`
(`{"enabled": bool, "max_words": 2..30}`) for an interactive run. A parked run
with them on yields a `prompt_suggestion` event after `awaiting_input`, the
operator's likely next message. `run_input(..., suggestion_used=True)` says the
operator took it; `skip_suggestion=True` asks for none at the next park. See
[CONFIGURATION.md](https://github.com/denn-gubsky/loomcycle/blob/main/docs/configuration/suggested-next-message.md#suggested-next-message).

## Decision models

A **decision model** answers typed questions about a piece of text and returns
each answer with its probabilities. It does not write: it reads the `state` you
give it and answers a choice, a yes/no or a score, so there is no reply to parse
and a call costs a few output tokens. Use it to route, gate, rank or grade text
you already have. No run is involved; the tokens are charged to the caller and
count against its token budget.

```python
out = await client.decide(
    {"ticket": "My invoice for March was charged twice and I want my money back."},
    {
        "route": {
            "type": "choice",
            "instructions": "Which team should handle this ticket?",
            "criteria": {"billing": "invoices, refunds, charges", "support": "bugs, outages", "sales": None},
        },
        "urgent": {"type": "noul", "instructions": "Does this ticket need a reply within the hour?"},
        "detail": {
            "type": "score",
            "instructions": "How complete is the problem report?",
            "criteria": ["no detail", "some detail", "everything needed"],
        },
    },
)
out["answers"]["route"]   # {"type": "choice", "choice": "billing", "probabilities": {...}, "confidence": 0.91}
out["answers"]["urgent"]  # {"type": "noul", "noul": 0.316}
out["answers"]["detail"]  # {"type": "score", "score": 1.87, "legend": {...}, "probabilities": {...}, "confidence": 0.68}
out["usage"]              # {"input_tokens": 1059, "output_tokens": 4}
```

`state` and each question's `criteria` are plain dicts and lists, and each
answer comes back as a dict: the JSON the wire carries is encoded and decoded
for you.

| `type` | `criteria` | Answer |
|---|---|---|
| `choice` | required — a dict: each key is an option, its value describes it (`None` when the key explains itself) | `{type, choice, probabilities, confidence}` |
| `noul` | optional — a dict describing `"true"` and/or `"false"` | `{type, noul}` — the probability of YES, 0 to 1 |
| `score` | required — a list of level descriptions, **lowest first** | `{type, score, legend, probabilities, confidence}` — `score` is the expected position, counted from 0 |

- **`noul: 0` is an answer** (a definite no), not a missing one — test it with
  `"noul" in answer`, never truthiness.
- **The probabilities are not calibrated.** Compare options within one answer;
  do not treat a fixed threshold as a guarantee.
- **An answer is the model's own JSON**, decoded and otherwise untouched, so a
  number is the number the model wrote and a field a later model adds is there
  to read.
- Leave `model` out for the deployment's default; name one only from
  `list_decision_models()`.

A refusal raises with the decision's code on `e.reason`:

| `e.reason` | gRPC code → exception | What to do |
|---|---|---|
| `invalid_input` / `bad_question` / `bad_options` / `too_many_questions` | `INVALID_ARGUMENT` → `InvalidArgumentError` | Fix the request; the message names the fault. |
| `model_not_allowed` | `INVALID_ARGUMENT` → `InvalidArgumentError` | Leave `model` out, or use a name from `list_decision_models()`. |
| `prompt_too_large` | `INVALID_ARGUMENT` → `InvalidArgumentError` | The request does not fit the model's context and is never shortened for you: shorten `state` or ask fewer questions. |
| `operator_key_restricted` | `PERMISSION_DENIED` → `LoomcycleError` | The caller may not use the operator's provider key and has none of its own. Do not retry. |
| `token_limit_exceeded` | `RESOURCE_EXHAUSTED` → `BackpressureError` (`retryable` False) | The caller is at a hard token budget. Retrying does not help until it is raised or the month rolls over. |
| `model_not_found` | `FAILED_PRECONDITION` → `LoomcycleError` | The provider does not serve that model; the same call fails again. |
| `decision_not_configured` | `FAILED_PRECONDITION` → `LoomcycleError` | This deployment declares no decision models. Do not retry. |
| `timeout` | `DEADLINE_EXCEEDED` → `LoomcycleError` | Send the same call again (`retryable` is True); if it repeats, make it smaller. |
| `call_failed` | `UNAVAILABLE` → `UnavailableError` | Try once more (`retryable` is True). |

```python
from loomcycle import LoomcycleError

try:
    out = await client.decide(state, questions)
except LoomcycleError as e:
    if e.reason == "prompt_too_large":
        ...  # shorten state and retry
    else:
        raise
```

## Calc

`calc(expr, vars=None, digits=None, seed=None)` evaluates math exactly with
the Calc tool, outside a run, over the `Calc` RPC (the twin of
`POST /v1/_calc`): arithmetic, rounding, powers, logarithms, trigonometry,
combinatorics, lists, units, statistics, matrices, finance and dates. It
reads and writes no stored data. Any token may call it except one held to the
run plane; each call takes one from the token's run rate (a spent rate raises
`BackpressureError` with `.reason == "rate_limited"`, retryable). See the
server's [Calc guide](../../docs/CALC.md) for the language.

```python
from decimal import Decimal
from loomcycle import CalcError

r = await client.calc("subtotal = 1249.99 * 3; round(subtotal * 1.2, 2)")
print(r["text"], r["exact"])  # 4499.96 True

r = await client.calc("sum(xs)", vars={"xs": [1, 2, Decimal("0.1")]})  # text "3.1", exact

try:
    await client.calc("2 ** 3")
except CalcError as e:
    print(e.reason, e.hint, e.pos, e.category)  # syntax power is `^`, e.g. `2^10` 2 validation
```

It returns the tool's result: `{"result", "type", "exact", "text"}` plus,
when they apply, `fraction` (the exact `"n/d"` of a non-terminating result),
`assigned`, `shape` and `truncated`. An integer `result` is exact; a decimal
one is decoded as a `float`, so read `text` for its exact digits. A `Decimal`
in `vars` is sent as a numeric string, which the tool keeps exact. `from` and
`to` (data by reference) need a run and are refused outside one.

A refusal of the expression raises `CalcError`: `.reason` is the tool's code
(`syntax`, `unknown_function`, `domain`, `step_limit`, …; help topic
`Calc/errors`), `.message` (also `.detail`) what went wrong, `.hint` what to
write instead, `.pos` the offset in `expr`, `.category` `validation` (fix the
call), `business` (the mathematics or a limit refused it; resending fails the
same way) or `transient` (send it again), and `.retryable` the server's own
answer. A call refused before the tool ran (empty input, the rate, the token)
raises the class its gRPC code maps to.

## Workspace mode (RFC IO)

A program an agent runs in its loomcycle workspace can call loomcycle as the run that owns the workspace, when the agent holds a `workspace.app` grant and the operator has turned on `workspace.app.enabled`. The worker puts the address in the program's environment as `LOOMCYCLE_API_URL`; it is a capability, so the client sends no token, and what it may do is the run's authority narrowed by the grant ([WORKSPACES.md](../../docs/WORKSPACES.md#a-workspace-program-calls-loomcycle)). The workspace client is synchronous and uses the standard library only: it imports nothing of the gRPC client, so it works without `grpcio`.

```python
from loomcycle.workspace import from_workspace, WorkspaceAppError

lc = from_workspace()                     # reads LOOMCYCLE_API_URL
print(lc.workspace_self())                # the run, the tools and ops granted, the scopes, the rate, the model budget
doc = lc.document(op="get_document", scope="user", path="/reports/q3")
res = lc.sql_query("user", "SELECT id, name FROM t WHERE id = ?", [1])
for row in res["rows"]:
    print(row["name"])
lc.memory(op="set", scope="user", key="last_run", value="ok")
lc.call_tool("Llm", messages=[{"role": "user", "content": "Summarize: ..."}])  # a model call, on the run's model
```

- **Where it is.** The workspace session image carries the package's standard-library modules under `/opt/loomcycle/python`, on `PYTHONPATH`. `PYTHONPATH` comes before site-packages, so that copy is the one imported even in a virtual environment with its own `pip install loomcycle`; a program that wants its own copy unsets `PYTHONPATH`.
- **What works.** `path()`, `document()`, `calc()`, `decide()`, `memory()` and `file()` take the tool's input as a dict or as keyword arguments; `call_tool(tool, ...)` reaches any other tool the grant names; `sql_query(scope, statement, args, rows="objects" | "arrays")` and `sql_exec(scope, statement, args)` run one statement each (DDL needs `define` in the grant); `workspace_self()` reads what the address allows now. `from_workspace(env=None, *, timeout=None)` reads the variable from `env` (default `os.environ`); `timeout` is the seconds a call may take (default none, since a model call can be long). It raises `WorkspaceModeError` when the variable is unset or not an http(s) URL.
- **Errors.** A refusal of the address raises `WorkspaceAppError` with `code` (`binding_ended`, `rate_limited`, `app_op_not_granted`, `app_budget_exhausted`, …), `detail`, `status` and `retryable`. `retryable` says the refusal can clear on its own, not that the call did nothing: an `unavailable` answer may come after a write was applied. `binding_ended` is final for the address. A tool's own error raises `WorkspaceToolError` with the tool's text; a SQL refusal is one of these, not a code and an SQLSTATE.
- **SQL values** come from the Memory tool, not the SQL route's mapping: a bigint is an exact integer, a numeric a float, a date an RFC 3339 instant, a json column a string. There are no transactions from a program.

## Surface trees (FluidUI)

`loomcycle.surface_tree` has types for the UI tree a `Surface` tool call takes, for a program that writes one: `SurfaceNode` is a union on `type` of the whole [catalog](https://github.com/denn-gubsky/loomcycle/blob/main/docs/fluidui/tree-and-catalog.md), each a `TypedDict` (`SurfaceCard`, `SurfaceTable`, …), and `SurfacePatchOp` is one operation of a patch. Types only: a node is a plain dict, and nothing is checked at run time.

```python
from loomcycle.surface_tree import SurfaceComponent, SurfaceNode

tree: SurfaceNode = {
    "id": "q",
    "type": "card",
    "title": "Does it live in water?",
    "children": [
        {"id": "yes", "type": "choice", "label": "Yes", "value": True, "on": {"press": {"event": "choose", "wake": True}}},
        # A custom component takes any prop, so a call marks it.
        SurfaceComponent({"id": "dial", "type": "x-dial", "turns": 3}),
    ],
}
```

## Errors

Every method translates gRPC error codes to typed Python exceptions:

| gRPC code | Exception |
|---|---|
| `NOT_FOUND` (with session in msg) | `SessionNotFoundError` |
| `NOT_FOUND` (otherwise — agent ctx) | `AgentNotFoundError` |
| `FAILED_PRECONDITION` (session busy) | `SessionBusyError` |
| `FAILED_PRECONDITION` (other) | `LoomcycleError` (`retryable` when `.reason` is `run_queued`) |
| `ALREADY_EXISTS` | `AgentIDInUseError` |
| `RESOURCE_EXHAUSTED` (snapshot) | `SnapshotTooLargeError` (v0.8.18) |
| `RESOURCE_EXHAUSTED` (other) | `BackpressureError` (`retryable` unless `.reason` is `token_limit_exceeded` or it is the configured-run cap) |
| `UNAUTHENTICATED` | `AuthError` |
| `UNAVAILABLE` (pause not configured) | `PauseNotConfiguredError` (v0.8.18, subclass of UnavailableError) |
| `UNAVAILABLE` (other) | `UnavailableError` |
| `NOT_FOUND` (with snapshot ctx) | `SnapshotNotFoundError` (v0.8.18) |
| `FAILED_PRECONDITION` (already pausing) | `AlreadyPausingError` (v0.8.18) |
| `FAILED_PRECONDITION` (not paused) | `NotPausedError` (v0.8.18) |
| `FAILED_PRECONDITION` (snapshot version) | `SnapshotVersionError` (v0.8.18) |
| `INVALID_ARGUMENT` / `FAILED_PRECONDITION` / `UNAVAILABLE` from `calc()`, the tool's refusal | `CalcError` (see [Calc](#calc)) |
| `INVALID_ARGUMENT` / `INTERNAL` / other | `LoomcycleError` |

All exceptions inherit from `LoomcycleError` and preserve the
original `grpc.StatusCode` on `.code` for log correlation.

**Access-control refusals.** `group_def` / `acl_def` / `acl_binding` /
`authz` answer a refusal as a tool result, not a gRPC status, and the client
raises `AclRefusedError` (a `SubstrateToolRefusedError`): `.message` is the
server's sentence, `.reason` its code (`insufficient_scope` with
`.required_scope`, `acl_self_elevation`, `authz_subject`,
`acl_binding_invalid`, `acl_invalid`, `group_external`, `*_not_found`,
`*_exists`, `unknown_op`, …) and `.body` the whole error body; `.retryable`
follows the server's `error_info`. A rule's refusal (`acl_denied`) is the
subclass `AclDeniedError`, with `.action`, `.resource` and `.reasons` (the
rules that decided, denies first; empty when none matched) — the same class
name the TypeScript client raises. A bearer the RPC's own gate refuses is a
gRPC status as for any RPC (`AuthError`, or a `LoomcycleError` with
`PERMISSION_DENIED`).

```python
from loomcycle import AclDeniedError, AclRefusedError

try:
    await client.acl_def({"op": "put", "name": "ops", "rules": rules})
except AclDeniedError as e:
    print(f"{e.action} {e.resource} denied by", [(r["acl"], r["rule"]) for r in e.reasons])
except AclRefusedError as e:
    print(e.reason, e.message)
```

One gRPC code covers several conditions (`RESOURCE_EXHAUSTED` is a full queue,
a per-user quota or a token budget), so when the server says which one it is,
that name is on `.reason` — `token_limit_exceeded`, `backpressure`,
`model_not_allowed`, … — the same string the HTTP surface puts in an error
body's `code`. Branch on `.reason` rather than on the message. It is `None`
when the server attached none.

**`e.retryable`: can the same call succeed later?** Every exception has a
read-only `retryable`, judged from its class and `.reason`. It is `True` only
for a refusal that clears on its own:

- a `BackpressureError` whose `.reason` is `backpressure`,
  `per_user_quota_exhausted`, `per_tenant_quota_exhausted`, `rate_limited` or
  absent (a full queue, the caller's own or its tenant's run cap, starting runs too fast);
- an `UnavailableError` whose `.reason` is `runtime_paused`,
  `model_config_unavailable`, `volume_unavailable`, `tier_unavailable` or
  `pin_unavailable` (the operator paused the runtime; the stored model
  configuration or a volume of the agent could not be read; no provider in the
  tier is up right now);
- a `LoomcycleError` whose `.reason` is `run_queued` (`FAILED_PRECONDITION`:
  the run you steered, retuned, stopped or compacted has not started yet, and
  nothing was applied);
- a `decide()` refusal whose `.reason` is `call_failed` (`UnavailableError`:
  the decision-model call did not complete) or `timeout` (`LoomcycleError`
  from `DEADLINE_EXCEEDED`: it did not answer in time).

It is `False` for everything else — in particular a `BackpressureError` with
`.reason == "token_limit_exceeded"`, and the configured-run cap (a
`BackpressureError` whose message ends "start or discard one first": the user
already holds as many configured runs as allowed, and only starting or
discarding one makes room; the server sends no reason for it over gRPC, so it
is recognised by that message). Every `RESOURCE_EXHAUSTED` raises
`BackpressureError`, so `except BackpressureError: retry()` alone retries a
hard token budget for the rest of the month; test `e.retryable` first. A
`UnavailableError` with no reason may be a dropped connection (worth a retry)
or a feature the server does not have (not), which `retryable` cannot tell
apart, so it is `False`: retry it on your own judgement. The default is
`False` because a wrong `True` turns a refusal that never clears into an
endless loop. The client never retries on its own, so bound your loop.

```python
import asyncio

from loomcycle import LoomcycleError

for attempt in range(5):
    try:
        async for ev in client.run_streaming(...): ...
        break
    except LoomcycleError as e:
        if not e.retryable or attempt == 4:
            raise  # e.g. e.reason == "token_limit_exceeded": do not retry
        log.warning("loomcycle refused (reason=%s), retrying: %s", e.reason, e.message)
        await asyncio.sleep(2 ** attempt)
```

## Allowed-hosts semantics

`allowed_hosts` mirrors the HTTP API's narrowing semantics:

| Value | Effect |
|---|---|
| `None` (default) | No narrowing; the operator's static allowlist is the floor. |
| `[]` | Deny-all; the agent gets no network access. |
| `["foo.com"]` | Intersection with the operator's static list. |

This is enforced server-side in `internal/tools/builtin/narrowing.go`;
`allowed_hosts` is a trust boundary — it must come from your
application code, never from a model.

## Verifying a signed hook delivery

A HookDef whose webhook body names a `signing_secret` signs every call with
`X-Loomcycle-Signature: t=<unix>,v1=<hex HMAC-SHA256 of t + "." + raw body>`.
**Only the body is signed.** It carries `delivery_id` (a retry keeps it),
`hook_name` and `owner`; the `X-Loomcycle-Delivery` and `X-Loomcycle-Hook`
headers are unsigned copies a replayer can change, so dedupe and identify the
hook from the verified body, never from them. Verify the **raw** body, before
parsing it:

```python
from loomcycle import verify_loomcycle_delivery

raw = request.get_data()  # the exact bytes received
body = verify_loomcycle_delivery(raw, request.headers.get("X-Loomcycle-Signature", ""), SECRET)
if body is None:
    abort(401)
if already_seen(body["delivery_id"]):  # keep ids at least 300 s
    return previous_answer(body["delivery_id"])
```

`verify_loomcycle_delivery` returns the parsed body, or `None` when the
signature fails or the body has no `delivery_id`/`hook_name`.
`verify_loomcycle_signature` is the bare check: `True` only for a signature
made within `tolerance_sec` (default 300) of now; a malformed header, a stale
or future `t`, or a wrong MAC is `False`. Standard library only; the compare
is `hmac.compare_digest`. Give each receiver its own signing secret, so a
delivery captured at one cannot be replayed to another.

## Development

```bash
# One-time setup:
python3 -m venv adapters/python/.venv
adapters/python/.venv/bin/pip install -e adapters/python[dev]

# Run tests (offline):
make python-test

# Regenerate stubs after editing proto/loomcycle.proto:
make python-proto
```

The package commits its generated `loomcycle_pb2.py` /
`loomcycle_pb2_grpc.py` so end users don't need a working `protoc`
to install. Re-run `make python-proto` whenever the proto changes.

## Live integration test

To run the example end-to-end against a local loomcycle:

```bash
# In one shell — start loomcycle with gRPC enabled:
LOOMCYCLE_GRPC_ADDR=127.0.0.1:8788 \
LOOMCYCLE_AUTH_TOKEN=devtoken \
./bin/loomcycle --config loomcycle.yaml

# In another shell — run the example:
LOOMCYCLE_GRPC_ADDR=127.0.0.1:8788 \
LOOMCYCLE_AUTH_TOKEN=devtoken \
adapters/python/.venv/bin/python examples/python-cli/main.py
```

## License

Apache-2.0. Same as loomcycle.
