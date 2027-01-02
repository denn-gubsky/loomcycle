---
name: agent-teams
description: Agent teams — a TeamDef is a state-machine workflow (states + transitions + a per-state handler agent) that a team walks task-by-task, driven either by the deterministic op=run autopilot or by an LLM team/orchestrator.
aliases: [teamdef, teams, team]
---
An **agent team** is a workflow plus the agents that carry it out, captured as a
`TeamDef`. The definition is a **state-machine graph** — the graph *is* the
workflow, and it is domain-agnostic (software delivery, marketing, accounting,
research, …).

## The model

- **States** are the steps a unit of work passes through (e.g. `architecture` →
  `implementation` → `review` → `pr`). Each state binds a **handler**:
  - `agent` — one agent runs the step;
  - `parallel` — several agents fan out, then a `consolidator` agent reads their
    outputs and picks the outgoing edge;
  - `consolidator` — a standalone judging step (set `require_signal` on a state
    that approves work; see below);
  - `terminal` — an end state (no agent, no outgoing edges);
  - `starter` — dispatches a wave of runs from a channel or a document (see
    Starters below);
  - `decision` — asks a decision model and takes the transition its answer
    selects; no agent runs (see Asking a decision model below).
- **`timeout_ms`** on a handler bounds how long its runs may take (`0` or
  unset = no limit):
  - on `agent`, `parallel` and `consolidator` it bounds ONE execution of the
    handler — every run it starts (the agent, each fan-out member, the
    consolidator) — measured from when the state starts. When it runs out, the
    runs still going are cancelled and the state fails with
    `state "<id>" timed out: timeout_ms=<N> elapsed`, which ends the walk like
    any other handler failure;
  - on `starter` it bounds EACH spawned run, from its dispatch. A run that runs
    out is cancelled and publishes `status: "timeout"` to the sink (still one
    message per run); it does not count toward the wave's `wait`.
  - Time a run spends held for a review verdict does not count. A starter run's
    clock stops while it is held; a handler-wide clock stops while every run in
    flight is held.
- **A member that stops at its iteration limit** — it used every iteration its
  agent's `max_iterations` allows before it finished — is a failed member,
  though its own run is recorded completed. On an `agent` or `consolidator`
  state the walk fails with
  `sub-agent "<agent>" stopped at its iteration limit of <N> before it finished ...`.
  In a `parallel` state or a starter's wave it does not count toward `wait`;
  its entry in the `{"results": […]}` envelope is `ok: false` with that
  `error`, `status: "max_iterations"`, and its last answer, which may be
  incomplete, still in `output`. This is the agent's own limit, not the
  state's: a state entered more often than its cap ends the walk with
  `status: "iteration_cap"`.
- **A member whose answer was cut at the model's output limit**
  (`stop_reason` `max_tokens`) is treated as a cancelled member, though its
  own run is recorded completed. The walk does not pass the cut answer on. On
  an `agent` or `consolidator` state the walk fails with
  `sub-agent "<agent>" was cancelled: its answer was cut at the model's output limit (stop_reason=max_tokens) ...`.
  In a `parallel` state or a starter's wave it is a failed entry with that
  `error` and does not count toward `wait`. What it wrote before the cut is in
  its run's transcript. A member the provider stopped on `refusal`,
  `model_context_window_exceeded`, `content_filter` or a Gemini finish reason such as `safety`, `recitation` or `other` is treated the same
  way, its error naming that stop reason.
