# Teams

[All configuration pages](../CONFIGURATION.md)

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
- **Layering merges a team like any other map** ([§9e](config-layering.md#9e-config-layering--stacking-multiple-config-files-rfc-an)): an overlay can change one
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
page shows the same table. `loomcycle doctor` does not report it: it
reads no definitions from the store.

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

## A Starter that fans out over a document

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

## Limiting a loop

A team that sends work back needs a rule for when to stop. `max_iterations` caps
how often a walk may enter each state (default 10, at most 1000). A state may set
its own, and a transition may be limited by itself:

```yaml
states:
  - {state: develop, handler: {kind: agent, agent: dev}, max_iterations: 6, on_exhausted: ask}
transitions:
  - {from: review, to: develop, on: "pushback:rework", max_takes: 3, on_exhausted: ask}
  - {from: qa, to: develop, on: "pushback:defect", max_takes: 2}
```

- `max_takes` is how often one walk may take the transition. When it is selected
  once more, the walk goes to the state `on_exhausted` names, with the same output
  as its input.
- `on_exhausted` on a state says where the walk goes when it would enter the state
  once more than its cap allows. The state's handler does not run.
- A declared route is taken without asking anybody. Without one the walk ends with
  `status: "transition_cap"` (`capped_state`, `capped_transition`, `max_takes`,
  `take_count`) or `"iteration_cap"`, or asks a person first when it was started
  with `interrupt_on_cap`. There `continue` gives a transition one more take, and a
  state a fresh window.
- A step of the result that a used-up limit redirected has `limit: "transition"` or
  `"state"`.
- A route cannot lead to a starter that reads the walk's input. Two used-up states
  whose routes lead to each other do not go round: the walk ends with
  `iteration_cap`.
- The counts belong to one walk. A walk bound to a board card that is started again
  counts from zero.

One walk may be given other numbers, higher or lower, without a fork:

```json
{"op": "run", "name": "dev-team", "input": "…",
 "limits": {"max_iterations": 5, "states": {"develop": 4},
            "transitions": [{"from": "review", "on": "pushback:rework", "max_takes": 1}]}}
```

Each is 1 to 1000. A state or transition the team does not have is refused before
anything runs, and where a used-up limit leads stays the definition's. The walk's
run keeps them in `spec.team.limits`.

The counts are on the walk's own run: `team_progress` of `GET /v1/runs/{run_id}`,
and a `team_progress` event at each state the walk enters.

```json
{"state": "develop", "visit": 3, "iteration": 2, "iteration_limit": 4,
 "takes": [{"from": "review", "on": "pushback:rework", "to": "develop", "taken": 1, "max_takes": 1}]}
```

`limit` is set (`"transition"` or `"state"`) when a used-up limit sent the walk to
that state. At an end state there is no visit and no iteration.

A state's prompts can say which round it is: `${team.iteration}` of
`${team.iteration_limit}`, with `${team.iterations_left}` after this one.
`${team.takes_left}` is the fewest takes left among the limited transitions out of
the state, or, for a state with none, among those into it; it is empty when neither
has a limit. At 0 the reviewer above can still send work back, and it goes to `ask`.

## Limiting how many walks run at once

Several teams often share something that only carries so much: a repository, a
test bench, a budget. A **walk group** is one number for all of them. An operator
makes it:

```bash
curl -X PUT "$LOOMCYCLE_URL/v1/_walk_groups" -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name": "dev", "max_running": 2}'
```

and each team names it, at the top level of its definition:

```yaml
walk_limit: {group: dev}
```

- Every walk of every team of the tenant that names the group counts, whoever
  started it: a person, an agent, a schedule, a webhook, a subscription. The
  promoted version decides the group, so starting an older version by `def_id`
  does not leave it.
- A start over the limit is **queued**. The answer has the walk's `run_id` with
  `status: "queued"` and `queue_position`, and `GET /v1/runs/{run_id}` and
  `GET /v1/walks?status=queued` show the same with `queue_reason: "walk_limit"`.
  Walks start in the order they came. `"admission": "reject"` on the call
  refuses instead (`429 walk_limit`).
- `concurrency.max_queued_walks_per_group` (default 100) bounds how many wait.
  Past it a start is `429 walk_queue_full`, with `queue_capacity` and
  `queued_now`. A schedule tries again on its next tick; a webhook answers 503,
  so the sender delivers again.
- Changing `max_running` applies at once. Raised, the next walks start; lowered,
  nothing is stopped and nothing starts until fewer run.
- In a group there is one walk per board chunk: a start on a chunk that a walk
  of the group is on, running or waiting, is answered with that walk and
  `deduplicated: true`.
- A subscribed team does not queue. Its message waits on the channel.
- A walk that another walk of the group waits for runs at once, over the limit
  if need be. Waiting for it would never end.
- Cancelling a queued walk takes it out of the queue. Its `run_end` hook fires
  with `walk.started: false`.

| | |
|---|---|
| `GET /v1/_walk_groups` | the tenant's groups, each with `max_running` and its `running` and `queued` walks now; any member reads it |
| `PUT /v1/_walk_groups` | `{"name", "max_running"}` creates or changes one; an operator's |
| `DELETE /v1/_walk_groups?name=dev` | removes one; `409 walk_group_in_use` while a walk of it runs or waits |

The same three calls are the MCP tool `walk_group` (`op`: `list`, `set`,
`delete`), the gRPC RPC `WalkGroup`, and `listWalkGroups` / `setWalkGroup` /
`deleteWalkGroup` in the TypeScript client (`list_walk_groups` and so on in
Python). An agent inside a run has no tool for it. In the Web UI the groups are
on the Limits page, and a waiting walk says its place in the queue and can be
cancelled.

A team that names a group its tenant does not have does not start
(`409 walk_group_not_found`), and `op=verify` lists it.

**After a restart** the walks that were running are ended as before, and the
waiting ones start in their order. Two kinds are not kept and end with
`stop_reason: "queue_lost"`: a walk started inside an agent's run, and one whose
call carried a credential, which is never written to the database.

**After a crash** the dead server's walks keep their places until its runs are
found dead, so the queue stands still for that long: about 10 minutes on a single
server (`LOOMCYCLE_HEARTBEAT_STALE_MS`), and about two and a half in a cluster. To
go on sooner, cancel those walks. A server that is stopped normally leaves no such
gap.

## Watching a team walk live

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
the pause ends, however it ends. The question is already in the run's interrupts
(`GET /v1/runs/{run_id}/interrupts`) when the frame arrives. `GET /v1/runs/{run_id}` reports the same
`awaited_state` while the walk is paused, and the walk's transcript records the
pause as an `Interruption` `ask` call and its result.

A walk can be stopped before a `starter`, `agent` or `parallel` state starts its
members: name the state in `breakpoints` when the walk starts, or add it to the
armed set of a running walk with `PUT /v1/runs/{run_id}/breakpoints`
(`"develop"`, or `"develop:before_dispatch"`). The prompts are composed and no
member has been created. The question shows what each member will be asked, with
any `{{…}}` placeholder still as written. A starter's wave can be released in
steps (`release:<n>`); the members of an `agent` or `parallel` state start
together, so the answers there are `continue` and `abort`, and a `release` is
refused with the walk still paused. The time a pause takes is not counted against
the state's `timeout_ms`. A consolidator cannot be paused before: it judges the
work and starts none.

A breakpoint pause ends when somebody answers it, or when the pause is turned
off: a `PUT /v1/runs/{run_id}/breakpoints` whose set no longer holds the state's
`before_dispatch` lets the walk go on as if it had been answered `continue`, and
closes the question. The walk's result then reports `break_decision:
"disarmed"`. So `{"breakpoints": []}` clears every stop, the one the walk is
parked at included.

### Answering a pause from a program

The question's text is for a person. The same interrupt says it as data, in
`walk_pause`:

```json
{"interrupt_id": "intr_…", "question": "Team \"triage\": state \"wave\" paused …",
 "walk_pause": {
   "type": "breakpoint", "team": "triage", "state": "wave", "state_visit": 1,
   "wave_id": "wav_…", "wave_size": 3, "pending": 2,
   "prompts": [{"index": 1, "agent": "writer", "message": "…"}],
   "answers": ["continue", "release", "abort"]}}
```

Before an `agent` or `parallel` state there is no `wave_id`, and `answers` has no
`release`.

A walk stopped by `interrupt_on_cap` has `type: "iteration_cap"`, with `count`,
`max_iterations` and the states a reroute may name in `reroute_to`. Stopped at a
transition's limit it has `type: "transition_cap"`, with `transition` (the label),
`to`, `max_takes`, `count` and `reroute_to`. `prompts` is
what each pending run will be asked, up to 8 KiB each and 256 KiB together; one
that was cut has `truncated: true`. Prompts quote channel messages and other
agents' answers, so show them as plain text. The `interruption_pending` event and
the `_system/interrupts/pending` message carry `walk_pause` without them.

Answer with an `action` from `answers` in place of `answer`:

```sh
curl -X POST "…/v1/runs/r_4325…/interrupts/intr_…/resolve" -d '{"action":"release","count":1}'
```

`release` needs a `count` from 1 to `pending`, `reroute` a `state` from
`reroute_to`. An action that is incomplete or not offered is refused with 422 and
the walk stays paused. A text `answer` works as before: `continue`, `release:<n>`
or `reroute:<state>`, and anything else aborts the walk. The fields are the same
on `interruption_resolve` over MCP, `ResolveInterrupt` over gRPC and in both
client libraries.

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

### Finding a project's walks

Give a walk labels when you start it, and find it by them later:

```json
{"op": "run", "name": "dev-team", "input": "…", "mode": "detach",
 "labels": {"project": "p-17", "plan.item": "7"}}
```

```sh
curl "…/v1/walks?label=project:p-17&status=running"
# → {"walks":[{"run_id":"r_4325…","team":"dev-team","status":"running",
#     "parent_context":{"labels":{"project":"p-17","plan.item":"7"}},
#     "team_progress":{…}, …}], "next_cursor":""}
```

- **Labels** are at most 8. A name is lower-case letters, digits, `_`, `.` and
  `-`, starting with a letter, at most 63 characters; a value is 1 to 128 bytes
  of printable text. They are fixed once the walk starts, and every run in the walk
  carries them in `parent_context.labels`, a member's sub-agents too. A walk that
  a member starts keeps the outer walk's labels and may add its own, but not
  change one.
- **A label grants nothing by itself, and anyone who starts a walk can write any label.** Do
  not decide by a label who may act. Everyone who can read the walk reads its labels, so
  a value holding a secret the server knows is refused.
- **The listing** is newest first. `label` is repeatable and every one must match;
  `team`, `status` (repeatable, any of them), `limit` (1 to 100, default 50) and
  `cursor` narrow and page it. Without a label it lists every walk you may read, walks
  a schedule, webhook or subscription started included: those have no labels.
- **Who sees a walk** is the rule of `GET /v1/runs/{run_id}`: a tenant operator sees its
  tenant's walks, anyone else the walks they started and the ones a rule shows them (see
  below). An admin may name a `tenant`.
- A page can be short, or empty, while `next_cursor` is not: only an empty
  `next_cursor` is the end.
- A row has the walk's `terminal`, not its final text: read the run for that.

**Showing a project's walks to colleagues.** People see only the walks they started. To let
a group follow one project, an operator writes a rule on the label:

```yaml
acls:
  project-17:
    description: Follow the walks of project p-17
    rules:
      - { effect: allow, actions: [read], resources: ["walk:project/p-17"] }
acl_bindings:
  - { acl: project-17, group: p17-people, tenant: acme }
```

They then find those walks in the listing and on the live stream of walks, and read each
walk's run and the runs in it, as rows: the status, the starter, the labels, the state it is
in, which runs wait for a person, the tokens and the cost. Such a row says
`"content": "withheld"`, and has no `result`, `spec`, `draft`, `held_review` or `error`; the
`stop_reason` of a cancelled run is `cancelled`, without the reason somebody gave. The
transcript, the prompts and a run's own event stream stay closed, and nobody can steer,
cancel, answer or review another person's walk this way.

To let the group also read what was said, write `open` beside `read`, or instead of it, since
`open` includes `read`:

```yaml
      - { effect: allow, actions: [read, open], resources: ["walk:project/p-17"] }
```

Reading such a run alone then returns its input, final text, draft, held answer and error,
and the transcript and the event stream of every run in the walk can be read. The walk's
steps then show their answers and error texts too. Each of these reads is an audit record,
`walk_opened`. Rows in the listings and on the stream of walks stay
without content.

- **A conversation can hold personal data.** An agent that reads the memory of the person who
  started the walk may quote it, and `open` shows that to everybody in the group. Give `read`
  when people only need to see where the work stands.
- The prompt a run was built with stays closed, because the starter's memory can be written
  into it. So do the files a run made and the runs somebody started outside the walk, even in
  the same session.

- `walk:project/*` covers every value of the label and `walk:*` every walk that has a label.
  A walk without labels is never shown.
- When a walk has several labels, one allow is enough, and a deny on any of them refuses.
- In a value, write `/` as `%2F`, a space as `%20`, and `*`, `?` and `%` as `%2A`, `%3F` and
  `%25`.
- Since anyone who starts a walk chooses its labels, a label can show a person's own walk to
  the group. It can never open somebody else's.
- A token limited to some agents still sees only the walks those agents could have started,
  and an isolated member sees only its own.

**The walks of one task.** A walk started with `board_chunk_id` is found by that chunk,
with no label:

```sh
curl "…/v1/walks?board_chunk_id=3f2a…&board_scope=tenant&team=dev-team"
```

- It lists every walk that was started on the chunk, so a task that was walked three times
  has three rows. A start that found the task already at an end state is a row too.
- `board_scope` (`agent`, `user` or `tenant`) is optional and is refused without
  `board_chunk_id`.
- How often the work was sent back is in each row's `team_progress.takes`: add up `taken`
  for the transitions you count as returns, for example those whose `on` starts with
  `pushback:`. Only transitions with a `max_takes` are there. A return refused because its
  limit was used up is not counted.
- Unlike a label, the chunk is written by the server, from the start itself. It is not in
  `parent_context` of the walk's own row, only of its members'.
- Nothing is indexed by chunk: the server looks through the walks you may read. Name the
  `team` too when a tenant has very many.
- A server older than this filter ignores it and lists every walk.

**Which walks need a person.** A walk's row, here and in `GET /v1/runs/{run_id}`, has
`needs_person` while a run in the walk waits for one:

```json
{"count": 2, "waits": [
  {"kind": "pause", "run_id": "r_4325…", "state": "qa", "interrupt_id": "intr_…", "pause_type": "transition_cap"},
  {"kind": "review", "run_id": "r_24…", "state": "review", "agent": "reviewer", "expires_at": "2026-12-25T14:00:00Z"}]}
```

| `kind` | Meaning | How to answer |
|---|---|---|
| `pause` | the walk itself is paused: a breakpoint, or a used-up limit | resolve the interrupt |
| `question` | a run in the walk asked a person | resolve the interrupt |
| `input` | a run is parked for a message | `POST /v1/runs/{run_id}/input` |
| `review` | an answer is held for a verdict | `POST /v1/runs/{run_id}/review` |

`waits` names at most 20, oldest run first, and `count` has them all. The field is absent
when nobody is needed; waiting for a channel or for child runs does not count. It is worked
out when it is read. `partial: true` says that not every running run was looked at (a page of
walks with more than 500 of them, or a failed read), so there may be more waits: with a
`count` of 0 it means "not known". A walk started inside another shows its own pause on the
outer walk's row too, and its members' waits on its own row only.

**What happened at each step.** `GET /v1/walks/{walk_id}/steps` reads a walk's steps in
the order they ended, while it runs and after it has ended:

```json
{"walk_id": "r_43…", "status": "completed", "terminal": "done", "recorded": "full",
 "steps": [
   {"state": "review", "visit": 4, "handler": "agent", "agent": "reviewer", "outcome": "done",
    "edge": "conditional:changes", "next": "develop", "started_at": "…", "ended_at": "…",
    "members": [{"run_id": "r_51…", "agent": "reviewer", "status": "completed",
                 "answer": "The migration has no down step…", "answer_truncated": false}]}],
 "next_cursor": ""}
```

| `outcome` | Meaning |
|---|---|
| `done` | the state ran and the walk took `edge` to `next`. `cancelled_run` is set when a cancelled run took the `cancelled` transition |
| `failed` | the state failed, with `error` |
| `cancelled` | the walk was cancelled while the state ran |
| `skipped` | the state's own limit was used up, so it did not run. There is no `visit` |
| `running`, `unfinished` | the state has no recorded end: it still runs, or its server died or could not write |

- `limit` (`state` or `transition`) says a used-up limit sent the walk to `next`, or ended it
  when there is no `next`.
- `members` are the runs the walk started for that visit, oldest first, not the runs those
  started. At most 100 are listed, then `members_truncated` is set. States such as `vars`,
  `channel` and `decision` start none; a `decision` step has its answer as `decision`.
- `verdicts`, on a member that was held for review, are the rulings on its answers, oldest
  first: `{"verdict": "sent_back", "round": 1, "at": "…", "by": "maria", "feedback": "…"}`.
  See [How a hold ended](#how-a-hold-ended).
- `recorded` is `full`, `partial` (a step is `unfinished`), or `none`: the walk ran on a
  server that kept no steps.
- An answer and a feedback are each cut at 16 KiB. The whole text is in the member's run.
- `limit=` is 1 to 200 steps, 50 by default. A page ends earlier when its texts reach 1 MiB.
  Pass `next_cursor` as `cursor=` for the next one.
- Who may read it is who may read the walk. A colleague whom a rule shows the walk gets the
  steps and their labels, marked `content: "withheld"`, without answers and error texts. They
  see each verdict, its round and its time, but not the feedback. With the verb `open` they get
  the texts and the feedback too, and each page is recorded in the audit log. Neither is told
  who ruled: the page says `by_withheld: true`.

The same read is `list_walk_steps` over MCP and in Python, the `ListWalkSteps` RPC over
gRPC and `listWalkSteps` in the TypeScript client.

Each step is also a `team_step` event on the walk's run, for a client that follows its
stream. The event has the same fields, without members and answers.

**Watch them live.** `GET /v1/walks/stream` sends every change of the matching walks as
server-sent events: each walk's own run, and the runs in it.

```sh
curl -N "…/v1/walks/stream?label=project:p-17&walks_only=true"
```

- `label`, `team` and `tenant` narrow it as they narrow the listing, and the same walks are
  visible. One that only a rule shows you is sent without its `error` and marked
  `"content": "withheld"`. When the rule or your group membership is taken away, it stops
  coming within a minute. `walks_only=true` leaves out the runs inside the walks.
- `stream_open` comes first. Open the stream, then list the walks when it arrives: nothing
  falls between the two.
- `run_state` is one transition, with the fields of the per-user stream
  (`GET /v1/users/{user_id}/agents/stream`).
- When the runs that wait for a person change, the walk's own row is sent again with the new
  `needs_person`, about 0.2 seconds later (up to 2 for a run's question). `{"count": 0}` means
  that nobody is needed any more. An event without the field says nothing about it, so keep
  what you had. The end of a walk ends its waits.
- `stream_gap` says that your client fell behind and events were lost, with their number in
  `lost`. List the walks again.
- The server closes the stream after 30 minutes. Reconnect, and list again.

The per-user stream takes `label` too.

The listing is `list_walks` over MCP and in Python, the `ListWalks` RPC over gRPC and
`listWalks` in the TypeScript client. The stream is `stream_walks` (over MCP it collects
events for a bounded time), `StreamWalks` and `streamWalks`. In a cluster, upgrade every replica before
you use labels: an older one starts the walk without them.

### What a project's walks cost

A label does not book spend. Give the walk a usage key as well:

```json
{"op": "run", "name": "dev-team", "input": "…",
 "labels": {"project": "p-17"},
 "parent_context": {"function_key": "app:project:p-17"}}
```

Every model call in the walk is booked under that key: its members', their sub-agents',
and the calls the walk makes itself, such as a decision state.
`GET /v1/_usage?group_by=function_key` reports it.

- `parent_context` takes `function_key`, `root_agent_run_id` and `tier_at_run`, each at
  most 256 bytes, as on `POST /v1/runs`. They are on the walk's own run and on every run
  in it. Other fields of the object are ignored.
- A walk started inside a run keeps that run's values. It may fill an empty field; a
  different value for one that is set is refused.
- The key grants nothing, and anyone who starts a walk can write any key in their tenant.
- Walks started by a schedule, a webhook or a channel have no key.
- In the TypeScript client it is `parentContext` on `runTeam`. An older server ignores the
  field, and the spend then has no key: upgrade every replica first.

### One run's children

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

A member can be steered and retuned while it runs, as any run can, except that
turning on `wake_on_child_end` or `review` on one is refused with 400
(`InvalidArgument` over gRPC): what is held for review is its walk's to decide.
To hold a member's answer, arm `"<state>:review"` on the walk's breakpoints;
feedback on the held answer is then its next user turn.

Only the member itself can be written to. A helper it starts with `Agent
op=spawn` is driven by the member: if a hook holds the helper's answer it takes
a verdict, and a message or a retune is refused with 404. To change what a
helper does, write to the member that started it.

#### Stopping a member and stepping in

`POST /v1/runs/{run_id}/retune` with `{"interactive": true}` parks a member when
its current turn ends, instead of letting it finish. To stop it in the middle of
a turn, send the retune and then `POST /v1/runs/{run_id}/cancel`, which stops the
turn. The member then reads `awaited_state: "input"`, and:

- a message (`POST /v1/runs/{run_id}/input`) gives it another turn, after which
  it parks again;
- `{"interactive": false}` releases it. It finishes on its last answer and the
  walk goes on. If its turn was stopped and it has given no answer since, it is
  told to go on with its task instead, and finishes when it has;
- the state's `timeout_ms` does not run while it is parked;
- if the state is armed for review, each answer is held for a verdict first, and
  the member parks once it is approved. Parking never skips a verdict.

A parked member waits for as long as it takes, and its walk with it, except in a
walk a channel subscription started: that one is cancelled 24 hours after it
started ([Armed subscriptions](#armed-subscriptions--a-promoted-team-that-runs-itself)).
To limit the wait yourself, add `interactive_ttl_seconds` to the retune: when no message arrives within
it, the member is released as above. Its `stop_reason` is then `idle_timeout`,
which tells a release nobody made from one a person did. The time starts again
at each message, applies from the member's next park, and 0 removes it. The
park's `awaiting_input` event (`expires_at`) and its run-state frame
(`hold_expires_at`) say when it ends. Any other run refuses the setting: its park
has the operator's own idle timeout.

Cancelling a parked member (`POST /v1/agents/{agent_id}/cancel`) ends it as
cancelled, like one cancelled while it works.

### Reading and ruling on a held answer

A member held for review (`"<state>:review"`), like any run held for review, is
`running` with `awaited_state: "review"`. Its single-run read carries what is
held:

```sh
curl "…/v1/runs/r_7c1e…"
# → {"status":"running","awaited_state":"review",
#    "held_review":{"round":2,"expires_at":"2026-…","answer":"…"}, …}
curl -X POST "…/v1/runs/r_7c1e…/review" -d '{"decision":"approve","round":2}'
```

`held_review` is not the run's `result`, which a run has only once it has ended.
Send its `round` with the verdict. If somebody else sent the answer back in the
meantime the run is held at a later round, and the verdict is refused with 409
`{"code":"round_mismatch","round":3}` instead of ruling on a revision you have
not read. Without `round` a verdict rules on whatever is held. Listings leave
`held_review` out, as they do `result`. The same field and argument are on
`get_run` and `review_run` over MCP, `GetRun` and `ReviewRun` over gRPC, and in
both client libraries.

A plain message (`POST /v1/runs/{run_id}/input`) to a held member counts as
feedback: the member takes another turn on it and its new answer is held at the
next round, so an approval naming the earlier round is refused.

#### How a hold ended

When a held run acts on a verdict it writes a `review_verdict` event,
`{"verdict": "sent_back", "round": 2, "at": "…"}`, on its own stream and
transcript:

| `verdict` | Meaning |
|---|---|
| `approved` | the answer was approved |
| `sent_back` | rejected with feedback, or a message was sent to the held run. The feedback is the user turn that follows |
| `rejected` | rejected without feedback: the run ends |
| `expired` | nobody ruled before `expires_at` |
| `released` | review was turned off while the run was held. The run goes on as after an approval, but nobody approved the answer |

A run that is cancelled while held has no verdict, and a verdict that came too
late or for another round leaves none. If the server stops between a verdict and
the end of the run, the run is held again when it resumes: the round then has two
verdicts, and the later one counts.

The event does not say who ruled. That is stored apart, from the sign-in and never
from the request, and is `by` in the walk's steps, for the person who started the
walk and for operators. `by_tenant` is added when the reviewer is of another
tenant. A verdict without `by` was given by nobody, or by a caller with no
sign-in, a no-trace token, an agent, or through a server too old to pass the name
on. Erasing a person clears their name from the verdicts they gave in that tenant and
keeps the verdicts; deleting a run deletes its verdicts.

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

## When a person cancels a member

Cancelling one member of a walk (`POST /v1/agents/{agent_id}/cancel`) fails the
walk, unless the state says where to go instead:

```yaml
transitions:
  - {from: develop, to: review, on: success}
  - {from: develop, to: stopped, on: cancelled}
```

An `agent`, `parallel` or `consolidator` state may have a `cancelled`
transition beside its others. In a `parallel` state one cancelled member ends
the state: the other members are cancelled too. The next state receives what
this state was handed, not the unfinished answer, nothing is captured, and the
step in the walk's trace names the run in `cancelled_run_id`.

Only a cancel of the member itself takes it. A failure, a timeout, a limit that
ran out or an answer the provider cut does not, and cancelling the walk still
ends the walk. A starter needs no such transition: its cancelled run is
published to the sink, and the wave goes on.

## Where a canvas draws the states

`layout` holds what a canvas needs to draw the team. A walk never reads it, and it is
not in the content hash.

```json
"layout": {"nodes": {"review": {"x": 120, "y": 40}},
           "pattern": "polygon", "options": {"sides": 5}}
```

- `nodes` holds each state's position. They are always what is drawn.
- `pattern` names the arrangement that gave those positions, so a canvas can keep it when
  a state is added. The name is the client's own: 1 to 64 letters, digits, `_` and `-`.
- `options` are that arrangement's settings: at most 8, each a number, `true`, `false` or a
  text of at most 64 bytes. They need a `pattern`.
- A client that does not know a `pattern` shows the stored positions, and keeps `pattern`
  and `options` unchanged when it saves.
- A fork that sends `layout` replaces all of it, so send `pattern` again to keep it.

## A walk bound to a board card

`op=run` with `board_chunk_id` writes each state the walk enters to that Document
chunk's `status`, and a later run on the same chunk resumes from it.
`board_scope` is the chunk's Document scope: `user` (the default), `agent` or
`tenant`. For `tenant` the caller needs the tenant grant in both `memory_scopes`
and `sql_scopes`, as the `Document` tool does; an operator's call has it.

The status written is the state's id. Give a state a `board_status` when the board's
columns have names of their own:

```json
"states": [
  {"state": "developer", "board_status": "in_progress", "handler": {…}},
  {"state": "reviewer",  "board_status": "review",      "handler": {…}},
  {"state": "qa",        "board_status": "review",      "handler": {…}}]
```

- The walk writes `board_status` where the state has one, and resumes at the state the
  chunk's status stands for.
- States may share a status. The walk then resumes at the one listed first in `states`: a
  walk stopped in `qa` above starts again at `reviewer`, so work is repeated, not skipped.
- A status that stands for no state is read as a state id, so a card written before you
  added `board_status` still resumes. One that matches nothing starts at the entry.
- It is 1 to 64 bytes of printable text, and not the id of another state.
- `team_progress` and the run events keep naming states by their id.

The walk writes the card as an ordinary `Document` `update_chunk`, so everything
that refuses the caller that edit refuses the walk: access-control rules on the
document's path, a read-only `Document` tool mode, the guards on the tenant
ontology. A refused write fails the walk.

The runs a member starts itself with the `Agent` tool are not on the board and
are not checked by the walk. When their output has to pass a review, let the
member they work for write it: the walk holds a member's answer, not its
sub-agents'.

## What a member may do

A member runs with its own agent definition's grants. For the workspace, Git
network, crypto, webhook, document sync, restore, release and design-system
grants, what started the walk decides whether anything narrows them:

| The walk was started by | A member holds |
|---|---|
| a person (HTTP, gRPC, MCP), a schedule or an inbound webhook | its definition's grants, as a direct run of that agent does |
| a run (`TeamDef op=run` from an agent) | only what both its definition and that run hold |
| a channel subscription, when a person promoted the team | its definition's grants, as above |
| a channel subscription, when anything else promoted it | none of these |

The starter's access-control rules bind every member in each case. When a
starting run narrowed a workspace or Git grant, the refusal says so.

## Armed subscriptions — a promoted team that runs itself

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
  Postgres advisory lock (or a lease, with `cluster.session_lock: lease`) held
  for the whole walk, so two replicas never dispatch
  the same wave concurrently. Single-replica needs no coordinator.
- **A walk runs as its promoter.** Nobody asks for a subscribed walk, so it is
  confined by whoever last promoted the team: that caller's operator-key
  restriction and isolation, and (with access control, `LOOMCYCLE_ACL`) that
  caller's rules as they stand at each walk — `run team:<name>` is asked for
  the promoter, and every member is narrowed by the promoter's rules and asked
  `spawn agent:` for them. A deny, or rules that cannot be read, starts no walk
  and leaves the message on the source. So does a promoter whose user account
  was disabled, deleted or erased, or whose guest membership ended: promote the
  team again as somebody else to take it over. Promoting is what arms a team, so
  re-promoting is how you change whose authority it runs under. A team promoted
  before the promoter's confinement was recorded runs isolated, and one promoted
  before the promoter's identity was recorded runs without rules; both log once,
  and promoting the team again fixes either.
- **Who promoted the team decides what a subscribed walk's members hold.** When a
  person did (an operator or a member, signed in, outside a run), each member
  holds its own definition's workspace, Git network, crypto, webhook, document
  sync, restore, release and design-system grants, still bound by that person's
  access-control rules. Otherwise the members hold none of these: a run promoted
  the team, sign-in was off, the team comes from the yaml, or the promoter was
  not recorded. To give them, promote the team while signed in, outside a run. A
  yaml team cannot be promoted over the API: create the team there instead.

  ⚠️ **Any run that may publish to the source channel then sets off members with
  those grants**, even if it holds none itself, and its message is their input.
  Before you promote such a team, check which agents may publish to the channel.
- **Subscribed walks run as one system user** (`_system`), so no person's own
  credentials are used. What is kept per user, a durable workspace for example,
  is shared by all subscribed teams of the tenant.
- **A failing walk backs off** (exponential, capped at 10 minutes, cleared by a
  success). A failed walk does not ack its source, so without this a poison
  message would drive the same failure every tick.
- **Walks run side by side.** A replica runs up to 4 subscribed walks at once,
  of which one tenant has at most 2, and a team never has two. A walk with no
  place waits for one. A walk that waits for a person keeps its place while it
  waits, so a tenant with two such walks starts no other until one ends.
- **A subscribed walk is cancelled 24 hours after it started**, time spent
  parked or paused included, and gives up its place. Its members' runs are
  cancelled with it. ⚠️ If it had not acknowledged its message yet, a later sweep
  **runs the whole wave again, and it is billed again**; its failed results have
  gone to the sink. With the default `after_results` that is a walk still in its
  Starter, one with a member parked or held for review there included. A walk
  past its Starter, or with `ack: after_read`, has acknowledged the message, so
  it is not run again. Answer within a day, or set `interactive_ttl_seconds`.

  **The third time, the message is acknowledged instead.** When three walks of a
  team over one message were ended by the limit, the message leaves the queue
  without a result and is not run again. The number is fixed, and the count is
  kept in the database, per team and message, so a restart or another replica does
  not lose it. Only the limit counts: a walk that was cancelled or failed, or that
  a shutdown ended, adds nothing and clears nothing. Acknowledging or removing the
  message, or deleting the team or the channel, clears the count; promoting
  another version of the team does not. In a wave of several messages each has its
  own count, and one that came later keeps the walks it has left. With
  `ack: after_read` nothing is counted: the message is acknowledged before the
  wave runs.

  ⚠️ **Two consequences to know:**

  - **Messages read together are stopped together.** The count is per message,
    but the limit ends the whole wave. A message that was read in the same three
    walks as a stuck one also reaches three: it is acknowledged, and audited as
    stopped without a result, although nothing was wrong with it. With
    `per: message` its own runs may have published their results to the sink, each
    time. With `per: once` it never got a walk of its own. Set
    `source.batch: 1` if one message must not take others with it.
  - **Waiting counts.** Time parked (a review nobody answered, for example) or
    paused (the runtime is paused) is part of the 24 hours. Three such days now
    acknowledge the message, where before it was run again.

  You see it in three places: a warning in the log, an
  [audit record](audit-trail.md) `team_message_stopped` with the team, the
  channel, the message's id and the number of walks (never its content), and an
  alarm `team_walk_stopped`, which an admin sees as a banner in the Web UI and at
  `GET /v1/_authguard` and gets [by email](auth-guard.md#alarms-by-email) when
  that is set up. To run the message again, find out why its walks take a day,
  then publish its content anew: the old message stays readable on the channel,
  for example with the MCP tool `peek_channel` (the channel's `scope`, no
  `from_cursor`), until its TTL ends or the channel's `max_messages` pushes it
  out.

  To stop the repeats sooner, acknowledge the message yourself or retire the
  team. Retiring stops later walks, not the one already running: cancel that one
  too. The backoff does not stop the repeats: it is at most 10 minutes.
- **Each walk pins a database connection until it ends** in a cluster without
  `cluster.session_lock: lease`, so 4 walks hold 4. Their members' runs pin none,
  but need connections from the same pool to record their work: a small
  `storage.pg_max_open_conns` (about 4 to 6) can run out. The replica's background
  sweeps take theirs from it too, with none kept back for them, so long walks can
  hold those up for as long as they run. Raise it, or use `lease`.
- The sweep runs every 15 seconds: the worst-case latency between a message
  landing and its wave starting, when there is a place for the walk.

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

Because `oauth` / `local` `!prepend` ([§9e](config-layering.md#9e-config-layering--stacking-multiple-config-files-rfc-an)), `base,oauth` resolves to OAuth on top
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
