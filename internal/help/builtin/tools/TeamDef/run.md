---
name: TeamDef/run
description: "TeamDef op=run — walk a team's workflow for an input: wait for its answer, run it in the background as a child of your run (mode poll), or hand it off (mode detach)."
---
`run` walks a team's graph for one input, state by state, until it reaches a
terminal state, and answers with the trace. The walk is a run of its own, with
a `run_id`. See `help(topic="agent-teams")` for what a team is and how each
state runs.

It has three modes:

- **Wait** (default, no `mode`): the call returns when the walk is over, with
  its whole answer.
- **Poll** (`mode: "poll"`, inside an agent's run): the call returns
  `{run_id, state: "running"}` at once and the walk runs as a background child
  of your run. You keep working; a note on your next turn says when it ended;
  read its answer with `poll`, or end it early with `cancel`. Your run does
  not end while the walk runs — ending your turn waits for it — and the walk
  is cancelled if your run is.
  It counts against your live children, and is refused on your last
  iteration.
- **Detach** (`mode: "detach"`): the call returns `{run_id, status: "running"}`
  at once and the walk runs on outside your run — not your child, never
  reported to you, not cancelled with you. For handing a walk to an operator.
  It returns no steps: read the walk's member runs for what each state did,
  and the walk's own run for what each `decision` state answered (its
  `team_decision` events).

## Arguments

- `name` — the team; its active version runs. Or `def_id`.
- `def_id` — run one version of a team instead of its active one.
- `input` — the task the entry state works on. Checked against the team's
  input form, if it has one.
- `admission` — what to do when the team's walk group already runs as many
  walks as it may. `wait` (default): the walk is queued and starts when its
  turn comes; waiting for an answer, you wait for that too. `reject`: refused
  with `walk_limit`, nothing is queued. Says nothing for a team with no
  `walk_limit`.
- `vars` — values for variables the team declares, name → text. A name the
  team does not declare is refused before anything runs.
- `mode` — `poll` or `detach`; omit to wait.
- `notify` — poll mode only. `true` (default): a note on your next turn when
  the walk ends. `false`: no note; you poll.
- `on_parent_end` — poll mode only. `wait` (default): ending your turn waits
  for the walk. `cancel`: the walk is cancelled when you end your turn.
- `board_chunk_id`, `board_scope` — bind the walk to a Document chunk: each
  state it enters is written to the chunk's status, and a later run resumes
  from it. A state's `board_status` is written in place of its id. The scope is `user` (default), `agent` or `tenant`; `tenant` needs
  the tenant grant in `memory_scopes` and `sql_scopes`. The write is an
  ordinary `update_chunk`: whatever refuses you that refuses the walk.
- `interrupt_on_cap` — when a state hits its iteration cap, or a transition its
  `max_takes`, and declares no `on_exhausted`, ask a person whether to continue,
  reroute or abort, instead of stopping. `continue` gives a transition one more
  take.
- `limits` — loop limits for this walk in place of the definition's, higher or
  lower, each 1 to 1000: `{"max_iterations": 5, "states": {"develop": 4},
  "transitions": [{"from": "review", "on": "pushback:rework", "max_takes": 1}]}`.
  A state or transition the team does not have is refused.
- `labels` — names to find this walk by later, name to value:
  `{"project": "p-17"}`. At most 8, fixed once it starts, on every run in the
  walk. Inside another walk you keep that walk's labels and may only add. Never
  put a secret in one.
- `parent_context` — tracking fields for the walk and every run in it, each
  optional: `{"function_key": "app:a", "root_agent_run_id": "…",
  "tier_at_run": "…"}`. All the walk spends is booked under `function_key`.
  Inside a run you keep the values that run has: leave those out, a different
  one is refused.
- `breakpoints` — starter states to pause at before they dispatch; each pause
  asks a person to release or abort. Turning the breakpoint off while the walk
  waits at it releases the walk.
- `review`, `review_ttl_seconds` — states whose member runs are held for a
  person's verdict when they finish, and the deadline on each hold.