- **A state's prompts.** On `agent`, `parallel` and `consolidator` states,
  `system_prompt` adds this state's role to the agent's own system prompt and
  `input_template` is the user prompt. With no `input_template` the agent
  receives what the previous state handed over (the walk's input, on the entry
  state). An `input_template` replaces that hand-off — unless it contains
  `{{thread.output}}`, which is replaced by the hand-off, exactly as written
  and never expanded:
  `"input_template": "Tone: ${var.tone}\n\n{{thread.output}}"`.
  `{{thread.output}}` is not allowed in `system_prompt`, nor in a starter's
  `prompt` (a starter's runs get `{{starter.message}}`); `{{starter.message}}`
  is not allowed outside a starter.
- **A hand-off you do not trust.** An answer may quote a pull request, a log or
  a web page, and in the prompt that text stands beside the team's own words.
  `thread_as: "untrusted"` on an `agent`, `parallel` or `consolidator` state
  attaches the hand-off after the prompt instead, fenced as untrusted data:

  ```json
  {"state": "merge", "handler": {"kind": "agent", "agent": "merger",
    "input_template": "Check the verdict below and merge if it approves.",
    "thread_as": "untrusted"}}
  ```

  - On a `parallel` state it applies to every member. A state's `consolidator`
    gets its results envelope the same way. On the entry state it covers the
    walk's input.
  - `{{thread.output}}` is then refused in `input_template`. Without an
    `input_template` the agent gets the fenced text alone, so its own prompt or
    the state's `system_prompt` must say what to do with it.
  - The agent passes the text on with `"untrusted": [{"ref": "input"}]` on a
    spawn. A `code-js` agent reads it raw in `input.untrusted`;
    `input.trusted_prompt` is the prompt without it.
  - More than 1 MiB fails the state. An empty hand-off attaches nothing.
  - It does not cover `${var.*}`: a variable that `capture` filled from an
    answer is still prompt text. Use `capture` for short values such as a number
    or a branch name.
  - The fence lowers the risk; it does not make a model immune. An agent that
    holds a key should still check what it acts on.
  - The default, `"prompt"`, is the behaviour described above.
- **Messages to a running member.** A walk's runs take operator messages
  (`POST /v1/runs/{run_id}/input`) while they run. A message that arrives while
  a run is writing its final answer is answered: the run takes one more turn
  with it, and that answer is the one the walk reads and a Starter's sink
  publishes. Once the run has finished, a message is refused as not in flight
  (404) — it is never acknowledged and then dropped.
- **Transitions** are the edges between states, gated by an `on` label:
  `success` (advance), `pushback:<reason>` (loop back for rework),
  `conditional:<expr>`, or `cancelled` (somebody cancelled a run of the state).
  A consolidator picks its edge by signalling the label; a
  `decision` state takes `conditional:<answer>`. A state's outbound labels are unique, and every cycle is
  bounded by a per-state `max_iterations` cap so a workflow always terminates.
- **Limiting a loop.** A state may set its own `max_iterations`, and a
  transition `max_takes`: how often one walk may take it. Beside either,
  `on_exhausted` names the state the walk goes to when the limit is used up, for
  example a person's review: `{"from": "review", "to": "develop",
  "on": "pushback:rework", "max_takes": 3, "on_exhausted": "ask"}`. Without a
  route the walk ends with `status: "iteration_cap"` or `"transition_cap"`, or
  asks a person when it runs with `interrupt_on_cap`. In a state's prompts,
  `${team.iteration}`, `${team.iteration_limit}` and `${team.iterations_left}`
  say which round this is, and `${team.takes_left}` how many more rounds the
  state's limited transitions allow (those out of it, else those into it).
  `limits` on `op=run` gives one walk other numbers. The walk's run shows the
  counts as `team_progress`: in its read, and as an event at each state entered.
- **Finding walks.** `labels` on `op=run` (`{"project": "p-17"}`) are carried by
  every run in the walk; `GET /v1/walks?label=project:p-17` lists the walks that
  have them, newest first, and so does the `list_walks` MCP tool.
  `board_chunk_id` there lists every walk started on one task's chunk. A row's
  `needs_person` names the runs in the walk that wait for a person: a paused
  walk, a question, a run parked for a message, an answer held for review.
  `GET /v1/walks/stream` (MCP `stream_walks`) sends their changes live.
  A person sees the walks they started. A rule `allow read walk:project/p-17`
  also shows them colleagues' walks with that label, in the listing, in run
  reads and on the stream, as rows marked `content: "withheld"`: no result, spec, draft, error or
  held answer, and no right to act on the run. `open` instead of `read` also
  shows what was said (input, answers, transcript, event stream, step answers), each read
  recorded in the audit log, and still gives no right to act.
- **What happened at each step.** `GET /v1/walks/{walk_id}/steps` lists a walk's
  steps in the order they ended, while it runs and after: the state, its
  `outcome` (`done`, `failed`, `cancelled`, `skipped`), the transition taken,
  where it led, and the runs it started with their answers and, for one held
  for review, each ruling (`verdicts`: `approved`, `sent_back` with its
  feedback, `rejected`, `expired`, `released` when review was turned off). Each step is also a
  `team_step` event on the walk's run, without answers. `recorded: "none"` is a
  walk from a server that kept no steps.
- **What a walk cost.** `"parent_context": {"function_key": "app:project:alpha"}`
  on `op=run` books the whole walk under that key: every model call in it, a
  member's sub-agents included. Read it with `GET /v1/_usage?group_by=function_key`.
  A walk started inside a run keeps that run's key and may not change it.
- **`cancelled`** gives a walk somewhere to go when a person cancels one of its
  members: `{"from": "develop", "to": "stopped", "on": "cancelled"}`. Without it
  the walk fails, as any walk with a cancelled member did before.
  - It is for `agent`, `parallel` and `consolidator` states, beside their other
    transitions. A starter's cancelled run is published to its sink and its wave
    goes on.
  - One cancelled member ends a `parallel` state: its other runs are cancelled,
    whatever `wait` says.
  - The next state receives what this state was handed, not the unfinished
    answer. Nothing is captured. The step's `cancelled_run_id` names the run.
  - Only a cancel of the member takes it. A failure, a timeout, an iteration or
    wall-time limit and an answer the provider cut do not, and cancelling the
    walk still ends the walk. A consolidator cannot signal it.
- **`require_signal`** on a handler (default `false`) makes the consolidator name
  its edge. Without it, an answer with no `signal:` line advances on `success` —
  so a reviewer whose answer was cut off, or who forgot the line, approves the
  work. With `require_signal: true` such an answer, or one whose `signal:` is
  empty, fails the state and ends the walk:
  `state "<id>": consolidator "<agent>" answered without a signal line, and the state requires one (run <run_id>)`.
  Nothing is captured from it; read it by that run id. **Set it on every state
  that approves work**; leave it off where the consolidator only merges results.
  It is accepted on `consolidator` and `parallel` states and on an `agent` state
  with a `consolidator`, and refused on any other.

  ```json
  {"state": "review", "handler": {"kind": "consolidator", "agent": "critic", "require_signal": true}}
  ```

## Starters — a wave of runs from a channel or a document

A `starter` state dispatches a **wave**: one agent run per work item, each
result published to its `sink` channel (one message per run). Its `source`
says where the items come from:

- **A channel** — `source: {channel: "pr-events"}`. Each message is an item;
  `fanout.per: "message"` (one run each, `max` required) or `"once"` (one run
  holding the batch). `ack`, `wait`, `n`, `wait_ms`, `batch` shape the read.
- **A document** — `source: {kind: "document", path: "/specs/acme"}`. Each
  **top-level section** (the root's direct children, in order) is an item:
  - `path` is a fixed absolute path; `scope` is `user` (default — the tree of
    the person the walk runs as) or `tenant` (needs the tenant memory and SQL
    Memory grants a Document read needs);
  - `fanout.per: "chunk"` runs one agent per section and requires `max`;
    `"once"` runs one agent holding every section;
  - the document is read once, when the wave dispatches — an edit during the
    wave does not change the items;
  - more sections than `max` fails the walk (both numbers are named), and so
    does a document with no sections;
  - `ack`, `wait`, `n`, `wait_ms`, `batch` and `per: "message"` are refused —
    a document has no cursor and nothing to wait for;
  - a team whose entry state reads a document is never started automatically;
    run it with `op=run`.
- **The walk's input** — `source: {kind: "input"}`. The value the walk is
  run with is read once, when the wave dispatches, so a team starts from its
  own input in one `op=run` and processes exactly that input:
  - a JSON array is one item per element, in order; any other JSON value
    (an object, a string, a number) is one item, the value itself; text that
    is not JSON, or no input at all, is the item `{"text": "<input>"}`;
  - `fanout.per: "message"` runs one agent per item and requires `max`;
    `"once"` runs one agent holding every item. More items than `max` fails
    the walk (both numbers are named), and so does an empty array;
  - it must be the definition's `entry` state, and nothing may lead back into
    it — no transition (a pushback or conditional retry, a self-loop) and no
    cap `reroute`: its items are the input the walk was started with, so
    route a retry to a later state;
  - it may carry `schema`, the run form a client renders, as an `input`
    state does (no `input` state can come before the entry) — see The input
    form;
  - `source.channel`, `path`, `scope`, `select`, `wait`, `n`, `wait_ms`,
    `batch`, `ack` and `per: "chunk"` are refused — it reads no store and
    has no cursor;
  - it is never started automatically: there is nothing to watch.

Each run receives its item in `{{starter.message}}` (`{{starter.messages}}`, a
JSON array, for `per: "once"`); put the placeholder in `prompt.input`. A
document item is `{document_id, chunk_id, index, title, markdown}`, where
`markdown` is the section with everything under it. The item is data: a
`{{…}}` written inside it is never expanded. `binds` project fields of the item
into variables, e.g. `binds: {title: "$.title"}` → `${var.title}`.

Each sink message is `{wave, wave_size, index, agent, run_id, status, output,
structured, error}`, with absent fields left out:

- `output` is the run's final answer exactly as the agent wrote it;
- `structured` is that answer parsed as JSON, present when the agent has an
  `output_format` and its answer was a JSON object;
- a `status: "error"` or `"timeout"` message has `error` and no `output`; a
  `"rejected"` one has `error` and keeps the answer that was turned down (or
  never ruled on in time) in `output`, and in `structured` when it parsed,
  just as an `ok` one carries them;
- a run that stopped at its iteration limit is `status: "error"`, with
  `error` naming the limit, and keeps its last answer in `output` (and
  `structured`) the same way: it may be incomplete.

So a second Starter reading the sink binds the answer directly:
`binds: {answer: "$.output", verdict: "$.structured.verdict"}`. The Starter's
own output — the `{"results": […]}` envelope a consolidator or the next state
reads — carries the same bare answer in each result's `output`; the result's
`agent` and `run_id` say whose answer it is.

That holds across a walk: what one state hands the next, each result in a
`parallel` state's envelope, and the walk's own `final_text` are the agent's
answer exactly as written, with nothing added in front. (The `Agent` tool is
different: a sub-agent's result there starts with a `[sub-agent agent_id=…]`
line.)

## When to use a Starter — and when an agent state is enough

A Starter is not the default first state. Use one when at least one of these
holds:

1. **Each run needs data from the item it works on.** A Starter puts the
   message or section into the run's prompt (`{{starter.message}}`), and
   `binds` lift its fields into variables — a document id, a chunk id, a ticket
   number. Data the whole walk shares needs no Starter: an `agent` state's
   `system_prompt` and `input_template` expand `${var.*}`, `${now.*}`,
   `{{document:…}}` and `{{tool:…}}` too, and `{{memory:key|search:…}}` when the
   TeamDef is operator-authored. (`binds` read the FIRST message of a wave;
   what differs per run reaches it only through `{{starter.message}}`.)
2. **The number of runs depends on the input.** `per: "message"` runs one
   agent per message read; a document source with `per: "chunk"` runs one per
   top-level section, so a spec with 3 sections gets 3 runs and one with 12
   gets 12 — up to `max` (at most 32), 4 at a time. `parallel` cannot do this:
   its agent list is fixed when the team is written.
3. **Nothing should run until there is work.** A Starter waits for its
   channel inside the walk: no agent is started, no model is called and no
   provider slot is taken until a message arrives. An agent told to wait on a
   channel is a live run while it waits. It holds its provider slot and a
   place in its wave, and every empty `subscribe` (each capped at the long-poll
   limit, 30 s by default) ends a model turn, spending tokens and one of its
   `max_iterations`. Only a team whose entry state is a Starter can be armed to
   start itself when a message arrives (team subscriptions).

Otherwise an `agent` state can read the channel itself. List the `Channel`
tool and grant the channel in the AgentDef's `channels.subscribe` (the
TeamDef's `channels` ACL covers Starters and `channel` nodes only), and say in
its prompt what to read. This fits an agent that is already running and
consumes a stream as part of its work.

Without a Starter you also give up:

- **the sink's guarantee** — a Starter publishes exactly one message per run
  (`ok`, `error`, `timeout` or `rejected`), even for a run that crashed or was
  cancelled; an agent told to publish may not;
- **redelivery** — with `ack: "after_results"` (the default) a failed wave
  leaves its input on the channel for the next walk; an agent's own
  `subscribe` commits the previous batch when it reads the next;
- **a pause that releases part of the work** — a `before_dispatch` breakpoint
  on a Starter can be answered `release:<n>`; on an `agent` or `parallel` state
  it is all or nothing.

## A team's own agents

A team may carry its agents inside its definition instead of naming agents that
already exist. Declare them under `local.agents` — name → the same body
`AgentDef op=create` takes as its `overlay` — and name one from a state as
`./<name>`:

```json
{
  "entry": "review",
  "local": {
    "agents": {
      "reviewer": {
        "tier": "middle",
        "tools": ["Read", "Agent"],
        "system_prompt": "You review diffs."
      }
    }
  },
  "states": [
    {"state": "review", "handler": {"kind": "agent", "agent": "./reviewer"}},
    {"state": "done", "handler": {"kind": "terminal"}}
  ],
  "transitions": [{"from": "review", "to": "done", "on": "success"}]
}
```

- **It exists only in the team.** It is stored in the team's definition and
  nowhere else, is versioned and hashed with the team, and appears in no agent
  list. It runs as `<team>/<name>` (`sdlc/reviewer`): that is the name on its
  run, in events and results, and the name its agent-scoped memory is kept
  under.
- **It is not runnable outside its team.** Starting a run, a schedule, a
  webhook or an A2A call on `sdlc/reviewer` finds no such agent. The one way
  back to it after its walk is to continue the session it already ran in, which
  stays on the team version that session started under — and is refused once
  that version is retired or deleted.
- **How a name resolves in the definition.** In a state, `./reviewer` is the
  team's own agent, and any other name is a global agent: a bare `reviewer`
  runs the global `reviewer` even when the team declares one of its own, so
  adding an agent to a team never changes what its existing states run. A
  `./x` the team does not declare is refused at create and fork, and so is a
  state naming `sdlc/reviewer` in team `sdlc` (write `./reviewer`).
- **How a name resolves in the Agent tool.** For every agent running anywhere
  below the walk (members, their sub-agents, and theirs — global agents started
  inside the team included), a name passed to the Agent tool resolves:
  - `./reviewer` → the team's own; an error if the team declares none;
  - `reviewer` → the team's own if it declares one, otherwise the global agent;
  - `sdlc/reviewer` → the same, by the name it runs under.
  The Agent tool's `def_id` does not apply to a team's own agent: it has no
  versions of its own, and a run keeps reading it from the team version it
  started under, whatever the team is forked or promoted to later.
- **It passes every check a new agent does**, at create and at fork, under its
  full name: the author's agent-authoring grant (a grant on `sdlc/**` covers
  team `sdlc`'s own agents), the author's own tools as the ceiling for its
  `tools`, the rules on its routing, hooks and code. A fork is checked against
  whoever forks, for the agents it keeps as well as the ones it sends. A
  `code-js` agent must carry its source inline as `code_body`.
- **Its full name must be free.** A team cannot declare `reviewer` while an
  agent named `sdlc/reviewer` exists, and such an agent cannot be created while
  the team declares it: the two would share memory. If both come to exist some
  other way, the team's agent is refused when a walk starts it until one is
  renamed.
- **Forking.** A fork that sends `local.agents` replaces the whole list (`{}`
  declares none); one that does not keeps the parent's.
- **Retiring.** Retiring a team version stops new walks of it and new
  continuations of sessions that ran inside it. A run already in flight keeps
  its version: a paused member resumes on it.
- **Limits.** At most 64 agents. A local name is one segment of
  `A-Z a-z 0-9 _ -`, at most 64 characters, and the team's own name must be
  one segment too. Under `local` a team may declare `agents`, `skills` (below),
  `channels`, `schedules` and `webhooks` (next section); any other kind is
  refused. A team's own agents run only in the team's tenant. `verify` lists a declared
  agent no state runs as an advisory issue.

### A team's own skills

A team may carry skills the same way. Declare them under `local.skills` —
name → `{body, description, tools}`, what `SkillDef op=create` takes — and
grant one to a team agent by listing `./<name>` in that agent's `skills`:

```json
"local": {
  "agents": {
    "reviewer": {
      "tier": "middle",
      "tools": ["Read", "Skill"],
      "skills": ["./house-style"],
      "system_prompt": "You review diffs against the house style."
    }
  },
  "skills": {
    "house-style": {
      "description": "How this team writes code",
      "body": "Prefer short functions. Name errors for what failed.",
      "tools": ["Read"]
    }
  }
}
```

- **Only the team's own agents can use one,** inside a walk of the team (or a
  resume or continuation of one). They load it with the Skill tool as
  `./house-style`, and `Skill op=list` shows it under that name. A global
  agent — inside the walk or not — reaches no team skill by any spelling, and
  outside a walk nothing does. `sdlc/house-style` is a global skill's name,
  never the team's.
- **Only the exact `./<name>` grants it.** The patterns in `skills` (`*`,
  `doc/*`, none at all) govern global skills and never reach a team's skill,
  and a pattern written as a grant (`./*`) is refused. A negative entry still
  denies: `-*` denies a team skill too. A `./x` the team does not declare is
  refused at create and fork.
- **It passes every check a new skill does**, at create and at fork, under its
  full name `<team>/<name>`: the author's `skills` allowlist (`sdlc/*` covers
  team `sdlc`'s skills), the author's own tools as the ceiling for its `tools`,
  a non-blank body and the skill body cap. Its `tools` must also be within the
  `tools` of every team agent granted it — the Skill tool would refuse to load
  it otherwise, and checks that again when it does.
- **It is read from the team version a run started under**, like the team's
  agents: a paused member resumes on that version's skills, not on what a fork
  has promoted since.
- **Forking.** A fork that sends `local.skills` replaces the whole list (`{}`
  declares none) and leaves `local.agents` alone; one that does not keeps the
  parent's.
- **Limits.** At most 64 skills, named like a team's agents.

## A team's own channels

A team may also carry the channels its walks and agents talk over. Declare
them under `local.channels` — name → the fields a channel definition takes
(`scope`, `default_ttl`, `max_messages`, `hold`, `semantic`, `description`) —
and name one as `./<name>` wherever a channel goes: a starter's `source` and
`sink`, a `channel` state, an input state's `publish`.

```json
{
  "entry": "wave",
  "local": {
    "channels": {
      "events":   {"scope": "tenant", "default_ttl": 86400},
      "verdicts": {"scope": "user", "max_messages": 500}
    }
  },
  "states": [
    {"state": "wave", "handler": {"kind": "starter",
      "source": {"channel": "./events"},
      "fanout": {"agent": "reviewer", "per": "message", "max": 8},
      "sink":   {"channel": "./verdicts"}}},
    {"state": "done", "handler": {"kind": "terminal"}}
  ],
  "transitions": [{"from": "wave", "to": "done", "on": "success"}]
}
```

- **The team holds both sides.** It publishes to and reads its own channels
  without a `channels` ACL entry, and its ACL may not name one.
- **Nothing outside the team writes to them.** No channel list shows them, no
  agent outside the team can publish or subscribe to them by any name, and the
  operator's config and channel definitions cannot declare one.
- **The person who runs the team can read them**, by team and by the name the
  team gave the channel, never by `./<name>`: the team's channels with their
  definitions and message counts, and a peek of one channel's messages that
  moves no cursor, so the team still reads every message. Over HTTP these are
  `GET /v1/_teamdef/{team}/channels` and
  `GET /v1/_teamdef/{team}/channels/{name}/peek`; an MCP client has
  `list_team_channels` and `peek_team_channel`. They are not ops of this tool
  and an agent inside a run does not have them.
- **The person who runs the team can release what a channel holds.** On a
  channel with `hold: true` a message waits until someone releases it. The
  list above counts what is waiting (`held_count`); the peek does not show it.
  `POST /v1/_teamdef/{team}/channels/{name}/release` with `{"count": N}`
  (default 1, oldest first), or `release_team_channel` from an MCP client,
  delivers them to the team's readers and answers how many are still held. A
  team's own agent that may publish to the channel can release with the
  Channel tool's `release` op; a state, a schedule or a webhook cannot, so a
  team with no such agent depends on this.
- **The team's own agents may use them** with the Channel tool, by listing
  `./<name>` in their own `channels` (`publish` / `subscribe`, as for any
  channel) and naming the channel `./<name>` when they call it. A global agent
  running inside the team cannot, whatever its own grants say.
- **Scope.** `tenant`: one channel shared by every walk of the team in its
  tenant. `user`: one per user. A walk of two users, or two walks at once,
  share a tenant-scoped channel as they would any channel.
- **Not allowed:** `global` or `agent` scope, `publisher` / `period` (cadence
  channels are the operator's), and `hooks`.
- **Lifecycle.** Messages outlive a walk, as on any channel. Retiring a version
  keeps them; deleting the team drops every message and cursor of its channels.
  A fork that sends `local.channels` replaces the whole list; one that drops a
  channel leaves its messages (another version may still declare it).
- **Running on its own.** A promoted team whose entry starter reads one of its
  own channels is not started by new messages there: nothing outside a walk of
  the team writes to it. It runs when asked.
- **Limits.** At most 64 channels, each name one segment of
  `A-Z a-z 0-9 _ -`, at most 64 characters; the team's own name must be one
  segment. A walk uses them only in the team's tenant.

### A team's own schedules

A team may carry a clock too. A schedule under `local.schedules` publishes into
one of the team's own channels on a cadence, **while a walk of the team is
running** — it starts with the walk and stops when the walk ends, however it
ends. Each tick wakes whatever in the walk reads that channel, typically a
starter:

```json
{
  "entry": "wave",
  "local": {
    "channels":  {"ticks": {"scope": "tenant", "default_ttl": 3600}},
    "schedules": {"minute": {"schedule": "@every 1m", "channel": "./ticks"}}
  },
  "states": [
    {"state": "wave", "handler": {"kind": "starter",
      "source": {"channel": "./ticks", "wait_ms": 90000},
      "fanout": {"agent": "checker", "per": "message", "max": 1}}},
    {"state": "done", "handler": {"kind": "terminal"}}
  ],
  "transitions": [{"from": "wave", "to": "done", "on": "success"}]
}
```

- **Fields.** `schedule` — five-field cron (`*/5 * * * *`) or a descriptor
  (`@every 1m`, `@hourly`), the grammar a schedule definition takes; a time
  zone goes in the expression (`CRON_TZ=Europe/Berlin 0 9 * * 1-5`). At most
  every 10 seconds. `channel` — one of the team's own channels, `./<name>`; a
  bare name is refused. `payload` (optional) — any JSON value, published as the
  message on every tick. Without one a tick is
  `{"schedule_name": "./minute", "fired_at": "...", "delivery": "channel", "payload": null}`.
- **Nothing else.** No agent, prompt, credentials, `on_complete` or
  `max_fires`: a schedule of the team only publishes into the team, and what a
  tick causes is the walk's to do.
- **Alive only while a walk runs.** A team with no walk running has no
  schedule ticking; nothing is stored for one. Two walks running at once each
  tick: into a `tenant` channel both walks' ticks land in the one channel
  (either walk may read one), into a `user` channel each walk's land under its
  own user. A walk that starts again starts its schedules afresh.
- **Paused.** While the runtime is paused no tick is published; the first one
  due after the resume is, and the ticks skipped are not made up.
- **Seen as messages.** Each tick is an ordinary message on the team's
  channel, attributed to the walk's user.
- **Limits.** At most 16 schedules, named like a team's agents. A fork that
  sends `local.schedules` replaces the whole list. A walk runs them only in the
  team's tenant.

### A team's own webhooks

A team may also take events from outside. A webhook under `local.webhooks`
is an endpoint that, **while a walk of the team is running**, publishes each
signed POST into one of the team's own channels — the raw request body, as
the message — and so wakes whatever in the walk reads that channel:

```json
{
  "entry": "wave",
  "local": {
    "channels": {"events": {"scope": "tenant", "default_ttl": 3600}},
    "webhooks": {"github": {
      "channel": "./events",
      "auth": {"kind": "hmac", "header": "X-Hub-Signature-256",
               "signing_secret_env": "LOOMCYCLE_GH_TEAM_SECRET",
               "delivery_id_header": "X-GitHub-Delivery"},
      "payload_mapping": {"user_id": "$.sender.login"}}}
  },
  "states": [
    {"state": "wave", "handler": {"kind": "starter",
      "source": {"channel": "./events", "wait_ms": 600000},
      "fanout": {"agent": "triager", "per": "message", "max": 1}}},
    {"state": "done", "handler": {"kind": "terminal"}}
  ],
  "transitions": [{"from": "wave", "to": "done", "on": "success"}]
}
```

- **Where.** `POST /v1/_teams/{tenant}/{team}/webhooks/{name}` for a team in
  a tenant, `POST /v1/_teams/{team}/webhooks/{name}` for one in the shared
  tenant. Not behind the API bearer — the
  webhook's own secret authenticates each delivery.
- **Alive only while a walk runs.** The endpoint opens when a walk of the
  team starts and closes when it ends, however it ends. With no walk
  running, an unknown team, an unknown webhook name, or a retired version,
  the answer is the same `404 {"error":"unknown_webhook"}` an unknown
  webhook definition gets. An address answered so 20 times within 15 minutes
  gets `429` at that URL for 15 minutes; the count starts at zero when a walk
  opens the webhook (`Context.help input-webhooks`, "Failed deliveries are
  limited").
- **Auth** is exactly a webhook definition's `auth`: `hmac` (the default,
  with `signing_secret_env`; GitHub `sha256=`, Stripe `t=,v1=` and bare-hex
  signatures), `bearer` (with `bearer_token_env`, optionally a raw `header`),
  or `none` only where the operator set
  `LOOMCYCLE_WEBHOOKS_ALLOW_UNAUTHENTICATED=1`. A secret is an env-var
  **name** that starts with `LOOMCYCLE_`, as a runtime webhook definition's
  is, or a stored credential (`auth.secret`). No operator list admits another
  name: create and fork refuse it, and a team already stored or in the yaml
  with one gets `503` on every delivery. The signature is checked before the
  body is read as JSON; a bad one is the same `404` as an unknown webhook, a redelivery an idempotent
  `200`. A delivery accepted answers `202` with
  `{"webhook_name", "delivery_id", "channel"}`.
- **One message per delivery.** However many walks of the team are running,
  a delivery is published once into the team's channel (a tenant channel is
  shared by those walks). It is attributed to the user `payload_mapping.user_id`
  names, else to the user of the walk that started first. Into a `user`
  channel a delivery is filed under the user it names — such a webhook must
  map `user_id`, and a delivery naming none is refused with `400`.
- **Nothing else.** `channel` must be one of the team's own (`./<name>`).
  No agent, team, delivery mode, `sync_response`, `on_complete`,
  credentials, `user_tier`, `tenant_id` or rate settings: a delivery only
  publishes into the team, and what it causes is the walk's to do.
- **Who may declare one.** A team's own webhook opens an endpoint anyone can
  POST to, so declaring one takes the authority to create a webhook
  definition: the operator's API, the MCP server and gRPC grant it; an agent
  inside a run does not hold it and cannot create or fork a team that has
  one.
- **Any instance.** Instances sharing one database all answer: a walk
  records each webhook it opens there, renews that record while it runs and
  removes it when it ends, so a delivery can reach any of them. An instance
  that stops without ending its walk leaves a record that stops counting
  within about three walk heartbeats (a minute and a half by default). A
  delivery accepted by one instance is a duplicate on every other, and after
  a restart, for a day: a redelivery is the idempotent `200`.
- **Limits.** At most 16 webhooks, named like a team's agents; the team's
  own name must be one segment. A fork that sends `local.webhooks` replaces
  the whole list. A walk opens them only in the team's tenant.

## Declaring variables and setting them at start

A team lists its variables, each with a default, in the definition's `vars`.
Every walk starts with those defaults, and any state reads one as
`${var.<name>}` in its `system_prompt` or `input_template`.

```json
{"entry": "write",
 "vars": {"tone": "formal", "audience": ""},
 "states": [
   {"state": "write", "handler": {"kind": "agent", "agent": "writer",
     "input_template": "Tone: ${var.tone}. Audience: ${var.audience:-general}.\n\n{{thread.output}}"}},
   {"state": "done", "handler": {"kind": "terminal"}}],
 "transitions": [{"from": "write", "to": "done", "on": "success"}]}
