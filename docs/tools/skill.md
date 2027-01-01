# The `Skill` tool — on-demand skills with a per-agent allowlist (RFC BA)

[Tools and tool policy](../TOOLS.md)

Skills are loaded **on demand** via the `Skill` tool, not bundled into the
system prompt. Skill sources are the filesystem (`LOOMCYCLE_SKILLS_ROOT`, with
nested `/`-grouped dirs like `<root>/doc/redactor/SKILL.md`), inline per-agent
YAML (`skills:` map), and the runtime `skill_defs` substrate — assembled into one
catalog the tool serves.

**`skills:` is a pattern ALLOWLIST**, not a bundle list. It governs which skills
the agent may **list, use (invoke), and author (SkillDef)** — one policy for all
three. Entry forms: `pat`/`+pat` (allow), `-pat` (deny), where `pat` is a
`/`-segmented glob (`doc/*`, `marketing/**`, exact `seo`). Evaluation: a name is
allowed iff (there is a positive entry it matches, or there are none) AND no
negative matches. **Empty/absent `skills:` = allow all**; `-*` = allow nothing.

```yaml
agents:
  doc/manager:
    model: smart
    tools: [Document]          # `Skill` is auto-added unless skills: [-*]
    skills: [doc/*, -doc/secret]   # may list/use/author doc/* except doc/secret
```

Every agent that may use any skill gets the `Skill` tool auto-added (mirror of
the `Context` auto-add); only `skills: [-*]` skips it. When `skills:` is a
whitelist, a short per-run note names the permitted patterns.

Wire shape (op-discriminated; `op` defaults to `invoke` for back-compat):

```jsonc
{
  "op":      "invoke" | "list" | "unload",   // default invoke
  "name":    "doc/redactor",       // op=invoke: the skill to load; op=unload: the one to take out
  "pattern": "doc/*",              // op=list: optional /-glob filter
  "when":    "now"                 // op=unload: optional, before the next model call
}
```

- `op=list` → the catalog **visible to this agent** = assembled catalog ∩ the
  agent's `skills:` allowlist ∩ optional `pattern`, as `[{name, description}]`.
- `op=invoke` (or a bare `{name}`) → the skill body as a tool_result, refused if
  the name is outside the allowlist.

- `op=unload` → takes a loaded skill's text out of the run's context. See
  [unloading a skill](#unloading-a-skill) below.

Constraint (unchanged): a skill's own `allowed-tools`/`tools` must be a **subset**
of the invoking agent's `tools`; a widening skill is refused at invoke time.

## Unloading a skill

A skill loaded with `op=invoke` is a tool result: it stays in the conversation
and is sent to the model on every later turn. `op=unload` replaces every copy
of that skill in the context with a one-line note, so its instructions stop
taking space and stop steering the agent:

```
[skill doc/redactor was loaded here and unloaded. Its instructions no longer apply. Load it again with Skill op=invoke if you need it.]
```

```jsonc
{"op": "unload", "name": "doc/redactor"}
// → {"name":"doc/redactor","unloaded":true,"applied":"next_call","freed_chars":7940,"note":"..."}
```

- **Who may unload.** Any agent that holds the Skill tool. It needs no
  `context.evict` block, because it reaches only the results of the run's own
  `invoke` calls. It is refused in `context.mode: stateful`, for a `code-js`
  agent and outside an agent run.
- **When the text leaves.** Under the same rule as every eviction
  ([when the text is replaced](../configuration/context-and-compaction.md#when-the-text-is-replaced-and-what-it-costs)):
  at once on a local provider or an uncached conversation (`applied:
  "next_call"`), and on a provider with a prompt cache at the first moment that
  does not waste the cache (`"deferred"`). `"when": "now"` forces it before the
  next model call on any provider, also for an unload that was left waiting. A
  `context.evict.apply` setting is honoured when the agent has one.
- **What is loaded.** `op=list` marks a loaded skill with `"loaded": true`,
  `loaded_chars`, and `"unload_pending": true` while an accepted unload waits.
  `Context op=self` lists the same as `loaded_skills`.
- **Nothing to unload** is not an error: the answer has `"unloaded": false`
  and a note saying why (never loaded, already unloaded, removed by a
  compaction, or shorter than the note).
- **The record keeps the text.** The transcript stores the skill in full, and
  the unload as a `context_evict` event with `trigger: "unload"`; a resumed or
  continued run rebuilds the same context.

### After a compaction

A compaction or recap that removes a loaded skill folds its text into the
summary, so the agent would go on working from a paraphrase of instructions it
believes it still has. The runtime therefore ends the summary with one line
naming those skills:

```
Skills loaded before this point whose text is no longer in context: doc/redactor. Load one again with Skill op=invoke before relying on it.
```

It names a skill only when no full copy of it is left in the kept turns, and
never one the agent unloaded. The runtime does not load skills again by
itself. With `context.reasoning: drop` there is no summary, and no line.

References: `internal/skills/` (loader), `internal/skillmatch/` (allowlist +
name/pattern validation), `internal/tools/builtin/skill.go`.
