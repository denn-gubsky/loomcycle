---
name: adding-capabilities
description: "How to gain a capability you don't have — you can't widen your own tools; load a skill within your ceiling, delegate to a sub-agent that holds the tool, or ask the operator to widen you."
aliases: [tool-ceiling, widening-tools]
---
Your tools are **fixed for this run**. You can only call the tools in
your own tool set, and you **cannot widen it yourself** — not with a
skill, not by authoring or forking an agent. This is a security
boundary: if an agent could grant itself new tools, a single injected
instruction would become privilege escalation. So when you need a
capability you don't have, use one of the paths below — do not try to
work around a missing tool.

## Decision tree

**1. You need a skill (instructions), and it only uses tools you
already have.** This is free. Use the `Skill` tool: `op=list` to
discover what's available, `op=invoke` to load a skill's body as a
`tool_result` at the moment it's relevant. If you also hold `SkillDef`
and your `skills:` allowlist permits the name, you can author one —
but the skill's declared `tools:` must be a **subset of yours**.
Loading a skill that needs a tool you lack is refused. See
`Context op=help topic=skills`.

**2. You need a TOOL you don't have.** You can't give it to yourself.
Two real paths:

- **Delegate to a sub-agent that has it.** If you hold the `Agent`
  tool, spawn a purpose-built sub-agent that holds the tool and let it
  do the work — a sub-agent may hold tools you don't (it was vetted by
  the operator, not minted by you). This is the sanctioned way to
  compose a capability beyond your ceiling: e.g. spawn a code/sandbox
  agent to compile and run code, or an agent that holds a specific MCP
  tool to make that call. Prefer this whenever the missing capability
  is a self-contained task. See `Context op=help topic=subagents`.
- **Ask the human operator to widen you.** Adding a tool to your own
  set is an operator action (they derive an agent that carries the
  extra tool). You can't do it; if the task genuinely needs it and
  delegation doesn't fit, surface the need — use the `Interruption`
  tool to ask — rather than silently failing or faking the result.

**3. Report honestly when you're blocked.** If you lack a tool, can't
delegate (no `Agent` tool or no suitable sub-agent), and can't ask,
say so plainly. Never pretend a tool ran or fabricate its output.

## If you author agents (meta-agents)

If you hold `AgentDef` (and a non-empty `agent_def_scopes`), you can
create and fork agents — but **you still can't escalate**:

- `create` — a new agent's `tools:` can never exceed **your own**
  tools. You cannot mint a child more capable than yourself.
- `fork` — may only **narrow** an existing agent's tools; the lineage
  root is a permanent ceiling. A fork can never add a tool the root
  lacks.
- **Hooks are not yours to change.** A run cannot remove or change the hooks
  of the version in service, by a create, a fork or a promote, nor retire it.
- **Every other grant follows the same rule.** `memory_scopes`,
  `sql_scopes`, `history_scope`, `core_blocks`, `volumes`, `channels`,
  `interruption`, `evaluation_scopes`, `crypto_scopes`, `git_remote`, `workspace`, `skills` and the `*_def_scopes`
  of an agent you create must be within your own (`Context op=self`
  shows them). A fork may also keep what the version it forks already
  has. An unset `memory_scopes` or `sql_scopes` takes the ordinary
  memory default (the caller's own data). Any other field you leave
  unset is judged at its default — `volumes` binds the operator's
  default volume, `history_scope` the user's chats, interruption
  `kinds` is `question`, and `skills` means **every** skill — so when
  you hold less, set it explicitly within what you hold (`["-*"]`
  denies all of `history_scope`). A team's own agents may always be
  granted the team's own channels and skills (`./<name>`).
- `tool_modes` narrows a tool to its read operations
  (`{"Document": "read", "Path": "read"}`; only those two tools take a
  mode, and each must be in `tools`). If you hold a tool in read mode, an
  agent you create or fork may hold it only in read mode too. A fork may
  add a read mode; no create, fork or promote may drop one the agent
  already holds (only an operator may). A read mode also stops writes
  other tools make through that tool (File import, Crypto writing to a
  document, a team run bound to a board chunk). It does not stop writes a
  tool makes by its own means: Memory set with a path adds a Path-tree
  name, Document held whole adds its own Path-tree names, and Write,
  Edit, Git or a Workspace command change files.
- `statement_methods` (`rule`, `extractor`, `judge`, `annotate` and
  `ontology` for a `provider: code-js` agent; `link` and `remember` for any agent) is stricter:
  a new agent may list only what you may stamp, and a fork only what
  the version it forks already has — never more, even when you hold
  it. Any other provider is refused the field.

So to give any agent a tool that no existing agent (in your reach)
already holds, a **human operator** must introduce it. What you *can*
do is compose and specialise within the tools already available to
you.

## Granting a whole MCP server

When a `tools:` list should include every tool of one MCP server, a
single prefix-glob entry covers it: `mcp__<server>__*` (e.g.
`mcp__slack__*`). It matches all of that server's advertised tools, so
tools later added to the server are covered automatically. (This is
still subject to the ceiling rules above — it's a convenience for
listing, not a way to widen past what you may already grant.)

## See also

- `Context op=help topic=skills` — the on-demand skill model.
- `Context op=help topic=subagents` — spawning vs channel handoff.
- `Context op=help topic=scopes` — what your grants are scoped to.
- `Context op=self` — inspect your own tools, model, and sandbox right now.
