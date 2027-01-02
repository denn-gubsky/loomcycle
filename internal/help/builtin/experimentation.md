---
name: experimentation
description: The AgentDef + Evaluation fork-and-score pattern for self-improving agents.
---
The v0.8.5 substrate lets agents mutate themselves and rate the
results. Together, `AgentDef` (the mutation surface) and
`Evaluation` (the selection surface) form a single experimentation
loop:

```
1. fork    → create a variant
2. spawn   → run the variant against a workload
3. submit  → score the result
4. aggregate → compare variants
5. promote → make the best one active
```

Loomcycle deliberately does NOT auto-promote based on score —
selection is policy, lives in YOUR orchestration logic (max-score,
GA tournament, RLHF reward model, whatever fits the experiment).

## The fork

```
{"op":"fork", "name":"reviewer",
 "overlay":{"system_prompt":"... new prompt ..."},
 "description":"v2: trying terser feedback style"}
→ {"def_id":"def_v2_abc...", "version":2, "promoted":false, ...}
```

`fork` defaults `promote=false` — the new def is a shadow version,
not the active one. Operator-blessed `cfg.Agents[name]` stays the
ceiling for AllowedTools (forks may NARROW; never widen).

A fork can also move a variant between routing modes. An overlay with
`provider` or `model` pins it to that model and clears the parent's
`tier`; an overlay with `tier` clears the parent's `provider` and
`model`. An overlay that sets a pin and a `tier` together is refused.
`effort` is kept either way.

An overlay is stored as written or refused. A key the definition does
not have, a key sent twice and a key in the wrong case (`Model`) are
refused with the key named (`sampling: unknown key "temprature" — did
you mean "temperature"?`), here and in every other `*Def` tool.

## Spawning the variant

Use `Agent` with `def_id` pinning so the sub-run uses the fork
(not the active pointer):

```
{"name":"reviewer", "prompt":"...", "def_id":"def_v2_abc..."}
→ sub-run uses the v2 system prompt
```

The sub-run's `agent_def_id` is denormalised onto its `runs` row
AND onto any `Evaluation.submit` calls targeting that run — your
aggregate queries downstream automatically partition by def.

## Scoring

After the sub-run completes, score it:

```
{"op":"submit", "run_id":"<sub-run's id>",
 "score":0.83,
 "dimensions":{"correctness":0.9,"terseness":0.7},
 "rationale":"clear feedback, slightly verbose intro"}
```

`emitter_role` is derived server-side from your ctx vs the target
run's identity — `self` / `parent` / `external` / `unrelated`. You
don't supply it; the runtime stamps it. Your agent yaml's
`evaluation_scopes` gates which roles you may submit (default-deny).

A parent agent scoring its own sub-runs gets `emitter_role=parent`
(use `submit_descendants` scope). An unrelated coordinator scoring
any run gets `unrelated` (needs `submit_any`).

### Scoring from outside a run

A person or an application can score runs and read the scores back
without starting a run: `POST /v1/_evaluation` over HTTP, the
`Evaluation` gRPC RPC, the MCP `evaluation` tool, or the TS / Python
client's `evaluation()`. The body is the same op-discriminated input.
What the caller may do comes from its token, identically on all
three: a tenant operator token (`substrate:tenant`) may use every op
inside its own tenant, an admin token every op in every tenant. Any
other token holds `submit_self` only, and a caller outside a run is
not the run's agent, so for it every op is refused. A run or
evaluation in another tenant reads exactly like one that does not
exist.

## Aggregating

After N forks × M runs each:

```
{"op":"aggregate", "def_id":"def_v2_abc..."}
→ {"def_id", "count", "score": {mean, median, min, max, latest},
   "dimensions": {...}, "by_emitter_role": {...}}
```

Optional `include_lineage` walks `parent_def_id` and includes
ancestors' scores — useful when comparing a recent fork against
the cumulative history of its lineage.

## Promoting the winner

Once your selection policy picks the best fork:

```
{"op":"promote", "def_id":"def_v2_abc..."}
→ active pointer for "reviewer" now points at v2
```

New `Agent` spawns of `reviewer` (without `def_id`) now use v2.
Older sub-runs still in flight are unaffected (they pinned their
own def_id at spawn time).

A promote is refused over a name someone else holds: inside a
run, any but a name nobody holds or one a run of the same subject promoted.
While an agent is registered under the name (`register_agent`), only an operator
or an operator's run may promote, and in the shared tier only an operator outside
a run. `unregister_agent` removes only a registration its caller made, or for an
operator any. Leave the fork unpromoted for the holder or an operator.

## Rollback

If v2 degrades production, promote any prior def_id (including v1):

```
{"op":"promote", "def_id":"def_v1_orig..."}
```

Or retire v2 entirely:

```
{"op":"retire", "def_id":"def_v2_abc...", "retired":true}
```

Retired defs can't be promoted; they remain in the lineage for
historical evaluation queries.

## The canonical loop

```
for trial in 1..N:
  fork → variant
  for example in workload:
    spawn(variant, example) → run_id
    submit(run_id, score)
  aggregate(variant) → metrics
pick best metric → promote
```

See `help(topic="subagents")` for spawn mechanics; `help(topic="scopes")`
for how Memory + Channel state lives across forks.

## Sibling substrate: SkillDef

`SkillDef` (v0.8.22) mirrors `AgentDef` for SKILL bodies — same
fork / promote / retire surface, same lineage model, same active
pointer. Use it when you want to evolve a skill's prompt content
without binary or filesystem redeploys. See
`help(topic="skills-evolution")` for the full overlay shape +
how DB-active rows override the static SKILL.md body in both
consumption paths (system-prompt baking AND the `Skill` tool).
