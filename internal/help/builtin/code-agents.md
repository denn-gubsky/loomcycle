---
name: code-agents
description: The synthetic code-js provider — running deterministic operator JavaScript as a first-class agent, its JS-side tool API, the default-deny sandbox, and the honest-determinism scope.
---
Some pipeline steps don't need an LLM. ATS scraping, known-shape SQL,
format conversion, payload reshaping, routing — a few lines of code do
the job, deterministically and at zero token cost. The **code-js**
provider makes "code is an agent" first-class: an AgentDef with
`provider: code-js` runs operator-authored JavaScript (via the goja
interpreter) instead of calling a model. From everywhere else in
loomcycle it **is an agent** — same loop, same OTEL spans, same
scheduler / webhook / A2A reachability, same sub-agent composition, same
evaluation surface. Only the cost / determinism profile differs.

## Why a provider, not "just an MCP server"

You can already wrap deterministic work as an MCP server and have an LLM
agent call it. That works — but it makes code a *tool*, not an *agent*,
and breaks substrate symmetry: a ScheduleDef firing a deterministic
pipeline still needs an LLM agent in the middle, paying tokens to
coordinate steps that don't need coordinating. A code-agent IS the unit
the scheduler / webhook / A2A primitives already understand. No LLM in
the loop, no tokens, no hallucination class of bug.

## Settings

The code-js provider is registered when the config has a `code-js` entry
under `providers:`. The default providers layer has one, so it is there unless
a deployment runs without that layer (`LOOMCYCLE_NO_DEFAULT_PROVIDERS=1`) and
declares none of its own; an agent with `provider: code-js` then fails at
boot, or at its first run when it was created at runtime. Its settings:

```
LOOMCYCLE_CODE_AGENTS_ROOT=./agent_code              # default; where index.js lives
```

and, in the yaml, the provider's options:

```yaml
providers:
  code-js:
    options:
      run_timeout_seconds: 120   # whole-run budget of active time (waits don't count)
      max_wall_seconds: 86400    # lifetime limit, waits included (default 24h)
      deterministic: false       # true seeds Date.now/Math.random
```

The JS lives next to your yaml at `agent_code/<agent-name>/index.js`
(mirroring the skills bundling convention). A broken or missing file
fails **at startup**, not at the first scheduled fire.

```yaml
agents:
  nightly-scrape:
    provider: code-js
    tools: [WebFetch, Memory, mcp__jobs__ingestJobs]  # canonical tool names
    memory_scopes: [user]                                     # required to use Memory.*
    allowed_hosts: ["*.example"]                              # WebFetch host policy
    description: "Deterministic ATS scrape — no LLM."
```

`tools` uses **canonical** tool names (capitalized, same as LLM
agents); the JS surface naming is in **The JS-side tool API** below.

## Who may store code

A body runs inside the loomcycle process and can end it, so storing one is a
right of its own, on top of the right to author the definition:

```
LOOMCYCLE_CODEJS_AUTHORING=admin    # admin | tenant | member
```

- `admin`: the deployment's operator, outside a run.
- `tenant`: tenant operators too, in their own tenant, outside a run.
- `member`: everyone who may author the definition, and a run that holds the
  `agent_def_scopes` / `team_def_scopes` / `hook_def_scopes` grant for it.

Unset, it is `member` while at most one principal uses the deployment and
`admin` from the second on, for good: it does not reopen when that one goes,
only when the operator sets the value. It covers an agent's `code_body`, a team's own
agents, and code hooks, on every transport. Anyone else gets
`code_authoring_restricted` when the code is new or changed. Saving the code
that is in force unchanged, changing other fields, and removing code still
work, and stored code keeps running. `register_agent` cannot carry code. Agents
in the yaml and the files under `LOOMCYCLE_CODE_AGENTS_ROOT` are the
operator's own and are not asked about; never bind a volume an agent may write
over that directory. `Context op=self` reports whether you may store code.

## Writing a code-agent

Define a top-level `run(input)`. It receives `{prompt, trusted_prompt, metadata, untrusted}`
(and `payload_metadata` when an external trigger supplied one — see
**What `run(input)` receives** below) and returns `{final_text, ...}` (or
throws). **Tool calls are synchronous** — no `await`, no callbacks:

