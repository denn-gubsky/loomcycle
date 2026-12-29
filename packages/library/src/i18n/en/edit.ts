import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the create / fork / clone / promote / retire modals (LibraryEditModal.tsx, HookDefEditModal.tsx).
//
// Byte-identical to the text the modals showed before RFC HQ: the Web UI embeds
// them, and its operators know this wording. Field keys (max_tokens, top_p…),
// wire values (streamable-http, low / middle / high, agent / user) and
// placeholders that are pure data stay literal in the components.
export const edit = {
  // ---- The modal's frame
  "edit.title.create.agent": "Create agent",
  "edit.title.create.skill": "Create skill",
  "edit.title.create.mcp": "Create MCP server",
  "edit.title.clone.agent": "Clone agent",
  "edit.title.clone.skill": "Clone skill",
  "edit.title.clone.mcp": "Clone MCP server",
  "edit.title.fork.agent": "Edit (fork) agent",
  "edit.title.fork.skill": "Edit (fork) skill",
  "edit.title.fork.mcp": "Edit (fork) MCP server",
  "edit.forksFromYaml": "— forks from yaml",
  "edit.forksFromYamlTitle":
    "The first fork of a yaml-static entry auto-bootstraps a v1 lineage root from cfg before attaching this fork as v2.",
  "edit.name": "name",
  "edit.description": "description",
  "edit.descriptionPlaceholder": "short summary",
  "edit.promote": "Promote immediately (set as active version)",
  "edit.cancel": "Cancel",
  "edit.saving": "Saving…",
  "edit.submit.create": "Create",
  "edit.submit.clone": "Clone",
  "edit.submit.fork": "Save fork",
  "edit.remove": "remove",
  "edit.tools": "tools",

  // ---- The agent's two edit surfaces
  "edit.surface.label": "Edit surface",
  "edit.surface.form": "Form",
  "edit.surface.list": "All parameters",
  "edit.surface.formHint": "The common fields. Switch for every parameter this agent has.",
  "edit.surface.listHint": {
    one: "Every parameter, {count} of them, with a hint each. Empty = inherited.",
    other: "Every parameter, {count} of them, with a hint each. Empty = inherited.",
  },

  // ---- Agent form
  "edit.agent.customTiers": {
    one: "⚠ This definition has custom tier name {tiers} that this modal does not render. The substrate's overlay merge does a full replacement of {models}, so if any standard tier (low / middle / high) below has a candidate, those custom tiers will be dropped from the fork. Edit via yaml to preserve them.",
    other: "⚠ This definition has custom tier names {tiers} that this modal does not render. The substrate's overlay merge does a full replacement of {models}, so if any standard tier (low / middle / high) below has a candidate, those custom tiers will be dropped from the fork. Edit via yaml to preserve them.",
  },
  "edit.agent.provider": "provider",
  "edit.agent.model": "model",
  "edit.agent.tier": "tier",
  "edit.agent.effort": "effort",
  "edit.agent.systemPrompt": "system prompt",
  "edit.agent.systemPromptHint": "— freetext markdown; raw newlines preserved",
  "edit.agent.systemPromptPlaceholder": "You are a researcher. Follow these rules…",
  "edit.agent.codeBody": "code body",
  "edit.agent.codeBodyHint": "— inline JavaScript orchestrator (RFC J)",
  "edit.agent.codeReadOnly": "Read-only: you may not store new or changed code on this server. Ask its operator.",
  "edit.agent.toolsHint": "— comma-separated tool names (Read, WebFetch, Memory…)",
  "edit.agent.skills": "skills",
  "edit.agent.skillsHint":
    "— pattern allowlist for on-demand skills (governs list / use / author): e.g. {allowOnly} allows only doc/* skills, {denyAll} forbids all. Empty = allow all.",
  "edit.agent.zeroDefault": "0 = default",
  "edit.agent.zeroProviderDefault": "0 = provider default",
  "edit.agent.zeroGlobalDefault": "0 = use global default",
  "edit.agent.internalCheckbox": "maintenance plumbing",
  "edit.agent.contextHint":
    "{maxContext} is the INPUT window, not the output cap — on a local model it sets that agent’s own {numCtx}, so a smaller window is a cheaper, faster call. {internal} keeps the agent’s sessions out of the chat surfaces, which is also what stops a consolidation pass reading them back as material; it can be turned ON here but not off — clearing it needs a new def.",
  "edit.agent.maxChildrenHint":
    "— cap on Agent.parallel_spawn fan-out from this agent; 0 = use runtime default ({n}). Sequential Agent.spawn is unaffected.",
  "edit.agent.providers": "providers",
  "edit.agent.providersHint": "— comma-separated priority list; overrides library ProviderPriority when set",
  "edit.agent.models": "models (per-tier)",
  "edit.agent.modelsHint":
    "— per-tier candidate list; model may be a literal model name or an alias from the top-level models: map (e.g. local-gemma); leave a tier empty to inherit from the library Tiers map",
  "edit.agent.addCandidate": "+ add candidate",
  "edit.agent.inheritsDefault": "(inherits library default)",
  "edit.agent.modelOrAlias": "model or alias",
  "edit.agent.sampling": "sampling",
  "edit.agent.samplingHint":
    "— per-agent LLM sampling; blank = provider default, 0 = explicit (temperature 0 is deterministic)",
  "edit.agent.temperaturePlaceholder": "blank = default; 0 = deterministic",
  "edit.agent.seedPlaceholder": "reproducibility (OpenAI/Gemini/Ollama)",
  "edit.agent.stopHint": "— comma-separated stop sequences (max {max})",
  "edit.agent.hooks": "hooks",
  "edit.agent.toolHooks": "tool hooks",

  // ---- Skill form
  "edit.skill.toolsHint": "— comma-separated; must be a subset of the calling agent's tools",
  "edit.skill.body": "body (markdown — required)",
  "edit.skill.bodyPlaceholder": "# Skill instructions in markdown…",

  // ---- MCP server form
  "edit.mcp.transport": "transport",
  "edit.mcp.stdioDisabled": "stdio disabled (operator sets {setting})",
  "edit.mcp.command": "command",
  "edit.mcp.commandHint": "— runs on the loomcycle host (arbitrary command, RCE-class trust)",
  "edit.mcp.args": "args",
  "edit.mcp.commaSeparated": "— comma-separated",
  "edit.mcp.env": "env",
  "edit.mcp.url": "url",
  "edit.mcp.headers": "headers",
  "edit.mcp.headerName": "header-name",
  "edit.mcp.valueExample": "value (e.g. {example})",
  "edit.mcp.addRow": "+ add row",

  // ---- What stops a save (checked in the browser)
  "edit.problem.nameRequired": "Name is required.",
  "edit.problem.nameTaken": "An entry named \"{name}\" already exists. Use Edit (fork) on its row instead.",
  "edit.problem.nonNegativeInteger": "{field} must be a non-negative integer (got \"{value}\").",
  "edit.problem.codeBodyRequired": "code_body is required for a code-js agent.",
  "edit.problem.tierPartialRow":
    "tier \"{tier}\": every model row needs both provider AND model (or leave both blank).",
  "edit.problem.notNumber": "{field} must be a number (got \"{value}\").",
  "edit.problem.outOfRange": "{field} must be between {min} and {max}.",
  "edit.problem.notInteger": "{field} must be an integer (got \"{value}\").",
  "edit.problem.belowMin": "{field} must be ≥ {min}.",
  "edit.problem.tooManyStops": {
    one: "stop accepts at most {count} sequences.",
    other: "stop accepts at most {count} sequences.",
  },
  "edit.problem.skillBodyRequired": "Skill body is required (substrate refuses empty bodies).",
  "edit.problem.commandRequired": "Command is required for a stdio server.",
  "edit.problem.urlRequired": "URL is required.",
  "edit.problem.urlProtocol": "URL protocol must be http or https.",
  "edit.problem.urlInvalid": "URL is not a valid http(s) URI.",
  "edit.problem.hook": "hooks · {event}: {problem}",
  "edit.problem.toolHook": "tool hooks · {tool} {event}: {problem}",
  "edit.problem.maskedUrl":
    "The URL holds a masked value ({mask}) — the Library never shows a configured secret. Enter the value, or a {cred} or {runCred} reference.",
  "edit.problem.maskedHeader":
    "Header {key} holds a masked value ({mask}) — the Library never shows a configured secret. Enter the value, or a {cred} or {runCred} reference.",
  "edit.problem.maskedEnv":
    "Env var {key} holds a masked value ({mask}) — the Library never shows a configured secret. Enter the value, or a {cred} or {runCred} reference.",

  // ---- A refusal from the runtime, reworded (explainServerErrorOf)
  "edit.server.staticName": "An entry with this name is defined in yaml. Pick a different name.",
  "edit.server.noVersion": "No existing version found for this name. Use Create instead of Edit.",
  "edit.server.noStore": "Substrate is not configured. Set up a store backend in loomcycle.yaml.",
  "edit.server.noConfig": "Substrate is not configured. Operator's root config is missing.",
  "edit.server.stdioNotAllowed":
    "stdio MCP servers require the operator to set {setting} (host RCE opt-in), or declare the server in yaml mcp_servers:.",
  "edit.server.toolsWiden": "Fork can't add tools beyond the calling agent's ceiling. Trim tools.",
  "edit.server.emptyBody": "Body cannot be empty.",
  "edit.server.hostNotAllowed": "URL host is not in {setting}. Add it to operator yaml first.",

  // ---- The hook definition modal (HookDefEditModal.tsx)
  "hookEdit.titleNew": "New hook",
  "hookEdit.titleFork": "Fork {name}",
  "hookEdit.titleForkUnnamed": "Fork hook",
  "hookEdit.problem.event": "choose the event this hook answers",
  "hookEdit.problem.bodyKind": "choose the body kind: code-js or http",
  "hookEdit.problem.codeNeedsCode": "a code-js body needs code defining hook(ev)",
  "hookEdit.problem.codeTakesNoUrl": "a code-js body takes no url or headers",
  "hookEdit.problem.httpNeedsUrl": "an http body needs an http:// or https:// url",
  "hookEdit.problem.httpTakesNoCode": "an http body takes no code",
} as const satisfies Catalog;
