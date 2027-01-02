# gRPC surface (v0.5.5)

This guide is for operators running loomcycle behind a gRPC API.
HTTP+SSE stays the default and primary surface; gRPC is opt-in via
`LOOMCYCLE_GRPC_ADDR`. Both surfaces serve the same store, the same
cancel registry, and the same agent loop — picking gRPC vs. HTTP is
a wire-format decision, not a feature decision.

For the agent-loop architecture, see [ARCHITECTURE.md](ARCHITECTURE.md).
For the public roadmap, see [PLAN.md](PLAN.md). For the full proto
schema, see [`proto/loomcycle.proto`](../proto/loomcycle.proto).

## When to choose gRPC

| Situation | Recommendation |
|---|---|
| HTTP/JSON consumers (browsers, curl, simple scripts) | **HTTP+SSE.** Default. No client codegen. |
| Polyglot service mesh (Go, Python, Java, Rust services calling loomcycle) | **gRPC.** Strongly typed; one .proto, every language gets a client. |
| Tight latency/throughput on a hot internal path | **gRPC.** HTTP/2 multiplex + protobuf framing is ~30% faster than chunked-JSON SSE for streaming workloads. |
| Migration from another gRPC-native runtime | **gRPC.** Fewer wire-shape mismatches in the adapter layer. |
| Async Python services using `asyncio` | **gRPC** via [`adapters/python/`](../adapters/python/). HTTP+SSE in Python needs a manual SSE parser. |

The two surfaces coexist on the same process — running with both is
the right answer when you have a mixed consumer base, or while
migrating. They share the same backpressure semaphore: every concurrent
run still counts against `LOOMCYCLE_MAX_CONCURRENT_RUNS` regardless of
which wire opened it.

## Configuration

gRPC is off by default. To turn it on, point `LOOMCYCLE_GRPC_ADDR` at
a TCP listener address:

```sh
# Both wires running side by side:
export LOOMCYCLE_HTTP_ADDR=":8787"
export LOOMCYCLE_GRPC_ADDR=":8788"
export LOOMCYCLE_AUTH_TOKEN="<bearer-token>"
./bin/loomcycle --config loomcycle.yaml
```

```sh
# gRPC-only deployment:
unset LOOMCYCLE_HTTP_ADDR    # or set to the empty string
export LOOMCYCLE_GRPC_ADDR=":8788"
export LOOMCYCLE_AUTH_TOKEN="<bearer-token>"
./bin/loomcycle --config loomcycle.yaml
```

`:8788` binds every interface. With no `LOOMCYCLE_AUTH_TOKEN`, no config
`principals:` and no admin operator token the server is in open mode, and it refuses to start on a
listener beyond loopback — HTTP or gRPC — unless `LOOMCYCLE_ALLOW_OPEN_MODE=1`
is set. For a local open-mode test, bind `127.0.0.1:8788`.

In open mode the listener also refuses, as HTTP does, a call that names
another host or comes from another site's page: `PERMISSION_DENIED`, with the
reason `open_mode_cross_site` in `google.rpc.ErrorInfo`. The call's
`:authority` must be a loopback address, `localhost`, the host of
`LOOMCYCLE_GRPC_ADDR` or the host of `LOOMCYCLE_PUBLIC_URL`; an `origin` must
match it. This covers `Health` too, and `LOOMCYCLE_ALLOW_OPEN_MODE=1` does not
lift it: on `0.0.0.0:8788`, a client that calls the server by a container's
service name (`loomcycle:8788`) or by a LAN address (`192.168.1.20:8788`) is
refused. Configure a token for such clients. `LOOMCYCLE_PUBLIC_URL` can name
one such host, but only one, and OAuth, passkeys and cookies use it too. With
a credential configured none of this applies.

There is no yaml equivalent for `LOOMCYCLE_GRPC_ADDR` — gRPC binding
is a deploy-time concern (port allocation, firewall, TLS termination)
rather than a feature toggle, so it lives in env-only.

| Setting | Env | Default | Notes |
|---|---|---|---|
| gRPC listener address | `LOOMCYCLE_GRPC_ADDR` | (off) | E.g. `":8788"` or `"127.0.0.1:8788"`. Unset → no gRPC server. |
| Bearer token | `LOOMCYCLE_AUTH_TOKEN` | (open mode) | Same token as the HTTP middleware. Empty, with no config `principals:` and no admin operator token → unauthenticated (open mode), which is refused on a non-loopback listener unless `LOOMCYCLE_ALLOW_OPEN_MODE=1`. |
| Build tags surfaced via Health() | `LOOMCYCLE_BUILD_COMMIT` / `LOOMCYCLE_BUILD_TIME` | (empty) | Set by your release pipeline. Adapters read these for compatibility checks. |

## Wire surface

The core run and agent RPCs of the `loomcycle.v1.Loomcycle` service are
below. The service also carries the substrate definitions, channels, memory,
documents, paths and the rest; `proto/loomcycle.proto` is the full list. Each
maps 1:1 to an HTTP route — wire-shape parity is a stability guarantee, so an
adapter can be trivially ported between the two.

