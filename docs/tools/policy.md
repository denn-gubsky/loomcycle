# Tool policy

[Tools and tool policy](../TOOLS.md)

## The two layers

```
┌──────────────────────────────────────────────────────────────┐
│ Layer 1 — Operator (server-wide)                             │
│   Built-ins refuse every call when their env is unset.       │
│   MCP servers must be declared in mcp_servers in YAML, with  │
│   optional per-server tools narrowing.               │
└──────────────────────┬───────────────────────────────────────┘
                       │ (registered + enabled tools)
                       ▼
┌──────────────────────────────────────────────────────────────┐
│ Layer 2 — Agent (per-run)                                    │
│   Agent's tools in YAML lists the names exposed.     │
│   Empty / missing list → zero tools, full stop.              │
│   Caller's request body may further narrow (intersection).   │
└──────────────────────┬───────────────────────────────────────┘
                       │ (effective tool set)
                       ▼
                   Dispatcher
```

Both layers are intersection-only: nothing the model sees can ever exceed what the operator allowed at layer 1, and nothing exceeds what the agent definition allowed at layer 2.

## Layer 1 — operator-side: enabling tools

### Removed: Bash, Bashbox and the sandbox tools

`Bash`, `Bashbox` (with its host-command fallback and gbash), the builder sidecar's `mcp__sandbox__*` tools, the `sandbox` and `dev-exec` bundles and the `shell_credentials` agent field were removed in v1.172.0 (RFC GW P15). Use the `Workspace` tool instead: it runs commands, scripts and servers in a workspace on a workspace worker, a process outside the core that holds no credential ([WORKSPACES.md](../WORKSPACES.md)). [MIGRATING-FROM-BASH.md](../MIGRATING-FROM-BASH.md) maps each tool, variable and field to its replacement.

An operator's config that still grants `Bash` or `Bashbox`, sets `shell_credentials`, or sets one of the six `LOOMCYCLE_BASH*` / `LOOMCYCLE_BASHBOX*` variables refuses the start, naming the line to change. A stored or registered agent definition that names one runs without it, and each of its runs starts with one `capability_inert` event (gate `removed`) naming it; `loomcycle_deprecated_use_total` counts those runs, and `Context op=self` lists the items under `deprecations`. Creating or registering a definition that names one, or forking with an overlay that names one, is refused; a fork that only inherits one has it stripped, and the result says so. ACL rules and hook definitions naming `tool:Bash` stay valid and match nothing.

### Per-call access control: Document, Path, CredentialDef

When the caller is bound to access-control rules (`LOOMCYCLE_ACL`, see [CONFIGURATION.md §9b](../CONFIGURATION.md)), these three tools ask the caller's rules about the thing each call resolves to, on every call — inside a run (the rules of the principal that started the run's tree, which bind every sub-agent) and on their off-run surfaces (`POST /v1/_document`, `/v1/_path`, `/v1/_credentialdef`, the gRPC RPCs and the MCP `document` / `path` / `credentialdef` tools). A run or call with no rules on it (open mode, a trigger firing under a definition) behaves as before. A refusal is a `permission` tool error naming the verb and the resource.

**Document** asks of `document:<scope>:<path>`, where `path` is each Path-tree name the document is filed under (a document named at two paths must be allowed at both; one filed nowhere answers to the rules on its whole scope):

