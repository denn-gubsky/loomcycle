# Context and compaction

[All configuration pages](../CONFIGURATION.md)

## Compaction — tune it for the prefill cost

On a slow model, the prefill cost of a near-full window is what times you out — so compact **early** and keep a **small** verbatim tail. In a per-agent `compaction:` block:

- `autocompact_at_pct: 55` — compact well before the window fills (vs. the 80% default).
- `keep_last_n: 3` — a tool-heavy agent's tail (big file reads) dominates the post-compaction prefill, so fewer kept turns is the real lever.

When the provider reports a window, the loop also caps the kept tail to ~half the window automatically — folding an over-window tail into the summary — so a compaction always actually relieves pressure (it won't "succeed" yet leave you still over the window).

A compaction or recap that removes a skill loaded with `Skill op=invoke` ends its summary with one line naming that skill, so the agent knows to load it again before relying on it. See [after a compaction](../tools/skill.md#after-a-compaction).

### `memory_flush` — keep what a compaction throws away

```yaml
agents:
  assistant:
    memory_scopes: [user]        # REQUIRED — see below
    compaction:
      enabled: true
      memory_flush: true
```

A compaction replaces the conversation with a summary and drops the turns behind it. `memory_flush: true` queues those dropped turns for the memory consolidator first, so durable facts are extracted from them on its next pass.

It exists for a **coverage** gap rather than a capability one. Consolidation selects sessions whose runs are *all terminal* — so an interactive agent that compacts repeatedly and parks at `end_turn` instead of finishing is never consolidated from transcript at all. This is what puts those conversations in front of the consolidator. The bundled `chat/*` agents set it for exactly that reason.

It **banks; it does not flush.** Nothing is extracted at compaction time — the span goes on the same queue `Memory op=add infer=true` uses, and facts appear when the consolidator next runs. Recall will not see them immediately.

**`user` must be in `memory_scopes`, or the flag does nothing useful.** Consolidation drains user scopes only, so a span banked elsewhere would be queued and never read. Rather than fail silently, the runtime names it: every compaction marker then carries a `memory_banked.error` saying the agent has no user scope. Same when the run carries no `user_id`.

What gets banked is **dialogue only** — user and assistant text. Tool calls and tool results are filtered out by block type (a user turn that happens to contain JSON is content and survives verbatim), because feeding the extractor the runtime's own scaffolding is measurably what makes it extract scaffolding.

Reading the outcome: the `context_compaction` transcript event gains a `memory_banked` block with the queue-row id and turn count, or the reason nothing was banked. A failure there **never** fails the compaction — keeping the run alive outranks banking — and an oversized span is refused and named rather than silently truncated.

Once consolidated, a fact records where it came from. `Memory op=get` with `include_provenance: true` returns `origin: compaction` plus the originating run/session and an `origin_available` flag — `false` once retention has deleted that chat. The fact itself is never pruned for having a dead origin; see [§ retention](operator-tokens.md#9b-multi-tenant-authentication-rfc-l) for the chat clocks.

## `history_preload:` — a new chat starts with recent history

An agent people talk to again and again (a bridge's chat agent, the `/run` terminal) can start each **new** chat knowing the same person's latest chats with it:

```yaml
agents:
  assistant:
    history_preload:
      sessions: 3            # this user's latest chats with this agent, newest first (default 3, at most 20)
      within: 14d            # how recent a chat's last activity must be (default 14d)
      include: summary       # summary (default) | summary+tail
      tail_turns: 4          # summary+tail: the newest chat's last turns (default 4, at most 20)
      max_tokens: 1500       # cap on the whole block (default 1500, at most 8000)
```

`history_preload: {}` turns it on with every default; leaving the block out turns it off. Out-of-range values are refused at load (and at AgentDef create/fork) with the field named.

- **When.** Only the first run of a **new** top-level session. A continuation (`session_id` on the run) is never preloaded, and neither is a sub-agent.
- **What.** One `untrusted-block` of kind `recent_history`, placed after the system prompt, listing each chat's `session_id`, title, last activity and stored summary (a chat with no summary is listed by title). With `summary+tail` it adds the newest chat's last `tail_turns` turns — the user's and the agent's own words, never an untrusted block that chat received. The block is cut at `max_tokens` (four characters a token): later chats are dropped whole, then the oldest tail turns. It is what the model is sent, not part of the stored transcript, so History and later recaps do not read it back as this chat's text.
- **Whose.** The run's own user, resolved from the run identity, and the agent **by name** (its forks and versions count as one), in the run's tenant. Never another user's or another agent's chats; archived chats are left out. A run with no `user_id` gets nothing.
- **Summaries.** When a top-level run of the chat ends — completed, failed, cancelled or ended idle — the chat is recapped in the background with History's recap (the agent's `compaction.model` when set) and stored as its summary. The run's completion never waits for it; at most four recaps run at once per replica, one per chat, each bounded to three minutes, and a failure is logged and leaves the chat listed by title. A chat whose summary is already newer than its last run, and a no-trace chat, are not recapped.
- **Per run.** `POST /v1/runs` (and the MCP `spawn_run` / `spawn_runs` tools) take `"history_preload": "off"` to start one new chat without it (the bridges' `/new clean`). A run may only switch it off, never on; a token whose overrides are locked cannot send it.

The block is content-identifying: a fork that sets it mints a distinct hash.

## `context:` — reasoning-recap retention (a lighter-weight alternative to compaction)

Compaction summarizes the *whole* span it drops — including tool results — into one prose blob at a threshold. On a **long-horizon** run against a **weak or local** model that is exactly where quality suffers: a bloated append-only history poisons the model, and a lossy prose summary throws away the structured facts (which value, which file, which result) the next step needs. The `context:` block offers a different retention strategy tuned for that regime — it keeps the recent structured turns *verbatim* and distils only the older, verbose reasoning into a running note:

```yaml
agents:
  long-runner:
    context:
      mode: recap          # "append" (default, unchanged) | "recap"
      keep_last_n: 6        # recent tool_use/tool_result pairs kept VERBATIM
      reasoning: recap      # recap (default) | drop | keep
      recap_max_chars: 512  # bound on the running recap note
      autorecap_at_pct: 80  # recap when used/window crosses this % (50..95)
```

In `mode: recap` the loop, at an iteration boundary once the footprint crosses `autorecap_at_pct`, rebuilds what it FEEDS the model as: the pinned task + a bounded **running progress recap** + the last `keep_last_n` `tool_use`/`tool_result` pairs verbatim. The recap folds forward incrementally each time (the prior recap is rolled into the next), so the fed prompt stays flat — cost grows with the horizon linearly, not quadratically. Choosing `recap` mode turns auto-recap on; it takes precedence over the `compaction:` auto-trigger (the two are mutually exclusive per run). `Context op=compact` (and the manual compact control) trigger a recap instead of a compaction while in this mode.

- `reasoning: drop` — the cheapest policy: drop the evicted span with **no** recap call (keeps only the preamble + the last-N tail). No extra model round-trip.
- `reasoning: keep` — a no-op control (distils nothing); useful only to A/B the recap's contribution.

As with compaction, the **full transcript is always retained** — audit, replay, resume, and memory facts-extraction see the complete trajectory; only the fed window is distilled. The block is content-identifying (a fork that sets it mints a distinct hash), it is a per-run override on `POST /v1/runs` (`context`), and it flows down the spawn tree (a sub-agent inherits the parent's mode; its own def fills any gaps). An agent reads the resolved policy for its run via `Context op=self` (`context_policy`).

> **Which one?** `append` (+ `compaction`) stays the default and is right for most runs. Reach for `mode: recap` on a **local / weak model doing long procedural work**, where a growing prompt measurably degrades answers — that is the regime where keeping recent observations verbatim while recapping old reasoning wins on both cost and quality. On a frontier model at short horizons the two are quality-equivalent, so the motivation there is cost alone.

### `mode: stateful` — structured execution state

The strongest retention mode. Instead of a history (full, recapped, or otherwise), the model is fed only three things each step: the preamble, a **structured state object** it maintains, and the **latest observation**. It responds with a single `emit_state` call carrying a *patch* to the state and the *next action*:

```yaml
agents:
  procedural-runner:
    context:
      mode: stateful
      state_schema:              # optional — the shape the state (and every patch) must hold
        type: object
        additionalProperties: false
        properties:
          discovered: {type: array, items: {type: string}}
          current_dir: {type: string}
          done: {type: boolean}
      on_invalid_patch: retry    # retry (default) | fail
      max_patch_retries: 2
```

Each step the runtime: validates the patch against `state_schema` (a subset — object with typed properties + `additionalProperties`; `required` is not enforced per-step since the state accretes), merges it into the state with **JSON merge-patch** semantics (a `null` value deletes a key), records the new state on the transcript (a `context_state` event — a full audit of how the state evolved), then runs the named action to produce the next observation. The agent finishes by omitting the action (or `done: true`) and putting its answer in `final`. Because only the state + one observation is ever fed, the prompt stays **flat** and cost is linear in the horizon — the same O(T) property as recap, but the model carries an explicit, typed working memory instead of prose.

- **Actions, not tool calls.** A stateful agent does not call its tools directly — it *names* one in `action: {tool, input}` and the runtime dispatches it. The agent's tool catalog + the state schema are described to it in the preamble. It can read its own state back mid-run by naming `Context` with `op: state`.
- **Invalid patches** are rolled back and retried (the model is shown its rejected `emit_state` and the reason) up to `max_patch_retries`; `on_invalid_patch: fail` ends the run instead. `state_schema` is optional — omit it and patches are accepted unvalidated (useful before a schema is settled).
- **Model-proposed schemas (curation flow).** You don't have to hand-author `state_schema` up front. Run a new domain with no schema (or a rough one) and the model can **propose** one via `emit_state`'s optional `propose_schema` field — the shape it thinks the state should hold. A proposal is **inert**: it is recorded on the run's transcript (a `context_state` event with `proposed_schema`, and on the run result) for you to review, and it does **not** change validation for that or any run. To **adopt** one, fork the agent def with the proposed schema — `AgentDef fork name=<agent> overlay={"context":{"state_schema": …}}`, then promote it — and subsequent runs validate against it. This is the same propose-then-adopt curation as the ontology, reusing loomcycle's versioned agent-def substrate rather than a bespoke store; nothing an agent proposes takes effect until an operator promotes it.
- **When to use it:** long-horizon procedural work whose progress is a well-defined *state* (files discovered, hypotheses tested, a working directory) rather than a conversation. On loomcycle's benchmark it was the top arm at long horizon on a weak local model. It is **not** for open-ended conversation — the state must be a sufficient summary of the task, which a chat is not. It is opt-in per agent, like every other retention mode.
- **Multi-agent hand-off (the biggest win).** When a fan-out parent spawns a stateful sub-agent (via the `Agent` tool's `spawn` / `parallel_spawn`), the parent receives that child's **final state Σ** as the structured result — not its whole transcript. A single spawn folds the Σ (as JSON) into the child's `tool_result`; a `parallel_spawn` carries each child's Σ as a `state` field on its envelope entry (`{"results":[{"agent":…,"ok":true,"state":{…}}]}`). So a research team of N stateful children hands the parent N compact structured results instead of N growing transcripts — turning an O(T²)-per-agent × N blow-up into N independent O(T) streams. Non-stateful (append/recap) children return their text as before. (Team-orchestrator members still hand results up as text today — the `Team` path is a separate follow-on.)
- **Interactive runs, pause and resume.** An interactive stateful run parks at the end of each turn and waits for the operator, exactly like an append run: the turn boundary on the wire is `awaiting_input`, and the run emits a single `done` only when it actually ends. The operator's message reaches the model as the next **observation**, prefixed `operator:` — it is never written into Σ; the model decides what to record. A runtime pause parks a stateful run between steps, and a resumed or restored run starts from its last recorded Σ and the observation it was waiting on (an action's result, or the operator's message) — never from a replayed transcript. A session continuation of a stateful agent starts from the session's last Σ the same way. An action that was mid-flight when the process stopped is reported to the model as interrupted and is **not** re-run. Manual compaction (`POST /v1/runs/{id}/compact`) is refused with 409 `stateful_run`: Σ is bounded by eviction, not by summarising. Not yet wired: turn-cancel (`POST /v1/runs/{id}/cancel` 409s on a stateful run) and a per-turn step budget. The design rationale lives in RFC DH in the doc store.

### `mode: auto` — let the resolved provider pick

Rather than hand-picking recap vs stateful per deployment, set `mode: auto` and loomcycle resolves it at run start from the **provider the run actually landed on**:

```yaml
agents:
  worker:
    context:
      mode: auto            # local backend → recap · frontier API → stateful
```

A **local** backend (`ollama-local`, `vllm`, `llamacpp`) resolves to **recap** — schema-free, safe for a weaker model; a **frontier** API resolves to **stateful** — which needs reliable structured output. An **interactive** run takes recap regardless of tier — kept deliberately while interactive stateful chats are being proven in the field (stateful is the less forgiving mode for a model that fumbles its structured reply); an explicit `mode: stateful` is honoured for interactive runs. This is opt-in: an agent with no `context` block, or `mode: append`, is unchanged; an explicit `mode: recap` / `mode: stateful` always wins over `auto`. The mode is fixed at run start from the initially-resolved provider (a mid-run provider fallback keeps the chosen mode). So the same agent runs recap when it lands on your local Ollama and structured state when it lands on a frontier model, with one setting.

The per-run `context` override is available on `POST /v1/runs` and on the MCP `spawn_run` (and fan-out `spawn_runs`); the per-agent block reaches every transport via the resolved def.

### `recall` — fetch back a detail a distillation dropped

Every retention mode above is **lossy**: compaction summarizes the span it drops, recap keeps only a running note, stateful feeds only the state + the latest observation. That is the point — it keeps a long run affordable — but it means a specific value mentioned early (a token, a file path, a number, a decision) can be gone from what the model sees by the time it needs it. Growing the fed context back is the thing these modes exist to avoid.

`recall: true` closes that gap without regrowing the prompt. As a run distils, each evicted span is embedded into a small **run-scoped index**; the agent gains a `Recall` tool that takes a **free-text** question and returns the most similar *original* spans verbatim:

```yaml
agents:
  long-runner:
    context:
      mode: recap
      recall: true          # off by default; harvest evicted spans + grant the Recall tool
```

So distillation now *shrinks* the fed context while *growing* a searchable index of what it dropped — a needle buried past a distillation boundary stays reachable by asking for it. The query is free text (not an id or exact wording) on purpose: models query fluently in plain language but barely reproduce identifiers, which also makes the tool far likelier to actually be used. `Recall` also transparently searches the agent's **durable memory**, so a fact learned in an earlier session may surface through the same call — the model needn't know where a fact lives.

Notes:
- **The `Recall` tool is auto-granted.** Setting `recall: true` adds `Recall` to the run's toolset automatically — you do **not** also have to list it in `tools:`. (An agent's `tools:` allowlist is otherwise default-deny: an empty list grants *no* tools, so without this a recall agent would have the index but no way to query it.) Recall is read-only over the run's own evicted spans and the agent's own memory, so the auto-grant widens the allowlist but not the trust boundary. Needs an embedder (below); with `recall` off, nothing is granted.
- **Needs an embedder.** The index keys and queries on embeddings, so `memory.embedder` must be configured; without one recall is inert — the index is not built and the tool is not granted.
- **Works in every mode** (`append` + `compaction`, `recap`, `stateful`) — it hooks the same distillation boundary each uses.
- **Off is byte-identical.** `recall` unset/false changes nothing; a resumed run does not re-index (it replays its past distillations).
- Available per-agent and as a per-run `context.recall` override on the same surfaces as the rest of the block.

### `harvest_to_memory` — keep an evicted span's facts across runs

`recall` (above) keeps an evicted span reachable *within the run*. `harvest_to_memory` is its cross-run sibling: as any distillation mode evicts a span, that span is **banked for the memory consolidator**, which extracts its durable facts into the agent's long-term memory — so a fact the agent learned mid-run survives into future runs:

```yaml
agents:
  long-runner:
    memory_scopes: [user]     # required — consolidation drains user scopes
    context:
      mode: recap
      harvest_to_memory: true # off by default
```

It **generalizes `compaction.memory_flush`** (which banks only on L0 compaction) to the other distillation modes — `recap` evicts spans that `memory_flush` never saw, and a long-lived session that never terminates is one the background consolidator's session scan would otherwise skip entirely; banking its evicted spans gets them consolidated regardless.

Why banking (deferred) rather than extracting inline at each boundary: a measurement (the fact-harvest-quality probe) showed that extracting facts from each distillation span *in isolation* loses the coreference-dependent ones — a fact whose subject was named two spans earlier ("my project *Streaky*" … later "*it* hit 500 users") can't be named from the later span alone, so a per-span extractor drops it while the consolidator's whole-transcript extraction keeps it. Banking hands the consolidator that broader context, so no facts are lost to fragmentation, and it adds no model call to the run's own hot path.

Notes:
- **Needs `user` in `memory_scopes` and a `user_id` on the run** — same prerequisite as `memory_flush` (the consolidator only drains user scopes). A misconfigured agent surfaces a non-fatal error rather than silently never harvesting.
- **Only the conversation is banked.** A span's trusted caller text, the model's replies and operator steers reach the consolidator. Untrusted blocks, tool output (WebFetch, HTTP, MCP results) and the recap or summary text the runtime composed do not. In `stateful` mode an evicted span is tool observations and evicted state, so nothing is banked.
- **Deferred, not immediate.** Facts appear after the consolidator's next pass, not mid-run — which is what cross-run harvest wants (within-run immediacy is `recall`'s job).
- **Off is byte-identical**; a resumed run does not re-bank (it replays its past distillations).
- Available per-agent and as a per-run `context.harvest_to_memory` override.

### `evict` — let the agent take tool results out of its own context

A tool result stays in the conversation, and is sent to the model again on every turn, until a compaction or recap replaces it. Often the agent is done with it long before that: a long log it has read, a file it has since edited. **Eviction** replaces the text of such a result, in what the model is sent, with a one-line **stub** that names the tool call and the reason. The agent chooses which results go, and nothing is summarized. A loaded skill is such a result too, and [`Skill op=unload`](../tools/skill.md#unloading-a-skill) takes it out without this block.

```yaml
agents:
  long-runner:
    context:
      evict:                # the block is the grant; `evict: {}` is enough
        apply: deferred     # optional: deferred | now
```

An agent definition that has the block may use two operations of the `Context` tool: `op=context_items` lists the largest tool results, each with a **handle** (a short name for one result), and `op=evict` evicts results by handle. See [the `Context` tool](../tools/context.md#context-opcontext_items-and-opevict--drop-tool-results-you-are-done-with). Without the block both are refused, and the `Context` tool's definition does not mention them, so an agent without the grant pays no tokens for the feature. They are also refused in `mode: stateful` (including `mode: auto` when it resolves to stateful), where the model is not sent the history at all, for a `code-js` agent, and outside an agent run.

- **Write `evict: {}`, not a bare `evict:`.** In YAML a key with nothing after it is null, which is the same as leaving it out, and grants nothing.
- **A run can be given the block by its caller.** Like the other `context` fields, `evict` is accepted in the per-run `context` override, also for an agent whose definition does not have it. A sub-agent takes its parent's block.

**What can be evicted.** Tool results, and only those. The system prompt, the user's messages, the agent's own text and the inputs of its tool calls always stay. The stored transcript keeps every full result; only what the model is sent changes. An agent that needs the content again calls the tool again. The pictures a result carries leave with it, and they count toward its size, so a screenshot with one line of text is still worth evicting. A result that is no longer than its stub, and has no picture, is not evicted: the answer lists it under `too_small`.

#### When the text is replaced, and what it costs

A provider with a **prompt cache** stores the start of a request it has already read, and reads that part back more cheaply on the next call. The match runs from the beginning of the request up to the first difference. Changing a result in the middle of the conversation therefore makes the provider read everything after it again at the full price, and possibly pay to write it to the cache again. Freeing a small result this way can cost more than it saves.

`apply` chooses between the two answers:

- `deferred` — the eviction is accepted at once, and the text is replaced at the first moment that does not waste the cache: the cache has gone cold, a compaction or recap rewrites the history anyway, or the saving outweighs rewriting the cache. Until then the result is still sent, and `context_items` shows it as `pending`.
- `now` — the text is replaced before the next model call.

A pending eviction does not wait for a full window. It is applied before the run would compact, and whenever the context is near its limit, whatever the state of the cache. The run then decides whether it still has to compact.

When `apply` is not set, the provider serving the run decides. A provider that bills a cache read below plain input gets `deferred`, because an early rewrite costs money there. A local provider, or one with no prompt cache, gets `now`: nothing is billed for the lost cache, and space in the context window is what runs short. An agent can also ask for one eviction to happen at once with `when: "now"` on the call, for example to make room for a large result it is about to fetch.

#### Evicting without being asked: `tool_results`

Models rarely tidy their own context. With `tool_results` in the block, the runtime does it: at each model call it looks for tool results that are both old and large, and evicts them the same way, with a stub whose reason reads `older than 10 model calls`.

```yaml
agents:
  researcher:
    context:
      evict:
        tool_results: {}            # on, with the defaults below
        # tool_results:
        #   older_than_calls: 10    # default 10
        #   min_chars: 2000         # default 2000
        #   keep_last: 3            # default 3
        #   exclude_tools: [Path, Document.query_documents]
```

| Key | Default | Meaning |
|---|---|---|
| `older_than_calls` | 10 | A result is a candidate once this many model calls have been made since it arrived (at least 1). The age is counted in model calls, not in user turns: one turn of an interactive run can hold dozens of calls. |
| `min_chars` | 2000 | Smaller results are left alone. A picture counts as 6,400 characters. |
| `keep_last` | 3 | The newest results are never candidates. It matters only with a small `older_than_calls`. |
| `exclude_tools` | none | Results of these tools are never candidates. A name is a tool (`Path`), or a tool and one of its operations (`Document.query_documents`). At most 64 names. |

- **Write `tool_results: {}` to take the defaults.** A bare `tool_results:` is null in YAML and turns nothing on.
- **A call the agent repeats stays young.** When the agent makes the same call again, the age of its earlier result counts from the repeat, so a file or plan the agent keeps going back to is not evicted while it does.
- **The policy follows `apply`.** On a provider with a prompt cache a candidate waits like an agent's own eviction: for a cold cache, a compaction, a context near its limit, or the point where the saving outweighs the rewrite. With `apply: now`, or on a local provider, it leaves as soon as it is old enough.
- **Nothing is recorded until the text is replaced.** The run's stream and transcript then carry one `context_evict` event with `phase: applied` and `trigger: policy`; `context_items` does not show a candidate as `pending`.

The defaults come from replaying the policy on stored transcripts of two long interactive agents. At 10 calls and 2,000 characters it freed 9% and 12% of their input tokens. A lower age frees more and evicts more of what the agent goes back to; a higher one frees little.

**Listings are what an agent most often needs again.** In that replay every evicted result whose content the agent used later was a listing: a document query, a relation list, a directory listing. The agent reads identifiers from it many calls later. With the defaults that meant one repeated listing call in about 46 calls. An agent that works from listings for a long time can name those calls in `exclude_tools`; for that agent the policy then freed 3% instead of 9%.

#### One copy of a repeated call: `duplicates`

An agent often makes the same call again: it reads a plan, acts, and reads the plan again. Each result stays in the context.

**The same text again.** When a call with the same tool and input returns exactly what the nearest earlier one did, the new result is replaced before the model is sent it:

> [same result as an earlier call of mcp__tracker__plan_get {"id":"p1"}. It is not repeated here. Call the tool again if that copy is no longer in context.]

The earlier copy stays where it is, so nothing in the prompt cache changes and this never waits. It is **on for every agent that has the `evict` block**; `duplicates: false` turns it off. A result that carries a picture is never treated this way, and the new result is kept in full when the earlier copy has been evicted or is about to be.

**A changed result.** With `duplicates_changed: true`, when a call that only reads returns different text from before, the newer result is the current state and the earlier one is evicted, with the reason `a newer result of the same call follows`. This changes text the cache holds, so it follows `apply` like any other eviction. It is off by default.

It applies only to calls known to read, because a second answer of a call that acts is not a newer version of the first: two `Agent` calls with the same prompt give two answers, and both may matter. The runtime knows these as reads:

- `Read`, `Grep`, `Glob`, `Identity`;
- the reading operations of `Document`, `Path`, `Memory`, `History` and `Context`;
- an MCP tool whose server marks it with `readOnlyHint`.

`duplicates_tools` corrects the list for one agent. A name adds a call the runtime does not know to be a read, and a name with `-` in front removes one:

```yaml
context:
  evict:
    duplicates_changed: true
    duplicates_tools: [mcp__tracker__plan_get, -Document.search]
```

In the stream and the transcript the first case is a `context_evict` event with `trigger: duplicate`, the second with `trigger: superseded`.

#### When it helps

Eviction helps a long run whose context is mostly large results that are each used once: reading logs, searching, fetching pages, querying documents. It does not help with results the agent is still working from, because fetching one again costs more than keeping it. It does not replace compaction: the agent's own text and the user's turns still accumulate.

#### On the stream and in the transcript

An eviction the agent asks for, with `Context op=evict` or `Skill op=unload`, emits a `context_evict` event twice, on the run's stream and in its transcript:

```json
{"type":"context_evict","context_evict":{"phase":"requested","tool_use_ids":["toolu_..."],"reason":"no longer needed","trigger":"self","now":true}}
{"type":"context_evict","context_evict":{"phase":"applied","tool_use_ids":["toolu_..."],"reason":"no longer needed","trigger":"self","freed_chars":12345}}
```

An eviction the runtime makes on its own emits only the second, `applied`: what it picks is worked out again at every model call, so nothing is recorded until the text is replaced.

- `phase` — `requested` (the agent asked) or `applied` (the text was replaced by stubs). With `deferred`, the second can come much later than the first.
- `tool_use_ids` — the tool calls whose results are concerned.
- `reason` — the agent's words, when it gave any: the first line only, cut at a word boundary to about 200 characters. For the runtime's own evictions, `older than N model calls` or `a newer result of the same call follows`; empty for `duplicate`.
- `trigger` — who chose the results: `self` (the agent, with `Context op=evict`), `policy` (`tool_results`, by age and size), `duplicate` (a repeated call returned the same text), `superseded` (a repeated read returned newer text) or `unload` (the agent, with `Skill op=unload`).
- `now` — on `requested`, the agent asked for an immediate eviction.
- `freed_chars` — on `applied`, the characters removed, less the stubs put in their place.