```

`TeamDef op=run` takes its own `vars` to set them for one walk:
`{"op": "run", "name": "brief", "input": "…", "vars": {"tone": "casual"}}`.
A schedule or an inbound webhook with `delivery: team` starts a walk the same
way and sets them too — literal values on a schedule, values projected from
the request body on a webhook; see `help(topic="scheduled-runs")` and
`help(topic="input-webhooks")`.

- **Only a declared name is accepted.** A name the team does not list is
  refused before anything runs, and the refusal lists the declared names. A
  team with no `vars` accepts none.
- **Order, lowest first:** the team's default, the value given at start, then
  whatever a `vars` state, a `capture` or a Starter's `binds` writes while the
  walk runs.
- **Values are literal text.** A default or a start value is never expanded:
  a `${…}` inside one reaches the prompt as those characters. Neither may
  contain `{{` or `}}` or name a credential, and each is at most 4096 bytes; a
  team declares at most 64 variables.
- An empty default declares the variable without a value; it expands to empty,
  or to the fallback in `${var.audience:-general}`. A start value of `""`
  blanks a default the same way.
- The values given at start are kept on the walk's own run, with secrets
  masked like its input, and are returned with it (`spec.team.vars`).
  Defaults are not copied there; they are in the definition version the run
  names.
- Variables are not saved between runs. A walk resumed from a task board
  starts again with the defaults and whatever that run's `vars` give it.
- `vars` are part of the definition's content: changing a default makes a new
  version with a new content hash. A fork that sends `vars` replaces the whole
  list.

## Capturing an answer into a variable

`capture` on a state binds variables from what the state produced: variable
name → a path. A later state reads them as `${var.<name>}` in its
`system_prompt` and `input_template`.

- `capture: {"draft": "$"}` binds an agent's **whole answer**, as text.
- A field path — `capture: {"title": "$.title", "first": "$.items[0]"}` — needs
  a **JSON answer**. Paths are `$`, `.key` and `[N]` only.
- A path that does not resolve binds nothing and is not an error: the variable
  stays unset and expands to empty (or to its fallback, `${var.title:-none}`).
  A field path into a plain-text answer never resolves.
- When the answer is JSON, `$` binds the JSON value: a string without its
  quotes, a number or boolean as written, an object or array as compact JSON.

What is read: on an `agent` or `consolidator` state, the agent's answer as it
wrote it; on a state with a `consolidator` (`parallel`, or `agent` plus one),
the consolidator's answer without its `signal:` line; on a Starter, its results
envelope (`$.results[0].output`); on an `input` state, the walk's input.

A captured value containing `{{` or `}}` is dropped where it is used, so an
answer cannot write a placeholder into a later prompt.

## Asking a decision model

A `decision` state asks a decision model typed questions and gets answers with
probabilities, not text. It makes one call and starts no agent run. Use it to
route work or to bind a judgement to a variable; use an agent state when the
step needs reasoning, lookup or written output.

```json
{"state": "triage", "handler": {
  "kind": "decision",
  "about": {"ticket": "{{thread.output}}", "customer_tier": "${var.tier}"},
  "questions": {
    "route":  {"type": "choice", "instructions": "Which team should handle this ticket?",
               "criteria": {"billing": "invoices, refunds", "support": "bugs, outages", "sales": "upgrades"}},
    "urgent": {"type": "noul", "instructions": "Does this ticket need a reply within the hour?"}
  },
  "route": "route",
  "capture": {"team": "$.answers.route.choice", "urgent": "$.answers.urgent.noul"}
}}
```

with transitions `conditional:billing`, `conditional:support` and
`conditional:sales` leaving `triage`.

- **`about`** is the JSON object the questions are about. Its string values, at
  any depth, take `${var.<name>}`, `${now.*}`, `${team.*}` and
  `{{thread.output}}` (what the previous state handed over). Numbers and keys
  pass as written. No other `{{…}}` placeholder is allowed there.
- **`questions`** are the questions the `Decision` tool takes: `choice` (pick
  one of the options in `criteria`), `noul` (yes or no, as the probability of
  yes) and `score` (a position on the levels in `criteria`, lowest first).
- **`model`** names one of the operator's decision models; omit it for the
  default.
- **`route`** names the question that picks the transition.
  - A `choice` takes `conditional:<option>`.
  - A `noul` takes `conditional:true` when the probability of yes is at or
    above `threshold` (default 0.5), else `conditional:false`.
  - A `score` cannot be routed on: capture it.
  - Without `route` the state advances on `success`.
- **Every routed answer needs a transition.** Each option of the routed choice
  (or both `true` and `false`) needs its own, unless the state has a `success`
  transition, which takes any answer without one. A team with a routed answer
  that has nowhere to go is refused at create and fork, naming the option. So
  is a `conditional:` transition for an answer the question cannot give.
- **`capture`** reads the answer: `$.answers.<question>.choice`, `.noul`,
  `.score`, `.confidence`, `.probabilities.<option>`.
- **The next state receives what this state was handed**, not the answer. The
  answer reaches later states through the variables it bound, and the walk's
  step carries it as `answer`, beside `output`.
- **Each visit is on the walk's own run** as a `team_decision` event:
  `{state, visit, edge, next, answer}`. A walk started with `mode: "detach"`
  returns no steps, and this state starts no member run, so the walk's run is
  where a caller holding only its `run_id` reads the answer: from the run's
  event stream (`GET /v1/runs/{run_id}/stream`) while the walk runs, and from
  the same stream or the transcript after it has ended. `visit` is the walk's
  count of state visits, the number a member run carries as `state_visit`, so
  two passes through one state are two events.
- **There is no confidence gate.** The probabilities are not calibrated. To act
  on one, capture it and route on it in a later state.
- **A failed call fails the walk** at this state, with the model's code:
  `state "triage" handler: decision: timeout: …`. `timeout_ms` bounds the call.
- **The call is charged to the walk's own run.**
- **No hooks, prompts or agents** on this state.
- **Who may write one.** To give a team a decision state you must hold the
  `Decision` tool, and may name only a model your own `decision` block allows.

`verify` reports a decision state this deployment cannot run, without refusing
the team: `decision_unconfigured` (no decision models here),
`decision_model_unknown` (`model` is not one the operator offers) and
`decision_limits` (more questions or options than that model takes).

## Publishing to a channel

- A `channel` state publishes its input to `channel` and passes it on
  unchanged. The message is `{"state": "<id>", "output": "<input as text>"}`
  unless it sets `payload: "raw"`, which publishes the input itself as a JSON
  value: JSON input as it is (an object stays an object), any other text as
  `{"text": "<input>"}`. A Starter's `binds` can read the fields of a raw
  message; inside the envelope they are only text.
- An `input` state may set `publish: {channel: "<name>"}`. It publishes the
  walk's input by the same rule, then applies its `capture`, and passes the
  input on unchanged.
- Both need the channel in the TeamDef's `channels.publish`. A publish that
  fails fails the state.
- A Starter that reads a channel takes its **oldest unacknowledged** message,
  which on a channel with a backlog may not be the one this walk just
  published. When a walk must process its own input, start the team with a
  Starter whose source is the walk's input rather than publishing to a channel
  and reading it back.

## The input form

A team's front door is its **input form**: `schema`, a JSON Schema a client
renders as the run form. It goes on an `input` state, or on a Starter whose
source is the walk's input (which must be the entry); only the **entry's**
form describes what a caller sends.

The runtime does not interpret the form except for one check: when `op=run`
starts a walk at its entry, the input is checked before any run starts or any
model is called. The input is read as a JSON value by the rule above (text
that is not JSON is `{"text": "<input>"}`), then:

1. a top-level `type` — one name or a list — must match: `object`, `array`,
   `string`, `number`, `integer` (no fractional part), `boolean`, `null`;
2. if the value is an object, every field in `required` must be present;
3. if the value is an object, a present field whose `properties.<field>.type`
   is declared must match it. One level only.

Nothing else is checked: not nested schemas, `enum`, `format`, `$ref` or
`x-` keywords. A bad input is refused naming the field and the rule, e.g.
`input field "chunk_id" is required` or `input field "document_id" must be a
string, got a number`; nothing has run, so fix the input and run again. A walk
resumed from a board at a later state is not checked.

**Pickers.** A field may carry `x-loomcycle-picker` to tell a client how a
person chooses its value:

- `kind` — `document` or `chunk` (`memory`, `channel` and `agent` are
  reserved);
- `scope` — the store to browse: `user` (default) or `tenant`;
- `under_path` — optional: narrows a document list to a Path subtree;
- `document` — chunk pickers only: the sibling field holding the document id,
  so the chunk list follows the chosen document;
- `depth` — optional: `1` lists top-level sections only.

The value stays the plain id string, so a headless caller just sends ids. The
runtime never validates picker values (an unknown document or chunk is not
refused at start); clients such as the canvas render them.

```json
{"type": "object", "required": ["document_id", "chunk_id"],
 "properties": {
   "document_id": {"type": "string", "title": "Document",
                   "x-loomcycle-picker": {"kind": "document", "scope": "user", "under_path": "/parts"}},
   "chunk_id":    {"type": "string", "title": "Part",
                   "x-loomcycle-picker": {"kind": "chunk", "document": "document_id", "depth": 1}}}}