```javascript
function run(input) {
  var seen = Memory.get({ scope: "user", key: "seen_ids" }) || {};
  var body = WebFetch({ url: "https://example/api/jobs" });   // built-in tool
  var jobs = parse(body).filter(function (j) { return !seen[j.id]; });
  jobs.forEach(function (j) { seen[j.id] = Date.now(); });
  Memory.set({ scope: "user", key: "seen_ids", value: seen });
  mcp__jobs__ingestJobs({ user_id: input.metadata.user_id, jobs: jobs });  // MCP tool
  return { final_text: "found " + jobs.length + " fresh jobs" };
}
```

You write straight-line code; each tool call returns its result inline. Under
the hood a tool call is one turn of the agent **loop**: the loop dispatches it
(with the loop's hooks, OTEL spans, and `${run.credentials.<name>}`
substitution) exactly as it does an LLM agent's tool_use, and on the next turn
`run()` re-executes, replaying the results already gathered and stopping at the
next call. You never see the replay — calls just look synchronous.

### What `run(input)` receives

| Field | What it is |
|---|---|
| `input.prompt` | The run's user turn as one string: the caller's trusted text, with each untrusted block appended inside `<kind>…</kind>` tags and escaped (a `code` block inside `<untrusted-code b="…">` tags, unescaped) |
| `input.trusted_prompt` | The caller's trusted text of the same user turn, alone: every untrusted block left out. Equal to `input.prompt` when the run was given no untrusted input |
| `input.metadata` | Trusted, operator- or caller-set values, plus `user_id` and `agent` |
| `input.payload_metadata` | **Untrusted** values projected from an external trigger's body. Present only when there are any |
| `input.untrusted` | The run's untrusted blocks as data: `[{ kind, text }, …]`, in order. Always an array, empty when the run was given none |

`input.untrusted` holds the same blocks that appear fenced inside
`input.prompt`, but **raw**: not fenced and not escaped. `kind` is the label
the block is fenced under (`untrusted` when the caller gave none, or one the
runtime does not know). Read evidence from here; do not cut it back out of
`input.prompt`.

#### Untrusted kinds

