# 7. Agent `.md` frontmatter reference

[All configuration pages](../CONFIGURATION.md)

Agent files live under `LOOMCYCLE_AGENTS_ROOT` (set in the env file; unset, `<LOOMCYCLE_CONFIG_DIR>/agents` when that directory exists). Each `<name>.md` has YAML frontmatter between `---` delimiters; the body is the system prompt.

## Frontmatter fields

Parsed into the `frontmatter` struct by `parseAgent` in `internal/agents/loader.go`:

| Field | Type | Purpose | Notes |
|---|---|---|---|
| `name` | string | Agent identifier | Defaults to filename minus `.md`. If set, must match the filename. |
| `description` | string | Human summary | Surfaces in operator tooling; not sent to the LLM as part of the prompt. |
| **Model resolution** | | | |
| `provider` | string | Explicit provider pin | XOR with `tier:`. With `model:` forms the pin path. |
| `model` | string | Model alias OR full model ID | Aliases expand via the `models:` map (`ExpandModelAlias` in `internal/config/config.go`). |
| `tier` | string | `low` / `middle` / `high` | XOR with `provider`/`model`. Triggers tier-driven resolution. |
| `providers` | `[]string` | Per-agent provider priority | Full replacement of library `provider_priority` for this agent. |
| `models` | `map[tier][]TierCandidate` | Per-agent tier candidate lists | Full replacement of library `tiers[]` for this agent. |
| `effort` | string | `low` / `medium` / `high` | Reasoning-effort hint; each driver maps it to its provider's thinking control. On Ollama `medium` / `high` send `think: true` and `low` sends `think: false`, so the model must be thinking-capable. |
| `max_tokens` | int | Per-iteration assistant output cap | 0 = provider default. |
| `max_context_tokens` | int | Per-agent context WINDOW | RFC CJ. 0 = unset. Local (Ollama) → `options.num_ctx`, winning over the env/provider window. Cloud → caps the effective window (a compaction budget clamped to the model max — can only lower). Distinct from `max_tokens` (output). Content-identifying. |
| **Tool fields** | | | |
| `tools` | string OR `[]string` | Tool allowlist | A comma-string (the Claude Code shape) or a YAML list. Absent or empty = no tools but the defaults (`Context`, `Calc`). This is the only key read: the older `allowed_tools:` spelling is not recognised and is silently ignored, so a file that still uses it loads with no tools. An entry `-Name` removes a tool the runtime adds by default instead of granting one: `Context` (`tools: [Read, -Context]` is Read without Context, the same as `disable_context: true`) and `Calc` (`tools: [Read, -Calc]`). The removal applies after pattern matching, so `["*", -Context]` does not grant Context, and a removal alone grants nothing. `Calc` is added when a run's tools are resolved, never into the stored list: the list a definition is hashed and forked from does not carry it, every tools ceiling treats it as held, and the listings (`list_agents`, `GET /v1/_library/agents`, `loomcycle agents list --json`) show it in `effective_tools`. A tenant's version of a static agent takes the static agent's removals when it resolves. A removal of any other tool is refused at load and at AgentDef create/fork and `register_agent` (leave the tool out instead; the Skill auto-add is governed by `skills: [-*]`). A fork keeps its lineage root's removals. |
| `skills` | `[]string` | Skill access allowlist (RFC BA) | Pattern allowlist governing which skills the agent may list / use / author (on-demand via the `Skill` tool — NOT bundled into the prompt). Entries are `/`-globs with an optional `+`/`-` sign: `doc/*` allow, `-doc/secret` deny, `-*` deny all. Empty/absent = allow all. The `Skill` tool is auto-added unless `skills: [-*]`. |
| **System prompt** | | | |
| (body) | string | Inline system prompt | Everything after the closing `---` line. |
| `system_prompt_file` | string | External prompt path | Mutually exclusive with body. Useful for sharing prompts across agents. |
| **Capability fields** | | | |
| `memory_scopes` | `[]string` | Memory tool scope gate | `agent` / `user` / `tenant`. Unset = the caller's own data: `user`, plus `tenant` when the run belongs to a tenant and is not isolated. A declared list is used as written, never widened. See "Unset scope gates" below. |
| `memory_quota_bytes` | int | Per-agent memory byte cap | 0 = global default. |
| `channels` | object | Channel tool ACL | `{publish: [...], subscribe: [...], listen: [...]}`. `listen` names the channels a run of the agent may listen to (`Channel op=listen`); it does nothing while `channel_listen` is off. See [§9q](channel-listening.md#9q-channel-listening-channel_listen). |
| `agent_def_scopes` | `[]string` | AgentDef tool scope | `self` / `named:<name>` / `any`. Empty = default-deny. `descendants` is refused at load and in an AgentDef create or fork overlay (`descendants is not supported; use self, named:<name> or any`), as it is in `schedule_def_scopes`, `a2a_server_card_def_scopes` and `a2a_agent_def_scopes`: it never walked the lineage it promised and granted every name, as `any` does. A definition stored before carrying it keeps loading and that grant authorises nothing (logged when it refuses). |
| `evaluation_scopes` | `[]string` | Evaluation tool scope | `submit_self` / `submit_siblings` / `submit_descendants` / `submit_any` / `read_any`. Unset = `[submit_self]`: the agent may evaluate its own run and nothing else. See "Unset scope gates" below. |
| `tool_modes` | map | Narrow a granted tool to its read operations, or to every operation but its deletes | `{Document: read, Path: read}`: a tool in `read` mode runs only its read ops, and a write op (`import_md`, `update_chunk`, Path `mkdir`, …) is refused before the tool runs, with an error naming the op and the mode; nothing is changed. The refusal is at dispatch, so it holds for every call the run makes: the model's, a `code-js` agent's, a hook's. `Document` takes `read` or `no_delete`, `Path` takes `read`, `Memory` takes `no_delete`, and each tool must be in `tools`; anything else fails config load and AgentDef create/fork. **`no_delete` mode** (`{Document: no_delete, Memory: no_delete}`) runs every op except the ones that delete stored data: `Document` `delete_document`, `delete_chunk` and `move_documents` with `dangling: drop`; `Memory` `delete`, and a `sql_exec` whose statement starts with `DROP`, `ALTER` or `TRUNCATE`. Writes and overwrites still run: `update_chunk` keeps its revisions, but `Memory op=set` and SQL `DELETE` or `UPDATE` are not refused. The bundled `chat` agents hold both tools in `no_delete` mode; to let one delete, set `tool_modes: null` on it in an operator overlay. Where two modes meet (a parent run and its child, an operator's static agent and a tenant's version, an author and the agent it writes, a fork and its parent), the stricter one holds: `read` over `no_delete` over the whole tool. Each op's class is listed beside the tool (`internal/tools/builtin/toolmode_ops.go`); an op that can write in any case is a write, except `classify` with `write: report`, `find_duplicates` without `propose: true` and `resolve_anchor` without `create_placeholder: true`, which are reads. Unset = every tool whole. A sub-agent holds its own modes plus every read mode of the run that spawned it, so a read-mode run cannot write through a child whose definition holds the tool whole; a resumed sub-run is held to them again. Not per-run overridable. The tools hold the mode themselves too, so a write another tool makes through them in-process is refused the same way: `File op=import`, a `Crypto` result written `to: document:…`, and a `TeamDef op=run` with `board_chunk_id` (which writes the board chunk's status) are refused for a run holding `Document` in read mode. A runtime-defined agent: an author holding a tool in read mode may grant it only in read mode, whatever version it forks; a fork may add a read mode, and no create, fork or promote may drop one the lineage holds (its active or newest version, or the operator's static definition of the agent) unless the call is made on the operator plane; a tenant with no active version of its own is also held to the shared tier's lineage, whose agent its runs resolve; a team's own agent is held to the read modes of the agent of the same name in the team's active version and in the newest team version that declares it; an operator's read mode on a static agent also holds over a tenant's own version of it. **What a read mode does not cover:** writes other tools make by their own means, not through `Document` or `Path` — `Memory op=set` with a `path` registers a Path-tree name, `Document` held whole writes its own Path-tree names (so `Path: read` alone does not stop them), and `Write`, `Edit`, `Workspace` or `Git` reach files; and the runtime's own prompt assembly, which may provision the operator's user-root, tenant-root and ontology templates on first reference. Reported by `Context op=permissions`. Authority, not content: not part of `content_sha256`. |
| `shell_credentials` | — | Removed in v1.172.0 | With no shell there is nothing to narrow. The key, `[]` included, refuses the start in yaml and in a markdown agent; a stored definition that holds it runs without it. A workspace reaches an API through an egress route instead. See [MIGRATING-FROM-BASH.md](../MIGRATING-FROM-BASH.md#shell_credentials). |
| `git_remote` | `[]string` | Git tool network operations | `fetch` (clone, fetch, pull, ls_remote) and `push`; `push` needs `fetch` alongside it, so `[push]` alone is refused, as is any other value. Unset or `[]` = none: the `Git` tool works on local repositories only. A push also needs its host in `LOOMCYCLE_GIT_PUSH_HOSTS` (a boot warning says so when that is empty). A sub-agent may perform an operation only when both it and its parent may. Not per-run overridable. An agent defined at runtime may be given only operations its author's run holds (plus those of the version it forks). |
| `document_sync` | `[]string` | Document sync directions (RFC IC) | `pull` and `push`, each at most once; any other value stops the load and AgentDef create/fork. Inside a run, Document `set_remote`, `sync`, `diff_remote` and `unbind` need the binding's direction listed (for `sync`, the direction it runs in) (`both` needs both), asked before the remote is reached. Unset or `[]` = none from a run, whatever the run may write. Off-run callers (operator, HTTP, MCP) need no grant; the document's `sync` and `write` checks still apply. Separate from `git_remote`. A sub-agent holds a direction only when both it and its parent run hold it. Not per-run overridable; not part of `content_sha256`. An agent defined at runtime may be given only directions its author's run holds (plus those of the version it forks). |
| `workspace` | object | Workspace access (RFC GW) | `{ops, open, share, egress, engine}`: `ops` is a subset of `read`, `write` and `exec` (each at most once); `open: true` lets the agent open workspaces of its own (default false); `share: true` lets it share a workspace it owns with another run of its user, handing over only operations it holds and never commands (default false); `egress` names the routes (`workspace.egress.routes`, or a tenant's) a workspace it opens may reach the network through, each once (unset = none; alone it grants nothing); `engine` is the least isolating engine it accepts, `host` or `container` (unset = any). Any other key is refused. Unset = no workspace access. A sub-agent holds only the operations both it and its parent run hold, may open (or share) only when both may, keeps only the routes both list, and is held to the stricter engine. Not per-run overridable. An agent defined at runtime may be given only what its author's run holds (plus what the version it forks holds); a member may not set it. Inert until the `Workspace` tool exists (a boot warning says so when the tool is not in `tools`). |
| `statement_methods` | `[]string` | Methods a code agent may stamp on the document relations it writes | `rule` (code found the relation) and/or `extractor` (a model the code drives found it), and/or `judge` (the run may record a judge's verdicts on the proposals the review policy routes to the judge, and rule on them at or above the policy's floor, through `judge_statements`; it stamps no method and alone grants neither `maintain_statement` nor the lease); `link` (a run's `link_chunks` in the tenant scope is asserted rather than filed as a proposal for review), and/or `remember` (a run may call `Document op=remember`); any other value, or one listed twice, fails config load. Unset or `[]` = none: a relation the agent's run writes is stamped `agent`, and in the tenant scope filed for review. With `rule` or `extractor`, a run names its method per write (`method: rule:<name>` on `propose_statement`, `maintain_statement`, or `upsert_chunk`'s `relation`), may call `maintain_statement`, and may take a document `lease`. `rule`, `extractor` and `judge` are honoured only for `provider: code-js`: refused at config load and at AgentDef create/fork for a model-driven agent; `link` and `remember` stamp no method and are accepted on any provider. A fork may narrow it, never widen it. Not per-run overridable; a sub-agent holds only its own definition's grant. Authority, not content: not part of `content_sha256`. See "`statement_methods` — code agents that maintain relations" below and [DOCUMENTS.md](../DOCUMENTS.md), "Relations as statements". |
| `volume_def_scopes` | `[]string` | VolumeDef tool scope | `any` / `named:<volume>`. Empty = default-deny. Gates create/delete/purge of dynamic volumes; get/list are tenant-scoped reads. See [§9d.1](volumes.md#9d1-dynamic-volumes--the-volumedef-substrate-rfc-ah-phase-2a). |
| `design_def_scopes` | `[]string` | DesignSystemDef tool scope | `any` / `named:<design>`. Empty = default-deny. Gates create/fork/retire/promote of the tenant's stored FluidUI design systems (RFC HM Amendment 4); reading one and naming it as a surface's `design.system` need no grant. A sub-agent holds it only where its parent does. See [FLUIDUI.md](../fluidui/design-systems.md#a-tenants-own-design-systems). |

**`statement_methods` — code agents that maintain relations.** Every document relation is a statement that records how it was made. A person's write is `manual`, and later passes never undo it; a run's own `link_chunks` is `agent`. A rule that found a citation in an imported law is something else. The store must say so: only a `rule:` proposal can be asserted without review (for a kind the tenant's vocabulary marks auto-asserting), and a maintenance pass may expire, demote or merge a relation only when a person did not write it. `statement_methods` grants that standing:

```yaml
agents:
  citation-linker:
    provider: code-js                  # required: the grant is refused on any other provider
    tools: [Document]
    memory_scopes: [tenant]            # the tenant scope needs both grants
    sql_scopes: [tenant]
    statement_methods: [rule, extractor]
```

- **code-js only.** A `rule:` method claims that code made the relation, and only a code-js body is code. The field is refused at config load, and at AgentDef create or fork when the merged definition's provider is not `code-js`, so a fork that moves a code agent onto a model cannot keep it. A definition that reaches a run some other way holds no grant unless it runs code. The code agent itself needs its `agent_code/<name>/index.js` (or an inline `code:` body); see `Context op=help topic=code-agents`.
- **What it unlocks.**
  - **Stamping a method:** a run names `method: rule:<name>` or `extractor:<name>` (the name is 1–64 of `a-z 0-9 _ . / -`) on `propose_statement`, `maintain_statement` and an `upsert_chunk` `relation`. A method outside the grant, or a malformed one, is refused with `method_not_granted`.
  - **Upkeep:** the `maintain_statement` op (verify, expire, demote, merge, mark or re-point evidence, flag), which no other agent may call.
  - **Exclusive passes:** a named document `lease` (and `release`), so two passes of one kind never work a scope at once.
  - **Auto-assert:** a `rule:` proposal of a kind the tenant's vocabulary marks auto-asserting, with every quote in a chunk, is asserted directly.
- **`link` and `remember` (any provider).** In the tenant scope, which every user and agent of the tenant reads, a relation a run chooses is filed as a proposal for review unless the agent holds `link`: its `link_chunks` (method `agent`, the run's agent as actor), the relation an `upsert_chunk` fact states (a code agent's granted `rule:` relation holds; an `extractor:` one is always filed for review in the tenant, `link` or not), the links an `import_md` trailer or edition (`amends`) and an `import_canvas` write, and the relations `copy_documents` / `move_documents` carry into the tenant scope (their rulings are not carried either). In the user and agent scopes they are asserted. The memory bundle's consolidator holds `link`. A run may call `remember`, which files a fact as something a person said, only with `remember`; without it the call is refused and the run is pointed at `propose_statement` / `upsert_chunk`. A person's off-run call (the operator, a member over HTTP or MCP) needs neither.

  An `extractor:` proposal is never auto-asserted: a model found it, so a person reviews it — unless the tenant's review policy (the ontology's Review section; see [DOCUMENTS.md](../documents/reviewing-relations.md#review-policies)) says otherwise. With a Review section, the policy decides every proposal and `@auto_assert` does not apply.
- **Fork narrows, never widens.** A definition authored from inside a run may list only methods its author's run may stamp; a fork may list only what the version it forks already holds, even when the author holds more. The grant is what lets a body's writes skip review, so the operator decides which bodies hold it.
- **Not per-run overridable**, and a sub-agent holds only its own definition's grant.
- **Authority, not content.** Not part of `content_sha256`: granting or narrowing it does not change the agent's content hash.

**`document_sources.<name>.trust` — what a sync pull files.** A document source (a peer loomcycle a document is bound to with `Document op=set_remote`) declares how a `sync` pull files the statements it carries:

```yaml
document_sources:
  hq-docs:
    config: { base_url: "https://hq.example:8787", api_key_env: LOOMCYCLE_HQ_DOC_KEY }
    trust: asserted      # default proposed
```

- **`proposed` (the default, also when unset):** each pulled statement is filed for review here, with `attributes.origin_method: peer:<name>` and the peer's own method and status kept as `peer_method` / `peer_status`. A statement that already holds here is never changed by such a pull: its envelope is kept and the peer's quotes are not added.
- **`asserted`:** the peer's asserted statements stay asserted (still recorded as `peer:<name>`, never as a person's), and a statement an earlier pull wrote follows the peer's changes.
- Only the operator plane may declare `asserted` on a runtime `DocumentSourceDef` (an admin, the legacy token, or a tenant operator in its own tenant); a run or a member authors sources as `proposed`, and must say so when it forks a trusted one (the Web UI sends `proposed` for them). Any other value fails config load.

**`document_sources.<name>.kind: git` — a repository as a sync source (RFC IC P2).** A document or a folder bound to it syncs with a file or a directory of the repository (see [DOCUMENTS.md](../documents/sync-git.md#sync-with-a-git-repository)):

```yaml
document_sources:
  handbook-repo:
    kind: git
    config:
      base_url: "https://git.example.com/acme/handbook.git"
      api_key_env: "$cred:handbook-forge"   # or $ghapp:<name>; empty = anonymous
      allow_default_branch: false           # default; true lets bindings push to the default branch
```

- `base_url` is the repository's https URL; `api_key_env` is empty or a `$cred:` / `$ghapp:` reference (an env-var name is refused). The credential resolves at each sync for the binding's subject, user over tenant, and only for a repository its `allowed_urls` cover.
- The host must be in `LOOMCYCLE_GIT_SOURCE_HOSTS` (and `LOOMCYCLE_GIT_PUSH_HOSTS` to push); the HTTP peer allowlists do not apply. Limits are the Git tool's.
- `allow_default_branch` (git only, default off): a push to the branch the remote's HEAD names is refused without it. On a runtime `DocumentSourceDef` only the operator plane may set it.
- `tenancy_strategy`, `trust` and `api_version` are refused on a git source.

**`document_sources.<name>.kind: skybits` — a Skybits doc as a sync source (RFC IC P5).** A document bound to it syncs with one Skybits doc, by section, through a mounted MCP server (see [DOCUMENTS.md](../documents/sync-skybits.md#sync-with-a-skybits-doc)):

```yaml
document_sources:
  skybits:
    kind: skybits
    config:
      mcp_server: skybits      # the mcp_servers entry (or a tenant's MCPServerDef) to sync through
```

- `mcp_server` is required; `base_url`, `api_key_env`, `api_version`, `allow_default_branch`, `tenancy_strategy` and `trust` are refused. The server carries its own credential (an `$oauth:` or `$cred:` header), resolved at each sync for the binding's subject.
- The server must be mounted for the binding's tenant (static `mcp_servers`, or the tenant's own) and its tools filter must show `read_document`, `document_history` and `edit_document`; a sync calls no other tool. The binding's subject needs `invoke` on `mcp:<server>/<tool>` where access-control rules are in force.

**`document_sources.<name>.kind: google_docs` — a Google Doc as a sync source (RFC IC P5).** A document bound to it syncs with one Google Doc, by section, through a mounted Google Docs MCP server (see [DOCUMENTS.md](../documents/sync-google-docs.md#sync-with-a-google-doc)):

```yaml
document_sources:
  gdocs:
    kind: google_docs
    config:
      mcp_server: gdocs        # the mcp_servers entry (or a tenant's MCPServerDef) to sync through
```

- `mcp_server` is required; `base_url`, `api_key_env`, `api_version`, `allow_default_branch`, `tenancy_strategy` and `trust` are refused, as for a skybits source. The server carries its own credential, resolved at each sync for the binding's subject.
- The server's tools filter must show `read_doc` and `update_doc`; a sync calls no other tool and needs no Drive tool. The binding's subject needs `invoke` on `mcp:<server>/<tool>` where access-control rules are in force.

**The server it names.** Google's own Docs MCP server is `https://docsmcp.googleapis.com/mcp/v1`. It needs two headers:
- `Authorization: Bearer <token>`, a Google access token with the `documents` or `drive` scope;
- `X-Goog-User-Project: <project-id>`, a Google Cloud project with `docs.googleapis.com` and `docsmcp.googleapis.com` enabled. Without it, every call is refused with HTTP 403.

```yaml
mcp_servers:
  gdocs:
    transport: streamable-http
    url: https://docsmcp.googleapis.com/mcp/v1
    headers:
      Authorization: "Bearer $oauth:gdocs"
      X-Goog-User-Project: <project-id>
```

`$oauth:gdocs` is an OAuth credential with a static client (RFC IM): an OAuth client you create in the Google Cloud console, connected once by the authorization code flow, after which loomcycle refreshes the access token itself. Its redirect URI is `<LOOMCYCLE_PUBLIC_URL>/v1/_oauth/credential/callback`, so `LOOMCYCLE_PUBLIC_URL` must be set. See [CREDENTIALS.md](../CREDENTIALS.md#a-client-you-registered-yourself--registration-static-and-the-code-flow-rfc-im) for the credential and [DOCUMENTS.md](../documents/sync-google-docs.md#sync-with-a-google-doc) for the setup end to end. A Google access token stored as a `$cred:` also works, for a one-hour test only.

**Unset scope gates.** `memory_scopes` and `evaluation_scopes` used to deny everything when empty. They now resolve, at run time, to what the caller already owns: `memory_scopes` to `user` (plus `tenant` for a non-isolated tenant member) and `evaluation_scopes` to `[submit_self]`. Two yaml-only gates follow the same rule: unset `sql_scopes` resolves to `[user]` and unset `history_scope` to `[user]`. The three `user` defaults need a `user_id` on the run; a run without one gets nothing. `agent_def_scopes` and `volume_def_scopes` are unchanged: empty still denies.

To grant none, set the gate to `["-*"]` in a definition overlay (AgentDef create / fork). The config loader does not accept that value: in a `.md` file or the operator yaml it fails config-load as an unknown scope. For a static agent, leave the tool itself (`Memory`, `Evaluation`, `History`) out of `tools:`.

**Not frontmatter keys.** The loader reads only the fields of the `frontmatter` struct and silently ignores any other key. `sampling`, `compaction`, `context`, `tool_choice`, `output_format`, `prompt_cache`, `volumes`, `sql_scopes` and `history_scope` are not in that struct, so in a `.md` file they do nothing. Set them on the agent's entry in the operator yaml `agents:` map (below) or in a definition overlay.

- `sampling` — `temperature` / `top_p` / `top_k` / `frequency_penalty` / `presence_penalty` / `seed` / `stop`. Each driver applies what its provider supports, drops the rest. `temperature: 0.0` is deterministic (≠ unset). Overridable per-run on `/v1/runs` (`sampling`), merged per field (per-run wins). See `Context op=help topic=sampling`. Anthropic drops temperature/top_p when `effort` engages thinking, and drops temperature/top_p/top_k outright on the models that reject non-default sampling (Opus 4.7 and later, Sonnet 5.x, Haiku 5.x, Fable, Mythos — direct or on Bedrock).
- `prompt_cache` — `conversation` (`auto` / `off`) and `ttl` (`5m` / `1h`): what the provider is asked to cache. Unset = the conversation is cached, for 5 minutes. Merged per field. Not part of `content_sha256` (it changes cost, not output). Overridable per-run on `/v1/runs` (`prompt_cache`), and inherited by sub-agents. See [Prompt caching](prompt-caching.md#prompt-caching-the-conversation).
- `volumes` — names of top-level `volumes:` entries the agent's file/exec tools may use. Empty = implicitly bound to `[default]`. Confines the agent to exactly the named volumes (does NOT also grant `default`). See [§9d](volumes.md#9d-filesystem-volumes--per-agent-rorw-scopes-rfc-ah).

## Worked examples (real agents from jobs-search-agent)

**Bare tier-driven** — resolver picks everything:

```yaml
---
name: feedback-triage
description: Triage free-form feedback...
tier: low
tools: []
---
```

**MCP tools + tier**:

```yaml
---
name: qa-agent
description: Q&A answer generator for job applications.
tier: middle
tools:
  - mcp__jobs__getAgentContext
  - mcp__jobs__getApplication
  - mcp__jobs__postApplicationQaAnswers
---
```

Note: write `tools:` once. A comma-string (`tools: Read, Grep`, the Claude Code shape) and a YAML list are read the same way, so one key serves both consumers. A file that carries the key twice does not load: the frontmatter parse fails with `mapping key "tools" already defined`.

**Alias pin with skills** — privacy-sensitive agent locked to sonnet:

```yaml
---
name: cv-rewriter
description: Rewrites CV or Cover Letter text...
tools:
  - mcp__jobs__getAgentContext
  - Read
  - Skill
skills:
  - voice-applier
  - cv-voice-applier
model: sonnet
---
```

No `tier:` — uses pin path. `model: sonnet` expands via `models:` alias to `(anthropic, claude-sonnet-5-5)`. This agent never falls through to a non-Anthropic provider.

**Defining skills inline (the top-level `skills:` map)** — instead of a `LOOMCYCLE_SKILLS_ROOT` directory of `SKILL.md` files, you can define skills directly in YAML, at the same level as `agents:` and `models:`:

```yaml
skills:
  voice-applier:
    description: Apply the house voice to drafted copy.   # informational
    tools: [Read]     # must be a SUBSET of the invoking agent's tools (enforced at invoke)
    body: |
      When rewriting, prefer active voice and short sentences …
agents:
  cv-rewriter:
    tools: [Read]              # `Skill` is auto-added (RFC BA)
    skills: [voice-applier]    # allowlist: this agent may list/use/author `voice-applier`
    model: sonnet
```

Inline skills join the on-demand catalog alongside `LOOMCYCLE_SKILLS_ROOT` (inline wins on a name collision); either source alone is fine — **no skills root is required** when every skill is defined inline. Inline skills **merge by key across config layers** ([§9e](config-layering.md#9e-config-layering--stacking-multiple-config-files-rfc-an)), exactly like `agents:` — so a bundled config layer can ship an agent *and* its skills together, and a later layer can override a skill by re-declaring its key. The agent's `skills:` field is a **pattern allowlist** (RFC BA), not a bundle list: it governs which skills the agent may list / use / author. Bodies are loaded on demand via the `Skill` tool, never baked into the prompt. The security invariant holds at **invoke time**: a skill's `tools` must be ⊆ the invoking agent's, or the load is refused. (`SKILL.md` frontmatter uses the hyphenated `allowed-tools`; the inline map uses `tools` to match the rest of the loomcycle YAML.)

**Multi-tool research agent**:

```yaml
---
name: company-researcher
description: Researches ONE company for a job application...
tier: middle
tools:
  - WebSearch
  - WebFetch
  - mcp__brave-search__brave_web_search
---
```

Mix of built-in tools (WebSearch, WebFetch) and an MCP tool. Tier-driven resolution applies.

## Claude-Code compatibility

The same `.md` file works in both Claude Code and loomcycle. **Claude-Code-honoured fields**: `name`, `description`, `tools`, `model`. **Loomcycle extensions**: `tier`, `models`, `providers`, `effort`, `max_tokens`, `max_context_tokens`, `skills`, `system_prompt_file`, `memory_scopes`, `memory_quota_bytes`, `channels`, `agent_def_scopes`, `evaluation_scopes`, `tool_modes`, `git_remote`, `workspace`, `statement_methods`. Claude Code ignores unknown keys; loomcycle treats the format as a superset. One `tools:` key serves both: write it as a comma-string (the Claude Code shape) or as a YAML list, and loomcycle reads either. The older `allowed_tools:` key is no longer read — rename it to `tools:`.

## Operator-yaml `agents:` overlay

The operator yaml's `agents:` map can override any frontmatter field at the deployment level. Useful when you want different model resolution per deployment without forking the .md files. Merge logic is `mergeAgentDef` in `internal/config/config.go` (called from `discoverAgents`):

- Scalar fields (string, int): YAML non-zero value wins
- Boolean fields: YAML `true` switches the field on; YAML `false` is the zero value, so an overlay cannot switch off what the .md enabled
- Slice/map fields: YAML `nil` keeps the discovered value; YAML non-nil (even `[]`) is an explicit override
- `system_prompt` and `system_prompt_file` are mutually exclusive — setting one in YAML clears the other from the merged struct

Example overlay:

```yaml
# loomcycle.yaml
agents:
  cv-rewriter:
    # Override the agent's pin for THIS deployment only.
    # The .md says `model: sonnet`; this deployment runs it on another alias.
    model: opus
```

An overlay replaces a value; it cannot clear one. `model: ""` is the zero value, so it reads as "not set" and the discovered `sonnet` stays. That is why a `.md` that pins `model:` cannot be moved onto a tier from yaml: adding `tier: high` leaves both the pin and the tier on the merged definition, and config-load fails with `cannot set both explicit provider/model pin and tier (pick one)`. Change the routing mode in the `.md` itself.

## System-prompt placeholders

A `system_prompt` may contain placeholders the server expands at run start, before the first model call. Two closed-set families; anything outside the set **fails config load** rather than silently rendering nothing. Each family has a no-argument form any definition may use, and an argument form (a second colon) only an operator-written definition may use.

| Placeholder | Expands to |
|---|---|
| `{{tool:Context.tools}}` | the framed result of calling `Context op=tools` — the agent's own resolved tool inventory, one compact line per tool |
| `{{tool:Context.guide}}` | the framed result of `Context op=guide` — a per-tool call digest (the `op` enum, required arguments, and a one-line usage hint) for the agent's resolved tools: *how* to call each one |
| `{{tool:Context.capabilities}}` | the framed result of `Context op=capabilities` — what the deployment supports (memory, documents, search, sandbox, …) plus its numeric limits; carries no secrets or infrastructure detail |
| `{{memory:core_blocks}}` | every attached core memory block's value (auto-appended if blocks are attached and no placeholder is placed) |
| `{{memory:user_info}}` | the user's profile document (its template until they save one) + the learned `human` block |
| `{{memory:search_request}}` | an LLM-free retrieval against the run's initial user input |
| `{{memory:consolidation_bands}}` | the deployment's duplicate-detection similarity bands |
| `{{identity}}` | the person the run acts for, from its access-control set: display name and status (from their user record in the run's tenant), group names, and the tools their access rules withheld — a snapshot at run start, framed as data, with a runtime line after it when the account is `pending`. Renders nothing when the run acts for nobody (open mode, a trigger with no owner) and in a team node's templates. Values are folded onto one line and bounded (16 groups / 16 tools, then a count), and the block is exempt from `memory_inject_max_tokens` |
| `{{help:<topic>}}` | the call examples of that help article (`Document/search`, `Path/ls`, `scopes`, …), one `<Tool> <arguments JSON>` line per call, results and prose left out — the examples built into the server, checked against each tool's schema, so a prompt's call card does not drift from the tool. Any spelling `Context op=help` accepts for a built-in topic works (case, alias, `.` or space as separator); topics from `LOOMCYCLE_HELP_ROOT` cannot be named. Unframed; 8 KiB per prompt text (the agent's system prompt and each team template are expanded, and budgeted, separately). An unknown topic, a topic with no call examples or a malformed placeholder is refused where the prompt is written (config load, AgentDef create/fork, register_agent, team templates); a stored definition is never refused over it — a dropped topic renders nothing |
| `{{tool:WebFetch:<url>}}` | the framed body of that page, fetched once at run start — **operator-written definitions only**, host must be on `http_host_allowlist` |
| `{{tool:WebSearch:<query>}}` | the framed results of that search — **operator-written definitions only** |
| `{{memory:key:<key>}}` | one stored memory entry, under the run's own scope — **operator-written definitions only** |
| `{{memory:search:<query>}}` | the top matches for that query, under the run's own scope — **operator-written definitions only** |

```yaml
agents:
  assistant:
    tools: [Read, Write, Grep, WebSearch, Memory]
    system_prompt: |
      You are a helpful assistant.

      ## Tools
      {{tool:Context.tools}}

      Choosing among them:
      - Files: Grep to locate first, then Read.
```

**`{{tool:<Tool>.<op>}}` is limited to an allowlist of read-only calls — `Context.tools`, `Context.guide`, `Context.capabilities`.** Prompt assembly runs at every run entry, sub-agent spawn and resume, so a placeholder naming a mutating tool would write on each one, and one naming `Agent` would spawn during its own parent's assembly. A runtime-authored agent's system prompt is model-writable, so what may be called from a prompt is deliberately not model-chosen. `{{tool:Bash.run}}` is a boot error that lists what is allowed.

**The ARGUMENT forms — a second colon — are gated on who WROTE the definition.** `{{tool:WebFetch:<url>}}`, `{{tool:WebSearch:<query>}}`, `{{memory:key:<key>}}` and `{{memory:search:<query>}}` are available to a definition an **operator** wrote (static YAML, or one authored through an operator's own session — `operator_authored` on the row). A definition an agent wrote may use every no-argument placeholder above; its argument forms render nothing and the refusal is logged with the reason. Existing definitions are unaffected: the gate covers only the argument forms, so nothing that worked before stops working on upgrade. `{{tool:Bash:...}}` is a boot error, like the no-argument form.

**In a TeamDef node's `system` / `input` templates the author is the TEAM**, so it is `operator_authored` on the *teamdefs* row that decides — not the agent the node dispatches to. The two are independent: an operator-written team may use the argument forms while dispatching to an agent-written agent, and a team an agent wrote may not, whichever agent it names. A team node's prompt is also the only place `${...}` variables resolve, which makes it the only path where a *parameterised* fetch can happen — and the one the host allowlist below is really guarding.

**A fetch is bounded twice more.** The argument may contain `${...}` so a fetch can be parameterised from workflow variables — but a resolved URL's **host must be on the operator's static `http_host_allowlist`**, so a variable can never aim the runtime at a host the operator did not list; an unlisted host is refused and the refusal names it. And the network work is bounded by one 5-second budget for the whole assembly and **fails soft**: a refused, unreachable, slow or empty page renders nothing and the run proceeds. Write the prompt so it still reads correctly when the section is absent. (`WebSearch` takes a query, not a target, so the host allowlist does not apply to it.)

Use them in place of a hand-written tool list, which cannot be kept in sync with the `tools:` list beside it — the bundled `chat/*` agents had drifted to naming 12 of their 17 tools. Keep the *guidance* hand-written (which tool to prefer, when to reach for one); let the *inventory*, the *call digest*, and the *capabilities* be generated. Note these add no capability: the full schemas are already sent on every request. They exist because smaller local models under-attend to that array and act as though they have no tools — starting "blind" on which op to call and which fields are required — until asked to check.

**`inject_tool_guide: true`** on an agent delivers the runtime knowledge automatically: prompt assembly appends whichever of `{{tool:Context.capabilities}}` and `{{tool:Context.guide}}` the prompt does not already place (mirroring how `core_blocks` auto-appends). It defaults **off**, so an agent that never sets it is byte-identical to before. The bundled `chat/*` and `doc/manager` agents enable it.

Shared rules: a leading backslash escapes (`\{{tool:Context.tools}}` renders literally); names are case-insensitive; expanded content is framed as reference data and cannot forge its own delimiter; a placeholder appearing *inside* expanded content stays literal; each family has an independent token budget (memory's is `memory_inject_max_tokens`, default 1024, and it also covers the argument forms' content, so a fetched page cannot truncate the tool inventory) so the two never compete on prompt order; expansion is deterministic, so provider prompt-caching still hits. Agents can read the same reference at runtime via `Context op=help topic=system-prompt-placeholders`.

---