```

## The task board

Live work rides on a **Document** used as a task board: one chunk per work-item,
and the chunk's `status` field holds its current state. The team advances a chunk
by moving `status` from one state to the next per the transitions. (See the
`document` help topic.)

## Two ways to run a team

- **`TeamDef op=run`** — the deterministic **autopilot**: it walks a team's graph
  end to end and returns the per-state trace. Headless, no human in the loop. It
  executes every handler kind — a single `agent`, a `parallel` fan-out (its agents
  run concurrently; `wait` = `all` | `any` | `at_least:<N>`), and a `consolidator`
  that reads the results and picks the outgoing edge, so `pushback` rework loops
  route just as they render. A consolidator selects its edge by emitting a line
  `signal: <edge>` (e.g. `signal: success` or `signal: pushback:redo`): the
  `<edge>` must match one of the state's outbound transition labels, the last such
  line wins, and no signal defaults to `success` unless the state sets
  `require_signal`, which fails the walk instead. Every cycle is bounded by the
  per-state `max_iterations` cap. The walk is a run: its result holds
  `final_text` (the last state's output) and `terminal`, the end state the walk
  reached — absent when it failed or was cancelled.
  **Retrying a start.** `run` takes `idempotency_key` (1 to 200 characters of
  `A-Z a-z 0-9 : . _ -`). A second `run` with the same key, from the same
  tenant and user, starts nothing: it is answered with the walk the key holds,
  marked `deduplicated: true`, with its `run_id` and `status`, and its
  `final_state` and `final_output` once it has ended. Use it when a start's
  answer may be lost (a detached walk's `run_id` is in that answer and nowhere
  else). A retry is answered at once, never waits for the walk, and carries no
  `steps`. Not with `board_chunk_id` or `mode: "poll"`.
- **The `team/orchestrator` agent** — an LLM **team lead** and the human's
  contact point. Run it interactively: it reads the TeamDef as its map, drives
  the Document board (moving `status`, spawning each state's handler), decides
  routing (including pushback + parallel fan-out via the Agent tool), and — for
  software teams — sets up an ephemeral repo volume and opens a PR. It keeps the
  human in the loop and is steerable mid-run.

A walk started with `mode: "detach"` is its own run, not a child of the agent
that started it: it carries on after that agent's run ends, and cancelling that
agent does not stop the walk or the agents it started. It still runs with the
starter's tenant, user and access, and its run records the starter's run as its
parent. It keeps the starter's ephemeral volumes until it ends, even when the
starter's top-level run ends first. Stop it by its own `run_id` —
`POST /v1/runs/{run_id}/cancel` (gRPC `CancelTurn`) — which cancels every agent
the walk started. A walk run without `mode` belongs to its caller, and
cancelling the caller cancels it.

A walk that no run started — over HTTP or MCP, by a schedule, a webhook or a
subscription — is the top of its own run tree. Its agents share one set of
ephemeral volumes, one file inbox and run-scope SQL Memory, and the limits
counted per run tree (generated media, ontology proposals) count for the whole
walk. When the walk ends these are removed; documents, named volumes and
workspaces are not.

## Limiting how many walks run at once

A team may count its walks in a **walk group**, with a top-level field beside
`entry`:

```json
"walk_limit": {"group": "dev"}
```

An operator makes the group and sets its `max_running` (`PUT /v1/_walk_groups`, or the MCP tool
`walk_group`).
Every walk of every team of the tenant that names the group counts, however it
was started, so several teams can share one limit. The version that is promoted
decides the group: running an older version does not leave it.

- **A start over the limit waits.** The walk gets its `run_id` at once and its
  run is `queued` with a `queue_position`. Walks start in the order they came,
  each as one before it ends. `admission: "reject"` refuses instead.
- **It starts as it was asked to.** It runs the version the call resolved to. A
  board chunk's status, the retired mark and the starter's access are read
  again when its turn comes; if the start is refused then, the walk ends
  `failed` and the next one is tried.
- **A walk held for a person keeps its place**, as does one paused with the
  runtime.
- **A walk another walk waits for does not queue.** A member that runs a helper
  team of the same group and waits for it gets it at once, over the limit if
  need be: waiting could never end. Started with `mode: "detach"`, it queues.
- **One walk per board chunk.** In a group, a start on a `board_chunk_id` that
  a walk of the group is already on is answered with that walk.
- **A restart** keeps the waiting walks that were started detached from outside
  a run. Those started inside an agent's run, or with a credential of the call,
  end `failed` with `stop_reason: "queue_lost"`; start them again.
- **A subscription does not queue.** Its message stays on the channel until
  there is room.

A place in a group is not a run slot: once started, the walk's agents are
admitted as any run is (`help(topic="fairness")`).

## Running a team in poll mode

`TeamDef op=run` waits for the walk by default: your call returns its whole
answer, and you do nothing else meanwhile. Inside an agent's run,
`mode: "poll"` returns `{run_id, state: "running"}` at once instead, and the
walk runs as a **background child of your run**, beside any sub-agents you
started with `Agent` in poll mode:

- You keep working — other tool calls, another walk, a batch of sub-agents.
- When the walk ends, a note on your next turn names it
  (`r_... (team:<name>): completed`). `notify: false` turns the note off.
- `TeamDef op=poll` reads it: `run_ids` names walks, or omit it to get every
  walk whose answer you have not read yet; `wait: "any"` / `"all"` blocks
  (bounded by `wait_ms` and the runtime's cap) until one or all have ended.
  An ended walk's row carries the fields a waited-for `op=run` returns —
  `status`, `final_state`, `final_output`, `steps` — plus `state`
  (`completed`, `failed`, `cancelled`) and `error` when it did not complete.
  A walk stopped at an iteration cap reads `state: "failed"` with
  `status: "iteration_cap"` (at a transition's limit, `"transition_cap"`) and
  the trace so far. The walks in one poll share
  a quarter of your context window; a walk cut to fit says `truncated: true`
  (its whole answer stays on its run).
- Your run does not end while the walk runs: ending your turn waits for it,
  then gives you another turn. `on_parent_end: "cancel"` cancels it when you
  end your turn instead.
- `TeamDef op=cancel` with `run_ids` ends walks sooner: each walk's members
  are cancelled with it and its run ends `cancelled`; the call waits briefly
  for each to stop and answers with how each ended.
- It is cancelled when your run ends or is cancelled, counts against your run's
  limit on live children, and is refused on your last iteration (no turn would
  be left to read it).
- With the `Agent` tool as well, `Agent op=poll` reads a walk by its run id
  (`kind: "team"`, `output` = its final output) and `Agent op=cancel` ends it.
- A person holding it — a breakpoint pause or `interrupt_on_cap` question it
  asks, or a member held for `review` — shows the walk as `held` until the
  hold ends.
- Its whole answer — steps included — is recorded on your run when the walk
  ends, so if your run is paused and resumed, on this instance or another,
  `TeamDef op=poll` still reads it whole. A walk still running when your run
  paused does not come back with it: a walk lives on the instance that
  started it, and does not survive a restart or move to another instance. It
  reads `failed`, with an error saying it was interrupted — run it again if
  you need its answer.

Everything else about the run is unchanged: `input`, `vars`, `breakpoints`,
`review`, `board_chunk_id` and `interrupt_on_cap` work as they do when you wait.
`mode: "detach"` is different: the walk runs on **outside** your run — it is
not your child, nothing tells you it ended, and it outlives you. Use it to hand
a walk to an operator or a debugger; use poll mode to collect the answer
yourself.

## Authoring + running

- **Build** a team with the `team/assistant` agent (it assembles a TeamDef from
  agents that already exist) or the `TeamDef` tool directly
  (`op=create` / `fork` / `promote` / `render_diagram`). The graph is validated
  before any write — a dangling transition, unreachable state, or
  parallel-without-consolidator is refused.
- **Name** a new team with one segment of `A-Z a-z 0-9 _ -`, at most 64
  characters (`sdlc`, `pr-review_2`) — no `/`, `:`, `.` or spaces, since the
  name is part of run labels such as `team:<name>`. A team created earlier
  under another name keeps working and can still get new versions.
- **Inspect** a team's shape with `TeamDef op=render_diagram` (a Mermaid
  `stateDiagram-v2` with the colour scheme applied).
- **Handlers** are ordinary agents; a team just names them per state. Missing a
  role? Build it with the `agent/assistant` agent first, or declare it in the
  team itself (see "A team's own agents").
- **Hooks.** A state may carry `hooks` / `tool_hooks`, added to every run it
  starts; the TeamDef's own `hooks` take `run_end` for the walk, which names
  its team, end state, board chunk and labels in `walk`. An agent
  inside a run cannot add, change or drop them. A new team it creates has none.
  A team that has hooks, on the walk, on a state or on an agent a state runs,
  is not a run's to change at all: a run may fork it with new `colors` or
  `layout` and nothing else. The prompts of the team and of its own agents,
  limits and transitions stay as they are, and a run cannot promote a different
  version over it or delete it. An operator makes those changes. See `help(topic="hooks")`.

## Cross-references

- `help(topic="document")` — the chunked-graph Document used as the task board.
- `help(topic="hooks")` — webhooks and code hooks a state or a walk can add.
- `help(topic="subagents")` — how handler agents are spawned (spawn vs parallel).
- `help(topic="volumes")` / `help(topic="volumedef")` — the workspace a software team clones a repo into.
- `Context op=permissions` — your effective tools + scopes.