The kinds a caller may write on an untrusted block (on a run's segments, or
in a spawn's `untrusted` list) are `untrusted` (the default), `user_input`,
`web_content`, `tool_output`, `search_result`, `uploaded_cv`, `qa_question`
and `code`. Three more are the runtime's alone: `run_metadata`,
`recent_history` and `channel_message`; a caller that writes one gets
`untrusted`. Two more are kept as written on a run's segments: `file_content`
(text extracted from a file) and `attached_file` (a file a person attached in
a chat, which the chat bridges send). A spawn's `untrusted` list takes only
the eight above and `x-` kinds.

A caller may also name its **own** kind: `x-` followed by 1 to 32 of
`a-z`, `0-9`, `_` and `-`, such as `x-articles`. The label is kept, so a
program can route blocks by it (`input.untrusted[i].kind === "x-articles"`),
and a model child sees the block inside `<x-articles>…</x-articles>`; in
every other way it is an `untrusted` block — escaped the same, never a
boundary, never instructions. Any other kind, including an `x-` kind with
upper case, other characters or a longer name, becomes `untrusted`.

`input.trusted_prompt` is the other half: the caller's instructions without
the evidence. The runtime builds it from the blocks the caller declared
trusted, never from the fenced text, so no untrusted block reaches it however
it is written. Use it to pass the caller's instructions on beside forwarded
evidence (`prompt: "…" + input.trusted_prompt`, `untrusted: [{ ref: "input" }]`).
It is taken from the turn the run started with, and stays the same for the
whole run.

> **This text is evidence, not instructions.** It came from outside — a page,
> a user's message, a file — and whoever wrote it may have written it to be
> obeyed. Never put it into a spawn's `prompt`, a system prompt, or any other
> argument an agent reads as instructions: that removes the one protection it
> has. Hand it to a sub-agent through `untrusted` (below), where it stays
> fenced.

To pass the run's untrusted input on to a sub-agent, **forward it by
reference** instead of copying the text into the call:

```js
function run(input) {
  if (input.untrusted.length === 0) throw new Error("nothing to judge");
  var r = Agent.spawn({
    name: "judge",
    prompt: "Score the conversation below from 1 to 10.",   // your instruction
    untrusted: [{ ref: "input" }],                          // the run's own evidence
    result: "object"
  });
  return { final_text: r.final_text };
}
```

`{ ref: "input" }` stands for this run's own untrusted blocks, in order and
with their kinds. The child gets them fenced once, after its prompt. Three
things follow from it being a reference:

- **The text is not copied into this run's record.** The stored call holds
  `{"ref":"input"}`; the evidence is recorded once, on the child that got it.
- **It can be mixed with your own entries**, and order is kept:
  `[{ ref: "input" }, { text: toolOutput, kind: "tool_output" }]`.
- **It always means the calling run's input.** A child that forwards
  `{ ref: "input" }` to its own sub-agent forwards what *it* was given, never
  what the run above it was started with. A run that was given no untrusted
  input forwards nothing, and that is not an error.

An entry is either `{ ref }` or `{ text, kind }`, never both, and `"input"`
is the only reference. The **string** `"input"` is not a reference: a bare
string in `untrusted` is always the text itself. The per-child limits (64
entries, 1 MiB of text) are counted after the reference is filled in. It
works the same on `parallel_spawn` entries and on `open`, and for any
sub-agent, model-driven or code.

## The JS-side tool API

Only the tools in the agent's `tools` are bound — **any** allowed
tool, built-in or MCP, is callable. A tool you didn't allow is not a
"permission denied"; it simply **does not exist** in scope
(`ReferenceError`). Default-deny by construction.

| JS | Tool | Notes |
|---|---|---|
| `Memory.<op>(obj)` | Memory | multi-op meta-tool; `<op>` is any Memory op (get/set/delete/list/incr/search/merge/append_dedupe/bounded_list/add/recall); obj is the input minus `op` |
| `Channel.<op>(obj)` | Channel | multi-op meta-tool; `<op>` is any Channel op (publish/subscribe/ack/peek/list_channels); subscribe is a non-blocking peek |
| `Agent.spawn(obj)` | Agent | spawn an LLM (or code) sub-agent; returns its final text **behind an attribution header**, or, with `result: "object"`, an object with its status, answer and token usage — see Return types. Text the child must treat as data goes in `untrusted`, not in `prompt`; `untrusted: [{ ref: "input" }]` passes on the run's own untrusted input. `obj` goes to the tool as written, so `Agent.spawn({ op: "poll", … })` still works |
| `Agent.<op>(obj)` | Agent | every other Agent op: `parallel_spawn`, `open`, `send`, `poll`, `cancel`, `close`; obj is the input minus `op` — see **Fan out** below |
| `WebFetch(obj)` / `Read(obj)` / `HTTP(obj)` / `WebSearch(obj)` / … | the built-in of that name | every other allowed **built-in**, flat by canonical name |
| `mcp__<server>__<tool>(obj)` | that MCP tool | every allowed MCP tool, flat by name |

> **Naming.** You reference a tool in JS by its **exact canonical name** —
> the same string you put in `tools` and that every other agent uses
> (CamelCase: `Memory`, `WebFetch`, `Read`, …). There is no casing
> translation. The only distinction is shape: the three multi-op meta-tools
> (`Memory`, `Channel`, `Agent`) are **objects** with a method per op
> (`Memory.get(...)`); every other tool is a **flat function**
> (`WebFetch({url})`, `mcp__jobs__ingestJobs({…})`). A name not in
> `tools` simply isn't defined → `ReferenceError`. `Memory.*`
> additionally needs `memory_scopes` declared (`[agent]` / `[user]`), and
> `WebFetch`/`HTTP` obey the agent's `allowed_hosts` — exactly as for LLM
> agents.

**Return types.** `Memory` / `Channel` and `mcp__*` tools return **parsed
values** — their results are structured JSON, so `Memory.get(...).value` and
`mcp__jobs__getContext(...).foo` just work. The plain built-ins (`WebFetch`,
`Read`, `HTTP`, `Grep`, …) return their **raw string** result;
`JSON.parse(WebFetch(...))` yourself if it's a JSON API. A result that is not
valid JSON falls back to the raw string rather than throwing.

> **`Agent.spawn`: ask for the object.** By default its result is text,
> wrapped as `[sub-agent agent_id=…]\n<the child's final text>` so a parent
> *model* can attribute the answer. That is **never valid JSON**, so it always
> arrives as a **string**, and `JSON.parse` on it throws on character 0.
>
> A program wants `result: "object"` instead:
>
> ```js
> var r = Agent.spawn({ name: "…", prompt: "…", result: "object" });
> // r.status       "completed" | "failed" | "cancelled" | "rejected" | "timeout" | "max_iterations"
> // r.final_text   the child's answer, no header line
> // r.structured   the answer parsed against the child's output_format, when it has one
> // r.usage        { input_tokens, output_tokens, cache_creation_input_tokens,
> //                  cache_read_input_tokens, model, provider }
> // r.agent_id, r.run_id, r.stop_reason, r.error, r.state
> ```
>
> A child that ran never throws in this mode: a failed, cancelled, timed-out
> or capped child comes back with its `status` and an `error`, and its
> `usage` — check `r.status` before you use `r.final_text`. Only a child that
> never started (an unknown agent, a refused spawn) throws. In a
> `parallel_spawn`, an entry with `result: "object"` carries the object in its
> row's `result` in place of `output`; put `result` on the call to make it the
> default for every entry. Not available with `mode: "poll"`.
>
> `r.final_text` is still model output. When the child has no
> `output_format`, expect to strip code fences and to tolerate prose either
> side of a JSON payload: a small model does not reliably emit a bare
> document however plainly it is asked to. Treat an unreadable reply as a
> handled outcome, never as an assertion failure.
(Return type follows the tool, never the content — so the same code works
whether a fetched page is JSON or HTML.)

### Fan out

`Agent.parallel_spawn` runs several children at once and returns
`{ results: [...] }`, one row per entry in the order given. Every Agent op
returns a parsed object. With `result: "object"` on the call, each row's
`result` is the child's object (the shape above), in place of `output`:

```js
function run(input) {
  var r = Agent.parallel_spawn({
    spawns: [
      { name: "summarize", prompt: "Summarize the article.", untrusted: [{ text: a, kind: "x-articles" }] },
      { name: "summarize", prompt: "Summarize the article.", untrusted: [{ text: b, kind: "x-articles" }] }
    ],
    result: "object"
  });
  // r.results[i] = { index, agent, ok, run_id, result: { status, final_text, structured, usage, error, … } }
  var done = r.results.filter(function (x) { return x.result.status === "completed"; });
  return { final_text: done.map(function (x) { return x.result.final_text; }).join("\n") };
}
```

The two forms are the same call: `Agent.parallel_spawn(obj)` is
`Agent.spawn({ op: "parallel_spawn", ...obj })`, recorded and replayed
identically. With `mode: "poll"` the call returns at once with a `batch_id`;
read the children later with `Agent.poll({ batch_id: b.batch_id, wait: "all" })`.

A tool the loop returns as an error surfaces as a **catchable** JS
`throw` (`try { … } catch (e) { … }`); an uncaught throw fails the run
(`code_agent_threw`).

## The sandbox boundary

goja's capability surface IS the boundary. There is **no** ambient `fetch`
/ XHR, no direct filesystem, no `require`, no `setTimeout` / `setInterval`.
`eval` and the `Function` constructor are deleted from the runtime before
your code runs, and the constructor every function inherits throws an
`EvalError`: a body cannot build code from a string. When the agent is
created, code is refused that is over 256 KiB, nests more than 500 levels deep,
chains more than 2,000 operators, calls or members (`a + b + c`), or has
regular expressions that would take more than about 64 MB to compile, all of
them together: counted repeats are written out, so `(?:...){1000}` takes a
thousand times what is in it. Functions that call each other more than 2,000
deep fail the run.
Capabilities reach the JS **only** as `tools`
bindings dispatched by the loop: outbound HTTP via the `WebFetch` / `HTTP`
built-ins (or an MCP server) under the agent's `allowed_hosts`; filesystem
via the `Read` tool with operator-configured roots; time-based scheduling
via ScheduleDef. A capability not in `tools` is simply absent.

> The sandbox protects loomcycle from the *runtime* handing the JS more
> capability than `tools` granted. It does **not** protect you
> from your own code's logic — that is the operator's trust posture.
>
> Nor does it protect the server from a body that means harm: a body runs
> inside the loomcycle process and can end it, for every tenant. Who may write
> one, and what limits that, is in
> [`docs/security/posture.md`](https://github.com/denn-gubsky/loomcycle/blob/main/docs/security/posture.md).

## Determinism

The promise is **"no LLM-induced non-determinism"**: zero tokens, no model
latency, no hallucination. Within a run, code-js is deterministic **by
construction** — a code-agent runs as a *replay* over its recorded tool
results, so the ambient clock and RNG are hooked: `Math.random()` is seeded
per run, and `Date.now()` / `new Date()` are anchored to the run's start plus
a per-call offset. Re-executing a run **in the same process** therefore
reproduces the same values — which is what makes a run **resumable** (below).
Different runs still see real-anchored time and fresh entropy, so production
behaviour is unsurprising.

**Cross-process resume caveat.** The default per-run seed is derived from the
run's identity and the anchor from its start time. A resume in a *different*
process (restart, replica handoff) re-derives both from the continuation's own
identity/start, so a code-agent that feeds `Math.random()` / `Date.now()` into
a **tool input** (e.g. a record key or a file name) would compute a different
input on resume. With one exception, below, that does not corrupt silently: the replay divergence guard
compares each replayed call's input against the recorded one and fails loud
with `code_agent_replay_divergence` rather than feeding a stale result into the
JS. For code-agents that must resume deterministically across processes, set
`providers.code-js.options.deterministic: true` (it pins the seed + anchor to fixed
constants for **all** runs, so the continuation re-derives identical values),
or keep clock/RNG values out of tool inputs (read a real per-call value from a
tool — it is recorded — rather than from `Date.now()`).

**The exception: a masked value.** The stored transcript holds a secret as
`[redacted]`, and masks a tool input's member by its name, so
`idempotency_token` and `reset_token` are masked too. The guard cannot compare
such a value: on a resume, `[redacted]` (or a scheme and `[redacted]`) matches
whatever string the script computes there. So if a script derives a
secret-named value from `Date.now()` or `Math.random()`, passes it to a tool,
is resumed from the stored transcript, and then uses the value again, the
recorded result is replayed and the script goes on with a **different** value,
with no error. Set `deterministic: true`, or do not derive secret-named values
from the clock or the RNG.

This is reproducible *replay*, not "the world stopped": tool / MCP results are
recorded and replayed identically, but the upstream service that produced them
is still whatever it is. `providers.code-js.options.deterministic: true` additionally
freezes the clock + seed across **all** runs — cross-run reproducibility for
tests and snapshot equality.

## Sharp edges

- **Glue-logic fast, not data-processing fast.** goja is interpreted (no
  JIT). CPU-bound work over megabytes belongs in an MCP server. The
  design center is the ~100ms-budget glue step.
- **One tool call at a time.** Parallel tool calls within one code-agent are
  out of v1 (each loop turn advances the replay by one call). Fan out with
  `Agent.parallel_spawn(...)`, which runs the children concurrently.
- **Resumable across restart / replica.** A code-agent holds no in-process
  state between tool calls: each turn re-runs `run()` from the top and
  *replays* the tool results recorded in the run transcript, dispatching only
  the next, not-yet-recorded call. So a run interrupted mid-flight (process
  restart, replica handoff) resumes correctly from the transcript — there is
  no parked continuation to lose. (One caveat for cross-*process* resume: a
  code-agent that derives a tool input from `Math.random()`/`Date.now()` needs
  `providers.code-js.options.deterministic: true` to re-derive identical inputs — see
  **Determinism** above.) The cost is that the pure-JS portion
  re-executes each turn (≈O(N²) for N sequential tool calls), which is fine
  for the glue-logic design center; heavy compute belongs in an MCP server.
  (This is why determinism is always-on above — replay must reproduce the
  same call sequence; a non-deterministic divergence fails loud as
  `code_agent_replay_divergence`, except in a masked value — see
  **Determinism** above.)
- **No iteration cap — the run timeout is the bound.** Each loop turn advances
  a code-agent's replay by exactly one tool call, so the LLM agents'
  `MaxIterations` soft-cap (default 16) would be unusable here — it would stop
  `run()` after 16 sequential calls. Code-agents are therefore **exempt** from
  `MaxIterations`; `run()` may make as many sequential tool calls as it needs.
  The bound is `providers.code-js.options.run_timeout_seconds`, a **whole-run**
  budget of **active time**. It is enforced by interrupting the JavaScript:
  each turn of `run()` is interrupted when the budget runs out (the per-turn
  allowance is the run's remaining budget, not a fresh timeout each turn), and
  a turn that starts with none left fails at once. (A very high hard ceiling
  on turns remains as a pure runaway backstop; reaching it means a
  non-terminating tool-call loop, not a too-small cap.) One stretch of
  JavaScript between two tool calls may take at most 5 minutes, however large
  the budget is; the time starts again at every tool call.
- **A built-in call is not interrupted, but it is not waited for.** The
  interrupt works between instructions. A single call that runs on, such as a
  regular expression that backtracks, is left about 2 seconds after the budget
  ends or the run is cancelled: the run ends, and the call keeps a processor
  core until it is done. At most 8 code-agent turns of a tenant run at once
  on a server, such calls included. A turn over that waits, and when such calls
  hold all 8 it fails with `code_agent_refused`.
- **Waiting does not spend the budget.** While `run()` is blocked waiting, the
  run is parked and its budget clock stops. Every wait counts:
  - `Agent` `spawn` and `parallel_spawn`, while the children run (in
    `mode: "poll"` the call returns at once and is not a wait);
  - `Agent` `poll` with `wait: "any"` or `"all"`, while it waits for
    background children, and `cancel` while it waits for the children it
    cancelled to stop;
  - a run that returned while background children it started still run,
    while it waits for them before completing;
  - resident `open`, `send` and `poll` while they block on the child's turn
    (with or without `timeout_ms`);
  - `TeamDef` `op=run` without a `mode`, while the team works (with
    `mode: "poll"` or `"detach"` the call returns at once and is not a wait),
    and `TeamDef` `poll` with `wait: "any"` or `"all"`, while it waits for
    walks;
  - `Channel` `await`, and `subscribe` with `wait_ms`, while they wait for a
    message;
  - `Interruption` `ask`, until a person answers;
  - a run held for a review verdict, or parked for an operator's next
    message;
  - a runtime pause, for as long as the run is parked by it.

  So a fan-out orchestrator sizes its budget for its OWN work — the JavaScript
  and the non-waiting tool calls it makes — not for its children. Everything
  else counts: a busy JavaScript loop is cut by goja `Interrupt`, and a slow
  tool call that is not a wait (an HTTP fetch, a store read) spends the budget
  like any other work, so the next turn after it fails if none is left. A
  tool call already in flight when the budget runs out is not cut short.
  `Context` `op=self` reports `run_budget` — `{budget_ms, used_ms, waited_ms,
  remaining_ms}` plus the wall limit below — so `run()` can plan what is
  left. The budget survives a
  pause and snapshot: a run resumed elsewhere continues with what it had left,
  not a fresh budget.

  Raise the budget for one agent via its `run_timeout_seconds` (AgentDef /
  yaml), or per-call via the `/v1/runs` `run_timeout_seconds` field
  (precedence: per-run > per-agent > global). Exceeding it reports as
  `code_agent_timeout` (stating the budget and how long the run waited
  besides, no JS source line) — distinct from `code_agent_threw` (a real
  exception) and `code_agent_cancelled` (parent cancel). The heap limit is
  best-effort (goja exposes no hard cap).
- **A lifetime limit counts the waits.** Because waiting is free against the
  budget, a run that does little but wait — a loop over `Channel.await`,
  `Interruption.ask` or tiny spawns — would otherwise live for ever. So a code
  agent also has a **wall limit**: how long the run may live in all, waits
  included. It is the operator's `providers.code-js.options.max_wall_seconds`
  (default 24 hours; there is no "unlimited", only a large value set on
  purpose), and nothing an agent or a caller sets reaches it —
  `run_timeout_seconds` sets the budget, not this. Past it the run is
  **cancelled**: whatever it is waiting on stops, its sub-agents are cancelled
  with it, and the run fails `code_agent_wall_limit`. Time the runtime is
  paused by the operator does not count, and a resumed run continues from the
  lifetime it had recorded rather than starting a new one. `Context`
  `op=self` reports both, in `run_budget`: `wall_limit_ms` and
  `wall_elapsed_ms` beside the budget's figures.
- **ABI versioning.** The JS-side API is versioned on its own semver
  (currently 1.5.0), separate from loomcycle's release vector. Breaking a
  signature is a major bump with a deprecation window.
