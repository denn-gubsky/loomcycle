import type { Catalog } from "@loomcycle/i18n/catalog";

// English for the Claude Code import (ImportModal.tsx, lib/claudeImport.ts).
export const importer = {
  // ---- the modal (ImportModal.tsx) ----
  "import.title": "Import Claude Code skill / MCP server",
  // {skill}, {mcp} and {dotMcp} are file names in code; {tenant} is import.source.tenant, in bold.
  "import.source.hint": "Paste or upload a {skill} or an {mcp} / {dotMcp}. Everything imports into {tenant} storage.",
  "import.source.tenant": "your tenant's",
  "import.source.upload": "upload a file",
  "import.source.paste": "…or paste the content",
  // An example SKILL.md: the frontmatter keys stay as written.
  "import.source.placeholder": "---\nname: my-skill\ndescription: …\nallowed-tools: [WebFetch]\n---\n# Instructions…",
  "import.source.type": "type",
  "import.source.auto": "auto-detect",
  "import.source.skill": "skill",
  "import.source.mcp": "mcp config",
  "import.source.unknownKind": "Could not tell if this is a SKILL.md or an mcp.json — pick the type below.",
  "import.cancel": "Cancel",
  "import.previewButton": "Preview →",
  "import.preview.hint": "{importable} of {total} will be imported. Edit a name to avoid a collision; blocked rows are skipped.",
  "import.action.create": "create",
  "import.action.fork": "fork",
  "import.action.blocked": "blocked",
  "import.back": "← Back",
  "import.commit": "Import {count} →",
  // {ignore} is import.local.ignore, in bold; {medium} and {coder} are model aliases in code.
  "import.local.mcpWarning":
    "Local models run skills fine, but small local models may {ignore} — use a tool-capable model ({medium} / {coder}) or a cloud model.",
  "import.local.ignore": "silently ignore MCP tool calls",
  "import.local.skillsOnly": "Skills run on any local model.",
  "import.useLocal": "Use with a local LLM →",
  "import.done": "Done",

  // ---- what the parser reports (lib/claudeImport.ts) ----
  // {detail} is the parser's own message.
  "import.parse.badYaml": "frontmatter is not valid YAML: {detail}",
  "import.parse.noName": "skill has no usable name — add a `name:` frontmatter field or set one below.",
  "import.parse.sanitized": "name sanitized: \"{from}\" → \"{to}\"",
  "import.parse.emptyBody": "skill \"{name}\" has an empty body — the substrate refuses empty skills.",
  "import.parse.largeBody": "body is large (>100KB) — may exceed the 128 KiB skill body cap.",
  "import.parse.badJson": "not valid JSON: {detail}",
  "import.parse.notObject": "expected a JSON object of MCP servers",
  "import.parse.registries": "`registries` block ignored — loomcycle has no remote-registry surface (airgapped-friendly).",
  "import.parse.noServers": "no MCP servers found (expected a \"mcpServers\" object or a bare name→server map)",
  "import.parse.serverNotObject": "server \"{name}\": skipped (not an object)",
  "import.parse.serverNoName": "server \"{name}\": skipped (name has no usable characters)",
  "import.parse.stdioNoCommand": "server \"{name}\": stdio server has no command — skipped.",
  "import.parse.httpNoUrl": "server \"{name}\": http server has no url — skipped.",
  "import.parse.noImportable": "no importable MCP servers found.",

  // ---- the preview's decisions and warnings (lib/claudeImport.ts) ----
  "import.check.stdioOff":
    "stdio import is off. Set LOOMCYCLE_MCP_ALLOW_DYNAMIC_STDIO=1 (host RCE — operator opt-in), or declare it in yaml mcp_servers:.",
  "import.check.stdioRce": "⚠ stdio runs an arbitrary command on the loomcycle host (RCE-class trust).",
  "import.check.noAllowlist": "no http host allowlist is configured — this will 422 unless the operator lists the host.",
  // {vars} is a comma-separated list of environment variable names.
  "import.check.hostEnv":
    "needs host env: {vars} — a tenant can't set these; ask your operator to provision them (the ref is stored, never the value).",
  "import.check.skillInYaml": "a skill of this name is defined in yaml — importing forks a tenant version over it.",
  "import.check.activeExists": "an active version exists — importing adds a new version (fork).",
  "import.check.reclaims": "a retired version of this name exists — importing reclaims it (new version).",
  "import.check.serverOverride": "a server of this name is defined in yaml — importing creates a per-tenant override.",
  "import.check.serverInYaml": "a server of this name is defined in yaml — importing forks a version over it.",
} as const satisfies Catalog;