- `idempotency_key` — makes the start safe to retry: 1 to 200 characters of
  `A-Z a-z 0-9 : . _ -`. A second run with the same key, from the same tenant
  and user, starts nothing and is answered with the walk the key holds. Not
  with `board_chunk_id` or `mode: "poll"`.

## Returns

Wait mode: `{name, def_id, run_id, status: "completed", final_state,
final_output, steps: [{state, agent, edge, next, output}]}` — `final_output`
is the last state's output. A walk stopped by an iteration cap answers
`status: "iteration_cap"` with `capped_state` and the steps so far; one stopped
by a transition's `max_takes`, `status: "transition_cap"` with
`capped_transition` as well. A step that a used-up limit sent on to its
`on_exhausted` state has `limit`: `transition` or `state`.

Poll mode: `{name, def_id, run_id, state: "running"}`. Read the answer above
with `poll` once the walk has ended. A person holding the walk — a breakpoint
or cap question, or a member held for review — shows it as `held`.

Detach mode: `{name, def_id, run_id, status: "running"}`.

A walk that has to wait for a place in its walk group answers `"queued"`
instead of `"running"`, with `queue_position`: 1 is the next to start.

A `board_chunk_id` that another walk of the same group is already on starts
nothing: `{name, run_id, status, deduplicated: true}` names that walk, whose
team may be another one. `run_id` is left out when you may not read it.

A key a walk already holds: `{name, def_id, run_id, status, deduplicated:
true}` for that walk, at once and in either mode, with `final_state` and
`final_output` once it has ended. No `steps`.

## Errors

- `run: team not found` — no active version of that name in your tenant.
- `run: idempotency_key must match [A-Za-z0-9:._-]{1,200}` — send a key in
  that form, or leave it out.
- `run: idempotency_key does not apply to ...` — a board-bound walk and a
  poll-mode walk take no key.
- `walk_limit` — the team's walk group runs as many walks as it may and you
  sent `admission: "reject"`.
- `walk_queue_full` — the group has as many walks waiting as it may hold. Try
  again later.
- `walk_group_not_found` — the team names a walk group its tenant does not
  have. An operator creates it.
- `run: unknown mode ...` — `mode` is `poll` or `detach`, or omitted.
- `mode "poll" is not available in this run` — poll mode needs an agent's run
  to be a child of; from outside one, wait or detach.
- `mode "poll" is refused on your last iteration ...` — no turn would be left
  to read the walk; omit `mode`.
- `this run has N children alive and may have at most M at once ...` — wait
  for children you started to end, then retry.
- `notify and on_parent_end apply to mode "poll" only` — add
  `"mode": "poll"` or drop them.
- `run: ...` — the walk failed; the message says at which state and why.
- `run: ... sub-agent "X" stopped at its iteration limit of N before it
  finished ...` — a member used every iteration its agent's `max_iterations`
  allows. That counts as a failed member, so the state failed; the member's
  last answer is in its run's transcript. Give the state a smaller task, or
  the agent a higher limit. (A state's own cap answers `iteration_cap`
  instead.)
- `run: ... sub-agent "X" was cancelled: its answer was cut at the model's
  output limit (stop_reason=max_tokens) ...` — a member's answer was cut at
  the model's output limit. The walk treats it as a cancelled member and does
  not pass the cut answer on; what it wrote is in its run's transcript. Give
  the state a smaller task, ask for a shorter answer, or use an agent with a
  larger `max_tokens`. A member the provider stopped on `refusal`,
  `model_context_window_exceeded`, `content_filter` or a Gemini finish reason such as `safety`, `recitation` or `other` fails the state the same
  way, its error naming that stop reason.

## Examples

Run a team in the background, keep working, and read it later:

```json
{"op": "run", "name": "pr-review", "input": "Review PR #412", "mode": "poll"}
```

```json result
{"name": "pr-review", "def_id": "tdf_9a1c3e5b7d2f4086", "run_id": "r_6f2a9c1e4b8d7035", "state": "running"}
```

Wait for a walk, with one of its variables set:

```json
{"op": "run", "name": "pr-review", "input": "Review PR #412", "vars": {"tone": "terse"}}
```