| RPC | HTTP equivalent | Streaming | Notes |
|---|---|---|---|
| `Run(RunRequest) → stream Event` | `POST /v1/runs` (text/event-stream) | server-stream | Drives one fresh agent run end-to-end. |
| `Continue(ContinueRequest) → stream Event` | `POST /v1/sessions/{session_id}/continue` | server-stream | Continues an existing session. |
| `SpawnRunBatch(BatchSpawnRequest) → BatchSpawnResult` | `POST /v1/runs:batch` | unary | **RFC Y external fan-out (v0.33.0).** Spawn up to 32 fresh runs concurrently under the per-user admission gate; returns an index-aligned envelope (`results[]` of `SpawnResult` + `spawned`). Mode `"join"` (the default) returns when every child has settled; an optional `timeout_ms` bounds the wait, and a child the batch started that is still running then is cancelled and reported `cancelled` in its slot. Without `timeout_ms` the server's `LOOMCYCLE_BATCH_JOIN_TIMEOUT` (`1h`) only stops the wait: a child still running then is not cancelled — it comes back with its current status (`running`, or `queued`) and its ids, and goes on after the call returns. Either way its `error` says the join timed out, and the others are reported as usual. Mode `"detach"` returns once every child has started (status `"running"` with its `run_id`) or been refused in its slot; the runs go on after the call returns. A per-child failure rides in its `status`+`error`, never failing the batch; an empty or over-cap batch, a child with no `segments` or an invalid `parent_context` / `user_credentials`, an unknown mode, or `timeout_ms` with `mode:"detach"` → `INVALID_ARGUMENT`. A child may carry `idempotency_key`: a key already held by a run starts nothing and the child's `SpawnResult` is that run, `deduplicated: true` (a join waits for it; its timeout never cancels it — the child comes back with the run's current status, usually `running`, its ids, and an `error` saying the join timed out). A child (and `Run`) may also carry `max_wall_seconds`, a lifetime limit that belongs to the run: past it the run ends `cancelled` with `stop_reason` `wall_limit`; it is the time bound a `detach` child takes. A child (and `Run`) may carry `retention: "none"` to be a no-trace run, whose content is delivered and stored nowhere; what such a run cannot do is refused `FAILED_PRECONDITION` with code `retention_none_unsupported`. On `Run`, the same key makes the stream the existing run's — its `agent` frame envelope carries `"deduplicated": true`. |
| `ListTeamChannels(ListTeamChannelsRequest) → ListTeamChannelsResponse` | `GET /v1/_teamdef/{team}/channels` | unary | The channels a team declares for itself, each with its definition, the version that declares it (`declared_in`: `active`, `inactive` or `retired`) and its counts (`message_count`, `held_count`, `awaiting_hooks_count`). `ListChannels` never lists these. The team is resolved in the caller's tenant; an unknown team, or one in another tenant, → `NOT_FOUND`. Counts for a user-scoped channel are summed over every user. Read-only. |
| `PeekTeamChannel(PeekTeamChannelRequest) → PeekTeamChannelResponse` | `GET /v1/_teamdef/{team}/channels/{name}/peek` | unary | Messages on one of a team's own channels, addressed by team and local name; advances no cursor. Held messages are not listed. A user-scoped channel is read at the caller's own user; `user_id` reads another's only for a caller who may read any user's channel. A name the team does not declare → `NOT_FOUND`; a user-scoped channel with no user to read → `INVALID_ARGUMENT`. `PeekChannel` keeps refusing the stored name. |
| `ReleaseTeamChannel(ReleaseTeamChannelRequest) → ReleaseTeamChannelResponse` | `POST /v1/_teamdef/{team}/channels/{name}/release` | unary | Delivers the oldest held messages on one of a team's own channels to the team's readers. `count` defaults to 1 (at most 1000; out of range → `InvalidArgument`). Answers `released` (message ids), `released_count` and `still_held`; with nothing held it releases nothing. Addressed and confined as `PeekTeamChannel`, `user_id` included. |
| `DeleteRunTree(DeleteRunTreeRequest) → DeleteRunTreeResult` | `DELETE /v1/runs/{run_id}/tree` · `DELETE /v1/sessions/{session_id}?cascade=children` | unary | Delete a run and every descendant run (`run_id`), or every run of a session with their descendants (`session_id`); exactly one. The usage ledger is kept. Needs `runs:delete` and read access to the root. An unknown, already deleted or unreadable root returns zero counts, not an error. A tree with a live or paused run → `FAILED_PRECONDITION`, nothing deleted. Returns `{deleted_runs, counts, kept, not_reached}`. |
| `CompactRun(CompactRunRequest) → CompactRunResult` | `POST /v1/runs/{run_id}/compact` | unary | **v0.33.0.** Summarize a run's context (keyed on `run_id`). A live run must be PARKED — mid-turn, or not started yet (reason `run_queued`) → `FAILED_PRECONDITION`. Returns `{compacted, before_tokens, after_tokens, applied}` (`applied` ∈ `live`/`marker`/`noop`). |
| `GetAgent(GetAgentRequest) → Agent` | `GET /v1/agents/{agent_id}` | unary | Read one agent's status + usage. |
| `GetRun(GetRunRequest) → Agent` | `GET /v1/runs/{run_id}` | unary | `GetAgent` addressed by the run itself. An agent id can name many runs (every walk of a team is filed under `team:<name>`, which `GetAgent` cannot address) and `GetAgent` answers the latest; a run id names one. Same tenant / isolated-member `NOT_FOUND` fold as `GetAgent`. |
| `CancelAgent(CancelAgentRequest) → CancelAgentResponse` | `POST /v1/agents/{agent_id}/cancel` | unary | Cascades to children via `parent_agent_id`. |
| `ListUserAgents(ListUserAgentsRequest) → ListUserAgentsResponse` | `GET /v1/users/{user_id}/agents` | unary | Up to 100 runs. Status filter optional: the single `status` (verbatim, `""` = every status) or the repeated `statuses` (a run in any of them; `["all"]` = every status; an unknown status is `INVALID_ARGUMENT`), not both. `awaited_states` (`channel` / `interrupted` / `review` / `input` / `children`) lists only running runs blocked on one of those waits — it implies running, reads at most 1,000 running runs, and sets `truncated` when it left some unread. Same filters as HTTP `?status=a,b` / `?awaited_state=`. |
| `ListWalkRuns(ListWalkRunsRequest) → ListWalkRunsResponse` | `GET /v1/runs?walk_id=` | unary | One team walk's runs — the walk's own run (its `run_id` is the walk id) and every member it spawned, ordered by `started_at` then `run_id`, `limit` per page (0 = 100, at most 1000) with an opaque `next_cursor` (`""` on the last page). Not capped like `ListUserAgents`. Same tenant / isolated-member `NOT_FOUND` fold as `GetRun`, applied to the walk's own run; a foreign `cursor` is `INVALID_ARGUMENT`. The walk's own row carries `result` (as `GetRun` does), whose `terminal` names the end state the walk reached — absent when it failed or was cancelled; member rows leave `result` empty. |
| `ListWalks(ListWalksRequest) → ListWalksResponse` | `GET /v1/walks` | unary | Team walks, newest first, by `labels` (every one must match), `board_chunk_id` (with `board_scope`), `team` and `statuses`. Each row is a walk's own run with `team`, `terminal`, `team_progress`, `needs_person` and its labels in `parent_context.labels`. Only walks the caller may read; one a `read walk:` rule shows has `content` = `withheld` and no result, spec, draft, error or held review, here and in `GetRun`, `GetAgent` and `ListWalkRuns`; with an `open walk:` rule those two single reads, `GetTranscript` and `StreamRun` also give what was said, recorded in the audit trail. `limit` per page (0 = 50, at most 100); a page can be short, and only an empty `next_cursor` is the end. `tenant` is an admin's focus. |
| `ListWalkSteps(ListWalkStepsRequest) → ListWalkStepsResponse` | `GET /v1/walks/{walk_id}/steps` | unary | What happened at each step of one team walk, in the order the steps ended, while it runs and after: `step` (the `TeamStep` record; its outcome may also be `running` or `unfinished`), a decision state's `decision` (JSON), and `members`, the runs the step started, with their answers and the `verdicts` on them. `limit` is 1 to 200 (0 = 50); a page also ends when its texts reach 1 MiB, so only `next_cursor` `""` is the end. Who reads what is as over HTTP: `content` = `withheld` without the texts, `by_withheld` without who ruled. A page that a rule with the verb `open` shows is recorded first, else `UNAVAILABLE`. `INVALID_ARGUMENT` for a malformed id, limit or cursor. See [teams.md](configuration/teams.md#finding-a-projects-walks). |
| `StreamWalks(StreamWalksRequest) → stream WalkStreamFrame` | `GET /v1/walks/stream` | server stream | The run-state transitions of many team walks, by `labels` and `team`, for the walks `ListWalks` shows the caller (`content` = `withheld` and no `error` on one that only a rule shows); `walks_only` leaves out the runs in them. The first frame is `open`: list the walks after it. `run_state` is one transition; on a walk's own row `needs_person` is set when it changes. `gap` says events were lost: list the walks again. A bad label is `INVALID_ARGUMENT`. |
| `ListChildRuns(ListChildRunsRequest) → ListChildRunsResponse` | `GET /v1/runs?parent_run_id=` | unary | One run's direct children — the runs whose `parent_run_id` is that run — of every status, ordered and paged like `ListWalkRuns`. Not the run itself, and not its grandchildren. Same tenant / isolated-member `NOT_FOUND` fold as `GetRun`, applied to the parent run; a foreign `cursor` is `INVALID_ARGUMENT`. No row carries `result`. |
| `GetTranscript(GetTranscriptRequest) → Transcript` | `GET /v1/sessions/{session_id}/transcript` | unary | Persisted event log; payloads are raw JSON bytes. |
| `WalkGroup(WalkGroupRequest) → WalkGroupResponse` | `GET` / `PUT` / `DELETE /v1/_walk_groups` | unary | How many team walks of a group run at once, one op-based RPC (`op`: `list`, `set`, `delete`). `list` returns each group's `max_running` and how many of its walks run and wait now (`running`, `queued`); every member may call it. `set` takes `name` and `max_running` (1 to 1000) and applies at once; `delete` takes `name`. Both are an admin's for any tenant and a tenant operator's for its own (`PERMISSION_DENIED` otherwise). A bad request is `INVALID_ARGUMENT`; no such group is `NOT_FOUND`, and a group with walks `FAILED_PRECONDITION`, with the HTTP code as the `ErrorInfo` reason (`walk_group_not_found`, `walk_group_in_use`). |
| `RetentionOverride(RetentionOverrideRequest) → RetentionOverrideResponse` | `GET` / `PUT` / `DELETE /v1/_retention/overrides` | unary | The timed override of an agent's no-trace mode, one op-based RPC (`op`: `list`, `set`, `clear`). `set` takes `agent` and `until` (RFC 3339, at most 24 hours ahead) and stores that agent's runs until then; `clear` ends it and reports `cleared`. Operator-only: an admin for any tenant, a tenant operator for its own (`PERMISSION_DENIED` otherwise). A bad request is `INVALID_ARGUMENT`; an override whose audit record could not be written is not set (`UNAVAILABLE`). |
| `TenantTelemetry(TenantTelemetryRequest) → TenantTelemetryResponse` | `GET` / `PUT` / `DELETE /v1/_telemetry`, `POST /v1/_telemetry:test` | unary | A tenant's own trace and metric export, one op-based RPC (`op`: `get`, `set`, `delete`, `test`). `set` takes a `policy` (`endpoint`, `protocol`, `headers_credential`, `signals` — `traces`, `metrics` or both, empty is `traces` — `sampler_ratio`); `test` sends one span (and, with metrics, one metric) to the stored endpoint and answers in `test`; every op answers with the stored `policy` and this replica's `status`. Operator-only: an admin for any tenant, a tenant operator for its own (`PERMISSION_DENIED` otherwise, also for naming another tenant). A policy the rules refuse is `INVALID_ARGUMENT`; `UNIMPLEMENTED` (`feature_disabled`) while the operator has not turned tenant export on; a set whose audit record could not be written is not made (`UNAVAILABLE`). See [CONFIGURATION.md](configuration/observability.md#tenant-telemetry-export). |
| `ModelConfig(ModelConfigRequest) → ModelConfigResponse` | `/v1/_model_config` and its siblings | unary | The models a tenant's or the deployment's runs use, changed without a restart. One op-based RPC (`op`: `get`, `update`, `delete`, `revisions`, `restore`, `test`, `provider_models`, `set_policy`); `patch_json` and `policy_json` take the JSON the HTTP bodies take, and `result_json` is the whole HTTP answer. An unset `base_revision` differs from 0 (a layer never set). For an admin or a tenant operator. A change the rules refuse is `INVALID_ARGUMENT` (`invalid_model_config`) with a `BadRequest` field violation for each entry, up to 4 KiB of them and then one that counts the rest; a save someone else's overtook is `ABORTED` (`revision_conflict`). See [tenant-models.md](configuration/tenant-models.md). |
| `MergeSubjects(MergeSubjectsRequest) → MergeSubjectsResponse` | `POST /v1/_ontology/subjects/merge` | unary | Fold one tenant ontology subject (`duplicate`) into another (`survivor`), each a document id or natural key: facts move, statements are copied onto the survivor (originals expired as merged), and the duplicate stays retired with `fields.merged_into`; then `merged` on the tenant's `memory/subjects` (`not_announced` says why when it was not). Operator-only: an admin (any tenant, via `tenant`) or a tenant operator for its own, holding write on both documents (`PERMISSION_DENIED` otherwise). A refusal carries a `google.rpc.ErrorInfo` reason equal to the HTTP code: `same_subject` / `not_a_subject` (`INVALID_ARGUMENT`), `subject_not_in_scope` (`NOT_FOUND`), `already_merged` / `merge_conflict` / `principal_conflict` (`FAILED_PRECONDITION`; `principal_conflict` when the two are bound to different users — the duplicate's user binding otherwise moves to the survivor). See [DOCUMENTS.md](documents/classification.md#merging-two-subjects). |
| `BindSubjectPrincipal(BindSubjectPrincipalRequest) → BindSubjectPrincipalResponse` | `POST /v1/_ontology/subjects/principal` | unary | Bind a tenant ontology subject (`subject`: document id, root chunk id or natural key) to the user it stands for (`principal`, a user registered in the tenant, any status), or clear the binding with an empty `principal`. Erasing that user then finds the subject: `ErasureReportResponse` / `ErasureExecuteResponse` list it in `bound_subjects` (`ErasureBoundSubject`: document id, natural key, path; `bound_subjects_withheld` counts the ones the caller may not read), and an execute unbinds it, announces `erased` (`not_announced` says why it did not) and keeps it. Operator-only, as `MergeSubjects`, with write on the subject's document. A refusal's `ErrorInfo` reason is the HTTP code: `invalid_request` / `not_a_subject` (`INVALID_ARGUMENT`), `forbidden` (`PERMISSION_DENIED`), `subject_not_found` / `principal_not_found` (`NOT_FOUND`), `binding_conflict` (`FAILED_PRECONDITION`, naming the subject that holds the binding), `unavailable` (`UNAVAILABLE`). See [DOCUMENTS.md](documents/classification.md#binding-a-subject-to-a-user). |
| `ListOntologyReleases(ListOntologyReleasesRequest) → ListOntologyReleasesResponse` | `GET /v1/_ontology/releases` | unary | The tenant ontology's releases, newest first — the copies taken when it was confirmed and on each applied or rolled-back change (`reason` `confirm`, `apply`, `rollback`, `catch_up`), the newest 50 kept — each `OntologyRelease` with `seq`, `content_version`, `fingerprint`, `actor`, `created_at` (unix ns) and `entries`. Writes nothing. Operator-only: an admin (any tenant, via `tenant`) or a tenant operator for its own; a release keeps text an edit or an erasure removed from the ontology, so a member, an isolated user and a token limited to certain agents are refused. A refusal's `ErrorInfo` reason is the HTTP code: `forbidden` (`PERMISSION_DENIED`), `unavailable` (`UNAVAILABLE`). |
| `DiffOntologyReleases(DiffOntologyReleasesRequest) → DiffOntologyReleasesResponse` | `GET /v1/_ontology/releases/diff` | unary | Compare release `from` with release `to`, or with the ontology as it stands when `to` is 0 (HTTP's `to=current`), entry by entry: each `OntologyEntryDiff` is `added`, `removed` or `changed` (`changed` lists `renamed`, `moved`, `kind`, `status`, `meaning`, `directives`), with its `before` and `after` `OntologyEntryState` (an absent side absent; `directives_json` is HTTP's `directives`). A rename keeps the chunk, so it is one changed entry. Writes nothing. Operator-only, as `ListOntologyReleases`. `ErrorInfo` reasons: `invalid_request` (`INVALID_ARGUMENT`: a `from` that is not positive, a negative `to`), `forbidden` (`PERMISSION_DENIED`), `release_not_found` (`NOT_FOUND`: no such release, or no ontology to compare with), `unavailable` (`UNAVAILABLE`). |
| `ApplyOntologyRollback(ApplyOntologyRollbackRequest) → ApplyOntologyRollbackResponse` | `POST /v1/_ontology/rollback` | unary | Roll the tenant ontology back to release `seq`: apply the plan of `PlanOntology` change `{op: "release", seq}` (`OntologyChange.seq`; each planned change carries `release`) with its `plan_fingerprint`. Planned again and refused unless the fingerprint is still the ontology's; the writes go through the ontology's own guards. `OntologyRollbackReport` has `applied`, `rename_jobs`, `matches`, `rollback_release`. With `run_questions`, the ontology's competency questions run before and after the write, and the answer's `questions_run` (`OntologyQuestionsCompare`: `before` and `after`, each an `OntologyQuestionsRun`, and `stopped_passing`) compares them; a refused or partial write answers none. Operator-only. `ErrorInfo` reasons, with HTTP's 409 body fields in its `metadata`: `plan_required` / `plan_stale` (`FAILED_PRECONDITION`, `metadata.fingerprint` the current one), `partially_applied` (`FAILED_PRECONDITION`, `metadata.applied` the writes made as HTTP's JSON array), `rename_job_pending` / `entry_locked` (`FAILED_PRECONDITION`), `invalid_request` (`INVALID_ARGUMENT`), and the plan's `entry_not_found`, `forbidden`, `unavailable`. `PlanOntologyRequest.run_questions` runs the same questions on a plan (`changes` may then be empty) and answers `PlanOntologyResponse.questions`, an `OntologyQuestionsRun` with each question's `out_of_force` and `would_fail` under the planned changes. See [DOCUMENTS.md](documents/competency-questions.md#competency-questions-rfc-gq-p7). |
| `AcceptOntologyChange(AcceptOntologyChangeRequest) → AcceptOntologyChangeResponse` | `POST /v1/_ontology/proposals` (`action: accept`) | unary | Accept a change or retire proposal of the tenant ontology (`chunk_id`), with the `plan_fingerprint` of its plan where the change needs one, and optionally `run_questions`. Answers `tenant`, `change_accepted` (`OntologyChangeAccepted`: the proposal, the entry, the op, what was applied, and a merge's `job`) and `questions_run` as `ApplyOntologyRollback` gives it. A retire with `merge_into` starts a `class_merge` job. An add, subject or scheme proposal is refused `not_a_change_proposal`: accept those over HTTP, which answers with the whole ontology state. Operator-only, as the HTTP route (`substrate:tenant` with document write; a tenant operator for its own tenant, an admin for any). `ErrorInfo` reasons: `not_a_proposal` (`NOT_FOUND`), `invalid_proposal` / `not_a_change_proposal` (`INVALID_ARGUMENT`), `not_pending` / `entry_locked` / `rename_job_pending` / `target_changed` (`FAILED_PRECONDITION`), `plan_required` / `plan_stale` (`FAILED_PRECONDITION`, `metadata.fingerprint`), `partially_applied` (`FAILED_PRECONDITION`, `metadata.applied`), the plan's `forbidden`, `invalid_request` and `unavailable`, and `ontology_write_failed` (`INTERNAL`). |
| `GetOntologyJob(GetOntologyJobRequest) → OntologyJobResponse` | `GET /v1/_ontology/job` | unary | The tenant's ontology job — the class rename, class merge or concept re-tag carrying a change through the stored rows of the tenant scope and every user and agent scope: the unfinished one, else the one updated last; `job` absent when the tenant never had one. An `OntologyJobStatus` has `kind` (`class_rename`, `class_merge`, `concept_retag`), `from`, `to`, `to_tags`, `state` (`pending`, `running`, `blocked`, `done`, `abandoned`), `step`, `done` (rows per step), `error` (why it is blocked), `remaining` (rows left in the scope it is at), `scope`, `scopes_done`, `scopes_total`, `created_at`/`updated_at` (unix ns), and on a finished merge `alias` (`written` when the merged class's name became the survivor's `@renamed_from`, `not_written` when it stays a retired tombstone). Writes nothing. Operator-only, as `ListOntologyReleases`. `ErrorInfo` reasons: `forbidden` (`PERMISSION_DENIED`), `unavailable` (`UNAVAILABLE`). `PlanOntology`'s job block (`OntologyRenameJobPlan`) has `kind` (`class_rename`, `class_merge` or `concept_retag`); a merge is planned as `OntologyChange` op `merge` with `into` (the survivor); a concept rename or move or a scheme rename that moves a tag carries a `concept_retag` block with `tag_moves` (`OntologyTagMove`: `from`, `to`, the topmost only) and the rows per step (`chunk_tags`, `document_tags`; `classification_tags` not counted), as HTTP's `job`. |
| `ResumeOntologyJob(ResumeOntologyJobRequest) → OntologyJobResponse` | `POST /v1/_ontology/job/resume` | unary | Give the unfinished job one slice of work under the ontology rename lease, as the next class rename or concept move would; answers with the job as the slice left it. `id` (from `GetOntologyJob`) is required; the resume is refused unless that job is still the unfinished one. Operator-only. `ErrorInfo` reasons: `job_not_found` (`NOT_FOUND`: no unfinished job, or not the one `id` names), `job_busy` (`FAILED_PRECONDITION`: another call holds the lease; retry later), `invalid_request` (`INVALID_ARGUMENT`: no `id`), `forbidden` (`PERMISSION_DENIED`), `unavailable` (`UNAVAILABLE`). `PlanOntology`'s `OntologyPlannedChange.job` carries a class rename's job block (`OntologyRenameJobPlan`: steps, `runnable`, `blocked`, collisions, the `running` job), as HTTP's `job`. |
| `RefitLensMap(RefitLensMapRequest) → RefitLensMapResponse` | `POST /v1/_ontology/lenses/refit` | unary | Refit one lens's 3D map of the tenant's documents now and place the documents on it, instead of waiting for the projection sweeper (RFC HU). `lens` is required: a lens of the Lenses section in force, or `raw`. The answer gives `status` (`fitted`, `raced` or `skipped`, with `note` saying why nothing was fitted), `version`, `lens_version`, `documents`, `placed`, `removed` and `more`. Operator-only. `ErrorInfo` reasons: `lens_unavailable` (`FAILED_PRECONDITION`: no lens of the name in force, or a subspace lens with no fitted basis yet), `invalid_request` (`INVALID_ARGUMENT`: no `lens`), `forbidden` (`PERMISSION_DENIED`), `unavailable` (`UNAVAILABLE`). |
| `ListReviewQueue(ListReviewQueueRequest) → ListReviewQueueResponse` | `GET /v1/_statements/review` | unary | The statement review queue: a document scope's proposed relations (or `filter.status`), narrowed by a `ReviewQueueFilter` (`method` prefix, `kind(s)`, `actor`, per-end `*_document_id` / `*_under_path`, `min_confidence`, `created_before/after` in unix ns, `has_judge_verdict`, `judge_verdict`; proto3 `optional` where unset differs from zero), newest first, each statement as its JSON in `statements_json`; with `summarize`, `summary` (counts by kind, method, from-path prefix and judge verdict) and `total`. Rows the caller may not read are left out. Open to an admin, a tenant operator and a member. See [DOCUMENTS.md](documents/reviewing-relations.md#reviewing-proposals-in-bulk). |
| `RuleStatements(RuleStatementsRequest) → RuleStatementsResponse` | `POST /v1/_statements/rule` | unary | `action` `accept`, `reject`, or `demote` (live asserted statements back to proposed: an admin or tenant operator only, `reason` required, a person's or an operator-ruled statement left and reported; see [DOCUMENTS.md](documents/reviewing-relations.md#reviewing-proposals-in-bulk)). Accept or reject up to 1000 statements by `ids` or by `filter` (set `has_filter`, so an empty filter — the whole queue — can be named). Unset `dry_run` is a dry run (`matched`, `to_rule`, `sample_json`, `breakdown`; a rejected statement named in an accept by `ids` is left out of those and reported in `items` as `not_a_proposal`, as the real call reports it); the real call needs `expect_count` = the dry run's `matched` (`FAILED_PRECONDITION` `queue_changed` otherwise), rules each as a single accept/reject would (except that an accept by `ids` never reverses a rejection: such a statement is reported `not_a_proposal`), with per-statement `items`, and returns `ruling_id`; each statement records `ruled_by: bulk:<ruling_id>`. An admin or tenant operator (write on each from-document), or a member holding the access-control action `review` on the from-document's path; what the caller may not rule on is only counted (`skipped`). `ErrorInfo` reasons: `invalid_request` (`INVALID_ARGUMENT`), `forbidden` (`PERMISSION_DENIED`), `queue_changed` (`FAILED_PRECONDITION`), `unavailable`. |
| `RevertRuling(RevertRulingRequest) → RevertRulingResponse` | `POST /v1/_statements/revert` | unary | Undo a bulk ruling, or a review policy's: statements nothing changed since go back to their status before (a rejection's tombstone lifted); changed ones are listed in `items` with error `changed` and left. Same authority as `RuleStatements`; `ruling_not_found` (`NOT_FOUND`) for an unknown ruling. Returns `revert_id`. |
| `ListRulings(ListRulingsRequest) → ListRulingsResponse` | `GET /v1/_statements/rulings` | unary | The scope's bulk rulings and reverts, newest first (`limit` 20 by default, at most 100; `after` = `next_cursor`). Each `RulingRecord` names what it selected as a `RulingSelector` (`filter` with `has_filter`, or `ids_count` — never the ids; `reverts` on a revert; `policy` — a `RulingPolicy` `{version, source, run_id}` — on a review policy's ruling; `judge` — a `RulingJudge` `{run_id, agent}` — on a judge run's ruling, action `judge`) and whether it was reverted (`reverted_by`). An operator sees all, a member its own. Every review request also takes `scope_id` with `scope: "user"` (another subject's user scope: an admin's, or a tenant operator's within its tenant; anyone else `PERMISSION_DENIED` `forbidden`); `ReviewQueueFilter` takes `method_exact`, `kind_exact`, `from_path_prefix`, `from_unfiled`, `review_route` (`judge`: the proposals the policy left for the judge agent) and `judge_audit` (`pending` / `confirmed` / `overturned`: a judge's acceptances by audit state, with `status`; see [the judge agent](documents/reviewing-relations.md#the-judge-agent)), and each `ReviewQueueGroup` carries the `filter` that selects exactly it. |
| `ApplyReviewPolicy(ApplyReviewPolicyRequest) → ApplyReviewPolicyResponse` | `POST /v1/_statements/apply_policy` | unary | Run the tenant's review policy (the ontology's Review section, or the one `@auto_assert` implies) over the proposals already in the queue, narrowed by an optional `filter` and `scope_id` as for the other review RPCs (unset = every proposal; `status`, if set, must be `proposed`). Unset `dry_run` is a dry run: `matched`, `accept` / `reject` / `judge` / `human`, per-rule `rules` (`PolicyRuleCount`; rule 0 = none matched), `to_rule`, `deferred`, `sample_json`. The real call needs `expect_count` = the dry run's `matched` (`FAILED_PRECONDITION` `queue_changed` otherwise) and rules at most `max` (1000) accepts and rejects as one ruling (`ruling_id`, undone by `RevertRuling`), each recording `ruled_by: policy:<rule>@<ontology version>`, and sets or clears the judge routing of the rest (`marked`). An admin or tenant operator only: a member is `PERMISSION_DENIED` `forbidden` even holding `review`; `INVALID_ARGUMENT` `invalid_request` when no policy is in force or the Review section has issues. See [DOCUMENTS.md](documents/reviewing-relations.md#review-policies). |
| `DirectoryInspect(DirectoryInspectRequest) → DirectoryInspectResponse` | `GET /v1/_users/{subject}` | unary | One subject's activity, chats, memory, documents, budget and usage, in the caller's own tenant (no tenant field). Under `git.author.mode: user` it also carries `git_author` (`GitAuthor`: `name`, `email`, `source` `verified` or `fallback`), who that person's commits name as author, computed as the HTTP read computes it; unset in any other mode. Operator-only (`substrate:tenant`). |
| `Health(HealthRequest) → HealthResponse` | `GET /healthz` | unary | Unauthenticated. Returns build commit + uptime. |

**Per-run `sampling` + `compaction` (v0.33.0).** `RunRequest` and
`ContinueRequest` carry optional `Sampling` and `Compaction` messages —
per-run overrides merged per-field over the agent's own (mirroring the HTTP
`sampling`/`compaction` body fields). Every scalar uses proto3 `optional` so
"unset" (inherit the agent's value) is distinct from an explicit zero — a
`temperature` of `0.0` stays deterministic, `enabled: false` stays "off".
`BatchSpawnRequest.spawns` reuses `RunRequest`, so a fan-out child sets these
the same way.

**Per-run `context.evict`, and the `context_evict` event.** The `Context`
message carries `evict` (a `ContextEvict` message with `apply`: `deferred` |
`now`). Sending the message, even empty, lets the run's agent evict tool
results. A `context_evict` frame carries its payload in `Event.context_evict`
(`phase`, `tool_use_ids`, `reason`, `trigger`, `now`, `freed_chars`).
`ContextEvict` also carries the automatic rules: `tool_results` (a
`ContextEvictToolResults` message; sending it, even empty, turns the policy
on), `duplicates`, `duplicates_changed` and `duplicates_tools`. An empty
`exclude_tools` or `duplicates_tools` list means "not given" on gRPC, so it
cannot clear an agent's own list; the HTTP body can, with `[]`. `trigger` is
`self` (the agent asked), `policy` (an old large result), `duplicate` (a
repeated call returned the same text) or `superseded` (a repeated read returned
newer text). See
[Context and compaction](configuration/context-and-compaction.md#evict--let-the-agent-take-tool-results-out-of-its-own-context).

**Per-run `prompt_cache`.** `RunRequest.prompt_cache` and
`ContinueRequest.prompt_cache` (a `PromptCache` message: `conversation`
`auto` | `off`, `ttl` `5m` | `1h`) choose what the provider is asked to cache
for this run, merged per field over the agent's block. An empty string is unset
(inherit); any other value is `INVALID_ARGUMENT`. In a batch, only the child
that sent it fails, in its own result.

**Per-run `routing`.** `RunRequest.routing` and `ContinueRequest.routing` (a
`RunRouting` message: `queue_aware`, `switch_after_ms`) are the run's own
`routing:` block — how the agent's tier candidates are walked when the run
starts (see CONFIGURATION.md, "Per-agent `routing:`"). Unset leaves the
agent's block; a present message replaces it whole, so an empty one turns
queue-aware routing off for the run. `queue_aware` where the run resolves to a
provider/model pin — the agent's, or one the request makes with `model` — and a
negative `switch_after_ms` are `INVALID_ARGUMENT`; an agent with
`allow_overrides: false`, or a token whose overrides policy leaves `routing`
out, refuses it with `PERMISSION_DENIED`. A batch child and a configured run
carry it the same way.

`HostAllowlist` is a wrapper message rather than a `repeated string`
field directly so the proto can encode the three-state `*[]string`
semantics from the HTTP API:

| Field present? | List value | Effect |
|---|---|---|
| absent | — | No narrowing; operator's static allowlist is the floor. |
| present | `[]` | Deny-all: agent gets no network access. |
| present | `["foo.com"]` | Intersection with operator's static allowlist. |

`allowed_hosts` is **caller-authoritative** — a trust boundary, never
filled in by a model. See [TOOLS.md](tools/url-allowlist.md#per-request-url-allowlist-http--webfetch--websearch) for the
underlying policy layer.

### Suggested next message

`RunRequest.suggestions` and `ContinueRequest.suggestions` (a `Suggestions`
message: `optional bool enabled`, `optional int32 max_words` 2..30) set whether
an interactive run suggests the operator's next message at each park (RFC IS),
merged per field over the agent's `suggestions:` block. A run may turn them off;
turning them on for an agent without the block is `INVALID_ARGUMENT` naming
`suggestions`, as is a `max_words` out of range. `CreateConfiguredRun` keeps it
for the start; a batch child ignores it.

The suggestion arrives as a `prompt_suggestion` event
(`Event.prompt_suggestion`: `text`, `since_turn`) after the park's
`awaiting_input`. It is never stored, so a replay has none, but `StreamRun`
sends the current one again after the park's `awaiting_input`, on the replica
that runs the run.

On `RunInput`, `suggestion_used` says the turn is the suggestion shown, and
`skip_suggestion` asks for none at the next park. When a run makes none, and
what one costs: [CONFIGURATION.md](configuration/suggested-next-message.md#suggested-next-message).

## Access-control management RPCs

Groups, access-control lists, bindings and the authz questions have four op-dispatched RPCs, shaped like `OperatorTokenDef`: `rpc X(SubstrateRequest) returns (SubstrateResponse)`. `input_json` is the HTTP route's JSON body plus `"op"` and, for an admin, a `"tenant"` focus (the route's `?tenant=`); `output_json` is the route's JSON body. A refusal is `is_error: true` with the route's error body (`{"code": …, "error": …}`) and `error_info` carrying its category — the gRPC status stays `OK`, as for every substrate RPC.

| RPC | Ops | HTTP routes | Scope |
|---|---|---|---|
| `GroupDef` | `list`, `get`, `effective`, `create`, `delete`, `add_member`, `remove_member` | `/v1/_groups*` | `substrate:tenant` |
| `AclDef` | `create`, `update`, `put`, `get`, `list`, `retire`, `validate`, `catalog`, `names` | `POST /v1/_acldef`, `GET /v1/_acldef/names` | `substrate:tenant` |
| `AclBinding` | `list`, `create`, `delete` | `/v1/_aclbinding*` | `substrate:tenant` |
| `Authz` | `evaluation`, `evaluations`, `explain`, `simulate` | `POST /v1/_authz/*` | any principal, about itself |

The four RPCs and the HTTP routes call one implementation, and that implementation holds every gate: tenant confinement (an admin alone may focus another tenant), the tenant-operator floor for groups, lists and bindings (a member is refused on both transports: these routes are carved out of the member path — see *Who may call which RPC*), each op's own access-control question (a list write asks `author def:acl/<name>`, a retire `retire`, a binding write `author def:acl/*`, a group write `manage principal:group:*`, and a binding retire, group delete or member removal `retire def:acl/<name>` of each list it carries), the audit events and cache invalidation on every replica. `Authz` answers about the caller; naming another `subject` needs a tenant operator. None of them is reachable from inside a run. What each op returns and refuses is the HTTP route's; see the configuration guide's *Managing groups, ACL lists and bindings*.

```sh
# input_json is bytes, so grpcurl takes it base64-encoded; there is no
# reflection service, so point grpcurl at the proto.
grpcurl -plaintext -import-path proto -proto loomcycle.proto \
  -H "authorization: Bearer $LOOMCYCLE_AUTH_TOKEN" \
  -d '{"input_json":"'"$(printf '%s' '{"op":"create","name":"support"}' | base64)"'"}' \
  127.0.0.1:8788 loomcycle.v1.Loomcycle/GroupDef
```

The Python adapter's dispatch methods for these four RPCs ship separately.

## Streaming model

`Run` and `Continue` are server-streaming. The proto `Event` message
mirrors the agent loop's internal `providers.Event` 1:1, so every
event the loop emits is forwarded verbatim to the client.

The server emits **two synthetic registration frames** at the start of
every stream, before the first provider event:

| Frame index | `type` | `text` | Notes |
|---|---|---|---|
| 0 | `"session"` | `<session_id>` | Server-assigned (or echoed when caller supplied). |
| 1 | `"agent"` | `<agent_id>` | Plus `stop_reason=<parent_agent_id>` and `error=<JSON envelope: {agent_id, run_id, session_id, parent_agent_id}>`. The JSON envelope packs the four IDs without a proto change. |

These are wire-stable; adapters consume them by counting frames at
the head of the stream rather than parsing JSON repeatedly.
[`adapters/python/`](../adapters/python/loomcycle/client.py) swallows
both frames in `_drive_stream` and surfaces them as a `RunHandle` to
the caller's `on_handle` callback.

A run that cannot start at once (its user already has its cap of runs
active, or every run slot is taken) is accepted with status `queued`
and, after the two registration frames, the stream carries a `queued`
frame — `admission.reason` (`user_cap` | `tenant_cap` | `global_cap`) and
`admission.position` (1 = next to start) — then an `admitted` frame
(`admission.wait_ms`) when it gets a slot. A run can report `queued`
twice: waiting on its user's cap, then for a slot. `RunRequest.admission:
"reject"` refuses such a run at once with `RESOURCE_EXHAUSTED` instead;
any value other than `wait`, `reject` or empty is `INVALID_ARGUMENT`.
A sub-agent that waits for a sub-run slot reports `queued` with reason
`sub_run_cap` on its own stream, with no position; its status stays
`running`.
Until a queued run has started, `RunInput`, `RetuneRun`, `CancelTurn` and
`CompactRun` on it answer `FAILED_PRECONDITION` with `ErrorInfo.reason`
`run_queued` and `is_retryable` `true` (HTTP: 409, code `run_queued`). Nothing
was applied; make the same call again after the first frame that follows
`admitted`. `CancelAgent` ends the run while it waits.
`GetAgent` / `GetRun` report a queued run's current `queue_position` and
`queue_reason`.

Once a run is running, a model call that has to wait for its provider
(its call lane is full, or the provider has its cap of models in flight)
puts a `call_queued` frame on the stream — `admission.reason` (`lane` |
`models_in_flight`), `admission.position`, `admission.provider` and
`admission.kind` — then `call_admitted` (`admission.wait_ms`, with the
same provider and kind) when it gets its slot. A decision or an embedding
one of the run's tools makes reports the same way (`kind` `decision` /
`embedder`).

Real provider events follow: `text`, `tool_use`, `tool_result`,
`usage`, `retry`, `done`, `error`. Stream completion comes via either
a `done` frame followed by a clean half-close, or a gRPC status error
(see error mapping below).

A model call that breaks while it streams may be sent again. The `retry` or
`provider_fallback` frame that says so then has `retry.discards_attempt` or
`fallback.discards_attempt` set: drop the text, thinking and tool calls
received since the last `usage` frame, the turn starts over. A
`provider_fallback` frame carries its payload in `Event.fallback`.

The transcript is persisted to the store whether or not the gRPC
client stays connected, and `GetTranscript(session_id)` returns it. What
a client that disconnects, or whose call passes its deadline, does to the
run it started with `Run`, `Continue` or `StartConfiguredRun` depends on
the run, as on HTTP:

- **`interactive` or held for `review`**: the run goes on. Re-attach with
  `StreamRun(run_id)`, write to it with `RunInput`, and stop it with
  `CancelAgent(agent_id)`: ending the call does not. Keep both ids from
  the `agent` frame. To replace the run instead of returning to it, call
  `CancelAgent` first: a new `Continue`, or `Run` with its `session_id`,
  does not end it, and may be accepted beside it, so that both write to
  the one session. A parked interactive run ends by itself after
  `LOOMCYCLE_INTERACTIVE_IDLE_TIMEOUT` (default `1h`; `0` waits forever),
  and a held one only at its `review_ttl_seconds`, if that is set. While
  it waits a run lends its run slot but still counts toward its user's
  run cap.
- **Any other run** ends `cancelled`, `client disconnected` (or
  `caller deadline exceeded`).

A run that a `Run` call did not start but was answered with (its
`idempotency_key` was already held) goes on in either case.

**A client that stops reading** is handled as one that disconnected. On
every server stream, a message the client leaves no room for within
60 s (plus a second per 16 KiB of the message before it) ends the call
with `ABORTED`. Read each stream as it comes, or cancel the call: a
client that keeps it open and does not read loses it, even though its
connection still answers keepalive pings. A slow client that keeps
reading is not cut, and neither is a stream with nothing to send. A
stalled `StreamRun`, `StreamUserRunStates`, `StreamWalks` or download
ends alone and stops no run.

## Authentication

Bearer token via the standard `authorization` gRPC metadata header,
same token (and same env var) as the HTTP middleware:

```sh
export LOOMCYCLE_AUTH_TOKEN="$(openssl rand -hex 32)"
```

Client side (Python):

```python
client = LoomcycleClient(target="loomcycle.internal:8788", auth_token=os.environ["LOOMCYCLE_AUTH_TOKEN"])
```

Comparison is **constant-time** (`subtle.ConstantTimeCompare`) to
prevent token-recovery via timing side-channels. Empty
`LOOMCYCLE_AUTH_TOKEN` opens the surface (matches HTTP behavior).
Health() is exempt from auth so liveness probes don't need credentials.

## Who may call which RPC

Every RPC asks for a scope, and a principal is admitted to an RPC when it is admitted to the RPC's HTTP twin — with the two isolated-user exceptions below. A test compares the two gates for every RPC of the service.

- **Admin** (`substrate:admin`, and the legacy `LOOMCYCLE_AUTH_TOKEN`): every RPC.
- **Tenant operator** (`substrate:tenant`): every RPC except the operator plane — token minting (`OperatorTokenDef`), runtime admin (`PauseRuntime`, `ResumeRuntime`, `GetRuntimeState`, `ResolveProbe`, the snapshot RPCs) and `DirectoryTenants`. Each RPC confines it to its own tenant.
- **Member** (a non-isolated user token: `runs:*`, `channel:*`, no `substrate:tenant`): the run, read and channel RPCs its scopes name, plus the tenant RPCs a member reaches over HTTP — the definition families (`AgentDef` … `HookDef`, `TeamDef` — whose `run` and `cancel` ops also need `runs:create`, and `poll` `runs:read` — and `ScheduleDef` and `WebhookDef`, whose `create`, `fork`, hook-edit and un-retire ops also need `runs:create`), `Path`, `Document`, `Memory`, `CredentialDef` (it uses a tenant-scope credential and reads its metadata, but does not change one unless a rule allows `manage` on that name), `History` (its own chats only), `UsageReport`, `DirectoryUsers`, `TokenLimit` and `WalkGroup` with `op: list`, `AwaitChannels` and `BroadcastChannels` (which ask `substrate:tenant`, as `POST /v1/_channels/_await` and `_broadcast` do), the statement review RPCs (`ListReviewQueue`; `RuleStatements` and `RevertRuling` rule only where the member holds the access-control action `review`, and refuse one that holds it nowhere; `ApplyReviewPolicy` reaches the connector and is refused `forbidden`, an operator's alone), and a team's own channels (`ListTeamChannels` and `PeekTeamChannel` with `channel:read`, `ReleaseTeamChannel` with `channel:publish`). It is refused what an operator controls: `TokenLimit` `set` and `delete`, `RetentionOverride`, `TenantTelemetry`, `ModelConfig`, `DirectoryInspect`, `ErasureReport` / `ErasureExecute`, `MergeSubjects`, `BindSubjectPrincipal`, `ListOntologyReleases` / `DiffOntologyReleases`, `GetOntologyJob` / `ResumeOntologyJob`, `RefitLensMap`, `ApplyOntologyRollback`, `AcceptOntologyChange`, `Crypto`, `GroupDef` / `AclDef` / `AclBinding`, `ClientDef` (the apps that sign people in; a tenant operator registers its own tenant's, an admin any), and the operator plane.
- **Isolated user** (`substrate:user`): its own runs, `CredentialDef` for its own `scope: user` credentials, `Evaluation` (its own runs) and `Authz` about itself. Over HTTP it can also list the tenant's users and read its own chats; over gRPC `DirectoryUsers` and `History` ask `substrate:tenant`. `AwaitChannels` and `BroadcastChannels` are refused to it on both transports: they have no per-user twin.
- **A token limited to certain agents**: the run plane only, whatever its scopes.
- **`Calc`** (the `Calc` tool outside a run, `POST /v1/_calc`'s twin): every authenticated principal above — admin, tenant operator, member and isolated user — except a token limited to certain agents. It asks no scope and no access-control question: it is a pure function and reads no stored data. `input_json` is the tool's input and `result_json` its result. A refusal is a status whose `google.rpc.ErrorInfo` reason is the tool's error code, with `category`, `is_retryable`, `hint` and `pos` in its metadata: `INVALID_ARGUMENT` for a validation refusal (including `from` / `to`, which need a run), `FAILED_PRECONDITION` for a business one (`domain`, `step_limit`, ...), `UNAVAILABLE` for a transient one. Each call takes one from the token's run rate: `RESOURCE_EXHAUSTED` with `RetryInfo` past it.

A refusal at the gate is `PERMISSION_DENIED` with `insufficient scope: <scope> required`. Access-control lists are asked after the scope gate (`acl_denied: …`); `TokenLimit` asks each operation's own question (`read runtime:limits` to list, `manage runtime:limits` to set or delete), and `TeamDef` `run`, `poll` and `cancel` ask `run`, `read` and `cancel` of the team they act on, as does `CancelTurn` when the run it ends is a team walk. The member path is open to every `substrate:tenant` RPC except those whose HTTP route the operator keeps for itself, and the list of those is shared by both transports.

## Error code mapping

Server-side: [`mapRunnerErr`](../internal/api/grpc/server.go) plus the
direct `codes.NotFound` emissions in `GetAgent` / `CancelAgent` /
`GetTranscript`. The Python adapter inverts this in
[`_raise_from_grpc`](../adapters/python/loomcycle/client.py).

| gRPC code | Runner sentinel / HTTP status | Meaning |
|---|---|---|
| `INVALID_ARGUMENT` | `ErrUnknownAgent`, `ErrInvalidArgument`, `ErrUnknownProvider` / HTTP 400 | Bad request shape, unknown agent name, missing/invalid field. |
| `FAILED_PRECONDITION` | `ErrSessionRequired`, `ErrSessionBusy`, `ErrRunQueued` / HTTP 409 / 412 | Operator-state mismatch. Session-busy = another request in flight on the same `session_id`. Run-queued = the run addressed by `run_id` has not started yet. |
| `NOT_FOUND` | `ErrSessionNotFound` (Continue/GetTranscript), or unknown `agent_id` (GetAgent/CancelAgent) / `run_id` (GetRun) / `walk_id` (ListWalkRuns, ListWalkSteps) / HTTP 404 | Discriminate via message text — "session not found" vs. "no run found for agent_id" / "no run found for run_id" / "no walk found for walk_id". |
| `ALREADY_EXISTS` | `ErrAgentIDInUse` / HTTP 409 | Caller-supplied `agent_id` is already mapped to a live run. |
| `RESOURCE_EXHAUSTED` | `ErrBackpressure` / HTTP 429 | Concurrency semaphore rejected the run; retry with backoff. |
| `UNAUTHENTICATED` | (auth middleware) / HTTP 401 | Bad/missing bearer token. |
| `UNAVAILABLE` | (transport) / (no HTTP equivalent — connection error) | Channel can't reach the server. |
| `INTERNAL` | (default fallthrough) / HTTP 500 | Unexpected runtime error. |
| `CANCELED` | (stream send failed) / (client disconnected) | The stream broke mid-run. |
| `ABORTED` | (client stopped reading) / HTTP 409 `snapshot_in_progress` | The client took nothing for the stream's 60 s send deadline, or `CreateSnapshot` was called while the same replica was making another snapshot: call it again once that one is stored. |

## TLS and production hardening

The built-in listener uses **cleartext H2** — no TLS in the binary.
The expectation is that production deployments terminate TLS at the
ingress layer (envoy, nginx, ALB) or at a sidecar mTLS proxy. This
keeps the binary minimal and lets operators choose their cert-rotation
story.

Recipe — TLS via envoy sidecar:

```yaml
# envoy.yaml — terminate TLS on :443, forward cleartext to :8788
clusters:
  - name: loomcycle
    connect_timeout: 1s
    type: STATIC
    http2_protocol_options: {}
    load_assignment:
      cluster_name: loomcycle
      endpoints:
        - lb_endpoints:
            - endpoint: { address: { socket_address: { address: 127.0.0.1, port_value: 8788 } } }
```

Bind loomcycle to loopback (`LOOMCYCLE_GRPC_ADDR=127.0.0.1:8788`) when
TLS is terminated by a sidecar so external clients can't bypass it.

The loomcycle binary has no native TLS for the gRPC listener; terminate
it in front of the listener, as above.

## Adapters

| Language | Status | Path / package |
|---|---|---|
| Python (asyncio) | shipped v0.5.5 | [`adapters/python/`](../adapters/python/), `pip install loomcycle` |
| TypeScript / Node | HTTP+SSE only | [`adapters/ts/`](../adapters/ts/), `npm: @loomcycle/client` — gRPC adapter deferred |
| Go (in-tree) | n/a | Use the generated stubs at `internal/api/grpc/loomcyclepb/` directly. |
| Other | hand-rolled | Run `protoc` against [`proto/loomcycle.proto`](../proto/loomcycle.proto) for any [gRPC-supported language](https://grpc.io/docs/languages/). |

The proto is the source of truth — any language with a gRPC compiler
plugin works. Run `make proto` to regenerate the Go stubs after
editing; `make python-proto` for the Python stubs.

## Coexistence with HTTP

Both surfaces share:

- The store (`internal/store/`) — same SQLite/Postgres backend.
- The cancel registry (`internal/cancel/`) — a cancel issued via
  gRPC reaches a run started via HTTP and vice versa.
- The concurrency semaphore (`internal/concurrency/`) — every run
  competes for the same `LOOMCYCLE_MAX_CONCURRENT_RUNS` budget.
- The runner interface (`internal/runner/`) — wire-agnostic. The
  HTTP server satisfies it directly; the gRPC server delegates to
  the same instance.

Operator topologies — pick what your environment needs:

| Topology | When |
|---|---|
| HTTP only (`LOOMCYCLE_GRPC_ADDR` unset) | Default. Most consumers are scripts or browsers. |
| gRPC only (no `LOOMCYCLE_HTTP_ADDR`) | Locked-down internal service mesh; no curl/browser callers. |
| Both | Heterogeneous consumers, or a migration window between the two. Coexists cleanly — no extra resource cost beyond the second listener. |

## Health probe

```sh
grpcurl -plaintext localhost:8788 loomcycle.v1.Loomcycle/Health
```

Returns:

```json
{
  "ok": true,
  "commit": "<git-sha>",
  "built": "<RFC3339>",
  "uptimeSeconds": "1234"
}
```

Health() is unauthenticated (matches HTTP `/healthz`). Adapters running
compatibility checks log `commit` so an old client talking to a new
server is visible in metrics.

## Worked example — Python

```python
import asyncio, os
from loomcycle import LoomcycleClient, RunHandle

async def main():
    target = os.environ["LOOMCYCLE_GRPC_ADDR"]   # "127.0.0.1:8788"
    token  = os.environ["LOOMCYCLE_AUTH_TOKEN"]
    handle: RunHandle | None = None

    def on_handle(h: RunHandle):
        nonlocal handle
        handle = h

    async with LoomcycleClient(target=target, auth_token=token) as client:
        async for ev in client.run_streaming(
            agent="default",
            segments=[
                {"role": "user", "content": [
                    {"type": "trusted-text", "text": "Hello, loomcycle."}
                ]}
            ],
            on_handle=on_handle,
        ):
            if ev.type == "text":
                print(ev.text, end="", flush=True)
            elif ev.type == "done":
                print(f"\n[done {ev.stop_reason}]")

    if handle:
        # Continue, cancel, or read transcript using handle.session_id
        # / handle.agent_id later.
        ...

asyncio.run(main())
```

Full example: [`examples/python-cli/main.py`](../examples/python-cli/main.py).

## Worked example — Go in-tree

```go
import (
    "context"
    "google.golang.org/grpc"
    "google.golang.org/grpc/credentials/insecure"
    "google.golang.org/grpc/metadata"
    "github.com/denn-gubsky/loomcycle/internal/api/grpc/loomcyclepb"
)

conn, _ := grpc.Dial("127.0.0.1:8788", grpc.WithTransportCredentials(insecure.NewCredentials()))
defer conn.Close()
client := loomcyclepb.NewLoomcycleClient(conn)

ctx := metadata.AppendToOutgoingContext(context.Background(), "authorization", "Bearer "+token)
resp, err := client.Health(ctx, &loomcyclepb.HealthRequest{})
```

The generated Go stubs are committed at
`internal/api/grpc/loomcyclepb/` so the Go module builds without
running `protoc` on a fresh checkout.

## Limitations and open work

- **No native TLS in the binary.** Terminate at ingress / sidecar.
- **No reflection service.** `grpcurl` works against the proto file
  directly but won't autodiscover the schema. Reflection is a 3-line
  add when an operator asks for it.
- **A dropped `Run` / `Continue` stream is not resumed in place.** Its
  run is cancelled, unless it is interactive or held for review. To
  follow a run that is still going, open a new call:
  `StreamRun(run_id, from_seq)` replays the events after `from_seq` and
  then follows the run live (the twin of HTTP
  `GET /v1/runs/{run_id}/stream?from_seq=`), and `GetTranscript`
  returns the whole persisted event log.
  `StreamRun` checks its caller again every 30 seconds and ends, with
  status `OK` as on a disconnect, once the token is revoked or may no
  longer read the run. An `OK` end is therefore no proof that the run
  ended: read its status, or call again, and a revoked token answers
  `UNAUTHENTICATED`.
- **No twin of `GET /v1/_me`.** A gRPC caller cannot read its own
  principal, nor the `git_author` that route carries; read it over HTTP.
- **TS gRPC adapter not yet shipped.** TS callers stay on HTTP+SSE
  via `@loomcycle/client`. Tracked in [`PLAN.md`](PLAN.md).

For what the first gRPC release added (the wire-agnostic runner seam,
the synthetic registration frames), see the v0.5.5 section of
[`PLAN.md`](PLAN.md#v055--earlier). The decision history behind it is
kept outside this repository.
