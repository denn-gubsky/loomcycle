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
  "op":      "invoke" | "list",   // default invoke
  "name":    "doc/redactor",       // op=invoke: the skill to load
  "pattern": "doc/*"               // op=list: optional /-glob filter
}
```

- `op=list` → the catalog **visible to this agent** = assembled catalog ∩ the
  agent's `skills:` allowlist ∩ optional `pattern`, as `[{name, description}]`.
- `op=invoke` (or a bare `{name}`) → the skill body as a tool_result, refused if
  the name is outside the allowlist.

Constraint (unchanged): a skill's own `allowed-tools`/`tools` must be a **subset**
of the invoking agent's `tools`; a widening skill is refused at invoke time.

References: `internal/skills/` (loader), `internal/skillmatch/` (allowlist +
name/pattern validation), `internal/tools/builtin/skill.go`.