| Verb | Ops |
|---|---|
| `read` | `get_document`, `get_chunk`, `export_md`, `export_canvas`, `history`, `get_version`, `diff`, `get_asset`, `get_edges`, `list_tags`, `list_types`, `diff_remote` |
| `write` | `create_document`, `import_md`, `import_canvas` (the name the new document is about to get), `create_chunk`, `update_chunk`, `move_chunk` (both parents), `reorder_chunk`, `set_path` (the document and the new name), `add_tags`, `remove_tags`, `define_type`, `set_asset`, `judge_fact`, `supersede_chunk`, `set_remote`, `sync` |
| `delete` | `delete_document`, `delete_chunk` |
| `link` | `link_chunks`, `unlink_chunks` (both ends) |
| `read` + `write` / `link` | `judge_statements` (a judge agent's run only): `read` of each statement's ends to record a verdict, and to rule `write` on the from-document and `link` on both ends, as an operator's ruling asks; a statement it may not read is answered as not found |
| `review` | not a tool op: a member's bulk ruling on proposed relations and its revert (`POST /v1/_statements/rule` / `revert` and their twins), asked of each statement's from-document; held only by a rule naming it ([DOCUMENTS.md](../documents/reviewing-relations.md#reviewing-proposals-in-bulk)) |

An op that reaches a scope's documents without naming them first — `list_facts`, `graph_recall`, `verbatim_answer`, `verification_stats`, `query_chunks`, `backlinks`, `related`, `unlinked_mentions` (read); `upsert_chunk`, `remember` (write); `propose_entity`, `propose_subject` (write, tenant scope) — asks about every document of the scope at once, so it is refused when any rule denies part of the scope or carries a condition only a document can answer. `query_chunks` with a `document_id` and no `sql` is the exception: every filter it takes narrows that one document's chunk list, so it asks `read` of that document, as `get_document` does; with `sql`, or without `document_id`, it reads the whole scope. `across_scopes` also asks `read` of the other scopes it reads. `query_documents`, `documents_summary`, `graph_snapshot` and `search` leave out the documents the caller may not read instead of refusing (a listing is a search). An op the table does not know asks every verb of the whole scope.

**Path** asks of the name the call touches, as the thing it names: a document, a directory (made with `mkdir` or implied by what is under it) or a missing name is `document:<scope>:<path>`; a memory entry is `memory:<scope>`; a volume mount is `volume:<name>`. `resolve` and `stat` ask `read`; `mkdir` and `mv` ask `write` (`mv` of the old and the new name of the entry and of every entry under it); `rm` asks `delete` of the name and, with `recursive`, of every name under it (`write` for a memory entry or volume mount, which have no delete verb). `ls` leaves out what the caller may not read. A deny on `write document:tenant:/kb/secret/**` therefore also stops renaming a document out of `/kb/secret`, moving one in, and moving or removing a directory above it.

**CredentialDef** asks of `credential:<scope>:<name>`: `get` asks `use`; `create` (which also rotates a stored value), `delete`, `set_lend_to`, `generate`, `rotate`, `set_min_version`, `delete_version`, `export_key`, `import_key` and any op the tool does not know ask `manage`; `list` leaves out what the caller may not `use`. At tenant scope `manage` is held only by an operator or by a rule that allows it on that name, whatever the mode: under `compat` and `shadow` too, a member and a run it started are refused. At agent scope a run needs more than the baseline's `manage`: an operator started it, or the member who holds the agent did, or a rule beside the baseline allows it on that name. A placement (an operator's `create`, `delete`, `list` or `set_lend_to` with a `scope_id`, RFC ID part B) asks `place` instead, of `credential:user:<name>` owned by the target user or `credential:agent:<name>`; no member baseline holds it, and `manage` never implies it. Creating a key held in an external KMS also asks `use` of every `$cred:<name>` its `external` object names, since the key reaches the KMS with them.

### MCP servers

MCP servers are declared in YAML under `mcp_servers`. Each server's tools are registered as `mcp__{server}__{tool}` after the server's `tools/list` discovery completes.

Per-server narrowing at the operator layer:

```yaml
mcp_servers:
  brave-search:
    transport: stdio
    command: npx
    args: [-y, "@modelcontextprotocol/server-brave-search"]
    env: { BRAVE_API_KEY: "${BRAVE_API_KEY}" }
    # Operator-level filter: only these of the server's tools are
    # registered AT ALL. Others are invisible to every agent.
    tools: [brave_web_search]
```

Without `tools` on the server entry, every tool the server advertises is registered. With it, only the listed tools are registered, and the rest are dropped before any agent can ever request them.

**How a stdio server is started and stopped.** Each stdio server runs in its own process group, so stopping it stops what it started: `npx` and `uvx` start the real server as their own child, and a shell wrapper may start more. loomcycle stops a server when its handshake fails, when it is replaced after crashing, and at shutdown: it closes the server's stdin, then kills the whole group at once, and waits at most 2 s for the output to end. A process the server started that left the group with `setsid()` survives. On Linux a stdio server also dies with loomcycle, even when loomcycle is killed without a chance to clean up; on macOS a server that ignores its stdin closing keeps running after a loomcycle crash. A server launched with `docker run -i` is a container, which killing the `docker` client does not necessarily stop: run it with `--rm`, and check that it is gone after loomcycle stops.

## Layer 2 — agent-side: exposing tools

Each agent definition lists which tools it can access. The list is **anchored**: anything not on it is invisible.

```yaml
agents:
  cv-adapter:
    model: smart
    tools:
      - Read
      - Edit
      - "mcp__brave-search__*"   # glob — every brave-search tool that's registered
    system_prompt_file: ./prompts/cv-adapter.md

  ats-filter:
    model: local
    tools: [Read]         # only reads files
```

If you forget `tools`, the agent gets only the default tools (`Context` and `Calc`). If it removes those too (`disable_context: true` and `tools: [-Calc]`), it gets zero tools and the startup log will warn:

```
note: agent "myagent" has no tools — it will see zero tools (intentional default-deny; add tools to its YAML to expose tools)
```

This is a feature, not a bug. New agents start with no privileges; you grant them.

### Glob support

Entries ending in `*` match by prefix. The canonical use is exposing all tools from one MCP server: `"mcp__brave-search__*"`. Built-in names are short and unambiguous so globs aren't usually needed for them, but the same machinery applies.

> Adding a new skill, tool, or MCP server to an existing agent (and the rules on *who* may widen a tool ceiling) is covered end-to-end in [`docs/CUSTOMIZING_AGENTS.md`](../CUSTOMIZING_AGENTS.md).

### Caller-side narrowing

The HTTP request can carry `tools` in the body to further narrow the agent's set on a single run:

```http
POST /v1/runs
{
  "agent": "cv-adapter",
  "tools": ["Read"],         // narrowing — only Read for THIS run
  "segments": [...]
}
```

The effective set is the **intersection**: agent allowlist ∩ caller allowlist. The caller can shrink the agent's privileges for one run; it can never widen them.

Use cases:
- Multi-step pipelines where stage 1 only reads, stage 2 also writes.
- A web UI that exposes a "safe mode" that disables `Workspace` even when the agent is normally allowed it.

## What "default-deny" means in practice

| Situation                                                 | Result                                |
|-----------------------------------------------------------|---------------------------------------|
| Agent bound to no (rw) `volumes:` volume                  | `Write`/`Edit`/etc. refuse with a clear "no filesystem volume available" message. |
| Agent omits `tools`                               | The model sees zero tools.            |
| Agent includes a tool the operator hasn't enabled         | The tool is registered (visible) but every call refuses. |
| Caller's request lists a tool the agent doesn't allow     | That tool is silently dropped from the run's set. |
| Agent globs `mcp__foo__*` but no such server is declared  | No tools — server isn't registered.   |

## Design rationale

**Why register tools the operator hasn't enabled?** So the model sees `{tool} is not configured` instead of `unknown tool`. The first is a signal the model can self-correct from ("oh, I shouldn't try that here"); the second is a confusing dead end.

**Why default-deny at the agent layer?** Adding a new built-in shouldn't silently grant every existing agent new privileges. With default-deny, new tools require explicit agent opt-in.

**Why allow caller narrowing but not widening?** The agent definition is the trust contract between operator and the runtime; the caller is upstream code that can reduce trust for one call but not raise it. This matches the principle that policy decisions flow inward (operator → agent → caller) and trust never compounds in the other direction.

## Testing the policy

Unit tests in `internal/tools/policy/policy_test.go` cover the matching rules (exact, glob, intersection).

Integration tests in `internal/api/http/server_test.go`:
- `TestAgentWithNoAllowedToolsSeesZeroTools` — empty allowlist → zero tools at the dispatcher.
- `TestAgentWithExplicitAllowSeeTool` — positive control: allow-listed tool reaches the model.

Empirical proof of the security invariant: inverting the default in `filterTools` (so empty allowlist exposes every tool) makes the first test fail. The test is what stops a future refactor from accidentally inverting the policy.
